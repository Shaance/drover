package main

import (
	"encoding/json"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/Shaance/drover/internal/herdertest"
	"github.com/Shaance/drover/internal/proc"
)

// serialThree is three serial calls on distinct executors.
const serialThree = `def main():
    a = agent("one", model="m1")
    b = agent("two", model="m2")
    c = agent("three", model="m3")
    return [a, b, c]
`

var threeRoutes = []string{"m1=vibe:v1", "m2=codex:c2", "m3=claude:cl3"}

func runArgs(e *cliEnv, script string) []string {
	return append([]string{"run", script, "--repo", e.repo}, prefixArgs("--route", threeRoutes)...)
}

func resumeArgs(e *cliEnv, runID string) []string {
	return append([]string{"resume", runID}, prefixArgs("--route", threeRoutes)...)
}

func prefixArgs(flag string, vals []string) []string {
	var out []string
	for _, v := range vals {
		out = append(out, flag, v)
	}
	return out
}

// sigintPair starts a run with two parallel calls that leave one shielded
// mutator and one observer in flight: the vibe dispatch blocks on fifoA (a
// group SIGINT must not kill it) and the codex wait blocks on fifoB (drover
// kills it on cancel, which the test observes as the cancel's effect).
func sigintPair(t *testing.T) (*cliEnv, *child, string) {
	t.Helper()
	dir := t.TempDir()
	fifoA := herdertest.Mkfifo(t, dir, "dispatch")
	fifoB := herdertest.Mkfifo(t, dir, "wait")
	e := newCLIEnv(t, herdertest.Scenario{Rules: []herdertest.Rule{
		{Cmd: "dispatch", Match: map[string]string{"executor": "vibe"}, Limit: 1, Fifo: fifoA},
		{Cmd: "wait", Limit: 1, Fifo: fifoB},
		finishedWaitRule(),
	}})
	script := e.writeScript("pair.star", `def main():
    return parallel([
        lambda: agent("one", model="m1", schema=`+testSchema+`),
        lambda: agent("two", model="m2", schema=`+testSchema+`),
    ])
`)
	c := e.startChild("run", script, "--repo", e.repo, "--route", "m1=vibe:v1", "--route", "m2=codex:c2")
	e.waitLogAtLeast("dispatch", 2)
	e.waitLogAtLeast("wait", 1)
	return e, c, fifoA
}

// observerPID returns the PID of the logged wait invocation.
func (e *cliEnv) observerPID(t *testing.T) int {
	t.Helper()
	for _, entry := range herdertest.ReadLog(t, e.herderDir) {
		if entry.Command() == "wait" {
			return entry.PID
		}
	}
	t.Fatal("no wait logged")
	return 0
}

// TestCLIKillDuringThirdDispatch: with the third reviewer held back at the
// stub, killing drover mid-dispatch (unlike the pre-dispatch kill in
// internal/engine/kill_test.go) and resuming produces exactly one new herder
// run; the first two are not relaunched.
func TestCLIKillDuringThirdDispatch(t *testing.T) {
	fifo := herdertest.Mkfifo(t, t.TempDir(), "gate")
	e := newCLIEnv(t, herdertest.Scenario{Rules: []herdertest.Rule{
		{Cmd: "dispatch", Limit: 1, Match: map[string]string{"executor": "claude"}, Fifo: fifo},
		finishedWaitRule(),
	}})
	script := e.writeScript("three.star", serialThree)
	c := e.startChild(runArgs(e, script)...)
	runID := ""
	waitForCondition(t, "two settles and the held-back dispatch", func() bool {
		if runID == "" {
			if !strings.Contains(c.stderr.String(), "drover: run ") {
				return false
			}
			runID = runIDFrom(t, c.stderr.String())
		}
		_, s := journalCounts(t, filepath.Join(e.stateDir, "runs", runID))
		return s == 2 && e.logCount("dispatch") == 3
	})
	runDir := filepath.Join(e.stateDir, "runs", runID)
	c.kill(t)
	if ids := herdertest.RunIDs(t, e.herderDir); len(ids) != 2 {
		t.Fatalf("herder runs %v, want the two finished reviewers", ids)
	}
	// Resume: the orphan gate (statechart rule 4) announces itself on stderr
	// when it finds the killed drover's live dispatch, before any replay.
	rc := e.startChild(resumeArgs(e, runID)...)
	waitForCondition(t, "the resume to wait at the orphan gate", func() bool {
		return strings.Contains(rc.stderr.String(), "waiting up to")
	})
	if n := e.logCount("dispatch"); n != 3 {
		t.Fatalf("dispatches %d while the orphan mutator lives, want 3 (no replay yet)", n)
	}
	herdertest.ReleaseFifo(t, fifo)
	// The orphan publishes and exits; only then does the replay run.
	waitForCondition(t, "the orphan to publish", func() bool {
		return len(herdertest.RunIDs(t, e.herderDir)) == 3
	})
	if code := rc.wait(t); code != 0 {
		t.Fatalf("resume exit %d\nstderr:\n%s", code, rc.stderr)
	}
	var got []string
	if err := json.Unmarshal([]byte(rc.stdout.String()), &got); err != nil {
		t.Fatalf("resume stdout is not a JSON array: %v\n%s", err, rc.stdout)
	}
	if len(got) != 3 {
		t.Fatalf("resume returned %d values, want 3", len(got))
	}
	for i, v := range got {
		if !strings.Contains(v, `"approve"`) {
			t.Errorf("value %d = %q, want the approve report", i, v)
		}
	}
	// Exactly one new herder run (the held-back reviewer); the replay of the
	// open attempt reused its receipt instead of launching again.
	if ids := herdertest.RunIDs(t, e.herderDir); len(ids) != 3 {
		t.Errorf("herder runs %v, want 3 (one new, no duplicates)", ids)
	}
	if n := e.logCount("dispatch"); n != 4 {
		t.Errorf("dispatch invocations %d, want 4 (3 original + 1 replay)", n)
	}
	if d, s := journalCounts(t, runDir); d != 3 || s != 3 {
		t.Errorf("journal %d/%d, want 3 dispatches 3 settles", d, s)
	}
}

// TestCLIKillAfterAllAccepted: killing drover after all three reviewers were
// accepted dispatches zero new runs on resume; the stale waits are ended and
// the receipts replay.
func TestCLIKillAfterAllAccepted(t *testing.T) {
	dir := t.TempDir()
	f1 := herdertest.Mkfifo(t, dir, "w1")
	f2 := herdertest.Mkfifo(t, dir, "w2")
	f3 := herdertest.Mkfifo(t, dir, "w3")
	// Each reviewer's wait blocks on its own FIFO; run IDs are assigned in
	// dispatch order, so the set {stub-0001..3} is deterministic.
	rules := []herdertest.Rule{
		{Cmd: "wait", Match: map[string]string{"run": "stub-0001"}, Fifo: f1, SetState: "finished", SetReport: stubReport},
		{Cmd: "wait", Match: map[string]string{"run": "stub-0002"}, Fifo: f2, SetState: "finished", SetReport: stubReport},
		{Cmd: "wait", Match: map[string]string{"run": "stub-0003"}, Fifo: f3, SetState: "finished", SetReport: stubReport},
	}
	e := newCLIEnv(t, herdertest.Scenario{Rules: rules})
	script := e.writeScript("panel.star", panelScript)
	c := e.startChild(append([]string{"run", script, "--repo", e.repo}, prefixArgs("--route", panelRoutes)...)...)
	e.waitLogAtLeast("wait", 3)
	c.kill(t)
	if ids := herdertest.RunIDs(t, e.herderDir); len(ids) != 3 {
		t.Fatalf("herder runs %v, want 3 accepted", ids)
	}
	runID := runIDFrom(t, c.stderr.String())
	rc := e.startChild(append([]string{"resume", runID}, prefixArgs("--route", panelRoutes)...)...)
	// The resume ends the three stale observer waits, replays the three
	// dispatches from their receipts (no new runs) and blocks on the FIFOs
	// again for the fresh waits.
	e.waitLogAtLeast("wait", 6)
	if ids := herdertest.RunIDs(t, e.herderDir); len(ids) != 3 {
		t.Fatalf("herder runs %v after resume, want still 3 (zero new launches)", ids)
	}
	herdertest.ReleaseFifo(t, f1)
	herdertest.ReleaseFifo(t, f2)
	herdertest.ReleaseFifo(t, f3)
	if code := rc.wait(t); code != 0 {
		t.Fatalf("resume exit %d\nstderr:\n%s", code, rc.stderr)
	}
	if !strings.Contains(rc.stdout.String(), `"approve"`) {
		t.Errorf("resume stdout %q", rc.stdout)
	}
	if n := e.logCount("dispatch"); n != 6 {
		t.Errorf("dispatch invocations %d, want 6 (3 original + 3 receipt replays)", n)
	}
}

// TestCLISigint: SIGINT to the child's process group pauses drover: the
// observer wait is killed (the cancel's observed effect), the shielded
// dispatch survives and finishes when released, drover exits 130 with the
// in-flight run IDs printed, and a resume collects both results with no new
// launch.
func TestCLISigint(t *testing.T) {
	e, c, fifoA := sigintPair(t)
	c.sigintGroup(t)
	// The cancel's observed effect: drover killed the observer wait. Only
	// then is the release ordered after the cancel.
	waitProcessGone(t, e.observerPID(t))
	herdertest.ReleaseFifo(t, fifoA)
	waitForCondition(t, "drover's interrupt line", func() bool {
		return strings.Contains(c.stderr.String(), "drover: interrupted")
	})
	if code := c.wait(t); code != 130 {
		t.Fatalf("exit %d, want 130\nstderr:\n%s", code, c.stderr)
	}
	runID := runIDFrom(t, c.stderr.String())
	stderr := c.stderr.String()
	for _, id := range herdertest.RunIDs(t, e.herderDir) {
		if !strings.Contains(stderr, id) {
			t.Errorf("stderr %q, want the in-flight herder run %s", stderr, id)
		}
	}
	if !strings.Contains(stderr, "drover resume "+runID+" collects them") {
		t.Errorf("stderr %q, want the resume guidance", stderr)
	}
	// Both dispatches completed despite the group-wide SIGINT (the shield).
	if ids := herdertest.RunIDs(t, e.herderDir); len(ids) != 2 {
		t.Fatalf("herder runs %v, want both dispatches to have completed", ids)
	}
	// Resume collects both open attempts under their receipts: no new launch.
	rc := e.startChild("resume", runID)
	if code := rc.wait(t); code != 0 {
		t.Fatalf("resume exit %d\nstderr:\n%s", code, rc.stderr)
	}
	if !strings.Contains(rc.stdout.String(), `"approve"`) {
		t.Errorf("resume stdout %q", rc.stdout)
	}
	if ids := herdertest.RunIDs(t, e.herderDir); len(ids) != 2 {
		t.Errorf("herder runs %v after resume, want still 2", ids)
	}
	if n := e.logCount("dispatch"); n != 4 {
		t.Errorf("dispatch invocations %d, want 4 (2 original + 2 receipt replays)", n)
	}
}

// TestCLISecondSigint: a second SIGINT exits 130 at once, without waiting for
// the in-flight mutator's bound; the shielded dispatch survives both signals.
func TestCLISecondSigint(t *testing.T) {
	e, c, fifoA := sigintPair(t)
	c.sigintGroup(t)
	// The first SIGINT's observed effect: the observer wait is killed, so the
	// second signal cannot coalesce with an unprocessed first.
	waitProcessGone(t, e.observerPID(t))
	c.sigintGroup(t)
	c.join(t, 10*time.Second)
	if code := exitCodeOf(c.err); code != 130 {
		t.Errorf("exit %d, want 130", code)
	}
	// The shielded dispatch survived both group SIGINTs and is still blocked:
	// the release itself proves its reader lived through the signals.
	herdertest.ReleaseFifo(t, fifoA)
	for _, entry := range herdertest.ReadLog(t, e.herderDir) {
		if entry.Command() == "dispatch" && entry.Flag("executor") == "vibe" {
			waitProcessGone(t, entry.PID)
		}
	}
}

// TestCLIRule4Orphan: resume waits for the killed drover's herder dispatch
// before replaying (statechart rule 4). The stub claims the receipt before
// blocking and publishes after, so the kill lands in the claimed-but-not-
// published interval.
func TestCLIRule4Orphan(t *testing.T) {
	t.Run("the orphan publishes, the replay reuses its receipt", func(t *testing.T) {
		fifo := herdertest.Mkfifo(t, t.TempDir(), "gate")
		e := newCLIEnv(t, herdertest.Scenario{Rules: []herdertest.Rule{
			{Cmd: "dispatch", Limit: 1, Fifo: fifo},
			finishedWaitRule(),
		}})
		script := e.writeScript("one.star", oneAgentScript)
		c := e.startChild("run", script, "--repo", e.repo, "--route", "m=vibe:m1")
		e.waitLogAtLeast("dispatch", 1)
		// The orphan claims its receipt before blocking on the FIFO.
		waitForCondition(t, "the orphan to claim its receipt", func() bool {
			return herdertest.ReceiptCount(t, e.herderDir) == 1
		})
		c.kill(t)
		runID := runIDFrom(t, c.stderr.String())
		// The rule-4 interval: a visible receipt, an absent run.
		if ids := herdertest.RunIDs(t, e.herderDir); len(ids) != 0 {
			t.Fatalf("runs at kill = %v, want none published yet", ids)
		}
		rc := e.startChild("resume", runID, "--route", "m=vibe:m1")
		// The gate announces itself: the resume found the orphan mutator and
		// waits for it before any replay.
		waitForCondition(t, "the resume to wait at the orphan gate", func() bool {
			return strings.Contains(rc.stderr.String(), "waiting up to")
		})
		if n := e.logCount("dispatch"); n != 1 {
			t.Fatalf("dispatches %d while the orphan mutator lives, want 1 (no replay yet)", n)
		}
		var orphanPID int
		for _, entry := range herdertest.ReadLog(t, e.herderDir) {
			if entry.Command() == "dispatch" {
				orphanPID = entry.PID
			}
		}
		herdertest.ReleaseFifo(t, fifo)
		// Recorded order: the orphan publishes and exits, then the replay runs.
		waitForCondition(t, "the orphan to publish", func() bool {
			return len(herdertest.RunIDs(t, e.herderDir)) == 1
		})
		waitProcessGone(t, orphanPID)
		if code := rc.wait(t); code != 0 {
			t.Fatalf("resume exit %d\nstderr:\n%s", code, rc.stderr)
		}
		if !strings.Contains(rc.stdout.String(), `"approve"`) {
			t.Errorf("resume stdout %q", rc.stdout)
		}
		if ids := herdertest.RunIDs(t, e.herderDir); len(ids) != 1 {
			t.Errorf("herder runs %v, want 1 (the orphan's, replayed)", ids)
		}
		if n := e.logCount("dispatch"); n != 2 {
			t.Errorf("dispatch invocations %d, want 2 (original + receipt replay)", n)
		}
	})

	t.Run("the orphan claimed a receipt but never published: unresolved", func(t *testing.T) {
		fifo := herdertest.Mkfifo(t, t.TempDir(), "gate")
		e := newCLIEnv(t, herdertest.Scenario{Rules: []herdertest.Rule{
			// The orphan blocks, claims the receipt for a run it never
			// publishes, then dies like a crashed herder dispatch.
			{Cmd: "dispatch", Limit: 1, Fifo: fifo, ReceiptRunID: "stub-9999", Crash: 70},
		}})
		script := e.writeScript("one.star", oneAgentScript)
		c := e.startChild("run", script, "--repo", e.repo, "--route", "m=vibe:m1")
		e.waitLogAtLeast("dispatch", 1)
		waitForCondition(t, "the orphan to claim its receipt", func() bool {
			return herdertest.ReceiptCount(t, e.herderDir) == 1
		})
		c.kill(t)
		runID := runIDFrom(t, c.stderr.String())
		if ids := herdertest.RunIDs(t, e.herderDir); len(ids) != 0 {
			t.Fatalf("runs at kill = %v, want none published", ids)
		}
		rc := e.startChild("resume", runID, "--route", "m=vibe:m1")
		waitForCondition(t, "the resume to wait at the orphan gate", func() bool {
			return strings.Contains(rc.stderr.String(), "waiting up to")
		})
		if n := e.logCount("dispatch"); n != 1 {
			t.Fatalf("dispatches %d while the orphan mutator lives, want 1 (no replay yet)", n)
		}
		herdertest.ReleaseFifo(t, fifo)
		if code := rc.wait(t); code != 1 {
			t.Fatalf("resume exit %d, want 1\nstderr:\n%s", code, rc.stderr)
		}
		if !strings.Contains(rc.stderr.String(), "unresolved") {
			t.Errorf("stderr %q, want an unresolved error", rc.stderr)
		}
		if ids := herdertest.RunIDs(t, e.herderDir); len(ids) != 0 {
			t.Errorf("herder runs %v, want none published", ids)
		}
		// Status lists the unresolved call with its request ID.
		stdout, _, code := e.run("status", runID)
		if code != 0 || !strings.Contains(stdout, "unresolved") || !strings.Contains(stdout, "request ID drover:"+runID+":") {
			t.Errorf("status exit %d stdout %q", code, stdout)
		}
	})
}

// TestCLICorrectionCrash: kill drover after the correction finished but
// before the settle; two resumes return the same result, the saved report
// holds both turns exactly once, and there is one launch per turn.
func TestCLICorrectionCrash(t *testing.T) {
	fifo := herdertest.Mkfifo(t, t.TempDir(), "gate")
	const turnOne = "turn one without a json block"
	e := newCLIEnv(t, herdertest.Scenario{Rules: []herdertest.Rule{
		{Cmd: "wait", Limit: 1, SetState: "finished", SetReport: turnOne},
		{Cmd: "resume", SetReport: stubReport},
		// The post-correction wait blocks: the correction has finished, the
		// settle has not.
		{Cmd: "wait", Limit: 1, Fifo: fifo},
		{Cmd: "wait", SetState: "finished", SetReport: stubReport},
	}})
	script := e.writeScript("one.star", oneAgentScript)
	args := []string{"run", script, "--repo", e.repo, "--route", "m=vibe:m1"}
	c := e.startChild(args...)
	e.waitLogAtLeast("wait", 2)
	c.kill(t)
	runID := runIDFrom(t, c.stderr.String())
	runDir := filepath.Join(e.stateDir, "runs", runID)

	// Resume once: the saved turn-1 record answers the first turn without a
	// herder call, the delta replays under the same request ID, and the call
	// settles.
	r1 := e.startChild("resume", runID, "--route", "m=vibe:m1")
	if code := r1.wait(t); code != 0 {
		t.Fatalf("resume 1 exit %d\nstderr:\n%s", code, r1.stderr)
	}
	out1 := strings.TrimSpace(r1.stdout.String())
	if out1 != `{"verdict":"approve"}` {
		t.Errorf("resume 1 stdout %q, want the literal approve result", out1)
	}
	// Resume twice: a full journal replay, same result, zero stub calls.
	logLen := len(herdertest.ReadLog(t, e.herderDir))
	r2 := e.startChild("resume", runID, "--route", "m=vibe:m1")
	if code := r2.wait(t); code != 0 {
		t.Fatalf("resume 2 exit %d\nstderr:\n%s", code, r2.stderr)
	}
	if strings.TrimSpace(r2.stdout.String()) != out1 {
		t.Errorf("resume 2 stdout %q, want %q", r2.stdout, out1)
	}
	if n := len(herdertest.ReadLog(t, e.herderDir)); n != logLen {
		t.Errorf("resume 2 made %d stub calls, want 0", n-logLen)
	}
	// The saved report holds both turns exactly once.
	reports, err := filepath.Glob(filepath.Join(runDir, "reports", "*.md"))
	if err != nil || len(reports) != 1 {
		t.Fatalf("reports %v, err %v", reports, err)
	}
	data, err := os.ReadFile(reports[0])
	if err != nil {
		t.Fatal(err)
	}
	want := turnOne + "\n\n" + stubReport
	if string(data) != want {
		t.Errorf("saved report\n got: %q\nwant: %q", data, want)
	}
	// One launch per turn: one dispatch, one resume launch (the replayed
	// resume does not launch again), one herder run at attempt 2.
	if n := e.logCount("dispatch"); n != 1 {
		t.Errorf("dispatch invocations %d, want 1", n)
	}
	if n := e.logCount("resume"); n != 2 {
		t.Errorf("resume invocations %d, want 2 (original + byte-identical replay)", n)
	}
	if ids := herdertest.RunIDs(t, e.herderDir); len(ids) != 1 {
		t.Fatalf("herder runs %v, want 1", ids)
	}
	// A direct stub read uses the test's store and no scenario: the default
	// status answer is what this asserts.
	statusCmd := exec.Command(e.stubBin, "--json", "status", "stub-0001", "--repo", e.repo)
	statusCmd.Env = e.stubEnv()
	sc := startChildCmd(t, statusCmd)
	if code := sc.wait(t); code != 0 {
		t.Fatalf("stub status exit %d", code)
	}
	out := sc.stdout.String()
	if !strings.Contains(out, `"observed_attempt":2`) {
		t.Errorf("herder run advanced past attempt 2: %s", out)
	}
	// The journal holds one dispatch line and one settle.
	if d, s := journalCounts(t, runDir); d != 1 || s != 1 {
		t.Errorf("journal %d/%d, want 1 dispatch 1 settle", d, s)
	}
	var settle struct {
		Status string `json:"status"`
	}
	jdata, _ := os.ReadFile(filepath.Join(runDir, "journal.jsonl"))
	for _, ln := range strings.Split(string(jdata), "\n") {
		if strings.Contains(ln, `"type":"settle"`) {
			if err := json.Unmarshal([]byte(ln), &settle); err != nil {
				t.Fatal(err)
			}
		}
	}
	if settle.Status != "ok" {
		t.Errorf("settle status %q, want ok", settle.Status)
	}
}

// TestCLIEditDuringRun: an edit to the reviewed checkout while a run is live
// stops it before its next dispatch.
func TestCLIEditDuringRun(t *testing.T) {
	fifo := herdertest.Mkfifo(t, t.TempDir(), "gate")
	e := newCLIEnv(t, herdertest.Scenario{Rules: []herdertest.Rule{
		{Cmd: "wait", Match: map[string]string{"run": "stub-0001"}, Fifo: fifo, SetState: "finished", SetReport: stubReport},
		finishedWaitRule(),
	}})
	script := e.writeScript("two.star", `def main():
    a = agent("one", model="m1")
    b = agent("two", model="m2")
    return [a, b]
`)
	c := e.startChild("run", script, "--repo", e.repo, "--route", "m1=vibe:v1", "--route", "m2=codex:c2")
	e.waitLogAtLeast("wait", 1)
	// Edit the checkout while the run is live.
	if err := os.WriteFile(filepath.Join(e.repo, "file.txt"), []byte("edited\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	herdertest.ReleaseFifo(t, fifo)
	if code := c.wait(t); code != 1 {
		t.Fatalf("exit %d, want 1\nstderr:\n%s", code, c.stderr)
	}
	if !strings.Contains(c.stderr.String(), "checkout") {
		t.Errorf("stderr %q, want a checkout-change error", c.stderr)
	}
	if n := e.logCount("dispatch"); n != 1 {
		t.Errorf("dispatch invocations %d, want 1 (stopped before the next dispatch)", n)
	}
	if d, s := journalCounts(t, e.runDir()); d != 1 || s != 0 {
		t.Errorf("journal %d/%d, want the attempt open", d, s)
	}
}

// TestWaitOrphansUnit: the orphan gate refuses when a mutator outlives the
// bound, announces the wait on stderr, never waits on or signals a process
// the recorded metadata excludes, and ignores a herder op it does not know.
func TestWaitOrphansUnit(t *testing.T) {
	stubBin := herdertest.BuildStub(t)
	stateDir := t.TempDir()

	startStub := func(t *testing.T, scenario herdertest.Scenario, args ...string) (*child, time.Time) {
		t.Helper()
		scPath := herdertest.WriteScenario(t, t.TempDir(), scenario)
		cmd := exec.Command(stubBin, args...)
		cmd.Env = append(stripGit(filterEnv(os.Environ(), "HERDER_STATE_DIR", "DROVER_STUB_SCENARIO", "DROVER_STUB_FIFO_SELF_TIMEOUT")),
			"HERDER_STATE_DIR="+stateDir, "DROVER_STUB_SCENARIO="+scPath)
		cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
		started := time.Now()
		return startChildCmd(t, cmd), started
	}
	// orphanMeta records a killed drover whose herder children are c's group;
	// started was captured before c started, so c's processes pass the filter.
	orphanMeta := func(t *testing.T, c *child, started time.Time) *meta {
		t.Helper()
		boot, err := proc.BootID()
		if err != nil {
			t.Fatal(err)
		}
		pgid, err := syscall.Getpgid(c.cmd.Process.Pid)
		if err != nil {
			t.Fatal(err)
		}
		return &meta{PGID: pgid, BootID: boot, Started: started.UTC().Format(time.RFC3339Nano), HerderBin: stubBin}
	}

	for _, tc := range []struct {
		op   string
		code int
	}{{"dispatch", 0}, {"resume", 1}, {"stop", 1}} {
		t.Run("refuses while a "+tc.op+" mutator outlives the bound", func(t *testing.T) {
			fifo := herdertest.Mkfifo(t, t.TempDir(), "gate")
			args := []string{"--json", tc.op, "--repo", "/repo"}
			if tc.op == "dispatch" {
				brief := filepath.Join(t.TempDir(), "b.md")
				mustWrite(t, brief, []byte("brief"))
				args = append(args, "--brief", brief, "--request-id", "r:1")
			}
			c, started := startStub(t, herdertest.Scenario{Rules: []herdertest.Rule{{Cmd: tc.op, Fifo: fifo}}}, args...)
			var buf strings.Builder
			err := handleOrphans(orphanMeta(t, c, started), 300*time.Millisecond, &buf)
			if err == nil || !strings.Contains(err.Error(), "refusing to resume") {
				t.Fatalf("got %v, want a refusal", err)
			}
			if want := "drover: waiting up to 300ms for 1 herder mutator process(es) of the killed drover to exit\n"; buf.String() != want {
				t.Errorf("gate line %q, want exactly %q (announced once)", buf.String(), want)
			}
			herdertest.ReleaseFifo(t, fifo)
			if code := c.wait(t); code != tc.code {
				t.Errorf("released mutator exit %d, want %d", code, tc.code)
			}
		})
	}

	t.Run("ignores an unknown herder op", func(t *testing.T) {
		// An argv that is exactly the recorded binary with --json and an op
		// drover does not know is neither waited for nor signalled: the gate
		// returns at once and the process exits cleanly once released.
		exit0 := 0
		fifo := herdertest.Mkfifo(t, t.TempDir(), "gate")
		c, started := startStub(t, herdertest.Scenario{Rules: []herdertest.Rule{
			{Cmd: "frobnicate", Fifo: fifo, Envelope: json.RawMessage(`{"ok":true,"data":null,"error":null}`), Exit: &exit0},
		}}, "--json", "frobnicate")
		// Hold the FIFO's write end open so the child stays blocked in its
		// read: the gate then lists a fully exec'd process with its herder
		// argv, and the row cannot pass because the child was not visible yet.
		var w *os.File
		waitForCondition(t, "the unknown-op child to block on the FIFO", func() bool {
			f, err := os.OpenFile(fifo, os.O_WRONLY|syscall.O_NONBLOCK, 0)
			if err != nil {
				return false
			}
			w = f
			return true
		})
		defer w.Close()
		var buf strings.Builder
		if err := handleOrphans(orphanMeta(t, c, started), 2*time.Second, &buf); err != nil {
			t.Fatalf("handleOrphans: %v", err)
		}
		if buf.Len() != 0 {
			t.Errorf("gate waited on an unknown op: %q", buf.String())
		}
		herdertest.ReleaseFifo(t, fifo)
		if code := c.wait(t); code != 0 {
			t.Errorf("child exit %d, want 0 (never signalled)", code)
		}
	})

	t.Run("ignores a herder child started before the recorded start", func(t *testing.T) {
		fifo := herdertest.Mkfifo(t, t.TempDir(), "gate")
		brief := filepath.Join(t.TempDir(), "b.md")
		mustWrite(t, brief, []byte("brief"))
		c, started := startStub(t, herdertest.Scenario{Rules: []herdertest.Rule{{Cmd: "dispatch", Fifo: fifo}}},
			"--json", "dispatch", "--repo", "/repo", "--brief", brief, "--request-id", "r:1")
		m := orphanMeta(t, c, started)
		// A recorded start after the child's own start excludes it: the gate
		// neither waits for it nor signals it.
		m.Started = time.Now().Add(time.Second).UTC().Format(time.RFC3339Nano)
		var buf strings.Builder
		if err := handleOrphans(m, 300*time.Millisecond, &buf); err != nil {
			t.Fatalf("handleOrphans: %v", err)
		}
		if buf.Len() != 0 {
			t.Errorf("gate waited on an earlier child: %q", buf.String())
		}
		herdertest.ReleaseFifo(t, fifo)
		if code := c.wait(t); code != 0 {
			t.Errorf("child exit %d, want 0 (never signalled)", code)
		}
	})

	t.Run("ignores a different boot ID", func(t *testing.T) {
		// A recorded boot ID that is not this machine's means nothing from
		// the killed drover survived: the gate returns at once, waiting for
		// and signalling nothing. The child is held blocked on its FIFO with
		// the write end held open, so the row cannot pass because the child
		// was not visible yet — with the boot check disabled the gate would
		// see the mutator and refuse.
		fifo := herdertest.Mkfifo(t, t.TempDir(), "gate")
		brief := filepath.Join(t.TempDir(), "b.md")
		mustWrite(t, brief, []byte("brief"))
		c, started := startStub(t, herdertest.Scenario{Rules: []herdertest.Rule{{Cmd: "dispatch", Fifo: fifo}}},
			"--json", "dispatch", "--repo", "/repo", "--brief", brief, "--request-id", "r:1")
		var w *os.File
		waitForCondition(t, "the child to block on the FIFO", func() bool {
			f, err := os.OpenFile(fifo, os.O_WRONLY|syscall.O_NONBLOCK, 0)
			if err != nil {
				return false
			}
			w = f
			return true
		})
		defer w.Close()
		m := orphanMeta(t, c, started)
		m.BootID = "another-boot"
		var buf strings.Builder
		if err := handleOrphans(m, 300*time.Millisecond, &buf); err != nil {
			t.Fatalf("handleOrphans: %v", err)
		}
		if buf.Len() != 0 {
			t.Errorf("gate waited on a different boot ID: %q", buf.String())
		}
		herdertest.ReleaseFifo(t, fifo)
		if code := c.wait(t); code != 0 {
			t.Errorf("child exit %d, want 0 (never signalled)", code)
		}
	})

	t.Run("terminates a stale observer by signal", func(t *testing.T) {
		fifo := herdertest.Mkfifo(t, t.TempDir(), "gate")
		c, started := startStub(t, herdertest.Scenario{Rules: []herdertest.Rule{
			{Cmd: "wait", Fifo: fifo},
		}}, "--json", "wait", "stub-0001", "--repo", "/repo", "--timeout", "30")
		// The observer reached the FIFO: a non-blocking writer open succeeds
		// only while a reader is blocked in open(). Hold the fd so its read
		// stays blocked until the gate terminates it.
		var w *os.File
		waitForCondition(t, "the observer to block on the FIFO", func() bool {
			f, err := os.OpenFile(fifo, os.O_WRONLY|syscall.O_NONBLOCK, 0)
			if err != nil {
				return false
			}
			w = f
			return true
		})
		defer w.Close()
		if err := handleOrphans(orphanMeta(t, c, started), 5*time.Second, io.Discard); err != nil {
			t.Fatalf("handleOrphans: %v", err)
		}
		c.join(t, 5*time.Second)
		ee, ok := c.err.(*exec.ExitError)
		if !ok {
			t.Fatalf("observer exit %v, want a signal death", c.err)
		}
		ws := ee.Sys().(syscall.WaitStatus)
		if !ws.Signaled() {
			t.Fatalf("observer exit %v, want a signal death", c.err)
		}
		if sig := ws.Signal(); sig != syscall.SIGTERM && sig != syscall.SIGKILL {
			t.Errorf("observer died by %v, want the terminate signal", sig)
		}
	})
}

// TestWaitOrphansLeavesUnrelated: a process in the recorded group that fails
// the herder argv checks is never signalled. Each row's child waits for one
// line on stdin and then exits 0; after waitOrphans the test releases it and
// requires a bounded, clean wait — a signal death fails the test.
func TestWaitOrphansLeavesUnrelated(t *testing.T) {
	stubBin := herdertest.BuildStub(t)
	for _, tc := range []struct {
		name string
		argv func(bin string) []string
	}{
		{"not the herder binary", func(string) []string {
			return []string{"/bin/sh", "-c", "read line"}
		}},
		{"shell mentioning the binary", func(bin string) []string {
			return []string{"/bin/sh", "-c", "read ignored", bin, "--json", "wait"}
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			argv := tc.argv(stubBin)
			cmd := exec.Command(argv[0], argv[1:]...)
			stdin, err := cmd.StdinPipe()
			if err != nil {
				t.Fatal(err)
			}
			cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
			started := time.Now()
			c := startChildCmd(t, cmd)
			pgid, err := syscall.Getpgid(cmd.Process.Pid)
			if err != nil {
				t.Fatal(err)
			}
			if err := waitOrphans(pgid, started, stubBin, 2*time.Second, io.Discard); err != nil {
				t.Fatalf("waitOrphans: %v", err)
			}
			if _, err := stdin.Write([]byte("go\n")); err != nil {
				t.Fatal(err)
			}
			stdin.Close()
			c.join(t, 5*time.Second)
			if c.err != nil {
				t.Errorf("child exit %v, want a clean exit 0 (it was signalled)", c.err)
			}
		})
	}
}

// TestCLIDeadlinePreservedAcrossResume: meta.json stores the deadline
// exactly, so a subsecond deadline survives a crash: both waits of the same
// journaled attempt log the same rounded-up timeout, never the 30-minute
// default.
func TestCLIDeadlinePreservedAcrossResume(t *testing.T) {
	fifo := herdertest.Mkfifo(t, t.TempDir(), "gate")
	e := newCLIEnv(t, herdertest.Scenario{Rules: []herdertest.Rule{
		{Cmd: "wait", Limit: 1, Fifo: fifo},
		finishedWaitRule(),
	}})
	script := e.writeScript("one.star", oneAgentScript)
	c := e.startChild("run", script, "--repo", e.repo, "--route", "m=vibe:m1", "--deadline", "500ms")
	e.waitLogAtLeast("wait", 1)
	if m := e.readMeta(t, e.runDir()); m["deadline"] != "500ms" {
		t.Fatalf("meta deadline %v, want the exact \"500ms\"", m["deadline"])
	}
	c.kill(t)
	runID := runIDFrom(t, c.stderr.String())
	// The resume ends the stale blocked wait as an orphan observer, replays
	// the dispatch and runs its own wait; the FIFO rule is spent, so the
	// finished rule answers and no release is needed.
	rc := e.startChild("resume", runID)
	e.waitLogAtLeast("wait", 2)
	if code := rc.wait(t); code != 0 {
		t.Fatalf("resume exit %d\nstderr:\n%s", code, rc.stderr)
	}
	var timeouts []string
	for _, entry := range herdertest.ReadLog(t, e.herderDir) {
		if entry.Command() == "wait" {
			timeouts = append(timeouts, entry.Flag("timeout"))
		}
	}
	if len(timeouts) != 2 || timeouts[0] != "1" || timeouts[1] != "1" {
		t.Errorf("wait timeouts %v, want [1 1] (the exact 500ms deadline rounded up, not the 30m default)", timeouts)
	}
}

// TestCLIArgsJSONReadFailure: resume fails when args.json cannot be read; it
// never substitutes {}, which would run different work under the same run.
// With the bytes restored, the resume replays the original inputs.
func TestCLIArgsJSONReadFailure(t *testing.T) {
	fifo := herdertest.Mkfifo(t, t.TempDir(), "gate")
	e := newCLIEnv(t, herdertest.Scenario{Rules: []herdertest.Rule{
		{Cmd: "wait", Limit: 1, Fifo: fifo},
		finishedWaitRule(),
	}})
	argsPath := filepath.Join(t.TempDir(), "args.json")
	if err := os.WriteFile(argsPath, []byte(`{"prompt": "original prompt"}`), 0o644); err != nil {
		t.Fatal(err)
	}
	script := e.writeScript("one.star", `def main():
    return agent(args.get("prompt", "review"), model="m", schema=`+testSchema+`)
`)
	c := e.startChild("run", script, "--repo", e.repo, "--route", "m=vibe:m1", "--args", argsPath)
	e.waitLogAtLeast("wait", 1)
	c.kill(t)
	runID := runIDFrom(t, c.stderr.String())
	runDir := filepath.Join(e.stateDir, "runs", runID)
	// The stored script's identity is checked before anything runs: alter it.
	storedScript := filepath.Join(runDir, "script")
	savedScript := mustRead(t, storedScript)
	mustWrite(t, storedScript, []byte("def main():\n    return 2\n"))
	journalBefore := string(mustRead(t, filepath.Join(runDir, "journal.jsonl")))
	before := e.logCount("dispatch")
	_, stderr, code := e.run("resume", runID)
	if code != 1 || !strings.Contains(stderr, "hash differs") {
		t.Fatalf("resume exit %d stderr %q, want the script-hash refusal", code, stderr)
	}
	if n := e.logCount("dispatch") - before; n != 0 {
		t.Errorf("dispatched %d calls despite the altered script", n)
	}
	if after := string(mustRead(t, filepath.Join(runDir, "journal.jsonl"))); after != journalBefore {
		t.Errorf("journal changed despite the script-hash refusal")
	}
	mustWrite(t, storedScript, savedScript)
	storedArgs := filepath.Join(runDir, "args.json")
	saved, err := os.ReadFile(storedArgs)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(storedArgs); err != nil {
		t.Fatal(err)
	}
	before = e.logCount("dispatch")
	_, stderr, code = e.run("resume", runID)
	if code != 1 || !strings.Contains(stderr, "reading stored args") {
		t.Fatalf("resume exit %d stderr %q, want exit 1 with a stored-args read error", code, stderr)
	}
	if n := e.logCount("dispatch") - before; n != 0 {
		t.Errorf("resume dispatched %d calls despite the unreadable args.json", n)
	}
	// Restore the bytes: the resume replays the original prompt's key.
	if err := os.WriteFile(storedArgs, saved, 0o644); err != nil {
		t.Fatal(err)
	}
	herdertest.ReleaseFifo(t, fifo)
	stdout, stderr, code := e.run("resume", runID)
	if code != 0 {
		t.Fatalf("resume after restore exit %d\n%s", code, stderr)
	}
	if !strings.Contains(stdout, "approve") {
		t.Errorf("resume stdout %q", stdout)
	}
	if ids := herdertest.RunIDs(t, e.herderDir); len(ids) != 1 {
		t.Errorf("herder runs %v, want 1 (the replay reused the receipt)", ids)
	}
}

// TestCLICancelOnSuccess: a SIGINT observed when the engine returns
// successfully still exits 130. The script does only script-side work (no
// agent call checks the context), so the engine finishes normally under a
// cancelled context.
func TestCLICancelOnSuccess(t *testing.T) {
	e := newCLIEnv(t, herdertest.Scenario{})
	script := e.writeScript("loop.star", `def main():
    s = ""
    for i in range(30000):
        s += "xxxxxxxxxx"
        log(i)
    return 1
`)
	c := e.startChild("run", script, "--repo", e.repo)
	// Wait until the loop is well under way, then interrupt. The engine has
	// no agent call to notice the cancellation, so it returns success.
	waitForCondition(t, "the script loop to reach log 5000", func() bool {
		return strings.Contains(c.stderr.String(), "log: 5000\n")
	})
	c.sigintGroup(t)
	if code := c.wait(t); code != 130 {
		t.Fatalf("exit %d, want 130\nstderr:\n%s", code, c.stderr)
	}
	if !strings.Contains(c.stderr.String(), "interrupted") {
		t.Errorf("stderr %q, want the interrupt report", c.stderr)
	}
}

// TestCLIInterruptKeepsErrorCause: when an interrupt lands after a real
// workflow error, drover prints the error before the pause guidance. The
// script loops (script-side work never checks the context), so the SIGINT is
// processed during the loop; the call after it fails to resolve its dynamic
// model — a real error under a cancelled context.
func TestCLIInterruptKeepsErrorCause(t *testing.T) {
	e := newCLIEnv(t, herdertest.Scenario{})
	script := e.writeScript("loop.star", `def main():
    s = ""
    for i in range(30000):
        s += "xxxxxxxxxx"
        log(i)
    m = "nonexistent"
    return agent("review", model=m)
`)
	c := e.startChild("run", script, "--repo", e.repo)
	waitForCondition(t, "the script loop to reach log 5000", func() bool {
		return strings.Contains(c.stderr.String(), "log: 5000\n")
	})
	c.sigintGroup(t)
	if code := c.wait(t); code != 130 {
		t.Fatalf("exit %d, want 130\nstderr:\n%s", code, c.stderr)
	}
	stderr := c.stderr.String()
	errAt := strings.Index(stderr, "cannot resolve model")
	guideAt := strings.Index(stderr, "drover: interrupted")
	if errAt < 0 {
		t.Errorf("stderr %q, want the workflow error printed", stderr)
	}
	if guideAt < 0 {
		t.Errorf("stderr %q, want the pause guidance", stderr)
	}
	if errAt >= 0 && guideAt >= 0 && errAt > guideAt {
		t.Errorf("stderr %q, want the error before the pause guidance", stderr)
	}
}

// TestCLICanonicalRepoRecorded: the run records the canonical checkout
// (symlinks resolved) and every herder call uses it, whatever path the
// invocation passed; resume uses the recorded repo.
func TestCLICanonicalRepoRecorded(t *testing.T) {
	e := newCLIEnv(t, herdertest.Scenario{Rules: []herdertest.Rule{finishedWaitRule()}})
	link := filepath.Join(t.TempDir(), "repo-link")
	if err := os.Symlink(e.repo, link); err != nil {
		t.Fatal(err)
	}
	script := e.writeScript("one.star", oneAgentScript)
	_, stderr, code := e.run("run", script, "--repo", link, "--route", "m=vibe:m1")
	if code != 0 {
		t.Fatalf("run exit %d\n%s", code, stderr)
	}
	canonical, err := filepath.EvalSymlinks(e.repo)
	if err != nil {
		t.Fatal(err)
	}
	m := e.readMeta(t, e.runDir())
	if m["repo"] != canonical {
		t.Errorf("meta repo %v, want the canonical %q", m["repo"], canonical)
	}
	for _, entry := range herdertest.ReadLog(t, e.herderDir) {
		if entry.Command() == "dispatch" && entry.Flag("repo") != canonical {
			t.Errorf("dispatch --repo %q, want the canonical %q", entry.Flag("repo"), canonical)
		}
	}
	// Resume takes no --repo: it uses the recorded canonical checkout.
	runID := e.runs()[0]
	if _, stderr, code := e.run("resume", runID); code != 0 {
		t.Fatalf("resume exit %d\n%s", code, stderr)
	}
}

// TestCLIRelativeRepoCanonical: a relative --repo is recorded absolute and
// canonical, every herder argv carries it absolute, and a resume from another
// working directory re-attaches the open attempt under its single receipt.
func TestCLIRelativeRepoCanonical(t *testing.T) {
	e := newCLIEnv(t, herdertest.Scenario{Rules: []herdertest.Rule{
		{Cmd: "wait", Limit: 1, Crash: 70},
		finishedWaitRule(),
	}})
	script := e.writeScript("one.star", oneAgentScript)
	cwd1 := t.TempDir()
	rel, err := filepath.Rel(cwd1, e.repo)
	if err != nil {
		t.Fatal(err)
	}
	// The first wait crashes: the attempt stays open, exit 1.
	c := e.startChildDir(cwd1, "run", script, "--repo", rel, "--route", "m=vibe:m1")
	if code := c.wait(t); code != 1 {
		t.Fatalf("run exit %d, want 1 (the first wait crashes)\nstderr:\n%s", code, c.stderr)
	}
	canonical, err := filepath.EvalSymlinks(e.repo)
	if err != nil {
		t.Fatal(err)
	}
	if m := e.readMeta(t, e.runDir()); m["repo"] != canonical {
		t.Errorf("meta repo %v, want the absolute canonical %q", m["repo"], canonical)
	}
	for _, entry := range herdertest.ReadLog(t, e.herderDir) {
		if repo := entry.Flag("repo"); !filepath.IsAbs(repo) {
			t.Errorf("%s --repo %q, want an absolute path", entry.Command(), repo)
		}
	}
	if n := herdertest.ReceiptCount(t, e.herderDir); n != 1 {
		t.Fatalf("receipts %d, want 1", n)
	}
	// Resume from a different working directory: the open attempt re-attaches
	// under its receipt; no second launch.
	rc := e.startChildDir(t.TempDir(), "resume", runIDFrom(t, c.stderr.String()))
	if code := rc.wait(t); code != 0 {
		t.Fatalf("resume exit %d\nstderr:\n%s", code, rc.stderr)
	}
	if !strings.Contains(rc.stdout.String(), `"approve"`) {
		t.Errorf("resume stdout %q", rc.stdout)
	}
	if n := herdertest.ReceiptCount(t, e.herderDir); n != 1 {
		t.Errorf("receipts after resume %d, want 1 (replay, no second launch)", n)
	}
	if ids := herdertest.RunIDs(t, e.herderDir); len(ids) != 1 {
		t.Errorf("herder runs %v, want 1", ids)
	}
}

// TestCLIRecordedStoreRootOnResume: every herder command of a run runs with
// HERDER_STATE_DIR set to the recorded root, even when the resume's ambient
// environment points at a different store — the no-duplicate guarantee keys
// on the store, not the shell. The recorded root is physical, so retargeting
// a symlink in its spelling cannot reach a second store either.
func TestCLIRecordedStoreRootOnResume(t *testing.T) {
	runWithRoot := func(t *testing.T, e *cliEnv, root string, args ...string) *child {
		t.Helper()
		cmd := e.cmd(args...)
		cmd.Env = append(filterEnv(e.env(), "HERDER_STATE_DIR"), "HERDER_STATE_DIR="+root)
		return startChildCmd(t, cmd)
	}
	t.Run("ambient override", func(t *testing.T) {
		fifo := herdertest.Mkfifo(t, t.TempDir(), "gate")
		e := newCLIEnv(t, herdertest.Scenario{Rules: []herdertest.Rule{
			{Cmd: "wait", Limit: 1, Fifo: fifo}, finishedWaitRule()}})
		c := e.startChild("run", e.writeScript("one.star", oneAgentScript), "--repo", e.repo, "--route", "m=vibe:m1")
		e.waitLogAtLeast("wait", 1)
		c.kill(t)
		otherDir := t.TempDir()
		rc := runWithRoot(t, e, otherDir, "resume", runIDFrom(t, c.stderr.String()))
		if code := rc.wait(t); code != 0 {
			t.Fatalf("resume exit %d\nstderr:\n%s", code, rc.stderr)
		}
		if n := len(herdertest.ReadLog(t, otherDir)); n != 0 {
			t.Errorf("ambient store got %d calls, want 0", n)
		}
		if n := e.logCount("dispatch"); n != 2 {
			t.Errorf("recorded store saw %d dispatches, want 2", n)
		}
		if ids := herdertest.RunIDs(t, e.herderDir); len(ids) != 1 {
			t.Errorf("runs %v, want 1 (receipt replay)", ids)
		}
	})
	t.Run("retargeted symlink", func(t *testing.T) {
		e := newCLIEnv(t, herdertest.Scenario{Rules: []herdertest.Rule{
			{Cmd: "wait", Limit: 1, Crash: 70}, finishedWaitRule()}})
		root := t.TempDir()
		storeA, storeB := filepath.Join(root, "a"), filepath.Join(root, "b")
		mustMkdir(t, storeA)
		mustMkdir(t, storeB)
		link := filepath.Join(root, "current")
		if err := os.Symlink(storeA, link); err != nil {
			t.Fatal(err)
		}
		// The first wait crashes, leaving the attempt open.
		c := runWithRoot(t, e, link, "run", e.writeScript("one.star", oneAgentScript), "--repo", e.repo, "--route", "m=vibe:m1")
		if code := c.wait(t); code != 1 {
			t.Fatalf("run exit %d, want 1 (crashed wait)\n%s", code, c.stderr)
		}
		runID := runIDFrom(t, c.stderr.String())
		if err := os.Remove(link); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(storeB, link); err != nil {
			t.Fatal(err)
		}
		rc := runWithRoot(t, e, link, "resume", runID)
		if code := rc.wait(t); code != 0 {
			t.Fatalf("resume exit %d\nstderr:\n%s", code, rc.stderr)
		}
		if n := len(herdertest.ReadLog(t, storeB)); n != 0 {
			t.Errorf("retargeted store got %d calls, want 0", n)
		}
		if ids := herdertest.RunIDs(t, storeA); len(ids) != 1 {
			t.Errorf("store A runs %v, want 1", ids)
		}
	})
}

// TestCLIPhysicalStateRoot: DROVER_STATE_DIR resolves to a physical path —
// the longest existing prefix with symlinks evaluated, then the missing
// suffix — so link/../data lands under the link's target, not the lexical
// parent, and a later invocation with the same value reads the run back.
func TestCLIPhysicalStateRoot(t *testing.T) {
	e := newCLIEnv(t, herdertest.Scenario{Rules: []herdertest.Rule{finishedWaitRule()}})
	root := t.TempDir()
	mustMkdir(t, filepath.Join(root, "local", "target"))
	link := filepath.Join(root, "link")
	if err := os.Symlink(filepath.Join(root, "local", "target"), link); err != nil {
		t.Fatal(err)
	}
	// link/.. is <root>/local through the kernel, <root> lexically; data is
	// the not-yet-created suffix.
	env := append(filterEnv(e.env(), "DROVER_STATE_DIR"), "DROVER_STATE_DIR="+link+"/../data")
	cmd := e.cmd("run", e.writeScript("one.star", oneAgentScript), "--repo", e.repo, "--route", "m=vibe:m1")
	cmd.Env = env
	c := startChildCmd(t, cmd)
	if code := c.wait(t); code != 0 {
		t.Fatalf("run exit %d\nstderr:\n%s", code, c.stderr)
	}
	runID := runIDFrom(t, c.stderr.String())
	if _, err := os.Stat(filepath.Join(root, "local", "data", "runs", runID, "meta.json")); err != nil {
		t.Errorf("meta.json not under the link target: %v", err)
	}
	scmd := e.cmd("status", runID)
	scmd.Env = env
	if code := startChildCmd(t, scmd).wait(t); code != 0 {
		t.Errorf("status exit %d", code)
	}
}

// TestCLIHerderStateDirMadeAbsolute: a relative HERDER_STATE_DIR is recorded
// as an absolute path, resolved against the run's working directory.
func TestCLIHerderStateDirMadeAbsolute(t *testing.T) {
	e := newCLIEnv(t, herdertest.Scenario{Rules: []herdertest.Rule{finishedWaitRule()}})
	script := e.writeScript("one.star", oneAgentScript)
	cmd := e.cmd("run", script, "--repo", e.repo, "--route", "m=vibe:m1")
	cmd.Dir = e.work
	cmd.Env = append(filterEnv(e.env(), "HERDER_STATE_DIR"), "HERDER_STATE_DIR=relstore")
	c := startChildCmd(t, cmd)
	if code := c.wait(t); code != 0 {
		t.Fatalf("run exit %d\nstderr:\n%s", code, c.stderr)
	}
	m := e.readMeta(t, e.runDir())
	dir, _ := m["herder_state_dir"].(string)
	if !filepath.IsAbs(dir) {
		t.Fatalf("meta herder_state_dir %q, want an absolute path", dir)
	}
	// The kernel resolves the working directory, so compare canonical paths.
	workCanon, err := filepath.EvalSymlinks(e.work)
	if err != nil {
		t.Fatal(err)
	}
	if want := filepath.Join(workCanon, "relstore"); dir != want {
		t.Errorf("meta herder_state_dir %q, want %q", dir, want)
	}
}
