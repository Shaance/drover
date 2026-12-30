package herder

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Shaance/drover/internal/engine"
	"github.com/Shaance/drover/internal/herdertest"
)

// directRepairScript is one implement() call whose single check fails until
// the repair turn writes src/fix.txt.
const directRepairScript = `def main():
    return implement("edit src", model="m", paths=["src"], checks=["test -f src/fix.txt"], label="a")
`

// directRepairConfig wires the engine to the stub-backed backend with the v4
// repair lifecycle on.
func directRepairConfig(t *testing.T, b *Backend, runDir, head string) engine.Config {
	t.Helper()
	return engine.Config{
		RunDir: runDir, WorkDir: t.TempDir(), BaseSHA: head,
		Exec: b, Routes: fakeResolver{}, DirectRepair: true,
	}
}

// repairScenario scripts a direct call whose turn-1 verify fails and whose
// repair resume fixes the worktree.
func repairScenario(t *testing.T, extra ...herdertest.Rule) herdertest.Scenario {
	t.Helper()
	rules := []herdertest.Rule{
		{Cmd: "dispatch", WorktreeEdits: []herdertest.FileEdit{{Path: "src/new.txt", Content: "hello\n"}}},
		{Cmd: "wait", SetState: "finished"},
	}
	return herdertest.Scenario{Rules: append(rules, extra...)}
}

// TestDirectRepairEngineHappyPath: the engine drives the whole one-turn
// repair: turn-1 verify fails on the real check, the repair resume fixes the
// worktree, turn-2 verify passes and settles ok; a replay makes zero stub
// calls.
func TestDirectRepairEngineHappyPath(t *testing.T) {
	t.Parallel()

	repo, head := newDirectRepo(t)
	stateDir, runDir := t.TempDir(), t.TempDir()
	sc := repairScenario(t, herdertest.Rule{
		Cmd: "resume", SetReport: "fixed\n",
		WorktreeEdits: []herdertest.FileEdit{{Path: "src/fix.txt", Content: "fixed\n"}},
	})
	b := newDirectBackendAt(t, repo, head, runDir, stateDir, sc, nil, 0)
	cfg := directRepairConfig(t, b, runDir, head)
	v, err := engine.Run(context.Background(), cfg, []byte(directRepairScript), "test.star", nil)
	if err != nil {
		t.Fatalf("engine.Run: %v", err)
	}
	var got map[string]any
	if err := json.Unmarshal(v, &got); err != nil {
		t.Fatal(err)
	}
	if got["status"] != "ok" {
		t.Fatalf("result %s, want ok", v)
	}
	if n := countCommands(t, stateDir, "verify"); n != 2 {
		t.Errorf("verify count = %d, want 2 (one per turn)", n)
	}
	if n := countCommands(t, stateDir, "resume"); n != 1 {
		t.Errorf("resume count = %d, want 1", n)
	}
	// A terminal replay makes zero stub calls.
	logLen := len(herdertest.ReadLog(t, stateDir))
	if _, err := engine.Run(context.Background(), cfg, []byte(directRepairScript), "test.star", nil); err != nil {
		t.Fatalf("replay: %v", err)
	}
	if n := len(herdertest.ReadLog(t, stateDir)); n != logLen {
		t.Errorf("replay made %d stub calls, want 0", n-logLen)
	}
}

// TestDirectRepairRecoveryBoundaries covers the three crash windows of the
// repair lifecycle. Each subtest drives the real engine against the stub:
//
//   - a crash after the turn-1 record and the durable turn_usage but before
//     herder accepted the repair resume re-admits the budget, re-sends the
//     exact same resume (saved delta bytes win) and settles ok on turn 2;
//   - a crash after herder reserved turn 2 (the post-resume wait failed)
//     recovers through AlreadyCorrecting with no re-dispatch of turn 1 and no
//     second budget gate;
//   - a crash after herder appended turn 2's verification but before drover
//     settled reuses that verification on recovery, with an empty TreeOID.
func TestDirectRepairRecoveryBoundaries(t *testing.T) {
	t.Parallel()

	t.Run("after turn-1 record before resume", func(t *testing.T) {
		t.Parallel()

		repo, head := newDirectRepo(t)
		stateDir, runDir := t.TempDir(), t.TempDir()
		two := 2
		sc := repairScenario(t,
			herdertest.Rule{Cmd: "resume", Limit: 1, Exit: &two,
				Envelope: json.RawMessage(`{"ok":false,"data":null,"error":"brief rejected"}`)},
			herdertest.Rule{Cmd: "resume", SetReport: "fixed\n",
				WorktreeEdits: []herdertest.FileEdit{{Path: "src/fix.txt", Content: "fixed\n"}}},
		)
		cfg := directRepairConfig(t, newDirectBackendAt(t, repo, head, runDir, stateDir, sc, nil, 0), runDir, head)
		if _, err := engine.Run(context.Background(), cfg, []byte(directRepairScript), "test.star", nil); err == nil {
			t.Fatal("run 1 error = nil, want the rejected repair resume to stop the run")
		}
		key := testKeyOf(t, runDir)
		if _, err := os.Stat(filepath.Join(runDir, "briefs", key16(key)+"-1-turn1.json")); err != nil {
			t.Fatalf("turn-1 record missing after the crash: %v", err)
		}
		if states, err := engine.ReadState(runDir); err != nil || len(states) != 1 || states[0].Status != "" {
			t.Fatalf("states = %+v (err %v), want one open attempt", states, err)
		}
		deltaBefore := mustRead(t, filepath.Join(runDir, "briefs", key16(key)+"-1-fix.md"))
		if _, err := engine.Run(context.Background(), cfg, []byte(directRepairScript), "test.star", nil); err != nil {
			t.Fatalf("resume: %v", err)
		}
		if n := countCommands(t, stateDir, "dispatch"); n != 1 {
			t.Errorf("dispatches = %d, want 1 (turn 1 is never re-dispatched)", n)
		}
		if n := countCommands(t, stateDir, "verify"); n != 2 {
			t.Errorf("verify count = %d, want 2", n)
		}
		if got := mustRead(t, filepath.Join(runDir, "briefs", key16(key)+"-1-fix.md")); string(got) != string(deltaBefore) {
			t.Error("repair delta bytes changed across the recovery; saved bytes must win")
		}
	})

	t.Run("after resume reserved collects via AlreadyCorrecting", func(t *testing.T) {
		t.Parallel()

		repo, head := newDirectRepo(t)
		stateDir, runDir := t.TempDir(), t.TempDir()
		one := 1
		sc := herdertest.Scenario{Rules: []herdertest.Rule{
			{Cmd: "dispatch", WorktreeEdits: []herdertest.FileEdit{{Path: "src/new.txt", Content: "hello\n"}}},
			{Cmd: "wait", Limit: 1, SetState: "finished"},
			// The wait after the repair resume fails once: the attempt stays
			// open with turn 2 reserved.
			{Cmd: "wait", Limit: 1, Exit: &one, Envelope: json.RawMessage(`{"ok":false,"data":null,"error":"reply lost"}`)},
			{Cmd: "wait", SetState: "finished"},
			{Cmd: "resume", SetReport: "fixed\n",
				WorktreeEdits: []herdertest.FileEdit{{Path: "src/fix.txt", Content: "fixed\n"}}},
		}}
		cfg := directRepairConfig(t, newDirectBackendAt(t, repo, head, runDir, stateDir, sc, nil, 0), runDir, head)
		if _, err := engine.Run(context.Background(), cfg, []byte(directRepairScript), "test.star", nil); err == nil {
			t.Fatal("run 1 error = nil, want the interrupted wait to stop the run")
		}
		dispatchBefore, verifyBefore := countCommands(t, stateDir, "dispatch"), countCommands(t, stateDir, "verify")
		if _, err := engine.Run(context.Background(), cfg, []byte(directRepairScript), "test.star", nil); err != nil {
			t.Fatalf("recovery run: %v", err)
		}
		if n := countCommands(t, stateDir, "dispatch"); n != dispatchBefore {
			t.Errorf("dispatches after recovery = %d, want %d (turn 1 never re-dispatched)", n, dispatchBefore)
		}
		if n := countCommands(t, stateDir, "verify"); n <= verifyBefore {
			t.Errorf("verify count = %d, want a fresh turn-2 verify (> %d)", n, verifyBefore)
		}
		if states, err := engine.ReadState(runDir); err != nil || len(states) != 1 || states[0].Status != engine.StatusOK {
			t.Fatalf("states = %+v (err %v), want one ok settle", states, err)
		}
	})

	t.Run("after turn-2 verify reuses it with empty TreeOID", func(t *testing.T) {
		t.Parallel()

		repo, head := newDirectRepo(t)
		stateDir, runDir := t.TempDir(), t.TempDir()
		sc := repairScenario(t, herdertest.Rule{
			Cmd: "resume", SetReport: "fixed\n",
			WorktreeEdits: []herdertest.FileEdit{{Path: "src/fix.txt", Content: "fixed\n"}},
		})
		// Phase 1: the pin drifts once turn 2's verify ran, so the settle
		// fails after herder appended the verification.
		drift := errors.New("drift")
		checkPin := func(context.Context) error {
			n := 0
			for _, e := range readLogRaw(stateDir) {
				if e.Command() == "verify" {
					n++
				}
			}
			if n >= 2 {
				return drift
			}
			return nil
		}
		cfg := directRepairConfig(t, newDirectBackendAt(t, repo, head, runDir, stateDir, sc, checkPin, 0), runDir, head)
		if _, err := engine.Run(context.Background(), cfg, []byte(directRepairScript), "test.star", nil); !errors.Is(err, drift) {
			t.Fatalf("phase 1 err = %v, want the drift error", err)
		}
		if states, rerr := engine.ReadState(runDir); rerr != nil || len(states) != 1 || states[0].Status != "" {
			t.Fatalf("phase 1 states = %+v (err %v), want one open attempt (no settle)", states, rerr)
		}
		verifyBefore := countCommands(t, stateDir, "verify")
		cfg.Exec = newDirectBackendAt(t, repo, head, runDir, stateDir, sc, nil, 0)
		v, err := engine.Run(context.Background(), cfg, []byte(directRepairScript), "test.star", nil)
		if err != nil {
			t.Fatalf("phase 2 engine.Run: %v", err)
		}
		var got struct {
			Status  string `json:"status"`
			ScopeOK bool   `json:"scope_ok"`
		}
		if err := json.Unmarshal(v, &got); err != nil || got.Status != "ok" || !got.ScopeOK {
			t.Fatalf("phase 2 result %s, want ok with scope_ok true", v)
		}
		if n := countCommands(t, stateDir, "verify"); n != verifyBefore {
			t.Errorf("phase 2 verify count = %d, want %d (turn 2's verification is reused)", n, verifyBefore)
		}
		states, err := engine.ReadState(runDir)
		if err != nil {
			t.Fatal(err)
		}
		if len(states) != 1 || states[0].Verify == nil {
			t.Fatalf("states = %+v, want one settle with a verify receipt", states)
		}
		if states[0].Verify.TreeOID != "" {
			t.Errorf("reused turn-2 receipt TreeOID = %q, want empty (fail closed for land)", states[0].Verify.TreeOID)
		}
	})
}

// TestCorrectDirectInFlightDuringResume: an interrupt during the repair
// resume leaves the live run registered so backend.InFlight lists it in the
// Ctrl-C pause message; the settled paths (ok, failed, unresolved) clear it.
func TestCorrectDirectInFlightDuringResume(t *testing.T) {
	t.Parallel()

	repo, head := newDirectRepo(t)
	stateDir, runDir := t.TempDir(), t.TempDir()
	fifo := herdertest.Mkfifo(t, t.TempDir(), "gate")
	one := 1
	sc := herdertest.Scenario{Rules: []herdertest.Rule{
		{Cmd: "dispatch", WorktreeEdits: []herdertest.FileEdit{{Path: "src/new.txt", Content: "hello\n"}}},
		{Cmd: "wait", SetState: "finished"},
		{Cmd: "verify"},
		// The repair resume blocks on the FIFO; the cancel kills the mutator
		// and the reply is an error envelope, so no run ID can be registered
		// from it — only the pre-send prev.RunRef is registered.
		{Cmd: "resume", Fifo: fifo, Exit: &one,
			Envelope: json.RawMessage(`{"ok":false,"data":null,"error":"reply lost"}`)},
	}}
	b := newDirectBackendAt(t, repo, head, runDir, stateDir, sc, nil, 0)
	call := directCall(t, head, 1, "false")
	prev, err := b.RunDirect(context.Background(), call)
	if err != nil {
		t.Fatalf("RunDirect: %v", err)
	}
	if prev.Status() != engine.StatusVerifyFailed {
		t.Fatalf("turn-1 status = %s, want verify_failed", prev.Status())
	}
	err = cancelDuring(t, stateDir, fifo, "resume", true, func(ctx context.Context) error {
		_, err := b.CorrectDirect(ctx, call, prev, "check failed")
		return err
	})
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("CorrectDirect err = %v, want context.Canceled", err)
	}
	if got := b.InFlight(); len(got) != 1 || got[0] != prev.RunRef {
		t.Fatalf("InFlight %v, want the live repair run %s", got, prev.RunRef)
	}
}

// TestCorrectDirectSettledClearsInFlight: a settled repair return (the saved
// turn-1 record wins on a replayed outcome, so no resume is sent) unregisters
// the run it registered before the send.
func TestCorrectDirectSettledClearsInFlight(t *testing.T) {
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
	prev, err := b.RunDirect(context.Background(), call)
	if err != nil {
		t.Fatalf("RunDirect: %v", err)
	}
	if prev.Status() != engine.StatusVerifyFailed {
		t.Fatalf("turn-1 status = %s, want verify_failed", prev.Status())
	}
	if got := b.InFlight(); len(got) != 0 {
		t.Fatalf("InFlight %v after turn 1 settled, want empty", got)
	}
	// The repair turn settles, so the run registered before the send is
	// cleared again.
	out, err := b.CorrectDirect(context.Background(), call, prev, "check failed")
	if err != nil {
		t.Fatalf("CorrectDirect: %v", err)
	}
	if out.Status() != engine.StatusVerifyFailed && out.Status() != engine.StatusOK {
		t.Fatalf("repair status = %s, want a settled status", out.Status())
	}
	if got := b.InFlight(); len(got) != 0 {
		t.Errorf("InFlight %v after a settled return, want empty", got)
	}
}

// TestCorrectDirectDeltaSurvivesCrashBetweenLocalWrites: the delta brief is
// written before the turn-1 record, so a crash after the delta and before the
// resume (the turn-1 record wins recovery and reports no repair outstanding)
// can never lose the <failure_output> block: it is already on disk.
func TestCorrectDirectDeltaSurvivesCrashBetweenLocalWrites(t *testing.T) {
	t.Parallel()

	repo, head := newDirectRepo(t)
	stateDir, runDir := t.TempDir(), t.TempDir()
	two := 2
	sc := herdertest.Scenario{Rules: []herdertest.Rule{
		{Cmd: "dispatch", WorktreeEdits: []herdertest.FileEdit{{Path: "src/new.txt", Content: "hello\n"}}},
		{Cmd: "wait", SetState: "finished"},
		{Cmd: "verify"},
		// The resume is a permanent rejection, so the first run stops with the
		// turn-1 record saved and the delta bytes already durable.
		{Cmd: "resume", Exit: &two,
			Envelope: json.RawMessage(`{"ok":false,"data":null,"error":"brief rejected"}`)},
	}}
	cfg := directRepairConfig(t, newDirectBackendAt(t, repo, head, runDir, stateDir, sc, nil, 0), runDir, head)
	if _, err := engine.Run(context.Background(), cfg, []byte(directRepairScript), "test.star", nil); err == nil {
		t.Fatal("run error = nil, want the rejected repair resume to stop the run")
	}
	key := testKeyOf(t, runDir)
	delta := string(mustRead(t, filepath.Join(runDir, "briefs", key16(key)+"-1-fix.md")))
	if !strings.Contains(delta, "<failure_output>") {
		t.Fatalf("delta brief lost <failure_output> after the crash:\n%s", delta)
	}
}

// TestCorrectDirectDeltaWrittenBeforeTurn1Record: a failed delta write leaves
// no turn-1 record behind, so a crash between the two local writes can never
// present the repair as already sent without its <failure_output> brief.
func TestCorrectDirectDeltaWrittenBeforeTurn1Record(t *testing.T) {
	t.Parallel()

	repo, head := newDirectRepo(t)
	stateDir, runDir := t.TempDir(), t.TempDir()
	b := newDirectBackendAt(t, repo, head, runDir, stateDir, directHappyScenario(), nil, 0)
	call := directCall(t, head, 1, "false")
	prev, err := b.RunDirect(context.Background(), call)
	if err != nil {
		t.Fatalf("RunDirect: %v", err)
	}
	if prev.Status() != engine.StatusVerifyFailed {
		t.Fatalf("turn-1 status = %s, want verify_failed", prev.Status())
	}
	// A directory at the delta path makes the delta write fail.
	deltaPath := filepath.Join(runDir, "briefs", key16(call.Key)+"-1-fix.md")
	if err := os.MkdirAll(deltaPath, 0o755); err != nil {
		t.Fatal(err)
	}
	if _, err := b.CorrectDirect(context.Background(), call, prev, "check failed"); err == nil {
		t.Fatal("CorrectDirect = nil, want the delta write failure")
	}
	if _, err := os.Stat(filepath.Join(runDir, "briefs", key16(call.Key)+"-1-turn1.json")); !os.IsNotExist(err) {
		t.Errorf("turn-1 record exists after the delta write failed (stat err %v); the delta must be written first", err)
	}
}

// testKeyOf returns the one call key journaled in runDir.
func testKeyOf(t *testing.T, runDir string) string {
	t.Helper()
	states, err := engine.ReadState(runDir)
	if err != nil {
		t.Fatalf("ReadState: %v", err)
	}
	if len(states) == 0 {
		t.Fatal("no journaled call in runDir")
	}
	return states[0].Key
}
