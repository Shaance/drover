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
}

func usageLand(w io.Writer) {
	fmt.Fprint(w, `usage:
  drover land <run> [--packet <id>]... [--commit | --squash] [--into <branch>]
      [--create-branch] [--verify | --no-verify] [--clean]
      [--dry-run] [--allow-drift] [--json]

notes:
  Lands verified implement() packets atomically: every packet is snapshotted
  and composed in the object database first, so a conflict or failed check
  leaves the target untouched. Without --packet, all unlanded passing packets
  land; packets touching the same file are refused. The default stages
  uncommitted; --commit lands one commit per packet, --squash one combined.
  --into <branch> implies --commit unless --squash; a missing branch needs
  --create-branch. Untracked and ignored files the composed delta would
  overwrite are refused. Combined verification re-runs the packets' checks on
  the composed result when >1 packet lands, the target drifted, or a receipt
  predates content binding, unless --no-verify. --dry-run only prints the
  plan. --clean runs herder clean per landed packet after success, only when
  the source worktree still matches the landed snapshot.
`)
}

func cmdLand(args []string, stdout, stderr io.Writer) int {
	valueFlags := []string{"packet", "into"}
	boolFlags := []string{"commit", "squash", "create-branch", "verify", "no-verify", "clean", "dry-run", "allow-drift", "json"}
	if helpRequested(args, valueFlags) {
		usageLand(stdout)
		return 0
	}
	pos, vals, err := parseFlags(args, valueFlags, []string{"packet"}, boolFlags)
	if err != nil {
		return fail(stderr, 2, "%v", err)
	}
	if len(pos) != 1 {
		return fail(stderr, 2, "land: want exactly one run ID")
	}
	if !validRunID(pos[0]) {
		return fail(stderr, 2, "land: invalid run ID %q: want a single clean path segment", pos[0])
	}
	b := func(name string) bool { return first(vals, name) == "true" }
	o := landOpts{packets: vals["packet"], into: first(vals, "into"), commit: b("commit"), squash: b("squash"),
		createBranch: b("create-branch"), verify: b("verify"), noVerify: b("no-verify"), clean: b("clean"),
		dryRun: b("dry-run"), allowDrift: b("allow-drift"), jsonOut: b("json")}
	if o.commit && o.squash {
		return fail(stderr, 2, "land: --commit and --squash are mutually exclusive")
	}
	if o.verify && o.noVerify {
		return fail(stderr, 2, "land: --verify and --no-verify are mutually exclusive")
	}
	if o.createBranch && o.into == "" {
		return fail(stderr, 2, "land: --create-branch requires --into <branch>")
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
	runDir := runDirPath(stateDir, pos[0])
	if fi, err := os.Lstat(runDir); err != nil {
		return fail(stderr, 2, "no such run %s", pos[0])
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
	if m.RunID != pos[0] {
		return fail(stderr, 1, "land: run directory records run_id %q, want %q; refusing", m.RunID, pos[0])
	}
	if o.into != "" {
		if err := checkout.CheckRefFormat(context.Background(), m.Repo, o.into); err != nil {
			return fail(stderr, 2, "land: invalid --into branch %q", o.into)
		}
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	return runLand(ctx, m, runDir, pos[0], o, stdout, stderr)
}

// runLand selects, preflights, composes, verifies and materializes the run's
// packets. Everything up to materialization happens in the object database,
// so every refusal leaves the target untouched.
func runLand(ctx context.Context, m *meta, runDir, runID string, o landOpts, stdout, stderr io.Writer) int {
	base := m.Pin.Head
	states, err := engine.ReadState(runDir)
	if err != nil {
		return fail(stderr, 1, "%v", err)
	}
	landed, err := readLanded(runDir)
	if err != nil {
		return fail(stderr, 1, "%v", err)
	}
	if landed, err = reconcilePending(ctx, m, runDir, landed, o.dryRun, stderr); err != nil {
		return fail(stderr, 1, "%v", err)
	}
	sel, err := selectPackets(states, landed, o.packets)
	if err != nil {
		return fail(stderr, 1, "land: %v", err)
	}
	var todo []landPacket
	for _, p := range sel {
		if len(p.files) == 0 {
			fmt.Fprintf(stderr, "drover: packet %s: no changes, skipped\n", p.id)
			continue
		}
		todo = append(todo, p)
	}
	if len(todo) == 0 {
		return fail(stderr, 1, "land: no packets with changes to land")
	}
	for _, p := range todo {
		if err := checkout.PreflightWorktree(ctx, p.id, p.worktree, base, p.files); err != nil {
			return fail(stderr, 1, "land: %v", err)
		}
	}
	target, err := checkout.ResolveTarget(ctx, m.Repo, base, o.into, o.commit, o.squash, o.createBranch, o.allowDrift)
	if err != nil {
		return fail(stderr, 1, "land: %v", err)
	}
	if target.Drift == "fast-forward" {
		fmt.Fprintf(stderr, "drover: target advanced from base %s; composing 3-way\n", shortSHA(base))
	}
	plan, err := composeLand(ctx, m, base, target, todo, o, runID)
	if err != nil {
		return fail(stderr, 1, "land: %v", err)
	}
	if target.Current {
		if err := checkout.CheckCollisions(ctx, m.Repo, target.Head, plan.finalTree); err != nil {
			return fail(stderr, 1, "land: %v", err)
		}
	}
	lacksTreeOID := slices.ContainsFunc(todo, func(p landPacket) bool { return p.verify == nil || p.verify.TreeOID == "" })
	runVerify := o.verify || (!o.noVerify && (len(todo) > 1 || target.Head != base || lacksTreeOID))
	mode := "uncommitted"
	if o.squash {
		mode = "squash"
	} else if target.CommitMode {
		mode = "commit"
	}
	if o.dryRun {
		return printLandResult(stdout, runID, target.Ref, target.Head, base, target.Drift, mode, runVerify, true, todo, plan.perPacket, nil, o.jsonOut)
	}
	if runVerify {
		if err := combinedVerify(ctx, m, plan.finalCommit, todo); err != nil {
			return fail(stderr, 1, "land: combined verify: %v", err)
		}
	}
	if err := checkout.RevalidateTarget(ctx, m.Repo, target.Ref, target.Head, target.CurBranch, target.Current, target.CommitMode, target.CasOld, plan.finalTree); err != nil {
		return fail(stderr, 1, "land: %v", err)
	}
	now := time.Now().UTC().Format(time.RFC3339Nano)
	pendingPackets := make([]pendingPacket, len(todo))
	for i, p := range todo {
		pendingPackets[i] = pendingPacket{PacketID: p.id, CallPath: p.callPath, HerderRunID: p.runRef}
	}
	pending := landedRecord{Status: "pending", TargetRef: target.Ref, OldOID: target.Head, PlannedCommit: plan.finalCommit,
		PendingPackets: pendingPackets, CommitMode: target.CommitMode, LandedAt: now, TreeOID: plan.finalTree}
	if err := writeLanded(runDir, append(landed, pending)); err != nil {
		return fail(stderr, 1, "land: writing landed.json: %v", err)
	}
	switch {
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
	finalized := make([]landedRecord, 0, len(landed)+len(todo))
	for _, r := range landed {
		if r.Status != "pending" {
			finalized = append(finalized, r)
		}
	}
	for i, p := range todo {
		finalized = append(finalized, landedRecord{PacketID: p.id, CallPath: p.callPath, HerderRunID: p.runRef,
			Commit: plan.perPacket[i], TargetRef: target.Ref, LandedAt: now, Status: "landed", TreeOID: p.treeOID})
	}
	if err := writeLanded(runDir, finalized); err != nil {
		return fail(stderr, 1, "land: writing landed.json: %v", err)
	}
	var cleaned []string
	if o.clean {
		cleaned = cleanLanded(ctx, m, base, todo, stderr)
	}
	return printLandResult(stdout, runID, target.Ref, target.Head, base, target.Drift, mode, runVerify, false, todo, plan.perPacket, cleaned, o.jsonOut)
}

// printLandResult renders the landing plan (dryRun) or summary, as JSON when
// jsonOut is set. commits and cleaned are always lists, never null.
func printLandResult(stdout io.Writer, runID, targetRef, targetHead, base, drift, mode string, runVerify, dryRun bool, todo []landPacket, perPacket, cleaned []string, jsonOut bool) int {
	ids := make([]string, len(todo))
	commits := []string{}
	for i, p := range todo {
		ids[i] = p.id
		if perPacket[i] != "" {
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
