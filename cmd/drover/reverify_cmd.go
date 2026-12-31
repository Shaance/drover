package main

import (
	"context"
	"fmt"
	"io"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"

	"github.com/Shaance/drover/internal/checkout"
	"github.com/Shaance/drover/internal/engine"
	"github.com/Shaance/drover/internal/herder"
	"github.com/Shaance/drover/internal/proc"
)

// reverify_cmd.go is the `drover reverify` subcommand: it re-runs herder
// verify against one failed direct packet's existing managed worktree and, on
// a pass, records the fresh receipt in the sidecar drover land reads.

// normalizedAddPaths validates every --add-path through the engine's own path
// rules and drops duplicates, keeping first-seen order.
func normalizedAddPaths(raw []string) ([]string, error) {
	seen := make(map[string]bool, len(raw))
	out := make([]string, 0, len(raw))
	for _, p := range raw {
		norm, err := engine.NormalizeRelPath(p)
		if err != nil {
			return nil, err
		}
		if seen[norm] {
			continue
		}
		seen[norm] = true
		out = append(out, norm)
	}
	return out, nil
}

func cmdReverify(args []string, stdout, stderr io.Writer) int {
	var cli reverifyCLI
	if code := parseCommandArgs("reverify", args, &cli, stdout, stderr); code >= 0 {
		return code
	}
	if !validRunID(cli.Run) {
		return fail(stderr, 2, "reverify: invalid run ID %q: want a single clean path segment", cli.Run)
	}
	if cli.Packet == "" {
		return fail(stderr, 2, "reverify: --packet <id-or-path> is required")
	}
	for i, c := range cli.Check {
		if strings.TrimSpace(c) == "" {
			return fail(stderr, 2, "reverify: --check[%d] must not be empty", i)
		}
	}
	// Validate every --add-path upfront with the engine's own path rules so a
	// bad path is a usage error before any herder invocation.
	addPaths, err := normalizedAddPaths(cli.AddPath)
	if err != nil {
		return fail(stderr, 2, "reverify: bad --add-path: %v", err)
	}
	var verifyDeadline time.Duration
	if cli.VerifyDeadline != "" {
		d, err := positiveDuration(cli.VerifyDeadline, "--verify-deadline", 0, false)
		if err != nil {
			return fail(stderr, 2, "reverify: %v", err)
		}
		verifyDeadline = d
	}
	stateDir, err := stateDir()
	if err != nil {
		return fail(stderr, 2, "%v", err)
	}
	runDir := runDirPath(stateDir, cli.Run)
	if fi, err := os.Lstat(runDir); err != nil {
		return fail(stderr, 2, "no such run %s", cli.Run)
	} else if fi.Mode()&os.ModeSymlink != 0 {
		return fail(stderr, 2, "reverify: run directory %s is a symlink; refusing", runDir)
	}
	if fi, err := os.Lstat(lockPath(runDir)); err == nil && fi.Mode()&os.ModeSymlink != 0 {
		return fail(stderr, 2, "reverify: lock file %s is a symlink; refusing", lockPath(runDir))
	}
	lock, err := proc.TryLock(lockPath(runDir))
	if err != nil {
		return fail(stderr, exitCode(err), "reverify refused: %v", err)
	}
	defer lock.Close()
	m, err := readMeta(runDir)
	if err != nil {
		return fail(stderr, 1, "%v", err)
	}
	if m.RunID != cli.Run {
		return fail(stderr, 1, "reverify: run directory records run_id %q, want %q; refusing", m.RunID, cli.Run)
	}
	if m.Status == "running" {
		return fail(stderr, 1, "reverify: run %s is still running; only terminal runs may be re-verified (drover status %s)", cli.Run, cli.Run)
	}
	if m.HerderStateDir == "" {
		return fail(stderr, 1, "meta.json: missing herder_state_dir")
	}
	// A prior reverify killed mid-verify leaves its herder verify process
	// group recorded under the run dir; reap those before starting another,
	// exactly as resume does, so two verifies can never share a worktree.
	if err := reapOrphanVerifies(runDir, stderr); err != nil {
		return fail(stderr, 1, "reverify refused: %v", err)
	}
	// The current boot ID, not the one a possibly long-finished run recorded:
	// a PGID record minted on this boot is what a later reap can prove dead.
	bootID, err := proc.BootID()
	if err != nil {
		return fail(stderr, 1, "reverify: reading boot ID: %v", err)
	}
	bin := m.HerderBin
	if bin == "" {
		if bin, err = resolveHerder(); err != nil {
			return fail(stderr, 1, "%v", err)
		}
	}
	states, err := engine.ReadState(runDir)
	if err != nil {
		return fail(stderr, 1, "%v", err)
	}
	landed, err := readLanded(runDir)
	if err != nil {
		return fail(stderr, 1, "%v", err)
	}
	// Resolve a crashed landing before target selection, exactly as land
	// does: if the pending record's planned commit already published to the
	// target ref, reconciliation marks the packet landed so it can never be
	// re-verified (or re-landed) as if it were still pending. A dirty-base
	// run's snapshot commit is unreferenced, so a `git gc --prune=now` since
	// the run took it: restore it from the run's pack first, because both the
	// reconciliation and the reverify read it as the base.
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	if err := ensureSnapshotCommit(ctx, m, runDir); err != nil {
		return fail(stderr, 1, "reverify: %v", err)
	}
	if landed, err = reconcilePending(ctx, m, runDir, landed, false, stderr); err != nil {
		return fail(stderr, 1, "%v", err)
	}
	cs, err := selectReverifyTarget(states, landed, cli.Packet)
	if err != nil {
		return fail(stderr, 1, "reverify: %v", err)
	}
	if cs.Direct == nil {
		return fail(stderr, 1, "cannot reverify: call %s has no recorded direct spec in journal", packetID(cs))
	}
	baseSHA := callBaseSHA(cs, m.baseSHA())
	paths := append(append([]string{}, cs.Direct.Paths...), addPaths...)
	checks := cs.Direct.Checks
	if len(cli.Check) > 0 {
		checks = cli.Check
	}
	spec, err := engine.NewDirectSpec(baseSHA, paths, checks, cs.Direct.IgnoreGlobs, false)
	if err != nil {
		return fail(stderr, 2, "reverify: %v", err)
	}
	// A packet cut from a composed base (implement(..., base=C)) is
	// re-verified against C, which is unreferenced and so may have been taken
	// by a `git gc --prune=now` since: restore it from the run's own pack
	// first, verifying the commit still hashes to the recorded tree.
	if err := ensureComposedCommit(ctx, m.Repo, runDir, m, baseSHA); err != nil {
		return fail(stderr, 1, "reverify: %v", err)
	}
	if verifyDeadline == 0 {
		if verifyDeadline, err = positiveDuration(m.VerifyDeadline, "verify_deadline", 10*time.Minute, true); err != nil {
			return fail(stderr, 1, "%v", err)
		}
	}
	backend := herder.New(herder.Config{
		Bin: bin, Repo: m.Repo, StateDir: m.HerderStateDir, RunID: m.RunID, RunDir: runDir,
		ExpectedHead: m.Pin.Head, VerifyCap: 1, VerifyDeadline: verifyDeadline, BootID: bootID,
	}, func(ctx context.Context) error { return checkout.Verify(ctx, m.Repo, m.Pin) })
	// The stale passing receipt for this exact 4-tuple is dropped BEFORE the
	// backend runs, under the run lock this command already holds: the receipt
	// it supersedes is no longer eligible for drover land from the moment the
	// verify starts, so a failure, a deadline kill, a mid-flight SIGKILL and a
	// fresh pass all leave one authoritative answer. With no prior record this
	// is a no-op that creates no reverify.json.
	if err := clearReverifyRecord(runDir, keyOfCall(cs)); err != nil {
		return fail(stderr, 1, "reverify: clearing stale reverify.json record: %v", err)
	}
	worktree, receipt, _, err := backend.Reverify(ctx, cs.RunRef, spec)
	if err != nil {
		return fail(stderr, 1, "reverify: %v", err)
	}
	// verifyPassed is the one owner of "this receipt passed".
	if !verifyPassed(&receipt) {
		return printReverifyFailure(stdout, stderr, cli.JSON, cs, reverifyReport{
			BaseSHA: baseSHA, Worktree: worktree, AddedPaths: addPaths, ChecksOverride: cli.Check,
			Verify: receipt,
		})
	}
	rec := reverifyRecord{
		CallPath: cs.Path, CallKey: cs.Key, Attempt: cs.Attempt, HerderRunID: cs.RunRef,
		BaseSHA: baseSHA, Worktree: worktree,
		AddedPaths: addPaths, ChecksOverride: cli.Check,
		Verify: &receipt, VerifiedAt: time.Now().UTC().Format(time.RFC3339Nano),
	}
	recs, err := readReverify(runDir)
	if err != nil {
		return fail(stderr, 1, "%v", err)
	}
	if err := writeReverify(runDir, upsertReverify(recs, rec)); err != nil {
		return fail(stderr, 1, "reverify: writing reverify.json: %v", err)
	}
	if cli.JSON {
		return printReverifyJSON(stdout, stderr, cs, reverifyReport{
			BaseSHA: baseSHA, Worktree: worktree, AddedPaths: addPaths, ChecksOverride: cli.Check,
			Verify: receipt, Passed: true,
		})
	}
	fmt.Fprintf(stdout, "reverified %s (herder run %s)\n", packetID(cs), cs.RunRef)
	fmt.Fprintf(stdout, "  worktree: %s\n", worktree)
	fmt.Fprintf(stdout, "  tree: %s\n", receipt.TreeOID)
	fmt.Fprintf(stdout, "  changed files: %d\n", len(receipt.ChangedFiles))
	if len(addPaths) > 0 {
		fmt.Fprintf(stdout, "  added paths: %s\n", strings.Join(addPaths, ", "))
	}
	if len(cli.Check) > 0 {
		fmt.Fprintf(stdout, "  checks override: %s\n", strings.Join(cli.Check, ", "))
	}
	return 0
}
