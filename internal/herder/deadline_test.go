package herder

import (
	"context"
	"strconv"
	"testing"
	"time"

	"github.com/Shaance/drover/internal/engine"
	"github.com/Shaance/drover/internal/herdertest"
)

// lastWaitTimeout returns the --timeout flag of the last wait in the stub log.
func lastWaitTimeout(t *testing.T, stateDir string) string {
	t.Helper()
	got := waitTimeouts(t, stateDir)
	if len(got) == 0 {
		t.Fatal("no wait in the stub log")
	}
	return got[len(got)-1]
}

// waitTimeouts returns every wait's --timeout in the stub log, in order.
func waitTimeouts(t *testing.T, stateDir string) []string {
	t.Helper()
	var out []string
	for _, e := range herdertest.ReadLog(t, stateDir) {
		if e.Command() == "wait" {
			out = append(out, e.Flag("timeout"))
		}
	}
	return out
}

// TestRunHonorsPerCallDeadline: herder.Run counts its wait from the call's own
// per-call deadline when the script set one, over the configured run default.
// Catches a mutation that keeps reading cfg.Deadline.
func TestRunHonorsPerCallDeadline(t *testing.T) {
	t.Parallel()

	b, stateDir := okBackend(t) // Config.Deadline = 1m
	call := testCall(1)
	call.Deadline = 42 * time.Minute
	if _, err := b.Run(context.Background(), call); err != nil {
		t.Fatal(err)
	}
	if got := lastWaitTimeout(t, stateDir); got != "2520" {
		t.Errorf("wait --timeout %q, want 2520 (42m from the call, not the 1m config)", got)
	}
	// Without a per-call deadline the config value still applies.
	b2, stateDir2 := okBackend(t)
	if _, err := b2.Run(context.Background(), testCall(1)); err != nil {
		t.Fatal(err)
	}
	if got := lastWaitTimeout(t, stateDir2); got != "60" {
		t.Errorf("wait --timeout %q, want 60 (the configured 1m default)", got)
	}
}

// TestCorrectHonorsPerCallDeadline: herder.Correct (the schema corrective
// turn) bounds its wait by the call's remaining budget counted from the
// journaled dispatch time, not a fresh full deadline and not the old hardcoded
// 10m. Catches a mutation that restores the literal 10m or restarts the full
// deadline for the corrective turn.
func TestCorrectHonorsPerCallDeadline(t *testing.T) {
	t.Parallel()

	runDir := t.TempDir()
	b, stateDir, _ := newTestBackendAt(t, runDir, herdertest.Scenario{Rules: []herdertest.Rule{
		finishedWaitOnce("turn one without a json block"),
		{Cmd: "resume", RequireFileGlob: runDir + "/briefs/*-turn1.json", SetReport: validReport},
	}}, nil)
	call := testCall(1)
	call.Deadline = 90 * time.Second
	first := mustRun(t, b, call)
	if first.Status() != engine.StatusOK {
		t.Fatalf("first turn %+v", first)
	}
	// The attempt was dispatched 30s ago, so the corrective turn has only
	// ~60s of the 90s budget left.
	call.DispatchedAt = time.Now().Add(-30 * time.Second)
	if _, err := b.Correct(context.Background(), call, first, "missing fenced json block"); err != nil {
		t.Fatal(err)
	}
	got := waitTimeouts(t, stateDir)
	if len(got) != 2 {
		t.Fatalf("waits = %v, want the initial 90s wait and one corrective wait", got)
	}
	if got[0] != "90" {
		t.Errorf("initial wait --timeout %q, want 90 (the call's own deadline)", got[0])
	}
	assertRemainingBudget(t, "corrective", got[1], 90, 30)
}

// assertRemainingBudget checks a corrective wait's timeout is the deadline
// minus the elapsed dispatch time: within a few seconds of want-wantElapsed,
// and strictly below the full deadline (so a restart-a-full-deadline mutation
// fails).
func assertRemainingBudget(t *testing.T, what, got string, deadlineSecs, elapsedSecs int) {
	t.Helper()
	n, err := strconv.Atoi(got)
	if err != nil {
		t.Fatalf("%s wait --timeout %q is not an integer", what, got)
	}
	want := deadlineSecs - elapsedSecs
	if n > want || n < want-5 {
		t.Errorf("%s wait --timeout %q, want ~%d (the remaining budget, not the full %d)", what, got, want, deadlineSecs)
	}
}

// TestRunDirectHonorsPerCallDeadline: herder.RunDirect waits on the call's own
// per-call deadline, counting down from its journaled dispatch time, rather
// than the configured default.
func TestRunDirectHonorsPerCallDeadline(t *testing.T) {
	t.Parallel()

	repo, head := newDirectRepo(t)
	b, stateDir, _ := newDirectBackend(t, repo, head, directHappyScenario(), nil, 0)
	call := directCall(t, head, 1, "true")
	call.Deadline = 30 * time.Minute
	if _, err := b.RunDirect(context.Background(), call); err != nil {
		t.Fatal(err)
	}
	// The wait counts down from the journaled dispatch time, so it is a second
	// or two under the 30m deadline (never the 1m configured default).
	assertRemainingBudget(t, "direct", lastWaitTimeout(t, stateDir), 1800, 0)
}

// TestCorrectDirectHonorsPerCallDeadline: herder.CorrectDirect (the
// verify-repair turn) waits on the call's remaining budget counted from the
// journaled dispatch time, not a fresh full deadline and not the configured
// default. Catches a mutation that restarts the full deadline for the repair.
func TestCorrectDirectHonorsPerCallDeadline(t *testing.T) {
	t.Parallel()

	repo, head := newDirectRepo(t)
	stateDir, runDir := t.TempDir(), t.TempDir()
	sc := herdertest.Scenario{Rules: []herdertest.Rule{
		{Cmd: "dispatch", WorktreeEdits: []herdertest.FileEdit{{Path: "src/new.txt", Content: "hello\n"}}},
		{Cmd: "wait", SetState: "finished"},
		{Cmd: "verify"},
		{Cmd: "resume", SetState: "finished"},
		{Cmd: "wait", SetState: "finished"},
		{Cmd: "verify"},
	}}
	b := newDirectBackendAt(t, repo, head, runDir, stateDir, sc, nil, 0)
	call := directCall(t, head, 1, "false")
	call.Deadline = 45 * time.Minute
	prev, err := b.RunDirect(context.Background(), call)
	if err != nil {
		t.Fatalf("RunDirect: %v", err)
	}
	if prev.Status() != engine.StatusVerifyFailed {
		t.Fatalf("turn-1 status = %s, want verify_failed", prev.Status())
	}
	// 600s of the 45m budget has elapsed since the journaled dispatch.
	call.DispatchedAt = time.Now().Add(-600 * time.Second)
	if _, err := b.CorrectDirect(context.Background(), call, prev, "check failed"); err != nil {
		t.Fatalf("CorrectDirect: %v", err)
	}
	got := waitTimeouts(t, stateDir)
	if len(got) != 2 {
		t.Fatalf("waits = %v, want the initial wait and one repair wait", got)
	}
	assertRemainingBudget(t, "repair", got[1], 2700, 600)
}
