package herder

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/Shaance/drover/internal/checkout"
	"github.com/Shaance/drover/internal/engine"
	"github.com/Shaance/drover/internal/herdertest"
)

// reverifySpec builds the engine.DirectSpec a post-run reverify runs against
// base, editing base -> base with paths []string{"src"} and checks.
func reverifySpec(t *testing.T, base string, checks ...string) engine.DirectSpec {
	t.Helper()
	spec, err := engine.NewDirectSpec(base, []string{"src"}, checks, nil, false)
	if err != nil {
		t.Fatalf("NewDirectSpec: %v", err)
	}
	return spec
}

// TestReverifyTerminalRunsPass: a verify_failed direct run and a stopped
// failed direct run both re-verify after the check is repaired, minting a
// fresh TreeOID and recovering the managed worktree path — and never touching
// the main checkout pin, because post-run recovery may run after other
// packets landed onto the repo.
func TestReverifyTerminalRunsPass(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		name   string
		failed bool // true: the writer itself settled failed (stopped); false: verify_failed
	}{
		{"verify_failed", false},
		{"stopped_failed", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			repo, head := newDirectRepo(t)
			stateDir, runDir := t.TempDir(), t.TempDir()
			changed := []string{"src/new.txt"}
			sc := herdertest.Scenario{Rules: []herdertest.Rule{
				{Cmd: "dispatch", WorktreeEdits: []herdertest.FileEdit{{Path: "src/new.txt", Content: "hello\n"}}},
			}}
			if tc.failed {
				sc.Rules = append(sc.Rules, herdertest.Rule{Cmd: "wait", SetState: "stopped", SetReport: "stopped\n"})
			} else {
				sc.Rules = append(sc.Rules, herdertest.Rule{Cmd: "wait", SetState: "finished"})
			}
			sc.Rules = append(sc.Rules, herdertest.Rule{Cmd: "verify", ChangedFiles: &changed})

			pinCalls := 0
			drifted := false
			b := newDirectBackendAt(t, repo, head, runDir, stateDir, sc,
				func(context.Context) error {
					pinCalls++
					if drifted {
						return fmt.Errorf("pin drifted")
					}
					return nil
				}, 0)

			// Establish the terminal run with a failing check (or a failed
			// writer), so the worktree exists and the run is settled.
			var out engine.DirectOutcome
			var err error
			if tc.failed {
				out, err = b.RunDirect(context.Background(), directCall(t, head, 1, "true"))
			} else {
				out, err = b.RunDirect(context.Background(), directCall(t, head, 1, "false"))
			}
			if err != nil {
				t.Fatalf("RunDirect: %v", err)
			}
			if out.RunRef == "" || out.Worktree == "" {
				t.Fatalf("outcome = status %s run %q worktree %q, want a settled run with a managed worktree", out.Status(), out.RunRef, out.Worktree)
			}
			drifted = true
			// From here the main checkout pin is broken: Reverify must still
			// pass and must never consult checkPin.
			before := pinCalls
			worktree, receipt, passed, rerr := b.Reverify(context.Background(), out.RunRef, reverifySpec(t, head, "true"))
			if rerr != nil {
				t.Fatalf("Reverify: %v", rerr)
			}
			if !passed {
				t.Fatalf("passed = false, want a passing reverify (receipt %+v)", receipt)
			}
			if worktree == "" || worktree != out.Worktree {
				t.Errorf("worktree = %q, want the run's managed worktree %q", worktree, out.Worktree)
			}
			if !receipt.ScopeOK || receipt.Verdict != "pass" {
				t.Errorf("receipt = verdict %q scope_ok %v, want pass in scope", receipt.Verdict, receipt.ScopeOK)
			}
			if !slices.Equal(receipt.ChangedFiles, changed) {
				t.Errorf("changed_files = %v, want %v", receipt.ChangedFiles, changed)
			}
			if receipt.TreeOID == "" {
				t.Error("tree_oid is empty; a passing reverify with authoritative changed_files must mint it")
			}
			if pinCalls != before {
				t.Errorf("checkPin called %d time(s) during Reverify, want 0", pinCalls-before)
			}
		})
	}
}

// TestReverifyFailClosed: a live worker, a mismatched source repo, a
// mismatched check list and an unbound passing verify all return a Go error
// and never a passing receipt.
func TestReverifyFailClosed(t *testing.T) {
	t.Parallel()

	// setup returns a terminal verify_failed run over src/new.txt plus the
	// backend that produced it.
	setup := func(t *testing.T, verifyRules ...herdertest.Rule) (*Backend, string, string, string) {
		t.Helper()
		repo, head := newDirectRepo(t)
		stateDir, runDir := t.TempDir(), t.TempDir()
		sc := herdertest.Scenario{Rules: append([]herdertest.Rule{
			{Cmd: "dispatch", WorktreeEdits: []herdertest.FileEdit{{Path: "src/new.txt", Content: "hello\n"}}},
			{Cmd: "wait", SetState: "finished"},
		}, verifyRules...)}
		b := newDirectBackendAt(t, repo, head, runDir, stateDir, sc, nil, 0)
		out, err := b.RunDirect(context.Background(), directCall(t, head, 1, "false"))
		if err != nil || out.Status() != engine.StatusVerifyFailed {
			t.Fatalf("setup RunDirect: status %s err %v, want verify_failed", out.Status(), err)
		}
		return b, stateDir, out.RunRef, head
	}

	t.Run("symlink worktree", func(t *testing.T) {
		t.Parallel()

		// The status reply names a symlink that resolves to the source
		// checkout: a post-run verify must never run checks there.
		repo, head := newDirectRepo(t)
		stateDir, runDir := t.TempDir(), t.TempDir()
		link := filepath.Join(t.TempDir(), "wt-link")
		if err := os.Symlink(repo, link); err != nil {
			t.Fatal(err)
		}
		envelope := fmt.Sprintf(`{"ok":true,"data":{"run":{"id":"stub-9999","attempt":1,"repo":%q,"source_repo":%q,"worktree_managed":true,"verifications":[]},"observation":{"state":"finished"}}}`, link, repo)
		sc := herdertest.Scenario{Rules: []herdertest.Rule{
			{Cmd: "status", Envelope: json.RawMessage(envelope)},
		}}
		b := newDirectBackendAt(t, repo, head, runDir, stateDir, sc, nil, 0)
		_, _, _, err := b.Reverify(context.Background(), "stub-9999", reverifySpec(t, head, "true"))
		if err == nil || !contains(err.Error(), "symlink") {
			t.Fatalf("Reverify with a symlinked worktree: err = %v, want the symlink refusal", err)
		}
	})

	t.Run("worktree is the source repo", func(t *testing.T) {
		t.Parallel()

		repo, head := newDirectRepo(t)
		stateDir, runDir := t.TempDir(), t.TempDir()
		envelope := fmt.Sprintf(`{"ok":true,"data":{"run":{"id":"stub-9999","attempt":1,"repo":%q,"source_repo":%q,"worktree_managed":true,"verifications":[]},"observation":{"state":"finished"}}}`, repo, repo)
		sc := herdertest.Scenario{Rules: []herdertest.Rule{
			{Cmd: "status", Envelope: json.RawMessage(envelope)},
		}}
		b := newDirectBackendAt(t, repo, head, runDir, stateDir, sc, nil, 0)
		_, _, _, err := b.Reverify(context.Background(), "stub-9999", reverifySpec(t, head, "true"))
		if err == nil || !contains(err.Error(), "source checkout") {
			t.Fatalf("Reverify with the source checkout as worktree: err = %v, want the source-checkout refusal", err)
		}
	})

	t.Run("worktree outside the managed root", func(t *testing.T) {
		t.Parallel()

		// A directory that exists and is no symlink, but sits outside the
		// herder state directory, is not a managed worktree; and the managed
		// root <stateDir>/worktrees is not one either, only a strict child is.
		repo, head := newDirectRepo(t)
		for _, tc := range []struct {
			name string
			at   func(stateDir string) string
		}{
			{"unmanaged directory", func(string) string { return t.TempDir() }},
			{"the managed root itself", func(stateDir string) string { return filepath.Join(stateDir, "worktrees") }},
		} {
			stateDir, runDir := t.TempDir(), t.TempDir()
			wt := tc.at(stateDir)
			if err := os.MkdirAll(wt, 0o755); err != nil {
				t.Fatal(err)
			}
			envelope := fmt.Sprintf(`{"ok":true,"data":{"run":{"id":"stub-9999","attempt":1,"repo":%q,"source_repo":%q,"worktree_managed":true,"verifications":[]},"observation":{"state":"finished"}}}`, wt, repo)
			sc := herdertest.Scenario{Rules: []herdertest.Rule{
				{Cmd: "status", Envelope: json.RawMessage(envelope)},
			}}
			b := newDirectBackendAt(t, repo, head, runDir, stateDir, sc, nil, 0)
			_, _, _, err := b.Reverify(context.Background(), "stub-9999", reverifySpec(t, head, "true"))
			if err == nil || !contains(err.Error(), "outside the managed worktree root") {
				t.Errorf("%s: Reverify err = %v, want the managed-root refusal", tc.name, err)
			}
		}
	})

	t.Run("running worker", func(t *testing.T) {
		t.Parallel()

		b, stateDir, runRef, head := setup(t)
		herdertest.SetRunState(t, stateDir, runRef, "running")
		_, _, _, err := b.Reverify(context.Background(), runRef, reverifySpec(t, head, "true"))
		if err == nil || !contains(err.Error(), "running", "terminal inactive") {
			t.Fatalf("Reverify of a running worker: err = %v, want the fail-closed live-worker refusal", err)
		}
	})

	t.Run("mismatched source repo", func(t *testing.T) {
		t.Parallel()

		repo, head := newDirectRepo(t)
		stateDir, runDir := t.TempDir(), t.TempDir()
		other := t.TempDir()
		wt := t.TempDir()
		envelope := fmt.Sprintf(`{"ok":true,"data":{"run":{"id":"stub-9999","attempt":1,"repo":%q,"source_repo":%q,"worktree_managed":true,"verifications":[]},"observation":{"state":"finished"}}}`, wt, other)
		sc := herdertest.Scenario{Rules: []herdertest.Rule{
			{Cmd: "status", Envelope: json.RawMessage(envelope)},
		}}
		b := newDirectBackendAt(t, repo, head, runDir, stateDir, sc, nil, 0)
		_, _, _, err := b.Reverify(context.Background(), "stub-9999", reverifySpec(t, head, "true"))
		if err == nil || !contains(err.Error(), "source_repo", "not the configured repo") {
			t.Fatalf("Reverify with a mismatched source_repo: err = %v, want the source_repo refusal", err)
		}
	})

	t.Run("mismatched check commands", func(t *testing.T) {
		t.Parallel()

		// The verify reply carries a verification of this turn whose user
		// check is not the command the reverify asked for.
		repo, head := newDirectRepo(t)
		stateDir, runDir := t.TempDir(), t.TempDir()
		envelope := fmt.Sprintf(`{"ok":true,"data":{"run":{"id":"{{run_id}}","attempt":1,"source_repo":%q},"verification":{"verdict":"pass","attempt":1,"checks":[{"command":"baseline scope","exit_code":0},{"command":"collect_evidence.sh","exit_code":0},{"command":"other-cmd","exit_code":0}]},"observation":{"state":"finished"}}}`, repo)
		sc := herdertest.Scenario{Rules: []herdertest.Rule{
			{Cmd: "dispatch", WorktreeEdits: []herdertest.FileEdit{{Path: "src/new.txt", Content: "hello\n"}}},
			{Cmd: "wait", SetState: "finished"},
			{Cmd: "verify", Limit: 1},
			{Cmd: "verify", Envelope: json.RawMessage(envelope)},
		}}
		b := newDirectBackendAt(t, repo, head, runDir, stateDir, sc, nil, 0)
		out, err := b.RunDirect(context.Background(), directCall(t, head, 1, "false"))
		if err != nil || out.Status() != engine.StatusVerifyFailed {
			t.Fatalf("setup RunDirect: status %s err %v", out.Status(), err)
		}
		_, _, _, revErr := b.Reverify(context.Background(), out.RunRef, reverifySpec(t, head, "true"))
		if revErr == nil || !contains(revErr.Error(), "different check commands") {
			t.Fatalf("Reverify with a mismatched check reply: err = %v, want the check-list refusal", revErr)
		}
	})

	t.Run("check mutates an already-changed file during verify", func(t *testing.T) {
		t.Parallel()

		// The check rewrites the very file the receipt would certify. The
		// filename-level comparison still sees exactly one changed path, so
		// only the pre-verify snapshot catches that the certified bytes were
		// written by the check itself rather than by the worker.
		changed := []string{"src/new.txt"}
		b, stateDir, runRef, head := setup(t, herdertest.Rule{Cmd: "verify", ChangedFiles: &changed})
		wt := filepath.Join(stateDir, "worktrees", runRef)
		snap := func() string {
			t.Helper()
			tree, _, err := checkout.Snapshot(context.Background(), checkout.LandPacket{
				ID: runRef, Worktree: wt, BaseSHA: head, ChangedFiles: changed,
			})
			if err != nil {
				t.Fatalf("Snapshot: %v", err)
			}
			return tree
		}
		before := snap()
		_, receipt, passed, err := b.Reverify(context.Background(), runRef, reverifySpec(t, head, "echo mutated > src/new.txt"))
		if err == nil || !contains(err.Error(), "worktree content changed while herder verify ran") {
			t.Fatalf("Reverify with a worktree-mutating check: err = %v, want the mid-verify mutation refusal", err)
		}
		if passed || receipt.TreeOID != "" {
			t.Errorf("Reverify with a worktree-mutating check: passed = %v tree_oid = %q, want fail closed with no minted tree", passed, receipt.TreeOID)
		}
		after := snap()
		if after == before {
			t.Fatal("the check did not change the worktree tree; the test proves nothing")
		}
		// Without the pre-verify snapshot guard this receipt satisfied every
		// other condition verifiedReceipt checks, so Reverify would have
		// returned passed=true carrying the tree the check had just written.
		live, lerr := checkout.LandChangedFiles(context.Background(), wt, head)
		if lerr != nil {
			t.Fatalf("LandChangedFiles: %v", lerr)
		}
		if !slices.Equal(live, changed) {
			t.Fatalf("live changed files = %v, want %v: the filename-level guard sees no drift", live, changed)
		}
	})

	t.Run("missing authoritative TreeOID on non-empty changes", func(t *testing.T) {
		t.Parallel()

		// No ChangedFiles rule: the reply keeps the Herder 0.14.0 shape with
		// no top-level data.changed_files, so the passing verify can never
		// bind the exact verified content.
		b, _, runRef, head := setup(t)
		_, _, _, err := b.Reverify(context.Background(), runRef, reverifySpec(t, head, "true"))
		if err == nil || !contains(err.Error(), "authoritative post-verify tree verification could not be established") {
			t.Fatalf("Reverify without authoritative changed_files: err = %v, want the unbound-tree refusal", err)
		}
	})
}

// TestReverifyStripsGitSelectors: herder verify runs its checks inside the
// run's managed worktree, so an inherited GIT_DIR/GIT_WORK_TREE/GIT_INDEX_FILE
// must never reach the subprocess, where a git-aware check would read a
// foreign repository instead. HERDER_STATE_DIR and the rest of the inherited
// environment still arrive.
func TestReverifyStripsGitSelectors(t *testing.T) {
	// Not parallel: t.Setenv mutates the process environment.
	dir := t.TempDir()
	dump := filepath.Join(dir, "env")
	fake := filepath.Join(dir, "herder")
	mustWrite(t, fake, []byte("#!/bin/sh\nenv > \""+dump+"\"\necho '{\"ok\":true}'\n"), 0o755)
	selectors := map[string]bool{
		"GIT_DIR": true, "GIT_WORK_TREE": true, "GIT_INDEX_FILE": true,
		"GIT_COMMON_DIR": true, "GIT_CEILING_DIRECTORIES": true, "GIT_SUPER_PREFIX": true,
	}
	for k, v := range map[string]string{
		"GIT_DIR": "/foreign/.git", "GIT_WORK_TREE": "/foreign", "GIT_INDEX_FILE": "/foreign/index",
		"GIT_COMMON_DIR": "/foreign/common", "GIT_CEILING_DIRECTORIES": "/foreign",
		"GIT_SUPER_PREFIX": "foreign",
	} {
		t.Setenv(k, v)
	}
	runDir, stateDir := t.TempDir(), t.TempDir()
	b := New(Config{Bin: fake, Repo: "/repo", StateDir: stateDir, RunID: "r", RunDir: runDir,
		VerifyDeadline: 30 * time.Second, BootID: "test-boot"}, noopCheckPin)
	recordPath := filepath.Join(VerifyPGIDDir(runDir), "reverify-test-t1.json")
	if _, err := b.runVerifyProcess(context.Background(), recordPath, "herder-1", "herder-1"); err != nil {
		t.Fatalf("runVerifyProcess: %v", err)
	}
	child := strings.Split(strings.TrimSpace(string(mustRead(t, dump))), "\n")
	for _, kv := range child {
		if k, _, _ := strings.Cut(kv, "="); selectors[k] {
			t.Errorf("herder verify received inherited %s; a git-aware check would read a foreign repository", k)
		}
	}
	if !slices.Contains(child, "HERDER_STATE_DIR="+stateDir) {
		t.Errorf("herder verify env is missing HERDER_STATE_DIR=%s", stateDir)
	}
}

// contains reports whether s contains every wanted substring.
func contains(s string, wants ...string) bool {
	for _, w := range wants {
		if !strings.Contains(s, w) {
			return false
		}
	}
	return true
}
