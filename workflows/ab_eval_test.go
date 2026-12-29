package workflows

import (
	"bytes"
	"encoding/json"
	"fmt"
	"strings"
	"testing"

	"github.com/Shaance/drover/internal/engine"
)

// solveReport builds a fenced-json report matching ab_eval.star's
// SOLVE_SCHEMA: {decision, rationale}.
func solveReport(decision, rationale string) string {
	block, _ := json.Marshal(map[string]string{"decision": decision, "rationale": rationale})
	return "Solution.\n\n```json\n" + string(block) + "\n```\n"
}

// abJudgeReport builds a fenced-json report matching ab_eval.star's
// JUDGE_SCHEMA: {x_score, y_score, winner, reason}.
func abJudgeReport(xScore, yScore int, winner, reason string) string {
	block, _ := json.Marshal(map[string]any{
		"x_score": xScore, "y_score": yScore, "winner": winner, "reason": reason,
	})
	return "Judgment.\n\n```json\n" + string(block) + "\n```\n"
}

// abEvalArgs builds a minimal valid args document for n cases. Case ids are
// c0..c(n-1); swaps carries explicit swap values (nil entries auto-balance).
func abEvalArgs(n int, swaps []any) string {
	cases := make([]string, n)
	for i := range cases {
		id := fmt.Sprintf("c%d", i)
		swap := ""
		if swaps != nil && swaps[i] != nil {
			swap = fmt.Sprintf(`, "swap": %v`, swaps[i])
		}
		cases[i] = fmt.Sprintf(`{"id": %q, "prompt": "Prompt %d.", "owner_decision": "ship", "owner_rationale": "Owner reason %d."%s}`, id, i, i, swap)
	}
	return fmt.Sprintf(`{
		"cases": [%s],
		"control": {"model": "ctrl", "effort": "high", "prefix": "You are the control."},
		"treatment": {"model": "treat", "effort": "high", "prefix": "You are the treatment."},
		"judge": {"model": "judge", "effort": "high"}
	}`, strings.Join(cases, ", "))
}

// abEvalReports builds canned reports for n cases. controlDecisions and
// treatmentDecisions carry the solve replies; xScores/yScores carry the
// judge's blinded scores per case.
func abEvalReports(n int, controlDecisions, treatmentDecisions []string, xScores, yScores []int, winners []string) map[string]string {
	reports := map[string]string{}
	for i := 0; i < n; i++ {
		id := fmt.Sprintf("c%d", i)
		reports["solve-control-"+id] = solveReport(controlDecisions[i], "control rationale "+id)
		reports["solve-treatment-"+id] = solveReport(treatmentDecisions[i], "treatment rationale "+id)
		reports["judge-"+id] = abJudgeReport(xScores[i], yScores[i], winners[i], "reason "+id)
	}
	return reports
}

type abEvalRow struct {
	ID     string `json:"id"`
	Swap   bool   `json:"swap"`
	Split  bool   `json:"split"`
	Control struct {
		Decision  *string `json:"decision"`
		Rationale *string `json:"rationale"`
		Score     *int    `json:"score"`
	} `json:"control"`
	Treatment struct {
		Decision  *string `json:"decision"`
		Rationale *string `json:"rationale"`
		Score     *int    `json:"score"`
	} `json:"treatment"`
	Winner     string `json:"winner"`
	Regression bool   `json:"regression"`
}

type abEvalResult struct {
	Summary struct {
		Cases          int `json:"cases"`
		ControlTotal   int `json:"control_total"`
		TreatmentTotal int `json:"treatment_total"`
		MaxScore       int `json:"max_score"`
		Delta          int `json:"delta"`
		TreatmentWins  int `json:"treatment_wins"`
		ControlWins    int `json:"control_wins"`
		Ties           int `json:"ties"`
		Regressions    int `json:"regressions"`
	} `json:"summary"`
	Rows []abEvalRow `json:"rows"`
}

func decodeABEval(t *testing.T, result json.RawMessage) abEvalResult {
	t.Helper()
	var r abEvalResult
	if err := json.Unmarshal(result, &r); err != nil {
		t.Fatalf("decoding result: %v\n%s", err, result)
	}
	return r
}

// TestABEvalPairedUnblinding: with swap=false, X maps to control and Y to
// treatment; with swap=true the mapping reverses. The unblinded scores must
// follow the swap flag exactly.
func TestABEvalPairedUnblinding(t *testing.T) {
	t.Parallel()
	// Two cases: c0 has swap=false, c1 has swap=true.
	// c0: judge says X=8, Y=5 → control=8, treatment=5 → control wins.
	// c1: judge says X=3, Y=9 → swap=true so control=Y=9, treatment=X=3 → control wins.
	reports := abEvalReports(2,
		[]string{"ship", "ship"},
		[]string{"ship", "don't ship"},
		[]int{8, 3},
		[]int{5, 9},
		[]string{"X", "Y"},
	)
	h := newScriptRun(t, "ab_eval.star", abEvalArgs(2, []any{false, true}), reports, nil, nil)
	res := decodeABEval(t, h.run())

	if res.Summary.Cases != 2 {
		t.Errorf("cases = %d, want 2", res.Summary.Cases)
	}
	// c0: control=8, treatment=5. c1: control=9, treatment=3.
	if res.Summary.ControlTotal != 17 {
		t.Errorf("control_total = %d, want 17 (8+9)", res.Summary.ControlTotal)
	}
	if res.Summary.TreatmentTotal != 8 {
		t.Errorf("treatment_total = %d, want 8 (5+3)", res.Summary.TreatmentTotal)
	}
	if res.Summary.Delta != -9 {
		t.Errorf("delta = %d, want -9", res.Summary.Delta)
	}
	if res.Summary.ControlWins != 2 || res.Summary.TreatmentWins != 0 || res.Summary.Ties != 0 {
		t.Errorf("wins: control=%d treatment=%d ties=%d, want 2/0/0",
			res.Summary.ControlWins, res.Summary.TreatmentWins, res.Summary.Ties)
	}
	if res.Summary.MaxScore != 20 {
		t.Errorf("max_score = %d, want 20 (10*2)", res.Summary.MaxScore)
	}
	// Row-level unblinding.
	r0 := res.Rows[0]
	if r0.Swap != false {
		t.Errorf("row c0 swap = %v, want false", r0.Swap)
	}
	if r0.Control.Score == nil || *r0.Control.Score != 8 {
		t.Errorf("row c0 control score = %v, want 8", r0.Control.Score)
	}
	if r0.Treatment.Score == nil || *r0.Treatment.Score != 5 {
		t.Errorf("row c0 treatment score = %v, want 5", r0.Treatment.Score)
	}
	if r0.Winner != "control" {
		t.Errorf("row c0 winner = %q, want control", r0.Winner)
	}
	// c0: treatment decision "ship" == owner_decision "ship" → no regression.
	if r0.Regression {
		t.Errorf("row c0 regression = true, want false (treatment matches owner)")
	}
	r1 := res.Rows[1]
	if r1.Swap != true {
		t.Errorf("row c1 swap = %v, want true", r1.Swap)
	}
	// swap=true: X=treatment, Y=control. Judge said X=3, Y=9.
	if r1.Control.Score == nil || *r1.Control.Score != 9 {
		t.Errorf("row c1 control score = %v, want 9 (Y when swap=true)", r1.Control.Score)
	}
	if r1.Treatment.Score == nil || *r1.Treatment.Score != 3 {
		t.Errorf("row c1 treatment score = %v, want 3 (X when swap=true)", r1.Treatment.Score)
	}
	// c1: treatment decision "don't ship" != owner_decision "ship" → regression.
	if !r1.Regression {
		t.Errorf("row c1 regression = false, want true (treatment differs from owner)")
	}
	if res.Summary.Regressions != 1 {
		t.Errorf("regressions = %d, want 1", res.Summary.Regressions)
	}
}

// TestABEvalSwapAutoBalance: when a case omits swap, it auto-balances to
// i % 2 == 1 (alternating): c0→false, c1→true, c2→false, c3→true.
func TestABEvalSwapAutoBalance(t *testing.T) {
	t.Parallel()
	n := 4
	reports := abEvalReports(n,
		[]string{"ship", "ship", "ship", "ship"},
		[]string{"ship", "ship", "ship", "ship"},
		[]int{5, 5, 5, 5},
		[]int{5, 5, 5, 5},
		[]string{"tie", "tie", "tie", "tie"},
	)
	// No explicit swaps: all auto-balanced.
	h := newScriptRun(t, "ab_eval.star", abEvalArgs(n, nil), reports, nil, nil)
	res := decodeABEval(t, h.run())
	wantSwap := []bool{false, true, false, true}
	for i, row := range res.Rows {
		if row.Swap != wantSwap[i] {
			t.Errorf("row c%d swap = %v, want %v (auto-balanced i%%2==1)", i, row.Swap, wantSwap[i])
		}
	}
	// All ties: equal scores.
	if res.Summary.Ties != n {
		t.Errorf("ties = %d, want %d", res.Summary.Ties, n)
	}
	if res.Summary.Delta != 0 {
		t.Errorf("delta = %d, want 0", res.Summary.Delta)
	}
}

// TestABEvalMissingJudgeFailClosed: when a judge call returns no value, the
// case records null scores, counts as a tie, and flags a regression (fail
// closed).
func TestABEvalMissingJudgeFailClosed(t *testing.T) {
	t.Parallel()
	reports := abEvalReports(2,
		[]string{"ship", "ship"},
		[]string{"ship", "ship"},
		[]int{8, 8},
		[]int{5, 5},
		[]string{"X", "X"},
	)
	// c1's judge call fails: no value returned.
	h := newScriptRun(t, "ab_eval.star", abEvalArgs(2, []any{false, false}), reports, nil,
		map[string]engine.Status{"judge-c1": engine.StatusFailed})
	res := decodeABEval(t, h.run())

	r0 := res.Rows[0]
	if r0.Control.Score == nil || *r0.Control.Score != 8 {
		t.Errorf("row c0 control score = %v, want 8 (judge succeeded)", r0.Control.Score)
	}
	r1 := res.Rows[1]
	if r1.Control.Score != nil {
		t.Errorf("row c1 control score = %v, want nil (judge failed closed)", *r1.Control.Score)
	}
	if r1.Treatment.Score != nil {
		t.Errorf("row c1 treatment score = %v, want nil (judge failed closed)", *r1.Treatment.Score)
	}
	if r1.Winner != "tie" {
		t.Errorf("row c1 winner = %q, want tie (fail closed)", r1.Winner)
	}
	if !r1.Regression {
		t.Errorf("row c1 regression = false, want true (fail closed)")
	}
	// Summary: c0 contributes 8/5, c1 contributes nothing (null scores).
	if res.Summary.ControlTotal != 8 || res.Summary.TreatmentTotal != 5 {
		t.Errorf("totals = %d/%d, want 8/5 (only c0 counted)",
			res.Summary.ControlTotal, res.Summary.TreatmentTotal)
	}
	if res.Summary.Ties != 1 {
		t.Errorf("ties = %d, want 1 (c1 fail-closed tie)", res.Summary.Ties)
	}
	if res.Summary.Regressions != 1 {
		t.Errorf("regressions = %d, want 1 (c1 fail-closed)", res.Summary.Regressions)
	}
}

// TestABEvalMissingSolveFailClosed: when a solve call returns no value, the
// case's judge slot is a no-op and the row records nulls (fail closed).
func TestABEvalMissingSolveFailClosed(t *testing.T) {
	t.Parallel()
	reports := abEvalReports(2,
		[]string{"ship", "ship"},
		[]string{"ship", "ship"},
		[]int{8, 8},
		[]int{5, 5},
		[]string{"X", "X"},
	)
	// c0's treatment solve fails: the judge slot for c0 becomes a no-op.
	h := newScriptRun(t, "ab_eval.star", abEvalArgs(2, []any{false, false}), reports, nil,
		map[string]engine.Status{"solve-treatment-c0": engine.StatusFailed})
	res := decodeABEval(t, h.run())

	r0 := res.Rows[0]
	if r0.Treatment.Decision != nil {
		t.Errorf("row c0 treatment decision = %v, want nil (solve failed)", *r0.Treatment.Decision)
	}
	if r0.Control.Score != nil || r0.Treatment.Score != nil {
		t.Errorf("row c0 scores = %v/%v, want nil/nil (judge slot was no-op)",
			r0.Control.Score, r0.Treatment.Score)
	}
	if !r0.Regression {
		t.Errorf("row c0 regression = false, want true (fail closed)")
	}
	// c1 is unaffected.
	r1 := res.Rows[1]
	if r1.Control.Score == nil || *r1.Control.Score != 8 {
		t.Errorf("row c1 control score = %v, want 8", r1.Control.Score)
	}
}

// TestABEvalUpfrontValidation: invalid args fail before any dispatch.
func TestABEvalUpfrontValidation(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name string
		args string
		want string
	}{
		{"no cases", `{"control": {"model": "c"}, "treatment": {"model": "t"}, "judge": {"model": "j"}}`, "non-empty cases list"},
		{"no control", `{"cases": [{"id": "c0", "prompt": "P.", "owner_decision": "d", "owner_rationale": "r"}], "treatment": {"model": "t"}, "judge": {"model": "j"}}`, "control with a non-empty model"},
		{"no treatment", `{"cases": [{"id": "c0", "prompt": "P.", "owner_decision": "d", "owner_rationale": "r"}], "control": {"model": "c"}, "judge": {"model": "j"}}`, "treatment with a non-empty model"},
		{"no judge", `{"cases": [{"id": "c0", "prompt": "P.", "owner_decision": "d", "owner_rationale": "r"}], "control": {"model": "c"}, "treatment": {"model": "t"}}`, "judge with a non-empty model"},
		{"case no id", `{"cases": [{"prompt": "P.", "owner_decision": "d", "owner_rationale": "r"}], "control": {"model": "c"}, "treatment": {"model": "t"}, "judge": {"model": "j"}}`, "every case needs an id"},
		{"case no prompt", `{"cases": [{"id": "c0", "owner_decision": "d", "owner_rationale": "r"}], "control": {"model": "c"}, "treatment": {"model": "t"}, "judge": {"model": "j"}}`, "needs a non-empty prompt"},
		{"case no owner_decision", `{"cases": [{"id": "c0", "prompt": "P.", "owner_rationale": "r"}], "control": {"model": "c"}, "treatment": {"model": "t"}, "judge": {"model": "j"}}`, "needs a non-empty owner_decision"},
		{"case no owner_rationale", `{"cases": [{"id": "c0", "prompt": "P.", "owner_decision": "d"}], "control": {"model": "c"}, "treatment": {"model": "t"}, "judge": {"model": "j"}}`, "needs a non-empty owner_rationale"},
		{"duplicate case id", `{"cases": [{"id": "c0", "prompt": "P.", "owner_decision": "d", "owner_rationale": "r"}, {"id": "c0", "prompt": "P2.", "owner_decision": "d", "owner_rationale": "r"}], "control": {"model": "c"}, "treatment": {"model": "t"}, "judge": {"model": "j"}}`, "duplicate case id"},
		{"bad swap type", `{"cases": [{"id": "c0", "prompt": "P.", "owner_decision": "d", "owner_rationale": "r", "swap": "yes"}], "control": {"model": "c"}, "treatment": {"model": "t"}, "judge": {"model": "j"}}`, "swap must be a boolean"},
		{"bad split type", `{"cases": [{"id": "c0", "prompt": "P.", "owner_decision": "d", "owner_rationale": "r", "split": 1}], "control": {"model": "c"}, "treatment": {"model": "t"}, "judge": {"model": "j"}}`, "split must be a boolean"},
		{"case id with slash", `{"cases": [{"id": "a/b", "prompt": "P.", "owner_decision": "d", "owner_rationale": "r"}], "control": {"model": "c"}, "treatment": {"model": "t"}, "judge": {"model": "j"}}`, "forbidden path character"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			h := newScriptRun(t, "ab_eval.star", tc.args, nil, nil, nil)
			err := h.runErr()
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Errorf("got err %v, want it to contain %q", err, tc.want)
			}
			if n := len(h.fake.calls); n != 0 {
				t.Errorf("got %d executor calls before validation failed, want 0", n)
			}
		})
	}
}

// TestABEvalReplay: a second run on the same run directory makes zero
// executor calls and returns byte-identical JSON.
func TestABEvalReplay(t *testing.T) {
	t.Parallel()
	reports := abEvalReports(2,
		[]string{"ship", "ship"},
		[]string{"ship", "don't ship"},
		[]int{8, 3},
		[]int{5, 9},
		[]string{"X", "Y"},
	)
	h := newScriptRun(t, "ab_eval.star", abEvalArgs(2, []any{false, true}), reports, nil, nil)
	result1 := h.run()
	if n := len(h.fake.calls); n != 6 {
		t.Fatalf("run 1: got %d calls, want 6 (2 solves + 1 judge per case)", n)
	}
	result2 := h.resume()
	if n := len(h.fake.calls); n != 0 {
		t.Errorf("resume: got %d calls, want 0 (full replay)", n)
	}
	if !bytes.Equal(result1, result2) {
		t.Errorf("resume result differs:\n run1: %s\n resume: %s", result1, result2)
	}
}
