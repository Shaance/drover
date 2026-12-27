package main

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/Shaance/drover/internal/herdertest"
	"github.com/Shaance/drover/internal/proc"
)

// ---- test infrastructure ----

var (
	droverOnce sync.Once
	droverPath string
	droverErr  error
)

// buildDrover builds the CLI binary once per test process: every CLI test
// exercises the real entrypoint as a child process.
func buildDrover(t *testing.T) string {
	t.Helper()
	droverOnce.Do(func() {
		dir, err := os.MkdirTemp("", "drover-cli-")
		if err != nil {
			droverErr = err
			return
		}
		droverPath = filepath.Join(dir, "drover")
		cmd := exec.Command("go", "build", "-o", droverPath, "github.com/Shaance/drover/cmd/drover")
		if out, err := cmd.CombinedOutput(); err != nil {
			droverErr = fmt.Errorf("building drover: %v\n%s", err, out)
		}
	})
	if droverErr != nil {
		t.Fatalf("%v", droverErr)
	}
	return droverPath
}

// filterEnv returns env without the named keys.
func filterEnv(env []string, keys ...string) []string {
	out := env[:0:0]
outer:
	for _, kv := range env {
		for _, k := range keys {
			if strings.HasPrefix(kv, k+"=") {
				continue outer
			}
		}
		out = append(out, kv)
	}
	return out
}

// stripGit removes every inherited GIT_* variable: config injection
// (GIT_CONFIG_COUNT and its key/value pairs) and repository redirection must
// never reach a fixture's git.
func stripGit(env []string) []string {
	out := env[:0:0]
	for _, kv := range env {
		if strings.HasPrefix(kv, "GIT_") {
			continue
		}
		out = append(out, kv)
	}
	return out
}

// gitEnv returns a minimal Git environment: a temp HOME and XDG config home,
// global and system config disabled, no inherited repository overrides.
func gitEnv(home string) []string {
	return append(stripGit(filterEnv(os.Environ(), "HOME", "XDG_CONFIG_HOME")),
		"HOME="+home,
		"XDG_CONFIG_HOME="+filepath.Join(home, ".config"),
		"GIT_CONFIG_NOSYSTEM=1",
		"GIT_CONFIG_GLOBAL=/dev/null",
	)
}

// cliEnv is one test's isolated world: HOME, state dirs, a git repo, the
// stub herder on PATH and a scenario file.
type cliEnv struct {
	t         *testing.T
	home      string
	stateDir  string
	herderDir string
	repo      string
	work      string
	scenario  string
	stubBin   string
}

func newCLIEnv(t *testing.T, sc herdertest.Scenario) *cliEnv {
	t.Helper()
	e := &cliEnv{t: t}
	e.home = t.TempDir()
	e.stateDir = t.TempDir()
	e.herderDir = t.TempDir()
	e.work = t.TempDir()
	e.repo = filepath.Join(t.TempDir(), "repo")
	if err := os.MkdirAll(e.repo, 0o755); err != nil {
		t.Fatal(err)
	}
	initRepo(t, e.repo)
	e.stubBin = herdertest.BuildStub(t)
	e.scenario = herdertest.WriteScenario(t, t.TempDir(), sc)
	return e
}

func initRepo(t *testing.T, dir string) {
	t.Helper()
	git(t, dir, "init", "-q")
	if err := os.WriteFile(filepath.Join(dir, "file.txt"), []byte("hello\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	git(t, dir, "-c", "user.email=t@example.com", "-c", "user.name=t", "add", "-A")
	git(t, dir, "-c", "user.email=t@example.com", "-c", "user.name=t", "commit", "-q", "-m", "init")
}

func git(t *testing.T, dir string, args ...string) string {
	t.Helper()
	cmd := exec.Command("git", append([]string{"-C", dir}, args...)...)
	cmd.Env = gitEnv(t.TempDir())
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %v: %v\n%s", args, err, out)
	}
	return string(out)
}

func (e *cliEnv) env() []string {
	return append(stripGit(filterEnv(os.Environ(),
		"HOME", "XDG_CONFIG_HOME", "DROVER_STATE_DIR", "HERDER_STATE_DIR",
		"DROVER_STUB_SCENARIO", "DROVER_STUB_FIFO_SELF_TIMEOUT", "PATH")),
		"HOME="+e.home,
		"XDG_CONFIG_HOME="+filepath.Join(e.home, ".config"),
		"GIT_CONFIG_NOSYSTEM=1",
		"GIT_CONFIG_GLOBAL=/dev/null",
		"DROVER_STATE_DIR="+e.stateDir,
		"HERDER_STATE_DIR="+e.herderDir,
		"DROVER_STUB_SCENARIO="+e.scenario,
		"PATH="+filepath.Dir(e.stubBin)+string(os.PathListSeparator)+os.Getenv("PATH"),
	)
}

// stubEnv returns the environment for a direct stub call: the test's store
// and home, no scenario (the default answer is what such a read asserts),
// and no inherited Git or stub overrides.
func (e *cliEnv) stubEnv() []string {
	return append(stripGit(filterEnv(os.Environ(),
		"HOME", "XDG_CONFIG_HOME", "DROVER_STATE_DIR", "HERDER_STATE_DIR",
		"DROVER_STUB_SCENARIO", "DROVER_STUB_FIFO_SELF_TIMEOUT")),
		"HOME="+e.home,
		"HERDER_STATE_DIR="+e.herderDir,
	)
}

func (e *cliEnv) cmd(args ...string) *exec.Cmd {
	c := exec.Command(buildDrover(e.t), args...)
	c.Env = e.env()
	return c
}

// run executes the CLI to completion and returns stdout, stderr, exit code.
func (e *cliEnv) run(args ...string) (string, string, int) {
	e.t.Helper()
	c := e.startChild(args...)
	code := c.wait(e.t)
	return c.stdout.String(), c.stderr.String(), code
}

func exitCodeOf(err error) int {
	if err == nil {
		return 0
	}
	if ee, ok := err.(*exec.ExitError); ok {
		return ee.ExitCode()
	}
	return -1
}

// syncBuffer is a bytes.Buffer safe for concurrent use: a test may poll a
// running child's captured output while the copy goroutine writes it.
type syncBuffer struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (s *syncBuffer) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.Write(p)
}

func (s *syncBuffer) String() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.String()
}

// childBound bounds every join of a test child.
const childBound = 60 * time.Second

// child is a running test process with captured output and exactly one Wait:
// the goroutine in startChildCmd stores the result and closes done, so any
// number of joins observe it without racing the wait or each other.
type child struct {
	cmd            *exec.Cmd
	stdout, stderr *syncBuffer
	done           chan struct{}
	err            error
}

// startChildCmd starts a prepared command with captured output and one Wait.
// It sets no SysProcAttr: group leadership is drover's own (leadGroup), so a
// broken leadGroup stays visible here instead of being masked by the test.
// The cleanup best-effort kills the child's process group (ESRCH-tolerant)
// and joins once; the intentional crash step (child.kill) signals only the
// child and leaves the orphans for the resume.
func startChildCmd(t *testing.T, cmd *exec.Cmd) *child {
	t.Helper()
	c := &child{cmd: cmd, stdout: &syncBuffer{}, stderr: &syncBuffer{}, done: make(chan struct{})}
	cmd.Stdout = c.stdout
	cmd.Stderr = c.stderr
	if err := cmd.Start(); err != nil {
		t.Fatalf("starting %v: %v", cmd.Args, err)
	}
	go func() { c.err = cmd.Wait(); close(c.done) }()
	t.Cleanup(func() {
		select {
		case <-c.done:
		default:
			_ = syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
			_ = cmd.Process.Kill()
		}
		c.join(t, 10*time.Second)
		if t.Failed() {
			// Collect any orphan the failed test left in the child's group.
			_ = syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
		}
	})
	return c
}

func (e *cliEnv) startChild(args ...string) *child { return e.startChildDir("", args...) }

// runIDFrom extracts the run ID from drover's "drover: run <id>" stderr line.
func runIDFrom(t *testing.T, stderr string) string {
	t.Helper()
	for _, ln := range strings.Split(stderr, "\n") {
		if id, ok := strings.CutPrefix(ln, "drover: run "); ok {
			return id
		}
	}
	t.Fatalf("no run ID line in stderr %q", stderr)
	return ""
}

// startChildDir starts the CLI with the given working directory ("" keeps
// the test process's).
func (e *cliEnv) startChildDir(dir string, args ...string) *child {
	e.t.Helper()
	cmd := e.cmd(args...)
	if dir != "" {
		cmd.Dir = dir
	}
	return startChildCmd(e.t, cmd)
}

// join waits bounded for the child's single Wait result; on timeout it
// terminates the owned group and fails the test. Safe to call any number of
// times: done closes once, after the result is stored.
func (c *child) join(t *testing.T, bound time.Duration) {
	t.Helper()
	select {
	case <-c.done:
		return
	case <-time.After(bound):
	}
	_ = syscall.Kill(-c.cmd.Process.Pid, syscall.SIGKILL)
	_ = c.cmd.Process.Kill()
	select {
	case <-c.done:
	case <-time.After(10 * time.Second):
		t.Fatalf("%v did not exit after SIGKILL", c.cmd.Args)
	}
	t.Fatalf("%v did not exit within %s", c.cmd.Args, bound)
}

// wait joins with the default bound and returns the exit code.
func (c *child) wait(t *testing.T) int {
	t.Helper()
	c.join(t, childBound)
	return exitCodeOf(c.err)
}

// kill SIGKILLs the child only; its herder children survive as orphans.
func (c *child) kill(t *testing.T) {
	t.Helper()
	if err := c.cmd.Process.Kill(); err != nil {
		t.Fatalf("killing child: %v", err)
	}
	c.join(t, childBound)
}

// sigintGroup sends SIGINT to the child's whole process group (the child
// leads its group, so the group ID is its PID).
func (c *child) sigintGroup(t *testing.T) {
	t.Helper()
	if err := syscall.Kill(-c.cmd.Process.Pid, syscall.SIGINT); err != nil {
		t.Fatalf("signalling group: %v", err)
	}
}

func (e *cliEnv) writeScript(name, content string) string {
	e.t.Helper()
	path := filepath.Join(e.work, name)
	mustWrite(e.t, path, []byte(content))
	return path
}

// mustWrite writes data to path, failing the test on error.
func mustWrite(t *testing.T, path string, data []byte) {
	t.Helper()
	if err := os.WriteFile(path, data, 0o644); err != nil {
		t.Fatal(err)
	}
}

// mustRead reads path, failing the test on error.
func mustRead(t *testing.T, path string) []byte {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return data
}

// mustMkdir creates path and its parents, failing the test on error.
func mustMkdir(t *testing.T, path string) {
	t.Helper()
	if err := os.MkdirAll(path, 0o755); err != nil {
		t.Fatal(err)
	}
}

// oneAgentScript is one schema-checked agent call on model m.
const oneAgentScript = `def main():
    return agent("review", model="m", schema=` + testSchema + `)
`

// runs lists the run IDs under the state dir.
func (e *cliEnv) runs() []string {
	e.t.Helper()
	ents, err := os.ReadDir(filepath.Join(e.stateDir, "runs"))
	if err != nil {
		if os.IsNotExist(err) {
			return nil
		}
		e.t.Fatal(err)
	}
	var out []string
	for _, ent := range ents {
		if ent.IsDir() {
			out = append(out, ent.Name())
		}
	}
	sort.Strings(out)
	return out
}

// runDir returns the single run directory, failing otherwise.
func (e *cliEnv) runDir() string {
	e.t.Helper()
	runs := e.runs()
	if len(runs) != 1 {
		e.t.Fatalf("got %d runs %v, want exactly 1", len(runs), runs)
	}
	return filepath.Join(e.stateDir, "runs", runs[0])
}

func (e *cliEnv) readMeta(t *testing.T, runDir string) map[string]any {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(runDir, "meta.json"))
	if err != nil {
		t.Fatal(err)
	}
	var m map[string]any
	if err := json.Unmarshal(data, &m); err != nil {
		t.Fatal(err)
	}
	return m
}

// journalCounts counts dispatch and settle lines in a run's journal.
func journalCounts(t *testing.T, runDir string) (dispatches, settles int) {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(runDir, "journal.jsonl"))
	if err != nil {
		if os.IsNotExist(err) {
			return 0, 0
		}
		t.Fatal(err)
	}
	for _, ln := range strings.Split(string(data), "\n") {
		if strings.Contains(ln, `"type":"dispatch"`) {
			dispatches++
		}
		if strings.Contains(ln, `"type":"settle"`) {
			settles++
		}
	}
	return dispatches, settles
}

func waitForCondition(t *testing.T, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

// waitProcessGone waits, bounded, for the process with the given PID to exit.
func waitProcessGone(t *testing.T, pid int) {
	t.Helper()
	waitForCondition(t, fmt.Sprintf("process %d to exit", pid), func() bool {
		_, err := proc.StartTime(pid)
		return err != nil
	})
}

func (e *cliEnv) logCount(cmd string) int {
	e.t.Helper()
	n := 0
	for _, entry := range herdertest.ReadLog(e.t, e.herderDir) {
		if entry.Command() == cmd {
			n++
		}
	}
	return n
}

func (e *cliEnv) waitLogAtLeast(cmd string, n int) {
	e.t.Helper()
	waitForCondition(e.t, fmt.Sprintf("%d %s log entries", n, cmd), func() bool {
		return e.logCount(cmd) >= n
	})
}

// stubReport is a report whose fenced json block validates against testSchema.
const stubReport = "Full report.\n\n```json\n{\"verdict\": \"approve\"}\n```\n"

const testSchema = `{"type": "object", "properties": {"verdict": {"type": "string"}}, "required": ["verdict"]}`

// finishedWaitRule makes every wait answer finished with stubReport.
func finishedWaitRule() herdertest.Rule {
	return herdertest.Rule{Cmd: "wait", SetState: "finished", SetReport: stubReport}
}

// ---- tests ----

const panelScript = `SCHEMA = ` + testSchema + `
def main():
    thunks = [
        lambda: agent("review one", model="rev1", schema=SCHEMA, label="r1"),
        lambda: agent("review two", model="rev2", schema=SCHEMA, label="r2"),
        lambda: agent("review three", model="rev3", schema=SCHEMA, label="r3"),
    ]
    return parallel(thunks)
`

var panelRoutes = []string{"rev1=vibe:m1", "rev2=codex:m2", "rev3=claude:m3"}

// TestCLIRunPanel: a 3-reviewer panel on vibe, codex and claude routes
// returns a schema-valid result from each executor; meta.json, the journal,
// the briefs and result.json are all written.
func TestCLIRunPanel(t *testing.T) {
	e := newCLIEnv(t, herdertest.Scenario{Rules: []herdertest.Rule{finishedWaitRule()}})
	script := e.writeScript("panel.star", panelScript)
	stdout, stderr, code := e.run("run", script, "--repo", e.repo,
		"--route", panelRoutes[0], "--route", panelRoutes[1], "--route", panelRoutes[2])
	if code != 0 {
		t.Fatalf("exit %d, stderr:\n%s", code, stderr)
	}
	want := `[{"verdict":"approve"},{"verdict":"approve"},{"verdict":"approve"}]`
	if stdout != want+"\n" {
		t.Errorf("stdout %q, want %q", stdout, want+"\n")
	}
	runDir := e.runDir()
	// result.json holds the same bytes without the trailing newline.
	data, err := os.ReadFile(filepath.Join(runDir, "result.json"))
	if err != nil {
		t.Fatal(err)
	}
	if string(data) != want {
		t.Errorf("result.json %q, want %q", data, want)
	}
	// meta.json records the pin, caps, group and status.
	m := e.readMeta(t, runDir)
	if m["status"] != "ok" {
		t.Errorf("meta status %v", m["status"])
	}
	if m["max_calls"] != float64(200) || m["cap"] != float64(4) || m["deadline"] != "30m0s" {
		t.Errorf("meta caps %v", m)
	}
	head := strings.TrimSpace(git(t, e.repo, "rev-parse", "HEAD"))
	pin, _ := m["pin"].(map[string]any)
	if pin["Head"] != head {
		t.Errorf("meta pin head %v, want %s", pin["Head"], head)
	}
	if m["pgid"] == float64(0) || m["boot_id"] == "" || m["started"] == "" {
		t.Errorf("meta process record %v", m)
	}
	if m["herder_bin"] != e.stubBin {
		t.Errorf("meta herder_bin %v, want %s", m["herder_bin"], e.stubBin)
	}
	// The journal holds one dispatch and one settle per reviewer.
	if d, s := journalCounts(t, runDir); d != 3 || s != 3 {
		t.Errorf("journal %d dispatches %d settles, want 3/3", d, s)
	}
	// The stub saw one dispatch per executor with distinct request IDs.
	var requestIDs []string
	executors := map[string]bool{}
	for _, entry := range herdertest.ReadLog(t, e.herderDir) {
		if entry.Command() != "dispatch" {
			continue
		}
		requestIDs = append(requestIDs, entry.Flag("request-id"))
		executors[entry.Flag("executor")] = true
		if entry.Flag("mode") != "review" || entry.Flag("expected-head") != head {
			t.Errorf("dispatch flags mode=%q head=%q", entry.Flag("mode"), entry.Flag("expected-head"))
		}
	}
	if len(requestIDs) != 3 || executors["vibe"] != true || executors["codex"] != true || executors["claude"] != true {
		t.Errorf("dispatches %v executors %v", requestIDs, executors)
	}
	seen := map[string]bool{}
	for _, id := range requestIDs {
		if seen[id] {
			t.Errorf("duplicate request ID %s", id)
		}
		seen[id] = true
		if !strings.HasPrefix(id, "drover:"+filepath.Base(runDir)+":") {
			t.Errorf("request ID %q not scoped to the run", id)
		}
	}
	// Every persisted brief passes herder's brief linter in review mode.
	briefs, err := filepath.Glob(filepath.Join(runDir, "briefs", "*.md"))
	if err != nil || len(briefs) != 3 {
		t.Fatalf("briefs %v, err %v", briefs, err)
	}
	for _, b := range briefs {
		out, err := exec.Command("bash", filepath.Join("..", "..", "testdata", "herder", "check_brief.sh"), b, "review").CombinedOutput()
		if err != nil {
			t.Errorf("check_brief.sh %s: %v\n%s", b, err, out)
		}
	}
}

// TestCLIDistinctRuns: two identical run invocations produce distinct run
// IDs, request IDs and herder run IDs.
func TestCLIDistinctRuns(t *testing.T) {
	e := newCLIEnv(t, herdertest.Scenario{Rules: []herdertest.Rule{finishedWaitRule()}})
	script := e.writeScript("one.star", oneAgentScript)
	var stdouts []string
	for i := 0; i < 2; i++ {
		stdout, stderr, code := e.run("run", script, "--repo", e.repo, "--route", "m=vibe:m1")
		if code != 0 {
			t.Fatalf("run %d: exit %d\n%s", i, code, stderr)
		}
		stdouts = append(stdouts, strings.TrimSpace(stdout))
	}
	if stdouts[0] != stdouts[1] {
		t.Errorf("results differ: %q vs %q", stdouts[0], stdouts[1])
	}
	runs := e.runs()
	if len(runs) != 2 || runs[0] == runs[1] {
		t.Fatalf("runs %v, want 2 distinct", runs)
	}
	var requestIDs []string
	for _, entry := range herdertest.ReadLog(t, e.herderDir) {
		if entry.Command() == "dispatch" {
			requestIDs = append(requestIDs, entry.Flag("request-id"))
		}
	}
	if len(requestIDs) != 2 || requestIDs[0] == requestIDs[1] {
		t.Errorf("request IDs %v, want 2 distinct", requestIDs)
	}
	if ids := herdertest.RunIDs(t, e.herderDir); len(ids) != 2 {
		t.Errorf("herder runs %v, want 2 distinct", ids)
	}
}

// TestCLIRoutePrecedence: --route beats routes.toml, which beats presets.
// Resume rebuilds the flag layer from the run's recorded flag routes, applies
// new --route flags last, and reloads the file layers; meta.json's routes
// snapshot and recorded flags are the latest invocation's.
func TestCLIRoutePrecedence(t *testing.T) {
	e := newCLIEnv(t, herdertest.Scenario{Rules: []herdertest.Rule{finishedWaitRule()}})
	// Layer 1: presets.json in HOME.
	presetsDir := filepath.Join(e.home, ".ai-skills", "skills", "council", "references")
	if err := os.MkdirAll(presetsDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(presetsDir, "presets.json"),
		[]byte(`{"models": {"m1": ["high"], "m2": ["high"]}}`), 0o644); err != nil {
		t.Fatal(err)
	}
	// Layer 2: routes.toml routes m1 to codex.
	routesDir := filepath.Join(e.home, ".config", "drover")
	if err := os.MkdirAll(routesDir, 0o755); err != nil {
		t.Fatal(err)
	}
	routesPath := filepath.Join(routesDir, "routes.toml")
	if err := os.WriteFile(routesPath, []byte("[models.m1]\nexecutor = \"codex\"\nmodel = \"cm1\"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	script := e.writeScript("two.star", `def main():
    a = agent("one", model="m1")
    b = agent("two", model="m2")
    return [a, b]
`)
	dispatches := func() [][2]string {
		var out [][2]string
		for _, entry := range herdertest.ReadLog(t, e.herderDir) {
			if entry.Command() == "dispatch" {
				out = append(out, [2]string{entry.Flag("executor"), entry.Flag("model")})
			}
		}
		return out
	}
	// Run 1: the flag beats routes.toml for m1; m2 comes from presets.
	stdout1, stderr, code := e.run("run", script, "--repo", e.repo, "--route", "m1=vibe:vm1")
	if code != 0 {
		t.Fatalf("run: exit %d\n%s", code, stderr)
	}
	if got := dispatches(); len(got) != 2 || got[0] != [2]string{"vibe", "vm1"} || got[1] != [2]string{"vibe", "m2"} {
		t.Fatalf("run 1 dispatches %v, want [vibe:vm1 vibe:m2]", got)
	}
	runID := e.runs()[0]
	// Resume with no new flags: the recorded flag layer is rebuilt, so both
	// calls keep their keys and replay from the journal.
	before := e.logCount("dispatch")
	stdout2, stderr, code := e.run("resume", runID)
	if code != 0 {
		t.Fatalf("resume: exit %d\n%s", code, stderr)
	}
	if strings.TrimSpace(stdout2) != strings.TrimSpace(stdout1) {
		t.Errorf("resume result %q, want %q", stdout2, stdout1)
	}
	if n := e.logCount("dispatch") - before; n != 0 {
		t.Errorf("resume with no new flags dispatched %d calls, want 0 (recorded flag layer rebuilt)", n)
	}
	// A new --route flag applies last: m1 re-resolves to codex:cm1, a new call
	// key, so only m1 re-dispatches; m2 replays.
	before = e.logCount("dispatch")
	if _, stderr, code = e.run("resume", runID, "--route", "m1=codex:cm1"); code != 0 {
		t.Fatalf("resume with new flag: exit %d\n%s", code, stderr)
	}
	if newOnes := dispatches()[before:]; len(newOnes) != 1 || newOnes[0] != [2]string{"codex", "cm1"} {
		t.Errorf("resume dispatched %v, want exactly one codex:cm1", newOnes)
	}
	// meta.json records the latest invocation's flags and routes snapshot.
	m := e.readMeta(t, e.runDir())
	flagsJSON, _ := json.Marshal(m["route_flags"])
	if !strings.Contains(string(flagsJSON), "m1=vibe:vm1") || !strings.Contains(string(flagsJSON), "m1=codex:cm1") {
		t.Errorf("meta route_flags %s, want both recorded flags", flagsJSON)
	}
	routesJSON, _ := json.Marshal(m["routes"])
	if !strings.Contains(string(routesJSON), `"executor":"codex"`) || !strings.Contains(string(routesJSON), `"model":"cm1"`) {
		t.Errorf("meta routes snapshot %s, want the latest flag route", routesJSON)
	}
	// File layers reload: routes.toml now also routes m2 to codex, so the next
	// resume re-resolves m2 through the reloaded file layer (a new key) while
	// m1 keeps its recorded flag route and replays.
	if err := os.WriteFile(routesPath, []byte("[models.m1]\nexecutor = \"codex\"\nmodel = \"cm1\"\n\n[models.m2]\nexecutor = \"codex\"\nmodel = \"cm2\"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	// Status prints the latest invocation's recorded snapshot, not the edited
	// file: m2 still shows its presets route until a resume reloads it.
	statusOut, _, code := e.run("status", runID)
	if code != 0 {
		t.Fatalf("status exit %d", code)
	}
	if !strings.Contains(statusOut, "routes:") || !strings.Contains(statusOut, "m1=codex:cm1") ||
		!strings.Contains(statusOut, "m2=vibe:m2") {
		t.Errorf("status stdout %q, want the recorded snapshot (m1=codex:cm1 m2=vibe:m2)", statusOut)
	}
	if strings.Contains(statusOut, "cm2") {
		t.Errorf("status stdout %q, want no route from the edited routes.toml", statusOut)
	}
	before = e.logCount("dispatch")
	if _, stderr, code = e.run("resume", runID); code != 0 {
		t.Fatalf("resume after routes.toml edit: exit %d\n%s", code, stderr)
	}
	if newOnes := dispatches()[before:]; len(newOnes) != 1 || newOnes[0] != [2]string{"codex", "cm2"} {
		t.Errorf("resume after routes.toml edit dispatched %v, want exactly one codex:cm2", newOnes)
	}
}

// TestCLIMaxCalls: --max-calls 1 stops the run before the second dispatch
// with a call-cap error.
func TestCLIMaxCalls(t *testing.T) {
	e := newCLIEnv(t, herdertest.Scenario{Rules: []herdertest.Rule{finishedWaitRule()}})
	script := e.writeScript("two.star", `def main():
    a = agent("one", model="m")
    b = agent("two", model="m")
    return [a, b]
`)
	_, stderr, code := e.run("run", script, "--repo", e.repo, "--route", "m=vibe:m1", "--max-calls", "1")
	if code != 1 {
		t.Fatalf("exit %d, want 1; stderr:\n%s", code, stderr)
	}
	if !strings.Contains(stderr, "call cap of 1") {
		t.Errorf("stderr %q, want a call-cap error", stderr)
	}
	if n := e.logCount("dispatch"); n != 1 {
		t.Errorf("stub saw %d dispatches, want 1", n)
	}
	if d, s := journalCounts(t, e.runDir()); d != 1 || s != 1 {
		t.Errorf("journal %d/%d, want 1 dispatch 1 settle", d, s)
	}
}

// TestCLIResumeRefusedAfterCheckoutChange: resume refuses after a commit or
// an uncommitted edit to the reviewed checkout.
func TestCLIResumeRefusedAfterCheckoutChange(t *testing.T) {
	for _, tc := range []struct {
		name   string
		change func(t *testing.T, e *cliEnv)
	}{
		{"commit", func(t *testing.T, e *cliEnv) {
			if err := os.WriteFile(filepath.Join(e.repo, "file.txt"), []byte("changed\n"), 0o644); err != nil {
				t.Fatal(err)
			}
			git(t, e.repo, "-c", "user.email=t@example.com", "-c", "user.name=t", "commit", "-q", "-am", "change")
		}},
		{"uncommitted edit", func(t *testing.T, e *cliEnv) {
			if err := os.WriteFile(filepath.Join(e.repo, "file.txt"), []byte("changed\n"), 0o644); err != nil {
				t.Fatal(err)
			}
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := newCLIEnv(t, herdertest.Scenario{Rules: []herdertest.Rule{finishedWaitRule()}})
			script := e.writeScript("one.star", `def main():
    return agent("review", model="m")
`)
			_, stderr, code := e.run("run", script, "--repo", e.repo, "--route", "m=vibe:m1")
			if code != 0 {
				t.Fatalf("run: exit %d\n%s", code, stderr)
			}
			tc.change(t, e)
			_, stderr, code = e.run("resume", e.runs()[0])
			if code != 1 {
				t.Fatalf("resume exit %d, want 1; stderr:\n%s", code, stderr)
			}
			if !strings.Contains(stderr, "resume refused") || !strings.Contains(stderr, "checkout changed") {
				t.Errorf("stderr %q, want a checkout-change refusal", stderr)
			}
			if n := e.logCount("dispatch"); n != 1 {
				t.Errorf("stub saw %d dispatches, want 1 (refused before any call)", n)
			}
		})
	}
}

// TestCLIUsageErrors maps usage and environment errors to exit 2.
func TestCLIUsageErrors(t *testing.T) {
	e := newCLIEnv(t, herdertest.Scenario{})
	script := e.writeScript("one.star", `def main():
    return 1
`)
	nonRepo := t.TempDir()
	for _, tc := range []struct {
		name string
		args []string
	}{
		{"no args", nil},
		{"unknown command", []string{"bogus"}},
		{"run without script", []string{"run"}},
		{"unknown flag", []string{"run", script, "--bogus", "x"}},
		{"repeated single-valued flag", []string{"run", script, "--repo", e.repo, "--max-calls", "1", "--max-calls", "2"}},
		{"missing script", []string{"run", filepath.Join(e.work, "nope.star"), "--repo", e.repo}},
		{"not a worktree", []string{"run", script, "--repo", nonRepo}},
		{"bad route flag", []string{"run", script, "--repo", e.repo, "--route", "bad"}},
		{"resume unknown run", []string{"resume", "20260101-000000-0000"}},
		{"status unknown run", []string{"status", "20260101-000000-0000"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, _, code := e.run(tc.args...)
			if code != 2 {
				t.Errorf("exit %d, want 2", code)
			}
		})
	}
}

// TestCLIFlagsEqualsForm: --name=value is accepted for every value flag, and
// --route stays repeatable across both forms.
func TestCLIFlagsEqualsForm(t *testing.T) {
	e := newCLIEnv(t, herdertest.Scenario{Rules: []herdertest.Rule{finishedWaitRule()}})
	script := e.writeScript("two.star", `def main():
    a = agent("one", model="m1")
    b = agent("two", model="m2")
    return [a, b]
`)
	_, stderr, code := e.run("run", script, "--repo="+e.repo,
		"--route=m1=vibe:v1", "--route", "m2=codex:c2", "--max-calls=200", "--cap=4", "--deadline=30m")
	if code != 0 {
		t.Fatalf("exit %d\nstderr:\n%s", code, stderr)
	}
	var got [][2]string
	for _, entry := range herdertest.ReadLog(t, e.herderDir) {
		if entry.Command() == "dispatch" {
			got = append(got, [2]string{entry.Flag("executor"), entry.Flag("model")})
		}
	}
	if len(got) != 2 || got[0] != [2]string{"vibe", "v1"} || got[1] != [2]string{"codex", "c2"} {
		t.Errorf("dispatches %v, want [vibe:v1 codex:c2]", got)
	}
}

// TestCLIResumeBadDeadline: a stored deadline that does not parse or is not
// positive refuses the resume right after meta.json is read — before orphan
// handling, any meta write, or the checkout check.
func TestCLIResumeBadDeadline(t *testing.T) {
	for _, tc := range []struct {
		name     string
		deadline string
		editRepo bool
	}{
		{"unparsable", "bogus", false},
		{"before the checkout check", "0s", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := newCLIEnv(t, herdertest.Scenario{Rules: []herdertest.Rule{finishedWaitRule()}})
			script := e.writeScript("one.star", oneAgentScript)
			if _, stderr, code := e.run("run", script, "--repo", e.repo, "--route", "m=vibe:m1"); code != 0 {
				t.Fatalf("run exit %d\n%s", code, stderr)
			}
			metaPath := filepath.Join(e.runDir(), "meta.json")
			data, err := os.ReadFile(metaPath)
			if err != nil {
				t.Fatal(err)
			}
			corrupt := bytes.Replace(data, []byte(`"deadline": "30m0s"`), []byte(`"deadline": "`+tc.deadline+`"`), 1)
			if bytes.Equal(corrupt, data) {
				t.Fatal("deadline line not found in meta.json")
			}
			if err := os.WriteFile(metaPath, corrupt, 0o644); err != nil {
				t.Fatal(err)
			}
			if tc.editRepo {
				if err := os.WriteFile(filepath.Join(e.repo, "file.txt"), []byte("changed\n"), 0o644); err != nil {
					t.Fatal(err)
				}
			}
			_, stderr, code := e.run("resume", e.runs()[0])
			if code != 1 {
				t.Fatalf("resume exit %d, want 1\nstderr:\n%s", code, stderr)
			}
			if !strings.Contains(stderr, "bad deadline") {
				t.Errorf("stderr %q, want the deadline error before any other check", stderr)
			}
			after, err := os.ReadFile(metaPath)
			if err != nil {
				t.Fatal(err)
			}
			if !bytes.Equal(after, corrupt) {
				t.Errorf("meta.json was rewritten before the deadline refusal")
			}
		})
	}
}

// TestCLIResumeMissingHerderStateDir: a meta.json without herder_state_dir
// refuses the resume right after it is read — before orphan handling, any meta
// write, or the checkout check — instead of silently defaulting every herder
// command to the ambient store.
func TestCLIResumeMissingHerderStateDir(t *testing.T) {
	e := newCLIEnv(t, herdertest.Scenario{Rules: []herdertest.Rule{finishedWaitRule()}})
	script := e.writeScript("one.star", oneAgentScript)
	if _, stderr, code := e.run("run", script, "--repo", e.repo, "--route", "m=vibe:m1"); code != 0 {
		t.Fatalf("run exit %d\n%s", code, stderr)
	}
	metaPath := filepath.Join(e.runDir(), "meta.json")
	data, err := os.ReadFile(metaPath)
	if err != nil {
		t.Fatal(err)
	}
	// Rename the key so the decode leaves HerderStateDir empty.
	corrupt := bytes.Replace(data, []byte(`"herder_state_dir"`), []byte(`"herder_state_dir_removed"`), 1)
	if bytes.Equal(corrupt, data) {
		t.Fatal("herder_state_dir line not found in meta.json")
	}
	if err := os.WriteFile(metaPath, corrupt, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(e.repo, "file.txt"), []byte("changed\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	_, stderr, code := e.run("resume", e.runs()[0])
	if code != 1 {
		t.Fatalf("resume exit %d, want 1\nstderr:\n%s", code, stderr)
	}
	if !strings.Contains(stderr, "missing herder_state_dir") {
		t.Errorf("stderr %q, want the herder_state_dir refusal before any other check", stderr)
	}
	after, err := os.ReadFile(metaPath)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(after, corrupt) {
		t.Errorf("meta.json was rewritten before the herder_state_dir refusal")
	}
}

// TestStateDirAbsolute: a relative DROVER_STATE_DIR is made absolute against
// the process working directory.
func TestStateDirAbsolute(t *testing.T) {
	t.Setenv("DROVER_STATE_DIR", "relstate")
	d, err := stateDir()
	if err != nil {
		t.Fatal(err)
	}
	if !filepath.IsAbs(d) {
		t.Errorf("stateDir %q, want an absolute path", d)
	}
}

// TestCLIExit3KeepsCodeOnMetaWriteFailure: in the exit-3 branch a failed
// final meta write is reported but the exit code stays 3 (an earlier code
// applies).
func TestCLIExit3KeepsCodeOnMetaWriteFailure(t *testing.T) {
	fifo := herdertest.Mkfifo(t, t.TempDir(), "gate")
	e := newCLIEnv(t, herdertest.Scenario{Rules: []herdertest.Rule{
		{Cmd: "wait", Limit: 1, Fifo: fifo, SetState: "failed"},
	}})
	script := e.writeScript("one.star", oneAgentScript)
	c := e.startChild("run", script, "--repo", e.repo, "--route", "m=vibe:m1")
	e.waitLogAtLeast("wait", 1)
	metaPath := filepath.Join(e.runDir(), "meta.json")
	if err := os.Remove(metaPath); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(metaPath, 0o755); err != nil {
		t.Fatal(err)
	}
	herdertest.ReleaseFifo(t, fifo)
	if code := c.wait(t); code != 3 {
		t.Fatalf("run exit %d, want 3 (the meta write failure must not drop it)\nstderr:\n%s", code, c.stderr)
	}
	if !strings.Contains(c.stderr.String(), "writing meta.json") {
		t.Errorf("stderr %q, want the meta write failure reported", c.stderr)
	}
	if !strings.Contains(c.stderr.String(), "settled failed") {
		t.Errorf("stderr %q, want the failed-path guidance", c.stderr)
	}
}

// TestCLIResumeBadJournalView: an unreadable journal fails the resume's
// per-key view read with exit 1 — before the run (no dispatch) and after it
// (the result was already printed) — although the engine itself tolerates
// the swap because it holds the journal open.
func TestCLIResumeBadJournalView(t *testing.T) {
	t.Run("before the run", func(t *testing.T) {
		e := newCLIEnv(t, herdertest.Scenario{Rules: []herdertest.Rule{finishedWaitRule()}})
		script := e.writeScript("one.star", oneAgentScript)
		if _, stderr, code := e.run("run", script, "--repo", e.repo, "--route", "m=vibe:m1"); code != 0 {
			t.Fatalf("run exit %d\n%s", code, stderr)
		}
		jpath := filepath.Join(e.runDir(), "journal.jsonl")
		if err := os.Rename(jpath, jpath+".moved"); err != nil {
			t.Fatal(err)
		}
		if err := os.Mkdir(jpath, 0o755); err != nil {
			t.Fatal(err)
		}
		before := e.logCount("dispatch")
		_, stderr, code := e.run("resume", e.runs()[0])
		if code != 1 {
			t.Fatalf("resume exit %d, want 1\nstderr:\n%s", code, stderr)
		}
		if !strings.Contains(stderr, "reading journal") {
			t.Errorf("stderr %q, want the view read error", stderr)
		}
		if n := e.logCount("dispatch") - before; n != 0 {
			t.Errorf("resume dispatched %d calls despite the unreadable view", n)
		}
	})
	t.Run("after the run", func(t *testing.T) {
		fifo := herdertest.Mkfifo(t, t.TempDir(), "gate")
		e := newCLIEnv(t, herdertest.Scenario{Rules: []herdertest.Rule{
			{Cmd: "wait", Limit: 1, Fifo: fifo, SetState: "finished", SetReport: stubReport},
		}})
		script := e.writeScript("one.star", oneAgentScript)
		c := e.startChild("run", script, "--repo", e.repo, "--route", "m=vibe:m1")
		e.waitLogAtLeast("wait", 1)
		// Swap the journal path for a directory while the engine holds the
		// original open: its appends still land, the view read fails.
		jpath := filepath.Join(e.runDir(), "journal.jsonl")
		if err := os.Rename(jpath, jpath+".moved"); err != nil {
			t.Fatal(err)
		}
		if err := os.Mkdir(jpath, 0o755); err != nil {
			t.Fatal(err)
		}
		herdertest.ReleaseFifo(t, fifo)
		if code := c.wait(t); code != 1 {
			t.Fatalf("run exit %d, want 1\nstderr:\n%s", code, c.stderr)
		}
		if !strings.Contains(c.stderr.String(), "reading journal") {
			t.Errorf("stderr %q, want the view read error", c.stderr)
		}
	})
}

// TestCLILockRefusal: a second drover on one run is refused while the first
// holds the lock.
func TestCLILockRefusal(t *testing.T) {
	fifo := herdertest.Mkfifo(t, t.TempDir(), "gate")
	e := newCLIEnv(t, herdertest.Scenario{Rules: []herdertest.Rule{
		{Cmd: "dispatch", Fifo: fifo},
		finishedWaitRule(),
	}})
	script := e.writeScript("one.star", `def main():
    return agent("review", model="m")
`)
	c := e.startChild("run", script, "--repo", e.repo, "--route", "m=vibe:m1")
	e.waitLogAtLeast("dispatch", 1)
	runID := e.runs()[0]
	_, stderr, code := e.run("resume", runID)
	if code != 1 || !strings.Contains(stderr, "lock held") {
		t.Errorf("second resume: exit %d stderr %q, want lock refusal", code, stderr)
	}
	herdertest.ReleaseFifo(t, fifo)
	if code := c.wait(t); code != 0 {
		t.Errorf("first run exit %d, want 0; stderr:\n%s", code, c.stderr)
	}
}

// TestCLIWriteFailureAfterHerderSucceeded: a local write failing after
// herder succeeded leaves the attempt open; the resume re-attaches under the
// same request ID with byte-identical inputs and no duplicate launch.
func TestCLIWriteFailureAfterHerderSucceeded(t *testing.T) {
	fifo := herdertest.Mkfifo(t, t.TempDir(), "gate")
	e := newCLIEnv(t, herdertest.Scenario{Rules: []herdertest.Rule{
		{Cmd: "wait", Limit: 1, Fifo: fifo, SetState: "finished", SetReport: stubReport},
	}})
	script := e.writeScript("one.star", oneAgentScript)
	c := e.startChild("run", script, "--repo", e.repo, "--route", "m=vibe:m1")
	e.waitLogAtLeast("wait", 1)
	runDir := e.runDir()
	// Make the reports directory read-only so the report write fails after
	// herder finished.
	reportsDir := filepath.Join(runDir, "reports")
	if err := os.Chmod(reportsDir, 0o555); err != nil {
		t.Fatal(err)
	}
	herdertest.ReleaseFifo(t, fifo)
	if code := c.wait(t); code != 1 {
		t.Fatalf("run exit %d, want 1; stderr:\n%s", code, c.stderr)
	}
	if !strings.Contains(c.stderr.String(), "writing report") {
		t.Errorf("stderr %q, want a report write failure", c.stderr)
	}
	if d, s := journalCounts(t, runDir); d != 1 || s != 0 {
		t.Errorf("journal %d/%d, want the attempt open (1 dispatch, 0 settles)", d, s)
	}
	if err := os.Chmod(reportsDir, 0o755); err != nil {
		t.Fatal(err)
	}
	// Resume: the open attempt re-attaches under the same request ID with
	// byte-identical brief bytes; no second launch.
	briefBefore := dispatchBriefs(t, e)
	stdout, stderr, code := e.run("resume", e.runs()[0], "--route", "m=vibe:m1")
	if code != 0 {
		t.Fatalf("resume exit %d\n%s", code, stderr)
	}
	if !strings.Contains(stdout, `"approve"`) {
		t.Errorf("resume stdout %q", stdout)
	}
	briefAfter := dispatchBriefs(t, e)
	if len(briefAfter) != 2 || !bytes.Equal(briefBefore[0], briefAfter[0]) || !bytes.Equal(briefBefore[0], briefAfter[1]) {
		t.Errorf("replay brief bytes differ: %d dispatches", len(briefAfter))
	}
	if ids := herdertest.RunIDs(t, e.herderDir); len(ids) != 1 {
		t.Errorf("herder runs %v, want 1 (no duplicate launch)", ids)
	}
}

// dispatchBriefs returns the brief bytes of every logged dispatch, in order.
func dispatchBriefs(t *testing.T, e *cliEnv) [][]byte {
	t.Helper()
	var out [][]byte
	for _, entry := range herdertest.ReadLog(t, e.herderDir) {
		if entry.Command() == "dispatch" {
			out = append(out, entry.Brief())
		}
	}
	return out
}

// TestCLIStatus: status reads the journal read-only and prints settled, open
// and unresolved states with request IDs.
func TestCLIStatus(t *testing.T) {
	t.Run("settled run", func(t *testing.T) {
		e := newCLIEnv(t, herdertest.Scenario{Rules: []herdertest.Rule{finishedWaitRule()}})
		script := e.writeScript("one.star", `def main():
    return agent("review", model="m")
`)
		if _, stderr, code := e.run("run", script, "--repo", e.repo, "--route", "m=vibe:m1"); code != 0 {
			t.Fatalf("run: exit %d\n%s", code, stderr)
		}
		runID := e.runs()[0]
		runDir := e.runDir()
		before := snapshotDir(t, runDir)
		stdout, _, code := e.run("status", runID)
		if code != 0 {
			t.Fatalf("status exit %d", code)
		}
		if !strings.Contains(stdout, "main/agent0: ok (attempt 1") {
			t.Errorf("status stdout %q", stdout)
		}
		if !strings.Contains(stdout, "routes: m=vibe:m1") {
			t.Errorf("status stdout %q, want the recorded routes snapshot", stdout)
		}
		if after := snapshotDir(t, runDir); !maps.Equal(before, after) {
			t.Errorf("status wrote to the run dir:\nbefore %v\nafter %v", before, after)
		}
	})
	t.Run("open attempt", func(t *testing.T) {
		fifo := herdertest.Mkfifo(t, t.TempDir(), "gate")
		e := newCLIEnv(t, herdertest.Scenario{Rules: []herdertest.Rule{
			{Cmd: "wait", Fifo: fifo, SetState: "finished", SetReport: stubReport},
		}})
		script := e.writeScript("one.star", `def main():
    return agent("review", model="m")
`)
		c := e.startChild("run", script, "--repo", e.repo, "--route", "m=vibe:m1")
		e.waitLogAtLeast("wait", 1)
		runID := e.runs()[0]
		// The first invocation records the same status a resume writes.
		if m := e.readMeta(t, e.runDir()); m["status"] != "running" {
			t.Errorf("meta status %v while the run is live, want running", m["status"])
		}
		stdout, _, code := e.run("status", runID)
		if code != 0 {
			t.Fatalf("status exit %d", code)
		}
		if !strings.Contains(stdout, "open attempt 1") || !strings.Contains(stdout, "request ID drover:"+runID+":") {
			t.Errorf("status stdout %q, want the open attempt with its request ID", stdout)
		}
		herdertest.ReleaseFifo(t, fifo)
		_ = c.wait(t)
	})
}

// snapshotDir records every file's relative path, size, mtime and hash.
func snapshotDir(t *testing.T, dir string) map[string]string {
	t.Helper()
	out := map[string]string{}
	err := filepath.Walk(dir, func(path string, info os.FileInfo, err error) error {
		if err != nil {
			return err
		}
		rel, _ := filepath.Rel(dir, path)
		if info.IsDir() {
			out[rel+"/"] = "dir"
			return nil
		}
		data, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		sum := sha256.Sum256(data)
		out[rel] = fmt.Sprintf("%d:%d:%s", info.Size(), info.ModTime().UnixNano(), hex.EncodeToString(sum[:]))
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	return out
}

// TestCLIFinalWriteObstructed: a local write failing after the workflow
// settled exits 1; after restoring the run directory the resume regenerates
// the final files from the journal without relaunching.
func TestCLIFinalWriteObstructed(t *testing.T) {
	for _, tc := range []struct {
		name     string
		target   string
		obstruct func(t *testing.T, runDir string) (restore func())
		wantErr  string
	}{
		{
			name:   "result.json",
			target: "result.json",
			obstruct: func(t *testing.T, runDir string) func() {
				p := filepath.Join(runDir, "result.json")
				if err := os.Mkdir(p, 0o755); err != nil {
					t.Fatal(err)
				}
				return func() { os.Remove(p) }
			},
			wantErr: "result.json",
		},
		{
			name:   "meta.json",
			target: "meta.json",
			obstruct: func(t *testing.T, runDir string) func() {
				p := filepath.Join(runDir, "meta.json")
				saved, err := os.ReadFile(p)
				if err != nil {
					t.Fatal(err)
				}
				if err := os.Remove(p); err != nil {
					t.Fatal(err)
				}
				if err := os.Mkdir(p, 0o755); err != nil {
					t.Fatal(err)
				}
				return func() {
					os.Remove(p)
					if err := os.WriteFile(p, saved, 0o644); err != nil {
						t.Fatal(err)
					}
				}
			},
			wantErr: "writing meta.json",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fifo := herdertest.Mkfifo(t, t.TempDir(), "gate")
			e := newCLIEnv(t, herdertest.Scenario{Rules: []herdertest.Rule{
				{Cmd: "wait", Limit: 1, Fifo: fifo, SetState: "finished", SetReport: stubReport},
			}})
			script := e.writeScript("one.star", oneAgentScript)
			c := e.startChild("run", script, "--repo", e.repo, "--route", "m=vibe:m1")
			e.waitLogAtLeast("wait", 1)
			runDir := e.runDir()
			restore := tc.obstruct(t, runDir)
			herdertest.ReleaseFifo(t, fifo)
			if code := c.wait(t); code != 1 {
				t.Fatalf("run exit %d, want 1\nstderr:\n%s", code, c.stderr)
			}
			if !strings.Contains(c.stderr.String(), tc.wantErr) {
				t.Errorf("stderr %q, want a %s write failure", c.stderr, tc.target)
			}
			// The settle is durable: the journal holds it.
			if d, s := journalCounts(t, runDir); d != 1 || s != 1 {
				t.Errorf("journal %d/%d, want the call settled", d, s)
			}
			restore()
			logLen := len(herdertest.ReadLog(t, e.herderDir))
			stdout, stderr, code := e.run("resume", e.runs()[0])
			if code != 0 {
				t.Fatalf("resume exit %d\n%s", code, stderr)
			}
			if !strings.Contains(stdout, "approve") {
				t.Errorf("resume stdout %q", stdout)
			}
			if n := len(herdertest.ReadLog(t, e.herderDir)); n != logLen {
				t.Errorf("resume made %d herder calls, want 0 (journal replay)", n-logLen)
			}
		})
	}
}

// TestMain removes the process-scoped CLI build directory once the package
// suite has finished.
func TestMain(m *testing.M) {
	code := m.Run()
	if droverPath != "" {
		os.RemoveAll(filepath.Dir(droverPath))
	}
	herdertest.RemoveBuildDirs()
	os.Exit(code)
}

// TestCLIExit3FailedCalls: when the workflow finishes but a call settled
// failed during this invocation, drover prints the failed paths with the
// resume guidance and exits 3; a resume retries the failed call. A
// schema_null settle is not a failure and exits 0.
func TestCLIExit3FailedCalls(t *testing.T) {
	t.Run("failed call exits 3 and resume retries it", func(t *testing.T) {
		e := newCLIEnv(t, herdertest.Scenario{Rules: []herdertest.Rule{
			{Cmd: "wait", Match: map[string]string{"run": "stub-0001"}, SetState: "failed"},
			finishedWaitRule(),
		}})
		script := e.writeScript("two.star", `def main():
    a = agent("one", model="m1")
    b = agent("two", model="m2")
    return [a, b]
`)
		stdout, stderr, code := e.run("run", script, "--repo", e.repo,
			"--route", "m1=vibe:v1", "--route", "m2=codex:c2")
		if code != 3 {
			t.Fatalf("exit %d, want 3\nstderr:\n%s", code, stderr)
		}
		runID := e.runs()[0]
		if !strings.Contains(stderr, "main/agent0 settled failed") ||
			!strings.Contains(stderr, "drover resume "+runID+" retries them") {
			t.Errorf("stderr %q, want the failed path and the resume guidance", stderr)
		}
		if !strings.Contains(stdout, "null") {
			t.Errorf("stdout %q, want the failed call as null", stdout)
		}
		// The result is still persisted and the run recorded ok.
		if data, err := os.ReadFile(filepath.Join(e.runDir(), "result.json")); err != nil || !strings.Contains(string(data), "approve") {
			t.Errorf("result.json %q err %v", data, err)
		}
		if m := e.readMeta(t, e.runDir()); m["status"] != "ok" {
			t.Errorf("meta status %v, want ok", m["status"])
		}
		// Resume retries the failed call once: one new dispatch, exit 0.
		before := e.logCount("dispatch")
		stdout, stderr, code = e.run("resume", runID)
		if code != 0 {
			t.Fatalf("resume exit %d, want 0\nstderr:\n%s", code, stderr)
		}
		if n := e.logCount("dispatch") - before; n != 1 {
			t.Errorf("resume dispatched %d calls, want 1 (the failed call's retry)", n)
		}
		if !strings.Contains(stdout, "approve") {
			t.Errorf("resume stdout %q", stdout)
		}
	})
	t.Run("schema_null is not a failure", func(t *testing.T) {
		e := newCLIEnv(t, herdertest.Scenario{Rules: []herdertest.Rule{
			{Cmd: "wait", Limit: 1, SetState: "finished", SetReport: "turn one without a json block"},
			{Cmd: "resume", SetReport: "turn two without a json block"},
			{Cmd: "wait", SetState: "finished", SetReport: "turn two without a json block"},
		}})
		script := e.writeScript("one.star", oneAgentScript)
		stdout, stderr, code := e.run("run", script, "--repo", e.repo, "--route", "m=vibe:m1")
		if code != 0 {
			t.Fatalf("exit %d, want 0 (schema_null is not a failure)\nstderr:\n%s", code, stderr)
		}
		if strings.TrimSpace(stdout) != "null" {
			t.Errorf("stdout %q, want null", stdout)
		}
	})
	t.Run("a route change recovers: exit 0, then a pure replay", func(t *testing.T) {
		e := newCLIEnv(t, herdertest.Scenario{Rules: []herdertest.Rule{
			{Cmd: "wait", Match: map[string]string{"run": "stub-0001"}, SetState: "failed"},
			finishedWaitRule(),
		}})
		script := e.writeScript("one.star", oneAgentScript)
		_, stderr, code := e.run("run", script, "--repo", e.repo, "--route", "m=vibe:v1")
		if code != 3 {
			t.Fatalf("run exit %d, want 3\nstderr:\n%s", code, stderr)
		}
		runID := e.runs()[0]
		// Resume under a new route: a new key dispatches and settles ok. The
		// old key's failed settle is historical and must not keep exit 3.
		before := e.logCount("dispatch")
		stdout, stderr, code := e.run("resume", runID, "--route", "m=codex:c1")
		if code != 0 {
			t.Fatalf("resume exit %d, want 0\nstderr:\n%s", code, stderr)
		}
		if !strings.Contains(stdout, `"approve"`) {
			t.Errorf("resume stdout %q, want the approve result", stdout)
		}
		if n := e.logCount("dispatch") - before; n != 1 {
			t.Errorf("resume dispatched %d calls, want 1 (the new key)", n)
		}
		if m := e.readMeta(t, e.runDir()); m["status"] != "ok" {
			t.Errorf("meta status %v, want ok", m["status"])
		}
		// A pure replay under the recorded flags: zero launches, exit 0.
		before = e.logCount("dispatch")
		stdout, stderr, code = e.run("resume", runID)
		if code != 0 {
			t.Fatalf("replay exit %d, want 0\nstderr:\n%s", code, stderr)
		}
		if n := e.logCount("dispatch") - before; n != 0 {
			t.Errorf("replay dispatched %d calls, want 0", n)
		}
		if !strings.Contains(stdout, `"approve"`) {
			t.Errorf("replay stdout %q", stdout)
		}
	})
	t.Run("an attempt open at start that settles failed", func(t *testing.T) {
		fifo := herdertest.Mkfifo(t, t.TempDir(), "gate")
		e := newCLIEnv(t, herdertest.Scenario{Rules: []herdertest.Rule{
			{Cmd: "wait", Limit: 1, Fifo: fifo}, {Cmd: "wait", SetState: "failed"}}})
		c := e.startChild("run", e.writeScript("one.star", oneAgentScript), "--repo", e.repo, "--route", "m=vibe:m1")
		e.waitLogAtLeast("wait", 1)
		c.kill(t) // the attempt stays open; the blocked wait becomes an orphan observer
		_, stderr, code := e.run("resume", runIDFrom(t, c.stderr.String()))
		if code != 3 || !strings.Contains(stderr, "main/agent0 settled failed") {
			t.Fatalf("resume exit %d stderr %q, want exit 3 with the failed path", code, stderr)
		}
		if n := e.logCount("dispatch"); n != 2 {
			t.Errorf("dispatches %d, want 2 (original + replay)", n)
		}
		if m := e.readMeta(t, e.runDir()); m["status"] != "ok" {
			t.Errorf("meta status %v, want ok", m["status"])
		}
	})
	t.Run("the same key failing again on a later invocation", func(t *testing.T) {
		e := newCLIEnv(t, herdertest.Scenario{Rules: []herdertest.Rule{
			{Cmd: "wait", Limit: 1, Crash: 70}, {Cmd: "wait", Limit: 2, SetState: "failed"}}})
		script := e.writeScript("one.star", oneAgentScript)
		var runID string
		for i, want := range []int{1, 3, 3} {
			var stderr string
			var code int
			if i == 0 {
				_, stderr, code = e.run("run", script, "--repo", e.repo, "--route", "m=vibe:m1")
				runID = runIDFrom(t, stderr)
			} else {
				_, stderr, code = e.run("resume", runID)
			}
			if code != want || (i > 0 && !strings.Contains(stderr, "main/agent0 settled failed")) {
				t.Fatalf("invocation %d exit %d stderr %q, want %d with the failed path", i+1, code, stderr, want)
			}
		}
		if n := e.logCount("dispatch"); n != 3 {
			t.Errorf("dispatches %d, want 3 (original + replay + retry)", n)
		}
		if m := e.readMeta(t, e.runDir()); m["status"] != "ok" {
			t.Errorf("meta status %v, want ok", m["status"])
		}
	})
}

// TestCLIUsageBeforeSetup: a --cap outside 1..16 and a nonpositive deadline
// are usage errors (exit 2) before any setup: no run directory, no checkout
// read, no herder call.
func TestCLIUsageBeforeSetup(t *testing.T) {
	e := newCLIEnv(t, herdertest.Scenario{})
	script := e.writeScript("one.star", `def main():
    return 1
`)
	sub := filepath.Join(e.repo, "sub")
	mustMkdir(t, sub)
	// The empty-value rows run from the fixture root: their flags have
	// working fallbacks, so without the empty-value refusal the run would
	// proceed and exit 0 instead of 2.
	for _, tc := range []struct {
		name       string
		args       []string
		dir        string
		wantStderr string
	}{
		{"cap 17", []string{"run", script, "--repo", e.repo, "--cap", "17"}, "", ""},
		{"cap 0", []string{"run", script, "--repo", e.repo, "--cap", "0"}, "", ""},
		{"zero deadline", []string{"run", script, "--repo", e.repo, "--deadline", "0s"}, "", ""},
		{"negative deadline", []string{"run", script, "--repo", e.repo, "--deadline", "-5s"}, "", ""},
		{"empty max-calls", []string{"run", script, "--repo", e.repo, "--max-calls="}, e.repo, "flag --max-calls"},
		{"empty deadline", []string{"run", script, "--repo", e.repo, "--deadline", ""}, e.repo, "flag --deadline"},
		{"empty cap", []string{"run", script, "--repo", e.repo, "--cap="}, e.repo, "flag --cap"},
		{"subdirectory cwd", []string{"run", script}, sub, "not the work tree root"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := e.startChildDir(tc.dir, tc.args...)
			if code := c.wait(t); code != 2 {
				t.Errorf("exit %d, want 2", code)
			}
			if tc.wantStderr != "" && !strings.Contains(c.stderr.String(), tc.wantStderr) {
				t.Errorf("stderr %q, want it to name %q", c.stderr, tc.wantStderr)
			}
			if runs := e.runs(); len(runs) != 0 {
				t.Errorf("runs %v, want none created before the usage error", runs)
			}
			if n := len(herdertest.ReadLog(t, e.herderDir)); n != 0 {
				t.Errorf("herder called %d times before the usage error", n)
			}
		})
	}
}

// TestReserveRunDir: the run directory is reserved by an exclusive mkdir,
// retrying on collision; an existing directory is never accepted.
func TestReserveRunDir(t *testing.T) {
	t.Run("retries on collision", func(t *testing.T) {
		dir := t.TempDir()
		if err := os.Mkdir(filepath.Join(dir, "taken"), 0o755); err != nil {
			t.Fatal(err)
		}
		ids := []string{"taken", "taken", "fresh"}
		i := 0
		id, runDir, err := reserveRunDir(dir, func() string { id := ids[i]; i++; return id })
		if err != nil {
			t.Fatal(err)
		}
		if id != "fresh" || filepath.Base(runDir) != "fresh" {
			t.Fatalf("reserved %q %q, want fresh", id, runDir)
		}
		if i != 3 {
			t.Fatalf("generator called %d times, want 3", i)
		}
	})
	t.Run("bounded when every ID collides", func(t *testing.T) {
		dir := t.TempDir()
		if err := os.Mkdir(filepath.Join(dir, "taken"), 0o755); err != nil {
			t.Fatal(err)
		}
		if _, _, err := reserveRunDir(dir, func() string { return "taken" }); err == nil {
			t.Fatal("want a collision error")
		}
	})
}

// writeJournalLines writes literal journal lines to a fabricated run dir.
func writeJournalLines(t *testing.T, runDir string, lines ...string) {
	t.Helper()
	if err := os.MkdirAll(runDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(runDir, "journal.jsonl"), []byte(strings.Join(lines, "\n")+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
}

// TestCLIStatusHeadlineAndStall: status prints one headline per call path
// from its latest attempt, and the stall clock counts from the latest settle
// (or the earliest open dispatch when nothing settled), never from a fresh
// dispatch.
func TestCLIStatusHeadlineAndStall(t *testing.T) {
	dispatchLine := func(key, path, tm string, attempt int) string {
		return fmt.Sprintf(`{"type":"dispatch","time":%q,"key":%q,"path":%q,"attempt":%d,`+
			`"route":{"executor":"vibe","model":"m","effort":"","profile":""},"label":"a"}`, tm, key, path, attempt)
	}
	settleLine := func(key, path, tm string, attempt int, status string) string {
		return fmt.Sprintf(`{"type":"settle","time":%q,"key":%q,"path":%q,"attempt":%d,`+
			`"status":%q,"run_ref":"stub-0001","value":null,"report":"","error":""}`, tm, key, path, attempt, status)
	}
	// Ages are relative to now: build timestamps from the clock.
	ago := func(d time.Duration) string { return time.Now().Add(-d).UTC().Format(time.RFC3339Nano) }

	t.Run("one headline per path from the latest attempt", func(t *testing.T) {
		e := newCLIEnv(t, herdertest.Scenario{})
		runDir := filepath.Join(e.stateDir, "runs", "run0001")
		// Two keys for one path (a route change between invocations): an old
		// settle and a newer open dispatch. Only the open attempt is current.
		writeJournalLines(t, runDir,
			dispatchLine("k1", "main/agent0", ago(30*time.Minute), 1),
			settleLine("k1", "main/agent0", ago(29*time.Minute), 1, "ok"),
			dispatchLine("k2", "main/agent0", ago(time.Minute), 1),
		)
		stdout, _, code := e.run("status", "run0001")
		if code != 0 {
			t.Fatalf("status exit %d", code)
		}
		headlines := 0
		for _, ln := range strings.Split(stdout, "\n") {
			if strings.HasPrefix(ln, "main/agent0:") {
				headlines++
				if !strings.Contains(ln, "open attempt 1") {
					t.Errorf("headline %q, want the latest (open) attempt", ln)
				}
			}
		}
		if headlines != 1 {
			t.Errorf("got %d headlines for one path, want 1\nstdout:\n%s", headlines, stdout)
		}
	})

	t.Run("stall counts from the latest settle, not a fresh dispatch", func(t *testing.T) {
		e := newCLIEnv(t, herdertest.Scenario{})
		runDir := filepath.Join(e.stateDir, "runs", "run0002")
		writeJournalLines(t, runDir,
			dispatchLine("k1", "main/agent0", ago(31*time.Minute), 1),
			settleLine("k1", "main/agent0", ago(30*time.Minute), 1, "ok"),
			dispatchLine("k2", "main/agent0", ago(time.Minute), 1),
		)
		lock, err := proc.TryLock(filepath.Join(runDir, "lock"))
		if err != nil {
			t.Fatal(err)
		}
		stdout, _, code := e.run("status", "run0002")
		if code != 0 {
			t.Fatalf("status exit %d", code)
		}
		if !strings.Contains(stdout, "stalled:") {
			t.Errorf("stdout %q, want a stall line (last settle 30m ago, lock held)", stdout)
		}
		if err := lock.Close(); err != nil {
			t.Fatal(err)
		}
		stdout, _, code = e.run("status", "run0002")
		if code != 0 {
			t.Fatalf("status exit %d", code)
		}
		if strings.Contains(stdout, "stalled:") {
			t.Errorf("stdout %q, want no stall line once the lock is released", stdout)
		}
	})

	t.Run("nothing settled: the earliest open dispatch starts the clock", func(t *testing.T) {
		e := newCLIEnv(t, herdertest.Scenario{})
		runDir := filepath.Join(e.stateDir, "runs", "run0003")
		writeJournalLines(t, runDir,
			dispatchLine("k1", "main/agent0", ago(35*time.Minute), 1),
			dispatchLine("k2", "main/agent1", ago(time.Minute), 1),
		)
		lock, err := proc.TryLock(filepath.Join(runDir, "lock"))
		if err != nil {
			t.Fatal(err)
		}
		defer lock.Close()
		stdout, _, _ := e.run("status", "run0003")
		if !strings.Contains(stdout, "stalled:") {
			t.Errorf("stdout %q, want a stall line (earliest open dispatch 35m ago)", stdout)
		}
		// Removing the older open line leaves only a 1-minute-old dispatch:
		// no stall.
		writeJournalLines(t, runDir, dispatchLine("k2", "main/agent1", ago(time.Minute), 1))
		stdout, _, _ = e.run("status", "run0003")
		if strings.Contains(stdout, "stalled:") {
			t.Errorf("stdout %q, want no stall line with only a young open dispatch", stdout)
		}
	})

	t.Run("same key failed then open: the clock counts from the failed settle", func(t *testing.T) {
		e := newCLIEnv(t, herdertest.Scenario{})
		runDir := filepath.Join(e.stateDir, "runs", "run0004")
		writeJournalLines(t, runDir,
			dispatchLine("k1", "main/agent0", ago(31*time.Minute), 1),
			settleLine("k1", "main/agent0", ago(30*time.Minute), 1, "failed"),
			dispatchLine("k1", "main/agent0", ago(time.Minute), 2),
		)
		lock, err := proc.TryLock(filepath.Join(runDir, "lock"))
		if err != nil {
			t.Fatal(err)
		}
		defer lock.Close()
		stdout, _, code := e.run("status", "run0004")
		if code != 0 {
			t.Fatalf("status exit %d", code)
		}
		if !strings.Contains(stdout, "open attempt 2") {
			t.Errorf("stdout %q, want the open attempt 2 headline", stdout)
		}
		if !strings.Contains(stdout, "stalled:") {
			t.Errorf("stdout %q, want a stall line (the key's failed settle was 30m ago)", stdout)
		}
	})

	t.Run("a superseded open attempt is listed as a diagnostic", func(t *testing.T) {
		e := newCLIEnv(t, herdertest.Scenario{})
		runDir := filepath.Join(e.stateDir, "runs", "run0005")
		writeJournalLines(t, runDir,
			dispatchLine("k1", "main/agent0", ago(31*time.Minute), 1),
			settleLine("k1", "main/agent0", ago(30*time.Minute), 1, "failed"),
			dispatchLine("k1", "main/agent0", ago(25*time.Minute), 2),
			dispatchLine("k2", "main/agent0", ago(20*time.Minute), 1),
			settleLine("k2", "main/agent0", ago(10*time.Minute), 1, "ok"),
		)
		stdout, _, code := e.run("status", "run0005")
		if code != 0 {
			t.Fatalf("status exit %d", code)
		}
		if !strings.Contains(stdout, "main/agent0: ok (attempt 1") {
			t.Errorf("stdout %q, want the latest-settled headline", stdout)
		}
		if !strings.Contains(stdout, "open attempt 2 (request ID drover:run0005:k1:2, superseded by attempt 1)") {
			t.Errorf("stdout %q, want the superseded open attempt diagnostic", stdout)
		}
	})

	t.Run("an open attempt headlines over another key's older settle", func(t *testing.T) {
		e := newCLIEnv(t, herdertest.Scenario{})
		runDir := filepath.Join(e.stateDir, "runs", "run0006")
		writeJournalLines(t, runDir,
			dispatchLine("k1", "main/agent0", ago(31*time.Minute), 1),
			settleLine("k1", "main/agent0", ago(30*time.Minute), 1, "failed"),
			dispatchLine("k2", "main/agent0", ago(20*time.Minute), 1),
			settleLine("k2", "main/agent0", ago(10*time.Minute), 1, "ok"),
			dispatchLine("k1", "main/agent0", ago(5*time.Minute), 2),
		)
		stdout, _, code := e.run("status", "run0006")
		if code != 0 {
			t.Fatalf("status exit %d", code)
		}
		// The open attempt dispatched 5m ago is the latest activity; its
		// key's 30m-old settle must not demote it below k2's 10m-old settle.
		// The headline format carries "dispatched"; a diagnostic would not.
		if !strings.Contains(stdout, "main/agent0: open attempt 2 (dispatched") {
			t.Errorf("stdout %q, want the open attempt 2 headline", stdout)
		}
	})
}

// TestResolveHerderErrDot: a relative PATH entry (Go's ErrDot) is refused.
func TestResolveHerderErrDot(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "herder"), []byte("#!/bin/sh\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Chdir(dir)
	t.Setenv("PATH", ".")
	if _, err := resolveHerder(); !errors.Is(err, exec.ErrDot) {
		t.Fatalf("error %v, want exec.ErrDot", err)
	}
}
