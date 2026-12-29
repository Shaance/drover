package engine

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

// fakeRepairDirect is a fakeDirect that also implements DirectCorrector, so
// the engine's one-turn verify repair runs against canned turn-2 outcomes.
type fakeRepairDirect struct {
	fakeDirect
	mu           sync.Mutex
	corrOutcomes map[string]DirectOutcome
	corrErrs     map[string]error
	corrCalls    []DirectCall
	corrProblems []string
}

func (f *fakeRepairDirect) CorrectDirect(_ context.Context, call DirectCall, prev DirectOutcome, problem string) (DirectOutcome, error) {
	f.mu.Lock()
	f.corrCalls = append(f.corrCalls, call)
	f.corrProblems = append(f.corrProblems, problem)
	out, ok := f.corrOutcomes[call.Label]
	err := f.corrErrs[call.Label]
	f.mu.Unlock()
	if err != nil {
		return DirectOutcome{}, err
	}
	if !ok {
		return DirectOK("", "run-"+call.Label, "/wt/"+call.Label, VerifyReceipt{Verdict: "pass", ScopeOK: true}), nil
	}
	return out, nil
}

func (f *fakeRepairDirect) numCorrections() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.corrCalls)
}

const oneImplementScript = `def main():
    return implement("do a", model="m", paths=["a"], checks=["make a"], label="a")
`

// failedCheckReceipt is one verify_failed receipt whose scope passed and whose
// single user check failed: the one shape the repair may act on.
func failedCheckReceipt(files ...string) VerifyReceipt {
	return VerifyReceipt{
		Verdict: "fail", ScopeOK: true,
		Checks:       []CheckResult{{Cmd: "make a", ExitCode: intPtr(2), Passed: false}},
		ChangedFiles: files,
	}
}

// TestDirectRepairHappyPath: a scope_ok verify failure runs exactly one
// repair turn, the turn-2 pass settles ok with turn-2's fresh TreeOID, merged
// usage and appended text, and a terminal replay makes zero calls.
func TestDirectRepairHappyPath(t *testing.T) {
	t.Parallel()

	fake := &fakeRepairDirect{
		fakeDirect: fakeDirect{outcomes: map[string]DirectOutcome{
			"a": DirectVerifyFailed("turn one", "run-a", "/wt/a", failedCheckReceipt("a/x.go"), "check failed").
				WithUsage(tokUsage(60, 0)),
		}},
		corrOutcomes: map[string]DirectOutcome{
			"a": DirectOK("turn two", "run-a", "/wt/a", VerifyReceipt{
				Verdict: "pass", ScopeOK: true,
				Checks:       []CheckResult{{Cmd: "make a", ExitCode: intPtr(0), Passed: true}},
				ChangedFiles: []string{"a/x.go"}, TreeOID: "tree-two",
			}).WithUsage(tokUsage(40, 0)),
		},
	}
	cfg := directConfig(t, fake, fakeResolver{})
	cfg.DirectRepair = true
	result, err := runScript(t, cfg, oneImplementScript, "")
	if err != nil {
		t.Fatalf("run: %v", err)
	}
	var got struct {
		Status  string `json:"status"`
		ScopeOK bool   `json:"scope_ok"`
		TreeOID string `json:"tree_oid"`
		Report  string `json:"report_path"`
	}
	if err := json.Unmarshal(result, &got); err != nil {
		t.Fatalf("result %s: %v", result, err)
	}
	if got.Status != "ok" || !got.ScopeOK {
		t.Errorf("result = %s, want ok with scope_ok true", result)
	}
	if !strings.HasPrefix(got.Report, "reports/") {
		t.Errorf("report_path = %q, want the merged report under reports/", got.Report)
	}
	if n := fake.numCorrections(); n != 1 {
		t.Fatalf("repair turns = %d, want exactly 1", n)
	}
	if !strings.Contains(fake.corrProblems[0], "make a (exit 2)") {
		t.Errorf("repair problem = %q, want the failing check and exit code", fake.corrProblems[0])
	}
	// One settle line, carrying turn-2's receipt and the merged spend.
	lines := readJournal(t, cfg.RunDir)
	settles := settlesOf(lines)
	if len(settles) != 1 || settles[0].Status != StatusOK || settles[0].Verify == nil || settles[0].Verify.TreeOID != "tree-two" {
		t.Fatalf("settles = %+v, want one ok settle with turn 2's fresh TreeOID", settles)
	}
	if settles[0].Usage == nil {
		t.Fatal("settle usage = nil, want the merged spend of both turns")
	}
	if n, ok := settles[0].Usage.TotalTokens(); !ok || n != 100 {
		t.Errorf("merged tokens = (%d, %v), want (100, true) (60 + 40)", n, ok)
	}
	// The merged report text appends turn 2's text to turn 1's.
	report, err := readReportFile(cfg.RunDir, settles[0].Report)
	if err != nil {
		t.Fatalf("reading settle report: %v", err)
	}
	if report != "turn one\n\nturn two" {
		t.Errorf("merged report = %q, want turn one then turn two", report)
	}
	// Neither repair-only field is persisted in journal.jsonl.
	for _, forbidden := range []string{"repair_output", "RepairOutput", "already_correcting", "AlreadyCorrecting"} {
		if strings.Contains(readJournalText(t, cfg.RunDir), forbidden) {
			t.Errorf("journal.jsonl carries %q, want neither repair field persisted", forbidden)
		}
	}
	// A terminal replay makes zero executor calls and returns the same dict.
	fake2 := &fakeRepairDirect{}
	cfg.Exec = fake2
	result2, err := runScript(t, cfg, oneImplementScript, "")
	if err != nil {
		t.Fatalf("replay: %v", err)
	}
	if n := fake2.numDirects(); n != 0 {
		t.Errorf("replay direct calls = %d, want 0", n)
	}
	if n := fake2.numCorrections(); n != 0 {
		t.Errorf("replay repair turns = %d, want 0", n)
	}
	if string(result) != string(result2) {
		t.Errorf("replay result differs:\n run1: %s\nresume: %s", result, result2)
	}
}

// TestDirectRepairNeverTriggers: every non-triggering shape settles
// verify_failed terminal with zero repair turns — a scope violation, a verify
// timeout, no runnable worktree, no failing user check, and DirectRepair off.
func TestDirectRepairNeverTriggers(t *testing.T) {
	t.Parallel()

	failing := []CheckResult{{Cmd: "make a", ExitCode: intPtr(1), Passed: false}}
	for _, tc := range []struct {
		name          string
		repairEnabled bool
		out           DirectOutcome
	}{
		{"scope violation", true, DirectVerifyFailed("", "run-a", "/wt/a", VerifyReceipt{
			Verdict: "fail", ScopeOK: false, Checks: failing,
			ChangedFiles: []string{"other/evil.go"}, OutOfScope: []string{"other/evil.go"},
		}, "out of scope: other/evil.go")},
		{"verify timeout", true, DirectVerifyFailed("", "run-a", "/wt/a", VerifyReceipt{Verdict: "timeout"},
			"herder verify run-a exceeded the 10m0s verify deadline")},
		{"no worktree", true, DirectVerifyFailed("", "run-a", "", failedCheckReceipt("a/x.go"), "check failed")},
		{"no failing check", true, DirectVerifyFailed("", "run-a", "/wt/a",
			VerifyReceipt{Verdict: "fail", ScopeOK: true, ChangedFiles: []string{"a/x.go"}}, "scope check failed")},
		{"repair disabled", false, DirectVerifyFailed("", "run-a", "/wt/a", failedCheckReceipt("a/x.go"), "check failed")},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fake := &fakeRepairDirect{fakeDirect: fakeDirect{outcomes: map[string]DirectOutcome{"a": tc.out}}}
			cfg := directConfig(t, fake, fakeResolver{})
			cfg.DirectRepair = tc.repairEnabled
			result, err := runScript(t, cfg, oneImplementScript, "")
			if err != nil {
				t.Fatalf("run: %v", err)
			}
			if n := fake.numCorrections(); n != 0 {
				t.Errorf("repair turns = %d, want 0", n)
			}
			var got struct {
				Status string `json:"status"`
			}
			if err := json.Unmarshal(result, &got); err != nil || got.Status != "verify_failed" {
				t.Errorf("result = %s, want a terminal verify_failed", result)
			}
			if settles := settlesOf(readJournal(t, cfg.RunDir)); len(settles) != 1 || settles[0].Status != StatusVerifyFailed {
				t.Errorf("settles = %+v, want one terminal verify_failed settle", settles)
			}
		})
	}
}

// TestDirectRepairTurn2CheckFailsTerminal: a repair turn whose verify also
// fails settles terminal verify_failed with turn 2's receipt: no third turn.
func TestDirectRepairTurn2CheckFailsTerminal(t *testing.T) {
	t.Parallel()

	fake := &fakeRepairDirect{
		fakeDirect: fakeDirect{outcomes: map[string]DirectOutcome{
			"a": DirectVerifyFailed("", "run-a", "/wt/a", failedCheckReceipt("a/x.go"), "check failed"),
		}},
		corrOutcomes: map[string]DirectOutcome{
			"a": DirectVerifyFailed("second", "run-a", "/wt/a", VerifyReceipt{
				Verdict: "fail", ScopeOK: true,
				Checks:       []CheckResult{{Cmd: "make a", ExitCode: intPtr(3), Passed: false}},
				ChangedFiles: []string{"a/x.go"},
			}, "check failed: make a (exit 3)"),
		},
	}
	cfg := directConfig(t, fake, fakeResolver{})
	cfg.DirectRepair = true
	result, err := runScript(t, cfg, oneImplementScript, "")
	if err != nil {
		t.Fatalf("run: %v", err)
	}
	if n := fake.numCorrections(); n != 1 {
		t.Errorf("repair turns = %d, want exactly 1 (no third turn)", n)
	}
	var got struct {
		Status  string `json:"status"`
		ScopeOK bool   `json:"scope_ok"`
		Error   string `json:"error"`
		Report  string `json:"report_path"`
		Checks  []struct {
			ExitCode int  `json:"exit_code"`
			Passed   bool `json:"passed"`
		} `json:"checks"`
	}
	if err := json.Unmarshal(result, &got); err != nil {
		t.Fatalf("result %s: %v", result, err)
	}
	if got.Status != "verify_failed" || !got.ScopeOK || got.Error != "check failed: make a (exit 3)" {
		t.Errorf("result = %s, want terminal verify_failed with turn 2's receipt and error", result)
	}
	if len(got.Checks) != 1 || got.Checks[0].Passed || got.Checks[0].ExitCode != 3 {
		t.Errorf("checks = %+v, want turn 2's failing check row", got.Checks)
	}
	settles := settlesOf(readJournal(t, cfg.RunDir))
	if len(settles) != 1 || settles[0].Status != StatusVerifyFailed || settles[0].Verify == nil {
		t.Fatalf("settles = %+v, want one terminal verify_failed with turn 2's receipt", settles)
	}
	// A replay stays terminal with zero calls.
	fake2 := &fakeRepairDirect{}
	cfg.Exec = fake2
	if _, err := runScript(t, cfg, oneImplementScript, ""); err != nil {
		t.Fatalf("replay: %v", err)
	}
	if n := fake2.numDirects() + fake2.numCorrections(); n != 0 {
		t.Errorf("replay calls = %d, want 0", n)
	}
}

// TestDirectRepairTurn2NotOK: a repair turn that does not pass settles
// terminal on its OWN outcome: a failed writer settles failed and drops turn
// 1's verify receipt entirely (a later land must never read a receipt for a
// worktree turn 2 mutated), and an unresolved repair turn keeps rule 4.
func TestDirectRepairTurn2NotOK(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		name       string
		corr       DirectOutcome
		wantStatus Status
		wantAbort  bool
		wantVerify bool
	}{
		{"writer failed", DirectFailed("half", "run-a", "/wt/a", "watch st stopped"), StatusFailed, false, false},
		{"unresolved", DirectUnresolved("run-a"), StatusUnresolved, true, false},
		{"verify failed again", DirectVerifyFailed("second", "run-a", "/wt/a", VerifyReceipt{
			Verdict: "fail", ScopeOK: true,
			Checks:       []CheckResult{{Cmd: "make a", ExitCode: intPtr(3), Passed: false}},
			ChangedFiles: []string{"a/x.go"},
		}, "check failed: make a (exit 3)"), StatusVerifyFailed, false, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fake := &fakeRepairDirect{
				fakeDirect: fakeDirect{outcomes: map[string]DirectOutcome{
					"a": DirectVerifyFailed("", "run-a", "/wt/a", failedCheckReceipt("a/x.go"), "check failed"),
				}},
				corrOutcomes: map[string]DirectOutcome{"a": tc.corr},
			}
			cfg := directConfig(t, fake, fakeResolver{})
			cfg.DirectRepair = true
			result, err := runScript(t, cfg, oneImplementScript, "")
			if tc.wantAbort {
				if err == nil || !strings.Contains(err.Error(), "unresolved") {
					t.Fatalf("run error = %v, want the unresolved abort", err)
				}
			} else if err != nil {
				t.Fatalf("run: %v", err)
			}
			if n := fake.numCorrections(); n != 1 {
				t.Errorf("repair turns = %d, want exactly 1", n)
			}
			if settles := settlesOf(readJournal(t, cfg.RunDir)); len(settles) != 1 || settles[0].Status != tc.wantStatus {
				t.Fatalf("settles = %+v, want one %s settle", settles, tc.wantStatus)
			} else if (settles[0].Verify != nil) != tc.wantVerify {
				t.Errorf("verify receipt present = %v, want %v (turn 1's receipt is never reused)", settles[0].Verify != nil, tc.wantVerify)
			}
			if !tc.wantAbort {
				var got struct {
					Status string `json:"status"`
				}
				if err := json.Unmarshal(result, &got); err != nil || got.Status != string(tc.wantStatus) {
					t.Errorf("result = %s, want status %s", result, tc.wantStatus)
				}
			}
		})
	}
}

// TestDirectRepairGoErrorLeavesAttemptOpen: a Go error from CorrectDirect
// leaves the attempt open (no settle line) and stops the run, so the next Run
// re-attaches the same attempt.
func TestDirectRepairGoErrorLeavesAttemptOpen(t *testing.T) {
	t.Parallel()

	fake := &fakeRepairDirect{
		fakeDirect: fakeDirect{outcomes: map[string]DirectOutcome{
			"a": DirectVerifyFailed("", "run-a", "/wt/a", failedCheckReceipt("a/x.go"), "check failed"),
		}},
		corrErrs: map[string]error{"a": errors.New("resume lost")},
	}
	cfg := directConfig(t, fake, fakeResolver{})
	cfg.DirectRepair = true
	if _, err := runScript(t, cfg, oneImplementScript, ""); err == nil || !strings.Contains(err.Error(), "resume lost") {
		t.Fatalf("run error = %v, want the repair Go error", err)
	}
	if settles := settlesOf(readJournal(t, cfg.RunDir)); len(settles) != 0 {
		t.Errorf("settles = %+v, want none (the attempt stays open)", settles)
	}
	// The resume re-attaches the same attempt and collects the repair.
	fake2 := &fakeRepairDirect{
		fakeDirect: fakeDirect{outcomes: map[string]DirectOutcome{
			"a": func() DirectOutcome {
				o := DirectVerifyFailed("", "run-a", "/wt/a", failedCheckReceipt("a/x.go"), "check failed")
				o.AlreadyCorrecting = true
				return o
			}(),
		}},
	}
	cfg.Exec = fake2
	if _, err := runScript(t, cfg, oneImplementScript, ""); err != nil {
		t.Fatalf("resume: %v", err)
	}
	if len(fake2.directs) != 1 || !fake2.directs[0].Reattached || fake2.directs[0].Attempt != 1 {
		t.Errorf("resume direct calls = %+v, want the same attempt re-attached", fake2.directs)
	}
	if n := fake2.numCorrections(); n != 1 {
		t.Errorf("resume repair turns = %d, want 1", n)
	}
}

// TestDirectRepairAlreadyCorrectingSkipsBudgetAdmission: a re-attached
// AlreadyCorrecting outcome collects its repair turn even when the budget is
// exhausted (the turn-2 spend is already incurred), and journals turn 1's
// spend while it collects.
func TestDirectRepairAlreadyCorrectingSkipsBudgetAdmission(t *testing.T) {
	t.Parallel()

	// Run 1: turn 1 spent 60 of a 50-token budget, so a fresh repair would be
	// refused; it is refused, leaving the attempt open with durable spend.
	fake1 := &fakeRepairDirect{fakeDirect: fakeDirect{outcomes: map[string]DirectOutcome{
		"a": DirectVerifyFailed("", "run-a", "/wt/a", failedCheckReceipt("a/x.go"), "check failed").
			WithUsage(tokUsage(60, 0)),
	}}}
	cfg := directConfig(t, fake1, fakeResolver{})
	cfg.DirectRepair = true
	cfg.MaxTokens = 50
	if _, err := runScript(t, cfg, oneImplementScript, ""); err == nil || !strings.Contains(err.Error(), "refusing the corrective turn") {
		t.Fatalf("run error = %v, want the repair refused by the budget", err)
	}
	if n := fake1.numCorrections(); n != 0 {
		t.Errorf("repair turns on the refused run = %d, want 0", n)
	}
	// The attempt is open and its turn-1 spend is durable and counted once.
	states, sum, err := ReadStateAndUsage(cfg.RunDir)
	if err != nil {
		t.Fatalf("ReadStateAndUsage: %v", err)
	}
	if len(states) != 1 || states[0].Status != "" {
		t.Errorf("states = %+v, want one open attempt", states)
	}
	if sum.Tokens == nil || *sum.Tokens != 60 {
		t.Errorf("tokens = %v, want 60 (the refused turn-1 spend)", sum.Tokens)
	}
	// Run 2: herder confirms the repair turn was already launched, so the
	// collection proceeds with no fresh admission even at the same budget.
	fake2 := &fakeRepairDirect{fakeDirect: fakeDirect{outcomes: map[string]DirectOutcome{
		"a": func() DirectOutcome {
			o := DirectVerifyFailed("", "run-a", "/wt/a", failedCheckReceipt("a/x.go"), "check failed").WithUsage(tokUsage(60, 0))
			o.AlreadyCorrecting = true
			return o
		}(),
	}}}
	cfg.Exec = fake2
	if _, err := runScript(t, cfg, oneImplementScript, ""); err != nil {
		t.Fatalf("resume: %v", err)
	}
	if n := fake2.numCorrections(); n != 1 {
		t.Errorf("resume repair turns = %d, want 1 (collected without admission)", n)
	}
	// No duplicate turn_usage line: still exactly one.
	turnUsage := 0
	for _, l := range readJournal(t, cfg.RunDir) {
		if l.Type == "turn_usage" {
			turnUsage++
		}
	}
	if turnUsage != 1 {
		t.Errorf("turn_usage lines = %d, want 1 (no double charge)", turnUsage)
	}
	settles := settlesOf(readJournal(t, cfg.RunDir))
	if len(settles) != 1 || settles[0].Status != StatusOK {
		t.Fatalf("settles = %+v, want one ok settle", settles)
	}
}

// TestDirectRepairReusesAttemptSlot: the repair turn reuses the attempt's
// single in-flight slot under budget admission, so inFlight never
// double-counts and the slot stays held for the settle. DirectRepair must be
// on, or repairDirect returns before touching the slot at all and proves
// nothing; turn-1 usage is set so admission actually runs.
func TestDirectRepairReusesAttemptSlot(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	// MaxTokens 61 against 60 spent admits the repair only when the
	// reservation is reused: a double-counted slot (in-flight 1) reaches 61
	// and is refused, so this test proves the slot reuse, not just that the
	// admission path ran.
	cfg := Config{RunDir: dir, WorkDir: dir, Exec: &fakeRepairDirect{}, Routes: fakeResolver{},
		MaxTokens: 61, DirectRepair: true}
	r, err := openRunner(context.Background(), cfg, 4)
	if err != nil {
		t.Fatal(err)
	}
	defer r.close()
	if _, fresh, err := r.gate(&dispatchLine{Type: "dispatch", Time: now(), Key: "k", Path: "p", Attempt: 1}, time.Now()); err != nil || !fresh {
		t.Fatalf("gate: fresh=%v err=%v", fresh, err)
	}
	h := &attemptHeader{Key: "k", Path: "p", Attempt: 1, reserved: true}
	out := DirectVerifyFailed("", "run-a", "/wt/a", failedCheckReceipt("p/x.go"), "check failed").
		WithUsage(tokUsage(60, 0))
	spec, err := NewDirectSpec(strings.Repeat("1", 40), []string{"p"}, []string{"make"}, nil, false)
	if err != nil {
		t.Fatalf("NewDirectSpec: %v", err)
	}
	res, err := r.repairDirect(h, DirectCall{Key: "k", Path: "p", Attempt: 1, Direct: spec}, out)
	if err != nil {
		t.Fatalf("repairDirect: %v", err)
	}
	if res.Status() != StatusOK {
		t.Errorf("repair status = %s, want ok (the repair actually ran)", res.Status())
	}
	if r.inFlight != 1 {
		t.Errorf("inFlight = %d, want 1 (the repair reuses the attempt's slot)", r.inFlight)
	}
	if !h.reserved {
		t.Error("h.reserved = false, want the slot still held for the settle")
	}
}

// readJournalText returns the raw journal.jsonl bytes.
func readJournalText(t *testing.T, runDir string) string {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(runDir, "journal.jsonl"))
	if err != nil {
		t.Fatalf("reading journal: %v", err)
	}
	return string(data)
}

// readReportFile reads a settle line's report path relative to the run dir.
func readReportFile(runDir, report string) (string, error) {
	if report == "" {
		return "", nil
	}
	data, err := os.ReadFile(filepath.Join(runDir, report))
	return string(data), err
}
