package main

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"os/signal"
	"slices"
	"strings"
	"syscall"
	"time"

	"github.com/Shaance/drover/internal/atomicfile"
	"github.com/Shaance/drover/internal/checkout"
	"github.com/Shaance/drover/internal/engine"
	"github.com/Shaance/drover/internal/proc"
)

type landOpts struct {
	packets                   []string
	into                      string
	commit, squash            bool
	createBranch              bool
	verify, noVerify          bool
	clean, dryRun, allowDrift bool
	jsonOut                   bool
	message                   string
	packetMsg                 map[string]string // args.json per-packet commit_message overrides
	stderr                    io.Writer
}

// progressf emits one single-line progress message to stderr unless --json was
// requested, so machine output stays spotless on both streams.
func (o landOpts) progressf(format string, args ...any) {
	if o.jsonOut {
		return
	}
	fmt.Fprintf(o.stderr, "drover land: "+format+"\n", args...)
}

func cmdLand(args []string, stdout, stderr io.Writer) int {
	var cli landCLI
	if code := parseCommandArgs("land", args, &cli, stdout, stderr); code >= 0 {
		return code
	}
	if !validRunID(cli.Run) {
		return fail(stderr, 2, "land: invalid run ID %q: want a single clean path segment", cli.Run)
	}
	o := landOpts{packets: cli.Packet, into: cli.Into, commit: cli.Commit, squash: cli.Squash,
		createBranch: cli.CreateBranch, verify: cli.Verify, noVerify: cli.NoVerify, clean: cli.Clean,
		dryRun: cli.DryRun, allowDrift: cli.AllowDrift, jsonOut: cli.JSON, message: cli.Message,
		stderr: stderr}
	if o.commit && o.squash {
		return fail(stderr, 2, "land: --commit and --squash are mutually exclusive")
	}
	if o.verify && o.noVerify {
		return fail(stderr, 2, "land: --verify and --no-verify are mutually exclusive")
	}
	if o.createBranch && o.into == "" {
		return fail(stderr, 2, "land: --create-branch requires --into <branch>")
	}
	if o.message != "" {
		if strings.TrimSpace(o.message) == "" {
			return fail(stderr, 2, "land: --message must not be blank")
		}
		if !o.commit && !o.squash {
			return fail(stderr, 2, "land: --message requires --commit or --squash")
		}
	}
	seen := map[string]bool{}
	for _, p := range o.packets {
		if seen[p] {
			return fail(stderr, 2, "land: duplicate --packet %s", p)
		}
		seen[p] = true
	}
	stateDir, err := stateDir()
	if err != nil {
		return fail(stderr, 2, "%v", err)
	}
	runDir := runDirPath(stateDir, cli.Run)
	if fi, err := os.Lstat(runDir); err != nil {
		return fail(stderr, 2, "no such run %s", cli.Run)
	} else if fi.Mode()&os.ModeSymlink != 0 {
		return fail(stderr, 2, "land: run directory %s is a symlink; refusing", runDir)
	}
	if fi, err := os.Lstat(lockPath(runDir)); err == nil && fi.Mode()&os.ModeSymlink != 0 {
		return fail(stderr, 2, "land: lock file %s is a symlink; refusing", lockPath(runDir))
	}
	lock, err := proc.TryLock(lockPath(runDir))
	if err != nil {
		return fail(stderr, exitCode(err), "land refused: %v", err)
	}
	defer lock.Close()
	m, err := readMeta(runDir)
	if err != nil {
		return fail(stderr, 1, "%v", err)
	}
	if m.RunID != cli.Run {
		return fail(stderr, 1, "land: run directory records run_id %q, want %q; refusing", m.RunID, cli.Run)
	}
	// A dirty-base run lands only as uncommitted work onto the checkout the
	// dirty work came from: --commit/--squash/--into would turn the user's
	// pre-existing uncommitted work into commits they never asked for, so the
	// combination is refused before anything touches the repository.
	if m.isDirtyBase() && (o.commit || o.squash || o.into != "") {
		return fail(stderr, 2, "land: dirty-base runs only support uncommitted landing onto the current checkout (refusing --commit/--squash/--into so pre-existing uncommitted work is not silently committed)")
	}
	if o.into != "" {
		if err := checkout.CheckRefFormat(context.Background(), m.Repo, o.into); err != nil {
			return fail(stderr, 2, "land: invalid --into branch %q", o.into)
		}
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	return runLand(ctx, m, runDir, cli.Run, o, stdout, stderr)
}

// runLand selects, preflights, composes, verifies and materializes the run's
// packets. Everything up to materialization happens in the object database,
// so every refusal leaves the target untouched.
func runLand(ctx context.Context, m *meta, runDir, runID string, o landOpts, stdout, stderr io.Writer) int {
	states, err := engine.ReadState(runDir)
	if err != nil {
		return fail(stderr, 1, "%v", err)
	}
	landed, err := readLanded(runDir)
	if err != nil {
		return fail(stderr, 1, "%v", err)
	}
	// A dirty-base run's snapshot commit is unreferenced, so a `git gc
	// --prune=now` since the run took it: restore it from the run's pack
	// before the reconciliation, selection or composition reads it.
	if err := ensureSnapshotCommit(ctx, m, runDir); err != nil {
		return fail(stderr, 1, "land: %v", err)
	}
	if landed, err = reconcilePending(ctx, m, runDir, landed, o.dryRun, stderr); err != nil {
		return fail(stderr, 1, "%v", err)
	}
	// The run's composition DAG: the compose_tree() results a landing may read
	// as packet bases, re-derived from the journal. A corrupt sidecar, a
	// record whose key does not reproduce, or a source the journal does not
	// support refuses the landing before anything else reads them.
	dag, err := loadComposeDAG(runDir, m, states)
	if err != nil {
		return fail(stderr, 1, "%v", err)
	}
	sel, err := selectPackets(runDir, m.Status, m.ScriptName, states, landed, o.packets, m.baseSHA(), dag)
	if err != nil {
		return fail(stderr, 1, "land: %v", err)
	}
	// A composed base is unreferenced, so a `git gc --prune=now` since the run
	// took it: restore every composed commit a selected packet was cut from
	// (and verify each is exactly the deterministic commit its record names)
	// before the preflight, composition or any merge-base reads them.
	for _, p := range sel {
		if !dag.isComposed(p.baseSHA) {
			continue
		}
		if err := dag.ensureComposed(ctx, m.Repo, runDir, p.baseSHA); err != nil {
			return fail(stderr, 1, "%v", err)
		}
	}
	var todo []landPacket
	for _, p := range sel {
		// A composed packet lands its siblings' changes too, so it is never
		// "no changes" merely because its own file list is empty.
		if len(p.files) == 0 && !p.hasCoveredChanges() {
			fmt.Fprintf(stderr, "drover: packet %s: no changes, skipped\n", p.id)
			continue
		}
		todo = append(todo, p)
	}
	if len(todo) == 0 {
		return fail(stderr, 1, "land: no packets with changes to land")
	}
	if o.message != "" && o.commit && len(todo) > 1 {
		return fail(stderr, 2, "land: --message with --commit is ambiguous for %d packets; use --squash or a per-packet commit_message in args.json", len(todo))
	}
	o.packetMsg = readPacketCommitMessages(runDir)
	// Every diff, snapshot and merge-base below uses the packet's own base
	// commit. The target's ancestry is checked against the packets' own bases,
	// never the run's pinned HEAD, which no packet need have been cut from: a
	// target holding every packet base as an ancestor is then never refused
	// for the pin's sake. The reported base stays the one the whole selection
	// started from: the shared base when all packets agree, else the pinned
	// HEAD.
	base := sharedPacketBase(todo, m.baseSHA())
	for _, p := range todo {
		if err := checkout.PreflightWorktree(ctx, p.id, p.worktree, p.baseSHA, p.files); err != nil {
			return fail(stderr, 1, "land: %v", err)
		}
	}
	resolveBase, err := resolveLandBase(ctx, m.Repo, todo, o.into, o.createBranch)
	if err != nil {
		return fail(stderr, 1, "land: %v", err)
	}
	var target *checkout.TargetInfo
	var origIndexTree string
	if m.isDirtyBase() {
		target, origIndexTree, err = resolveDirtyTarget(ctx, m, o.allowDrift)
	} else {
		target, err = checkout.ResolveTarget(ctx, m.Repo, resolveBase, o.into, o.commit, o.squash, o.createBranch, o.allowDrift)
	}
	if err != nil {
		return fail(stderr, 1, "land: %v", err)
	}
	// ResolveTarget checked resolveBase's ancestry; every packet whose own base
	// differs from it gets the same fail-closed rule, and target.Drift keeps
	// the weakest guarantee any of them had (none < fast-forward <
	// diverged-allowed), so no packet composes a 3-way from a base outside the
	// target's history and the reported drift matches what the landing
	// actually did. The checks are order-independent: each one compares a
	// packet base with the fixed target.Head and only ever weakens Drift.
	driftBase := resolveBase
	for _, p := range todo {
		// The ancestry and drift check uses the packet's ROOT base: a composed
		// base is a synthetic commit the target never holds, so comparing the
		// target against it would report false drift for every composed packet.
		packetBase := packetRootBase(p)
		if packetBase == resolveBase {
			continue
		}
		anc, err := checkout.IsAncestor(ctx, m.Repo, packetBase, target.Head)
		if err != nil {
			return fail(stderr, 1, "land: %v", err)
		}
		if !anc {
			if !o.allowDrift {
				return fail(stderr, 1, "land: packet %s base %s diverged from target %s (pass --allow-drift to compose anyway)",
					p.id, shortSHA(packetBase), shortSHA(target.Head))
			}
			target.Drift = "diverged-allowed"
			continue
		}
		if packetBase != target.Head && target.Drift == "none" {
			target.Drift, driftBase = "fast-forward", packetBase
		}
	}
	if target.Drift == "fast-forward" {
		fmt.Fprintf(stderr, "drover: target advanced from base %s; composing 3-way\n", shortSHA(driftBase))
	}
	o.progressf("planning %d packet(s) onto %s...", len(todo), target.Ref)
	plan, err := composeLand(ctx, m, target, todo, o, runID)
	if err != nil {
		return fail(stderr, 1, "land: %v", err)
	}
	if target.Current {
		if err := checkTargetCollisions(ctx, m, target, plan.finalTree); err != nil {
			return fail(stderr, 1, "land: %v", err)
		}
	}
	lacksTreeOID := slices.ContainsFunc(todo, func(p landPacket) bool { return p.verify == nil || p.verify.TreeOID == "" })
	// A composed packet lands its composed chain's sibling changes too, whose
	// receipts this landing never re-snapshotted: combined verification must
	// re-run the union of the composed checks over the whole composed tree.
	hasComposed := slices.ContainsFunc(todo, func(p landPacket) bool { return len(p.covered) > 0 })
	runVerify := o.verify || (!o.noVerify && (len(todo) > 1 || target.Head != base || lacksTreeOID || hasComposed))
	mode := "uncommitted"
	if o.squash {
		mode = "squash"
	} else if target.CommitMode {
		mode = "commit"
	}
	// A dirty-base landing never moves a ref, so the head it reports is the
	// checked-out ref's real HEAD; its base stays the snapshot commit the
	// delta was composed from.
	reportedHead := target.Head
	if target.DirtyDelta {
		reportedHead = m.Pin.Head
	}
	if o.dryRun {
		return printLandResult(stdout, runID, target.Ref, reportedHead, base, target.Drift, mode, runVerify, true, todo, plan.perPacket, nil, o.jsonOut)
	}
	if runVerify {
		if err := combinedVerify(ctx, m, plan.finalCommit, todo, o); err != nil {
			return fail(stderr, 1, "land: combined verify: %v", err)
		}
	}
	now := time.Now().UTC().Format(time.RFC3339Nano)
	// A composed landing lands its siblings' changes too, so their packet
	// identities go into the pending intent as well: a crash reconciliation
	// then marks every covered source landed, not just the selected packet.
	entries := landedEntries(todo, landed)
	pendingPackets := make([]pendingPacket, len(entries))
	for i, e := range entries {
		pendingPackets[i] = pendingPacket{PacketID: e.packetID, CallPath: e.callPath, HerderRunID: e.runRef}
	}
	// A dirty-delta landing's delta is taken against the run's snapshot
	// commit, not against HEAD, so OldOID records the tree the delta started
	// from and a later reconciliation recomputes the very same delta.
	oldOID := target.Head
	var prepared *checkout.PreparedDirtyDelta
	if target.DirtyDelta {
		oldOID = m.BaseCommit
		if err := writePendingLandPack(ctx, m.Repo, runDir, oldOID, plan.finalCommit); err != nil {
			return fail(stderr, 1, "land: %v", err)
		}
		// The delta is materialized into a scratch directory before the final
		// revalidation below: the slow staging work is what verification
		// opens the window for, so it has to finish BEFORE the proof that the
		// checkout is still the snapshot it was computed from holds, not
		// after. Nothing in the checkout is touched here; a refusal just
		// drops the pack this attempt wrote.
		prepared, err = checkout.PrepareDirtyDelta(ctx, m.Repo, target.Head, plan.finalTree)
		if err != nil {
			removePendingLandPack(runDir)
			return fail(stderr, 1, "land: %v", err)
		}
		defer prepared.Close()
	}
	if err := revalidateLandTarget(ctx, m, target, origIndexTree, plan.finalTree); err != nil {
		if target.DirtyDelta {
			removePendingLandPack(runDir)
		}
		return fail(stderr, 1, "land: %v", err)
	}
	pending := landedRecord{Status: "pending", TargetRef: target.Ref, OldOID: oldOID, PlannedCommit: plan.finalCommit,
		PendingPackets: pendingPackets, CommitMode: target.CommitMode, LandedAt: now, TreeOID: plan.finalTree,
		DirtyDelta: target.DirtyDelta}
	if err := writeLanded(runDir, append(landed, pending)); err != nil {
		return fail(stderr, 1, "land: writing landed.json: %v", err)
	}
	o.progressf("updating %s...", target.Ref)
	switch {
	case target.DirtyDelta:
		// revalidateLandTarget has just proved the pin, an unchanged index
		// tree and an unchanged working-tree snapshot, and re-checked the
		// dirty-delta collisions — the paths PrepareDirtyDelta validated
		// (including whether a directory is replaceable) are still the ones
		// on disk.
		err = prepared.Apply()
	case !target.CommitMode:
		err = checkout.MaterializeUncommitted(ctx, m.Repo, target.Head, plan.finalTree)
	case !target.Current:
		err = checkout.UpdateRefCAS(ctx, m.Repo, target.Ref, plan.finalCommit, target.CasOld)
	default:
		err = checkout.MergeFFOnly(ctx, m.Repo, plan.finalCommit)
	}
	if err != nil {
		return fail(stderr, 1, "land: %v", err)
	}
	// The dirty landing's postcondition: the delta between the snapshot commit
	// and the composed tree is exactly what the checkout now carries, and its
	// index is the one it started with. A whole-tree re-snapshot here would
	// fail a landing that applied its delta perfectly whenever the packet
	// itself moved .gitignore: `git add -A` would then reclassify files the
	// landing never touched.
	if target.DirtyDelta {
		ok, err := checkout.VerifyDirtyDeltaApplied(ctx, m.Repo, m.BaseCommit, plan.finalTree)
		if err != nil {
			return fail(stderr, 1, "land: %v", err)
		}
		if !ok {
			return fail(stderr, 1, "land: postcondition failed: checkout does not carry the delta to composed tree %s", plan.finalTree)
		}
		if got, err := checkout.IndexTree(ctx, m.Repo); err != nil {
			return fail(stderr, 1, "land: %v", err)
		} else if got != origIndexTree {
			return fail(stderr, 1, "land: postcondition failed: index tree %s, want %s", got, origIndexTree)
		}
	}
	finalized := make([]landedRecord, 0, len(landed)+len(entries))
	for _, r := range landed {
		if r.Status != "pending" {
			finalized = append(finalized, r)
		}
	}
	for _, e := range entries {
		finalized = append(finalized, landedRecord{PacketID: e.packetID, CallPath: e.callPath, HerderRunID: e.runRef,
			Commit: plan.perPacket[e.packetIdx], TargetRef: target.Ref, LandedAt: now, Status: "landed", TreeOID: e.treeOID})
	}
	if err := writeLanded(runDir, finalized); err != nil {
		return fail(stderr, 1, "land: writing landed.json: %v", err)
	}
	if target.DirtyDelta {
		removePendingLandPack(runDir)
	}
	var cleaned []string
	if o.clean {
		cleaned = cleanLanded(ctx, m, todo, o)
	}
	return printLandResult(stdout, runID, target.Ref, reportedHead, base, target.Drift, mode, runVerify, false, todo, plan.perPacket, cleaned, o.jsonOut)
}

// printLandResult renders the landing plan (dryRun) or summary, as JSON when
// jsonOut is set. commits and cleaned are always lists, never null.
func printLandResult(stdout io.Writer, runID, targetRef, targetHead, base, drift, mode string, runVerify, dryRun bool, todo []landPacket, perPacket, cleaned []string, jsonOut bool) int {
	ids := make([]string, len(todo))
	// packets lists the selected packet ids; commits is the deduplicated list
	// of landing commits — a composed group of packets sharing one base lands
	// under ONE commit, so repeating it per packet would misreport the history.
	commits := []string{}
	seenCommit := map[string]bool{}
	for i, p := range todo {
		ids[i] = p.id
		if perPacket[i] != "" && !seenCommit[perPacket[i]] {
			seenCommit[perPacket[i]] = true
			commits = append(commits, perPacket[i])
		}
	}
	if cleaned == nil {
		cleaned = []string{}
	}
	if jsonOut {
		out := map[string]any{"run_id": runID, "packets": ids, "commits": commits, "target_ref": targetRef,
			"target_head": targetHead, "base": base, "drift": drift, "mode": mode,
			"combined_verify": runVerify, "cleaned": cleaned, "dry_run": dryRun}
		data, err := json.Marshal(out)
		if err != nil {
			return 1
		}
		fmt.Fprintln(stdout, string(data))
		return 0
	}
	kind := "landed"
	if dryRun {
		kind = "dry-run"
	}
	fmt.Fprintf(stdout, "drover: %s %d packet(s) from run %s onto %s (%s, drift %s)\n", kind, len(todo), runID, targetRef, mode, drift)
	for i, p := range todo {
		line := fmt.Sprintf("  %s: %d file(s)", p.id, len(p.files))
		if perPacket[i] != "" {
			line += " commit " + shortSHA(perPacket[i])
		}
		fmt.Fprintln(stdout, line)
	}
	verify := "skipped (trusted receipts)"
	if runVerify {
		verify = "passed"
		if dryRun {
			verify = "would run"
		}
	} else if dryRun {
		verify = "would not run"
	}
	fmt.Fprintf(stdout, "  combined verify: %s\n", verify)
	if len(cleaned) > 0 {
		fmt.Fprintf(stdout, "  cleaned: %s\n", strings.Join(cleaned, ", "))
	}
	return 0
}

// resolveDirtyTarget validates the landing target of a dirty-base run and
// returns the target plus the index tree the delta must leave untouched. The
// target is the checkout itself: a dirty landing never moves a ref, so its
// identity is the run's pin (HEAD plus the dirty state the snapshot was taken
// from), re-verified here and again right before materializing. Drift is
// refused outright: the composed tree only applies cleanly onto the tree it
// was composed from.
func resolveDirtyTarget(ctx context.Context, m *meta, allowDrift bool) (*checkout.TargetInfo, string, error) {
	if allowDrift {
		return nil, "", fmt.Errorf("--allow-drift is not supported for a dirty-base run: the landing only applies onto the checkout it was snapshotted from")
	}
	curBranch, err := checkout.CurrentBranch(ctx, m.Repo)
	if err != nil {
		return nil, "", err
	}
	if err := checkout.Verify(ctx, m.Repo, m.Pin); err != nil {
		return nil, "", err
	}
	if err := verifyDirtyTree(ctx, m); err != nil {
		return nil, "", err
	}
	indexTree, err := checkout.IndexTree(ctx, m.Repo)
	if err != nil {
		return nil, "", err
	}
	t := &checkout.TargetInfo{Ref: "HEAD", CurBranch: curBranch, Head: m.baseSHA(),
		Current: true, CommitMode: false, Drift: "none", DirtyDelta: true}
	if curBranch != "" {
		t.Ref = "refs/heads/" + curBranch
	}
	return t, indexTree, nil
}

// verifyDirtyTree re-snapshots the whole working tree and requires it to be
// exactly the tree the run's delta was composed from. checkout.Pin hashes the
// tracked diff and untracked content, but not an untracked file's mode or
// type, so a `chmod +x` or a file swapped for a symlink would move the
// composed tree without moving the pin; comparing the tree catches it.
func verifyDirtyTree(ctx context.Context, m *meta) error {
	want, err := checkout.TreeOID(ctx, m.Repo, m.BaseCommit)
	if err != nil {
		return err
	}
	live, err := checkout.SnapshotWorkingTree(ctx, m.Repo, m.Pin.Head)
	if err != nil {
		return err
	}
	if live != want {
		return fmt.Errorf("checkout changed: working tree %s, want the snapshot tree %s; refusing", live, want)
	}
	return nil
}

// checkTargetCollisions applies the collision rule the target's landing mode
// needs: a dirty-delta landing may not write over a staged or ignored path,
// while a clean one may not write over any untracked or ignored file.
func checkTargetCollisions(ctx context.Context, m *meta, target *checkout.TargetInfo, finalTree string) error {
	if target.DirtyDelta {
		return checkout.CheckDirtyDeltaCollisions(ctx, m.Repo, target.Head, finalTree)
	}
	return checkout.CheckCollisions(ctx, m.Repo, target.Head, finalTree)
}

// writePendingLandPack stores the composed commit beside the run before a
// dirty-delta landing mutates the working tree. The composed commit is
// unreferenced, so a `git gc --prune=now` between a crash and the
// reconciliation would take the very tree the landing's postcondition compares
// against; the pack is what lets reconciliation restore it.
func writePendingLandPack(ctx context.Context, repo, runDir, snapshot, commit string) error {
	pack, err := checkout.PackCommitRange(ctx, repo, snapshot, commit)
	if err != nil {
		return err
	}
	return atomicfile.Write(pendingLandPackPath(runDir), pack, 0o600)
}

// revalidateLandTarget re-checks the target immediately before the pending
// record is written and the delta applied: closing the TOCTOU window that
// combined verification opens. A dirty-base target re-verifies the run's pin
// and that the index tree is still the one the landing leaves alone.
func revalidateLandTarget(ctx context.Context, m *meta, target *checkout.TargetInfo, origIndexTree, finalTree string) error {
	if !target.DirtyDelta {
		return checkout.RevalidateTarget(ctx, m.Repo, target.Ref, target.Head, target.CurBranch,
			target.Current, target.CommitMode, false, target.CasOld, finalTree)
	}
	if err := checkout.Verify(ctx, m.Repo, m.Pin); err != nil {
		return err
	}
	if err := verifyDirtyTree(ctx, m); err != nil {
		return err
	}
	if idx, err := checkout.IndexTree(ctx, m.Repo); err != nil {
		return err
	} else if idx != origIndexTree {
		return fmt.Errorf("index tree moved from %s to %s during verification; refusing", origIndexTree, idx)
	}
	if err := checkout.CheckDirtyDeltaCollisions(ctx, m.Repo, target.Head, finalTree); err != nil {
		return fmt.Errorf("target gained a colliding path during verification: %w", err)
	}
	return checkout.RevalidateTarget(ctx, m.Repo, target.Ref, m.Pin.Head, target.CurBranch,
		target.Current, target.CommitMode, true, target.CasOld, finalTree)
}
