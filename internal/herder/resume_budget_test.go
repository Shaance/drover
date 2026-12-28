package herder

import (
	"context"
	"encoding/json"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Shaance/drover/internal/engine"
	"github.com/Shaance/drover/internal/herdertest"
)

// resumeBudgetScript is one schema call whose first report fails validation,
// so the engine's corrective path runs end to end on the herder backend.
const resumeBudgetScript = `def main():
    return agent("review this code", model="m", label="a", schema={"type": "object", "properties": {"verdict": {"type": "string"}}})
`

const turnOneInvalid = "turn one without a json block"

// turnOneUsage is the first turn's reported spend: 60 tokens.
var turnOneUsage = []herdertest.AttemptUsage{{Attempt: 1, InputTokens: i64(60), OutputTokens: i64(0)}}

// TestResumeTurn1WithoutHerderReceiptRefused: a saved turn-1 record whose
// corrective request herder never accepted must not bypass budget admission.
// On a resume with an exhausted budget (60 spent against --max-tokens 50) the
// correction is refused by the budget and no corrective request is sent.
func TestResumeTurn1WithoutHerderReceiptRefused(t *testing.T) {
	t.Parallel()

	runDir := t.TempDir()
	exit1 := 1
	lost := json.RawMessage(`{"ok":false,"data":null,"error":"reply lost"}`)
	sc := herdertest.Scenario{Rules: []herdertest.Rule{
		{Cmd: "wait", Limit: 1, SetState: "finished", SetReport: turnOneInvalid, AttemptUsage: turnOneUsage},
		// Every corrective send fails before herder accepts it: no receipt,
		// no turn advance — the turn-1 record alone stays on disk.
		{Cmd: "resume", Exit: &exit1, Envelope: lost},
	}}
	b, stateDir, _ := newTestBackendAt(t, runDir, sc, nil)
	cfg := engine.Config{RunDir: runDir, WorkDir: t.TempDir(), Exec: b, Routes: fakeResolver{}, MaxTokens: 100}
	if _, err := engine.Run(context.Background(), cfg, []byte(resumeBudgetScript), "test.star", nil); err == nil {
		t.Fatal("run 1 error = nil, want the resume failure to stop the run")
	}
	records, err := filepath.Glob(filepath.Join(runDir, "briefs", "*-turn1.json"))
	if err != nil || len(records) != 1 {
		t.Fatalf("turn-1 records = %v, err %v; want exactly one on disk", records, err)
	}
	logLen := len(herdertest.ReadLog(t, stateDir))
	// Resume with the exhausted budget: the saved record alone must not mark
	// the outcome AlreadyCorrecting, so admission enforces the budget.
	cfg.MaxTokens = 50
	_, err = engine.Run(context.Background(), cfg, []byte(resumeBudgetScript), "test.star", nil)
	if err == nil || !strings.Contains(err.Error(), "refusing the corrective turn") {
		t.Fatalf("resume error = %v, want the corrective turn refused by the budget", err)
	}
	for _, e := range herdertest.ReadLog(t, stateDir)[logLen:] {
		if e.Command() == "resume" {
			t.Errorf("a corrective request was sent despite the exhausted budget")
		}
	}
}

// TestResumeTurn1AfterManualAdvanceRefused: an independent Herder resume that
// advanced the run past the saved first turn under its own request ID (no
// /fix receipt) must not mark the outcome AlreadyCorrecting. On a resume
// with an exhausted budget (60 spent against --max-tokens 50) the correction
// is refused by budget admission and no corrective request is sent.
func TestResumeTurn1AfterManualAdvanceRefused(t *testing.T) {
	t.Parallel()

	runDir := t.TempDir()
	exit1 := 1
	lost := json.RawMessage(`{"ok":false,"data":null,"error":"reply lost"}`)
	sc := herdertest.Scenario{Rules: []herdertest.Rule{
		{Cmd: "wait", Limit: 1, SetState: "finished", SetReport: turnOneInvalid, AttemptUsage: turnOneUsage},
		// Every corrective send fails before herder accepts it: no receipt,
		// no turn advance — the turn-1 record alone stays on disk.
		{Cmd: "resume", Exit: &exit1, Envelope: lost},
	}}
	b, stateDir, _ := newTestBackendAt(t, runDir, sc, nil)
	cfg := engine.Config{RunDir: runDir, WorkDir: t.TempDir(), Exec: b, Routes: fakeResolver{}, MaxTokens: 100}
	if _, err := engine.Run(context.Background(), cfg, []byte(resumeBudgetScript), "test.star", nil); err == nil {
		t.Fatal("run 1 error = nil, want the resume failure to stop the run")
	}
	records, err := filepath.Glob(filepath.Join(runDir, "briefs", "*-turn1.json"))
	if err != nil || len(records) != 1 {
		t.Fatalf("turn-1 records = %v, err %v; want exactly one on disk", records, err)
	}
	// An independent manual resume advances the run to turn 2 under its own
	// request ID: status reports attempt 2 with no /fix receipt.
	runID := herdertest.RunIDs(t, stateDir)[0]
	advanceResume(t, stateDir, runID)
	out, err := runStubStatus(t, stateDir, runID)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out, `"attempt":2`) || !strings.Contains(out, `"manual:2"`) {
		t.Fatalf("status = %s, want attempt 2 advanced under manual:2", out)
	}
	logLen := len(herdertest.ReadLog(t, stateDir))
	// Resume with the exhausted budget: the missing /fix receipt keeps
	// AlreadyCorrecting false, so admission enforces the budget.
	cfg.MaxTokens = 50
	_, err = engine.Run(context.Background(), cfg, []byte(resumeBudgetScript), "test.star", nil)
	if err == nil || !strings.Contains(err.Error(), "refusing the corrective turn") {
		t.Fatalf("resume error = %v, want the corrective turn refused by the budget", err)
	}
	for _, e := range herdertest.ReadLog(t, stateDir)[logLen:] {
		if e.Command() == "resume" {
			t.Errorf("a corrective request was sent despite the exhausted budget")
		}
	}
}

// TestResumeTurn1WithHerderReceiptCollected: a saved turn-1 record whose
// corrective request herder DID accept is collected on resume without
// launching a new turn, even with an exhausted budget — the turn-2 spend is
// already incurred, so no fresh admission may refuse the collection.
func TestResumeTurn1WithHerderReceiptCollected(t *testing.T) {
	t.Parallel()

	runDir := t.TempDir()
	exit1 := 1
	lost := json.RawMessage(`{"ok":false,"data":null,"error":"reply lost"}`)
	sc := herdertest.Scenario{Rules: []herdertest.Rule{
		{Cmd: "wait", Limit: 1, SetState: "finished", SetReport: turnOneInvalid, AttemptUsage: turnOneUsage},
		// The corrective resume is accepted: the stub advances the run to
		// turn 2 and records the request-ID receipt.
		{Cmd: "resume", SetReport: validReport},
		// The post-resume wait fails once: the interruption leaves the
		// attempt open with the corrective turn already launched.
		{Cmd: "wait", Limit: 1, Exit: &exit1, Envelope: lost},
	}}
	b, stateDir, _ := newTestBackendAt(t, runDir, sc, nil)
	cfg := engine.Config{RunDir: runDir, WorkDir: t.TempDir(), Exec: b, Routes: fakeResolver{}, MaxTokens: 100}
	if _, err := engine.Run(context.Background(), cfg, []byte(resumeBudgetScript), "test.star", nil); err == nil {
		t.Fatal("run 1 error = nil, want the interrupted wait to stop the run")
	}
	runID := herdertest.RunIDs(t, stateDir)[0]
	// Resume with the exhausted budget: herder confirms the corrective
	// request owns turn 2, so the engine collects it without admission.
	cfg.MaxTokens = 50
	v, err := engine.Run(context.Background(), cfg, []byte(resumeBudgetScript), "test.star", nil)
	if err != nil {
		t.Fatalf("resume: %v", err)
	}
	var got map[string]string
	if err := json.Unmarshal(v, &got); err != nil {
		t.Fatal(err)
	}
	if got["verdict"] != "approve" {
		t.Fatalf("result %v, want the collected corrective value", got)
	}
	// No new turn was launched: the run is still at turn 2.
	out, err := runStubStatus(t, stateDir, runID)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out, `"attempt":2`) {
		t.Errorf("run advanced past turn 2 (a new turn launched): %s", out)
	}
}
