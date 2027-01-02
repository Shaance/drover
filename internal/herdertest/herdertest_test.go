package herdertest_test

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/Shaance/drover/internal/herdertest"
)

// runStub executes the built stub once and returns its stdout and exit code. The environment is
// explicit about the scenario and the FIFO self-timeout so nothing ambient changes the outcome.
func runStub(t *testing.T, stateDir, scenario string, args ...string) (string, int) {
	t.Helper()
	bin := herdertest.BuildStub(t)
	cmd := exec.Command(bin, args...)
	cmd.Env = append(os.Environ(),
		"HERDER_STATE_DIR="+stateDir,
		"DROVER_STUB_SCENARIO="+scenario,
		"DROVER_STUB_FIFO_SELF_TIMEOUT=30s",
	)
	out, err := cmd.Output()
	code := 0
	var exitErr *exec.ExitError
	if errors.As(err, &exitErr) {
		code = exitErr.ExitCode()
	} else if err != nil {
		t.Fatalf("running stub: %v", err)
	}
	return string(out), code
}

func mustStub(t *testing.T, stateDir string, want int, args ...string) string {
	t.Helper()
	out, code := runStub(t, stateDir, "", args...)
	if code != want {
		t.Fatalf("exit %d, want %d: %s", code, want, out)
	}
	return out
}

// startChild starts cmd with exactly one Wait owner and returns a bounded join. The cleanup kills
// the child first when the test did not join it, so a failing test never leaks a stub.
func startChild(t *testing.T, cmd *exec.Cmd) (join func() error) {
	t.Helper()
	if err := cmd.Start(); err != nil {
		t.Fatalf("starting stub: %v", err)
	}
	done := make(chan error, 1)
	go func() { done <- cmd.Wait() }()
	joined := false
	t.Cleanup(func() {
		if joined {
			return
		}
		_ = cmd.Process.Kill()
		select {
		case <-done:
		case <-time.After(5 * time.Second):
			t.Errorf("stub still running at teardown")
		}
	})
	return func() error {
		select {
		case err := <-done:
			joined = true
			return err
		case <-time.After(5 * time.Second):
			return fmt.Errorf("stub did not exit within 5s")
		}
	}
}

func writeBrief(t *testing.T, dir, name, content string) string {
	t.Helper()
	path := filepath.Join(dir, name)
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
	return path
}

func envelopeData(t *testing.T, out string) map[string]any {
	t.Helper()
	var env map[string]any
	if err := json.Unmarshal([]byte(strings.TrimSpace(out)), &env); err != nil {
		t.Fatalf("bad envelope %q: %v", out, err)
	}
	data, _ := env["data"].(map[string]any)
	return data
}

func TestStubDispatchReceiptReplayAndConflict(t *testing.T) {
	t.Parallel()

	stateDir := t.TempDir()
	brief := writeBrief(t, t.TempDir(), "b.md", "brief one")
	args := []string{"--json", "dispatch", "--mode", "review", "--repo", "/repo", "--brief", brief,
		"--executor", "vibe", "--model", "m", "--request-id", "drover:r1:k:1", "--name", "lbl"}
	out := mustStub(t, stateDir, 0, args...)
	data := envelopeData(t, out)
	runID, _ := data["run_id"].(string)
	if runID == "" {
		t.Fatalf("no run_id in %v", data)
	}
	// Same request ID and byte-identical brief: replayed, same run ID.
	out = mustStub(t, stateDir, 0, args...)
	data = envelopeData(t, out)
	if data["outcome"] != "replayed" || data["run_id"] != runID {
		t.Fatalf("replay answered %v, want replayed with %s", data, runID)
	}
	if ids := herdertest.RunIDs(t, stateDir); len(ids) != 1 {
		t.Fatalf("replay created a second run: %v", ids)
	}
	// Same request ID, different brief bytes: request_conflict (dispatch shape).
	brief2 := writeBrief(t, t.TempDir(), "b2.md", "brief two")
	args2 := []string{"--json", "dispatch", "--mode", "review", "--repo", "/repo", "--brief", brief2,
		"--executor", "vibe", "--model", "m", "--request-id", "drover:r1:k:1", "--name", "lbl"}
	out = mustStub(t, stateDir, 1, args2...)
	if data := envelopeData(t, out); data["outcome"] != "request_conflict" {
		t.Fatalf("conflict answered %v", data)
	}
}

func TestStubWaitReportStatusLifecycle(t *testing.T) {
	t.Parallel()

	stateDir := t.TempDir()
	brief := writeBrief(t, t.TempDir(), "b.md", "brief")
	out, _ := runStub(t, stateDir, "", "--json", "dispatch", "--repo", "/repo", "--brief", brief,
		"--executor", "vibe", "--model", "m", "--request-id", "r:1")
	runID := envelopeData(t, out)["run_id"].(string)

	// A running run: wait times out, report has no content yet.
	out, code := runStub(t, stateDir, "", "--json", "wait", runID, "--repo", "/repo", "--timeout", "5")
	if code != 1 || envelopeData(t, out)["timed_out"] != true {
		t.Fatalf("wait on running run: exit %d out %s", code, out)
	}
	out = mustStub(t, stateDir, 1, "--json", "report", runID, "--repo", "/repo")

	// The worker finishes: wait reads finished, report returns the text.
	herdertest.SetRunState(t, stateDir, runID, "finished")
	herdertest.SetRunReport(t, stateDir, runID, "full report\n```json\n{}\n```\n")
	out = mustStub(t, stateDir, 0, "--json", "wait", runID, "--repo", "/repo", "--timeout", "5")
	out, code = runStub(t, stateDir, "", "--json", "report", runID, "--repo", "/repo")
	if code != 0 || !strings.Contains(out, "full report") {
		t.Fatalf("report: exit %d out %s", code, out)
	}

	// A missing run reads not_found for wait, status and report.
	for _, cmd := range []string{"wait", "status", "report"} {
		out, code = runStub(t, stateDir, "", "--json", cmd, "stub-9999", "--repo", "/repo")
		if code != 1 || envelopeData(t, out)["outcome"] != "not_found" {
			t.Fatalf("%s on missing run: exit %d out %s", cmd, code, out)
		}
	}
}

// TestStubStop: stop is accepted only in running or blocked (herder refuses
// any other state) and a missing run is an error.
func TestStubStop(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		name     string
		state    string // "" means no such run
		wantCode int
		want     string
	}{
		{"running", "running", 0, `"state":"stopped"`},
		{"blocked", "blocked", 0, `"state":"stopped"`},
		{"starting", "starting", 1, "cannot stop"},
		{"finished", "finished", 1, "cannot stop"},
		{"missing run", "", 1, "unknown run"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			stateDir := t.TempDir()
			brief := writeBrief(t, t.TempDir(), "b.md", "brief")
			out, _ := runStub(t, stateDir, "", "--json", "dispatch", "--repo", "/repo", "--brief", brief,
				"--executor", "vibe", "--model", "m", "--request-id", "r:1")
			runID := envelopeData(t, out)["run_id"].(string)
			if tc.state == "" {
				runID = "stub-9999"
			} else {
				herdertest.SetRunState(t, stateDir, runID, tc.state)
			}
			out, code := runStub(t, stateDir, "", "--json", "stop", runID)
			if code != tc.wantCode || !strings.Contains(out, tc.want) {
				t.Fatalf("stop: exit %d out %s, want exit %d containing %q", code, out, tc.wantCode, tc.want)
			}
		})
	}
}

func TestStubResumeAdvancesReportAndReplays(t *testing.T) {
	t.Parallel()

	stateDir := t.TempDir()
	brief := writeBrief(t, t.TempDir(), "b.md", "brief")
	out, _ := runStub(t, stateDir, "", "--json", "dispatch", "--repo", "/repo", "--brief", brief,
		"--executor", "vibe", "--model", "m", "--request-id", "r:1")
	runID := envelopeData(t, out)["run_id"].(string)
	herdertest.SetRunState(t, stateDir, runID, "finished")
	herdertest.SetRunReport(t, stateDir, runID, "turn one")

	delta := writeBrief(t, t.TempDir(), "d.md", "delta bytes")
	scenario := herdertest.WriteScenario(t, t.TempDir(), herdertest.Scenario{Rules: []herdertest.Rule{
		{Cmd: "resume", SetReport: "turn two"},
	}})
	resumeArgs := []string{"--json", "resume", runID, "--brief", delta, "--request-id", "r:1/fix"}
	out, code := runStub(t, stateDir, scenario, resumeArgs...)
	if code != 0 {
		t.Fatalf("resume: exit %d out %s", code, out)
	}
	out, _ = runStub(t, stateDir, "", "--json", "report", runID, "--repo", "/repo")
	if !strings.Contains(out, "turn two") {
		t.Fatalf("report after resume did not advance: %s", out)
	}
	// Replay with the same request ID and bytes: no second advance.
	out, code = runStub(t, stateDir, scenario, resumeArgs...)
	if code != 0 {
		t.Fatalf("resume replay: exit %d out %s", code, out)
	}
	out, _ = runStub(t, stateDir, "", "--json", "status", runID, "--repo", "/repo")
	if !strings.Contains(out, `"observed_attempt":2`) {
		t.Fatalf("resume replay advanced the attempt again: %s", out)
	}
	// Different bytes under the same request ID: herder's conflict error with data null — only dispatch answers outcome request_conflict.
	delta2 := writeBrief(t, t.TempDir(), "d2.md", "other delta")
	args2 := []string{"--json", "resume", runID, "--brief", delta2, "--request-id", "r:1/fix"}
	out, code = runStub(t, stateDir, scenario, args2...)
	if code != 1 || !strings.Contains(out, "already owns attempt 2 with different brief bytes") || strings.Contains(out, "request_conflict") {
		t.Fatalf("resume conflict: exit %d out %s, want herder's data-null error", code, out)
	}
	// The conflict carries data null exactly: a false, absent or non-null
	// data would read as no conflict data through a map assertion.
	var conflict struct{ Data json.RawMessage }
	if err := json.Unmarshal([]byte(strings.TrimSpace(out)), &conflict); err != nil {
		t.Fatalf("bad envelope %q: %v", out, err)
	}
	if string(conflict.Data) != "null" {
		t.Fatalf("resume conflict data %s, want null", conflict.Data)
	}
}

// TestStubDirectDispatchAndVerify pins the stub's direct-mode contract: a
// direct dispatch publishes a managed worktree run, verify --repo without
// --accept-with is refused (the declared cli.rs contract, enforced as a
// tripwire; the built 0.14.0 binary empirically accepts --repo as a scope
// filter), and verify without --repo appends a real-herder-shaped entry to
// data.run.verifications.
func TestStubDirectDispatchAndVerify(t *testing.T) {
	t.Parallel()

	stateDir := t.TempDir()
	brief := writeBrief(t, t.TempDir(), "b.md", "brief")
	out, code := runStub(t, stateDir, "", "--json", "dispatch", "--mode", "direct", "--repo", "/repo",
		"--worktree", "abc123", "--expected-head", "abc123", "--brief", brief,
		"--executor", "vibe", "--model", "m", "--request-id", "r:1", "--path", "src/")
	if code != 0 {
		t.Fatalf("direct dispatch: exit %d out %s", code, out)
	}
	data := envelopeData(t, out)
	runID := data["run_id"].(string)
	run := data["run"].(map[string]any)
	if run["source_repo"] != "/repo" || run["worktree_managed"] != true {
		t.Fatalf("direct run metadata = %v, want source_repo /repo and worktree_managed true", run)
	}
	if wt, _ := run["repo"].(string); !strings.Contains(wt, "worktrees") {
		t.Fatalf("direct run repo = %q, want the managed worktree path", wt)
	}
	// verify --repo without --accept-with: usage rejection, exit 2, data null.
	out, code = runStub(t, stateDir, "", "--json", "verify", runID, "--repo", "/repo", "--path", "src/", "--check", "true")
	if code != 2 || !strings.Contains(out, "accept-with") {
		t.Fatalf("verify --repo: exit %d out %s, want exit 2 naming --accept-with", code, out)
	}
	var rejected struct{ Data json.RawMessage }
	if err := json.Unmarshal([]byte(strings.TrimSpace(out)), &rejected); err != nil {
		t.Fatalf("bad envelope %q: %v", out, err)
	}
	if string(rejected.Data) != "null" {
		t.Fatalf("verify --repo data %s, want null", rejected.Data)
	}
	// verify without --repo: the Output::Run envelope carries the fresh entry
	// in data.run.verifications, with the scope row first and no top-level
	// data.verification. The worktree is not a git repo here, so the scope
	// row fails and the verdict is fail (exit 1) — the shape is what matters.
	out, code = runStub(t, stateDir, "", "--json", "verify", runID, "--path", "src/", "--check", "true")
	if code != 1 {
		t.Fatalf("verify: exit %d out %s, want exit 1 (fail verdict)", code, out)
	}
	if strings.Contains(out, `"verification":`) {
		t.Fatalf("verify reply carries a top-level data.verification: %s", out)
	}
	var reply struct {
		Data struct {
			Run struct {
				Verifications []struct {
					Verdict string `json:"verdict"`
					Attempt int    `json:"attempt"`
					Checks  []struct {
						Command  string `json:"command"`
						ExitCode *int   `json:"exit_code"`
					} `json:"checks"`
				} `json:"verifications"`
			} `json:"run"`
		} `json:"data"`
	}
	if err := json.Unmarshal([]byte(strings.TrimSpace(out)), &reply); err != nil {
		t.Fatalf("bad verify envelope %q: %v", out, err)
	}
	vs := reply.Data.Run.Verifications
	if len(vs) != 1 {
		t.Fatalf("verifications = %d entries, want 1 appended", len(vs))
	}
	if vs[0].Verdict != "fail" || vs[0].Attempt != 1 {
		t.Errorf("entry = %+v, want verdict fail on attempt 1", vs[0])
	}
	if len(vs[0].Checks) != 3 || vs[0].Checks[0].Command != "baseline scope" ||
		vs[0].Checks[1].Command != "collect_evidence.sh" || vs[0].Checks[2].Command != "true" {
		t.Errorf("checks = %+v, want scope, collector, then the user check", vs[0].Checks)
	}
	if vs[0].Checks[2].ExitCode == nil || *vs[0].Checks[2].ExitCode != 0 {
		t.Errorf("user check exit_code = %v, want 0 (true passes even when scope fails)", vs[0].Checks[2].ExitCode)
	}
}

// TestMain removes the process-scoped stub build directory once the package
// suite has finished.
func TestMain(m *testing.M) {
	code := m.Run()
	herdertest.RemoveBuildDirs()
	os.Exit(code)
}

// TestCopyRepoDisablesGpgSign: a machine whose global git config sets
// commit.gpgsign = true must not turn every commit in a copied template repo
// into a signing failure, so the template's own config disables it.
func TestCopyRepoDisablesGpgSign(t *testing.T) {
	home := t.TempDir()
	cfgPath := filepath.Join(home, ".gitconfig")
	if err := os.WriteFile(cfgPath, []byte("[commit]\n\tgpgsign = true\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	t.Setenv("HOME", home)
	t.Setenv("XDG_CONFIG_HOME", home)
	t.Setenv("GIT_CONFIG_GLOBAL", cfgPath)
	dir := t.TempDir()
	herdertest.CopyRepo(t, dir, herdertest.RepoTemplate{
		Branch:    "main",
		UserName:  "Test",
		UserEmail: "test@example.com",
		Files:     map[string]string{"tracked.txt": "hello\n"},
	})
	// Strip inherited GIT_* repository/index selectors so git commands target
	// dir alone even when go test runs inside a git hook, while keeping the
	// simulated global gpgsign=true config active.
	env := make([]string, 0, len(os.Environ())+4)
	for _, kv := range os.Environ() {
		if key, _, _ := strings.Cut(kv, "="); strings.HasPrefix(key, "GIT_") || key == "HOME" || key == "XDG_CONFIG_HOME" {
			continue
		}
		env = append(env, kv)
	}
	env = append(env,
		"HOME="+home,
		"XDG_CONFIG_HOME="+home,
		"GIT_CONFIG_GLOBAL="+cfgPath,
		"GIT_CONFIG_NOSYSTEM=1",
	)
	cmd := exec.Command("git", "-C", dir, "config", "--local", "commit.gpgsign")
	cmd.Env = env
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git config --local commit.gpgsign: %v\n%s", err, out)
	}
	if got := strings.TrimSpace(string(out)); got != "false" {
		t.Errorf("local commit.gpgsign = %q, want false", got)
	}
	if err := os.WriteFile(filepath.Join(dir, "tracked.txt"), []byte("edited\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	cmd = exec.Command("git", "-C", dir, "commit", "-qam", "second")
	cmd.Env = env
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("commit in a copied repo with global gpgsign: %v\n%s", err, out)
	}
}

// TestStubWaitScopeFidelity pins the stub's wait to real herder 0.14.0: the
// attempt and timed_out fields exist only on a --repo-scoped wait, and a
// missing run answers the structured not_found only when scoped — unscoped,
// Store::resolve fails with data null and its error text. A drover regression
// that drops --repo from a direct wait therefore fails loudly instead of
// settling on stub-only fields.
func TestStubWaitScopeFidelity(t *testing.T) {
	t.Parallel()

	stateDir := t.TempDir()
	brief := writeBrief(t, t.TempDir(), "b.md", "brief")
	out, _ := runStub(t, stateDir, "", "--json", "dispatch", "--repo", "/repo", "--brief", brief,
		"--executor", "vibe", "--model", "m", "--request-id", "r:1")
	runID := envelopeData(t, out)["run_id"].(string)
	herdertest.SetRunState(t, stateDir, runID, "finished")

	// Scoped wait: attempt and timed_out present.
	out = mustStub(t, stateDir, 0, "--json", "wait", runID, "--repo", "/repo", "--timeout", "5")
	var scoped struct {
		Data struct {
			Runs     []map[string]any `json:"runs"`
			TimedOut *bool            `json:"timed_out"`
		} `json:"data"`
	}
	if err := json.Unmarshal([]byte(strings.TrimSpace(out)), &scoped); err != nil {
		t.Fatalf("scoped wait envelope: %v", err)
	}
	if len(scoped.Data.Runs) != 1 || scoped.Data.Runs[0]["attempt"] != float64(1) {
		t.Errorf("scoped wait runs = %v, want one entry with attempt 1", scoped.Data.Runs)
	}
	if scoped.Data.TimedOut == nil || *scoped.Data.TimedOut {
		t.Errorf("scoped wait timed_out = %v, want present and false", scoped.Data.TimedOut)
	}

	// Unscoped wait on the same run: both fields omitted, like wait.rs derives
	// them from the repo scope only.
	out = mustStub(t, stateDir, 0, "--json", "wait", runID, "--timeout", "5")
	var unscoped struct {
		Data struct {
			Runs     []map[string]any `json:"runs"`
			TimedOut *bool            `json:"timed_out"`
		} `json:"data"`
	}
	if err := json.Unmarshal([]byte(strings.TrimSpace(out)), &unscoped); err != nil {
		t.Fatalf("unscoped wait envelope: %v", err)
	}
	if len(unscoped.Data.Runs) != 1 {
		t.Fatalf("unscoped wait runs = %v, want one entry", unscoped.Data.Runs)
	}
	if _, present := unscoped.Data.Runs[0]["attempt"]; present {
		t.Errorf("unscoped wait carries attempt %v; real herder omits it", unscoped.Data.Runs[0]["attempt"])
	}
	if unscoped.Data.TimedOut != nil {
		t.Errorf("unscoped wait carries timed_out %v; real herder omits it", *unscoped.Data.TimedOut)
	}

	// Missing run: scoped answers not_found, unscoped answers data null with
	// the resolve error text.
	out, code := runStub(t, stateDir, "", "--json", "wait", "stub-9999", "--repo", "/repo", "--timeout", "5")
	if code != 1 || envelopeData(t, out)["outcome"] != "not_found" {
		t.Errorf("scoped missing wait: exit %d out %s, want not_found", code, out)
	}
	out, code = runStub(t, stateDir, "", "--json", "wait", "stub-9999", "--timeout", "5")
	var missing struct {
		Data  json.RawMessage `json:"data"`
		Error string          `json:"error"`
	}
	if err := json.Unmarshal([]byte(strings.TrimSpace(out)), &missing); err != nil {
		t.Fatalf("unscoped missing wait envelope: %v", err)
	}
	if code != 1 || string(missing.Data) != "null" || !strings.Contains(missing.Error, "stub-9999") {
		t.Errorf("unscoped missing wait: exit %d data %s error %q, want exit 1, data null, error naming the run", code, missing.Data, missing.Error)
	}
}
