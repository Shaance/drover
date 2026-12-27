package herder

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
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
// observe the stub log.
func newDirectBackendAt(t *testing.T, repo, head, runDir, stateDir string, sc herdertest.Scenario, checkPin func(context.Context) error, verifyDeadline time.Duration) *Backend {
	t.Helper()
	bin := herdertest.BuildStub(t)
	t.Setenv("HOME", t.TempDir())
	t.Setenv("DROVER_STUB_FIFO_SELF_TIMEOUT", "30s")
	t.Setenv("DROVER_STUB_SCENARIO", herdertest.WriteScenario(t, stateDir, sc))
	if checkPin == nil {
		checkPin = noopCheckPin
	}
	return New(Config{
		Bin: bin, Repo: repo, StateDir: stateDir, RunID: "run1", RunDir: runDir,
		ExpectedHead: head, Deadline: time.Minute,
		VerifyDeadline: verifyDeadline, VerifyCap: 1, BootID: "test-boot",
	}, checkPin)
}

func newDirectBackend(t *testing.T, repo, head string, sc herdertest.Scenario, checkPin func(context.Context) error, verifyDeadline time.Duration) (*Backend, string, string) {
	t.Helper()
	stateDir, runDir := t.TempDir(), t.TempDir()
	return newDirectBackendAt(t, repo, head, runDir, stateDir, sc, checkPin, verifyDeadline), stateDir, runDir
}

// directCall is one implement() call pinned at head, editing src/ and
// verified by the given checks.
func directCall(head string, attempt int, checks ...string) engine.Call {
	return engine.Call{
		Key: testKey, Path: "main/implement0", Attempt: attempt,
		Kind:         engine.CallKindDirect,
		DispatchedAt: time.Now(),
		Prompt:       "implement the feature",
		Direct: &engine.DirectSpec{
			Paths: []string{"src/"}, Checks: checks, BaseSHA: head,
		},
		Options: engine.Options{Model: "m", Label: "impl"},
		Route:   engine.Route{Executor: "vibe", Model: "m", Effort: "high"},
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
	home, err := os.UserHomeDir()
	if err != nil {
		t.Skipf("no home directory: %v", err)
	}
	script := filepath.Join(home, ".ai-skills", "skills", "implementer-core", "scripts", "check_brief.sh")
	if _, err := os.Stat(script); err != nil {
		t.Skipf("check_brief.sh not available: %v", err)
	}
	call := directCall(strings.Repeat("a", 40), 1, "go build ./...", "go test ./internal/herder/")
	call.Direct.Paths = []string{"src/", "internal/herder/"}
	call.Direct.IgnoreGlobs = []string{"*.tmp"}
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
	repo, head := newDirectRepo(t)
	b, stateDir, runDir := newDirectBackend(t, repo, head, directHappyScenario(), nil, 0)
	call := directCall(head, 1, "true")
	out, err := b.RunDirect(context.Background(), call)
	if err != nil {
		t.Fatalf("RunDirect: %v", err)
	}
	if out.Status != engine.StatusOK {
		t.Fatalf("status = %s, want ok (error %q)", out.Status, out.Error)
	}
	wantWorktree := filepath.Join(stateDir, "worktrees", out.RunRef)
	if out.Worktree != wantWorktree {
		t.Errorf("worktree = %q, want %q", out.Worktree, wantWorktree)
	}
	if out.Text != "" {
		t.Errorf("text = %q, want empty: a direct writer's empty report does not fail the call", out.Text)
	}
	if out.Verify == nil {
		t.Fatal("verify receipt is nil")
	}
	if out.Verify.Verdict != "pass" || !out.Verify.ScopeOK {
		t.Errorf("receipt = %+v, want verdict pass with scope ok", out.Verify)
	}
	if len(out.Verify.Checks) != 1 || out.Verify.Checks[0].Cmd != "true" ||
		out.Verify.Checks[0].ExitCode == nil || *out.Verify.Checks[0].ExitCode != 0 || !out.Verify.Checks[0].Passed {
		t.Errorf("checks = %+v, want one passing true", out.Verify.Checks)
	}
	if !slices.Equal(out.Verify.ChangedFiles, []string{"src/new.txt"}) {
		t.Errorf("changed_files = %v, want [src/new.txt]", out.Verify.ChangedFiles)
	}
	// The argv contract, read back from the stub log.
	var dispatch, verify, wait *herdertest.LogEntry
	for _, e := range herdertest.ReadLog(t, stateDir) {
		e := e
		switch e.Command() {
		case "dispatch":
			dispatch = &e
		case "verify":
			verify = &e
		case "wait":
			wait = &e
		}
	}
	if dispatch == nil || verify == nil || wait == nil {
		t.Fatalf("log missing dispatch, wait or verify: %v", logCommands(t, stateDir))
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
	if got := dispatch.Flag("path"); got != "src/" {
		t.Errorf("dispatch --path = %q, want src/", got)
	}
	if got := verify.Flag("repo"); got != "" {
		t.Errorf("verify carried --repo %q; herder 0.14.0 rejects verify --repo without --accept-with", got)
	}
	if got := verify.Flag("path"); got != "src/" {
		t.Errorf("verify --path = %q, want src/", got)
	}
	if got := verify.Flag("check"); got != "true" {
		t.Errorf("verify --check = %q, want true", got)
	}
	if got := wait.Flag("repo"); got != "" {
		t.Errorf("direct wait carried --repo %q, want none (source_repo is validated from the reply)", got)
	}
	// The brief on disk is the rendered 8-block contract.
	briefPath := filepath.Join(runDir, "briefs", key16(testKey)+"-1.md")
	if !bytes.Equal(mustRead(t, briefPath), renderDirectBrief(call)) {
		t.Errorf("brief file bytes differ from renderDirectBrief")
	}
}

func TestRunDirectVerifyFailed(t *testing.T) {
	repo, head := newDirectRepo(t)
	b, _, _ := newDirectBackend(t, repo, head, directHappyScenario(), nil, 0)
	out, err := b.RunDirect(context.Background(), directCall(head, 1, "false"))
	if err != nil {
		t.Fatalf("RunDirect: %v", err)
	}
	if out.Status != engine.StatusVerifyFailed {
		t.Fatalf("status = %s, want verify_failed", out.Status)
	}
	if out.Verify == nil || out.Verify.Verdict != "fail" || !out.Verify.ScopeOK {
		t.Errorf("receipt = %+v, want verdict fail with scope ok", out.Verify)
	}
	if len(out.Verify.Checks) != 1 || out.Verify.Checks[0].ExitCode == nil || *out.Verify.Checks[0].ExitCode != 1 || out.Verify.Checks[0].Passed {
		t.Errorf("checks = %+v, want one failed false with exit 1", out.Verify.Checks)
	}
	if out.Error == "" {
		t.Error("error is empty on verify_failed")
	}
	if out.Worktree == "" {
		t.Error("worktree is empty on verify_failed; the receipt keeps it for inspection")
	}
}

func TestRunDirectScopeViolation(t *testing.T) {
	repo, head := newDirectRepo(t)
	sc := directHappyScenario(herdertest.FileEdit{Path: "other/evil.txt", Content: "no\n"})
	b, _, _ := newDirectBackend(t, repo, head, sc, nil, 0)
	out, err := b.RunDirect(context.Background(), directCall(head, 1, "true"))
	if err != nil {
		t.Fatalf("RunDirect: %v", err)
	}
	if out.Status != engine.StatusVerifyFailed {
		t.Fatalf("status = %s, want verify_failed", out.Status)
	}
	if out.Verify == nil || out.Verify.ScopeOK {
		t.Errorf("receipt = %+v, want scope ok false", out.Verify)
	}
	if !slices.Equal(out.Verify.ChangedFiles, []string{"other/evil.txt"}) {
		t.Errorf("changed_files = %v, want [other/evil.txt]", out.Verify.ChangedFiles)
	}
}

func TestRunDirectNullExitCode(t *testing.T) {
	repo, head := newDirectRepo(t)
	b, _, _ := newDirectBackend(t, repo, head, directHappyScenario(), nil, 0)
	// A check killed by a signal records exit_code null, like herder's
	// Option<i32> Check.exit_code.
	out, err := b.RunDirect(context.Background(), directCall(head, 1, "kill -TERM $$"))
	if err != nil {
		t.Fatalf("RunDirect: %v", err)
	}
	if out.Status != engine.StatusVerifyFailed {
		t.Fatalf("status = %s, want verify_failed", out.Status)
	}
	if out.Verify == nil || len(out.Verify.Checks) != 1 {
		t.Fatalf("receipt = %+v, want one check", out.Verify)
	}
	c := out.Verify.Checks[0]
	if c.ExitCode != nil {
		t.Errorf("exit_code = %d, want null for a signaled check", *c.ExitCode)
	}
	if c.Passed {
		t.Error("passed = true for a signaled check")
	}
}

func TestRunDirectPermanentDispatchRejection(t *testing.T) {
	repo, head := newDirectRepo(t)
	two := 2
	sc := herdertest.Scenario{Rules: []herdertest.Rule{
		{Cmd: "dispatch", Envelope: json.RawMessage(`{"ok": false, "data": null, "error": "brief missing <task>"}`), Exit: &two},
	}}
	b, stateDir, _ := newDirectBackend(t, repo, head, sc, nil, 0)
	_, err := b.RunDirect(context.Background(), directCall(head, 1, "true"))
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
	repo, head := newDirectRepo(t)
	dir := t.TempDir()
	sc, pidFile := blockingVerifyScenario(t, dir)
	old := verifyTermGrace
	verifyTermGrace = 100 * time.Millisecond
	defer func() { verifyTermGrace = old }()
	stateDir, runDir := t.TempDir(), t.TempDir()
	var pinSawVerify bool
	checkPin := func(context.Context) error {
		if logHasCommand(stateDir, "verify") {
			pinSawVerify = true
		}
		return nil
	}
	b := newDirectBackendAt(t, repo, head, runDir, stateDir, sc, checkPin, 2*time.Second)
	// Observe the PGID record while the verify is blocked: it must exist
	// before the gate is released, naming this boot and both run IDs.
	recCh := make(chan pgidRecord, 1)
	go func() {
		deadline := time.Now().Add(10 * time.Second)
		for time.Now().Before(deadline) {
			if logHasCommand(stateDir, "verify") {
				data, err := os.ReadFile(filepath.Join(VerifyPGIDDir(runDir), key16(testKey)+"-1.json"))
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
	out, err := b.RunDirect(context.Background(), directCall(head, 1, "true"))
	if err != nil {
		t.Fatalf("RunDirect: %v", err)
	}
	if out.Status != engine.StatusVerifyFailed {
		t.Fatalf("status = %s, want verify_failed", out.Status)
	}
	if out.Verify == nil || out.Verify.Verdict != "timeout" {
		t.Errorf("receipt = %+v, want verdict timeout", out.Verify)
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
	repo, head := newDirectRepo(t)
	dir := t.TempDir()
	sc, pidFile := blockingVerifyScenario(t, dir)
	old := verifyTermGrace
	verifyTermGrace = 100 * time.Millisecond
	defer func() { verifyTermGrace = old }()
	stateDir, runDir := t.TempDir(), t.TempDir()
	b := newDirectBackendAt(t, repo, head, runDir, stateDir, sc, nil, 30*time.Second)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go func() {
		// Cancel once the verify is blocked with its grandchild spawned.
		deadline := time.Now().Add(10 * time.Second)
		for time.Now().Before(deadline) {
			if _, err := os.Stat(pidFile); err == nil {
				cancel()
				return
			}
			time.Sleep(5 * time.Millisecond)
		}
	}()
	out, err := b.RunDirect(ctx, directCall(head, 1, "true"))
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("err = %v, want context.Canceled", err)
	}
	if out.Status != "" {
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
	out, err := b.RunDirect(context.Background(), directCall(head, 1, "true"))
	if !errors.Is(err, drift) {
		t.Fatalf("err = %v, want the pin drift error after verify", err)
	}
	if out.Status == engine.StatusOK {
		t.Fatal("settled ok despite the main-checkout pin drift")
	}
}

func TestRunDirectPreVerifyReuse(t *testing.T) {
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
	call := directCall(head, 1, "true")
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
	if out.Status != engine.StatusOK {
		t.Fatalf("phase 2 status = %s, want ok (error %q)", out.Status, out.Error)
	}
	if out.Verify == nil || out.Verify.Verdict != "pass" || !out.Verify.ScopeOK {
		t.Errorf("phase 2 receipt = %+v, want the reused pass", out.Verify)
	}
	if !slices.Equal(out.Verify.ChangedFiles, []string{"src/new.txt"}) {
		t.Errorf("phase 2 changed_files = %v, want [src/new.txt]", out.Verify.ChangedFiles)
	}
	if n := countCommands(t, stateDir, "verify"); n != 1 {
		t.Errorf("verify ran %d times, want 1 (the stored entry is reused)", n)
	}
	if n := countCommands(t, stateDir, "dispatch"); n != 2 {
		t.Errorf("dispatch ran %d times, want 2 (the re-attach replays)", n)
	}
}
