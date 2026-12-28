package engine

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
)

// costUsage builds a usage carrying only a cost (tokens unreported).
func costUsage(c float64) *Usage {
	return &Usage{EffectiveModel: "m", CostUSD: float64p(c)}
}

// TestBudgetTokenOverflowFailsClosed: two individually valid settles whose
// aggregate overflows int64 latch an irreversible unknown state — live and on
// journal reload — so the budget fails closed instead of wrapping negative,
// and the summary stays JSON-serializable.
func TestBudgetTokenOverflowFailsClosed(t *testing.T) {
	const script = `def main():
    a = agent("one", model="m", label="a")
    b = agent("two", model="m", label="b")
    c = agent("three", model="m", label="c")
    return [a, b, c]
`
	newFake := func() *fakeExec {
		return &fakeExec{outcomeFor: map[string]Outcome{
			"a": OK("ra", "run-a").WithUsage(tokUsage(math.MaxInt64-10, 0)),
			"b": OK("rb", "run-b").WithUsage(tokUsage(20, 0)),
		}}
	}
	fake := newFake()
	cfg := testConfig(t, fake, fakeResolver{})
	cfg.MaxTokens = math.MaxInt64
	_, err := runScript(t, cfg, script, "")
	if err == nil || !strings.Contains(err.Error(), "token total overflow") {
		t.Fatalf("run error = %v, want a fail-closed token overflow error", err)
	}
	if n := fake.numCalls(); n != 2 {
		t.Fatalf("executor calls = %d, want 2: the third dispatch is refused", n)
	}
	// The summary never presents a wrapped negative and stays marshalable.
	sum, err := ReadUsageSummary(cfg.RunDir)
	if err != nil {
		t.Fatalf("ReadUsageSummary: %v", err)
	}
	if sum.Tokens == nil || *sum.Tokens != math.MaxInt64-10 || !sum.TokensPartial {
		t.Errorf("summary = %+v, want the pre-overflow lower bound marked partial", sum)
	}
	if _, err := json.Marshal(sum); err != nil {
		t.Errorf("summary does not marshal: %v", err)
	}
	// Reload: the journal replay latches the same overflow and refuses again.
	fake2 := newFake()
	cfg.Exec = fake2
	_, err = runScript(t, cfg, script, "")
	if err == nil || !strings.Contains(err.Error(), "token total overflow") {
		t.Fatalf("reload error = %v, want a fail-closed token overflow error", err)
	}
	if n := fake2.numCalls(); n != 0 {
		t.Errorf("reload made %d executor calls, want 0", n)
	}
}

// TestBudgetExactUSDLimits: decimal USD limits hold exactly in nano-dollar
// accounting — $0.70 + $0.10 stops at --max-usd 0.8 and ten $0.10 settles
// stop at --max-usd 1.0 — while a genuinely below-limit spend still admits.
func TestBudgetExactUSDLimits(t *testing.T) {
	t.Run("0.70 + 0.10 stops at 0.8", func(t *testing.T) {
		const script = `def main():
    a = agent("one", model="m", label="a")
    b = agent("two", model="m", label="b")
    c = agent("three", model="m", label="c")
    return [a, b, c]
`
		fake := &fakeExec{outcomeFor: map[string]Outcome{
			"a": OK("ra", "run-a").WithUsage(costUsage(0.70)),
			"b": OK("rb", "run-b").WithUsage(costUsage(0.10)),
		}}
		cfg := testConfig(t, fake, fakeResolver{})
		cfg.MaxUSD = 0.8
		_, err := runScript(t, cfg, script, "")
		if err == nil || !strings.Contains(err.Error(), "budget exceeded") {
			t.Fatalf("run error = %v, want a budget exceeded error at exactly $0.80", err)
		}
		if n := fake.numCalls(); n != 2 {
			t.Errorf("executor calls = %d, want 2: $0.70 + $0.10 reaches $0.80 exactly", n)
		}
	})
	t.Run("ten times 0.10 stops at 1.0", func(t *testing.T) {
		const script = `def main():
    return [agent("t%d" % i, model="m", label="t%d" % i) for i in range(11)]
`
		outcomes := map[string]Outcome{}
		for i := 0; i < 11; i++ {
			label := fmt.Sprintf("t%d", i)
			outcomes[label] = OK("r", "run-"+label).WithUsage(costUsage(0.10))
		}
		fake := &fakeExec{outcomeFor: outcomes}
		cfg := testConfig(t, fake, fakeResolver{})
		cfg.MaxUSD = 1.0
		_, err := runScript(t, cfg, script, "")
		if err == nil || !strings.Contains(err.Error(), "budget exceeded") {
			t.Fatalf("run error = %v, want a budget exceeded error at exactly $1.00", err)
		}
		if n := fake.numCalls(); n != 10 {
			t.Errorf("executor calls = %d, want 10: ten $0.10 settles reach $1.00 exactly", n)
		}
	})
	t.Run("999999.99 + 0.01 stops at 1000000", func(t *testing.T) {
		const script = `def main():
    a = agent("one", model="m", label="a")
    b = agent("two", model="m", label="b")
    c = agent("three", model="m", label="c")
    return [a, b, c]
`
		fake := &fakeExec{outcomeFor: map[string]Outcome{
			"a": OK("ra", "run-a").WithUsage(costUsage(999999.99)),
			"b": OK("rb", "run-b").WithUsage(costUsage(0.01)),
			"c": OK("rc", "run-c").WithUsage(costUsage(0.01)),
		}}
		cfg := testConfig(t, fake, fakeResolver{})
		cfg.MaxUSD = 1000000
		_, err := runScript(t, cfg, script, "")
		if err == nil || !strings.Contains(err.Error(), "budget exceeded") {
			t.Fatalf("run error = %v, want a budget exceeded error at exactly $1000000", err)
		}
		if n := fake.numCalls(); n != 2 {
			t.Errorf("executor calls = %d, want 2: $999999.99 + $0.01 reaches $1000000 exactly", n)
		}
	})
	t.Run("genuinely below limit still admits", func(t *testing.T) {
		const script = `def main():
    a = agent("one", model="m", label="a")
    b = agent("two", model="m", label="b")
    c = agent("three", model="m", label="c")
    return [a, b, c]
`
		fake := &fakeExec{outcomeFor: map[string]Outcome{
			"a": OK("ra", "run-a").WithUsage(costUsage(0.70)),
			"b": OK("rb", "run-b").WithUsage(costUsage(0.05)),
			"c": OK("rc", "run-c").WithUsage(costUsage(0.04)),
		}}
		cfg := testConfig(t, fake, fakeResolver{})
		cfg.MaxUSD = 0.8
		if _, err := runScript(t, cfg, script, ""); err != nil {
			t.Fatalf("run: %v (total $0.79 is below $0.80)", err)
		}
		if n := fake.numCalls(); n != 3 {
			t.Errorf("executor calls = %d, want 3", n)
		}
	})
}

// TestBudgetHugeCostFailsClosed: costs above the nano-dollar ceiling are
// unknown spend — a set budget fails closed on them, and an unbudgeted run
// keeps status JSON serializable (no +Inf aggregate).
func TestBudgetHugeCostFailsClosed(t *testing.T) {
	const script = `def main():
    a = agent("one", model="m", label="a")
    b = agent("two", model="m", label="b")
    return [a, b]
`
	newFake := func() *fakeExec {
		return &fakeExec{outcomeFor: map[string]Outcome{
			"a": OK("ra", "run-a").WithUsage(costUsage(1e308)),
			"b": OK("rb", "run-b").WithUsage(costUsage(1e308)),
		}}
	}
	t.Run("budgeted run refuses the second dispatch", func(t *testing.T) {
		fake := newFake()
		cfg := testConfig(t, fake, fakeResolver{})
		cfg.MaxUSD = 100
		_, err := runScript(t, cfg, script, "")
		if err == nil || !strings.Contains(err.Error(), "fail closed") {
			t.Fatalf("run error = %v, want a fail-closed budget error", err)
		}
		if n := fake.numCalls(); n != 1 {
			t.Errorf("executor calls = %d, want 1", n)
		}
	})
	t.Run("unbudgeted run keeps status JSON serializable", func(t *testing.T) {
		fake := newFake()
		cfg := testConfig(t, fake, fakeResolver{})
		if _, err := runScript(t, cfg, script, ""); err != nil {
			t.Fatalf("run: %v", err)
		}
		sum, err := ReadUsageSummary(cfg.RunDir)
		if err != nil {
			t.Fatalf("ReadUsageSummary: %v", err)
		}
		if sum.CostUSD != nil {
			t.Errorf("CostUSD = %v, want nil (both costs above the ceiling are unknown)", *sum.CostUSD)
		}
		if _, err := json.Marshal(sum); err != nil {
			t.Errorf("summary does not marshal: %v", err)
		}
		// The reload path agrees: no +Inf aggregate from two finite costs.
		states, sum2, err := ReadStateAndUsage(cfg.RunDir)
		if err != nil {
			t.Fatalf("ReadStateAndUsage: %v", err)
		}
		if len(states) != 2 || sum2.CostUSD != nil {
			t.Errorf("reload = %d states, cost %v; want 2 states, nil cost", len(states), sum2.CostUSD)
		}
	})
}

// TestMergeUsageRejectsInvalidOperands: corrective merging validates each
// operand independently — a negative or non-finite or overflowing side never
// launders into a known total, per spend dimension.
func TestMergeUsageRejectsInvalidOperands(t *testing.T) {
	t.Run("negative corrective cost does not launder", func(t *testing.T) {
		a := &Usage{InputTokens: int64p(10), OutputTokens: int64p(5), CostUSD: float64p(0.75)}
		b := &Usage{InputTokens: int64p(1), OutputTokens: int64p(1), CostUSD: float64p(-0.50)}
		m := MergeUsage(a, b)
		if m.CostUSD != nil {
			t.Errorf("merged CostUSD = %v, want nil (negative operand rejected)", *m.CostUSD)
		}
		if _, ok := m.KnownCostUSD(); ok {
			t.Errorf("merged cost known despite a negative corrective cost")
		}
		// The other dimension is not corrupted: tokens still sum.
		if n, ok := m.TotalTokens(); !ok || n != 17 {
			t.Errorf("merged tokens = (%d, %v), want (17, true)", n, ok)
		}
	})
	t.Run("negative tokens do not launder", func(t *testing.T) {
		a := &Usage{InputTokens: int64p(-100), OutputTokens: int64p(0)}
		b := &Usage{InputTokens: int64p(150), OutputTokens: int64p(0)}
		m := MergeUsage(a, b)
		if _, ok := m.TotalTokens(); ok {
			t.Errorf("merged tokens known despite a negative operand (-100 + 150 laundered)")
		}
	})
	t.Run("overflowing merged cost is unknown", func(t *testing.T) {
		// Each side is inside the ceiling; the nano sum overflows int64.
		m := MergeUsage(costUsage(5e9), costUsage(5e9))
		if m.CostUSD != nil {
			t.Errorf("merged CostUSD = %v, want nil (nano sum overflows)", *m.CostUSD)
		}
		if _, ok := m.KnownCostUSD(); ok {
			t.Errorf("merged cost known despite the overflowing sum")
		}
	})
	t.Run("huge costs are unknown", func(t *testing.T) {
		m := MergeUsage(costUsage(1e308), costUsage(1e308))
		if m.CostUSD != nil {
			t.Errorf("merged CostUSD = %v, want nil", *m.CostUSD)
		}
	})
	t.Run("NaN cost never reaches the merged result or the journal", func(t *testing.T) {
		m := MergeUsage(costUsage(math.NaN()), costUsage(1.0))
		if m.CostUSD != nil {
			t.Errorf("merged CostUSD = %v, want nil", *m.CostUSD)
		}
		s := sanitizeUsage(&Usage{CostUSD: float64p(math.NaN())})
		if s.CostUSD != nil {
			t.Errorf("sanitizeUsage kept a NaN cost: %v", *s.CostUSD)
		}
		if _, err := json.Marshal(settleLine{Usage: sanitizeUsage(&Usage{CostUSD: float64p(math.Inf(1))})}); err != nil {
			t.Errorf("sanitized settle line does not marshal: %v", err)
		}
	})
}

// TestBudgetAdmissionSerializesOnRunnerMu proves deterministically that the
// dispatch gate and the settle append both serialize on runner.mu: while the
// test holds the lock, neither can complete.
func TestBudgetAdmissionSerializesOnRunnerMu(t *testing.T) {
	dir := t.TempDir()
	cfg := Config{RunDir: dir, WorkDir: dir, Exec: &fakeExec{}, Routes: fakeResolver{}, MaxTokens: 100}
	r, err := openRunner(context.Background(), cfg, 4)
	if err != nil {
		t.Fatal(err)
	}
	defer r.close()
	r.mu.Lock()
	gateDone := make(chan struct{})
	go func() {
		_, _, _ = r.gate(&dispatchLine{Type: "dispatch", Time: now(), Key: "k1", Path: "p", Attempt: 1}, time.Now())
		close(gateDone)
	}()
	settleDone := make(chan struct{})
	go func() {
		_ = r.appendSettle(&attemptHeader{Key: "k1", Attempt: 1},
			&settleLine{Type: "settle", Time: now(), Key: "k1", Path: "p", Attempt: 1, Status: StatusOK})
		close(settleDone)
	}()
	select {
	case <-gateDone:
		t.Fatal("gate completed while runner.mu was held")
	case <-time.After(50 * time.Millisecond):
	}
	select {
	case <-settleDone:
		t.Fatal("appendSettle completed while runner.mu was held")
	case <-time.After(50 * time.Millisecond):
	}
	r.mu.Unlock()
	for name, done := range map[string]chan struct{}{"gate": gateDone, "appendSettle": settleDone} {
		select {
		case <-done:
		case <-time.After(5 * time.Second):
			t.Fatalf("%s did not complete after unlock", name)
		}
	}
}

// TestDispatchVsSettleAtomicity stresses the admission invariant: a dispatch
// line never lands in the journal after a settle line that pushed the spend
// over the budget — the budget read and the dispatch append are one critical
// section, so an over-budget settle either lands before the read (refusal) or
// after the append (legitimate admission).
func TestDispatchVsSettleAtomicity(t *testing.T) {
	for i := 0; i < 100; i++ {
		dir := t.TempDir()
		at := time.Now().UTC().Format(time.RFC3339Nano)
		seed := `{"type":"dispatch","time":"` + at + `","key":"seed","path":"p/seed","attempt":1,"route":{"executor":"e","model":"m","effort":"","profile":""}}` + "\n" +
			`{"type":"settle","time":"` + at + `","key":"seed","path":"p/seed","attempt":1,"status":"ok","run_ref":"r","value":null,"report":"","error":"","usage":{"input_tokens":95,"output_tokens":0}}` + "\n" +
			`{"type":"dispatch","time":"` + at + `","key":"s","path":"p/s","attempt":1,"route":{"executor":"e","model":"m","effort":"","profile":""}}` + "\n"
		if err := os.WriteFile(filepath.Join(dir, "journal.jsonl"), []byte(seed), 0o644); err != nil {
			t.Fatal(err)
		}
		cfg := Config{RunDir: dir, WorkDir: dir, Exec: &fakeExec{}, Routes: fakeResolver{}, MaxTokens: 100}
		r, err := openRunner(context.Background(), cfg, 4)
		if err != nil {
			t.Fatal(err)
		}
		start := make(chan struct{})
		var wg sync.WaitGroup
		wg.Add(2)
		go func() {
			defer wg.Done()
			<-start
			_, _, _ = r.gate(&dispatchLine{Type: "dispatch", Time: now(), Key: "new", Path: "p/new", Attempt: 1}, time.Now())
		}()
		go func() {
			defer wg.Done()
			<-start
			_ = r.appendSettle(&attemptHeader{Key: "s", Attempt: 1},
				&settleLine{Type: "settle", Time: now(), Key: "s", Path: "p/s", Attempt: 1, Status: StatusOK, Usage: tokUsage(10, 0)})
		}()
		close(start)
		wg.Wait()
		_ = r.close()
		data, err := os.ReadFile(filepath.Join(dir, "journal.jsonl"))
		if err != nil {
			t.Fatal(err)
		}
		dispPos, settPos := -1, -1
		for j, ln := range strings.Split(strings.TrimSpace(string(data)), "\n") {
			if strings.Contains(ln, `"key":"new"`) {
				dispPos = j
			}
			if strings.Contains(ln, `"key":"s"`) && strings.Contains(ln, `"type":"settle"`) {
				settPos = j
			}
		}
		if dispPos >= 0 && settPos >= 0 && settPos < dispPos {
			t.Fatalf("iteration %d: dispatch admitted after the over-budget settle landed (settle line %d before dispatch line %d)", i, settPos, dispPos)
		}
	}
}

// twoSiblingScript runs two parallel schema calls, the corrective-admission
// contention shape.
const twoSiblingScript = `
SCHEMA = {"type": "object", "properties": {"x": {"type": "integer"}}, "required": ["x"]}
def main():
    return parallel([
        lambda: agent("pa", model="m", label="a", schema=SCHEMA),
        lambda: agent("pb", model="m", label="b", schema=SCHEMA),
    ])
`

const invalidReport = "Report.\n```json\n{\"x\": \"no\"}\n```\n"
const validReport = "Fixed.\n```json\n{\"x\": 1}\n```\n"

// TestParallelSiblingCorrectionsBudget: two siblings each spend 60 tokens on
// turn 1 against --max-tokens 100. The first correction is admitted and its
// turn-1 spend is durably journaled before the launch; the second is refused
// (settled + durable turn-1 spend = 120 >= 100) and its turn-1 spend is
// journaled exactly once, surviving a resume without double-counting.
func TestParallelSiblingCorrectionsBudget(t *testing.T) {
	newFake := func() *fakeExec {
		return &fakeExec{
			outcomeFor: map[string]Outcome{
				"a": OK(invalidReport, "run-a").WithUsage(tokUsage(60, 0)),
				"b": OK(invalidReport, "run-b").WithUsage(tokUsage(60, 0)),
			},
			correctOutcomeFor: map[string]Outcome{
				"a": OK(validReport, "run-a").WithUsage(tokUsage(30, 0)),
			},
		}
	}
	fake := newFake()
	cfg := testConfig(t, fake, fakeResolver{})
	cfg.MaxTokens = 100
	// Determinism: b's turn-1 return waits until a's correction has been
	// admitted (a entered Correct, which happens after a's reservation).
	aInCorrect := make(chan struct{})
	fake.onCorrect = func(call Call) {
		if call.Options.Label == "a" {
			close(aInCorrect)
		}
	}
	fake.onRun = func(call Call) {
		if call.Options.Label == "b" {
			select {
			case <-aInCorrect:
			case <-time.After(10 * time.Second):
				t.Error("a never entered its corrective turn")
			}
		}
	}
	_, err := runScript(t, cfg, twoSiblingScript, "")
	if err == nil || !strings.Contains(err.Error(), "refusing the corrective turn") {
		t.Fatalf("run error = %v, want the second correction refused", err)
	}
	for _, c := range fake.correctCalls {
		if c.Options.Label == "b" {
			t.Errorf("b's correction launched despite the exhausted budget")
		}
	}
	// b's refused turn-1 spend is durable; a's merged settle charged once.
	sum, err := ReadUsageSummary(cfg.RunDir)
	if err != nil {
		t.Fatalf("ReadUsageSummary: %v", err)
	}
	if sum.Tokens == nil || *sum.Tokens != 150 {
		t.Errorf("summary tokens = %v, want 150 (a merged 90 + b turn-1 60)", sum.Tokens)
	}
	countTurnUsage := func() int {
		n := 0
		for _, l := range readJournal(t, cfg.RunDir) {
			if l.Type == "turn_usage" {
				n++
			}
		}
		return n
	}
	if n := countTurnUsage(); n != 2 {
		t.Fatalf("turn_usage lines = %d, want 2 (a's admitted turn 1, b's refused turn 1)", n)
	}
	// Resume: b re-attaches, is refused again, and the durable spend is not
	// double-counted or duplicated.
	fake2 := newFake()
	cfg.Exec = fake2
	_, err = runScript(t, cfg, twoSiblingScript, "")
	if err == nil || !strings.Contains(err.Error(), "refusing the corrective turn") {
		t.Fatalf("resume error = %v, want the correction refused again", err)
	}
	if n := countTurnUsage(); n != 2 {
		t.Errorf("turn_usage lines after resume = %d, want still 2", n)
	}
	sum2, err := ReadUsageSummary(cfg.RunDir)
	if err != nil {
		t.Fatalf("ReadUsageSummary: %v", err)
	}
	if sum2.Tokens == nil || *sum2.Tokens != 150 {
		t.Errorf("summary tokens after resume = %v, want still 150 (no double-count)", sum2.Tokens)
	}
}

// TestCorrectionRefusedAfterSiblingStop: a corrective turn never bypasses a
// sibling's workflow stop — b's turn 1 does not launch Exec.Correct after a's
// refusal stopped the run — and b's completed 60-token first-turn spend is
// made durable before the stopped return, so the read-only view reports 160
// tokens (a's 100 + b's 60), not 100, across a reload.
func TestCorrectionRefusedAfterSiblingStop(t *testing.T) {
	fake := &fakeExec{
		outcomeFor: map[string]Outcome{
			"a": OK(invalidReport, "run-a").WithUsage(tokUsage(100, 0)),
			"b": OK(invalidReport, "run-b").WithUsage(tokUsage(60, 0)),
		},
		correctOutcomeFor: map[string]Outcome{
			"a": OK(validReport, "run-a").WithUsage(tokUsage(5, 0)),
			"b": OK(validReport, "run-b").WithUsage(tokUsage(5, 0)),
		},
	}
	cfg := testConfig(t, fake, fakeResolver{})
	cfg.MaxTokens = 100
	// Determinism: b's turn-1 return waits until a's refused spend is
	// durable in the journal (written before a's stop).
	fake.onRun = func(call Call) {
		if call.Options.Label != "b" {
			return
		}
		deadline := time.Now().Add(10 * time.Second)
		for {
			data, _ := os.ReadFile(filepath.Join(cfg.RunDir, "journal.jsonl"))
			if strings.Contains(string(data), `"turn_usage"`) {
				return
			}
			if time.Now().After(deadline) {
				t.Error("a's refused turn spend never became durable")
				return
			}
			time.Sleep(time.Millisecond)
		}
	}
	_, err := runScript(t, cfg, twoSiblingScript, "")
	if err == nil {
		t.Fatal("run error = nil, want a stop")
	}
	if len(fake.correctCalls) != 0 {
		t.Errorf("corrections launched = %d, want 0: no corrective turn bypasses the stop", len(fake.correctCalls))
	}
	// B's completed first-turn spend survives the stopped return and a
	// reload: the summary reads the journal from disk and reports 160.
	sum, err := ReadUsageSummary(cfg.RunDir)
	if err != nil {
		t.Fatalf("ReadUsageSummary: %v", err)
	}
	if sum.Tokens == nil || *sum.Tokens != 160 {
		t.Errorf("summary tokens = %v, want 160 (a's refused 100 + b's stopped 60)", sum.Tokens)
	}
}

// TestRefusedCorrectionDurableSpend: a refused correction journals the first
// turn's spend as one additive turn_usage line, visible to status and
// reload, and a resume re-refusal neither duplicates the line nor
// double-counts the spend.
func TestRefusedCorrectionDurableSpend(t *testing.T) {
	const script = `
SCHEMA = {"type": "object", "properties": {"x": {"type": "integer"}}, "required": ["x"]}
def main():
    return agent("p", model="m", label="a", schema=SCHEMA)
`
	newFake := func() *fakeExec {
		return &fakeExec{outcomeFor: map[string]Outcome{
			"a": OK(invalidReport, "run-a").WithUsage(tokUsage(60, 0)),
		}}
	}
	fake := newFake()
	cfg := testConfig(t, fake, fakeResolver{})
	cfg.MaxTokens = 50 // below the first turn's 60 tokens
	_, err := runScript(t, cfg, script, "")
	if err == nil || !strings.Contains(err.Error(), "refusing the corrective turn") {
		t.Fatalf("run error = %v, want the corrective turn refused", err)
	}
	if len(fake.correctCalls) != 0 {
		t.Fatalf("corrections = %d, want 0", len(fake.correctCalls))
	}
	// The spend is durable and visible to the read-only view.
	states, sum, err := ReadStateAndUsage(cfg.RunDir)
	if err != nil {
		t.Fatalf("ReadStateAndUsage: %v", err)
	}
	if len(states) != 1 || states[0].Status != "" {
		t.Errorf("states = %+v, want one open attempt", states)
	}
	if sum.Tokens == nil || *sum.Tokens != 60 {
		t.Errorf("summary tokens = %v, want 60 (the refused turn-1 spend)", sum.Tokens)
	}
	turnUsageLines := func() []journalLine {
		var out []journalLine
		for _, l := range readJournal(t, cfg.RunDir) {
			if l.Type == "turn_usage" {
				out = append(out, l)
			}
		}
		return out
	}
	if n := turnUsageLines(); len(n) != 1 {
		t.Fatalf("turn_usage lines = %d, want 1", len(n))
	}
	// Resume: the re-attached attempt is refused again; the journal keeps
	// exactly one turn_usage line and the tally still counts 60, not 120.
	fake2 := newFake()
	cfg.Exec = fake2
	_, err = runScript(t, cfg, script, "")
	if err == nil || !strings.Contains(err.Error(), "refusing the corrective turn") {
		t.Fatalf("resume error = %v, want the corrective turn refused again", err)
	}
	if n := turnUsageLines(); len(n) != 1 {
		t.Errorf("turn_usage lines after resume = %d, want still 1", len(n))
	}
	_, sum2, err := ReadStateAndUsage(cfg.RunDir)
	if err != nil {
		t.Fatalf("ReadStateAndUsage: %v", err)
	}
	if sum2.Tokens == nil || *sum2.Tokens != 60 {
		t.Errorf("summary tokens after resume = %v, want still 60", sum2.Tokens)
	}
}

// TestAdmitCorrectionStoppedJournalsTurnUsage: a corrective admission that
// observes a sibling's stop still makes the completed first turn's spend
// durable before returning, so the read-only view counts it after a reload.
func TestAdmitCorrectionStoppedJournalsTurnUsage(t *testing.T) {
	dir := t.TempDir()
	cfg := Config{RunDir: dir, WorkDir: dir, Exec: &fakeExec{}, Routes: fakeResolver{}, MaxTokens: 100}
	r, err := openRunner(context.Background(), cfg, 4)
	if err != nil {
		t.Fatal(err)
	}
	defer r.close()
	if _, fresh, err := r.gate(&dispatchLine{Type: "dispatch", Time: now(), Key: "k", Path: "p", Attempt: 1}, time.Now()); err != nil || !fresh {
		t.Fatalf("gate: fresh=%v err=%v", fresh, err)
	}
	r.stop(fmt.Errorf("sibling failed"))
	err = r.admitCorrection("k", "p", 1, tokUsage(60, 0))
	var se stoppedError
	if !errors.As(err, &se) {
		t.Fatalf("admitCorrection error = %v, want a stoppedError", err)
	}
	sum, err := ReadUsageSummary(dir)
	if err != nil {
		t.Fatalf("ReadUsageSummary: %v", err)
	}
	if sum.Tokens == nil || *sum.Tokens != 60 {
		t.Errorf("summary tokens = %v, want 60 (the stopped attempt's turn-1 spend is durable)", sum.Tokens)
	}
}

// TestInterruptedAdmittedCorrectionKeepsTurn1Spend: an admitted correction
// whose launch is interrupted (no settle line) still has its first-turn spend
// durable across a reload, and the resume's settle replaces the placeholder
// with the merged total exactly once.
func TestInterruptedAdmittedCorrectionKeepsTurn1Spend(t *testing.T) {
	const script = `
SCHEMA = {"type": "object", "properties": {"x": {"type": "integer"}}, "required": ["x"]}
def main():
    return agent("p", model="m", label="a", schema=SCHEMA)
`
	fake := &fakeExec{
		outcomeFor:     map[string]Outcome{"a": OK(invalidReport, "run-a").WithUsage(tokUsage(60, 0))},
		correctGoError: map[string]bool{"a": true},
	}
	cfg := testConfig(t, fake, fakeResolver{})
	cfg.MaxTokens = 100
	if _, err := runScript(t, cfg, script, ""); err == nil {
		t.Fatal("run error = nil, want the interruption to stop the run")
	}
	sum, err := ReadUsageSummary(cfg.RunDir)
	if err != nil {
		t.Fatalf("ReadUsageSummary: %v", err)
	}
	if sum.Tokens == nil || *sum.Tokens != 60 {
		t.Fatalf("summary tokens = %v, want 60 (the admitted turn-1 spend survives the interruption)", sum.Tokens)
	}
	// Resume: the re-attached attempt re-admits without double-counting and
	// settles the merged total.
	fake2 := &fakeExec{
		outcomeFor:        map[string]Outcome{"a": OK(invalidReport, "run-a").WithUsage(tokUsage(60, 0))},
		correctOutcomeFor: map[string]Outcome{"a": OK(validReport, "run-a").WithUsage(tokUsage(30, 0))},
	}
	cfg.Exec = fake2
	if _, err := runScript(t, cfg, script, ""); err != nil {
		t.Fatalf("resume: %v", err)
	}
	sum2, err := ReadUsageSummary(cfg.RunDir)
	if err != nil {
		t.Fatalf("ReadUsageSummary: %v", err)
	}
	if sum2.Tokens == nil || *sum2.Tokens != 90 {
		t.Errorf("summary tokens after resume = %v, want 90 (merged settle replaces the placeholder)", sum2.Tokens)
	}
	n := 0
	for _, l := range readJournal(t, cfg.RunDir) {
		if l.Type == "turn_usage" {
			n++
		}
	}
	if n != 1 {
		t.Errorf("turn_usage lines = %d, want 1 (no duplicate across the resume)", n)
	}
}

// TestInFlightReservationBlocksSiblingDispatch: while worker 1 holds its
// in-flight slot, worker 2's dispatch is refused by the per-call reservation
// — with the default minimal reserve against 99 spent of 100, and with an
// explicit ReserveTokens 60 against 100 — and admitted once worker 1 settles
// with low usage.
func TestInFlightReservationBlocksSiblingDispatch(t *testing.T) {
	for _, tc := range []struct {
		name          string
		seedTokens    int64
		reserveTokens int64
		settleTokens  int64
	}{
		{"default reserve, 99 spent of 100", 99, 0, 0},
		{"explicit reserve 60 of 100", 0, 60, 10},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			if tc.seedTokens > 0 {
				at := time.Now().UTC().Format(time.RFC3339Nano)
				seed := `{"type":"dispatch","time":"` + at + `","key":"seed","path":"p/seed","attempt":1,"route":{"executor":"e","model":"m","effort":"","profile":""}}` + "\n" +
					`{"type":"settle","time":"` + at + `","key":"seed","path":"p/seed","attempt":1,"status":"ok","run_ref":"r","value":null,"report":"","error":"","usage":{"input_tokens":` + strconv.FormatInt(tc.seedTokens, 10) + `,"output_tokens":0}}` + "\n"
				if err := os.WriteFile(filepath.Join(dir, "journal.jsonl"), []byte(seed), 0o644); err != nil {
					t.Fatal(err)
				}
			}
			cfg := Config{RunDir: dir, WorkDir: dir, Exec: &fakeExec{}, Routes: fakeResolver{}, MaxTokens: 100, ReserveTokens: tc.reserveTokens}
			r, err := openRunner(context.Background(), cfg, 4)
			if err != nil {
				t.Fatal(err)
			}
			defer r.close()
			// Worker 1 dispatches fresh and stays in flight (no settle yet).
			if _, fresh, err := r.gate(&dispatchLine{Type: "dispatch", Time: now(), Key: "k1", Path: "p/1", Attempt: 1}, time.Now()); err != nil || !fresh {
				t.Fatalf("worker 1 gate: fresh=%v err=%v", fresh, err)
			}
			// Worker 2 is blocked by worker 1's in-flight reservation.
			if _, _, err := r.gate(&dispatchLine{Type: "dispatch", Time: now(), Key: "k2", Path: "p/2", Attempt: 1}, time.Now()); err == nil {
				t.Fatal("worker 2 admitted while worker 1 holds the in-flight reservation")
			}
			// Worker 1 settles with low usage, releasing its slot.
			h1 := &attemptHeader{Key: "k1", Attempt: 1, inFlight: true}
			if err := r.appendSettle(h1, &settleLine{Type: "settle", Time: now(), Key: "k1", Path: "p/1", Attempt: 1, Status: StatusOK, Usage: tokUsage(tc.settleTokens, 0)}); err != nil {
				t.Fatalf("worker 1 settle: %v", err)
			}
			// Worker 2 is admitted once worker 1 has settled.
			if _, fresh, err := r.gate(&dispatchLine{Type: "dispatch", Time: now(), Key: "k2", Path: "p/2", Attempt: 1}, time.Now()); err != nil || !fresh {
				t.Fatalf("worker 2 gate after settle: fresh=%v err=%v", fresh, err)
			}
		})
	}
}

// TestAppendSettleFailureStopsAndKeepsReservation: a failed settle append
// releases nothing — the in-flight slot stays held and the stop is
// established under the same lock hold, so a waiting sibling cannot admit
// against the understated tally.
func TestAppendSettleFailureStopsAndKeepsReservation(t *testing.T) {
	dir := t.TempDir()
	cfg := Config{RunDir: dir, WorkDir: dir, Exec: &fakeExec{}, Routes: fakeResolver{}, MaxTokens: 100}
	r, err := openRunner(context.Background(), cfg, 4)
	if err != nil {
		t.Fatal(err)
	}
	defer r.close()
	if _, fresh, err := r.gate(&dispatchLine{Type: "dispatch", Time: now(), Key: "k1", Path: "p/1", Attempt: 1}, time.Now()); err != nil || !fresh {
		t.Fatalf("gate: fresh=%v err=%v", fresh, err)
	}
	// Break the journal so the settle append fails.
	if err := r.j.f.Close(); err != nil {
		t.Fatal(err)
	}
	h := &attemptHeader{Key: "k1", Attempt: 1, inFlight: true}
	err = r.appendSettle(h, &settleLine{Type: "settle", Time: now(), Key: "k1", Path: "p/1", Attempt: 1, Status: StatusOK, Usage: tokUsage(10, 0)})
	if err == nil {
		t.Fatal("appendSettle error = nil, want the journal write failure")
	}
	if !r.isStopped() {
		t.Error("the workflow is not stopped after the failed settle append")
	}
	if r.inFlight != 1 {
		t.Errorf("inFlight = %d, want 1 (the reservation is released only after a successful append)", r.inFlight)
	}
	if !h.inFlight {
		t.Error("the attempt header's slot was released despite the failed append")
	}
	if _, _, err := r.gate(&dispatchLine{Type: "dispatch", Time: now(), Key: "k2", Path: "p/2", Attempt: 1}, time.Now()); err == nil {
		t.Error("a sibling dispatch was admitted after the failed settle")
	}
}
