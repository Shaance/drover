package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/Shaance/drover/internal/herdertest"
)

// TestCLIBudgetFlagValidation: --max-tokens and --max-usd reject negative,
// unparsable, NaN and infinite values with exit 2 before any setup.
func TestCLIBudgetFlagValidation(t *testing.T) {
	t.Parallel()

	e := newCLIEnv(t, herdertest.Scenario{})
	script := e.writeScript("one.star", `def main():
    return 1
`)
	for _, tc := range []struct {
		name string
		args []string
	}{
		{"negative max-tokens", []string{"run", script, "--repo", e.repo, "--max-tokens", "-1"}},
		{"unparsable max-tokens", []string{"run", script, "--repo", e.repo, "--max-tokens", "abc"}},
		{"negative max-usd", []string{"run", script, "--repo", e.repo, "--max-usd", "-0.5"}},
		{"NaN max-usd", []string{"run", script, "--repo", e.repo, "--max-usd", "NaN"}},
		{"Inf max-usd", []string{"run", script, "--repo", e.repo, "--max-usd", "+Inf"}},
		{"unparsable max-usd", []string{"run", script, "--repo", e.repo, "--max-usd", "abc"}},
		{"underflow max-usd", []string{"run", script, "--repo", e.repo, "--max-usd", "1e-350"}},
		{"negative underflow max-usd", []string{"run", script, "--repo", e.repo, "--max-usd", "-1e-350"}},
		{"negative zero max-usd", []string{"run", script, "--repo", e.repo, "--max-usd", "-0"}},
		{"above ceiling max-usd", []string{"run", script, "--repo", e.repo, "--max-usd", "9.0000001e9"}},
		{"above ceiling rounding max-usd", []string{"run", script, "--repo", e.repo, "--max-usd", "1000000.00000000005"}},
		{"above ceiling literal max-usd", []string{"run", script, "--repo", e.repo, "--max-usd", "1000000.000000001"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, _, code := e.run(tc.args...)
			if code != 2 {
				t.Errorf("exit %d, want 2", code)
			}
		})
	}
	if runs := e.runs(); len(runs) != 0 {
		t.Errorf("runs %v, want none created before the usage error", runs)
	}
}

// TestCLIUSDZeroLiteralAccepted: a literal that actually denotes zero is a
// valid unlimited budget; only nonzero literals that underflow to zero are
// refused.
func TestCLIUSDZeroLiteralAccepted(t *testing.T) {
	t.Parallel()

	for _, lit := range []string{"0", "0.0", "0e5", ".0"} {
		t.Run(lit, func(t *testing.T) {
			t.Parallel()

			e := newCLIEnv(t, herdertest.Scenario{})
			script := e.writeScript("one.star", `def main():
    return 1
`)
			if _, stderr, code := e.run("run", script, "--repo", e.repo, "--max-usd", lit); code != 0 {
				t.Errorf("--max-usd %s: exit %d, want 0\n%s", lit, code, stderr)
			}
		})
	}
}

// TestCLIResumeUnderflowBudgetMeta: a hand-edited stored max_usd whose
// nonzero literal underflows to zero refuses the resume right after
// meta.json is read, instead of silently meaning unlimited.
func TestCLIResumeUnderflowBudgetMeta(t *testing.T) {
	t.Parallel()

	e := newCLIEnv(t, herdertest.Scenario{})
	script := e.writeScript("one.star", `def main():
    return 1
`)
	if _, stderr, code := e.run("run", script, "--repo", e.repo, "--max-usd", "5"); code != 0 {
		t.Fatalf("run: exit %d\n%s", code, stderr)
	}
	runDir := e.runDir()
	mp := filepath.Join(runDir, "meta.json")
	data, err := os.ReadFile(mp)
	if err != nil {
		t.Fatal(err)
	}
	underflow := bytes.Replace(data, []byte(`"max_usd": 5`), []byte(`"max_usd": 1e-350`), 1)
	if bytes.Equal(underflow, data) {
		t.Fatal(`"max_usd": 5 not found in meta.json`)
	}
	if err := os.WriteFile(mp, underflow, 0o644); err != nil {
		t.Fatal(err)
	}
	_, stderr, code := e.run("resume", e.runs()[0])
	if code != 1 || !strings.Contains(stderr, "bad max_usd") {
		t.Errorf("resume: exit %d stderr %q, want exit 1 naming bad max_usd", code, stderr)
	}
}

// TestCLIBudgetMetaPersistence: the budgets are recorded in meta.json as
// additive omitempty fields and replayed on resume; a run without them keeps
// its meta.json bytes free of the keys.
func TestCLIBudgetMetaPersistence(t *testing.T) {
	t.Parallel()

	e := newCLIEnv(t, herdertest.Scenario{})
	script := e.writeScript("one.star", `def main():
    return 1
`)
	_, stderr, code := e.run("run", script, "--repo", e.repo, "--max-tokens", "1000", "--max-usd", "5.5")
	if code != 0 {
		t.Fatalf("exit %d\n%s", code, stderr)
	}
	m := e.readMeta(t, e.runDir())
	if m["max_tokens"] != float64(1000) || m["max_usd"] != 5.5 {
		t.Errorf("meta budgets = %v / %v, want 1000 / 5.5", m["max_tokens"], m["max_usd"])
	}

	e2 := newCLIEnv(t, herdertest.Scenario{})
	script2 := e2.writeScript("one.star", `def main():
    return 1
`)
	if _, stderr, code := e2.run("run", script2, "--repo", e2.repo); code != 0 {
		t.Fatalf("exit %d\n%s", code, stderr)
	}
	m2 := e2.readMeta(t, e2.runDir())
	if _, ok := m2["max_tokens"]; ok {
		t.Errorf("meta without budgets carries max_tokens: %v", m2["max_tokens"])
	}
	if _, ok := m2["max_usd"]; ok {
		t.Errorf("meta without budgets carries max_usd: %v", m2["max_usd"])
	}
}

// TestCLIResumeBadBudgetMeta: a stored budget that is negative refuses the
// resume right after meta.json is read, before orphan handling or any write.
func TestCLIResumeBadBudgetMeta(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		name  string
		key   string
		value any
		want  string
	}{
		{"negative max_tokens", "max_tokens", float64(-5), "bad max_tokens"},
		{"negative max_usd", "max_usd", -2.5, "bad max_usd"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			e := newCLIEnv(t, herdertest.Scenario{})
			script := e.writeScript("one.star", `def main():
    return 1
`)
			if _, stderr, code := e.run("run", script, "--repo", e.repo); code != 0 {
				t.Fatalf("run: exit %d\n%s", code, stderr)
			}
			runDir := e.runDir()
			m := e.readMeta(t, runDir)
			m[tc.key] = tc.value
			data, err := json.Marshal(m)
			if err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(runDir, "meta.json"), data, 0o644); err != nil {
				t.Fatal(err)
			}
			runID := filepath.Base(runDir)
			_, stderr, code := e.run("resume", runID)
			if code != 1 {
				t.Errorf("exit %d, want 1", code)
			}
			if !strings.Contains(stderr, tc.want) {
				t.Errorf("stderr %q, want it to name %q", stderr, tc.want)
			}
		})
	}
}

// TestCLIBudgetEndToEnd: --max-tokens wired through run → engine → journal:
// a serial two-call workflow whose first call reports 60 tokens stops before
// the second dispatch with a budget error, and the resume replays the stored
// budget from meta.json and refuses again with zero new dispatches.
func TestCLIBudgetEndToEnd(t *testing.T) {
	t.Parallel()

	sc := herdertest.Scenario{Rules: []herdertest.Rule{
		{Cmd: "wait", SetState: "finished", SetReport: "ok report\n",
			AttemptUsage: []herdertest.AttemptUsage{{Attempt: 1, InputTokens: int64p(60), OutputTokens: int64p(0)}}},
	}}
	e := newCLIEnv(t, sc)
	script := e.writeScript("two.star", `def main():
    a = agent("one", model="m", label="a")
    b = agent("two", model="m", label="b")
    return [a, b]
`)
	_, stderr, code := e.run("run", script, "--repo", e.repo, "--route", "m=vibe:m1", "--max-tokens", "50")
	if code != 1 {
		t.Fatalf("exit %d, want 1 (budget stop)\nstderr:\n%s", code, stderr)
	}
	if !strings.Contains(stderr, "budget exceeded") {
		t.Errorf("stderr %q, want a budget exceeded error", stderr)
	}
	if n := e.logCount("dispatch"); n != 1 {
		t.Errorf("dispatches = %d, want 1: stopped before the second dispatch", n)
	}
	// Resume replays the stored budget: the settled call replays and the
	// second dispatch is refused again with no new herder dispatch.
	runID := filepath.Base(e.runDir())
	_, stderr, code = e.run("resume", runID)
	if code != 1 || !strings.Contains(stderr, "budget exceeded") {
		t.Errorf("resume: exit %d, stderr %q, want exit 1 with a budget exceeded error", code, stderr)
	}
	if n := e.logCount("dispatch"); n != 1 {
		t.Errorf("dispatches after resume = %d, want still 1", n)
	}
}

// int64p builds a token count pointer for scripted stub usage.
func int64p(n int64) *int64 { return &n }

// TestStatusUsageTotals: the snapshot aggregates the spend of ALL journaled
// settles — superseded attempts included — and the status header and rows
// render compact totals only when usage is present.
func TestStatusUsageTotals(t *testing.T) {
	t.Parallel()

	at := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
	settle := func(key, path string, attempt int, status, usage string) string {
		return fmt.Sprintf(`{"type":"settle","time":%q,"key":%q,"path":%q,"attempt":%d,"status":%q,"run_ref":"run-%s","value":null,"report":"","error":""%s}`,
			at.UTC().Format(time.RFC3339Nano), key, path, attempt, status, key, usage)
	}
	usageJSON := func(tokens int64, cost float64) string {
		return fmt.Sprintf(`,"usage":{"effective_model":"m","input_tokens":%d,"output_tokens":0,"cost_usd":%v}`, tokens, cost)
	}
	t.Run("totals include superseded attempts", func(t *testing.T) {
		t.Parallel()

		runDir := t.TempDir()
		const runID = "20260102-030405-aa11"
		rulesMeta(t, runDir, runID, "ok", at, "")
		rulesJournal(t, runDir,
			rulesDispatch("k1", "main/agent0", 1, at, ""),
			settle("k1", "main/agent0", 1, "failed", usageJSON(100, 0.5)), // superseded failed attempt
			rulesDispatch("k1", "main/agent0", 2, at, ""),
			settle("k1", "main/agent0", 2, "ok", usageJSON(1400000, 11.75)),
			rulesDispatch("k2", "main/agent1", 1, at, ""),
			settle("k2", "main/agent1", 1, "ok", usageJSON(500, 0)),
		)
		s := rulesBuild(t, runDir, runID, at.Add(time.Minute), false)
		if s.TotalTokens == nil || *s.TotalTokens != 1400600 {
			t.Errorf("TotalTokens = %v, want 1400600 (100 superseded + 1400000 + 500)", s.TotalTokens)
		}
		if s.TotalCostUSD == nil || *s.TotalCostUSD != 12.25 {
			t.Errorf("TotalCostUSD = %v, want 12.25", s.TotalCostUSD)
		}
		if s.TokensPartial || s.CostPartial {
			t.Errorf("partial markers = %v/%v, want false: every settle reported fully", s.TokensPartial, s.CostPartial)
		}
		out := renderText(s, renderOpts{}, at.Add(time.Minute))
		header := strings.SplitN(out, "\n", 2)[0]
		if !strings.Contains(header, "1.4M tok") || !strings.Contains(header, "$12.25") {
			t.Errorf("header %q, want compact totals 1.4M tok and $12.25", header)
		}
		if !strings.Contains(out, "500 tok · $0.00") {
			t.Errorf("rows lack the per-call gloss:\n%s", out)
		}
	})
	t.Run("partial totals carry a plus suffix", func(t *testing.T) {
		t.Parallel()

		runDir := t.TempDir()
		const runID = "20260102-030405-bb22"
		rulesMeta(t, runDir, runID, "ok", at, "")
		rulesJournal(t, runDir,
			rulesDispatch("k1", "main/agent0", 1, at, ""),
			settle("k1", "main/agent0", 1, "ok", usageJSON(1000, 1.5)),
			rulesDispatch("k2", "main/agent1", 1, at, ""),
			settle("k2", "main/agent1", 1, "ok", `,"usage":{"unknown_reason":"cli omitted usage"}`),
		)
		s := rulesBuild(t, runDir, runID, at.Add(time.Minute), false)
		if !s.TokensPartial || !s.CostPartial {
			t.Errorf("partial markers = %v/%v, want both true: one settle's spend is unknown", s.TokensPartial, s.CostPartial)
		}
		if s.TotalTokens == nil || *s.TotalTokens != 1000 {
			t.Errorf("TotalTokens = %v, want 1000 known", s.TotalTokens)
		}
		out := renderText(s, renderOpts{}, at.Add(time.Minute))
		header := strings.SplitN(out, "\n", 2)[0]
		if !strings.Contains(header, "1.0k+ tok") || !strings.Contains(header, "$1.50+") {
			t.Errorf("header %q, want partial totals with + suffixes", header)
		}
		if !strings.Contains(out, "usage unknown: cli omitted usage") {
			t.Errorf("rows lack the unknown-usage gloss:\n%s", out)
		}
	})
	t.Run("mixed executors mark only the partial dimension", func(t *testing.T) {
		t.Parallel()

		runDir := t.TempDir()
		const runID = "20260102-030405-dd44"
		rulesMeta(t, runDir, runID, "ok", at, "")
		rulesJournal(t, runDir,
			rulesDispatch("k1", "main/agent0", 1, at, ""),
			settle("k1", "main/agent0", 1, "ok", usageJSON(1000, 1.5)), // tokens and cost reported
			rulesDispatch("k2", "main/agent1", 1, at, ""),
			// A silent-cost executor: tokens reported, no cost_usd.
			settle("k2", "main/agent1", 1, "ok", `,"usage":{"effective_model":"m","input_tokens":500,"output_tokens":0}`),
		)
		s := rulesBuild(t, runDir, runID, at.Add(time.Minute), false)
		if s.TokensPartial {
			t.Errorf("TokensPartial = true, want false: every settle reported tokens")
		}
		if !s.CostPartial {
			t.Errorf("CostPartial = false, want true: one settle reported no cost")
		}
		if s.TotalTokens == nil || *s.TotalTokens != 1500 {
			t.Errorf("TotalTokens = %v, want 1500", s.TotalTokens)
		}
		if s.TotalCostUSD == nil || *s.TotalCostUSD != 1.5 {
			t.Errorf("TotalCostUSD = %v, want 1.5", s.TotalCostUSD)
		}
		out := renderText(s, renderOpts{}, at.Add(time.Minute))
		header := strings.SplitN(out, "\n", 2)[0]
		if !strings.Contains(header, "1.5k tok · $1.50+") {
			t.Errorf("header %q, want exact tokens with a partial cost: 1.5k tok · $1.50+", header)
		}
		if strings.Contains(header, "1.5k+ tok") {
			t.Errorf("header %q falsely marks the exact token total partial", header)
		}
	})
	t.Run("no usage renders byte-identical", func(t *testing.T) {
		t.Parallel()

		runDir := t.TempDir()
		const runID = "20260102-030405-cc33"
		rulesMeta(t, runDir, runID, "ok", at, "")
		rulesJournal(t, runDir,
			rulesDispatch("k1", "main/agent0", 1, at, ""),
			rulesSettle("k1", "main/agent0", 1, at, "ok", "run-k1"),
		)
		s := rulesBuild(t, runDir, runID, at.Add(time.Minute), false)
		if s.TotalTokens != nil || s.TotalCostUSD != nil || s.TokensPartial || s.CostPartial {
			t.Errorf("totals = %v / %v / %v / %v, want all zero", s.TotalTokens, s.TotalCostUSD, s.TokensPartial, s.CostPartial)
		}
		out := renderText(s, renderOpts{}, at.Add(time.Minute))
		if strings.Contains(out, "tok") || strings.Contains(out, "$") {
			t.Errorf("usage-free status mentions spend:\n%s", out)
		}
		// The --json snapshot omits the usage keys entirely.
		data, err := json.Marshal(s)
		if err != nil {
			t.Fatal(err)
		}
		for _, key := range []string{"total_tokens", "total_cost_usd", "tokens_partial", "cost_partial", "tokens", "cost_usd", "usage_unknown"} {
			if strings.Contains(string(data), `"`+key+`"`) {
				t.Errorf("usage-free snapshot carries %q: %s", key, data)
			}
		}
	})
}

// TestParseUSDLiteralExactCeiling: the ceiling is checked against the
// literal's exact decimal value, so a literal whose true value exceeds
// $1,000,000 but rounds down to it in float64 is still rejected, while
// exact-limit and sub-nano positive literals are accepted.
func TestParseUSDLiteralExactCeiling(t *testing.T) {
	t.Parallel()

	for _, lit := range []string{"1000000.000000001", "1000000.00000000005", "1000000.0000000001", "1000000.5", "9000000000.0000001"} {
		if v, ok := parseUSDLiteral(lit); ok {
			t.Errorf("parseUSDLiteral(%q) = (%v, true), want rejection (exact value above the ceiling)", lit, v)
		}
	}
	for _, lit := range []string{"1000000", "999999.999999999", "0.8", "1e-12", "0", "0.000", "1e6"} {
		if _, ok := parseUSDLiteral(lit); !ok {
			t.Errorf("parseUSDLiteral(%q) rejected, want acceptance", lit)
		}
	}
	if _, ok := parseUSDLiteral("1e-350"); ok {
		t.Error("parseUSDLiteral(1e-350) accepted a nonzero literal underflowing to zero")
	}
}

// TestReadMetaNullMaxUSD: a stored "max_usd": null reads as no budget (0),
// not as a validation failure.
func TestReadMetaNullMaxUSD(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	data := []byte(`{"version": 2, "run_id": "r", "repo": "/repo", "max_usd": null}`)
	if err := os.WriteFile(filepath.Join(dir, "meta.json"), data, 0o644); err != nil {
		t.Fatal(err)
	}
	m, err := readMeta(dir)
	if err != nil {
		t.Fatalf("readMeta with null max_usd: %v", err)
	}
	if m.MaxUSD != 0 {
		t.Errorf("MaxUSD = %v, want 0 for a null literal", m.MaxUSD)
	}
}
