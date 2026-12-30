package main

import (
	"context"
	"encoding/json"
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
	addPaths := make([]string, 0, len(cli.AddPath))
	seenAdd := map[string]bool{}
	for _, p := range cli.AddPath {
		norm, err := engine.NormalizeRelPath(p)
		if err != nil {
			return fail(stderr, 2, "reverify: bad --add-path: %v", err)
		}
		if !seenAdd[norm] {
			seenAdd[norm] = true
			addPaths = append(addPaths, norm)
		}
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
	cs, err := selectReverifyTarget(states, landed, cli.Packet)
	if err != nil {
		return fail(stderr, 1, "reverify: %v", err)
	}
	if cs.Direct == nil {
		return fail(stderr, 1, "cannot reverify: call %s has no recorded direct spec in journal", packetID(cs))
	}
	baseSHA := callBaseSHA(cs, m.Pin.Head)
	paths := append(append([]string{}, cs.Direct.Paths...), addPaths...)
	checks := cs.Direct.Checks
	if len(cli.Check) > 0 {
		checks = cli.Check
	}
	spec, err := engine.NewDirectSpec(baseSHA, paths, checks, cs.Direct.IgnoreGlobs, false)
	if err != nil {
		return fail(stderr, 2, "reverify: %v", err)
	}
	if verifyDeadline == 0 {
		if verifyDeadline, err = positiveDuration(m.VerifyDeadline, "verify_deadline", 10*time.Minute, true); err != nil {
			return fail(stderr, 1, "%v", err)
		}
	}
	backend := herder.New(herder.Config{
		Bin: bin, Repo: m.Repo, StateDir: m.HerderStateDir, RunID: m.RunID, RunDir: runDir,
		ExpectedHead: m.Pin.Head, VerifyCap: 1, VerifyDeadline: verifyDeadline, BootID: m.BootID,
	}, func(ctx context.Context) error { return checkout.Verify(ctx, m.Repo, m.Pin) })
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	worktree, receipt, passed, err := backend.Reverify(ctx, cs.RunRef, spec)
	if err != nil {
		return fail(stderr, 1, "reverify: %v", err)
	}
	if !passed {
		return printReverifyFailure(stdout, stderr, cli.JSON, cs, worktree, receipt)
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
		out, err := json.Marshal(map[string]any{
			"call_path": cs.Path, "call_key": cs.Key, "attempt": cs.Attempt,
			"herder_run_id": cs.RunRef, "base_sha": baseSHA, "worktree": worktree,
			"added_paths": rec.AddedPaths, "checks_override": rec.ChecksOverride,
			"verify": receipt, "passed": true,
		})
		if err != nil {
			return fail(stderr, 1, "%v", err)
		}
		fmt.Fprintln(stdout, string(out))
		return 0
	}
	fmt.Fprintf(stdout, "reverified %s (herder run %s)\n", packetID(cs), cs.RunRef)
	fmt.Fprintf(stdout, "  worktree: %s\n", worktree)
	fmt.Fprintf(stdout, "  tree: %s\n", receipt.TreeOID)
	fmt.Fprintf(stdout, "  changed files: %d\n", len(receipt.ChangedFiles))
	if len(rec.AddedPaths) > 0 {
		fmt.Fprintf(stdout, "  added paths: %s\n", strings.Join(rec.AddedPaths, ", "))
	}
	if len(rec.ChecksOverride) > 0 {
		fmt.Fprintf(stdout, "  checks override: %s\n", strings.Join(rec.ChecksOverride, ", "))
	}
	return 0
}
