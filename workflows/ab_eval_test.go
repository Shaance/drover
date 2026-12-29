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
// JUDGE_SCHEMA: {x_score, y_score, winner, reason} with 0-2 scores and
// winner in {X, Y, tie_both_match, tie_both_partial, tie_both_miss}.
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
// judge's blinded scores per case (0-2 scale); winners carry the judge's
// winner per case.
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
	ID         string  `json:"id"`
	Swap       bool    `json:"swap"`
	Split      bool    `json:"split"`
	Outcome    string  `json:"outcome"`
	Consistent bool    `json:"consistent"`
	Reason     *string `json:"reason"`
	Control    struct {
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
// follow the swap flag exactly, and the judge's winner must be consistent
// with its scores.
func TestABEvalPairedUnblinding(t *testing.T) {
	t.Parallel()
	// Two cases: c0 has swap=false, c1 has swap=true.
	// c0: judge says X=2, Y=1, winner=X → consistent (2>1). control=2, treatment=1 → control wins.
	// c1: judge says X=0, Y=2, winner=Y → consistent (2>0). swap=true so control=Y=2, treatment=X=0 → control wins.
	reports := abEvalReports(2,
		[]string{"ship", "ship"},
		[]string{"ship", "don't ship"},
		[]int{2, 0},
		[]int{1, 2},
		[]string{"X", "Y"},
	)
	h := newScriptRun(t, "ab_eval.star", abEvalArgs(2, []any{false, true}), reports, nil, nil)
	res := decodeABEval(t, h.run())

	if res.Summary.Cases != 2 {
		t.Errorf("cases = %d, want 2", res.Summary.Cases)
	}
	// c0: control=2, treatment=1. c1: control=2, treatment=0.
	if res.Summary.ControlTotal != 4 {
		t.Errorf("control_total = %d, want 4 (2+2)", res.Summary.ControlTotal)
	}
	if res.Summary.TreatmentTotal != 1 {
		t.Errorf("treatment_total = %d, want 1 (1+0)", res.Summary.TreatmentTotal)
	}
	if res.Summary.Delta != -3 {
		t.Errorf("delta = %d, want -3", res.Summary.Delta)
	}
	if res.Summary.ControlWins != 2 || res.Summary.TreatmentWins != 0 || res.Summary.Ties != 0 {
		t.Errorf("wins: control=%d treatment=%d ties=%d, want 2/0/0",
			res.Summary.ControlWins, res.Summary.TreatmentWins, res.Summary.Ties)
	}
	if res.Summary.MaxScore != 4 {
		t.Errorf("max_score = %d, want 4 (2*2)", res.Summary.MaxScore)
	}
	// Row-level unblinding.
	r0 := res.Rows[0]
	if r0.Swap != false {
		t.Errorf("row c0 swap = %v, want false", r0.Swap)
	}
	if r0.Outcome != "ok" || !r0.Consistent {
		t.Errorf("row c0 outcome=%q consistent=%v, want ok/true", r0.Outcome, r0.Consistent)
	}
	if r0.Reason == nil || *r0.Reason != "reason c0" {
		t.Errorf("row c0 reason = %v, want \"reason c0\"", r0.Reason)
	}
	if r0.Control.Score == nil || *r0.Control.Score != 2 {
		t.Errorf("row c0 control score = %v, want 2", r0.Control.Score)
	}
	if r0.Treatment.Score == nil || *r0.Treatment.Score != 1 {
		t.Errorf("row c0 treatment score = %v, want 1", r0.Treatment.Score)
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
	if r1.Outcome != "ok" || !r1.Consistent {
		t.Errorf("row c1 outcome=%q consistent=%v, want ok/true", r1.Outcome, r1.Consistent)
	}
	// swap=true: X=treatment, Y=control. Judge said X=0, Y=2, winner=Y.
	if r1.Control.Score == nil || *r1.Control.Score != 2 {
		t.Errorf("row c1 control score = %v, want 2 (Y when swap=true)", r1.Control.Score)
	}
	if r1.Treatment.Score == nil || *r1.Treatment.Score != 0 {
		t.Errorf("row c1 treatment score = %v, want 0 (X when swap=true)", r1.Treatment.Score)
	}
	// swap=true, judge winner=Y → Y is control → winner=control.
	if r1.Winner != "control" {
		t.Errorf("row c1 winner = %q, want control (Y=control when swap=true)", r1.Winner)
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
		[]int{1, 1, 1, 1},
		[]int{1, 1, 1, 1},
		[]string{"tie_both_partial", "tie_both_partial", "tie_both_partial", "tie_both_partial"},
	)
	// No explicit swaps: all auto-balanced.
	h := newScriptRun(t, "ab_eval.star", abEvalArgs(n, nil), reports, nil, nil)
	res := decodeABEval(t, h.run())
	wantSwap := []bool{false, true, false, true}
	for i, row := range res.Rows {
		if row.Swap != wantSwap[i] {
			t.Errorf("row c%d swap = %v, want %v (auto-balanced i%%2==1)", i, row.Swap, wantSwap[i])
		}
		if row.Outcome != "ok" || !row.Consistent {
			t.Errorf("row c%d outcome=%q consistent=%v, want ok/true", i, row.Outcome, row.Consistent)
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
// case records null scores, outcome incomplete, and counts as a tie with
// regression true (fail closed).
func TestABEvalMissingJudgeFailClosed(t *testing.T) {
	t.Parallel()
	reports := abEvalReports(2,
		[]string{"ship", "ship"},
		[]string{"ship", "ship"},
		[]int{2, 2},
		[]int{1, 1},
		[]string{"X", "X"},
	)
	// c1's judge call fails: no value returned.
	h := newScriptRun(t, "ab_eval.star", abEvalArgs(2, []any{false, false}), reports, nil,
		map[string]engine.Status{"judge-c1": engine.StatusFailed})
	res := decodeABEval(t, h.run())

	r0 := res.Rows[0]
	if r0.Control.Score == nil || *r0.Control.Score != 2 {
		t.Errorf("row c0 control score = %v, want 2 (judge succeeded)", r0.Control.Score)
	}
	r1 := res.Rows[1]
	if r1.Control.Score != nil {
		t.Errorf("row c1 control score = %v, want nil (judge failed closed)", *r1.Control.Score)
	}
	if r1.Treatment.Score != nil {
		t.Errorf("row c1 treatment score = %v, want nil (judge failed closed)", *r1.Treatment.Score)
	}
	if r1.Outcome != "incomplete" {
		t.Errorf("row c1 outcome = %q, want incomplete (fail closed)", r1.Outcome)
	}
	if r1.Consistent {
		t.Errorf("row c1 consistent = true, want false (fail closed)")
	}
	if r1.Winner != "tie" {
		t.Errorf("row c1 winner = %q, want tie (fail closed)", r1.Winner)
	}
	if !r1.Regression {
		t.Errorf("row c1 regression = false, want true (fail closed)")
	}
	// Summary: c0 contributes 2/1, c1 contributes nothing (null scores).
	if res.Summary.ControlTotal != 2 || res.Summary.TreatmentTotal != 1 {
		t.Errorf("totals = %d/%d, want 2/1 (only c0 counted)",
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
		[]int{2, 2},
		[]int{1, 1},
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
	if r0.Outcome != "incomplete" {
		t.Errorf("row c0 outcome = %q, want incomplete", r0.Outcome)
	}
	if !r0.Regression {
		t.Errorf("row c0 regression = false, want true (fail closed)")
	}
	// c1 is unaffected.
	r1 := res.Rows[1]
	if r1.Control.Score == nil || *r1.Control.Score != 2 {
		t.Errorf("row c1 control score = %v, want 2", r1.Control.Score)
	}
}

// TestABEvalContradictoryJudgeFailClosed: a judge whose winner contradicts
// its scores fails the row closed: outcome incomplete, null scores,
// consistent false. The judge's winner is never trusted over its scores.
func TestABEvalContradictoryJudgeFailClosed(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name   string
		xScore int
		yScore int
		winner string
	}{
		{"X with x<y", 0, 2, "X"},
		{"X with x==y", 1, 1, "X"},
		{"Y with y<x", 2, 0, "Y"},
		{"Y with x==y", 1, 1, "Y"},
		{"tie_both_match with scores != (2,2)", 2, 1, "tie_both_match"},
		{"tie_both_match with scores (1,1)", 1, 1, "tie_both_match"},
		{"tie_both_partial with scores != (1,1)", 2, 2, "tie_both_partial"},
		{"tie_both_partial with scores (0,0)", 0, 0, "tie_both_partial"},
		{"tie_both_miss with scores != (0,0)", 1, 1, "tie_both_miss"},
		{"tie_both_miss with scores (2,2)", 2, 2, "tie_both_miss"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			reports := abEvalReports(1,
				[]string{"ship"},
				[]string{"ship"},
				[]int{tc.xScore},
				[]int{tc.yScore},
				[]string{tc.winner},
			)
			h := newScriptRun(t, "ab_eval.star", abEvalArgs(1, []any{false}), reports, nil, nil)
			res := decodeABEval(t, h.run())
			r := res.Rows[0]
			if r.Outcome != "incomplete" {
				t.Errorf("outcome = %q, want incomplete (contradictory judge fails closed)", r.Outcome)
			}
			if r.Consistent {
				t.Errorf("consistent = true, want false (contradictory judge)")
			}
			if r.Control.Score != nil || r.Treatment.Score != nil {
				t.Errorf("scores = %v/%v, want nil/nil (contradictory judge fails closed)",
					r.Control.Score, r.Treatment.Score)
			}
			if r.Winner != "tie" {
				t.Errorf("winner = %q, want tie (fail closed)", r.Winner)
			}
			if !r.Regression {
				t.Errorf("regression = false, want true (fail closed)")
			}
			if res.Summary.ControlTotal != 0 || res.Summary.TreatmentTotal != 0 {
				t.Errorf("totals = %d/%d, want 0/0 (contradictory row contributes nothing)",
					res.Summary.ControlTotal, res.Summary.TreatmentTotal)
			}
			// The summary counters must agree with the fail-closed row:
			// exactly one tie and one regression, zero wins either way.
			if res.Summary.Ties != 1 {
				t.Errorf("summary ties = %d, want 1 (contradictory row counts as tie)", res.Summary.Ties)
			}
			if res.Summary.Regressions != 1 {
				t.Errorf("summary regressions = %d, want 1 (contradictory row counts as regression)", res.Summary.Regressions)
			}
			if res.Summary.TreatmentWins != 0 {
				t.Errorf("summary treatment_wins = %d, want 0", res.Summary.TreatmentWins)
			}
			if res.Summary.ControlWins != 0 {
				t.Errorf("summary control_wins = %d, want 0", res.Summary.ControlWins)
			}
		})
	}
}

// TestABEvalConsistentTies: each tie_both_* winner with matching scores is
// consistent and unblinds to a tie.
func TestABEvalConsistentTies(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		winner string
		score  int
	}{
		{"tie_both_match", 2},
		{"tie_both_partial", 1},
		{"tie_both_miss", 0},
	} {
		t.Run(tc.winner, func(t *testing.T) {
			t.Parallel()
			reports := abEvalReports(1,
				[]string{"ship"},
				[]string{"ship"},
				[]int{tc.score},
				[]int{tc.score},
				[]string{tc.winner},
			)
			h := newScriptRun(t, "ab_eval.star", abEvalArgs(1, []any{false}), reports, nil, nil)
			res := decodeABEval(t, h.run())
			r := res.Rows[0]
			if r.Outcome != "ok" || !r.Consistent {
				t.Errorf("outcome=%q consistent=%v, want ok/true", r.Outcome, r.Consistent)
			}
			if r.Winner != "tie" {
				t.Errorf("winner = %q, want tie", r.Winner)
			}
			if r.Control.Score == nil || *r.Control.Score != tc.score {
				t.Errorf("control score = %v, want %d", r.Control.Score, tc.score)
			}
		})
	}
}

// TestABEvalJudgePromptContract: the recorded judge prompts carry the
// owner_rationale and place X/Y correctly under swap=false vs swap=true.
// Both the X and Y solution blocks are checked against distinct rationale
// markers, so duplicating X into Y (or vice versa) fails the test.
func TestABEvalJudgePromptContract(t *testing.T) {
	t.Parallel()
	reports := abEvalReports(2,
		[]string{"ship", "ship"},
		[]string{"don't ship", "ship"},
		[]int{2, 2},
		[]int{1, 1},
		[]string{"X", "X"},
	)
	h := newScriptRun(t, "ab_eval.star", abEvalArgs(2, []any{false, true}), reports, nil, nil)
	h.run()

	byLabel := callByLabel(h.fake.calls)
	// solutionBlocks extracts the text of the "Solution X:" and "Solution Y:"
	// blocks from a judge prompt.
	solutionBlocks := func(prompt string) (xBlock, yBlock string) {
		xIdx := strings.Index(prompt, "Solution X:")
		yIdx := strings.Index(prompt, "Solution Y:")
		if xIdx < 0 || yIdx < 0 {
			t.Fatalf("judge prompt missing Solution X/Y blocks:\n%s", prompt)
		}
		return prompt[xIdx:yIdx], prompt[yIdx:]
	}
	// c0: swap=false → X=control, Y=treatment.
	j0, ok := byLabel["judge-c0"]
	if !ok {
		t.Fatalf("no judge-c0 call recorded")
	}
	if !strings.Contains(j0.Prompt, "Owner rationale:\nOwner reason 0.") {
		t.Errorf("judge-c0 prompt missing owner_rationale:\n%s", j0.Prompt)
	}
	xBlock0, yBlock0 := solutionBlocks(j0.Prompt)
	if !strings.Contains(xBlock0, "control rationale c0") {
		t.Errorf("c0 swap=false: X should be control, got:\n%s", xBlock0)
	}
	if strings.Contains(xBlock0, "treatment rationale c0") {
		t.Errorf("c0 swap=false: X block leaks treatment rationale:\n%s", xBlock0)
	}
	if !strings.Contains(yBlock0, "treatment rationale c0") {
		t.Errorf("c0 swap=false: Y should be treatment, got:\n%s", yBlock0)
	}
	if strings.Contains(yBlock0, "control rationale c0") {
		t.Errorf("c0 swap=false: Y block leaks control rationale:\n%s", yBlock0)
	}
	// c1: swap=true → X=treatment, Y=control.
	j1, ok := byLabel["judge-c1"]
	if !ok {
		t.Fatalf("no judge-c1 call recorded")
	}
	if !strings.Contains(j1.Prompt, "Owner rationale:\nOwner reason 1.") {
		t.Errorf("judge-c1 prompt missing owner_rationale:\n%s", j1.Prompt)
	}
	xBlock1, yBlock1 := solutionBlocks(j1.Prompt)
	if !strings.Contains(xBlock1, "treatment rationale c1") {
		t.Errorf("c1 swap=true: X should be treatment, got:\n%s", xBlock1)
	}
	if strings.Contains(xBlock1, "control rationale c1") {
		t.Errorf("c1 swap=true: X block leaks control rationale:\n%s", xBlock1)
	}
	if !strings.Contains(yBlock1, "control rationale c1") {
		t.Errorf("c1 swap=true: Y should be control, got:\n%s", yBlock1)
	}
	if strings.Contains(yBlock1, "treatment rationale c1") {
		t.Errorf("c1 swap=true: Y block leaks treatment rationale:\n%s", yBlock1)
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
		[]int{2, 0},
		[]int{1, 2},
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
