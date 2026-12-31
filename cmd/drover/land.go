package main

import (
	"context"
	"encoding/json"
	"errors"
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

// commitStyle is how a landing publishes the packets it composed: left as an
// uncommitted change in the checkout, one commit per packet (--commit), or one
// combined commit (--squash). The CLI pair is parsed into it once, so no step
// downstream branches on --commit and --squash separately.
type commitStyle uint8

const (
	landUncommitted commitStyle = iota
	landPerPacket
	landSquash
)

// parseCommitStyle reads --commit and --squash into the one style they name.
// Passing both is refused here, at the CLI boundary, so the combination is
// unrepresentable downstream.
func parseCommitStyle(commit, squash bool) (commitStyle, error) {
	switch {
	case commit && squash:
		return landUncommitted, errors.New("--commit and --squash are mutually exclusive")
	case squash:
		return landSquash, nil
	case commit:
		return landPerPacket, nil
	}
	return landUncommitted, nil
}

// mode is the name the landing reports for the style it ran in. --squash names
// its own mode, while a target that commits on its own (--into) reports commit
// even without --commit.
func (c commitStyle) mode(target *checkout.TargetInfo) string {
	switch c {
	case landSquash:
		return "squash"
	case landPerPacket:
		return "commit"
	case landUncommitted:
		if target.Mode.Commits() {
			return "commit"
		}
		return "uncommitted"
	}
	return "uncommitted"
}

// perPacketCommits reports whether each packet gets its own landing commit:
// --commit always does, --squash never does, and a plain landing commits only
// because the target it was resolved onto commits on its own.
func (c commitStyle) perPacketCommits(target *checkout.TargetInfo) bool {
	switch c {
	case landPerPacket:
		return true
	case landSquash:
		return false
	case landUncommitted:
		return target.Mode.Commits()
	}
	return false
}

// verifyPolicy is whether the landing re-runs the combined verification: always
// (--verify), never (--no-verify), or only when the run's own receipts no
// longer cover what is being landed (auto).
type verifyPolicy uint8

const (
	verifyAuto verifyPolicy = iota
	verifyAlways
	verifyNever
)

// decide applies the policy to whether the landing needs its own verification.
func (p verifyPolicy) decide(needed bool) bool {
	switch p {
	case verifyAlways:
		return true
	case verifyNever:
		return false
	case verifyAuto:
		return needed
	}
	return needed
}

// parseVerifyPolicy reads --verify and --no-verify into the one policy they
// name; both at once is refused at this boundary.
func parseVerifyPolicy(verify, noVerify bool) (verifyPolicy, error) {
	switch {
	case verify && noVerify:
		return verifyAuto, errors.New("--verify and --no-verify are mutually exclusive")
	case verify:
		return verifyAlways, nil
	case noVerify:
		return verifyNever, nil
	}
	return verifyAuto, nil
}

type landOpts struct {
	packets                   []string
	into                      string
	style                     commitStyle
	createBranch              bool
	verify                    verifyPolicy
	clean, dryRun, allowDrift bool
	jsonOut                   bool
	message                   string
	packetMsg                 map[string]string // args.json per-packet commit_message overrides
	stderr                    io.Writer
}

// validate refuses the flag combinations the parsed opts still admit.
func (o landOpts) validate() error {
	if o.createBranch && o.into == "" {
		return errors.New("--create-branch requires --into <branch>")
	}
	if o.message == "" {
		return nil
	}
	if strings.TrimSpace(o.message) == "" {
		return errors.New("--message must not be blank")
	}
	if o.style == landUncommitted {
		return errors.New("--message requires --commit or --squash")
	}
	return nil
}

// progressf emits one single-line progress message to stderr unless --json was
// requested, so machine output stays spotless on both streams.
func (o landOpts) progressf(format string, args ...any) {
	if o.jsonOut {
		return
	}
	fmt.Fprintf(o.stderr, "drover land: "+format+"\n", args...)
}

// usageRefusal is a planning refusal the operator's own flags caused, so the
// landing reports it with the CLI usage exit code rather than the run's.
type usageRefusal struct{ msg string }

func (e *usageRefusal) Error() string { return e.msg }

func cmdLand(args []string, stdout, stderr io.Writer) int {
	var cli landCLI
	if code := parseCommandArgs("land", args, &cli, stdout, stderr); code >= 0 {
		return code
	}
	if !validRunID(cli.Run) {
		return fail(stderr, 2, "land: invalid run ID %q: want a single clean path segment", cli.Run)
	}
	style, err := parseCommitStyle(cli.Commit, cli.Squash)
	if err != nil {
		return fail(stderr, 2, "land: %v", err)
	}
	verify, err := parseVerifyPolicy(cli.Verify, cli.NoVerify)
	if err != nil {
		return fail(stderr, 2, "land: %v", err)
	}
	o := landOpts{packets: cli.Packet, into: cli.Into, style: style, createBranch: cli.CreateBranch,
		verify: verify, clean: cli.Clean, dryRun: cli.DryRun, allowDrift: cli.AllowDrift,
		jsonOut: cli.JSON, message: cli.Message, stderr: stderr}
	if err := o.validate(); err != nil {
		return fail(stderr, 2, "land: %v", err)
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
	if m.isDirtyBase() && (o.style != landUncommitted || o.into != "") {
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

// landRun is one planned landing: the selection, the resolution and the
// composition planLand decided, which executeLand then publishes.
type landRun struct {
	runID, runDir, base, mode, reportedHead string
	target                                  *checkout.TargetInfo
	todo                                    []landPacket
	composed                                *landPlan
	landed                                  landedIndex
	entries                                 []landedEntry
	origIndexTree                           string
	runVerify                               bool
}

// result is the landing as printLandResult renders it, in the dry-run or the
// finished shape.
func (r *landRun) result(dryRun bool, cleaned []string) landResult {
	return landResult{runID: r.runID, targetRef: r.target.Ref, targetHead: r.reportedHead, base: r.base,
		mode: r.mode, drift: r.target.Drift.String(), runVerify: r.runVerify, dryRun: dryRun,
		todo: r.todo, perPacket: r.composed.perPacket, cleaned: cleaned}
}

// runLand plans the landing and, unless --dry-run asked for the plan alone,
// materializes it. Planning happens entirely in the object database, so every
// refusal leaves the target untouched.
func runLand(ctx context.Context, m *meta, runDir, runID string, o landOpts, stdout, stderr io.Writer) int {
	run, err := planLand(ctx, m, runDir, runID, o)
	if err != nil {
		var refusal *usageRefusal
		if errors.As(err, &refusal) {
			return fail(stderr, 2, "%v", refusal)
		}
		return fail(stderr, 1, "%v", err)
	}
	if o.dryRun {
		return printLandResult(stdout, run.result(true, nil), o.jsonOut)
	}
	return executeLand(ctx, m, o, run, stdout, stderr)
}

// planLand selects, preflights, composes and classifies the landing: everything
// that decides what would be written, before anything is written.
func planLand(ctx context.Context, m *meta, runDir, runID string, o landOpts) (*landRun, error) {
	todo, landedIdx, err := selectLanding(ctx, m, runDir, o)
	if err != nil {
		return nil, err
	}
	if o.message != "" && o.style == landPerPacket && len(todo) > 1 {
		return nil, &usageRefusal{msg: fmt.Sprintf("land: --message with --commit is ambiguous for %d packets; use --squash or a per-packet commit_message in args.json", len(todo))}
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
			return nil, fmt.Errorf("land: %w", err)
		}
	}
	resolveBase, err := resolveLandBase(ctx, m.Repo, todo, o.into, o.createBranch)
	if err != nil {
		return nil, fmt.Errorf("land: %w", err)
	}
	target, origIndexTree, err := resolveLandTarget(ctx, m, o, resolveBase)
	if err != nil {
		return nil, fmt.Errorf("land: %w", err)
	}
	if err := driftTarget(ctx, m, target, todo, resolveBase, o.allowDrift, o.stderr); err != nil {
		return nil, err
	}
	o.progressf("planning %d packet(s) onto %s...", len(todo), target.Ref)
	composed, err := composeLand(ctx, m, target, todo, o, runID)
	if err != nil {
		return nil, fmt.Errorf("land: %w", err)
	}
	if err := checkTargetCollisions(ctx, m, target, composed.finalTree); err != nil {
		return nil, fmt.Errorf("land: %w", err)
	}
	run := &landRun{runID: runID, runDir: runDir, base: base, target: target, todo: todo,
		composed: composed, landed: landedIdx, origIndexTree: origIndexTree, mode: o.style.mode(target)}
	// A dirty-base landing never moves a ref, so the head it reports is the
	// checked-out ref's real HEAD; its base stays the snapshot commit the
	// delta was composed from.
	run.reportedHead = target.Head
	if target.Mode == checkout.ModeDirtyDelta {
		run.reportedHead = m.Pin.Head
	}
	run.runVerify = o.verify.decide(needsCombinedVerify(todo, target.Head != base))
	// A composed landing lands its siblings' changes too, so their packet
	// identities go into the pending intent and the landed rows as well: a
	// crash reconciliation then marks every covered source landed, not just the
	// selected packet.
	run.entries = landedEntries(todo, run.landed)
	return run, nil
}

// selectLanding reads the run, reconciles a crashed landing, loads the
// composition DAG and selects the packets to land, then restores every composed
// base the selection composes from and drops the packets with nothing to land:
// everything the plan decides before it looks at the target at all.
func selectLanding(ctx context.Context, m *meta, runDir string, o landOpts) (todo []landPacket, landed landedIndex, err error) {
	states, err := engine.ReadState(runDir)
	if err != nil {
		return nil, landedIndex{}, err
	}
	recs, err := readLanded(runDir)
	if err != nil {
		return nil, landedIndex{}, err
	}
	// A dirty-base run's snapshot commit is unreferenced, so a `git gc
	// --prune=now` since the run took it: restore it from the run's pack
	// before the reconciliation, selection or composition reads it.
	if err := ensureSnapshotCommit(ctx, m, runDir); err != nil {
		return nil, landedIndex{}, fmt.Errorf("land: %w", err)
	}
	if recs, err = reconcilePending(ctx, m, runDir, recs, o.dryRun, o.stderr); err != nil {
		return nil, landedIndex{}, err
	}
	// The reconciled records are the one index every rule after this reads: it
	// holds only landed rows, so nothing downstream re-checks a status.
	landed = newLandedIndex(recs)
	// The run's composition DAG: the compose_tree() results a landing may read
	// as packet bases, re-derived from the journal. A corrupt sidecar, a
	// record whose key does not reproduce, or a source the journal does not
	// support refuses the landing before anything else reads them.
	dag, err := loadComposeDAG(runDir, m, states)
	if err != nil {
		return nil, landedIndex{}, err
	}
	sel, err := selectPackets(m, runDir, states, landed, o.packets, dag)
	if err != nil {
		return nil, landedIndex{}, fmt.Errorf("land: %w", err)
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
			return nil, landedIndex{}, err
		}
	}
	for _, p := range sel {
		// A composed packet lands its siblings' changes too, so it is never
		// "no changes" merely because its own file list is empty.
		if len(p.files) == 0 && !p.hasCoveredChanges() {
			fmt.Fprintf(o.stderr, "drover: packet %s: no changes, skipped\n", p.id)
			continue
		}
		todo = append(todo, p)
	}
	if len(todo) == 0 {
		return nil, landedIndex{}, errors.New("land: no packets with changes to land")
	}
	return todo, landed, nil
}

// needsCombinedVerify reports whether the landing has to re-run verification
// over its own composed tree: several packets, a target that moved off the base
// and a composed packet (whose siblings' receipts this landing never
// re-snapshotted) each do, as does a receipt with no content binding.
func needsCombinedVerify(todo []landPacket, drifted bool) bool {
	if len(todo) > 1 || drifted {
		return true
	}
	for _, p := range todo {
		if p.verify == nil || p.verify.TreeOID == "" || len(p.covered) > 0 {
			return true
		}
	}
	return false
}

// executeLand verifies, materializes and records a planned landing, then cleans
// the landed worktrees when --clean was passed.
func executeLand(ctx context.Context, m *meta, o landOpts, run *landRun, stdout, stderr io.Writer) int {
	if run.runVerify {
		if err := combinedVerify(ctx, m, run.composed.finalCommit, run.todo, o); err != nil {
			return fail(stderr, 1, "land: combined verify: %v", err)
		}
	}
	prepared, code := prepareDirtyDelta(ctx, m, run, stderr)
	if code >= 0 {
		return code
	}
	if prepared != nil {
		defer prepared.Close()
	}
	if err := publishLanding(ctx, m, o, run, prepared); err != nil {
		return fail(stderr, 1, "land: %v", err)
	}
	run.dropPendingPack()
	var cleaned []string
	if o.clean {
		cleaned = cleanLanded(ctx, m, run.todo, o)
	}
	return printLandResult(stdout, run.result(false, cleaned), o.jsonOut)
}

// publishLanding is the irreversible half of a landing: revalidate the target
// once more, record the pending intent, publish the composed tree the way the
// target's mode says, prove the dirty-delta postcondition and finalize
// landed.json. Every refusal before the pending record leaves the target as it
// was.
func publishLanding(ctx context.Context, m *meta, o landOpts, run *landRun, prepared *checkout.PreparedDirtyDelta) error {
	target, composed := run.target, run.composed
	now := time.Now().UTC().Format(time.RFC3339Nano)
	dirtyDelta := target.Mode == checkout.ModeDirtyDelta
	// A dirty-delta landing's delta is taken against the run's snapshot
	// commit, not against HEAD, so OldOID records the tree the delta started
	// from and a later reconciliation recomputes the very same delta.
	oldOID := target.Head
	if dirtyDelta {
		oldOID = m.BaseCommit
	}
	if err := revalidateLandTarget(ctx, m, target, run.origIndexTree, composed.finalTree); err != nil {
		// The target moved before anything was written: the pack this attempt
		// staged proves nothing and is dropped, while every failure after the
		// pending record below leaves it for the reconciliation.
		run.dropPendingPack()
		return err
	}
	pending := landedRecord{Status: "pending", TargetRef: target.Ref, OldOID: oldOID, PlannedCommit: composed.finalCommit,
		PendingPackets: pendingPacketsOf(run.entries), CommitMode: target.Mode.Commits(), LandedAt: now,
		TreeOID: composed.finalTree, DirtyDelta: dirtyDelta}
	if err := writeLanded(run.runDir, append(slices.Clone(run.landed.recs), pending)); err != nil {
		return fmt.Errorf("land: writing landed.json: %w", err)
	}
	o.progressf("updating %s...", target.Ref)
	if err := materializeLand(ctx, m, target, run, prepared); err != nil {
		return err
	}
	if err := dirtyLandingPostcondition(ctx, m, run, dirtyDelta); err != nil {
		return err
	}
	return finalizeLanded(run, now)
}

// prepareDirtyDelta writes the pending pack and stages a dirty-delta landing's
// delta before the final revalidation: the slow staging work is what
// verification opens the window for, so it has to finish BEFORE the proof that
// the checkout is still the snapshot it was computed from holds, not after.
// Nothing in the checkout is touched here; a refusal just drops the pack this
// attempt wrote. The returned code is -1 when the landing may proceed.
func prepareDirtyDelta(ctx context.Context, m *meta, run *landRun, stderr io.Writer) (*checkout.PreparedDirtyDelta, int) {
	if run.target.Mode != checkout.ModeDirtyDelta {
		return nil, -1
	}
	if err := writePendingLandPack(ctx, m.Repo, run.runDir, m.BaseCommit, run.composed.finalCommit); err != nil {
		return nil, fail(stderr, 1, "land: %v", err)
	}
	prepared, err := checkout.PrepareDirtyDelta(ctx, m.Repo, run.target.Head, run.composed.finalTree)
	if err != nil {
		removePendingLandPack(run.runDir)
		return nil, fail(stderr, 1, "land: %v", err)
	}
	return prepared, -1
}

// pendingPacketsOf projects the landed entries into the pending intent record
// the reconciliation expands after a crash.
func pendingPacketsOf(entries []landedEntry) []pendingPacket {
	out := make([]pendingPacket, len(entries))
	for i, e := range entries {
		out[i] = pendingPacket{PacketID: e.packetID, CallPath: e.callPath, HerderRunID: e.runRef, TreeOID: e.treeOID}
	}
	return out
}

// finalizeLanded rewrites landed.json with every packet the landing recorded as
// landed, replacing the pending intent the materialization was recorded with.
func finalizeLanded(run *landRun, now string) error {
	target, composed := run.target, run.composed
	finalized := make([]landedRecord, 0, len(run.landed.recs)+len(run.entries))
	finalized = append(finalized, run.landed.recs...)
	for _, e := range run.entries {
		finalized = append(finalized, landedRecord{PacketID: e.packetID, CallPath: e.callPath, HerderRunID: e.runRef,
			Commit: composed.perPacket[e.packetIdx], TargetRef: target.Ref, LandedAt: now, Status: "landed", TreeOID: e.treeOID})
	}
	if err := writeLanded(run.runDir, finalized); err != nil {
		return fmt.Errorf("land: writing landed.json: %w", err)
	}
	return nil
}

// dropPendingPack removes the pending pack a dirty-delta landing wrote, leaving
// a clean landing's run directory alone.
func (r *landRun) dropPendingPack() {
	if r.target.Mode == checkout.ModeDirtyDelta {
		removePendingLandPack(r.runDir)
	}
}

// materializeLand publishes the composed tree the way the target's mode says,
// which is the one write the landing cannot undo.
func materializeLand(ctx context.Context, m *meta, target *checkout.TargetInfo, run *landRun, prepared *checkout.PreparedDirtyDelta) error {
	switch target.Mode {
	case checkout.ModeDirtyDelta:
		// revalidateLandTarget has just proved the pin, an unchanged index
		// tree and an unchanged working-tree snapshot, and re-checked the
		// dirty-delta collisions — the paths PrepareDirtyDelta validated
		// (including whether a directory is replaceable) are still the ones
		// on disk.
		return prepared.Apply()
	case checkout.ModeUncommitted:
		return checkout.MaterializeUncommitted(ctx, m.Repo, target.Head, run.composed.finalTree)
	case checkout.ModeCommitBranch:
		return checkout.UpdateRefCAS(ctx, m.Repo, target.Ref, run.composed.finalCommit, target.CasOld)
	case checkout.ModeCommitCurrent:
		return checkout.MergeFFOnly(ctx, m.Repo, run.composed.finalCommit)
	}
	return nil
}

// dirtyLandingPostcondition proves a dirty-delta landing left exactly the delta
// it composed on the checkout and the index it started with. The delta between
// the snapshot commit and the composed tree is what the checkout must now
// carry, and its index must be untouched: a whole-tree re-snapshot here would
// fail a landing that applied its delta perfectly whenever the packet itself
// moved .gitignore — `git add -A` would then reclassify files the landing never
// touched.
func dirtyLandingPostcondition(ctx context.Context, m *meta, run *landRun, dirtyDelta bool) error {
	if !dirtyDelta {
		return nil
	}
	ok, err := checkout.VerifyDirtyDeltaApplied(ctx, m.Repo, m.BaseCommit, run.composed.finalTree)
	if err != nil {
		return err
	}
	if !ok {
		return fmt.Errorf("postcondition failed: checkout does not carry the delta to composed tree %s", run.composed.finalTree)
	}
	if got, err := checkout.IndexTree(ctx, m.Repo); err != nil {
		return err
	} else if got != run.origIndexTree {
		return fmt.Errorf("postcondition failed: index tree %s, want %s", got, run.origIndexTree)
	}
	return nil
}

// landResult is everything a landing reports, in the one shape a dry run and a
// finished landing both render.
type landResult struct {
	runID, targetRef, targetHead, base, mode, drift string
	runVerify, dryRun                               bool
	todo                                            []landPacket
	perPacket, cleaned                              []string
}

// printLandResult renders the landing plan (dryRun) or summary, as JSON when
// jsonOut is set. commits and cleaned are always lists, never null.
func printLandResult(stdout io.Writer, res landResult, jsonOut bool) int {
	ids := make([]string, len(res.todo))
	commits := []string{}
	for i, p := range res.todo {
		ids[i] = p.id
		if res.perPacket[i] != "" {
			commits = append(commits, res.perPacket[i])
		}
	}
	cleaned := res.cleaned
	if cleaned == nil {
		cleaned = []string{}
	}
	if jsonOut {
		out := map[string]any{"run_id": res.runID, "packets": ids, "commits": commits, "target_ref": res.targetRef,
			"target_head": res.targetHead, "base": res.base, "drift": res.drift, "mode": res.mode,
			"combined_verify": res.runVerify, "cleaned": cleaned, "dry_run": res.dryRun}
		data, err := json.Marshal(out)
		if err != nil {
			return 1
		}
		fmt.Fprintln(stdout, string(data))
		return 0
	}
	kind := "landed"
	if res.dryRun {
		kind = "dry-run"
	}
	fmt.Fprintf(stdout, "drover: %s %d packet(s) from run %s onto %s (%s, drift %s)\n", kind, len(res.todo), res.runID, res.targetRef, res.mode, res.drift)
	for i, p := range res.todo {
		line := fmt.Sprintf("  %s: %d file(s)", p.id, len(p.files))
		if res.perPacket[i] != "" {
			line += " commit " + shortSHA(res.perPacket[i])
		}
		fmt.Fprintln(stdout, line)
	}
	verify := "skipped (trusted receipts)"
	if res.runVerify {
		verify = "passed"
		if res.dryRun {
			verify = "would run"
		}
	} else if res.dryRun {
		verify = "would not run"
	}
	fmt.Fprintf(stdout, "  combined verify: %s\n", verify)
	if len(cleaned) > 0 {
		fmt.Fprintf(stdout, "  cleaned: %s\n", strings.Join(cleaned, ", "))
	}
	return 0
}

// resolveLandTarget resolves the landing destination: the run's own checkout for
// a dirty-base run, else the --into contract checkout.ResolveTarget validates.
func resolveLandTarget(ctx context.Context, m *meta, o landOpts, resolveBase string) (*checkout.TargetInfo, string, error) {
	if m.isDirtyBase() {
		return resolveDirtyTarget(ctx, m, o.allowDrift)
	}
	target, err := checkout.ResolveTarget(ctx, m.Repo, resolveBase, o.into, o.style == landPerPacket,
		o.style == landSquash, o.createBranch, o.allowDrift)
	return target, "", err
}

// driftTarget extends the drift ResolveTarget classified from the shared base to
// every packet's own base: a packet base outside the target's history refuses
// unless --allow-drift was passed, and target.Drift keeps the weakest guarantee
// any packet had (none < fast-forward < diverged-allowed), so no packet composes
// a 3-way from a base outside the target's history and the reported drift
// matches what the landing actually did. The checks are order-independent: each
// compares a packet base with the fixed target.Head and only ever weakens Drift.
func driftTarget(ctx context.Context, m *meta, target *checkout.TargetInfo, todo []landPacket, resolveBase string, allowDrift bool, stderr io.Writer) error {
	driftBase := resolveBase
	for _, p := range todo {
		// The ancestry and drift check uses the packet's ROOT base: a composed
		// base is a synthetic commit the target never holds, so comparing the
		// target against it would report false drift for every composed packet.
		packetBase := p.rootBase
		if packetBase == resolveBase {
			continue
		}
		drift, err := checkout.DriftOf(ctx, m.Repo, packetBase, target.Head)
		if err != nil {
			return fmt.Errorf("land: %w", err)
		}
		switch drift {
		case checkout.DriftNone:
			// The packet's base IS the target.
		case checkout.DriftFastForward:
			if target.Drift == checkout.DriftNone {
				target.Drift, driftBase = checkout.DriftFastForward, packetBase
			}
		case checkout.DriftDivergedAllowed:
			if !allowDrift {
				return fmt.Errorf("land: packet %s base %s diverged from target %s (pass --allow-drift to compose anyway)",
					p.id, shortSHA(packetBase), shortSHA(target.Head))
			}
			target.Drift = checkout.DriftDivergedAllowed
		}
	}
	if target.Drift == checkout.DriftFastForward {
		fmt.Fprintf(stderr, "drover: target advanced from base %s; composing 3-way\n", shortSHA(driftBase))
	}
	return nil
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
		return nil, "", errors.New("--allow-drift is not supported for a dirty-base run: the landing only applies onto the checkout it was snapshotted from")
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
		Mode: checkout.ModeDirtyDelta, Drift: checkout.DriftNone}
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
// needs: a dirty-delta landing may not write over a staged or ignored path, a
// clean landing onto the checkout may not write over any untracked or ignored
// file, and a branch that is not checked out has no working tree to collide
// with.
func checkTargetCollisions(ctx context.Context, m *meta, target *checkout.TargetInfo, finalTree string) error {
	switch target.Mode {
	case checkout.ModeDirtyDelta:
		return checkout.CheckDirtyDeltaCollisions(ctx, m.Repo, target.Head, finalTree)
	case checkout.ModeUncommitted, checkout.ModeCommitCurrent:
		return checkout.CheckCollisions(ctx, m.Repo, target.Head, finalTree)
	case checkout.ModeCommitBranch:
		return nil
	}
	return nil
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
	if target.Mode != checkout.ModeDirtyDelta {
		return checkout.RevalidateTarget(ctx, m.Repo, target, target.Head, finalTree)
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
	return checkout.RevalidateTarget(ctx, m.Repo, target, m.Pin.Head, finalTree)
}
