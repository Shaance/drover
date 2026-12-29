package herder

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/Shaance/drover/internal/engine"
	"github.com/Shaance/drover/internal/herdertest"
)

// newDirectRepo builds a scratch git repo with one commit on src/app.txt and
// returns its path and HEAD, the pinned base SHA direct calls use.
func newDirectRepo(t *testing.T) (string, string) {
	t.Helper()
	repo := t.TempDir()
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
	git("config", "user.email", "direct@example.com")
	git("config", "user.name", "direct")
	git("config", "commit.gpgsign", "false")
	if err := os.MkdirAll(filepath.Join(repo, "src"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(repo, "src", "app.txt"), []byte("v1\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	git("add", "src/app.txt")
	git("commit", "-qm", "init")
	return repo, git("rev-parse", "HEAD")
}

// newDirectBackendAt wires a Backend to the stub herder against a real source
// repo, with caller-chosen state and run directories so checkPin closures can
// observe the stub log. The stub environment rides on Config.ExtraEnv (merged
// onto every child process env) so parallel tests never touch process-wide
// state.
func newDirectBackendAt(t *testing.T, repo, head, runDir, stateDir string, sc herdertest.Scenario, checkPin func(context.Context) error, verifyDeadline time.Duration) *Backend {
	t.Helper()
	bin := herdertest.BuildStub(t)
	home := t.TempDir()
	if checkPin == nil {
		checkPin = noopCheckPin
	}
	return New(Config{
		Bin: bin, Repo: repo, StateDir: stateDir, RunID: "run1", RunDir: runDir,
		ExpectedHead: head, Deadline: time.Minute,
		VerifyDeadline: verifyDeadline, VerifyCap: 1, BootID: "test-boot",
		ExtraEnv: []string{
			"HOME=" + home,
			"DROVER_STUB_FIFO_SELF_TIMEOUT=30s",
			"DROVER_STUB_SCENARIO=" + herdertest.WriteScenario(t, stateDir, sc),
		},
	}, checkPin)
}

func newDirectBackend(t *testing.T, repo, head string, sc herdertest.Scenario, checkPin func(context.Context) error, verifyDeadline time.Duration) (*Backend, string, string) {
	t.Helper()
	stateDir, runDir := t.TempDir(), t.TempDir()
	return newDirectBackendAt(t, repo, head, runDir, stateDir, sc, checkPin, verifyDeadline), stateDir, runDir
}

// directCall is one implement() call pinned at head, editing src/ and
// verified by the given checks.
func directCall(t *testing.T, head string, attempt int, checks ...string) engine.DirectCall {
	t.Helper()
	spec, err := engine.NewDirectSpec(head, []string{"src"}, checks, nil, false)
	if err != nil {
		t.Fatalf("NewDirectSpec: %v", err)
	}
	return engine.DirectCall{
		Key: testKey, Path: "main/implement0", Attempt: attempt,
		DispatchedAt: time.Now(),
		Prompt:       "implement the feature",
		Label:        "impl",
		Direct:       spec,
		Route:        engine.Route{Executor: "vibe", Model: "m", Effort: "high"},
	}
}

// readLogRaw reads the stub log without a testing.T, for polling goroutines.
func readLogRaw(stateDir string) []herdertest.LogEntry {
	data, err := os.ReadFile(filepath.Join(stateDir, "log.jsonl"))
	if err != nil {
		return nil
	}
	var out []herdertest.LogEntry
	for _, ln := range strings.Split(string(data), "\n") {
		if strings.TrimSpace(ln) == "" {
			continue
		}
		var e herdertest.LogEntry
		if json.Unmarshal([]byte(ln), &e) == nil {
			out = append(out, e)
		}
	}
	return out
}

// logHasCommand reports whether the stub log already holds one invocation of
// the named herder command.
func logHasCommand(stateDir, cmd string) bool {
	for _, e := range readLogRaw(stateDir) {
		if e.Command() == cmd {
			return true
		}
	}
	return false
}

// waitDead polls until pid is gone (kill(0) == ESRCH), tolerating the brief
// zombie window before the reaper collects it.
func waitDead(pid int) bool {
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		if err := syscall.Kill(pid, 0); err == syscall.ESRCH {
			return true
		}
		time.Sleep(10 * time.Millisecond)
	}
	return false
}

func readPID(t *testing.T, path string) int {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("reading pid file: %v", err)
	}
	pid, err := strconv.Atoi(strings.TrimSpace(string(data)))
	if err != nil {
		t.Fatalf("parsing pid file: %v", err)
	}
	return pid
}

// directHappyScenario dispatches a direct run whose worktree gains
// src/new.txt and whose writer finishes with no report.
func directHappyScenario(edits ...herdertest.FileEdit) herdertest.Scenario {
	if len(edits) == 0 {
		edits = []herdertest.FileEdit{{Path: "src/new.txt", Content: "hello\n"}}
	}
	return herdertest.Scenario{Rules: []herdertest.Rule{
		{Cmd: "dispatch", WorktreeEdits: edits},
		{Cmd: "wait", SetState: "finished"},
	}}
}

func TestRenderDirectBriefContract(t *testing.T) {
	t.Parallel()

	home, err := os.UserHomeDir()
	if err != nil {
		t.Skipf("no home directory: %v", err)
	}
	script := filepath.Join(home, ".ai-skills", "skills", "implementer-core", "scripts", "check_brief.sh")
	if _, err := os.Stat(script); err != nil {
		t.Skipf("check_brief.sh not available: %v", err)
	}
	call := directCall(t, strings.Repeat("a", 40), 1, "go build ./...", "go test ./internal/herder/")
	spec, err := engine.NewDirectSpec(strings.Repeat("a", 40), []string{"src/", "internal/herder/"},
		[]string{"go build ./...", "go test ./internal/herder/"}, []string{"*.tmp"}, false)
	if err != nil {
		t.Fatalf("NewDirectSpec: %v", err)
	}
	call.Direct = spec
	brief := renderDirectBrief(call)
	dir := t.TempDir()
	path := filepath.Join(dir, "brief.md")
	mustWrite(t, path, brief, 0o644)
	run := func(p string) (string, int) {
		cmd := exec.Command("bash", script, p, "direct")
		out, err := cmd.CombinedOutput()
		if err == nil {
			return string(out), 0
		}
		var exitErr *exec.ExitError
		if errors.As(err, &exitErr) {
			return string(out), exitErr.ExitCode()
		}
		t.Fatalf("running check_brief.sh: %v", err)
		return "", -1
	}
	out, code := run(path)
	if code != 0 {
		t.Fatalf("check_brief.sh direct rejected the rendered brief (exit %d):\n%s\nbrief:\n%s", code, out, brief)
	}
	if !strings.Contains(out, "0 warning(s)") {
		t.Errorf("check_brief.sh output = %q, want 0 warnings", out)
	}
	// The contract test has teeth: without the "Rejected alternative:" line
	// the surface-word lint must fail this brief.
	stripped := strings.Replace(string(brief), "Rejected alternative: none, no new surface\n", "", 1)
	if stripped == string(brief) {
		t.Fatal("rendered brief carries no Rejected alternative line to strip")
	}
	bad := filepath.Join(dir, "brief-stripped.md")
	mustWrite(t, bad, []byte(stripped), 0o644)
	if out, code := run(bad); code == 0 {
		t.Errorf("check_brief.sh accepted the brief without Rejected alternative: %s", out)
	}
}

func TestRunDirectHappyPath(t *testing.T) {
	t.Parallel()

	repo, head := newDirectRepo(t)
	b, stateDir, runDir := newDirectBackend(t, repo, head, directHappyScenario(), nil, 0)
	call := directCall(t, head, 1, "true")
	out, err := b.RunDirect(context.Background(), call)
	if err != nil {
		t.Fatalf("RunDirect: %v", err)
	}
	if out.Status() != engine.StatusOK {
		t.Fatalf("status = %s, want ok (error %q)", out.Status(), out.Error)
	}
	wantWorktree := filepath.Join(stateDir, "worktrees", out.RunRef)
	if out.Worktree != wantWorktree {
		t.Errorf("worktree = %q, want %q", out.Worktree, wantWorktree)
	}
	if out.Text != "" {
		t.Errorf("text = %q, want empty: a direct writer's empty report does not fail the call", out.Text)
	}
	if out.Verify() == nil {
		t.Fatal("verify receipt is nil")
	}
	if out.Verify().Verdict != "pass" || !out.Verify().ScopeOK {
		t.Errorf("receipt = %+v, want verdict pass with scope ok", out.Verify())
	}
	if len(out.Verify().Checks) != 1 || out.Verify().Checks[0].Cmd != "true" ||
		out.Verify().Checks[0].ExitCode == nil || *out.Verify().Checks[0].ExitCode != 0 || !out.Verify().Checks[0].Passed {
		t.Errorf("checks = %+v, want one passing true", out.Verify().Checks)
	}
	if !slices.Equal(out.Verify().ChangedFiles, []string{"src/new.txt"}) {
		t.Errorf("changed_files = %v, want [src/new.txt]", out.Verify().ChangedFiles)
	}
	// The argv contract, read back from the stub log.
	var dispatch, verify, wait, status, report *herdertest.LogEntry
	for _, e := range herdertest.ReadLog(t, stateDir) {
		e := e
		switch e.Command() {
		case "dispatch":
			dispatch = &e
		case "verify":
			verify = &e
		case "wait":
			wait = &e
		case "status":
			status = &e
		case "report":
			report = &e
		}
	}
	if dispatch == nil || verify == nil || wait == nil || status == nil || report == nil {
		t.Fatalf("log missing dispatch, wait, status, report or verify: %v", logCommands(t, stateDir))
	}
	if got := dispatch.Flag("mode"); got != "direct" {
		t.Errorf("dispatch --mode = %q, want direct", got)
	}
	if got := dispatch.Flag("worktree"); got != head || len(got) != 40 {
		t.Errorf("dispatch --worktree = %q, want the pinned 40-char %s", got, head)
	}
	if got := dispatch.Flag("expected-head"); got != head {
		t.Errorf("dispatch --expected-head = %q, want %s", got, head)
	}
	if got := dispatch.Flag("repo"); got != repo {
		t.Errorf("dispatch --repo = %q, want %s", got, repo)
	}
	if got := dispatch.Flag("path"); got != "src" {
		t.Errorf("dispatch --path = %q, want src (NewDirectSpec normalized)", got)
	}
	if got := verify.Flag("repo"); got != "" {
		t.Errorf("verify carried --repo %q; herder 0.14.0 rejects verify --repo without --accept-with", got)
	}
	if got := verify.Flag("path"); got != "src" {
		t.Errorf("verify --path = %q, want src (NewDirectSpec normalized)", got)
	}
	if got := verify.Flag("check"); got != "true" {
		t.Errorf("verify --check = %q, want true", got)
	}
	// Real herder 0.14.0 only includes attempt/timed_out in a scoped wait and
	// only answers the structured not_found on a scoped missing run, so every
	// direct observation carries --repo; verify alone omits it.
	for name, e := range map[string]*herdertest.LogEntry{"wait": wait, "status": status, "report": report} {
		if got := e.Flag("repo"); got != repo {
			t.Errorf("direct %s carried --repo %q, want %s (unscoped waits cannot settle against real herder)", name, got, repo)
		}
	}
	// The brief on disk is the rendered 8-block contract.
	briefPath := filepath.Join(runDir, "briefs", key16(testKey)+"-1.md")
	if !bytes.Equal(mustRead(t, briefPath), renderDirectBrief(call)) {
		t.Errorf("brief file bytes differ from renderDirectBrief")
	}
}

func TestRunDirectVerifyFailed(t *testing.T) {
	t.Parallel()

	repo, head := newDirectRepo(t)
	b, _, _ := newDirectBackend(t, repo, head, directHappyScenario(), nil, 0)
	out, err := b.RunDirect(context.Background(), directCall(t, head, 1, "false"))
	if err != nil {
		t.Fatalf("RunDirect: %v", err)
	}
	if out.Status() != engine.StatusVerifyFailed {
		t.Fatalf("status = %s, want verify_failed", out.Status())
	}
	if out.Verify() == nil || out.Verify().Verdict != "fail" || !out.Verify().ScopeOK {
		t.Errorf("receipt = %+v, want verdict fail with scope ok", out.Verify())
	}
	if len(out.Verify().Checks) != 1 || out.Verify().Checks[0].ExitCode == nil || *out.Verify().Checks[0].ExitCode != 1 || out.Verify().Checks[0].Passed {
		t.Errorf("checks = %+v, want one failed false with exit 1", out.Verify().Checks)
	}
	if out.Error == "" {
		t.Error("error is empty on verify_failed")
	}
	if out.Worktree == "" {
		t.Error("worktree is empty on verify_failed; the receipt keeps it for inspection")
	}
}

func TestRunDirectScopeViolation(t *testing.T) {
	t.Parallel()

	repo, head := newDirectRepo(t)
	sc := directHappyScenario(herdertest.FileEdit{Path: "other/evil.txt", Content: "no\n"})
	b, _, _ := newDirectBackend(t, repo, head, sc, nil, 0)
	out, err := b.RunDirect(context.Background(), directCall(t, head, 1, "true"))
	if err != nil {
		t.Fatalf("RunDirect: %v", err)
	}
	if out.Status() != engine.StatusVerifyFailed {
		t.Fatalf("status = %s, want verify_failed", out.Status())
	}
	if out.Verify() == nil || out.Verify().ScopeOK {
		t.Errorf("receipt = %+v, want scope ok false", out.Verify())
	}
	if !slices.Equal(out.Verify().ChangedFiles, []string{"other/evil.txt"}) {
		t.Errorf("changed_files = %v, want [other/evil.txt]", out.Verify().ChangedFiles)
	}
}

func TestRunDirectNullExitCode(t *testing.T) {
	t.Parallel()

	repo, head := newDirectRepo(t)
	b, _, _ := newDirectBackend(t, repo, head, directHappyScenario(), nil, 0)
	// A check killed by a signal records exit_code null, like herder's
	// Option<i32> Check.exit_code.
	out, err := b.RunDirect(context.Background(), directCall(t, head, 1, "kill -TERM $$"))
	if err != nil {
		t.Fatalf("RunDirect: %v", err)
	}
	if out.Status() != engine.StatusVerifyFailed {
		t.Fatalf("status = %s, want verify_failed", out.Status())
	}
	if out.Verify() == nil || len(out.Verify().Checks) != 1 {
		t.Fatalf("receipt = %+v, want one check", out.Verify())
	}
	c := out.Verify().Checks[0]
	if c.ExitCode != nil {
		t.Errorf("exit_code = %d, want null for a signaled check", *c.ExitCode)
	}
	if c.Passed {
		t.Error("passed = true for a signaled check")
	}
}

func TestRunDirectPermanentDispatchRejection(t *testing.T) {
	t.Parallel()

	repo, head := newDirectRepo(t)
	two := 2
	sc := herdertest.Scenario{Rules: []herdertest.Rule{
		{Cmd: "dispatch", Envelope: json.RawMessage(`{"ok": false, "data": null, "error": "brief missing <task>"}`), Exit: &two},
	}}
	b, stateDir, _ := newDirectBackend(t, repo, head, sc, nil, 0)
	_, err := b.RunDirect(context.Background(), directCall(t, head, 1, "true"))
	if err == nil {
		t.Fatal("RunDirect succeeded on a permanent dispatch rejection")
	}
	if !strings.Contains(err.Error(), "brief missing <task>") {
		t.Errorf("err = %v, want it to carry herder's rejection text", err)
	}
	// A permanent rejection is never retried under the same request ID.
	if n := countCommands(t, stateDir, "dispatch"); n != 1 {
		t.Errorf("dispatch ran %d times, want exactly 1 (no retry of a permanent rejection)", n)
	}
}

func countCommands(t *testing.T, stateDir, cmd string) int {
	t.Helper()
	n := 0
	for _, e := range herdertest.ReadLog(t, stateDir) {
		if e.Command() == cmd {
			n++
		}
	}
	return n
}

// blockingVerifyScenario scripts a verify that blocks on a FIFO with a
// grandchild sleep in its process group, for the timeout and Ctrl-C tests.
func blockingVerifyScenario(t *testing.T, dir string) (herdertest.Scenario, string) {
	t.Helper()
	fifo := herdertest.Mkfifo(t, dir, "gate")
	pidFile := filepath.Join(dir, "grandchild.pid")
	return herdertest.Scenario{Rules: []herdertest.Rule{
		{Cmd: "dispatch", WorktreeEdits: []herdertest.FileEdit{{Path: "src/new.txt", Content: "hello\n"}}},
		{Cmd: "wait", SetState: "finished"},
		{Cmd: "verify", Fifo: fifo, SpawnGrandchild: "sleep 300", GrandchildPIDFile: pidFile},
	}}, pidFile
}

func TestRunDirectVerifyTimeout(t *testing.T) {
	t.Parallel()

	repo, head := newDirectRepo(t)
	dir := t.TempDir()
	sc, pidFile := blockingVerifyScenario(t, dir)
	stateDir, runDir := t.TempDir(), t.TempDir()
	var pinSawVerify bool
	checkPin := func(context.Context) error {
		if logHasCommand(stateDir, "verify") {
			pinSawVerify = true
		}
		return nil
	}
	b := newDirectBackendAt(t, repo, head, runDir, stateDir, sc, checkPin, 2*time.Second)
	b.cfg.VerifyTermGrace = 100 * time.Millisecond
	// Observe the PGID record while the verify is blocked: it must exist
	// before the gate is released, naming this boot and both run IDs.
	recCh := make(chan pgidRecord, 1)
	go func() {
		deadline := time.Now().Add(10 * time.Second)
		for time.Now().Before(deadline) {
			if logHasCommand(stateDir, "verify") {
				data, err := os.ReadFile(filepath.Join(VerifyPGIDDir(runDir), key16(testKey)+"-1-t1.json"))
				if err == nil {
					var rec pgidRecord
					if json.Unmarshal(data, &rec) == nil {
						recCh <- rec
						return
					}
				}
			}
			time.Sleep(5 * time.Millisecond)
		}
	}()
	out, err := b.RunDirect(context.Background(), directCall(t, head, 1, "true"))
	if err != nil {
		t.Fatalf("RunDirect: %v", err)
	}
	if out.Status() != engine.StatusVerifyFailed {
		t.Fatalf("status = %s, want verify_failed", out.Status())
	}
	if out.Verify() == nil || out.Verify().Verdict != "timeout" {
		t.Errorf("receipt = %+v, want verdict timeout", out.Verify())
	}
	if !pinSawVerify {
		t.Error("checkPin never ran after the verify started; the timeout settle must re-verify the pin")
	}
	// The record came down with the group.
	if ents, err := os.ReadDir(VerifyPGIDDir(runDir)); err == nil && len(ents) > 0 {
		t.Errorf("verify-pgids still holds %d records after the timeout", len(ents))
	}
	// The grandchild died with its process group: -pgid kill, zero leaks.
	pid := readPID(t, pidFile)
	if !waitDead(pid) {
		t.Errorf("grandchild %d still alive after the -pgid kill", pid)
	}
	select {
	case rec := <-recCh:
		if rec.PGID <= 0 || rec.BootID != "test-boot" || rec.RunID != "run1" || rec.HerderRunID != out.RunRef {
			t.Errorf("pgid record = %+v, want pgid>0, boot test-boot, run run1, herder run %s", rec, out.RunRef)
		}
		if rec.Started.IsZero() || time.Since(rec.Started) > time.Hour {
			// A generous bound: the timestamp is decoded from JSON (wall
			// clock only), so a machine sleep mid-test must not flake it.
			t.Errorf("pgid record started %s, want a recent non-zero timestamp", rec.Started)
		}
		if groupAlive(rec.PGID) {
			t.Errorf("verify process group %d still alive after the timeout", rec.PGID)
		}
	case <-time.After(10 * time.Second):
		t.Error("no PGID record observed while the verify was blocked")
	}
	if n := countCommands(t, stateDir, "verify"); n != 1 {
		t.Errorf("verify ran %d times, want 1", n)
	}
}

func TestRunDirectCtrlC(t *testing.T) {
	t.Parallel()

	repo, head := newDirectRepo(t)
	dir := t.TempDir()
	sc, pidFile := blockingVerifyScenario(t, dir)
	stateDir, runDir := t.TempDir(), t.TempDir()
	b := newDirectBackendAt(t, repo, head, runDir, stateDir, sc, nil, 30*time.Second)
	b.cfg.VerifyTermGrace = 100 * time.Millisecond
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go func() {
		// Cancel once the verify is blocked with its grandchild spawned.
		// Wait for the PID file to have content, not just exist: the stub
		// creates the file before writing the PID, and reading it empty
		// would fail the later readPID parse.
		deadline := time.Now().Add(10 * time.Second)
		for time.Now().Before(deadline) {
			if data, err := os.ReadFile(pidFile); err == nil && len(strings.TrimSpace(string(data))) > 0 {
				cancel()
				return
			}
			time.Sleep(5 * time.Millisecond)
		}
	}()
	out, err := b.RunDirect(ctx, directCall(t, head, 1, "true"))
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("err = %v, want context.Canceled", err)
	}
	if out.Status() != "" {
		t.Errorf("outcome = %+v, want no settled outcome on Ctrl-C (the attempt stays open)", out)
	}
	if ents, err := os.ReadDir(VerifyPGIDDir(runDir)); err == nil && len(ents) > 0 {
		t.Errorf("verify-pgids still holds %d records after Ctrl-C", len(ents))
	}
	pid := readPID(t, pidFile)
	if !waitDead(pid) {
		t.Errorf("grandchild %d still alive after the Ctrl-C -pgid kill", pid)
	}
}

func TestRunDirectPinDriftAfterVerify(t *testing.T) {
	t.Parallel()

	repo, head := newDirectRepo(t)
	stateDir, runDir := t.TempDir(), t.TempDir()
	drift := errors.New("checkout drifted")
	checkPin := func(context.Context) error {
		if logHasCommand(stateDir, "verify") {
			return drift
		}
		return nil
	}
	b := newDirectBackendAt(t, repo, head, runDir, stateDir, directHappyScenario(), checkPin, 0)
	out, err := b.RunDirect(context.Background(), directCall(t, head, 1, "true"))
	if !errors.Is(err, drift) {
		t.Fatalf("err = %v, want the pin drift error after verify", err)
	}
	if out.Status() == engine.StatusOK {
		t.Fatal("settled ok despite the main-checkout pin drift")
	}
}

func TestRunDirectPreVerifyReuse(t *testing.T) {
	t.Parallel()

	repo, head := newDirectRepo(t)
	stateDir, runDir := t.TempDir(), t.TempDir()
	sc := directHappyScenario()
	// Phase 1: the verify appends a passing entry, then a pin drift fails the
	// settle — the crash-between-append-and-settle window.
	drift := errors.New("drift")
	checkPin := func(context.Context) error {
		if logHasCommand(stateDir, "verify") {
			return drift
		}
		return nil
	}
	b1 := newDirectBackendAt(t, repo, head, runDir, stateDir, sc, checkPin, 0)
	call := directCall(t, head, 1, "true")
	if _, err := b1.RunDirect(context.Background(), call); !errors.Is(err, drift) {
		t.Fatalf("phase 1 err = %v, want the drift error", err)
	}
	// Phase 2: re-attach with a healthy pin. The dispatch replays, the wait
	// sees the finished writer, and the stored verification is reused with no
	// second herder verify.
	b2 := newDirectBackendAt(t, repo, head, runDir, stateDir, sc, nil, 0)
	call.Reattached = true
	out, err := b2.RunDirect(context.Background(), call)
	if err != nil {
		t.Fatalf("phase 2 RunDirect: %v", err)
	}
	if out.Status() != engine.StatusOK {
		t.Fatalf("phase 2 status = %s, want ok (error %q)", out.Status(), out.Error)
	}
	if out.Verify() == nil || out.Verify().Verdict != "pass" || !out.Verify().ScopeOK {
		t.Errorf("phase 2 receipt = %+v, want the reused pass", out.Verify())
	}
	if !slices.Equal(out.Verify().ChangedFiles, []string{"src/new.txt"}) {
		t.Errorf("phase 2 changed_files = %v, want [src/new.txt]", out.Verify().ChangedFiles)
	}
	if n := countCommands(t, stateDir, "verify"); n != 1 {
		t.Errorf("verify ran %d times, want 1 (the stored entry is reused)", n)
	}
	if n := countCommands(t, stateDir, "dispatch"); n != 2 {
		t.Errorf("dispatch ran %d times, want 2 (the re-attach replays)", n)
	}
}

// TestRunDirectProfileDispatch pins the direct dispatch argv contract for a
// configured route profile: --profile rides along exactly like review
// dispatch, so Claude profile routing and gateway isolation apply to
// implement() calls too.
func TestRunDirectProfileDispatch(t *testing.T) {
	t.Parallel()

	repo, head := newDirectRepo(t)
	b, stateDir, _ := newDirectBackend(t, repo, head, directHappyScenario(), nil, 0)
	call := directCall(t, head, 1, "true")
	call.Route.Profile = "claude-prod"
	out, err := b.RunDirect(context.Background(), call)
	if err != nil {
		t.Fatalf("RunDirect: %v", err)
	}
	if out.Status() != engine.StatusOK {
		t.Fatalf("status = %s, want ok (error %q)", out.Status(), out.Error)
	}
	var dispatch *herdertest.LogEntry
	for _, e := range herdertest.ReadLog(t, stateDir) {
		e := e
		if e.Command() == "dispatch" {
			dispatch = &e
		}
	}
	if dispatch == nil {
		t.Fatal("no dispatch in the stub log")
	}
	if got := dispatch.Flag("profile"); got != "claude-prod" {
		t.Errorf("dispatch --profile = %q, want claude-prod", got)
	}
}

// TestRunDirectFailedKeepsWorktree: a stopped writer settles failed but keeps
// the managed worktree herder published at launch, so operators can inspect
// it or herder clean it; the worktree is validated against the source repo.
func TestRunDirectFailedKeepsWorktree(t *testing.T) {
	t.Parallel()

	repo, head := newDirectRepo(t)
	sc := herdertest.Scenario{Rules: []herdertest.Rule{
		{Cmd: "dispatch", WorktreeEdits: []herdertest.FileEdit{{Path: "src/new.txt", Content: "hello\n"}}},
		{Cmd: "wait", SetState: "stopped"},
	}}
	b, stateDir, _ := newDirectBackend(t, repo, head, sc, nil, 0)
	out, err := b.RunDirect(context.Background(), directCall(t, head, 1, "true"))
	if err != nil {
		t.Fatalf("RunDirect: %v", err)
	}
	if out.Status() != engine.StatusFailed {
		t.Fatalf("status = %s, want failed", out.Status())
	}
	if out.RunRef == "" {
		t.Fatal("run ref is empty on a stopped writer")
	}
	want := filepath.Join(stateDir, "worktrees", out.RunRef)
	if out.Worktree != want {
		t.Errorf("worktree = %q, want the published managed worktree %q", out.Worktree, want)
	}
}

// TestRunDirectChangedFilesVerbatim: changed_files preserves git filenames
// byte for byte — interior spaces, trailing whitespace and quoting-triggering
// bytes all survive the NUL-delimited listings, where newline-delimited
// output plus trimming corrupted them.
func TestRunDirectChangedFilesVerbatim(t *testing.T) {
	t.Parallel()

	repo, head := newDirectRepo(t)
	sc := directHappyScenario(
		herdertest.FileEdit{Path: "src/my file.txt", Content: "a\n"},
		herdertest.FileEdit{Path: "src/quo\"te.txt", Content: "b\n"},
		herdertest.FileEdit{Path: "src/trailing ", Content: "c\n"},
	)
	b, _, _ := newDirectBackend(t, repo, head, sc, nil, 0)
	out, err := b.RunDirect(context.Background(), directCall(t, head, 1, "true"))
	if err != nil {
		t.Fatalf("RunDirect: %v", err)
	}
	if out.Status() != engine.StatusOK {
		t.Fatalf("status = %s, want ok (error %q)", out.Status(), out.Error)
	}
	want := []string{"src/my file.txt", "src/quo\"te.txt", "src/trailing "}
	if !slices.Equal(out.Verify().ChangedFiles, want) {
		t.Errorf("changed_files = %q, want %q verbatim", out.Verify().ChangedFiles, want)
	}
}

// TestRunDirectPreVerifyStatusTurnMismatch: a pre-verify status reply whose
// run already advanced past this attempt's turn is rejected; the attempt
// stays open instead of verifying a stale turn's worktree.
func TestRunDirectPreVerifyStatusTurnMismatch(t *testing.T) {
	t.Parallel()

	repo, head := newDirectRepo(t)
	stale := fmt.Sprintf(`{"ok": true, "data": {"run": {"id": "{{run_id}}", "attempt": 2, "source_repo": %q}, "observation": {"state": "finished"}}}`, repo)
	sc := herdertest.Scenario{Rules: []herdertest.Rule{
		{Cmd: "dispatch", WorktreeEdits: []herdertest.FileEdit{{Path: "src/new.txt", Content: "hello\n"}}},
		{Cmd: "wait", SetState: "finished"},
		{Cmd: "status", Envelope: json.RawMessage(stale)},
	}}
	b, stateDir, _ := newDirectBackend(t, repo, head, sc, nil, 0)
	_, err := b.RunDirect(context.Background(), directCall(t, head, 1, "true"))
	if err == nil || !strings.Contains(err.Error(), "records run attempt 2") {
		t.Fatalf("err = %v, want the advanced-turn rejection", err)
	}
	if n := countCommands(t, stateDir, "verify"); n != 0 {
		t.Errorf("verify ran %d times on a stale turn, want 0", n)
	}
}

// TestRunDirectVerifyReplyTurnMismatch: a fresh verify reply whose run attempt
// advanced past this call's turn is rejected even when the appended
// verification entry itself names the right turn and commands.
func TestRunDirectVerifyReplyTurnMismatch(t *testing.T) {
	t.Parallel()

	repo, head := newDirectRepo(t)
	advanced := fmt.Sprintf(`{"ok": true, "data": {"run": {"id": "{{run_id}}", "attempt": 2, "source_repo": %q, "verifications": [{"verdict": "pass", "attempt": 1, "checks": [{"command": "baseline scope", "exit_code": 0}, {"command": "collect_evidence.sh", "exit_code": 0}, {"command": "true", "exit_code": 0}]}]}, "observation": {"state": "finished"}}}`, repo)
	sc := herdertest.Scenario{Rules: []herdertest.Rule{
		{Cmd: "dispatch", WorktreeEdits: []herdertest.FileEdit{{Path: "src/new.txt", Content: "hello\n"}}},
		{Cmd: "wait", SetState: "finished"},
		{Cmd: "verify", Envelope: json.RawMessage(advanced)},
	}}
	b, stateDir, _ := newDirectBackend(t, repo, head, sc, nil, 0)
	_, err := b.RunDirect(context.Background(), directCall(t, head, 1, "true"))
	if err == nil || !strings.Contains(err.Error(), "reply records run attempt 2") {
		t.Fatalf("err = %v, want the advanced-turn rejection", err)
	}
	if n := countCommands(t, stateDir, "verify"); n != 1 {
		t.Errorf("verify ran %d times, want 1", n)
	}
}

// TestRunDirectReuseRejectsStrippedBuiltins: a stored verification whose
// built-in scope and collector rows are missing cannot be reused on re-attach
// even when its user commands match — the reuse path demands the exact row
// shape, so the call re-verifies fresh instead of settling from ambiguous
// evidence.
func TestRunDirectReuseRejectsStrippedBuiltins(t *testing.T) {
	t.Parallel()

	repo, head := newDirectRepo(t)
	stateDir, runDir := t.TempDir(), t.TempDir()
	sc := directHappyScenario()
	drift := errors.New("drift")
	checkPin := func(context.Context) error {
		if logHasCommand(stateDir, "verify") {
			return drift
		}
		return nil
	}
	b1 := newDirectBackendAt(t, repo, head, runDir, stateDir, sc, checkPin, 0)
	call := directCall(t, head, 1, "true")
	if _, err := b1.RunDirect(context.Background(), call); !errors.Is(err, drift) {
		t.Fatalf("phase 1 err = %v, want the drift error", err)
	}
	// Rewrite the stored entry without its built-in rows, as an operator's
	// hand-edited or foreign-produced history would look.
	runIDs := herdertest.RunIDs(t, stateDir)
	if len(runIDs) != 1 {
		t.Fatalf("stub runs = %v, want 1", runIDs)
	}
	stripped := `[{"verdict": "pass", "attempt": 1, "timestamp": "2026-01-01T00:00:00Z", "checks": [{"command": "true", "exit_code": 0, "output": ""}]}]`
	if err := os.WriteFile(filepath.Join(stateDir, "runs", runIDs[0], "verifications.json"), []byte(stripped), 0o644); err != nil {
		t.Fatal(err)
	}
	// Phase 2: re-attach with a healthy pin. The stripped entry is refused and
	// a fresh verify runs and settles ok.
	b2 := newDirectBackendAt(t, repo, head, runDir, stateDir, sc, nil, 0)
	call.Reattached = true
	out, err := b2.RunDirect(context.Background(), call)
	if err != nil {
		t.Fatalf("phase 2 RunDirect: %v", err)
	}
	if out.Status() != engine.StatusOK {
		t.Fatalf("phase 2 status = %s, want ok from a fresh verify (error %q)", out.Status(), out.Error)
	}
	if n := countCommands(t, stateDir, "verify"); n != 2 {
		t.Errorf("verify ran %d times, want 2 (the stripped entry is not reused)", n)
	}
}

// TestReusableVerification pins the pre-verify reuse predicate directly: turn,
// exact row shape, valid verdict, matching checks and a worktree that still
// exists on disk are all required.
func TestReusableVerification(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	zero := 0
	row := func(cmd string) verifyCheck { return verifyCheck{Command: cmd, ExitCode: &zero} }
	good := verification{Verdict: "pass", Attempt: 1, Checks: []verifyCheck{
		row("baseline scope"), row("collect_evidence.sh"), row("true"),
	}}
	checks := []string{"true"}
	if _, ok := reusableVerification([]verification{good}, 1, checks, dir); !ok {
		t.Error("valid entry with a live worktree was refused")
	}
	for name, tc := range map[string]struct {
		vs       []verification
		turn     int
		checks   []string
		worktree string
	}{
		"missing worktree":   {[]verification{good}, 1, checks, filepath.Join(dir, "gone")},
		"unmanaged worktree": {[]verification{good}, 1, checks, ""},
		"wrong turn":         {[]verification{good}, 2, checks, dir},
		"wrong checks":       {[]verification{good}, 1, []string{"false"}, dir},
		"stripped built-ins": {[]verification{{Verdict: "pass", Attempt: 1, Checks: []verifyCheck{row("true")}}}, 1, checks, dir},
		"extra row":          {[]verification{{Verdict: "pass", Attempt: 1, Checks: []verifyCheck{row("baseline scope"), row("collect_evidence.sh"), row("true"), row("extra")}}}, 1, checks, dir},
		"bad verdict":        {[]verification{{Verdict: "garbage", Attempt: 1, Checks: good.Checks}}, 1, checks, dir},
	} {
		if _, ok := reusableVerification(tc.vs, tc.turn, tc.checks, tc.worktree); ok {
			t.Errorf("%s: reuse accepted, want refused", name)
		}
	}
}

// TestRunDirectVerifyReapsGrandchildOnExit: a check that leaves a background
// grandchild in the verify process group must not outlive the verify — the
// normal-exit path reaps the group and confirms its death before the PGID
// record comes down.
func TestRunDirectVerifyReapsGrandchildOnExit(t *testing.T) {
	t.Parallel()

	repo, head := newDirectRepo(t)
	dir := t.TempDir()
	pidFile := filepath.Join(dir, "grandchild.pid")
	sc := herdertest.Scenario{Rules: []herdertest.Rule{
		{Cmd: "dispatch", WorktreeEdits: []herdertest.FileEdit{{Path: "src/new.txt", Content: "hello\n"}}},
		{Cmd: "wait", SetState: "finished"},
		{Cmd: "verify", SpawnGrandchild: "sleep 300", GrandchildPIDFile: pidFile},
	}}
	b, _, runDir := newDirectBackend(t, repo, head, sc, nil, 0)
	b.cfg.VerifyTermGrace = 100 * time.Millisecond
	out, err := b.RunDirect(context.Background(), directCall(t, head, 1, "true"))
	if err != nil {
		t.Fatalf("RunDirect: %v", err)
	}
	if out.Status() != engine.StatusOK {
		t.Fatalf("status = %s, want ok (error %q)", out.Status(), out.Error)
	}
	pid := readPID(t, pidFile)
	if !waitDead(pid) {
		t.Errorf("grandchild %d still alive after the verify exited; the group was not reaped", pid)
	}
	if ents, err := os.ReadDir(VerifyPGIDDir(runDir)); err == nil && len(ents) > 0 {
		t.Errorf("verify-pgids still holds %d records after the verify", len(ents))
	}
}
