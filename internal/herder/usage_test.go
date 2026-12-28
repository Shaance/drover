package herder

import (
	"context"
	"slices"
	"testing"

	"github.com/Shaance/drover/internal/engine"
	"github.com/Shaance/drover/internal/herdertest"
)

func i64(n int64) *int64     { return &n }
func f64(f float64) *float64 { return &f }
func intp(n int) *int        { return &n }

func TestUsageForTurn(t *testing.T) {
	t.Parallel()

	if u := usageForTurn(nil, 1); u != nil {
		t.Errorf("usageForTurn(nil) = %+v, want nil (Herder 0.14.0 absence)", u)
	}
	entries := []attemptUsage{
		{Attempt: 1, Usage: engine.Usage{InputTokens: i64(10), OutputTokens: i64(5)}},
		{Attempt: 2, Usage: engine.Usage{EffectiveModel: "m2", InputTokens: i64(0), OutputTokens: i64(0), CostUSD: f64(0)}},
	}
	if u := usageForTurn(entries, 3); u != nil {
		t.Errorf("usageForTurn(turn 3) = %+v, want nil", u)
	}
	u := usageForTurn(entries, 2)
	if u == nil {
		t.Fatal("usageForTurn(turn 2) = nil, want the entry")
	}
	if u.EffectiveModel != "m2" || u.InputTokens == nil || *u.InputTokens != 0 || u.CostUSD == nil || *u.CostUSD != 0 {
		t.Errorf("usage = %+v, want model m2 with reported zeros preserved", u)
	}
	if _, ok := u.TotalTokens(); !ok {
		t.Errorf("reported zero tokens must stay known, got unknown")
	}
	if c, ok := u.KnownCostUSD(); !ok || c != 0 {
		t.Errorf("reported zero cost must stay known, got (%v, %v)", c, ok)
	}
}

// TestRunReportUsageAdoption: a report reply carrying data.run.attempt_usage
// (Herder PR B) settles the review outcome with that spend; a reply without
// it (Herder 0.14.0) settles with nil usage, byte-compatible.
func TestRunReportUsageAdoption(t *testing.T) {
	t.Parallel()

	entries := []herdertest.AttemptUsage{{
		Attempt: 1, EffectiveModel: "m", InputTokens: i64(100), OutputTokens: i64(50),
		CostUSD: f64(0), Source: "test",
	}}
	t.Run("PR B reply", func(t *testing.T) {
		sc := herdertest.Scenario{Rules: []herdertest.Rule{
			{Cmd: "wait", SetState: "finished", SetReport: validReport, AttemptUsage: entries},
		}}
		b, _, _ := newTestBackend(t, sc, nil)
		out := mustRun(t, b, testCall(1))
		if out.Usage == nil {
			t.Fatal("outcome carries no usage")
		}
		if n, ok := out.Usage.TotalTokens(); !ok || n != 150 {
			t.Errorf("tokens = (%d, %v), want (150, true)", n, ok)
		}
		if c, ok := out.Usage.KnownCostUSD(); !ok || c != 0 {
			t.Errorf("cost = (%v, %v), want reported zero (0, true)", c, ok)
		}
		if out.Usage.EffectiveModel != "m" || out.Usage.Source != "test" {
			t.Errorf("model/source = %q/%q, want m/test", out.Usage.EffectiveModel, out.Usage.Source)
		}
	})
	t.Run("0.14.0 reply stays nil", func(t *testing.T) {
		sc := herdertest.Scenario{Rules: []herdertest.Rule{
			{Cmd: "wait", SetState: "finished", SetReport: validReport},
		}}
		b, _, _ := newTestBackend(t, sc, nil)
		out := mustRun(t, b, testCall(1))
		if out.Usage != nil {
			t.Errorf("usage = %+v, want nil against a 0.14.0-shaped reply", out.Usage)
		}
	})
}

// TestCorrectTurn2UsageAdoption: the corrective turn's own report reply
// carries its own attempt_usage entry, extracted for turn 2.
func TestCorrectTurn2UsageAdoption(t *testing.T) {
	t.Parallel()

	const invalidReport = "Full report without a fenced block.\n"
	u1 := herdertest.AttemptUsage{Attempt: 1, InputTokens: i64(10), OutputTokens: i64(5)}
	u2 := herdertest.AttemptUsage{Attempt: 2, InputTokens: i64(1), OutputTokens: i64(2), CostUSD: f64(0.25)}
	sc := herdertest.Scenario{Rules: []herdertest.Rule{
		{Cmd: "wait", Limit: 1, SetState: "finished", SetReport: invalidReport, AttemptUsage: []herdertest.AttemptUsage{u1}},
		{Cmd: "resume", SetReport: validReport, AttemptUsage: []herdertest.AttemptUsage{u2}},
	}}
	b, _, _ := newTestBackend(t, sc, nil)
	call := testCall(1)
	prev := mustRun(t, b, call)
	if prev.Usage == nil {
		t.Fatal("turn 1 outcome carries no usage")
	}
	if n, ok := prev.Usage.TotalTokens(); !ok || n != 15 {
		t.Errorf("turn 1 tokens = (%d, %v), want (15, true)", n, ok)
	}
	corr := mustCorrect(t, b, call, prev, "missing fenced json block")
	if corr.Usage == nil {
		t.Fatal("turn 2 outcome carries no usage")
	}
	if n, ok := corr.Usage.TotalTokens(); !ok || n != 3 {
		t.Errorf("turn 2 tokens = (%d, %v), want (3, true)", n, ok)
	}
	if c, ok := corr.Usage.KnownCostUSD(); !ok || c != 0.25 {
		t.Errorf("turn 2 cost = (%v, %v), want (0.25, true)", c, ok)
	}
}

// TestRunDirectPRAAdoption: a verify reply carrying Herder PR A's top-level
// data.verification and data.changed_files (plus PR B's attempt_usage) is
// preferred over scanning run.verifications and over the local checkout's
// changed-files computation. The scripted verification passes while the
// stub's own stored entry fails, and the scripted changed_files list differs
// from the worktree's real diff, so both preferences are decisive.
func TestRunDirectPRAAdoption(t *testing.T) {
	t.Parallel()

	repo, head := newDirectRepo(t)
	changed := []string{"scripted/only.go"}
	sc := herdertest.Scenario{Rules: []herdertest.Rule{
		{Cmd: "dispatch", WorktreeEdits: []herdertest.FileEdit{{Path: "src/new.txt", Content: "hello\n"}}},
		{Cmd: "wait", SetState: "finished",
			AttemptUsage: []herdertest.AttemptUsage{{
				Attempt: 1, EffectiveModel: "m", InputTokens: i64(100), OutputTokens: i64(50), CostUSD: f64(0.5),
			}},
			Verification: &herdertest.Verification{
				Verdict: "pass", Attempt: 1,
				Checks: []herdertest.Check{
					{Command: "baseline scope", ExitCode: intp(0)},
					{Command: "collect_evidence.sh", ExitCode: intp(0)},
					{Command: "false", ExitCode: intp(0)},
				},
			},
			ChangedFiles: &changed,
		},
	}}
	b, _, _ := newDirectBackend(t, repo, head, sc, nil, 0)
	// The call's own check fails, so the stub's stored verification entry
	// says fail; only the top-level PR A verification says pass.
	out, err := b.RunDirect(context.Background(), directCall(t, head, 1, "false"))
	if err != nil {
		t.Fatalf("RunDirect: %v", err)
	}
	if out.Status() != engine.StatusOK {
		t.Fatalf("status = %s, want ok from the top-level verification (error %q)", out.Status(), out.Error)
	}
	if out.Verify() == nil {
		t.Fatal("verify receipt is nil")
	}
	if !slices.Equal(out.Verify().ChangedFiles, changed) {
		t.Errorf("changed_files = %v, want the reply's scripted %v (not the worktree diff [src/new.txt])",
			out.Verify().ChangedFiles, changed)
	}
	if out.Usage == nil {
		t.Fatal("outcome carries no usage")
	}
	if n, ok := out.Usage.TotalTokens(); !ok || n != 150 {
		t.Errorf("tokens = (%d, %v), want (150, true)", n, ok)
	}
	if c, ok := out.Usage.KnownCostUSD(); !ok || c != 0.5 {
		t.Errorf("cost = (%v, %v), want (0.5, true)", c, ok)
	}
}

// TestRunDirectPRAEmptyChangedFiles: an explicit JSON [] for data.changed_files
// is honoured as an empty list, not confused with an absent field.
func TestRunDirectPRAEmptyChangedFiles(t *testing.T) {
	t.Parallel()

	repo, head := newDirectRepo(t)
	empty := []string{}
	sc := herdertest.Scenario{Rules: []herdertest.Rule{
		{Cmd: "dispatch", WorktreeEdits: []herdertest.FileEdit{{Path: "src/new.txt", Content: "hello\n"}}},
		{Cmd: "wait", SetState: "finished",
			Verification: &herdertest.Verification{
				Verdict: "pass", Attempt: 1,
				Checks: []herdertest.Check{
					{Command: "baseline scope", ExitCode: intp(0)},
					{Command: "collect_evidence.sh", ExitCode: intp(0)},
					{Command: "true", ExitCode: intp(0)},
				},
			},
			ChangedFiles: &empty,
		},
	}}
	b, _, _ := newDirectBackend(t, repo, head, sc, nil, 0)
	out, err := b.RunDirect(context.Background(), directCall(t, head, 1, "true"))
	if err != nil {
		t.Fatalf("RunDirect: %v", err)
	}
	if out.Status() != engine.StatusOK {
		t.Fatalf("status = %s, want ok (error %q)", out.Status(), out.Error)
	}
	if out.Verify() == nil || len(out.Verify().ChangedFiles) != 0 {
		t.Errorf("changed_files = %v, want the reply's explicit empty list", out.Verify())
	}
}
