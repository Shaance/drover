package main

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"

	"github.com/Shaance/drover/internal/herdertest"
)

// builtinRunEnv is a repo whose own .drover/defaults.toml, .drover/workflows
// override and ~/.config override all exist: a --builtin run must see none of
// them.
func builtinRunEnv(t *testing.T, sc herdertest.Scenario) *cliEnv {
	t.Helper()
	e := newCLIEnv(t, sc)
	// A repo workflow override shadowing the built-in name, and a user one.
	repoWF := filepath.Join(e.repo, ".drover", "workflows")
	mustMkdir(t, repoWF)
	mustWrite(t, filepath.Join(repoWF, "panel.star"), []byte("def main():\n    fail(\"repo override\")\n"))
	userWF := filepath.Join(e.home, ".config", "drover", "workflows")
	mustMkdir(t, userWF)
	mustWrite(t, filepath.Join(userWF, "panel.star"), []byte("def main():\n    fail(\"user override\")\n"))
	// An untrusted repository defaults.toml that would inject the very keys
	// --builtin exists to keep out of an embedded workflow's args.
	defaults := filepath.Join(e.repo, ".drover", "defaults.toml")
	mustWrite(t, defaults, []byte("threat_model = \"repo-injected\"\ndeferred = true\ncheck_mode = \"off\"\n"))
	return e
}

// TestCallerContractBuiltinStrictResolution: --builtin resolves strictly from
// the embedded built-ins: a path-like script argument is refused (exit 2), the
// repo defaults.toml is ignored so it cannot inject keys, and neither override
// directory is consulted. Catches a mutation that lets --builtin fall back to
// the filesystem resolution path.
func TestCallerContractBuiltinStrictResolution(t *testing.T) {
	t.Parallel()

	t.Run("path-like script arguments are refused", func(t *testing.T) {
		t.Parallel()

		e := builtinRunEnv(t, herdertest.Scenario{})
		script := e.writeScript("one.star", "def main():\n    return 1\n")
		for _, bad := range []string{"./one.star", script, "panel.star"} {
			_, stderr, code := e.run("run", bad, "--repo", e.repo, "--builtin")
			if code != 2 {
				t.Errorf("--builtin %q: exit %d, want 2\nstderr: %s", bad, code, stderr)
			}
			if !strings.Contains(stderr, "--builtin") {
				t.Errorf("--builtin %q stderr %q, want the refusal named", bad, stderr)
			}
		}
	})
	t.Run("neither override directory is consulted", func(t *testing.T) {
		t.Parallel()

		e := builtinRunEnv(t, herdertest.Scenario{Rules: []herdertest.Rule{finishedWaitRule()}})
		// The repo and user overrides both call fail(); a builtin run of
		// "panel" must not reach either of them.
		arguments, err := json.Marshal(map[string]any{
			"prompt":  "Decide: ship?",
			"members": []any{map[string]any{"model": "m", "effort": "high", "role": "Decider"}},
		})
		if err != nil {
			t.Fatal(err)
		}
		argsPath := filepath.Join(t.TempDir(), "args.json")
		mustWrite(t, argsPath, arguments)
		stdout, stderr, code := e.run("run", "panel", "--repo", e.repo, "--builtin",
			"--route", "m=vibe:m1", "--args", argsPath)
		if code != 0 {
			t.Fatalf("--builtin run exit %d\nstdout: %s\nstderr: %s", code, stdout, stderr)
		}
		if strings.Contains(stderr, "using workflow override") || strings.Contains(stderr, "override") {
			t.Errorf("--builtin consulted an override directory:\n%s", stderr)
		}
	})
}

// TestCallerContractBuiltinIgnoresRepoDefaults proves the ignored defaults are
// real args, not just unused keys: a non-builtin run of the same repo DOES get
// the injected key, while --builtin does not. Catches a mutation that leaves
// defaults.toml in the args merge.
func TestCallerContractBuiltinIgnoresRepoDefaults(t *testing.T) {
	t.Parallel()

	e := builtinRunEnv(t, herdertest.Scenario{Rules: []herdertest.Rule{finishedWaitRule()}})
	script := e.writeScript("usesargs.star", `def main():
    return args.get("check_mode", "absent")
`)
	// Without --builtin the repo defaults.toml reaches the script.
	stdout, stderr, code := e.run("run", script, "--repo", e.repo)
	if code != 0 {
		t.Fatalf("run exit %d\n%s", code, stderr)
	}
	if strings.TrimSpace(stdout) != `"off"` {
		t.Fatalf("defaults.toml injection: stdout %q, want \"off\"", strings.TrimSpace(stdout))
	}
	// With --builtin the same run sees no injected key. The explicit script
	// path is refused, so use a built-in that reads a defaults key; panel
	// fails closed on a missing prompt, which is what a --builtin run needs
	// to avoid repo-provided members.
	argsPath := filepath.Join(t.TempDir(), "args.json")
	mustWrite(t, argsPath, []byte(`{"prompt": "Decide?", "members": [{"model": "m", "effort": "high", "role": "D"}]}`))
	_, stderr2, code2 := e.run("run", "panel", "--repo", e.repo, "--builtin", "--route", "m=vibe:m1", "--args", argsPath)
	if code2 != 0 {
		t.Fatalf("builtin run exit %d\n%s", code2, stderr2)
	}
	// The stored args.json of the --builtin run records exactly the
	// caller-provided keys: no repo default leaked into it.
	builtinRun := ""
	for _, id := range e.runs() {
		dir := filepath.Join(e.stateDir, "runs", id)
		var m struct {
			ScriptName string `json:"script_name"`
		}
		if err := json.Unmarshal(mustRead(t, filepath.Join(dir, "meta.json")), &m); err != nil {
			t.Fatal(err)
		}
		if m.ScriptName == "panel.star" {
			builtinRun = dir
		}
	}
	if builtinRun == "" {
		t.Fatalf("no builtin run directory among %v", e.runs())
	}
	data := mustRead(t, filepath.Join(builtinRun, "args.json"))
	if strings.Contains(string(data), "threat_model") || strings.Contains(string(data), "check_mode") {
		t.Errorf("--builtin args.json carries repo defaults: %s", data)
	}
}

// TestCallerContractOutPathsValidation: --result-out and --run-id-file refuse
// --check, symlinks and directories upfront (exit 2) before anything runs.
func TestCallerContractOutPathsValidation(t *testing.T) {
	t.Parallel()

	e := newCLIEnv(t, herdertest.Scenario{})
	script := e.writeScript("one.star", "def main():\n    return 1\n")
	dir := t.TempDir()
	link := filepath.Join(dir, "link")
	if err := os.Symlink(filepath.Join(dir, "target"), link); err != nil {
		t.Skipf("symlink: %v", err)
	}
	existingDir := filepath.Join(dir, "adir")
	mustMkdir(t, existingDir)

	for _, tc := range []struct {
		name string
		args []string
	}{
		{"result-out with --check", []string{"--result-out", filepath.Join(dir, "r.json"), "--check"}},
		{"run-id-file with --check", []string{"--run-id-file", filepath.Join(dir, "id"), "--check"}},
		{"result-out symlink", []string{"--result-out", link, "--route", "m=vibe:m1"}},
		{"run-id-file symlink", []string{"--run-id-file", link, "--route", "m=vibe:m1"}},
		{"result-out directory", []string{"--result-out", existingDir, "--route", "m=vibe:m1"}},
		{"run-id-file directory", []string{"--run-id-file", existingDir, "--route", "m=vibe:m1"}},
	} {
		args := append([]string{"run", script, "--repo", e.repo}, tc.args...)
		_, stderr, code := e.run(args...)
		if code != 2 {
			t.Errorf("%s: exit %d, want 2\nstderr: %s", tc.name, code, stderr)
		}
	}
	// resume's --result-out is validated the same way.
	if _, stderr, code := e.run("run", script, "--repo", e.repo, "--route", "m=vibe:m1"); code != 0 {
		t.Fatalf("seed run exit %d\n%s", code, stderr)
	}
	runID := e.runs()[0]
	if _, stderr, code := e.run("resume", runID, "--result-out", link); code != 2 {
		t.Errorf("resume --result-out symlink: exit %d, want 2\nstderr: %s", code, stderr)
	}
}

// TestCallerContractResultOutAndRunIDFile: --result-out mirrors result.json
// atomically on exit 0 and 3 (never on failure), and --run-id-file carries the
// run ID before the workflow starts. Catches a mutation that writes the mirror
// on the wrong terminal condition or after execution.
func TestCallerContractResultOutAndRunIDFile(t *testing.T) {
	t.Parallel()

	t.Run("exit 0 writes both", func(t *testing.T) {
		t.Parallel()

		e := newCLIEnv(t, herdertest.Scenario{Rules: []herdertest.Rule{finishedWaitRule()}})
		script := e.writeScript("one.star", oneAgentScript)
		outDir := t.TempDir()
		resultPath := filepath.Join(outDir, "result.json")
		idPath := filepath.Join(outDir, "run-id")
		// A stale result at the target path must be replaced, not appended to.
		mustWrite(t, resultPath, []byte("stale"))
		stdout, stderr, code := e.run("run", script, "--repo", e.repo, "--route", "m=vibe:m1",
			"--result-out", resultPath, "--run-id-file", idPath)
		if code != 0 {
			t.Fatalf("run exit %d\n%s", code, stderr)
		}
		got := strings.TrimSpace(string(mustRead(t, resultPath)))
		if got != strings.TrimSpace(stdout) {
			t.Errorf("--result-out %q, want the stdout result %q", got, strings.TrimSpace(stdout))
		}
		wantID := e.runs()[0]
		if id := strings.TrimSpace(string(mustRead(t, idPath))); id != wantID {
			t.Errorf("--run-id-file %q, want the run ID %q", id, wantID)
		}
	})
	t.Run("exit 3 still writes the mirror", func(t *testing.T) {
		t.Parallel()

		e := newCLIEnv(t, herdertest.Scenario{Rules: []herdertest.Rule{
			{Cmd: "wait", Match: map[string]string{"run": "stub-0001"}, SetState: "failed"},
			finishedWaitRule(),
		}})
		script := e.writeScript("one.star", oneAgentScript)
		resultPath := filepath.Join(t.TempDir(), "result.json")
		_, stderr, code := e.run("run", script, "--repo", e.repo, "--route", "m=vibe:m1",
			"--result-out", resultPath)
		if code != 3 {
			t.Fatalf("run exit %d, want 3\n%s", code, stderr)
		}
		if _, err := os.Stat(resultPath); err != nil {
			t.Errorf("--result-out missing on exit 3: %v", err)
		}
	})
	t.Run("a usage failure leaves no mirror", func(t *testing.T) {
		t.Parallel()

		e := newCLIEnv(t, herdertest.Scenario{})
		resultPath := filepath.Join(t.TempDir(), "result.json")
		// An unknown workflow name fails before the run is reserved.
		if _, _, code := e.run("run", "nosuch", "--repo", e.repo, "--result-out", resultPath); code != 2 {
			t.Fatalf("exit %d, want 2", code)
		}
		if _, err := os.Stat(resultPath); !errors.Is(err, os.ErrNotExist) {
			t.Errorf("--result-out created on a usage failure: %v", err)
		}
	})
	t.Run("resume writes the mirror", func(t *testing.T) {
		t.Parallel()

		e := newCLIEnv(t, herdertest.Scenario{Rules: []herdertest.Rule{finishedWaitRule()}})
		script := e.writeScript("one.star", oneAgentScript)
		if _, stderr, code := e.run("run", script, "--repo", e.repo, "--route", "m=vibe:m1"); code != 0 {
			t.Fatalf("run exit %d\n%s", code, stderr)
		}
		resultPath := filepath.Join(t.TempDir(), "resumed-result.json")
		// A stale file from an earlier invocation is unlinked, then rewritten.
		mustWrite(t, resultPath, []byte("stale"))
		stdout, stderr, code := e.run("resume", e.runs()[0], "--result-out", resultPath)
		if code != 0 {
			t.Fatalf("resume exit %d\n%s", code, stderr)
		}
		if got := strings.TrimSpace(string(mustRead(t, resultPath))); got != strings.TrimSpace(stdout) {
			t.Errorf("resume --result-out %q, want %q", got, strings.TrimSpace(stdout))
		}
	})
}

// TestCallerContractStaleOutUnlinkedOnFailure: a stale --result-out or
// --run-id-file from an earlier run is unlinked once the run owns it, so a
// failed invocation leaves the caller no misleading output. Catches a mutation
// that skips the unlink.
func TestCallerContractStaleOutUnlinkedOnFailure(t *testing.T) {
	t.Parallel()

	e := newCLIEnv(t, herdertest.Scenario{})
	outDir := t.TempDir()
	resultPath := filepath.Join(outDir, "result.json")
	idPath := filepath.Join(outDir, "run-id")
	mustWrite(t, resultPath, []byte(`{"stale":true}`))
	mustWrite(t, idPath, []byte("stale-id\n"))
	// The script fails at run time, after the run has taken ownership: the
	// stale files must be gone, and the new run ID must be on disk.
	script := e.writeScript("boom.star", "def main():\n    fail(\"boom\")\n")
	_, stderr, code := e.run("run", script, "--repo", e.repo, "--route", "m=vibe:m1",
		"--result-out", resultPath, "--run-id-file", idPath)
	if code != 1 {
		t.Fatalf("run exit %d, want 1\n%s", code, stderr)
	}
	if _, err := os.Stat(resultPath); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("stale --result-out survived a failed run: %v", err)
	}
	if id := strings.TrimSpace(string(mustRead(t, idPath))); id != e.runs()[0] {
		t.Errorf("--run-id-file %q, want the new run ID %q", id, e.runs()[0])
	}
}

// TestCallerContractRunIDFileBeforeExecution: --run-id-file is on disk before
// the workflow starts, so a SIGKILL mid-run still leaves the caller the ID.
// Catches a mutation that writes it after execution.
func TestCallerContractRunIDFileBeforeExecution(t *testing.T) {
	t.Parallel()

	fifo := filepath.Join(t.TempDir(), "gate")
	if err := syscall.Mkfifo(fifo, 0o600); err != nil {
		t.Skipf("mkfifo: %v", err)
	}
	e := newCLIEnv(t, herdertest.Scenario{Rules: []herdertest.Rule{{Cmd: "wait", Fifo: fifo}}})
	script := e.writeScript("one.star", oneAgentScript)
	idPath := filepath.Join(t.TempDir(), "run-id")
	c := e.startChild("run", script, "--repo", e.repo, "--route", "m=vibe:m1",
		"--run-id-file", idPath)
	// The wait blocks on the FIFO, so the run is in flight while the ID file
	// must already exist.
	waitForCondition(t, "--run-id-file to appear before execution finishes", func() bool {
		data, err := os.ReadFile(idPath)
		return err == nil && strings.TrimSpace(string(data)) != ""
	})
	id := strings.TrimSpace(string(mustRead(t, idPath)))
	if !strings.Contains(strings.Join(e.runs(), ","), id) {
		t.Errorf("--run-id-file %q is not a reserved run ID (%v)", id, e.runs())
	}
	c.kill(t)
}

// TestCallerContractDeadlineMetaVersion: a script passing deadline= stamps
// metaVersion 9 (a pre-v9 binary rejects the option), while an ordinary script
// keeps its lower tier. Catches a mutation that bumps every run to 9 or drops
// the gate.
func TestCallerContractDeadlineMetaVersion(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		name    string
		script  string
		wantVer float64
	}{
		{
			name: "deadline option stamps v9",
			script: `def main():
    return agent("review", model="m", deadline="5m")
`,
			wantVer: 9,
		},
		{
			name: "no deadline keeps the lower tier",
			script: `def main():
    return agent("review", model="m")
`,
			wantVer: 5, // infra retry enabled, nothing higher
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			e := newCLIEnv(t, herdertest.Scenario{Rules: []herdertest.Rule{finishedWaitRule()}})
			script := e.writeScript("one.star", tc.script)
			if _, stderr, code := e.run("run", script, "--repo", e.repo, "--route", "m=vibe:m1"); code != 0 {
				t.Fatalf("run exit %d\n%s", code, stderr)
			}
			if got := e.readMeta(t, e.runDir())["version"]; got != tc.wantVer {
				t.Errorf("meta.json version = %v, want %v", got, tc.wantVer)
			}
		})
	}
}

// TestCallerContractResumeDeadlinePrecedence: the per-call deadline precedence
// matrix over real CLI invocations with a heterogeneous script. A crash during
// the first wait leaves the attempt open, so each resume re-attaches and
// issues its own wait whose --timeout shows the deadline that actually applied.
// Catches a mutation that lets a plain resume replace the script deadline, or
// lets an explicit override lower a script's larger budget.
func TestCallerContractResumeDeadlinePrecedence(t *testing.T) {
	t.Parallel()

	// One call asks for 45m; the run default is set by the flags.
	scriptSrc := `def main():
    return agent("one", model="m", label="withdeadline", deadline="45m")
`
	// Every wait crashes so each invocation leaves the attempt open and the
	// NEXT invocation re-attaches with a fresh wait whose --timeout shows the
	// deadline that actually applied.
	e := newCLIEnv(t, herdertest.Scenario{Rules: []herdertest.Rule{
		{Cmd: "wait", Crash: 70},
	}})
	script := e.writeScript("one.star", scriptSrc)
	// 1) run with --deadline 2m: the script's 45m wins.
	if _, stderr, code := e.run("run", script, "--repo", e.repo, "--route", "m=vibe:m1",
		"--deadline", "2m"); code == 0 {
		t.Fatalf("run exit 0, want the crashed wait reported\n%s", stderr)
	}
	runID := e.runs()[0]
	if got := timeoutAfter(t, e, 0); !nearTimeout(got, 2700) {
		t.Errorf("run wait --timeout %q, want ~2700 (the script's 45m over the 2m run default)", got)
	}
	// 2) a plain resume (no --deadline): the script's 45m still applies, not
	// the stored 2m run default.
	assertResumeWaitTimeout(t, e, runID, "resume", nil, 2700,
		"plain resume wait --timeout %q, want ~2700 (the script's 45m)")
	// 3) an explicit resume --deadline 90m raises it to max(45m, 90m) = 90m.
	assertResumeWaitTimeout(t, e, runID, "resume --deadline", []string{"--deadline", "90m"}, 5400,
		"resume --deadline wait --timeout %q, want ~5400 (max(45m, 90m))")
	m, err := readMeta(e.runDir())
	if err != nil {
		t.Fatal(err)
	}
	if m.Deadline != "1h30m0s" {
		t.Errorf("stored deadline = %q, want 1h30m0s (the explicit override persists)", m.Deadline)
	}
	if m.Version != metaVersionDeadline {
		t.Errorf("resumed version = %d, want %d", m.Version, metaVersionDeadline)
	}
	// 4) a resume --deadline 5m never weakens the script's 45m.
	// The wait counts down from the attempt's journaled dispatch time, so a
	// re-attached attempt's timeout is a second or two under 2700.
	assertResumeWaitTimeout(t, e, runID, "resume --deadline 5m", []string{"--deadline", "5m"}, 2700,
		"resume --deadline 5m wait --timeout %q, want ~2700 (the script's 45m preserved)")
}

// assertResumeWaitTimeout runs one resume (labelled by what in its failure
// message) and asserts it logged a NEW wait whose --timeout is within
// nearTimeout's tolerance of want. extra are the flags passed after the run ID.
// A resume must never satisfy a step with an earlier invocation's wait.
func assertResumeWaitTimeout(t *testing.T, e *cliEnv, runID, what string, extra []string, want int, msg string) {
	t.Helper()
	before := waitCount(e)
	if _, stderr, code := e.run(append([]string{"resume", runID}, extra...)...); code == 2 {
		t.Fatalf("%s exit %d\n%s", what, code, stderr)
	}
	if got := timeoutAfter(t, e, before); !nearTimeout(got, want) {
		t.Errorf(msg, got)
	}
}

// waitCount returns how many wait entries the stub log holds so far: each step
// must add a NEW wait, so a stale prior invocation's wait can never satisfy a
// later step's assertion.
func waitCount(e *cliEnv) int {
	n := 0
	for _, entry := range herdertest.ReadLog(e.t, e.herderDir) {
		if entry.Command() == "wait" {
			n++
		}
	}
	return n
}

// timeoutAfter asserts one new wait was logged since before, and returns its
// --timeout.
func timeoutAfter(t *testing.T, e *cliEnv, before int) string {
	t.Helper()
	var got string
	n := 0
	for _, entry := range herdertest.ReadLog(t, e.herderDir) {
		if entry.Command() == "wait" {
			n++
			if n > before {
				got = entry.Flag("timeout")
			}
		}
	}
	if n <= before {
		t.Fatalf("no NEW wait logged (had %d, still %d): the step reused an earlier invocation's wait", before, n)
	}
	return got
}

// nearTimeout reports whether the decimal timeout is within 30 seconds of want:
// a re-attached attempt counts its remaining budget down from the journaled
// dispatch time, so it drifts a little under the deadline.
func nearTimeout(got string, want int) bool {
	const tolerance = 30
	n, err := strconv.Atoi(got)
	if err != nil {
		return false
	}
	d := n - want
	return d <= tolerance && d >= -tolerance
}

// TestCallerContractLSPartialStatus: printLSRowsView shows "partial" strictly
// in the human TTY view for an ok run with failed calls, and never in the
// piped view or for a genuinely ok run. Catches a mutation that reads the
// persisted status or leaks the word into the machine contract.
func TestCallerContractLSPartialStatus(t *testing.T) {
	t.Parallel()

	failed := 2
	zero := 0
	done, seen := 3, 5
	rows := []runRow{
		{RunID: "run-a", Status: "ok", Repo: "/repo", Done: &done, Seen: &seen, Failed: &failed},
		{RunID: "run-b", Status: "ok", Repo: "/repo", Done: &done, Seen: &seen, Failed: &zero},
	}
	var tty, piped strings.Builder
	printLSRowsView(&tty, rows, true, true)
	printLSRowsView(&piped, rows, true, false)
	if line := lsRow(tty.String(), "run-a"); !strings.Contains(line, "partial") {
		t.Errorf("TTY failed-call row %q, want partial in the STATUS column", line)
	}
	if line := lsRow(tty.String(), "run-b"); strings.Contains(line, "partial") {
		t.Errorf("TTY clean row %q must not read partial", line)
	}
	if strings.Contains(piped.String(), "partial") {
		t.Errorf("piped output leaked the human-only partial status:\n%s", piped.String())
	}
	// The persisted status is untouched: --json and every other reader keep ok.
	if rows[0].Status != "ok" {
		t.Errorf("row status = %q, want ok (partial is display-only)", rows[0].Status)
	}
}

// TestCallerContractResumeDoesNotUpgradeLegacyVersion: resuming a pre-v9 run
// whose stored script passes deadline= through a load()ed helper must NOT
// upgrade meta.Version to 9, and the resume must fail closed at exit 1 with the
// legacy deadline refusal (proving the CLI actually wires Config.DisableDeadline
// into the engine). A genuine v9 run already records 9 (the `want > m.Version`
// branch preserves it); re-deriving the tier on resume would push a v3-v8 run
// to v9 and silently switch off its DisableFallbacks, DisableComposition,
// pre-v5 route grammar and land_dag v8 gates.
func TestCallerContractResumeDoesNotUpgradeLegacyVersion(t *testing.T) {
	t.Parallel()

	t.Run("load()ed helper deadline is refused and never bumps the version", func(t *testing.T) {
		t.Parallel()
		assertLoadedHelperDeadlineResumesRefused(t)
	})
	t.Run("non-builtin helper with deadline= never stamps v9", func(t *testing.T) {
		t.Parallel()
		assertUserDefDeadlineNeverStampsV9(t)
	})
}

// assertLoadedHelperDeadlineResumesRefused runs a script whose load()ed helper
// passes deadline=, downgrades the stored run to a legacy v8 version, and
// asserts the resume fails closed at exit 1 with the legacy deadline refusal
// while leaving meta.Version at v8.
func assertLoadedHelperDeadlineResumesRefused(t *testing.T) {
	t.Helper()

	e := newCLIEnv(t, herdertest.Scenario{Rules: []herdertest.Rule{finishedWaitRule()}})
	// A repo-local helper module that passes deadline=, loaded by the
	// script: the exact shape a resume-time re-scan would see.
	helper := filepath.Join(e.work, "helper.star")
	mustWrite(t, helper, []byte("def review():\n    return agent(\"inner\", model=\"m\", deadline=\"5m\")\n"))
	script := e.writeScript("main.star", "load(\"./helper.star\", \"review\")\n\ndef main():\n    return review()\n")
	if _, stderr, code := e.run("run", script, "--repo", e.repo, "--route", "m=vibe:m1"); code != 0 {
		t.Fatalf("run exit %d\n%s", code, stderr)
	}
	runDir := e.runDir()
	m, err := readMeta(runDir)
	if err != nil {
		t.Fatal(err)
	}
	if m.Version != metaVersionDeadline {
		t.Fatalf("fresh run version = %d, want %d (the script uses deadline=)", m.Version, metaVersionDeadline)
	}
	// Downgrade the stored version to a legacy v8 run and resume it.
	m.Version = metaVersionComposed
	if err := writeMeta(runDir, m); err != nil {
		t.Fatal(err)
	}
	_, stderr, code := e.run("resume", e.runs()[0])
	if code != 1 {
		t.Fatalf("resume exit %d, want 1 (the legacy deadline refusal)\nstderr: %s", code, stderr)
	}
	if !strings.Contains(stderr, "deadline= is disabled") {
		t.Errorf("stderr %q, want the pre-v9 deadline refusal (DisableDeadline wired into the engine)", stderr)
	}
	m2, err := readMeta(runDir)
	if err != nil {
		t.Fatal(err)
	}
	if m2.Version != metaVersionComposed {
		t.Errorf("resumed pre-v9 run version = %d, want %d (a resume never re-derives the deadline tier)", m2.Version, metaVersionComposed)
	}
}

// assertUserDefDeadlineNeverStampsV9 runs a script that passes deadline= to a
// user `def` (not agent/implement): it never reaches a drover option parser,
// so it stamps no v9 tier and a resume keeps the run's version.
func assertUserDefDeadlineNeverStampsV9(t *testing.T) {
	t.Helper()

	e := newCLIEnv(t, herdertest.Scenario{Rules: []herdertest.Rule{finishedWaitRule()}})
	script := e.writeScript("helpercall.star", `def helper(x, deadline="1m"):
    return agent("inner", model="m")

def main():
    return helper("p", deadline="2m")
`)
	if _, stderr, code := e.run("run", script, "--repo", e.repo, "--route", "m=vibe:m1"); code != 0 {
		t.Fatalf("run exit %d\n%s", code, stderr)
	}
	runDir := e.runDir()
	m, err := readMeta(runDir)
	if err != nil {
		t.Fatal(err)
	}
	if m.Version >= metaVersionDeadline {
		t.Fatalf("run version = %d, want below %d (deadline= went to a user def)", m.Version, metaVersionDeadline)
	}
	before := m.Version
	if _, stderr, code := e.run("resume", e.runs()[0]); code != 0 {
		t.Fatalf("resume exit %d, want 0 (no deadline= reaches a builtin)\nstderr: %s", code, stderr)
	}
	m2, err := readMeta(runDir)
	if err != nil {
		t.Fatal(err)
	}
	if m2.Version != before {
		t.Errorf("resumed version = %d, want %d unchanged", m2.Version, before)
	}
}

// TestCallerContractResumeMirrorFailureKeepsCanonicalResult: when the
// --result-out cleanup fails on resume, the resume exits before unlinking the
// canonical <runDir>/result.json, so a previously "ok" run stays readable by
// `drover result`. Catches a mutation that unlinks result.json first.
func TestCallerContractResumeMirrorFailureKeepsCanonicalResult(t *testing.T) {
	t.Parallel()

	e := newCLIEnv(t, herdertest.Scenario{Rules: []herdertest.Rule{finishedWaitRule()}})
	script := e.writeScript("one.star", oneAgentScript)
	if _, stderr, code := e.run("run", script, "--repo", e.repo, "--route", "m=vibe:m1"); code != 0 {
		t.Fatalf("run exit %d\n%s", code, stderr)
	}
	runID := e.runs()[0]
	if stdout, stderr, code := e.run("result", runID); code != 0 || !strings.Contains(stdout, "approve") {
		t.Fatalf("result before resume: exit %d stdout %q stderr %s", code, stdout, stderr)
	}
	// A read-only parent directory passes every upfront check (the file is a
	// plain regular file), then makes the resume's os.Remove of the stale
	// mirror fail with EACCES: the exact removal-phase failure the ordering
	// guards.
	outDir := t.TempDir()
	mirror := filepath.Join(outDir, "result.json")
	mustWrite(t, mirror, []byte(`{"stale":true}`))
	if err := os.Chmod(outDir, 0o555); err != nil {
		t.Skipf("chmod: %v", err)
	}
	t.Cleanup(func() { _ = os.Chmod(outDir, 0o755) })
	_, stderr, code := e.run("resume", runID, "--result-out", mirror)
	if code != 1 {
		t.Fatalf("resume with an unremovable mirror: exit %d, want 1 (the removal failure)\nstderr: %s", code, stderr)
	}
	if !strings.Contains(stderr, "removing stale") || !strings.Contains(stderr, mirror) {
		t.Errorf("stderr %q, want the mirror cleanup failure naming %s", stderr, mirror)
	}
	// The canonical result.json survived the refused resume.
	if stdout, stderr, code := e.run("result", runID); code != 0 || !strings.Contains(stdout, "approve") {
		t.Errorf("canonical result lost after a refused resume: exit %d stdout %q stderr %s", code, stdout, stderr)
	}
}

// TestCallerContractOutPathRepoBoundary: an output path inside the repository
// is refused unless it is symlink-free and git-ignored, and a path whose
// parent does not exist is refused before any run directory is created.
func TestCallerContractOutPathRepoBoundary(t *testing.T) {
	t.Parallel()

	t.Run("symlinked parent inside repo is refused", func(t *testing.T) {
		t.Parallel()
		assertSymlinkedParentInRepoRefused(t)
	})
	t.Run("unignored path inside repo is refused upfront", func(t *testing.T) {
		t.Parallel()
		assertUnignoredRepoPathRefused(t)
	})
	t.Run("git-ignored path inside repo succeeds without pin drift", func(t *testing.T) {
		t.Parallel()
		assertIgnoredRepoPathSucceeds(t)
	})
	t.Run("missing parent directory is refused", func(t *testing.T) {
		t.Parallel()
		assertMissingParentRefused(t)
	})
	t.Run("identical result-out and run-id-file are refused", func(t *testing.T) {
		t.Parallel()
		assertSameOutPathsRefused(t)
	})
}

// runRefusesOut runs `drover run` with --result-out out and asserts it fails at
// exit 2 naming want, returning the stderr for further assertions.
func runRefusesOut(t *testing.T, e *cliEnv, script, out, want, what string) string {
	t.Helper()
	_, stderr, code := e.run("run", script, "--repo", e.repo, "--route", "m=vibe:m1", "--result-out", out)
	if code != 2 {
		t.Fatalf("%s: exit %d, want 2\nstderr: %s", what, code, stderr)
	}
	if !strings.Contains(stderr, want) {
		t.Errorf("%s: stderr %q, want %q named", what, stderr, want)
	}
	return stderr
}

// assertSymlinkedParentInRepoRefused: a repo-controlled symlink component under
// the checkout is refused, leaving the outside target untouched and no run
// directory created.
func assertSymlinkedParentInRepoRefused(t *testing.T) {
	t.Helper()

	e := newCLIEnv(t, herdertest.Scenario{Rules: []herdertest.Rule{finishedWaitRule()}})
	script := e.writeScript("one.star", oneAgentScript)
	sentinel := filepath.Join(t.TempDir(), "sentinel")
	mustWrite(t, sentinel, []byte("keep"))
	// A repo-controlled symlink component under the checkout.
	linkDir := filepath.Join(e.repo, "out")
	if err := os.Symlink(filepath.Dir(sentinel), linkDir); err != nil {
		t.Skipf("symlink: %v", err)
	}
	runRefusesOut(t, e, script, filepath.Join(linkDir, "result.json"), "symlink", "symlinked parent")
	if got := string(mustRead(t, sentinel)); got != "keep" {
		t.Errorf("sentinel clobbered: %q", got)
	}
	if n := len(e.runs()); n != 0 {
		t.Errorf("runs = %d, want 0 (the refusal precedes run creation)", n)
	}
}

// assertUnignoredRepoPathRefused: an unignored in-repo output is refused before
// the run is created and the output file is never written.
func assertUnignoredRepoPathRefused(t *testing.T) {
	t.Helper()

	e := newCLIEnv(t, herdertest.Scenario{Rules: []herdertest.Rule{finishedWaitRule()}})
	script := e.writeScript("one.star", oneAgentScript)
	out := filepath.Join(e.repo, "result.json")
	runRefusesOut(t, e, script, out, "not git-ignored", "unignored repo path")
	if n := len(e.runs()); n != 0 {
		t.Errorf("runs = %d, want 0", n)
	}
	if _, err := os.Stat(out); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("output file created despite the refusal: %v", err)
	}
}

// assertIgnoredRepoPathSucceeds: an in-repo output ignored through
// .git/info/exclude (the documented remedy) writes the mirror and leaves the
// recorded pin untouched, so a resume verifies cleanly.
func assertIgnoredRepoPathSucceeds(t *testing.T) {
	t.Helper()

	e := newCLIEnv(t, herdertest.Scenario{Rules: []herdertest.Rule{finishedWaitRule()}})
	script := e.writeScript("one.star", oneAgentScript)
	infoDir := filepath.Join(e.repo, ".git", "info")
	mustMkdir(t, infoDir)
	mustWrite(t, filepath.Join(infoDir, "exclude"), []byte(".vibe-council/\n"))
	outDir := filepath.Join(e.repo, ".vibe-council", "round-1")
	mustMkdir(t, outDir)
	out := filepath.Join(outDir, "result.json")
	stdout, stderr, code := e.run("run", script, "--repo", e.repo, "--route", "m=vibe:m1", "--result-out", out)
	if code != 0 {
		t.Fatalf("ignored repo path: exit %d, want 0\nstderr: %s", code, stderr)
	}
	if got := strings.TrimSpace(string(mustRead(t, out))); got != strings.TrimSpace(stdout) {
		t.Errorf("--result-out %q, want the stdout result %q", got, strings.TrimSpace(stdout))
	}
	// The ignored file did not move the pin: a resume (which verifies the
	// recorded pin) succeeds.
	if _, stderr, code := e.run("resume", e.runs()[0]); code != 0 {
		t.Errorf("resume after an ignored in-repo write: exit %d, want 0 (no pin drift)\nstderr: %s", code, stderr)
	}
}

// assertMissingParentRefused: a typo'd parent directory is refused before any
// run directory is reserved.
func assertMissingParentRefused(t *testing.T) {
	t.Helper()

	e := newCLIEnv(t, herdertest.Scenario{Rules: []herdertest.Rule{finishedWaitRule()}})
	script := e.writeScript("one.star", oneAgentScript)
	out := filepath.Join(t.TempDir(), "no-such-dir", "result.json")
	runRefusesOut(t, e, script, out, "parent directory", "missing parent")
	if n := len(e.runs()); n != 0 {
		t.Errorf("runs = %d, want 0 (no run dir reserved for a bad output path)", n)
	}
}

// assertSameOutPathsRefused: one path for both --result-out and --run-id-file
// is refused, since the run-ID file would be overwritten by the mirror.
func assertSameOutPathsRefused(t *testing.T) {
	t.Helper()

	e := newCLIEnv(t, herdertest.Scenario{Rules: []herdertest.Rule{finishedWaitRule()}})
	script := e.writeScript("one.star", oneAgentScript)
	out := filepath.Join(t.TempDir(), "same")
	_, stderr, code := e.run("run", script, "--repo", e.repo, "--route", "m=vibe:m1",
		"--result-out", out, "--run-id-file", out)
	if code != 2 {
		t.Fatalf("identical paths: exit %d, want 2\nstderr: %s", code, stderr)
	}
	if !strings.Contains(stderr, "same path") {
		t.Errorf("stderr %q, want the collision refusal named", stderr)
	}
}

// TestCallerContractOutPathSymlinkSafety: a caller output path is resolved
// physically and fail-closed, never lexically:
//   - `repo/link/../secret.json` refuses the in-repo symlink BEFORE `..` can
//     collapse it (filepath.Abs would silently rewrite it to repo/secret.json);
//   - an external symlink pointing INTO the repo is refused when its target is
//     not git-ignored (it would otherwise write into the checkout);
//   - two spellings that resolve to the same physical parent are caught by the
//     collision check (a /var alias or a symlinked parent).
func TestCallerContractOutPathSymlinkSafety(t *testing.T) {
	t.Parallel()

	t.Run("repo link followed by .. is refused before collapsing", func(t *testing.T) {
		t.Parallel()

		e := newCLIEnv(t, herdertest.Scenario{Rules: []herdertest.Rule{finishedWaitRule()}})
		script := e.writeScript("one.star", oneAgentScript)
		outside := t.TempDir()
		sentinel := filepath.Join(outside, "secret.json")
		mustWrite(t, sentinel, []byte("untouched"))
		// A repo-controlled symlink whose target is the outside directory.
		if err := os.Symlink(outside, filepath.Join(e.repo, "link")); err != nil {
			t.Skipf("symlink: %v", err)
		}
		// filepath.Abs("repo/link/../secret.json") would clean to
		// repo/secret.json, hiding the link entirely. Build the string without
		// filepath.Join (which cleans) so drover sees the raw spelling.
		sep := string(os.PathSeparator)
		out := e.repo + sep + "link" + sep + ".." + sep + "secret.json"
		_, stderr, code := e.run("run", script, "--repo", e.repo, "--route", "m=vibe:m1", "--result-out", out)
		if code != 2 {
			t.Fatalf("link/../ path: exit %d, want 2\nstderr: %s", code, stderr)
		}
		if !strings.Contains(stderr, "symlink") {
			t.Errorf("stderr %q, want the symlink refusal named", stderr)
		}
		if got := string(mustRead(t, sentinel)); got != "untouched" {
			t.Errorf("sentinel clobbered: %q", got)
		}
		if n := len(e.runs()); n != 0 {
			t.Errorf("runs = %d, want 0 (the refusal precedes any run)", n)
		}
	})
	t.Run("external symlink into an unignored repo path is refused", func(t *testing.T) {
		t.Parallel()

		e := newCLIEnv(t, herdertest.Scenario{Rules: []herdertest.Rule{finishedWaitRule()}})
		script := e.writeScript("one.star", oneAgentScript)
		sub := filepath.Join(e.repo, "sub")
		mustMkdir(t, sub)
		// An operator-side alias that resolves into the checkout.
		alias := filepath.Join(t.TempDir(), "alias")
		if err := os.Symlink(sub, alias); err != nil {
			t.Skipf("symlink: %v", err)
		}
		out := filepath.Join(alias, "result.json")
		_, stderr, code := e.run("run", script, "--repo", e.repo, "--route", "m=vibe:m1", "--result-out", out)
		if code != 2 {
			t.Fatalf("external alias into repo: exit %d, want 2\nstderr: %s", code, stderr)
		}
		if !strings.Contains(stderr, "not git-ignored") {
			t.Errorf("stderr %q, want the git-ignored refusal named", stderr)
		}
		if n := len(e.runs()); n != 0 {
			t.Errorf("runs = %d, want 0", n)
		}
	})
	t.Run("alias spellings of one physical parent collide", func(t *testing.T) {
		t.Parallel()

		e := newCLIEnv(t, herdertest.Scenario{Rules: []herdertest.Rule{finishedWaitRule()}})
		script := e.writeScript("one.star", oneAgentScript)
		real := t.TempDir()
		alias := filepath.Join(t.TempDir(), "alias")
		if err := os.Symlink(real, alias); err != nil {
			t.Skipf("symlink: %v", err)
		}
		// Two different spellings reaching the same physical file.
		_, stderr, code := e.run("run", script, "--repo", e.repo, "--route", "m=vibe:m1",
			"--result-out", filepath.Join(real, "same"),
			"--run-id-file", filepath.Join(alias, "same"))
		if code != 2 {
			t.Fatalf("alias collision: exit %d, want 2\nstderr: %s", code, stderr)
		}
		if !strings.Contains(stderr, "same path") {
			t.Errorf("stderr %q, want the collision refusal named", stderr)
		}
	})
}

// TestCallerContractPathIgnoredIsIndexAware: a tracked file matching .gitignore
// is NOT ignorable (git check-ignore reports it tracked), so a caller output
// path over it is refused with its contents untouched; and git metadata under
// .git/ is never ignorable even when the repo's ignore rules would match it.
func TestCallerContractPathIgnoredIsIndexAware(t *testing.T) {
	t.Parallel()

	t.Run("tracked file matching .gitignore is refused untouched", func(t *testing.T) {
		t.Parallel()

		e := newCLIEnv(t, herdertest.Scenario{Rules: []herdertest.Rule{finishedWaitRule()}})
		script := e.writeScript("one.star", oneAgentScript)
		// Track a file, then add an ignore rule that matches it: with
		// --no-index the ignore rule alone would report it ignorable.
		mustWrite(t, filepath.Join(e.repo, "tracked.json"), []byte("committed\n"))
		git(t, e.repo, "add", "tracked.json")
		git(t, e.repo, "-c", "user.email=t@e", "-c", "user.name=t", "commit", "-q", "-m", "track it")
		mustWrite(t, filepath.Join(e.repo, ".gitignore"), []byte("*.json\n"))
		git(t, e.repo, "add", ".gitignore")
		git(t, e.repo, "-c", "user.email=t@e", "-c", "user.name=t", "commit", "-q", "-m", "ignore json")
		// Uncommitted content the caller output must never clobber.
		mustWrite(t, filepath.Join(e.repo, "tracked.json"), []byte("uncommitted work\n"))
		out := filepath.Join(e.repo, "tracked.json")
		_, stderr, code := e.run("run", script, "--repo", e.repo, "--route", "m=vibe:m1", "--result-out", out)
		if code != 2 {
			t.Fatalf("tracked+gitingored path: exit %d, want 2\nstderr: %s", code, stderr)
		}
		if !strings.Contains(stderr, "not git-ignored") {
			t.Errorf("stderr %q, want the git-ignored refusal named", stderr)
		}
		if got := string(mustRead(t, out)); got != "uncommitted work\n" {
			t.Errorf("tracked file clobbered: %q", got)
		}
	})
	t.Run(".git metadata is never ignorable", func(t *testing.T) {
		t.Parallel()

		for _, rule := range []string{"*\n", ".git/\n"} {
			e := newCLIEnv(t, herdertest.Scenario{Rules: []herdertest.Rule{finishedWaitRule()}})
			script := e.writeScript("one.star", oneAgentScript)
			mustWrite(t, filepath.Join(e.repo, ".gitignore"), []byte(rule))
			out := filepath.Join(e.repo, ".git", "HEAD")
			_, stderr, code := e.run("run", script, "--repo", e.repo, "--route", "m=vibe:m1", "--result-out", out)
			if code != 2 {
				t.Errorf(".gitignore %q: .git/HEAD output exit %d, want 2\nstderr: %s", rule, code, stderr)
			}
			if !strings.Contains(stderr, "git metadata") {
				t.Errorf(".gitignore %q: stderr %q, want the git-metadata refusal named", rule, stderr)
			}
			if n := len(e.runs()); n != 0 {
				t.Errorf(".gitignore %q: runs = %d, want 0", rule, n)
			}
		}
	})
}
