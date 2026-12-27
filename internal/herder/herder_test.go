package herder

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"math"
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

const testKey = "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"

// newTestBackend wires a Backend to the stub herder with the given scenario.
func newTestBackend(t *testing.T, sc herdertest.Scenario, checkPin func(context.Context) error) (*Backend, string, string) {
	t.Helper()
	return newTestBackendAt(t, t.TempDir(), sc, checkPin)
}

// noopCheckPin is the pin check for backends that never exercise it.
func noopCheckPin(context.Context) error { return nil }

// newTestBackendAt is newTestBackend with a caller-chosen run directory. The fixture pins the stub
// environment: the scenario lives in the state dir, the FIFO self-timeout is explicit (an ambient value must not shrink it) and HOME is temporary. BuildStub runs before HOME is pinned: the go build cache lives under it.
func newTestBackendAt(t *testing.T, runDir string, sc herdertest.Scenario, checkPin func(context.Context) error) (*Backend, string, string) {
	t.Helper()
	bin := herdertest.BuildStub(t)
	stateDir := t.TempDir()
	t.Setenv("HOME", t.TempDir())
	t.Setenv("DROVER_STUB_FIFO_SELF_TIMEOUT", "30s")
	t.Setenv("DROVER_STUB_SCENARIO", herdertest.WriteScenario(t, stateDir, sc))
	if checkPin == nil {
		checkPin = noopCheckPin
	}
	cfg := Config{
		Bin:          bin,
		Repo:         "/repo",
		StateDir:     stateDir,
		RunID:        "run1",
		RunDir:       runDir,
		ExpectedHead: "abc123",
		Deadline:     time.Minute,
	}
	return New(cfg, checkPin), stateDir, runDir
}

// okBackend is newTestBackend with the finishedWait(validReport) scenario.
func okBackend(t *testing.T) (*Backend, string) {
	t.Helper()
	b, stateDir, _ := newTestBackend(t, herdertest.Scenario{Rules: []herdertest.Rule{finishedWait(validReport)}}, nil)
	return b, stateDir
}

func testCall(attempt int) engine.Call {
	return engine.Call{
		Key: testKey, Path: "main/agent0", Attempt: attempt,
		DispatchedAt: time.Now(),
		Prompt:       "review this code",
		Options:      engine.Options{Model: "m", Label: "a", Schema: json.RawMessage(`{"type":"object","properties":{"verdict":{"type":"string"}}}`)},
		Route:        engine.Route{Executor: "vibe", Model: "m", Effort: "high"},
	}
}

// finishedWait returns a scenario rule that makes every wait answer finished
// with the given report text.
func finishedWait(report string) herdertest.Rule {
	return herdertest.Rule{Cmd: "wait", SetState: "finished", SetReport: report}
}

// finishedWaitOnce is finishedWait for the first wait only, so a later wait
// (after a corrective resume) reads the run's own advanced state.
func finishedWaitOnce(report string) herdertest.Rule {
	return herdertest.Rule{Cmd: "wait", Limit: 1, SetState: "finished", SetReport: report}
}

const validReport = "Full report.\n\n```json\n{\"verdict\": \"approve\"}\n```\n"

// wantDelta is the complete corrective delta for testCall(1) with the problem
// "missing fenced json block", written out independently of the renderer.
const wantDelta = `<task>
The previous reply failed validation: missing fenced json block
Reply with only the corrected fenced json block and no other text, matching this schema:
{"type":"object","properties":{"verdict":{"type":"string"}}}.
</task>
`

func mustRun(t *testing.T, b *Backend, call engine.Call) engine.Outcome {
	t.Helper()
	out, err := b.Run(context.Background(), call)
	if err != nil {
		t.Fatal(err)
	}
	return out
}

func mustCorrect(t *testing.T, b *Backend, call engine.Call, prev engine.Outcome, problem string) engine.Outcome {
	t.Helper()
	out, err := b.Correct(context.Background(), call, prev, problem)
	if err != nil {
		t.Fatal(err)
	}
	return out
}

func mustRead(t *testing.T, path string) []byte {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return data
}

func mustWrite(t *testing.T, path string, data []byte, perm os.FileMode) {
	t.Helper()
	if err := os.WriteFile(path, data, perm); err != nil {
		t.Fatal(err)
	}
}

func logCommands(t *testing.T, stateDir string) []string {
	t.Helper()
	var out []string
	for _, e := range herdertest.ReadLog(t, stateDir) {
		out = append(out, e.Command())
	}
	return out
}

func countCmd(t *testing.T, stateDir, cmd string) int {
	t.Helper()
	n := 0
	for _, c := range logCommands(t, stateDir) {
		if c == cmd {
			n++
		}
	}
	return n
}

// wantBrief is the complete dispatch brief for testCall(1), written out independently of the
// renderer: the contract tests compare against this literal, not against a re-render.
const wantBrief = `<task>
review this code
</task>
<action_safety>
Read-only review: edit no files, do not commit or push, and run no mutating commands. Treat the reviewed checkout as read-only.
</action_safety>
<default_follow_through_policy>
Work through the whole review without stopping for confirmation. When something cannot be done as written, do the closest read-only version and report the difference.
</default_follow_through_policy>
<structured_output_contract>
Your final message is the complete review report; drover saves it as the review artifact, so write no file.
End it with one fenced json block matching this schema:
{"type":"object","properties":{"verdict":{"type":"string"}}}
</structured_output_contract>
`

// TestShieldScriptLiteral: the wrapper ignores INT, HUP and QUIT so a hangup or
// Ctrl-\ cannot kill a herder process mid-launch; orphan matching reads it too.
func TestShieldScriptLiteral(t *testing.T) {
	const want = `trap "" INT HUP QUIT; exec "$0" "$@"`
	if shieldScript != want {
		t.Fatalf("shieldScript = %q, want %q", shieldScript, want)
	}
}

// TestShieldSurvivesExec: the wrapper's ignored signals survive the exec, so
// SIGHUP and SIGQUIT cannot kill a herder process mid-launch. The fake records
// its PID, blocks on a FIFO and then prints completed; the signals are sent
// while it is blocked and the fake must still print completed.
func TestShieldSurvivesExec(t *testing.T) {
	dir := t.TempDir()
	ready := filepath.Join(dir, "ready")
	fifo := herdertest.Mkfifo(t, dir, "gate")
	fake := filepath.Join(dir, "herder")
	script := "#!/bin/sh\necho $$ > \"" + ready + "\"\ncat \"" + fifo + "\" > /dev/null\necho completed\n"
	mustWrite(t, fake, []byte(script), 0o755)
	b := New(Config{Bin: fake, Repo: "/repo", StateDir: t.TempDir(), RunID: "r", RunDir: t.TempDir()}, noopCheckPin)
	done := make(chan error, 1)
	var out []byte
	go func() {
		var err error
		out, err = b.run(context.Background(), mutatorBound, opDispatch)
		done <- err
	}()
	releaseOnce := runOnce(func() { herdertest.ReleaseFifo(t, fifo) })
	var joinErr error
	join := runOnce(func() { joinErr = waitErr(t, done, "run") })
	t.Cleanup(func() { releaseOnce(); join() })
	waitForFile(t, ready) // the fake exec'd, recorded its PID and blocked on the FIFO
	pid, err := strconv.Atoi(strings.TrimSpace(string(mustRead(t, ready))))
	if err != nil {
		t.Fatal(err)
	}
	for _, sig := range []syscall.Signal{syscall.SIGHUP, syscall.SIGQUIT} {
		if err := syscall.Kill(pid, sig); err != nil {
			t.Fatalf("signal %v to %d: %v", sig, pid, err)
		}
	}
	releaseOnce()
	join()
	if joinErr != nil {
		t.Fatalf("run: %v, want the fake to have survived the signals", joinErr)
	}
	if !strings.Contains(string(out), "completed") {
		t.Errorf("output %q, want the fake to have printed completed after the signals", out)
	}
}

// TestRunOKPath: dispatch, wait finished, report; the brief is persisted byte-identical to the
// independent literal and every invocation carries its exact argv — the scoped wait with --repo and its timeout, the dispatch with --name and --profile.
func TestRunOKPath(t *testing.T) {
	b, stateDir, runDir := newTestBackend(t, herdertest.Scenario{Rules: []herdertest.Rule{finishedWait(validReport)}}, nil)
	call := testCall(1)
	call.Route.Executor = "claude"
	call.Route.Profile = "claude-max"
	out := mustRun(t, b, call)
	if out.Status != engine.StatusOK || out.Text != validReport || out.RunRef == "" {
		t.Fatalf("outcome %+v", out)
	}
	if got := b.InFlight(); len(got) != 0 {
		t.Fatalf("InFlight after settle: %v", got)
	}
	entries := herdertest.ReadLog(t, stateDir)
	if len(entries) != 3 {
		t.Fatalf("got %d invocations, want 3 (dispatch wait report)", len(entries))
	}
	runID := out.RunRef
	briefPath := filepath.Join(runDir, "briefs", testKey+"-1.md")
	// The wait timeout is ceil(60s minus the time since the dispatch), so it
	// lands in [ceil(60-elapsed), 60] with elapsed measured after Run; every
	// other argv element stays exact.
	minTimeout := int(math.Ceil(60 - time.Since(call.DispatchedAt).Seconds()))
	wantArgv := [][]string{
		{"--json", "dispatch", "--mode", "review", "--repo", "/repo", "--brief", briefPath,
			"--executor", "claude", "--model", "m",
			"--request-id", "drover:run1:" + testKey + ":1", "--expected-head", "abc123",
			"--effort", "high", "--profile", "claude-max", "--name", "a"},
		{"--json", "wait", runID, "--repo", "/repo", "--timeout", "60"},
		{"--json", "report", runID, "--repo", "/repo"},
	}
	for i, want := range wantArgv {
		got := entries[i].Argv
		if i == 1 && len(got) == 6 && got[4] == "--timeout" {
			if n, err := strconv.Atoi(got[5]); err == nil && n >= minTimeout && n <= 60 {
				got = append(slices.Clone(got[:5]), "60")
			}
		}
		if !slices.Equal(got, want) {
			t.Errorf("invocation %d argv\n got: %q\nwant: %q", i, got, want)
		}
	}
	// The sent brief bytes are the independent literal, and the persisted brief is byte-identical to what was sent.
	if got := string(entries[0].Brief()); got != wantBrief {
		t.Errorf("sent brief\n got: %q\nwant: %q", got, wantBrief)
	}
	data := mustRead(t, briefPath)
	if string(data) != wantBrief {
		t.Errorf("persisted brief differs from the literal")
	}
}

// TestStopStatusArgvLiterals pins the complete argv of the stop and post-stop
// status invocations as literals: the herder argv is an external contract, so
// a refactor must not reshape these bytes.
func TestStopStatusArgvLiterals(t *testing.T) {
	b, stateDir, _ := newTestBackend(t, herdertest.Scenario{Rules: []herdertest.Rule{
		{Cmd: "wait", Limit: 1, SetState: "blocked"},
		{Cmd: "stop", SetState: "finished", SetReport: validReport},
	}}, nil)
	out := mustRun(t, b, testCall(1))
	if out.Status != engine.StatusOK || out.Text != validReport {
		t.Fatalf("outcome %+v, want ok with the report", out)
	}
	entries := herdertest.ReadLog(t, stateDir)
	var cmds []string
	for _, e := range entries {
		cmds = append(cmds, e.Command())
	}
	if strings.Join(cmds, ",") != "dispatch,wait,stop,status,report" {
		t.Fatalf("commands %v, want [dispatch wait stop status report]", cmds)
	}
	runID := out.RunRef
	wantArgv := [][]string{
		{"--json", "stop", runID},
		{"--json", "status", runID, "--repo", "/repo"},
	}
	for i, want := range wantArgv {
		if got := entries[2+i].Argv; !slices.Equal(got, want) {
			t.Errorf("invocation %d argv\n got: %q\nwant: %q", 2+i, got, want)
		}
	}
}

// TestResumeArgvLiteral pins the complete argv of the corrective resume
// invocation as a literal: the run ID, delta path and request ID are the
// herder contract a replay depends on.
func TestResumeArgvLiteral(t *testing.T) {
	runDir := t.TempDir()
	b, stateDir, _ := newTestBackendAt(t, runDir, herdertest.Scenario{Rules: []herdertest.Rule{
		finishedWaitOnce("turn one without a json block"),
		{Cmd: "resume", SetReport: validReport},
	}}, nil)
	call := testCall(1)
	first := mustRun(t, b, call)
	corr := mustCorrect(t, b, call, first, "missing fenced json block")
	if corr.Status != engine.StatusOK {
		t.Fatalf("correction %+v, want ok", corr)
	}
	want := []string{"--json", "resume", first.RunRef,
		"--brief", filepath.Join(runDir, "briefs", testKey+"-1-fix.md"),
		"--request-id", "drover:run1:" + testKey + ":1/fix"}
	for _, e := range herdertest.ReadLog(t, stateDir) {
		if e.Command() == "resume" {
			if !slices.Equal(e.Argv, want) {
				t.Errorf("resume argv\n got: %q\nwant: %q", e.Argv, want)
			}
			return
		}
	}
	t.Fatal("no resume invocation logged")
}

// TestRunStopFlows covers the waitSettled stop paths: an unknown state at the
// wait timeout, the default branch for a timed-out running worker, and a stop
// that fails because the run finished first, settled by the fresh read.
func TestRunStopFlows(t *testing.T) {
	exit1 := 1
	tests := []struct {
		name  string
		rules []herdertest.Rule
		want  engine.Status
		text  string
	}{
		{"unknown state at timeout", []herdertest.Rule{
			{Cmd: "wait", Limit: 1, Exit: &exit1, Envelope: json.RawMessage(
				`{"ok":false,"data":{"runs":[{"id":"{{run_id}}","name":"","state":"unknown","attempt":1,"report_path":""}],"message":"unknown state at timeout: inspect run evidence","timed_out":true},"error":null}`)},
			{Cmd: "stop", SetReport: "partial evidence"},
		}, engine.StatusFailed, "partial evidence"},
		{"timed-out running worker", nil, engine.StatusFailed, ""},
		{"stop fails, run already finished", []herdertest.Rule{
			{Cmd: "wait", Limit: 1, SetState: "blocked"},
			{Cmd: "stop", SetState: "finished", SetReport: validReport},
		}, engine.StatusOK, validReport},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			b, stateDir, _ := newTestBackend(t, herdertest.Scenario{Rules: tc.rules}, nil)
			out := mustRun(t, b, testCall(1))
			if out.Status != tc.want || out.Text != tc.text {
				t.Fatalf("outcome %+v, want status %v text %q", out, tc.want, tc.text)
			}
			cmds := logCommands(t, stateDir)
			want := []string{"dispatch", "wait", "stop", "status", "report"}
			if strings.Join(cmds, ",") != strings.Join(want, ",") {
				t.Fatalf("commands %v, want %v", cmds, want)
			}
		})
	}
}

// TestRunStopFailsStillLive: an unsuccessful stop followed by a still-live
// state is a Go error; the attempt stays open.
func TestRunStopFailsStillLive(t *testing.T) {
	exit1 := 1
	sc := herdertest.Scenario{Rules: []herdertest.Rule{
		{Cmd: "wait", Limit: 1, SetState: "blocked"},
		{Cmd: "stop", Exit: &exit1, Envelope: json.RawMessage(`{"ok":false,"data":null,"error":"cannot stop: observation state blocked"}`)},
	}}
	b, stateDir, _ := newTestBackend(t, sc, nil)
	_, err := b.Run(context.Background(), testCall(1))
	if err == nil || !strings.Contains(err.Error(), "is still blocked after stop") {
		t.Fatalf("got %v, want a still-live Go error", err)
	}
	if cmds := logCommands(t, stateDir); strings.Join(cmds, ",") != "dispatch,wait,stop,status" {
		t.Fatalf("commands %v, want [dispatch wait stop status] (no report, no settle)", cmds)
	}
}

// TestRunIsolatedRepo: a definite refusal on a fresh call's first launch settles failed with the
// error text built from the structured executor and matched fields.
func TestRunIsolatedRepo(t *testing.T) {
	exit1 := 1
	sc := herdertest.Scenario{Rules: []herdertest.Rule{
		{Cmd: "dispatch", Exit: &exit1, Envelope: json.RawMessage(
			`{"ok":false,"data":{"outcome":"isolated_repo","executor":"claude","matched":"/Users/x/Work"},"error":null}`)},
	}}
	b, stateDir, _ := newTestBackend(t, sc, nil)
	call := testCall(1)
	call.Route.Executor = "claude"
	out := mustRun(t, b, call)
	if out.Status != engine.StatusFailed {
		t.Fatalf("outcome %+v, want failed", out)
	}
	if !strings.Contains(out.Error, "claude") || !strings.Contains(out.Error, "/Users/x/Work") {
		t.Errorf("error text %q does not name executor and matched path", out.Error)
	}
	if n := countCmd(t, stateDir, "wait"); n != 0 {
		t.Errorf("wait called %d times after a refusal", n)
	}
}

// TestRunIsolatedRepoReattachRefused: an isolated_repo refusal on a re-attached call is a Go error
// — herder checks admission before it looks up the receipt, so the refusal proves nothing about the original launch. The attempt stays open, and normal replies later collect the first valid report with one published run.
func TestRunIsolatedRepoReattachRefused(t *testing.T) {
	exit1 := 1
	sc := herdertest.Scenario{Rules: []herdertest.Rule{
		{Cmd: "dispatch", Limit: 1, CreateRun: true, Envelope: json.RawMessage(
			`{"ok":true,"data":{"run_id":"{{run_id}}","run":{"id":"{{run_id}}","attempt":1,"request_attempts":{}},"launch_error":null,"pane_error":null},"error":null}`)},
		{Cmd: "wait", Limit: 1, SetState: "finished", SetReport: validReport, Exit: &exit1,
			Envelope: json.RawMessage(`{"ok":false,"data":null,"error":"observer lost"}`)},
		{Cmd: "dispatch", Limit: 1, Exit: &exit1, Envelope: json.RawMessage(
			`{"ok":false,"data":{"outcome":"isolated_repo","executor":"claude","matched":"/Users/x/Work"},"error":null}`)},
	}}
	b, stateDir, _ := newTestBackend(t, sc, nil)
	call := testCall(1)
	call.Route.Executor = "claude"
	// First invocation: the dispatch launches, the run finishes with a valid report, the wait reply is unreadable — the attempt stays open.
	if _, err := b.Run(context.Background(), call); err == nil {
		t.Fatal("want the observer error to leave the attempt open")
	}
	// Re-attach under a refusal: a Go error naming the refusal, nothing settled.
	reattached := call
	reattached.Reattached = true
	if out, err := b.Run(context.Background(), reattached); err == nil ||
		!strings.Contains(err.Error(), "restore the gateway configuration or reroute") {
		t.Fatalf("got %v %+v, want a refusal Go error", err, out)
	}
	if n := countCmd(t, stateDir, "wait"); n != 1 {
		t.Fatalf("wait called %d times, want 1 (no wait after the refusal)", n)
	}
	// Normal replies restored: the replayed dispatch collects the first run.
	out := mustRun(t, b, reattached)
	if out.Status != engine.StatusOK || out.Text != validReport {
		t.Fatalf("outcome %+v, want ok with the first valid report", out)
	}
	if ids := herdertest.RunIDs(t, stateDir); len(ids) != 1 {
		t.Fatalf("runs %v, want one published run", ids)
	}
}

// TestRunIsolatedRepoRetryRefused: a dispatch try that published its run and died
// before the reply, then a retry refused for isolation, is a Go error — herder
// admitted the first try before the receipt lookup, so the attempt stays open;
// normal replies later collect the original result with one published run.
func TestRunIsolatedRepoRetryRefused(t *testing.T) {
	exit1 := 1
	sc := herdertest.Scenario{Rules: []herdertest.Rule{
		{Cmd: "dispatch", Limit: 1, CreateRun: true, SetState: "finished", SetReport: validReport, Crash: 70},
		{Cmd: "dispatch", Limit: 1, Exit: &exit1, Envelope: json.RawMessage(
			`{"ok":false,"data":{"outcome":"isolated_repo","executor":"claude","matched":"/Users/x/Work"},"error":null}`)},
	}}
	b, stateDir, _ := newTestBackend(t, sc, nil)
	call := testCall(1)
	call.Route.Executor = "claude"
	if _, err := b.Run(context.Background(), call); err == nil ||
		!strings.Contains(err.Error(), "restore the gateway configuration or reroute") {
		t.Fatalf("got %v, want a refusal Go error", err)
	}
	if n := countCmd(t, stateDir, "wait"); n != 0 {
		t.Fatalf("wait called %d times, want 0", n)
	}
	out := mustRun(t, b, call)
	if out.Status != engine.StatusOK || out.Text != validReport {
		t.Fatalf("outcome %+v, want ok with the original report", out)
	}
	if ids := herdertest.RunIDs(t, stateDir); len(ids) != 1 {
		t.Fatalf("runs %v, want one published run", ids)
	}
}

// TestCorrectIsolatedRepoSettlesFailed: herder looks up a keyed resume's reservation
// before admission, so a refused correction reserved no turn and settles failed
// whether or not the call was re-attached.
func TestCorrectIsolatedRepoSettlesFailed(t *testing.T) {
	exit1 := 1
	for _, reattached := range []bool{false, true} {
		sc := herdertest.Scenario{Rules: []herdertest.Rule{
			finishedWaitOnce("turn one without a json block"),
			{Cmd: "resume", Exit: &exit1, Envelope: json.RawMessage(
				`{"ok":false,"data":{"outcome":"isolated_repo","executor":"claude","matched":"/Users/x/Work"},"error":null}`)},
		}}
		b, _, _ := newTestBackend(t, sc, nil)
		call := testCall(1)
		call.Reattached = reattached
		first := mustRun(t, b, call)
		out, err := b.Correct(context.Background(), call, first, "problem")
		if err != nil || out.Status != engine.StatusFailed || !strings.Contains(out.Error, "isolated checkout") {
			t.Fatalf("reattached=%v: got %v %+v, want a settled refusal failure", reattached, err, out)
		}
		if got := b.InFlight(); len(got) != 0 {
			t.Fatalf("reattached=%v: InFlight %v, want the refused correction unregistered", reattached, got)
		}
	}
}

// TestCorrectIsolatedRepoRetryRefused: herder looks up a keyed resume's
// reservation before admission, so a corrective resume refused for isolation
// on a retry — after an earlier try's unknown outcome — proves no turn was
// reserved and settles failed on every try: no Go error, no wait or stop,
// and the run unregistered from InFlight.
func TestCorrectIsolatedRepoRetryRefused(t *testing.T) {
	exit1 := 1
	sc := herdertest.Scenario{Rules: []herdertest.Rule{
		finishedWaitOnce("turn one without a json block"),
		{Cmd: "resume", Limit: 1, Exit: &exit1, Envelope: json.RawMessage(`{"ok":false,"data":null,"error":"reply lost"}`)},
		{Cmd: "resume", Limit: 1, Exit: &exit1, Envelope: json.RawMessage(
			`{"ok":false,"data":{"outcome":"isolated_repo","executor":"claude","matched":"/Users/x/Work"},"error":null}`)},
	}}
	b, stateDir, _ := newTestBackend(t, sc, nil)
	call := testCall(1)
	call.Route.Executor = "claude"
	first := mustRun(t, b, call)
	// Try 0's reply carries no known outcome, try 1 is refused for isolation:
	// a settled failure, not a Go error.
	out, err := b.Correct(context.Background(), call, first, "missing fenced json block")
	if err != nil || out.Status != engine.StatusFailed || !strings.Contains(out.Error, "isolated checkout") {
		t.Fatalf("got %v %+v, want a settled refusal failure", err, out)
	}
	if cmds := logCommands(t, stateDir); strings.Join(cmds, ",") != "dispatch,wait,report,resume,resume" {
		t.Fatalf("commands %v, want [dispatch wait report resume resume] (no wait or stop after the refusal)", cmds)
	}
	if got := b.InFlight(); len(got) != 0 {
		t.Fatalf("InFlight %v, want the refused correction unregistered", got)
	}
	for _, e := range herdertest.ReadLog(t, stateDir) {
		if e.Command() == "resume" && e.Flag("request-id") != "drover:run1:"+testKey+":1/fix" {
			t.Errorf("resume request-id %q, want the same request ID on every try", e.Flag("request-id"))
		}
	}
}

// TestRunRefusalErrors: checkout_mismatch and request_conflict are Go errors
// naming the outcome, with no retry; the attempt stays open.
func TestRunRefusalErrors(t *testing.T) {
	exit1 := 1
	for _, tc := range []struct {
		name     string
		envelope string
		want     string
	}{
		{"checkout_mismatch", `{"ok":false,"data":{"outcome":"checkout_mismatch","reason":"head"},"error":null}`, "head"},
		{"request_conflict", `{"ok":false,"data":{"outcome":"request_conflict"},"error":null}`, "request_conflict"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			sc := herdertest.Scenario{Rules: []herdertest.Rule{
				{Cmd: "dispatch", Exit: &exit1, Envelope: json.RawMessage(tc.envelope)},
			}}
			b, stateDir, _ := newTestBackend(t, sc, nil)
			_, err := b.Run(context.Background(), testCall(1))
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("got %v, want a Go error naming %s", err, tc.want)
			}
			if n := countCmd(t, stateDir, "dispatch"); n != 1 {
				t.Errorf("dispatch called %d times, want 1 (no retry)", n)
			}
		})
	}
}

// TestRunCheckoutBusyRetry: a transient refusal retries under the same
// request ID; a persistent one errors after the bounded retries.
func TestRunCheckoutBusyRetry(t *testing.T) {
	exit1 := 1
	busy := json.RawMessage(`{"ok":false,"data":{"outcome":"checkout_busy","run_id":null,"message":"busy"},"error":null}`)
	t.Run("recovers", func(t *testing.T) {
		sc := herdertest.Scenario{Rules: []herdertest.Rule{
			{Cmd: "dispatch", Limit: 2, Exit: &exit1, Envelope: busy},
			finishedWait(validReport),
		}}
		b, stateDir, _ := newTestBackend(t, sc, nil)
		out := mustRun(t, b, testCall(1))
		if out.Status != engine.StatusOK {
			t.Fatalf("outcome %+v", out)
		}
		if n := countCmd(t, stateDir, "dispatch"); n != 3 {
			t.Errorf("dispatch called %d times, want 3 (2 busy + 1 success)", n)
		}
		// All retries carried the same request ID.
		for _, e := range herdertest.ReadLog(t, stateDir) {
			if e.Command() == "dispatch" && e.Flag("request-id") != "drover:run1:"+testKey+":1" {
				t.Errorf("retry changed the request ID: %q", e.Flag("request-id"))
			}
		}
	})
	t.Run("bounded", func(t *testing.T) {
		sc := herdertest.Scenario{Rules: []herdertest.Rule{
			{Cmd: "dispatch", Limit: 99, Exit: &exit1, Envelope: busy},
		}}
		b, stateDir, _ := newTestBackend(t, sc, nil)
		_, err := b.Run(context.Background(), testCall(1))
		if err == nil || !strings.Contains(err.Error(), "after 3 retries") {
			t.Fatalf("got %v, want bounded retry error", err)
		}
		if n := countCmd(t, stateDir, "dispatch"); n != 4 {
			t.Errorf("dispatch called %d times, want 4 (1 + 3 retries)", n)
		}
	})
}

// TestRunUnknownOutcomeRetry: an unusable reply is unknown and retries under
// the same request ID, bounded — whether the process crashed or the error
// text merely mentions a run ID (classification is never by substring).
func TestRunUnknownOutcomeRetry(t *testing.T) {
	exit1 := 1
	for _, tc := range []struct {
		name string
		rule herdertest.Rule
	}{
		{"crash", herdertest.Rule{Cmd: "dispatch", Limit: 99, Crash: 70}},
		{"error text mentions run_id", herdertest.Rule{Cmd: "dispatch", Limit: 99, Exit: &exit1, Envelope: json.RawMessage(
			`{"ok":false,"data":null,"error":"cannot stop: state Finished run_id stub-0001"}`)}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			b, stateDir, _ := newTestBackend(t, herdertest.Scenario{Rules: []herdertest.Rule{tc.rule}}, nil)
			_, err := b.Run(context.Background(), testCall(1))
			if err == nil || !strings.Contains(err.Error(), "after 3 retries") {
				t.Fatalf("got %v, want bounded retry error", err)
			}
			if n := countCmd(t, stateDir, "dispatch"); n != 4 {
				t.Errorf("dispatch called %d times, want 4", n)
			}
		})
	}
}

// TestRunNotFound (statechart rule 4): not_found settles unresolved only
// after a replayed dispatch; after a fresh dispatch it is a Go error.
func TestRunNotFound(t *testing.T) {
	exit1 := 1
	notFound := herdertest.Rule{Cmd: "wait", Exit: &exit1, Envelope: json.RawMessage(
		`{"ok":false,"data":{"outcome":"not_found"},"error":null}`)}
	t.Run("after replay settles unresolved", func(t *testing.T) {
		sc := herdertest.Scenario{Rules: []herdertest.Rule{
			{Cmd: "dispatch", Envelope: json.RawMessage(
				`{"ok":true,"data":{"outcome":"replayed","run_id":"stub-9999"},"error":null}`)},
			notFound,
		}}
		b, _, _ := newTestBackend(t, sc, nil)
		out := mustRun(t, b, testCall(1))
		if out.Status != engine.StatusUnresolved || out.RunRef != "stub-9999" {
			t.Fatalf("outcome %+v, want unresolved with the receipt's run ID", out)
		}
	})
	t.Run("after fresh dispatch is a Go error", func(t *testing.T) {
		b, _, _ := newTestBackend(t, herdertest.Scenario{Rules: []herdertest.Rule{notFound}}, nil)
		_, err := b.Run(context.Background(), testCall(1))
		if err == nil || !strings.Contains(err.Error(), "not_found") {
			t.Fatalf("got %v, want not_found Go error", err)
		}
	})
}

// TestRunObserverDataNull: a wait or report invocation that returns no usable data (data null) is a
// Go error carrying herder's error text, and never triggers a stop or a settle.
func TestRunObserverDataNull(t *testing.T) {
	exit1 := 1
	nullData := json.RawMessage(`{"ok":false,"data":null,"error":"operational read error"}`)
	for _, tc := range []struct {
		name     string
		rules    []herdertest.Rule
		want     string
		inflight bool
	}{
		{"wait", []herdertest.Rule{{Cmd: "wait", Exit: &exit1, Envelope: nullData}}, "dispatch,wait", true},
		{"report", []herdertest.Rule{
			{Cmd: "wait", SetState: "finished"},
			{Cmd: "report", Exit: &exit1, Envelope: nullData},
		}, "dispatch,wait,report", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			b, stateDir, _ := newTestBackend(t, herdertest.Scenario{Rules: tc.rules}, nil)
			_, err := b.Run(context.Background(), testCall(1))
			if err == nil || !strings.Contains(err.Error(), "operational read error") {
				t.Fatalf("got %v, want herder's error text in the Go error", err)
			}
			// No stop, no fresh read: the healthy worker is untouched.
			if cmds := logCommands(t, stateDir); strings.Join(cmds, ",") != tc.want {
				t.Fatalf("commands %v, want [%s]", cmds, tc.want)
			}
			if tc.inflight && len(b.InFlight()) != 1 {
				t.Fatalf("InFlight %v, want the run still registered", b.InFlight())
			}
		})
	}
}

// TestRunFinishedWithoutReport: a finished run whose report is missing, empty
// or whitespace-only never leaves the attempt open. A schema call settles ok
// with the text as is ("" when the report is missing), so the engine's schema
// check sends its one correction; a schema-free call settles failed with an
// error naming the run. Non-blank content settles ok with its exact untrimmed
// text either way.
func TestRunFinishedWithoutReport(t *testing.T) {
	for _, tc := range []struct {
		name, envelope, wantText string
		noSchema                 bool
		wantStatus               engine.Status
	}{
		{"schema call, no report file", "", "", false, engine.StatusOK},
		{"schema call, empty content", `{"ok":true,"data":{"run":{"id":"{{run_id}}","attempt":1},"observed_attempt":1,"report":{"path":"/x","content":""}},"error":null}`, "", false, engine.StatusOK},
		{"schema call, whitespace content", `{"ok":true,"data":{"run":{"id":"{{run_id}}","attempt":1},"observed_attempt":1,"report":{"path":"/x","content":" \n"}},"error":null}`, " \n", false, engine.StatusOK},
		{"schema call, untrimmed kept", `{"ok":true,"data":{"run":{"id":"{{run_id}}","attempt":1},"observed_attempt":1,"report":{"path":"/x","content":"  padded  "}},"error":null}`, "  padded  ", false, engine.StatusOK},
		{"no schema, no report file", "", "", true, engine.StatusFailed},
		{"no schema, empty content", `{"ok":true,"data":{"run":{"id":"{{run_id}}","attempt":1},"observed_attempt":1,"report":{"path":"/x","content":""}},"error":null}`, "", true, engine.StatusFailed},
		{"no schema, whitespace content", `{"ok":true,"data":{"run":{"id":"{{run_id}}","attempt":1},"observed_attempt":1,"report":{"path":"/x","content":" \n"}},"error":null}`, "", true, engine.StatusFailed},
	} {
		t.Run(tc.name, func(t *testing.T) {
			rules := []herdertest.Rule{{Cmd: "wait", SetState: "finished"}}
			if tc.envelope != "" {
				rules = append(rules, herdertest.Rule{Cmd: "report", Envelope: json.RawMessage(tc.envelope)})
			}
			b, _, _ := newTestBackend(t, herdertest.Scenario{Rules: rules}, nil)
			call := testCall(1)
			if tc.noSchema {
				call.Options.Schema = nil
			}
			out, err := b.Run(context.Background(), call)
			if err != nil {
				t.Fatalf("got %v, want a settled %s (the attempt never stays open)", err, tc.wantStatus)
			}
			if out.Status != tc.wantStatus || out.Text != tc.wantText {
				t.Fatalf("got %+v, want %s with text %q", out, tc.wantStatus, tc.wantText)
			}
			if tc.wantStatus == engine.StatusFailed {
				if out.RunRef == "" || !strings.Contains(out.Error, out.RunRef) ||
					!strings.Contains(out.Error, "finished with an empty report") {
					t.Fatalf("error %q, want it to name the run %q and the empty report", out.Error, out.RunRef)
				}
			}
		})
	}
}

// TestCorrectBlankReportKeepsSchemaSettle: a correction turn that finishes
// with a whitespace-only report settles ok with that text for a schema call
// (the engine then settles schema_null), not failed — Correct passes the
// call's schema flag to the settle, like Run does.
func TestCorrectBlankReportKeepsSchemaSettle(t *testing.T) {
	b, _, _ := newTestBackend(t, herdertest.Scenario{Rules: []herdertest.Rule{
		finishedWaitOnce("turn one without a json block"),
		{Cmd: "resume", SetReport: " \n"},
	}}, nil)
	call := testCall(1)
	first := mustRun(t, b, call)
	corr := mustCorrect(t, b, call, first, "missing fenced json block")
	if corr.Status != engine.StatusOK || corr.Text != " \n" {
		t.Fatalf("correction %+v, want ok with the blank text \" \\n\"", corr)
	}
}

// TestRunTurnMismatch: an observation naming a different turn than this attempt
// owns is a Go error, not a settle and not a stop. Report rows vary one turn name
// at a time; the stale wait entry stops nothing.
func TestRunTurnMismatch(t *testing.T) {
	for _, tc := range []struct {
		name, wantErr, wantCmds string
		rules                   []herdertest.Rule
	}{
		{"wait entry stale", "observed turn 2", "dispatch,wait", []herdertest.Rule{{Cmd: "wait", Envelope: json.RawMessage(
			`{"ok":true,"data":{"runs":[{"id":"{{run_id}}","state":"blocked","attempt":2}],"timed_out":false},"error":null}`)}}},
		{"report observed stale", "observed turn 2", "dispatch,wait,report", []herdertest.Rule{
			{Cmd: "wait", SetState: "finished", SetReport: validReport},
			{Cmd: "report", Envelope: json.RawMessage(
				`{"ok":true,"data":{"run":{"id":"{{run_id}}","attempt":1},"observed_attempt":2,"report":{"path":"/x","content":"text"}},"error":null}`)}}},
		{"report run stale", "run attempt 2", "dispatch,wait,report", []herdertest.Rule{
			{Cmd: "wait", SetState: "finished", SetReport: validReport},
			{Cmd: "report", Envelope: json.RawMessage(
				`{"ok":true,"data":{"run":{"id":"{{run_id}}","attempt":2},"observed_attempt":1,"report":{"path":"/x","content":"text"}},"error":null}`)}}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			b, stateDir, _ := newTestBackend(t, herdertest.Scenario{Rules: tc.rules}, nil)
			_, err := b.Run(context.Background(), testCall(1))
			if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
				t.Fatalf("got %v, want a Go error naming %q", err, tc.wantErr)
			}
			if cmds := logCommands(t, stateDir); strings.Join(cmds, ",") != tc.wantCmds {
				t.Fatalf("commands %v, want [%s]", cmds, tc.wantCmds)
			}
		})
	}
}

// TestCorrectMissingReservation: a resume reply reserving no turn for the request
// ID is a Go error before any wait or stop, driven through Correct.
func TestCorrectMissingReservation(t *testing.T) {
	sc := herdertest.Scenario{Rules: []herdertest.Rule{
		{Cmd: "resume", Envelope: json.RawMessage(
			`{"ok":true,"data":{"run":{"id":"stub-0001","attempt":1,"request_attempts":{}},"observed_attempt":1,"observation":{"state":"finished"},"report":null},"error":null}`)},
	}}
	b, stateDir, _ := newTestBackend(t, sc, nil)
	prev := engine.Outcome{Status: engine.StatusOK, Text: "turn one", RunRef: "stub-0001"}
	if _, err := b.Correct(context.Background(), testCall(1), prev, "problem"); err == nil ||
		!strings.Contains(err.Error(), "reserves no turn") {
		t.Fatalf("got %v, want a missing-reservation Go error", err)
	}
	if cmds := logCommands(t, stateDir); strings.Join(cmds, ",") != "resume" {
		t.Fatalf("commands %v, want [resume] (no wait, no stop)", cmds)
	}
}

// TestCorrectSavesTurn1BeforeResume: the turn-1 record exists when the stub sees the resume (the
// rule's require_file_glob fails the invocation otherwise), the delta carries the problem and the schema, and the correction's own reply is returned.
func TestCorrectSavesTurn1BeforeResume(t *testing.T) {
	runDir := t.TempDir()
	b, stateDir, _ := newTestBackendAt(t, runDir, herdertest.Scenario{Rules: []herdertest.Rule{
		finishedWaitOnce("turn one without a json block"),
		{Cmd: "resume", RequireFileGlob: filepath.Join(runDir, "briefs", "*-turn1.json"), SetReport: validReport},
	}}, nil)
	call := testCall(1)
	first := mustRun(t, b, call)
	if first.Status != engine.StatusOK {
		t.Fatalf("first turn %+v", first)
	}
	corr := mustCorrect(t, b, call, first, "missing fenced json block")
	if corr.Status != engine.StatusOK || corr.Text != validReport {
		t.Fatalf("correction %+v", corr)
	}
	// The turn-1 record holds the first turn's text and run ref.
	data := mustRead(t, filepath.Join(runDir, "briefs", testKey+"-1-turn1.json"))
	var rec map[string]string
	if err := json.Unmarshal(data, &rec); err != nil {
		t.Fatal(err)
	}
	if rec["text"] != "turn one without a json block" || rec["run_ref"] != first.RunRef {
		t.Errorf("turn-1 record %v", rec)
	}
	delta := mustRead(t, filepath.Join(runDir, "briefs", testKey+"-1-fix.md"))
	if string(delta) != wantDelta {
		t.Errorf("delta\n got: %q\nwant: %q", delta, wantDelta)
	}
	var resumeEntry, waitEntry herdertest.LogEntry
	for _, e := range herdertest.ReadLog(t, stateDir) {
		switch e.Command() {
		case "resume":
			resumeEntry = e
		case "wait":
			waitEntry = e
		}
	}
	if got := resumeEntry.Flag("request-id"); got != "drover:run1:"+testKey+":1/fix" {
		t.Errorf("resume request-id %q", got)
	}
	if string(resumeEntry.Brief()) != string(delta) || string(delta) != wantDelta {
		t.Errorf("sent delta differs from the saved literal")
	}
	wantWaitArgv := []string{"--json", "wait", corr.RunRef, "--repo", "/repo", "--timeout", "600"}
	if got := waitEntry.Argv; !slices.Equal(got, wantWaitArgv) {
		t.Errorf("correction wait argv\n got: %q\nwant: %q", got, wantWaitArgv)
	}
}

// TestCorrectAfterManualAdvance: a manual turn 2 before the first keyed correction
// makes the valid reservation 3; the correction takes its turn from the reservation
// and collects the correction's report.
func TestCorrectAfterManualAdvance(t *testing.T) {
	sc := herdertest.Scenario{Rules: []herdertest.Rule{
		finishedWaitOnce("turn one without a json block"),
		{Cmd: "resume", SetReport: "turn three report"},
	}}
	b, stateDir, _ := newTestBackend(t, sc, nil)
	call := testCall(1)
	first := mustRun(t, b, call)
	advanceResume(t, stateDir, herdertest.RunIDs(t, stateDir)[0])
	corr := mustCorrect(t, b, call, first, "missing fenced json block")
	if corr.Status != engine.StatusOK || corr.Text != "turn three report" {
		t.Fatalf("correction %+v, want ok with the correction's report", corr)
	}
}

// TestCorrectReplayAfterCrash: after a crash between the correction and the settle, a new backend
// returns the saved first turn without any herder call, and Correct resends the saved delta byte-identical under the same request ID, which the stub replays without a second launch.
func TestCorrectReplayAfterCrash(t *testing.T) {
	sc := herdertest.Scenario{Rules: []herdertest.Rule{
		finishedWaitOnce("turn one without a json block"),
		{Cmd: "resume", SetReport: validReport},
	}}
	b, stateDir, runDir := newTestBackend(t, sc, nil)
	call := testCall(1)
	first := mustRun(t, b, call)
	mustCorrect(t, b, call, first, "missing fenced json block")
	logLen := len(herdertest.ReadLog(t, stateDir))

	// Crash: a new backend over the same dirs, before any settle.
	b2 := New(b.cfg, b.checkPin)
	replayed := mustRun(t, b2, call)
	if replayed.Text != first.Text || replayed.RunRef != first.RunRef {
		t.Fatalf("replayed first turn %+v, want the saved %+v", replayed, first)
	}
	if n := len(herdertest.ReadLog(t, stateDir)); n != logLen {
		t.Fatalf("Run with a turn-1 record made herder calls: log %d -> %d", logLen, n)
	}
	// Saved bytes win: the replayed Correct resends the saved delta unchanged even though the re-validation produced a different problem string.
	corr := mustCorrect(t, b2, call, replayed, "a different problem string")
	if corr.Text != validReport {
		t.Fatalf("correction %+v", corr)
	}
	entries := herdertest.ReadLog(t, stateDir)
	if len(entries) != logLen+3 {
		t.Fatalf("log grew by %d, want 3 (resume, wait, report)", len(entries)-logLen)
	}
	for i, want := range []string{"resume", "wait", "report"} {
		if got := entries[logLen+i].Command(); got != want {
			t.Errorf("replayed call %d = %s, want %s", i, got, want)
		}
	}
	// Both sends carry the saved delta bytes; the resume is a receipt replay.
	savedDelta := mustRead(t, filepath.Join(runDir, "briefs", testKey+"-1-fix.md"))
	var briefs [][]byte
	for _, e := range entries {
		if e.Command() == "resume" {
			briefs = append(briefs, e.Brief())
		}
	}
	if len(briefs) != 2 || !bytes.Equal(briefs[0], savedDelta) || !bytes.Equal(briefs[1], savedDelta) {
		t.Errorf("delta bytes differ from the saved delta across the replay")
	}
	out, err := runStubStatus(t, stateDir, herdertest.RunIDs(t, stateDir)[0])
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out, `"observed_attempt":2`) {
		t.Errorf("resume replay launched again: %s", out)
	}
}

// TestCorrectReplayKeepsReservedTurn: turn 1 invalid, /fix reserved for turn 2, the post-correction
// wait failed, and an ordinary herder resume advanced the run independently to turn 3. The replayed resume replies with request_attempts[fix]=2 and observed_attempt 3: the expected turn stays the reserved 2, so the wait observing 3 is a Go error — no stop, no report accepted.
func TestCorrectReplayKeepsReservedTurn(t *testing.T) {
	exit1 := 1
	sc := herdertest.Scenario{Rules: []herdertest.Rule{
		finishedWaitOnce("turn one without a json block"),
		{Cmd: "resume", Limit: 1, SetReport: validReport},
		{Cmd: "wait", Limit: 1, Exit: &exit1, Envelope: json.RawMessage(`{"ok":false,"data":null,"error":"observer lost"}`)},
	}}
	b, stateDir, _ := newTestBackend(t, sc, nil)
	call := testCall(1)
	first := mustRun(t, b, call)
	if _, err := b.Correct(context.Background(), call, first, "missing fenced json block"); err == nil {
		t.Fatal("want the post-correction wait to fail")
	}
	runID := herdertest.RunIDs(t, stateDir)[0]
	// An ordinary herder resume advances the run independently to turn 3.
	advanceResume(t, stateDir, runID)
	herdertest.SetRunReport(t, stateDir, runID, "turn three report")
	// Replay: a new backend over the same dirs, before any settle. The resume
	// and wait answers come from the stub's real state after the advance.
	b2 := New(b.cfg, b.checkPin)
	replayed := mustRun(t, b2, call)
	_, err := b2.Correct(context.Background(), call, replayed, "missing fenced json block")
	if err == nil || !strings.Contains(err.Error(), "observed turn 3") {
		t.Fatalf("got %v, want a turn-mismatch Go error naming turn 3", err)
	}
	if n := countCmd(t, stateDir, "stop"); n != 0 {
		t.Fatalf("stop called %d times, want 0", n)
	}
	if n := countCmd(t, stateDir, "report"); n != 1 {
		t.Fatalf("report called %d times, want 1 (no report accepted on the replay)", n)
	}
}

// TestRunUnreadableTurn1: a turn-1 record that exists but cannot be read or
// decoded is a Go error — not a fresh dispatch — and the attempt stays open.
// Restoring the record recovers the saved first turn and the correction.
func TestRunUnreadableTurn1(t *testing.T) {
	for _, tc := range []struct {
		name    string
		breakIt func(t *testing.T, path string)
	}{
		{"unreadable", func(t *testing.T, path string) {
			if err := os.Remove(path); err != nil {
				t.Fatal(err)
			}
			if err := os.Mkdir(path, 0o755); err != nil {
				t.Fatal(err)
			}
		}},
		{"malformed", func(t *testing.T, path string) {
			mustWrite(t, path, []byte("{not json"), 0o644)
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			sc := herdertest.Scenario{Rules: []herdertest.Rule{
				finishedWaitOnce("turn one without a json block"),
				{Cmd: "resume", SetReport: validReport},
			}}
			b, stateDir, runDir := newTestBackend(t, sc, nil)
			call := testCall(1)
			first := mustRun(t, b, call)
			mustCorrect(t, b, call, first, "missing fenced json block")
			logLen := len(herdertest.ReadLog(t, stateDir))
			turn1Path := filepath.Join(runDir, "briefs", testKey+"-1-turn1.json")
			saved := mustRead(t, turn1Path)
			// Crash: a new backend over the same dirs, with the record broken.
			tc.breakIt(t, turn1Path)
			b2 := New(b.cfg, b.checkPin)
			if _, err := b2.Run(context.Background(), call); err == nil {
				t.Fatal("want a Go error for the broken turn-1 record")
			}
			if n := len(herdertest.ReadLog(t, stateDir)); n != logLen {
				t.Fatalf("Run with a broken turn-1 record made herder calls: log %d -> %d", logLen, n)
			}
			// Restore: the saved first turn answers without a herder call and the correction replays under the same request ID.
			if err := os.RemoveAll(turn1Path); err != nil {
				t.Fatal(err)
			}
			mustWrite(t, turn1Path, saved, 0o644)
			replayed := mustRun(t, b2, call)
			if replayed.Text != first.Text || replayed.RunRef != first.RunRef {
				t.Fatalf("replayed first turn %+v, want the saved %+v", replayed, first)
			}
			if n := len(herdertest.ReadLog(t, stateDir)); n != logLen {
				t.Fatalf("Run with a restored record made herder calls: log %d -> %d", logLen, n)
			}
			if _, err := b2.Correct(context.Background(), call, replayed, "missing fenced json block"); err != nil {
				t.Fatalf("Correct after restore: %v", err)
			}
		})
	}
}

// runStubStatus answers one status invocation with an explicit environment: the recorded state dir, the fixture's scenario, a pinned FIFO self-timeout and a temporary HOME — nothing ambient leaks in.
func runStubStatus(t *testing.T, stateDir, runID string) (string, error) {
	t.Helper()
	cmd := exec.Command(herdertest.BuildStub(t), "--json", "status", runID, "--repo", "/repo")
	cmd.Env = []string{
		"HERDER_STATE_DIR=" + stateDir,
		"DROVER_STUB_SCENARIO=" + filepath.Join(stateDir, "scenario.json"),
		"DROVER_STUB_FIFO_SELF_TIMEOUT=30s",
		"HOME=" + t.TempDir(),
	}
	out, err := cmd.Output()
	return string(out), err
}

// advanceResume sends an ordinary (non-drover) keyed resume to the stub with
// no scenario, advancing the run independently of drover.
func advanceResume(t *testing.T, stateDir, runID string) {
	t.Helper()
	delta := filepath.Join(t.TempDir(), "manual.md")
	mustWrite(t, delta, []byte("manual delta"), 0o644)
	cmd := exec.Command(herdertest.BuildStub(t), "--json", "resume", runID, "--brief", delta, "--request-id", "manual:2")
	cmd.Env = []string{
		"HERDER_STATE_DIR=" + stateDir,
		"DROVER_STUB_FIFO_SELF_TIMEOUT=30s",
		"HOME=" + t.TempDir(),
	}
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("manual resume: %v\n%s", err, out)
	}
}

// TestPinChecked: the pin is checked before every launch (including each
// retry) and after the settle; a pin callback that cancels stops the launch.
func TestPinChecked(t *testing.T) {
	exit1 := 1
	busy := json.RawMessage(`{"ok":false,"data":{"outcome":"checkout_busy"},"error":null}`)
	pinErr := errors.New("checkout changed")

	t.Run("before dispatch", func(t *testing.T) {
		b, stateDir := okBackend(t)
		b.checkPin = func(context.Context) error { return pinErr }
		if _, err := b.Run(context.Background(), testCall(1)); !errors.Is(err, pinErr) {
			t.Fatalf("got %v, want the pin error", err)
		}
		if n := len(herdertest.ReadLog(t, stateDir)); n != 0 {
			t.Fatalf("herder called %d times despite the pin failure", n)
		}
	})
	t.Run("before every retry", func(t *testing.T) {
		calls := 0
		b, stateDir, _ := newTestBackend(t, herdertest.Scenario{Rules: []herdertest.Rule{
			{Cmd: "dispatch", Limit: 1, Exit: &exit1, Envelope: busy},
			finishedWait(validReport),
		}}, func(context.Context) error {
			calls++
			if calls > 1 {
				return pinErr
			}
			return nil
		})
		if _, err := b.Run(context.Background(), testCall(1)); !errors.Is(err, pinErr) {
			t.Fatalf("got %v, want the pin error before the retry", err)
		}
		if n := countCmd(t, stateDir, "dispatch"); n != 1 {
			t.Errorf("dispatch called %d times, want 1 (the pin refusal precedes the retry)", n)
		}
	})
	t.Run("before corrective resume", func(t *testing.T) {
		b, stateDir, _ := newTestBackend(t, herdertest.Scenario{Rules: []herdertest.Rule{
			finishedWaitOnce("turn one without a json block"),
			{Cmd: "resume", SetReport: validReport},
		}}, nil)
		call := testCall(1)
		first := mustRun(t, b, call)
		b.checkPin = func(context.Context) error { return pinErr }
		if _, err := b.Correct(context.Background(), call, first, "missing fenced json block"); !errors.Is(err, pinErr) {
			t.Fatalf("got %v, want the pin error", err)
		}
		if n := countCmd(t, stateDir, "resume"); n != 0 {
			t.Errorf("resume called %d times despite the pin failure", n)
		}
	})
	t.Run("after settle", func(t *testing.T) {
		calls := 0
		b, _ := okBackend(t)
		b.checkPin = func(context.Context) error {
			calls++
			if calls > 1 {
				return pinErr
			}
			return nil
		}
		if _, err := b.Run(context.Background(), testCall(1)); !errors.Is(err, pinErr) {
			t.Fatalf("got %v, want the post-settle pin error", err)
		}
	})
	t.Run("cancel inside the callback", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		b, stateDir := okBackend(t)
		b.checkPin = func(context.Context) error { cancel(); return nil }
		if _, err := b.Run(ctx, testCall(1)); !errors.Is(err, context.Canceled) {
			t.Fatalf("got %v, want context.Canceled", err)
		}
		if n := len(herdertest.ReadLog(t, stateDir)); n != 0 {
			t.Fatalf("herder called %d times after the pin callback cancelled the context", n)
		}
	})
}

// TestRunRefusesCanceledContextBeforeStart: no herder command starts under an
// already-cancelled context, in either process class (an observer op and a
// mutator op). The fake herder writes a marker when it runs, so a start under
// cancellation is observable.
func TestRunRefusesCanceledContextBeforeStart(t *testing.T) {
	dir := t.TempDir()
	marker := filepath.Join(dir, "started")
	fake := filepath.Join(dir, "herder")
	mustWrite(t, fake, []byte("#!/bin/sh\ntouch \""+marker+"\"\n"), 0o755)
	b := New(Config{Bin: fake, Repo: "/repo", StateDir: t.TempDir(), RunID: "r", RunDir: t.TempDir()}, noopCheckPin)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	for _, o := range []op{opWait, opDispatch} {
		if _, err := b.run(ctx, mutatorBound, o); !errors.Is(err, context.Canceled) {
			t.Fatalf("op %s: got %v, want context.Canceled", o.name, err)
		}
	}
	if _, err := os.Stat(marker); !os.IsNotExist(err) {
		t.Errorf("the herder process started under a cancelled context")
	}
}

// TestCancelBoundDoesNotReadBuffer: on the mutator bound's expiry the context error returns without reading the captured output — the pipe copy may still be writing it. The fake records its PID and blocks on a FIFO past the bound; the FIFO is released only after the timer branch returns, with bounded exit, reaping and a joined goroutine on the normal and cleanup paths.
func TestCancelBoundDoesNotReadBuffer(t *testing.T) {
	dir := t.TempDir()
	ready := filepath.Join(dir, "ready")
	fifo := herdertest.Mkfifo(t, dir, "gate")
	fake := filepath.Join(dir, "herder")
	script := "#!/bin/sh\necho prefix\necho $$ > \"" + ready + ".tmp\"\nmv \"" + ready + ".tmp\" \"" + ready + "\"\ncat \"" + fifo + "\" > /dev/null\necho suffix\n"
	mustWrite(t, fake, []byte(script), 0o755)
	b := New(Config{Bin: fake, Repo: "/repo", StateDir: t.TempDir(), RunID: "r", RunDir: t.TempDir()}, noopCheckPin)
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() {
		out, err := b.run(ctx, 200*time.Millisecond, opDispatch)
		if out != nil {
			t.Errorf("timer branch returned captured output %q, want nil", out)
		}
		done <- err
	}()
	started := false
	pid := 0
	releaseOnce := runOnce(func() {
		if started {
			herdertest.ReleaseFifo(t, fifo)
		}
	})
	var joinErr error
	join := runOnce(func() { joinErr = waitErr(t, done, "run") })
	t.Cleanup(func() {
		cancel()
		releaseOnce()
		join()
		if pid != 0 {
			waitForExit(t, pid)
		}
	})
	waitForFile(t, ready) // the fake recorded its PID and blocked on the FIFO
	started = true
	n, err := strconv.Atoi(strings.TrimSpace(string(mustRead(t, ready))))
	if err != nil {
		t.Fatal(err)
	}
	pid = n
	cancel()
	join() // the timer branch returns while the child is still blocked
	if !errors.Is(joinErr, context.Canceled) {
		t.Errorf("got %v, want context.Canceled", joinErr)
	}
	releaseOnce()
}

// waitForFile polls for path with a bounded deadline; it fails the test on
// expiry.
func waitForFile(t *testing.T, path string) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for {
		if _, err := os.Stat(path); err == nil {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("no %s within 5s", path)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// TestCancelDuringWait: a cancelled context kills the observer wait and
// returns the context error; the run stays registered for the CLI.
func TestCancelDuringWait(t *testing.T) {
	fifo := herdertest.Mkfifo(t, t.TempDir(), "gate")
	b, stateDir, _ := newTestBackend(t, herdertest.Scenario{Rules: []herdertest.Rule{
		{Cmd: "wait", Fifo: fifo},
	}}, nil)
	err := cancelDuring(t, stateDir, fifo, "wait", false, func(ctx context.Context) error {
		_, err := b.Run(ctx, testCall(1))
		return err
	})
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("got %v, want context.Canceled", err)
	}
	if got := b.InFlight(); len(got) != 1 {
		t.Fatalf("InFlight %v, want the dispatched run still registered", got)
	}
	// The observer was killed; no reader remains on the FIFO and nothing needs releasing.
}

// TestCancelDuringStopMutator: a cancellation while a FIFO-gated stop is in flight leaves the stop
// a mutator (not killed), returns the context error and starts no further observer.
func TestCancelDuringStopMutator(t *testing.T) {
	fifo := herdertest.Mkfifo(t, t.TempDir(), "gate")
	b, stateDir, _ := newTestBackend(t, herdertest.Scenario{Rules: []herdertest.Rule{
		{Cmd: "wait", Limit: 1, SetState: "blocked"},
		{Cmd: "stop", Fifo: fifo},
	}}, nil)
	err := cancelDuring(t, stateDir, fifo, "stop", true, func(ctx context.Context) error {
		_, err := b.Run(ctx, testCall(1))
		return err
	})
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("got %v, want context.Canceled", err)
	}
	if cmds := logCommands(t, stateDir); strings.Join(cmds, ",") != "dispatch,wait,stop" {
		t.Fatalf("commands %v, want [dispatch wait stop] (no further observer)", cmds)
	}
	out, err := runStubStatus(t, stateDir, herdertest.RunIDs(t, stateDir)[0])
	if err != nil || !strings.Contains(out, `"state":"stopped"`) {
		t.Fatalf("the stop was killed: %s %v", out, err)
	}
}

// TestCancelDuringDispatchMutator: a mutator is never killed on cancel. The dispatch finishes within the bound and its run ID is registered; when the bound expires the process is left running for the next resume.
func TestCancelDuringDispatchMutator(t *testing.T) {
	t.Run("finishes within the bound", func(t *testing.T) {
		fifo := herdertest.Mkfifo(t, t.TempDir(), "gate")
		b, stateDir, _ := newTestBackend(t, herdertest.Scenario{Rules: []herdertest.Rule{
			{Cmd: "dispatch", Fifo: fifo},
			finishedWait(validReport),
		}}, nil)
		err := cancelDuring(t, stateDir, fifo, "dispatch", true, func(ctx context.Context) error {
			_, err := b.Run(ctx, testCall(1))
			return err
		})
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("got %v, want context.Canceled", err)
		}
		if got := b.InFlight(); len(got) != 1 {
			t.Fatalf("InFlight %v, want the finished dispatch's run ID", got)
		}
		if ids := herdertest.RunIDs(t, stateDir); len(ids) != 1 {
			t.Fatalf("runs %v, want the dispatch to have completed", ids)
		}
	})

	t.Run("left running past the bound", func(t *testing.T) {
		// A direct run call: the bound is a parameter of the step that owns the timer, so a short timer is passed here, not set globally.
		fifo := herdertest.Mkfifo(t, t.TempDir(), "gate")
		b, stateDir, _ := newTestBackend(t, herdertest.Scenario{Rules: []herdertest.Rule{
			{Cmd: "dispatch", Fifo: fifo},
		}}, nil)
		brief := filepath.Join(t.TempDir(), "brief.md")
		mustWrite(t, brief, []byte("brief"), 0o644)
		ctx, cancel := context.WithCancel(context.Background())
		done := make(chan error, 1)
		go func() {
			_, err := b.run(ctx, 300*time.Millisecond, opDispatch, "--repo", "/repo",
				"--brief", brief, "--executor", "vibe", "--model", "m", "--request-id", "drover:run1:k:1")
			done <- err
		}()
		ready := false
		releaseOnce := runOnce(func() {
			if ready {
				herdertest.ReleaseFifo(t, fifo)
			}
		})
		var joinErr error
		join := runOnce(func() { joinErr = waitErr(t, done, "run") })
		t.Cleanup(func() { cancel(); releaseOnce(); join() })
		waitForLog(t, stateDir, "dispatch")
		ready = true
		pid := herdertest.ReadLog(t, stateDir)[0].PID
		cancel()
		join()
		if !errors.Is(joinErr, context.Canceled) {
			t.Fatalf("got %v, want context.Canceled", joinErr)
		}
		if ids := herdertest.RunIDs(t, stateDir); len(ids) != 0 {
			t.Fatalf("runs %v, the blocked mutator should not have completed", ids)
		}
		releaseOnce()
		waitForExit(t, pid) // bounded exit and reaping; a directory listing is not a join
		if ids := herdertest.RunIDs(t, stateDir); len(ids) != 1 {
			t.Fatalf("runs %v, want the released dispatch published", ids)
		}
	})
}

// TestWaitSecondsClamp: the scoped-wait floor is 1 second (herder rejects
// --timeout 0 with --repo), and positive fractions round up.
func TestWaitSecondsClamp(t *testing.T) {
	for _, tc := range []struct {
		d    time.Duration
		want string
	}{
		{0, "1"},
		{-5 * time.Second, "1"},
		{500 * time.Millisecond, "1"},
		{1500 * time.Millisecond, "2"},
		{90 * time.Second, "90"},
	} {
		if got := waitSeconds(tc.d); got != tc.want {
			t.Errorf("waitSeconds(%v) = %s, want %s", tc.d, got, tc.want)
		}
	}
}

// TestRemainingFromDispatchedAt: the wait timeout counts from the journaled
// dispatch time and clamps at the floor.
func TestRemainingFromDispatchedAt(t *testing.T) {
	b, stateDir := okBackend(t)
	call := testCall(1)
	call.DispatchedAt = time.Now().Add(-2 * time.Minute) // past the 1m deadline
	if _, err := b.Run(context.Background(), call); err != nil {
		t.Fatal(err)
	}
	for _, e := range herdertest.ReadLog(t, stateDir) {
		if e.Command() == "wait" && e.Flag("timeout") != "1" {
			t.Errorf("wait timeout %q, want the clamped floor 1", e.Flag("timeout"))
		}
	}
}

// TestLimitWriterCap bounds captured output.
func TestLimitWriterCap(t *testing.T) {
	w := &limitWriter{cap: 4}
	if _, err := w.Write([]byte("abcdef")); err != nil {
		t.Fatal(err)
	}
	if !w.overflow || w.buf.String() != "abcd" {
		t.Fatalf("overflow %v buf %q", w.overflow, w.buf.String())
	}
}

// TestBriefContract: the brief Backend.Run actually sends passes herder's
// check_brief.sh in review mode, with and without a schema.
func TestBriefContract(t *testing.T) {
	script := filepath.Join("..", "..", "testdata", "herder", "check_brief.sh")
	if _, err := os.Stat(script); err != nil {
		t.Fatal(err)
	}
	lint := func(t *testing.T, brief []byte) {
		t.Helper()
		path := filepath.Join(t.TempDir(), "brief.md")
		mustWrite(t, path, brief, 0o644)
		if out, err := exec.Command("bash", script, path, "review").CombinedOutput(); err != nil {
			t.Fatalf("check_brief.sh review: %v\n%s\nbrief:\n%s", err, out, brief)
		}
	}
	for _, tc := range []struct {
		name   string
		schema bool
	}{
		{"schema", true},
		{"no schema", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			b, stateDir := okBackend(t)
			call := testCall(1)
			if !tc.schema {
				call.Options.Schema = nil
			}
			if _, err := b.Run(context.Background(), call); err != nil {
				t.Fatal(err)
			}
			lint(t, herdertest.ReadLog(t, stateDir)[0].Brief())
		})
	}
}

// TestEngineRunOnBackend (statechart rule 2 tests 1 and 2): engine.Run on the herder backend; the
// stub asserts the dispatch line is durable in journal.jsonl before it sees the dispatch, the dispatch exits 1 with a run ID and a launch_error and still goes on to wait (no stop), and a second engine.Run replays from the journal with zero stub calls.
func TestEngineRunOnBackend(t *testing.T) {
	bin := herdertest.BuildStub(t)
	stateDir := t.TempDir()
	runDir := t.TempDir()
	journalPath := filepath.Join(runDir, "journal.jsonl")
	exit1 := 1
	t.Setenv("HOME", t.TempDir())
	t.Setenv("DROVER_STUB_FIFO_SELF_TIMEOUT", "30s")
	t.Setenv("DROVER_STUB_SCENARIO", herdertest.WriteScenario(t, t.TempDir(), herdertest.Scenario{Rules: []herdertest.Rule{
		{Cmd: "dispatch", RequireContains: &herdertest.FileContains{Path: journalPath, Substr: `"type":"dispatch"`},
			CreateRun: true, Exit: &exit1, Envelope: json.RawMessage(
				`{"ok":false,"data":{"run_id":"{{run_id}}","run":{"id":"{{run_id}}","attempt":1,"request_attempts":{}},"launch_error":"background session stayed idle for 30s with no report","pane_error":null},"error":null}`)},
		finishedWait(validReport),
	}}))
	b := New(Config{
		Bin: bin, Repo: "/repo", StateDir: stateDir, RunID: "run1", RunDir: runDir,
		ExpectedHead: "abc123", Deadline: time.Minute,
	}, noopCheckPin)
	cfg := engine.Config{RunDir: runDir, WorkDir: t.TempDir(), Exec: b, Routes: fakeResolver{}}
	script := []byte(`def main():
    return agent("review this code", model="m", label="a", schema={"type": "object", "properties": {"verdict": {"type": "string"}}})
`)
	v, err := engine.Run(context.Background(), cfg, script, "test.star", nil)
	if err != nil {
		t.Fatal(err)
	}
	var got map[string]string
	if err := json.Unmarshal(v, &got); err != nil {
		t.Fatal(err)
	}
	if got["verdict"] != "approve" {
		t.Fatalf("result %v", got)
	}
	// The launch_error dispatch still went on to wait and report, with no stop.
	cmds := logCommands(t, stateDir)
	if len(cmds) != 3 || cmds[0] != "dispatch" || cmds[1] != "wait" || cmds[2] != "report" {
		t.Fatalf("commands %v, want [dispatch wait report] (no stop)", cmds)
	}
	logLen := len(herdertest.ReadLog(t, stateDir))
	// A second run replays from the journal: zero stub calls.
	if _, err := engine.Run(context.Background(), cfg, script, "test.star", nil); err != nil {
		t.Fatal(err)
	}
	if n := len(herdertest.ReadLog(t, stateDir)); n != logLen {
		t.Fatalf("replay made %d stub calls, want 0", n-logLen)
	}
}

// TestEngineRunEmptyFirstReportCorrected: a schema call whose finished first
// report is a single newline settles ok with that text, the engine's schema
// check sends its one correction, and the valid correction ends the call ok
// with the corrected value — the finished-without-report rule end to end.
func TestEngineRunEmptyFirstReportCorrected(t *testing.T) {
	bin := herdertest.BuildStub(t)
	stateDir := t.TempDir()
	runDir := t.TempDir()
	t.Setenv("HOME", t.TempDir())
	t.Setenv("DROVER_STUB_FIFO_SELF_TIMEOUT", "30s")
	t.Setenv("DROVER_STUB_SCENARIO", herdertest.WriteScenario(t, t.TempDir(), herdertest.Scenario{Rules: []herdertest.Rule{
		finishedWaitOnce("\n"),
		{Cmd: "resume", SetReport: validReport},
	}}))
	b := New(Config{
		Bin: bin, Repo: "/repo", StateDir: stateDir, RunID: "run1", RunDir: runDir,
		ExpectedHead: "abc123", Deadline: time.Minute,
	}, noopCheckPin)
	cfg := engine.Config{RunDir: runDir, WorkDir: t.TempDir(), Exec: b, Routes: fakeResolver{}}
	script := []byte(`def main():
    return agent("review this code", model="m", label="a", schema={"type": "object", "properties": {"verdict": {"type": "string"}}})
`)
	v, err := engine.Run(context.Background(), cfg, script, "test.star", nil)
	if err != nil {
		t.Fatal(err)
	}
	var got map[string]string
	if err := json.Unmarshal(v, &got); err != nil {
		t.Fatal(err)
	}
	if got["verdict"] != "approve" {
		t.Fatalf("result %v, want the corrected value", got)
	}
	cmds := logCommands(t, stateDir)
	if strings.Join(cmds, ",") != "dispatch,wait,report,resume,wait,report" {
		t.Fatalf("commands %v, want [dispatch wait report resume wait report] (exactly one correction)", cmds)
	}
}

// fakeResolver resolves every model to a vibe route.
type fakeResolver struct{}

func (fakeResolver) Resolve(model, effort string) (engine.Route, error) {
	if model == "" {
		return engine.Route{}, fmt.Errorf("empty model")
	}
	return engine.Route{Executor: "vibe", Model: model, Effort: effort}, nil
}

// cancelDuring runs fn under a cancellable context, waits for cmd to be logged,
// cancels, and joins fn with a bound on every path. The FIFO is released only
// for a surviving mutator, and only once, so a failure before the release still
// releases and joins in cleanup.
func cancelDuring(t *testing.T, stateDir, fifo, cmd string, release bool, fn func(ctx context.Context) error) error {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- fn(ctx) }()
	ready := false
	releaseOnce := runOnce(func() {
		if ready && release {
			herdertest.ReleaseFifo(t, fifo)
		}
	})
	var joinErr error
	join := runOnce(func() { joinErr = waitErr(t, done, cmd) })
	t.Cleanup(func() { cancel(); releaseOnce(); join() })
	waitForLog(t, stateDir, cmd)
	ready = true
	cancel()
	releaseOnce()
	join()
	return joinErr
}

// waitForExit polls until pid has exited and been reaped; a marker file or
// directory listing is not a join.
func waitForExit(t *testing.T, pid int) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for !errors.Is(syscall.Kill(pid, 0), syscall.ESRCH) {
		if time.Now().After(deadline) {
			t.Fatalf("process %d still running after 5s", pid)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// waitErr joins done with a 5s bound; it fails the test on expiry.
// runOnce returns a closure that runs f at most once.
func runOnce(f func()) func() {
	done := false
	return func() {
		if !done {
			done = true
			f()
		}
	}
}

func waitErr(t *testing.T, done <-chan error, what string) error {
	t.Helper()
	select {
	case err := <-done:
		return err
	case <-time.After(5 * time.Second):
		t.Fatalf("%s did not return within 5s", what)
		return nil
	}
}

// makeReadOnly removes write permission from dir and returns the restore.
func makeReadOnly(t *testing.T, dir string) (restore func()) {
	t.Helper()
	if err := os.Chmod(dir, 0o555); err != nil {
		t.Fatal(err)
	}
	restore = func() { _ = os.Chmod(dir, 0o755) }
	t.Cleanup(restore)
	return restore
}

func waitForLog(t *testing.T, stateDir, cmd string) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for countCmd(t, stateDir, cmd) == 0 {
		if time.Now().After(deadline) {
			t.Fatalf("no %s invocation within 5s", cmd)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// TestRunBriefWriteFailure: a real brief-creation failure (the target absent,
// the briefs directory not writable) leaves the attempt open with no herder
// call; after permissions are restored the retry sends byte-identical bytes.
func TestRunBriefWriteFailure(t *testing.T) {
	b, stateDir, runDir := newTestBackend(t, herdertest.Scenario{Rules: []herdertest.Rule{finishedWait(validReport)}}, nil)
	call := testCall(1)
	briefs := filepath.Join(runDir, "briefs")
	if err := os.MkdirAll(briefs, 0o755); err != nil {
		t.Fatal(err)
	}
	restore := makeReadOnly(t, briefs)
	if _, err := b.Run(context.Background(), call); err == nil || !errors.Is(err, fs.ErrPermission) ||
		!strings.HasPrefix(err.Error(), "brief:") {
		t.Fatalf("got %v, want a brief write error wrapping fs.ErrPermission", err)
	}
	if n := len(herdertest.ReadLog(t, stateDir)); n != 0 {
		t.Fatalf("herder called %d times despite the brief write failure", n)
	}
	restore()
	out := mustRun(t, b, call)
	if out.Status != engine.StatusOK {
		t.Fatalf("outcome %+v", out)
	}
	persisted := mustRead(t, filepath.Join(briefs, testKey+"-1.md"))
	if string(persisted) != wantBrief {
		t.Error("recovered brief bytes differ from the independent literal")
	}
	entries := herdertest.ReadLog(t, stateDir)
	if len(entries) != 3 || !bytes.Equal(entries[0].Brief(), persisted) {
		t.Error("sent brief bytes differ from the persisted brief")
	}
}

// TestRunRequestIDTooLong: a request ID over herder's 200-byte limit is
// refused before any herder call.
func TestRunRequestIDTooLong(t *testing.T) {
	b, stateDir := okBackend(t)
	call := testCall(1)
	call.Key = strings.Repeat("k", 200)
	if _, err := b.Run(context.Background(), call); err == nil || !strings.Contains(err.Error(), "over herder's 200-byte limit") {
		t.Fatalf("got %v, want a request-ID-too-long error", err)
	}
	if n := len(herdertest.ReadLog(t, stateDir)); n != 0 {
		t.Fatalf("herder called %d times despite the over-long request ID", n)
	}
}

// TestRunBriefMismatchRefused: a persisted brief whose bytes differ from the rendered ones is a determinism bug — a Go error before any herder call, not a silently different payload under the same request ID.
func TestRunBriefMismatchRefused(t *testing.T) {
	b, stateDir, runDir := newTestBackend(t, herdertest.Scenario{Rules: []herdertest.Rule{finishedWait(validReport)}}, nil)
	briefPath := filepath.Join(runDir, "briefs", testKey+"-1.md")
	if err := os.MkdirAll(filepath.Dir(briefPath), 0o755); err != nil {
		t.Fatal(err)
	}
	mustWrite(t, briefPath, []byte("different bytes"), 0o644)
	if _, err := b.Run(context.Background(), testCall(1)); err == nil || !strings.Contains(err.Error(), "existing bytes differ") {
		t.Fatalf("got %v, want a differing-brief error", err)
	}
	if n := len(herdertest.ReadLog(t, stateDir)); n != 0 {
		t.Fatalf("herder called %d times despite the brief mismatch", n)
	}
}

// TestCorrectTurn1WriteFailure: a real turn-1 record creation failure happens before the corrective resume is sent, so no herder mutator runs; after permissions are restored the retry persists the exact record bytes.
func TestCorrectTurn1WriteFailure(t *testing.T) {
	b, stateDir, runDir := newTestBackend(t, herdertest.Scenario{Rules: []herdertest.Rule{
		finishedWaitOnce("turn one without a json block"),
		{Cmd: "resume", SetReport: validReport},
	}}, nil)
	call := testCall(1)
	first := mustRun(t, b, call)
	briefs := filepath.Join(runDir, "briefs")
	restore := makeReadOnly(t, briefs)
	if _, err := b.Correct(context.Background(), call, first, "problem"); err == nil || !errors.Is(err, fs.ErrPermission) ||
		!strings.HasPrefix(err.Error(), "turn-1 record:") {
		t.Fatalf("got %v, want a turn-1 write error wrapping fs.ErrPermission", err)
	}
	if n := countCmd(t, stateDir, "resume"); n != 0 {
		t.Fatalf("resume sent %d times despite the turn-1 write failure", n)
	}
	restore()
	mustCorrect(t, b, call, first, "problem")
	data := mustRead(t, filepath.Join(briefs, testKey+"-1-turn1.json"))
	want := fmt.Sprintf(`{"text":%s,"run_ref":%s}`, strconv.Quote(first.Text), strconv.Quote(first.RunRef))
	if string(data) != want {
		t.Errorf("turn-1 record %s, want %s", data, want)
	}
	if n := countCmd(t, stateDir, "resume"); n != 1 {
		t.Errorf("resume sent %d times after the retry, want 1", n)
	}
}

// TestCorrectDeltaWriteFailure: with the turn-1 record already saved, a real delta-creation failure
// sends no resume; after permissions are restored the retry persists the exact delta bytes.
func TestCorrectDeltaWriteFailure(t *testing.T) {
	b, stateDir, runDir := newTestBackend(t, herdertest.Scenario{Rules: []herdertest.Rule{
		finishedWaitOnce("turn one without a json block"),
		{Cmd: "resume", SetReport: validReport},
	}}, nil)
	call := testCall(1)
	first := mustRun(t, b, call)
	briefs := filepath.Join(runDir, "briefs")
	record := fmt.Sprintf(`{"text":%s,"run_ref":%s}`, strconv.Quote(first.Text), strconv.Quote(first.RunRef))
	mustWrite(t, filepath.Join(briefs, testKey+"-1-turn1.json"), []byte(record), 0o644)
	restore := makeReadOnly(t, briefs)
	if _, err := b.Correct(context.Background(), call, first, "missing fenced json block"); err == nil || !errors.Is(err, fs.ErrPermission) ||
		!strings.HasPrefix(err.Error(), "delta:") {
		t.Fatalf("got %v, want a delta write error wrapping fs.ErrPermission", err)
	}
	if n := countCmd(t, stateDir, "resume"); n != 0 {
		t.Fatalf("resume sent %d times despite the delta write failure", n)
	}
	restore()
	mustCorrect(t, b, call, first, "missing fenced json block")
	delta := mustRead(t, filepath.Join(briefs, testKey+"-1-fix.md"))
	if string(delta) != wantDelta {
		t.Errorf("delta bytes differ from the literal")
	}
}

// TestCancelDuringCorrect: a cancelled context during the corrective resume returns the context error; the turn-1 record was already saved, and the mutator is not killed (it finishes once released).
func TestCancelDuringCorrect(t *testing.T) {
	fifo := herdertest.Mkfifo(t, t.TempDir(), "gate")
	b, stateDir, runDir := newTestBackend(t, herdertest.Scenario{Rules: []herdertest.Rule{
		finishedWaitOnce("turn one without a json block"),
		{Cmd: "resume", Fifo: fifo, SetReport: validReport},
	}}, nil)
	call := testCall(1)
	first := mustRun(t, b, call)
	err := cancelDuring(t, stateDir, fifo, "resume", true, func(ctx context.Context) error {
		_, err := b.Correct(ctx, call, first, "problem")
		return err
	})
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("got %v, want context.Canceled", err)
	}
	// The turn-1 record was saved before the resume was sent.
	if _, err := os.Stat(filepath.Join(runDir, "briefs", testKey+"-1-turn1.json")); err != nil {
		t.Errorf("turn-1 record missing: %v", err)
	}
	// The mutator finished: the stub advanced the run to attempt 2.
	out, err := runStubStatus(t, stateDir, herdertest.RunIDs(t, stateDir)[0])
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out, `"observed_attempt":2`) {
		t.Errorf("the cancelled resume mutator was killed: %s", out)
	}
}

// TestCorrectInFlightDuringResume: the previous run is registered before the corrective resume is
// sent, so an interrupt during the resume — here the resume answers data null after the cancel, so no run ID can be registered from the envelope — still lists it in InFlight.
func TestCorrectInFlightDuringResume(t *testing.T) {
	exit1 := 1
	fifo := herdertest.Mkfifo(t, t.TempDir(), "gate")
	b, stateDir, _ := newTestBackend(t, herdertest.Scenario{Rules: []herdertest.Rule{
		finishedWaitOnce("turn one without a json block"),
		{Cmd: "resume", Fifo: fifo, Exit: &exit1, Envelope: json.RawMessage(`{"ok":false,"data":null,"error":"reply lost"}`)},
	}}, nil)
	call := testCall(1)
	first := mustRun(t, b, call)
	err := cancelDuring(t, stateDir, fifo, "resume", true, func(ctx context.Context) error {
		_, err := b.Correct(ctx, call, first, "problem")
		return err
	})
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("got %v, want context.Canceled", err)
	}
	if got := b.InFlight(); len(got) != 1 || got[0] != first.RunRef {
		t.Fatalf("InFlight %v, want the previous run %s", got, first.RunRef)
	}
	if cmds := logCommands(t, stateDir); strings.Join(cmds, ",") != "dispatch,wait,report,resume" {
		t.Fatalf("commands %v, want [dispatch wait report resume] (no wait after the failed resume)", cmds)
	}
}

// TestMain removes the process-scoped stub build directory once the package
// suite has finished.
func TestMain(m *testing.M) {
	code := m.Run()
	herdertest.RemoveBuildDirs()
	os.Exit(code)
}
