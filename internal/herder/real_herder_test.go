package herder

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/Shaance/drover/internal/engine"
)

// TestRealHerderContract checks drover's herder argv and envelope contract
// against the real herder binary with zero tokens and zero model CLIs. Every
// child spawn gets an isolated HOME, HERDER_STATE_DIR, HERDER_SKILLS_DIR and
// REPORT_CONFIG plus a PATH of only /usr/bin:/bin, so no model CLI can be
// found even if a refusal failed to fire, and the scratch report config marks
// only an example.com remote as isolated. Opt in with DROVER_REAL_HERDER=1.
func TestRealHerderContract(t *testing.T) {
	if os.Getenv("DROVER_REAL_HERDER") == "" {
		t.Skip("set DROVER_REAL_HERDER=1 to run real herder contract checks")
	}
	bin, err := exec.LookPath("herder")
	if err != nil {
		t.Fatalf("herder not on PATH: %v", err)
	}

	t.Run("status envelope", func(t *testing.T) {
		root := realHerderSandbox(t)
		repo, _ := realHerderRepo(t, root, "")
		cmd := exec.Command(bin, "--json", "status", "nonexistent-run-xyz", "--repo", repo)
		cmd.Env = append(os.Environ(), "HERDER_STATE_DIR="+filepath.Join(root, "state"))
		var out bytes.Buffer
		cmd.Stdout = &out
		err := cmd.Run()
		var exitErr *exec.ExitError
		if !errors.As(err, &exitErr) || exitErr.ExitCode() != 1 {
			t.Fatalf("herder status: err = %v, want exit 1", err)
		}
		// drover's own parser accepts the envelope...
		env, perr := parseEnvelope(out.Bytes())
		if perr != nil {
			t.Fatalf("parseEnvelope: %v", perr)
		}
		// ... and it carries ok:false with the not_found outcome.
		var raw struct {
			OK bool `json:"ok"`
		}
		if err := json.Unmarshal(out.Bytes(), &raw); err != nil {
			t.Fatal(err)
		}
		if raw.OK {
			t.Errorf("ok = true, want false")
		}
		var d struct {
			Outcome string `json:"outcome"`
		}
		if err := json.Unmarshal(env.Data, &d); err != nil {
			t.Fatalf("data: %v", err)
		}
		if d.Outcome != "not_found" {
			t.Errorf("outcome = %q, want not_found", d.Outcome)
		}
	})

	t.Run("isolated repo settles failed", func(t *testing.T) {
		root := realHerderSandbox(t)
		repo, head := realHerderRepo(t, root, "https://example.com/isolated/proj.git")
		b := realHerderBackend(t, bin, root, repo, head)
		out, err := b.Run(context.Background(), engine.Call{
			Key: testKey, Path: "main/agent0", Attempt: 1,
			DispatchedAt: time.Now(),
			Prompt:       "review this code",
			Options:      engine.Options{Model: "m", Label: "a"},
			Route:        engine.Route{Executor: "agy", Model: "gemini-4-neon-high"},
		})
		if err != nil {
			t.Fatalf("Run: %v, want a settled refusal, not a Go error", err)
		}
		if out.Status() != engine.StatusFailed {
			t.Errorf("status = %s, want failed", out.Status())
		}
		if !strings.Contains(out.Error, "isolated checkout") || !strings.Contains(out.Error, "executor agy") {
			t.Errorf("error = %q, want the isolated_repo refusal naming agy", out.Error)
		}
		if ids := b.InFlight(); len(ids) != 0 {
			t.Errorf("inflight = %v, want none", ids)
		}
		assertNoWorkerLaunch(t, filepath.Join(root, "state"))
	})

	t.Run("checkout mismatch stays open", func(t *testing.T) {
		root := realHerderSandbox(t)
		repo, _ := realHerderRepo(t, root, "")
		b := realHerderBackend(t, bin, root, repo, "0000000000000000000000000000000000000000")
		_, err := b.Run(context.Background(), engine.Call{
			Key: testKey, Path: "main/agent0", Attempt: 1,
			DispatchedAt: time.Now(),
			Prompt:       "review this code",
			Options:      engine.Options{Model: "m", Label: "a"},
			Route:        engine.Route{Executor: "vibe", Model: "m"},
		})
		if err == nil || !strings.Contains(err.Error(), "checkout mismatch") {
			t.Fatalf("Run: err = %v, want a checkout mismatch Go error leaving the attempt open", err)
		}
		if ids := b.InFlight(); len(ids) != 0 {
			t.Errorf("inflight = %v, want none", ids)
		}
		assertNoWorkerLaunch(t, filepath.Join(root, "state"))
	})

	t.Run("verify without --repo is accepted", func(t *testing.T) {
		// drover runs herder verify with no --repo flag; clap must accept
		// the invocation and fail only on the unknown run, not on usage.
		root := realHerderSandbox(t)
		cmd := exec.Command(bin, "--json", "verify", "nonexistent-run-xyz", "--path", "src/", "--check", "true")
		cmd.Env = append(os.Environ(), "HERDER_STATE_DIR="+filepath.Join(root, "state"))
		var out bytes.Buffer
		cmd.Stdout = &out
		err := cmd.Run()
		var exitErr *exec.ExitError
		if !errors.As(err, &exitErr) || exitErr.ExitCode() != 1 {
			t.Fatalf("herder verify: err = %v, want exit 1 (unknown run, not a usage error)", err)
		}
		env, perr := parseEnvelope(out.Bytes())
		if perr != nil {
			t.Fatalf("parseEnvelope: %v", perr)
		}
		if len(env.Data) != 0 && string(env.Data) != "null" {
			t.Errorf("data = %s, want null for an unscoped unknown run", env.Data)
		}
		if !strings.Contains(env.Error, "nonexistent-run-xyz") {
			t.Errorf("error = %q, want it to name the unknown run", env.Error)
		}
	})

	t.Run("verify --repo scopes the lookup", func(t *testing.T) {
		// Empirically verified against herder 0.14.0 (installed Homebrew
		// binary and a fresh release build of source a6322dc): the clap
		// `requires = "accept_with"` attribute on verify's --repo
		// (cli.rs:185) does NOT fire — --repo alone is accepted as a scope
		// filter, and an unknown run answers the scoped not_found outcome.
		// drover therefore never relies on herder rejecting --repo; it omits
		// the flag and validates data.run.source_repo from the reply.
		root := realHerderSandbox(t)
		repo, _ := realHerderRepo(t, root, "")
		cmd := exec.Command(bin, "--json", "verify", "nonexistent-run-xyz", "--repo", repo, "--path", "src/", "--check", "true")
		cmd.Env = append(os.Environ(), "HERDER_STATE_DIR="+filepath.Join(root, "state"))
		var out bytes.Buffer
		cmd.Stdout = &out
		err := cmd.Run()
		var exitErr *exec.ExitError
		if !errors.As(err, &exitErr) || exitErr.ExitCode() != 1 {
			t.Fatalf("herder verify --repo: err = %v, want exit 1 (scoped not_found, not a usage error)", err)
		}
		env, perr := parseEnvelope(out.Bytes())
		if perr != nil {
			t.Fatalf("parseEnvelope: %v", perr)
		}
		var d struct {
			Outcome string `json:"outcome"`
		}
		if err := json.Unmarshal(env.Data, &d); err != nil {
			t.Fatalf("data: %v", err)
		}
		if d.Outcome != "not_found" {
			t.Errorf("outcome = %q, want not_found (the scoped lookup ran; --repo was accepted)", d.Outcome)
		}
		assertNoWorkerLaunch(t, filepath.Join(root, "state"))
	})

	t.Run("base-pinned review worktree is created and cleaned", func(t *testing.T) {
		// The whole base-pinned review round trip against the real herder:
		// dispatch --mode review --worktree <head> creates a managed detached
		// worktree of the pinned commit, and CleanReview (herder --json clean)
		// removes it once the run is terminal. The executor scripts are
		// sandbox stubs, so no model CLI and no tokens are involved.
		root := realHerderSandbox(t)
		repo, head := realHerderRepo(t, root, "")
		stubExecutorScripts(t, root, "review report text\n")
		b := realHerderBackend(t, bin, root, repo, head)
		call := testCall(1)
		call.Options.Model = "m"
		call.Options.BaseSHA = head
		out, err := b.Run(context.Background(), call)
		if err != nil {
			t.Fatalf("Run: %v, want a settled review outcome", err)
		}
		if out.Status() != engine.StatusOK {
			t.Fatalf("status = %s (error %q), want ok", out.Status(), out.Error)
		}
		if out.RunRef == "" {
			t.Fatal("outcome carries no herder run ref; CleanReview needs it")
		}
		worktree := filepath.Join(root, "state", "worktrees", out.RunRef)
		if fi, err := os.Stat(worktree); err != nil || !fi.IsDir() {
			t.Fatalf("the review's managed worktree %s was not created: %v", worktree, err)
		}
		if err := b.CleanReview(context.Background(), out.RunRef); err != nil {
			t.Fatalf("CleanReview: %v", err)
		}
		if _, err := os.Stat(worktree); !os.IsNotExist(err) {
			t.Errorf("herder clean left the worktree %s behind (stat err %v)", worktree, err)
		}
	})

	t.Run("verify --accept-with without --repo is a usage error", func(t *testing.T) {
		// The direction clap actually enforces (cli.rs: accept_with
		// requires_all ["repo", "paths"]).
		root := realHerderSandbox(t)
		cmd := exec.Command(bin, "--json", "verify", "nonexistent-run-xyz", "--accept-with", "/tmp/check.sh", "--path", "src/")
		cmd.Env = append(os.Environ(), "HERDER_STATE_DIR="+filepath.Join(root, "state"))
		var out bytes.Buffer
		cmd.Stdout = &out
		err := cmd.Run()
		var exitErr *exec.ExitError
		if !errors.As(err, &exitErr) || exitErr.ExitCode() != 2 {
			t.Fatalf("herder verify --accept-with: err = %v, want exit 2 (usage error)", err)
		}
		env, perr := parseEnvelope(out.Bytes())
		if perr != nil {
			t.Fatalf("parseEnvelope: %v", perr)
		}
		if len(env.Data) != 0 && string(env.Data) != "null" {
			t.Errorf("data = %s, want null on a usage error", env.Data)
		}
		if !strings.Contains(env.Error, "--repo") {
			t.Errorf("error = %q, want it to name the missing --repo", env.Error)
		}
		assertNoWorkerLaunch(t, filepath.Join(root, "state"))
	})
}

// realHerderSandbox isolates every child spawn: scratch HOME, state, skills
// and report config, and a PATH of only /usr/bin:/bin so no model CLI can be
// found. The herder binary must be resolved before the PATH restriction. It
// returns the sandbox root.
func realHerderSandbox(t *testing.T) string {
	t.Helper()
	root := t.TempDir()
	for _, dir := range []string{"home", "state", "skills"} {
		if err := os.MkdirAll(filepath.Join(root, dir), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	// The scratch skills dir carries the brief linter herder runs before the
	// pin check: the review-mode contract blocks drover's briefs carry.
	lint := filepath.Join(root, "skills", "implementer-core", "scripts", "check_brief.sh")
	if err := os.MkdirAll(filepath.Dir(lint), 0o755); err != nil {
		t.Fatal(err)
	}
	const linter = `#!/bin/sh
set -e
for block in task action_safety default_follow_through_policy structured_output_contract; do
	grep -q "<$block>" "$1" || { echo "brief missing <$block>" >&2; exit 1; }
done
`
	if err := os.WriteFile(lint, []byte(linter), 0o755); err != nil {
		t.Fatal(err)
	}
	// A scratch agent-report config whose localRemotes mark only the sandbox
	// repo's example.com remote as isolated.
	report := filepath.Join(root, "report.json")
	if err := os.WriteFile(report, []byte(`{"localRemotes": ["example.com/isolated"]}`), 0o644); err != nil {
		t.Fatal(err)
	}
	t.Setenv("HOME", filepath.Join(root, "home"))
	t.Setenv("HERDER_STATE_DIR", filepath.Join(root, "state"))
	t.Setenv("HERDER_SKILLS_DIR", filepath.Join(root, "skills"))
	t.Setenv("REPORT_CONFIG", report)
	t.Setenv("PATH", "/usr/bin:/bin")
	return root
}

// realHerderRepo builds a scratch git repo with one commit and returns its
// path and HEAD; remote, when non-empty, is added as origin.
func realHerderRepo(t *testing.T, root, remote string) (string, string) {
	t.Helper()
	repo := filepath.Join(root, "repo")
	if err := os.MkdirAll(repo, 0o755); err != nil {
		t.Fatal(err)
	}
	git := func(args ...string) string {
		t.Helper()
		cmd := exec.Command("git", append([]string{"-C", repo}, args...)...)
		cmd.Env = append(os.Environ(), "GIT_CONFIG_NOSYSTEM=1")
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("git %s: %v\n%s", strings.Join(args, " "), err, out)
		}
		return strings.TrimSpace(string(out))
	}
	git("init", "-q")
	git("config", "user.email", "contract@example.com")
	git("config", "user.name", "contract")
	if err := os.WriteFile(filepath.Join(repo, "f.txt"), []byte("hi\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	git("add", "f.txt")
	git("commit", "-qm", "init")
	if remote != "" {
		git("remote", "add", "origin", remote)
	}
	return repo, git("rev-parse", "HEAD")
}

// realHerderBackend wires a Backend to the real herder against the sandbox
// state dir. The pin check is a no-op: the contract under test is the herder
// argv and envelope, not the checkout pin.
func realHerderBackend(t *testing.T, bin, root, repo, head string) *Backend {
	t.Helper()
	return New(Config{
		Bin:          bin,
		Repo:         repo,
		StateDir:     filepath.Join(root, "state"),
		RunID:        "realcontract",
		RunDir:       filepath.Join(root, "rundir"),
		ExpectedHead: head,
		Deadline:     time.Minute,
	}, noopCheckPin)
}

// stubExecutorScripts writes the sandbox executor scripts herder runs for a
// Vibe dispatch when HERDER_SKILLS_DIR names a directory: a launch script that
// writes the run's identity files and a report, and a status script that
// reports the run finished. No model CLI is on PATH (/usr/bin:/bin) and no
// tokens are spent — only herder's own dispatch, worktree and clean paths run.
func stubExecutorScripts(t *testing.T, root, report string) {
	t.Helper()
	dir := filepath.Join(root, "skills", "vibe-implementer", "scripts")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	// launch_vibe.sh <worktree> <brief> <run-dir> -- <extras>: herder parses
	// RUN_DIR/PID/SESSION_ID out of stdout and confirms them against
	// <run-dir>/run.pid and <run-dir>/session-id.
	launch := "#!/bin/sh\n" +
		"WORK=$1; BRIEF=$2; DIR=$3\n" +
		"mkdir -p \"$DIR/out\"\n" +
		"printf '999999\\n' > \"$DIR/run.pid\"\n" +
		"printf 'session-%s\\n' \"$(basename \"$DIR\")\" > \"$DIR/session-id\"\n" +
		"cat > \"$DIR/final.md\" <<'REPORT_EOF'\n" + report + "REPORT_EOF\n" +
		"echo '{\"state\":\"finished\"}'\n" +
		"echo \"RUN_DIR=$DIR PID=999999 SESSION_ID=session-$(basename \"$DIR\")\"\n" +
		"exit 0\n"
	// status_vibe.sh <run-dir> [attempt]: herder reads state=, pid= and a
	// verdict: COMPLETED line to decide the run finished.
	status := "#!/bin/sh\n" +
		"DIR=$1\n" +
		"echo \"state=exited pid=$(cat \"$DIR/run.pid\") session=$(cat \"$DIR/session-id\") stream_age_s=1\"\n" +
		"echo 'verdict: COMPLETED'\n" +
		"exit 0\n"
	for name, body := range map[string]string{"launch_vibe.sh": launch, "status_vibe.sh": status} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(body), 0o755); err != nil {
			t.Fatal(err)
		}
	}
}

// assertNoWorkerLaunch fails when the sandbox state dir holds launch
// evidence: herder writes run.pid and launch*.log only when a worker starts.
func assertNoWorkerLaunch(t *testing.T, stateDir string) {
	t.Helper()
	if _, err := os.Stat(stateDir); err != nil {
		if os.IsNotExist(err) {
			return // nothing was ever written
		}
		t.Fatal(err)
	}
	err := filepath.Walk(stateDir, func(path string, info os.FileInfo, err error) error {
		if err != nil {
			return err
		}
		base := filepath.Base(path)
		if base == "run.pid" || strings.HasPrefix(base, "launch") && strings.HasSuffix(base, ".log") {
			t.Errorf("worker launch evidence: %s", path)
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
}
