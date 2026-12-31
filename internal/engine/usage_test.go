package engine

import (
	"encoding/json"
	"math"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
)

func int64p(n int64) *int64       { return &n }
func float64p(f float64) *float64 { return &f }

// mustReadFile reads a run directory file or fails the test.
func mustReadFile(t *testing.T, runDir string) []byte {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(runDir, "journal.jsonl"))
	if err != nil {
		t.Fatalf("reading journal: %v", err)
	}
	return data
}

// tokUsage builds a known token usage with no cost.
func tokUsage(in, out int64) *Usage {
	return &Usage{EffectiveModel: "m", InputTokens: int64p(in), OutputTokens: int64p(out)}
}

func TestUsageTotalTokens(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		name string
		u    *Usage
		want int64
		ok   bool
	}{
		{"nil usage", nil, 0, false},
		{"unknown reason", &Usage{UnknownReason: "cli omitted", InputTokens: int64p(1), OutputTokens: int64p(2)}, 0, false},
		{"missing input", &Usage{OutputTokens: int64p(2)}, 0, false},
		{"missing output", &Usage{InputTokens: int64p(1)}, 0, false},
		{"negative input", &Usage{InputTokens: int64p(-1), OutputTokens: int64p(2)}, 0, false},
		{"overflow", &Usage{InputTokens: int64p(math.MaxInt64), OutputTokens: int64p(1)}, 0, false},
		{"reported zero is known", &Usage{InputTokens: int64p(0), OutputTokens: int64p(0)}, 0, true},
		{"sum", tokUsage(3, 4), 7, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, ok := tc.u.TotalTokens()
			if ok != tc.ok || got != tc.want {
				t.Errorf("TotalTokens() = (%d, %v), want (%d, %v)", got, ok, tc.want, tc.ok)
			}
		})
	}
}

func TestUsageKnownCostUSD(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		name string
		u    *Usage
		want float64
		ok   bool
	}{
		{"nil usage", nil, 0, false},
		{"unknown reason", &Usage{UnknownReason: "x", CostUSD: float64p(1)}, 0, false},
		{"absent cost", &Usage{}, 0, false},
		{"NaN", &Usage{CostUSD: float64p(math.NaN())}, 0, false},
		{"+Inf", &Usage{CostUSD: float64p(math.Inf(1))}, 0, false},
		{"negative", &Usage{CostUSD: float64p(-0.5)}, 0, false},
		{"reported zero is known", &Usage{CostUSD: float64p(0)}, 0, true},
		{"cost", &Usage{CostUSD: float64p(1.25)}, 1.25, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, ok := tc.u.KnownCostUSD()
			if ok != tc.ok || got != tc.want {
				t.Errorf("KnownCostUSD() = (%v, %v), want (%v, %v)", got, ok, tc.want, tc.ok)
			}
		})
	}
}

func TestMergeUsage(t *testing.T) {
	t.Parallel()

	t.Run("both absent stay absent", func(t *testing.T) {
		if m := MergeUsage(nil, nil); m != nil {
			t.Errorf("MergeUsage(nil, nil) = %+v, want nil", m)
		}
	})
	t.Run("known sides sum and latest model wins", func(t *testing.T) {
		a := &Usage{EffectiveModel: "m1", InputTokens: int64p(10), OutputTokens: int64p(5), CostUSD: float64p(0.5), Source: "s1"}
		b := &Usage{EffectiveModel: "m2", InputTokens: int64p(1), OutputTokens: int64p(2), CostUSD: float64p(0.25), Source: "s2"}
		m := MergeUsage(a, b)
		if n, ok := m.TotalTokens(); !ok || n != 18 {
			t.Errorf("merged tokens = (%d, %v), want (18, true)", n, ok)
		}
		if c, ok := m.KnownCostUSD(); !ok || c != 0.75 {
			t.Errorf("merged cost = (%v, %v), want (0.75, true)", c, ok)
		}
		if m.EffectiveModel != "m2" || m.Source != "s2" {
			t.Errorf("merged model/source = %q/%q, want m2/s2", m.EffectiveModel, m.Source)
		}
	})
	t.Run("one absent side is unknown", func(t *testing.T) {
		for _, m := range []*Usage{MergeUsage(tokUsage(1, 1), nil), MergeUsage(nil, tokUsage(1, 1))} {
			if m == nil || m.UnknownReason == "" {
				t.Fatalf("merged = %+v, want an unknown usage", m)
			}
			if _, ok := m.TotalTokens(); ok {
				t.Errorf("merged tokens known despite an absent side")
			}
		}
	})
	t.Run("unknown reason propagates", func(t *testing.T) {
		m := MergeUsage(tokUsage(1, 1), &Usage{UnknownReason: "turn 2 unreported"})
		if m.UnknownReason != "turn 2 unreported" {
			t.Errorf("merged reason = %q, want propagation", m.UnknownReason)
		}
	})
	t.Run("cost stays nil when either side lacks it", func(t *testing.T) {
		a := &Usage{InputTokens: int64p(1), OutputTokens: int64p(1), CostUSD: float64p(1)}
		b := &Usage{InputTokens: int64p(1), OutputTokens: int64p(1)}
		if m := MergeUsage(a, b); m.CostUSD != nil {
			t.Errorf("merged cost = %v, want nil", *m.CostUSD)
		}
	})
}

// twoCallScript runs two serial agent calls, the DESIGN.md budget exit test's
// workflow shape.
const twoCallScript = `def main():
    a = agent("one", model="m", label="a")
    b = agent("two", model="m", label="b")
    return [a, b]
`

// TestBudgetSerialTwoCalls is the DESIGN.md exit test: a serial two-call
// workflow with a budget below one call's usage stops before the second
// dispatch with a budget error, and the stop persists across a resume from
// journal.jsonl.
func TestBudgetSerialTwoCalls(t *testing.T) {
	t.Parallel()

	newFake := func() *fakeExec {
		return &fakeExec{outcomeFor: map[string]Outcome{
			"a": OK("ra", "run-a").WithUsage(tokUsage(60, 0)),
		}}
	}
	fake := newFake()
	cfg := testConfig(t, fake, fakeResolver{})
	cfg.MaxTokens = 50 // below one call's 60 tokens
	_, err := runScript(t, cfg, twoCallScript, "")
	if err == nil || !strings.Contains(err.Error(), "budget exceeded") {
		t.Fatalf("run error = %v, want a budget exceeded error", err)
	}
	if n := fake.numCalls(); n != 1 {
		t.Fatalf("executor calls = %d, want 1: stopped before the second dispatch", n)
	}
	lines := readJournal(t, cfg.RunDir)
	if d := dispatchesOf(lines); len(d) != 1 {
		t.Fatalf("dispatch lines = %d, want 1", len(d))
	}
	settles := settlesOf(lines)
	if len(settles) != 1 {
		t.Fatalf("settle lines = %d, want 1", len(settles))
	}
	if settles[0].Usage == nil {
		t.Fatal("settle line carries no usage")
	}
	if n, ok := settles[0].Usage.TotalTokens(); !ok || n != 60 {
		t.Errorf("settled usage tokens = (%d, %v), want (60, true)", n, ok)
	}
	// Resume: the journaled spend is reloadable, the settled call replays,
	// and the second dispatch is refused again with zero executor calls.
	fake2 := newFake()
	cfg.Exec = fake2
	_, err = runScript(t, cfg, twoCallScript, "")
	if err == nil || !strings.Contains(err.Error(), "budget exceeded") {
		t.Fatalf("resume error = %v, want a budget exceeded error", err)
	}
	if n := fake2.numCalls(); n != 0 {
		t.Errorf("resume made %d executor calls, want 0", n)
	}
}

// TestBudgetFailClosedUnknown: a set budget refuses new dispatches when prior
// spend is unknown — no usage reported, an explicit unknown reason, or a
// missing cost under --max-usd — while a fully reported spend within budget
// runs to completion.
func TestBudgetFailClosedUnknown(t *testing.T) {
	t.Parallel()

	t.Run("no usage reported", func(t *testing.T) {
		fake := &fakeExec{} // default outcomes carry no usage
		cfg := testConfig(t, fake, fakeResolver{})
		cfg.MaxTokens = 100
		_, err := runScript(t, cfg, twoCallScript, "")
		if err == nil || !strings.Contains(err.Error(), "budget error") || !strings.Contains(err.Error(), "fail closed") {
			t.Fatalf("run error = %v, want a fail-closed budget error", err)
		}
		if n := fake.numCalls(); n != 1 {
			t.Errorf("executor calls = %d, want 1", n)
		}
	})
	t.Run("explicit unknown reason", func(t *testing.T) {
		fake := &fakeExec{outcomeFor: map[string]Outcome{
			"a": OK("ra", "run-a").WithUsage(&Usage{UnknownReason: "cli omitted usage"}),
		}}
		cfg := testConfig(t, fake, fakeResolver{})
		cfg.MaxTokens = 100
		_, err := runScript(t, cfg, twoCallScript, "")
		if err == nil || !strings.Contains(err.Error(), "cli omitted usage") {
			t.Fatalf("run error = %v, want it to name the unknown reason", err)
		}
	})
	t.Run("cost unknown under max-usd", func(t *testing.T) {
		fake := &fakeExec{outcomeFor: map[string]Outcome{
			"a": OK("ra", "run-a").WithUsage(tokUsage(10, 5)), // tokens known, no cost
		}}
		cfg := testConfig(t, fake, fakeResolver{})
		cfg.MaxUSD = 1.0
		_, err := runScript(t, cfg, twoCallScript, "")
		if err == nil || !strings.Contains(err.Error(), "budget error") {
			t.Fatalf("run error = %v, want a fail-closed budget error", err)
		}
	})
	t.Run("reported spend within budget runs", func(t *testing.T) {
		u := tokUsage(10, 5)
		u.CostUSD = float64p(0.5)
		fake := &fakeExec{outcomeFor: map[string]Outcome{"a": OK("ra", "run-a").WithUsage(u)}}
		cfg := testConfig(t, fake, fakeResolver{})
		cfg.MaxTokens = 100
		cfg.MaxUSD = 10.0
		if _, err := runScript(t, cfg, twoCallScript, ""); err != nil {
			t.Fatalf("run: %v", err)
		}
		if n := fake.numCalls(); n != 2 {
			t.Errorf("executor calls = %d, want 2", n)
		}
	})
	t.Run("zero budget is unlimited despite unknown usage", func(t *testing.T) {
		fake := &fakeExec{}
		cfg := testConfig(t, fake, fakeResolver{})
		if _, err := runScript(t, cfg, twoCallScript, ""); err != nil {
			t.Fatalf("run: %v", err)
		}
		if n := fake.numCalls(); n != 2 {
			t.Errorf("executor calls = %d, want 2", n)
		}
	})
}

// TestBudgetChargesFailedRetry: a failed attempt's spend is charged and
// survives supersession — two failed attempts of one key total 120 tokens,
// so a 100-token budget refuses the third dispatch on resume.
func TestBudgetChargesFailedRetry(t *testing.T) {
	t.Parallel()

	const script = `def main():
    return agent("one", model="m", label="a")
`
	newFake := func() *fakeExec {
		return &fakeExec{outcomeFor: map[string]Outcome{
			"a": Failed("", "run-a", "boom").WithUsage(tokUsage(60, 0)),
		}}
	}
	cfg := testConfig(t, newFake(), fakeResolver{})
	cfg.MaxTokens = 100
	if _, err := runScript(t, cfg, script, ""); err != nil {
		t.Fatalf("run 1: %v", err)
	}
	cfg.Exec = newFake()
	if _, err := runScript(t, cfg, script, ""); err != nil {
		t.Fatalf("run 2: %v", err)
	}
	fake3 := newFake()
	cfg.Exec = fake3
	_, err := runScript(t, cfg, script, "")
	if err == nil || !strings.Contains(err.Error(), "budget exceeded") {
		t.Fatalf("run 3 error = %v, want a budget exceeded error", err)
	}
	if n := fake3.numCalls(); n != 0 {
		t.Errorf("run 3 made %d executor calls, want 0", n)
	}
	// The read-only summary counts both superseded failed attempts.
	_, sum, err := ReadStateAndUsage(cfg.RunDir)
	if err != nil {
		t.Fatalf("ReadStateAndUsage: %v", err)
	}
	if !sum.Present || sum.TokensPartial || sum.Tokens == nil || *sum.Tokens != 120 {
		t.Errorf("summary = %+v, want present, complete, 120 tokens", sum)
	}
}

// TestBudgetChargesCorrectiveTurn: the settle line carries the merged spend
// of the first turn and its correction, and the budget gate consults the
// first turn's known spend before launching the corrective turn.
func TestBudgetChargesCorrectiveTurn(t *testing.T) {
	t.Parallel()

	const script = `
SCHEMA = {"type": "object", "properties": {"x": {"type": "integer"}}, "required": ["x"]}
def main():
    a = agent("p", model="m", label="a", schema=SCHEMA)
    b = agent("q", model="m", label="b")
    return [a, b]
`
	const invalid = "Report.\n```json\n{\"x\": \"no\"}\n```\n"
	const valid = "Fixed.\n```json\n{\"x\": 1}\n```\n"
	newFake := func() *fakeExec {
		return &fakeExec{
			outcomeFor:        map[string]Outcome{"a": OK(invalid, "run-a").WithUsage(tokUsage(60, 0))},
			correctOutcomeFor: map[string]Outcome{"a": OK(valid, "run-a").WithUsage(tokUsage(30, 20))},
		}
	}
	t.Run("merged spend charged at settle", func(t *testing.T) {
		fake := newFake()
		cfg := testConfig(t, fake, fakeResolver{})
		cfg.MaxTokens = 100 // 60 first turn passes the pre-correction gate; 110 merged does not
		_, err := runScript(t, cfg, script, "")
		if err == nil || !strings.Contains(err.Error(), "budget exceeded") {
			t.Fatalf("run error = %v, want a budget exceeded error before call b", err)
		}
		if n := fake.numCalls(); n != 1 {
			t.Errorf("executor calls = %d, want 1 (b never dispatched)", n)
		}
		if len(fake.correctCalls) != 1 {
			t.Fatalf("corrections = %d, want 1", len(fake.correctCalls))
		}
		settles := settlesOf(readJournal(t, cfg.RunDir))
		if len(settles) != 1 || settles[0].Usage == nil {
			t.Fatalf("settles = %+v, want one settle with usage", settles)
		}
		if n, ok := settles[0].Usage.TotalTokens(); !ok || n != 110 {
			t.Errorf("merged settle tokens = (%d, %v), want (110, true): 60 + 50 charged", n, ok)
		}
	})
	t.Run("first turn spend refuses the corrective turn", func(t *testing.T) {
		fake := newFake()
		cfg := testConfig(t, fake, fakeResolver{})
		cfg.MaxTokens = 50 // below the first turn's 60 tokens
		_, err := runScript(t, cfg, script, "")
		if err == nil || !strings.Contains(err.Error(), "refusing the corrective turn") {
			t.Fatalf("run error = %v, want the corrective turn refused", err)
		}
		if len(fake.correctCalls) != 0 {
			t.Errorf("corrections = %d, want 0: the correction never launched", len(fake.correctCalls))
		}
		if n := settlesOf(readJournal(t, cfg.RunDir)); len(n) != 0 {
			t.Errorf("settle lines = %d, want 0: the attempt stays open", len(n))
		}
	})
}

// TestUsageJournalCompat: settles without usage keep their v0 bytes, settles
// with usage carry it, ReadState projects it, and the summary aggregates every
// settle line while a usage-free journal projects the zero summary.
func TestUsageJournalCompat(t *testing.T) {
	t.Parallel()

	t.Run("no-usage settle bytes unchanged", func(t *testing.T) {
		fake := &fakeExec{}
		cfg := testConfig(t, fake, fakeResolver{})
		if _, err := runScript(t, cfg, `def main():
    return agent("one", model="m", label="a")
`, ""); err != nil {
			t.Fatalf("run: %v", err)
		}
		data := mustReadFile(t, cfg.RunDir)
		if strings.Contains(string(data), "usage") {
			t.Errorf("usage-free journal mentions usage:\n%s", data)
		}
		_, sum, err := ReadStateAndUsage(cfg.RunDir)
		if err != nil {
			t.Fatalf("ReadStateAndUsage: %v", err)
		}
		if sum.Present || sum.Tokens != nil || sum.CostUSD != nil || sum.TokensPartial || sum.CostPartial {
			t.Errorf("summary = %+v, want the zero summary", sum)
		}
	})
	t.Run("usage settle round-trips through ReadState", func(t *testing.T) {
		u := tokUsage(7, 3)
		u.CostUSD = float64p(0.25)
		fake := &fakeExec{outcomeFor: map[string]Outcome{"a": OK("ra", "run-a").WithUsage(u)}}
		cfg := testConfig(t, fake, fakeResolver{})
		if _, err := runScript(t, cfg, `def main():
    return agent("one", model="m", label="a")
`, ""); err != nil {
			t.Fatalf("run: %v", err)
		}
		states, err := ReadState(cfg.RunDir)
		if err != nil {
			t.Fatalf("ReadState: %v", err)
		}
		if len(states) != 1 || states[0].Usage == nil {
			t.Fatalf("states = %+v, want one state with usage", states)
		}
		if n, ok := states[0].Usage.TotalTokens(); !ok || n != 10 {
			t.Errorf("projected tokens = (%d, %v), want (10, true)", n, ok)
		}
		if c, ok := states[0].Usage.KnownCostUSD(); !ok || c != 0.25 {
			t.Errorf("projected cost = (%v, %v), want (0.25, true)", c, ok)
		}
		_, sum, err := ReadStateAndUsage(cfg.RunDir)
		if err != nil {
			t.Fatalf("ReadStateAndUsage: %v", err)
		}
		if !sum.Present || sum.TokensPartial || sum.CostPartial || sum.Tokens == nil || *sum.Tokens != 10 ||
			sum.CostUSD == nil || *sum.CostUSD != 0.25 {
			t.Errorf("summary = %+v, want present complete 10 tokens $0.25", sum)
		}
		// The settle line carries the usage field on the wire.
		var line map[string]json.RawMessage
		for _, ln := range strings.Split(strings.TrimSpace(string(mustReadFile(t, cfg.RunDir))), "\n") {
			if strings.Contains(ln, `"settle"`) {
				if err := json.Unmarshal([]byte(ln), &line); err != nil {
					t.Fatal(err)
				}
			}
		}
		if _, ok := line["usage"]; !ok {
			t.Errorf("settle line carries no usage key: %v", line)
		}
	})
}

// TestUSDToNanosCeilingAndSubNano: the accounting ceiling is $1,000,000,
// where every integer nano-dollar is exact in float64; above-ceiling,
// negative and non-finite amounts fail closed, and a positive sub-nano
// amount charges conservatively as 1 nano-dollar instead of a free zero.
func TestUSDToNanosCeilingAndSubNano(t *testing.T) {
	t.Parallel()

	if n, ok := usdToNanos(1e6); !ok || n != 1_000_000_000_000_000 {
		t.Errorf("usdToNanos(1e6) = (%d, %v), want (1000000000000000, true)", n, ok)
	}
	if _, ok := usdToNanos(1000000.000000001); ok {
		t.Error("usdToNanos accepted an above-ceiling amount")
	}
	if _, ok := usdToNanos(-0.5); ok {
		t.Error("usdToNanos accepted a negative amount")
	}
	if _, ok := usdToNanos(math.NaN()); ok {
		t.Error("usdToNanos accepted NaN")
	}
	if _, ok := usdToNanos(math.Inf(1)); ok {
		t.Error("usdToNanos accepted +Inf")
	}
	if n, ok := usdToNanos(1e-12); !ok || n < 1 {
		t.Errorf("usdToNanos(1e-12) = (%d, %v), want a conservative >= 1 nano-dollar, not a free 0", n, ok)
	}
	if n, ok := usdToNanos(0); !ok || n != 0 {
		t.Errorf("usdToNanos(0) = (%d, %v), want (0, true)", n, ok)
	}
	// A sub-nano cost is known spend: a set budget counts it, never free.
	u := &Usage{CostUSD: float64p(1e-12)}
	if n, ok := u.KnownCostNanos(); !ok || n < 1 {
		t.Errorf("KnownCostNanos(1e-12) = (%d, %v), want >= 1", n, ok)
	}
	// The ceiling top stays exact through a merge: $999999.99 + $0.01.
	m := MergeUsage(costUsage(999999.99), costUsage(0.01))
	if n, ok := m.KnownCostNanos(); !ok || n != 1_000_000_000_000_000 {
		t.Errorf("merged ceiling cost = (%d, %v), want exactly 1e15 nanos", n, ok)
	}
}

// TestUSDToNanosExactDecimal: the conversion parses the shortest exact
// decimal string — already-exact nano-dollar values stay exact, any nonzero
// digit beyond the 9th fractional digit rounds the charge up (carrying into
// the whole part), and the nano-to-USD float conversion round-trips back
// through the parser to the same nano-dollars.
func TestUSDToNanosExactDecimal(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		v    float64
		want int64
	}{
		{0.1, 100_000_000},
		{0.500000002, 500_000_002},    // 9 decimals: exact
		{0.1000000004, 100_000_001},   // 10th digit nonzero: rounds up
		{0.3333333334, 333_333_334},   // rounds up
		{0.9999999996, 1_000_000_000}, // rounds up, carrying into the whole part
		{1e-12, 1},                    // positive sub-nano charges 1 nano
		{999999.99, 999_999_990_000_000},
	} {
		if n, ok := usdToNanos(tc.v); !ok || n != tc.want {
			t.Errorf("usdToNanos(%v) = (%d, %v), want (%d, true)", tc.v, n, ok, tc.want)
		}
	}
	// The merged-cost float formats back to its exact decimal string.
	if s := strconv.FormatFloat(float64(666_666_668)/usdScale, 'f', -1, 64); s != "0.666666668" {
		t.Errorf("FormatFloat(666666668 nanos in USD) = %q, want %q", s, "0.666666668")
	}
	// Round-trip: every integer nano-dollar in range survives the float
	// conversion and re-parses to itself (boundaries plus a wide stride).
	for _, n := range []int64{0, 1, 2, 999_999_999, 1_000_000_001, 666_666_668, 500_000_002, 123_456_789_012_345, 999_999_999_999_999, maxUSDNanos} {
		if got, ok := usdToNanos(float64(n) / usdScale); !ok || got != n {
			t.Errorf("round-trip usdToNanos(float64(%d)/1e9) = (%d, %v), want (%d, true)", n, got, ok, n)
		}
	}
	for n := int64(0); n <= maxUSDNanos; n += 99_999_999_977 {
		if got, ok := usdToNanos(float64(n) / usdScale); !ok || got != n {
			t.Fatalf("round-trip usdToNanos(float64(%d)/1e9) = (%d, %v), want (%d, true)", n, got, ok, n)
		}
	}
}
