package engine

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

// infraFake scripts one call's backend turns: runScript[label] holds the
// initial turn's outcome (and the recovered outcome on a re-attached Run),
// retryScript[label] the /retry<k> turns in order. Direct calls use
// directScript / directRetryScript. Every call is recorded.
type infraFake struct {
	mu               sync.Mutex
	runScript        map[string][]Outcome
	retryScript      map[string][]Outcome
	retryErr         map[string]error
	recovered        map[string]Outcome
	directScript     map[string][]DirectOutcome
	directRetry      map[string][]DirectOutcome
	correctScript    map[string]DirectOutcome
	runCalls         []Call
	retryCalls       []int
	directCalls      []DirectCall
	directRetryCalls []int
	correctCalls     []DirectCall
	correctPrev      []DirectOutcome
}

func (f *infraFake) Run(_ context.Context, call Call) (Outcome, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.runCalls = append(f.runCalls, call)
	label := call.Options.Label
	if call.Reattached {
		if out, ok := f.recovered[label]; ok {
			return out, nil
		}
	}
	script := f.runScript[label]
	if len(script) == 0 {
		return OK("report of "+label, "run-"+label), nil
	}
	out := script[0]
	f.runScript[label] = script[1:]
	return out, nil
}

func (f *infraFake) Correct(_ context.Context, call Call, prev Outcome, problem string) (Outcome, error) {
	return OK(prev.Text, prev.RunRef), nil
}

func (f *infraFake) RetryInfra(_ context.Context, call Call, prev Outcome, retry int) (Outcome, error) {
	f.mu.Lock()
	label := call.Options.Label
	f.retryCalls = append(f.retryCalls, retry)
	script := f.retryScript[label]
	var out Outcome
	var err error
	if len(script) > 0 {
		out = script[0]
		f.retryScript[label] = script[1:]
	}
	err = f.retryErr[label]
	f.mu.Unlock()
	if err != nil {
		return Outcome{}, err
	}
	if out.Status() == "" {
		return OK("retried "+label, prev.RunRef), nil
	}
	return out, nil
}

func (f *infraFake) RunDirect(_ context.Context, call DirectCall) (DirectOutcome, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.directCalls = append(f.directCalls, call)
	label := call.Label
	script := f.directScript[label]
	if len(script) == 0 {
		return DirectOK("", "run-"+label, "/wt/"+label, VerifyReceipt{Verdict: "pass", ScopeOK: true}), nil
	}
	out := script[0]
	f.directScript[label] = script[1:]
	return out, nil
}

func (f *infraFake) RetryInfraDirect(_ context.Context, call DirectCall, prev DirectOutcome, retry int) (DirectOutcome, error) {
	f.mu.Lock()
	label := call.Label
	f.directRetryCalls = append(f.directRetryCalls, retry)
	script := f.directRetry[label]
	var out DirectOutcome
	if len(script) > 0 {
		out = script[0]
		f.directRetry[label] = script[1:]
	}
	f.mu.Unlock()
	if out.Status() == "" {
		return DirectOK("retried "+label, prev.RunRef, prev.Worktree, VerifyReceipt{Verdict: "pass", ScopeOK: true}), nil
	}
	return out, nil
}

func (f *infraFake) CorrectDirect(_ context.Context, call DirectCall, prev DirectOutcome, problem string) (DirectOutcome, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.correctCalls = append(f.correctCalls, call)
	f.correctPrev = append(f.correctPrev, prev)
	if out, ok := f.correctScript[call.Label]; ok {
		return out, nil
	}
	return DirectOK("repaired "+call.Label, prev.RunRef, prev.Worktree, VerifyReceipt{Verdict: "pass", ScopeOK: true}), nil
}

func (f *infraFake) numRetryCalls() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.retryCalls) + len(f.directRetryCalls)
}

// retryableFail builds the failed outcome of a turn that hit a transient
// infrastructure error on a resumable session.
func retryableFail(label string, turn int, usage *Usage) Outcome {
	out := Failed("", "run-"+label, fmt.Sprintf("provider_error (HTTP 500): high demand (herder run run-%s)", label)).WithUsage(usage)
	out.Turn = turn
	out.RetryableInfra = true
	out.ResumableSession = true
	return out
}

func retryableDirectFail(label string, turn int, usage *Usage) DirectOutcome {
	out := DirectFailed("", "run-"+label, "/wt/"+label, fmt.Sprintf("provider_error (HTTP 500): high demand (herder run run-%s)", label)).WithUsage(usage)
	out.Turn = turn
	out.RetryableInfra = true
	out.ResumableSession = true
	return out
}

// infraConfig is a test config with the infra retry enabled, a deterministic
// zero backoff and a generous call deadline.
func infraConfig(t *testing.T, exec Executor, res Resolver) Config {
	t.Helper()
	cfg := testConfig(t, exec, res)
	cfg.MaxInfraRetries = 2
	cfg.CallDeadline = time.Hour
	cfg.InfraRetryBackoff = func(retry int, retryAfter time.Duration) time.Duration { return 0 }
	return cfg
}

const oneAgentLabelScript = `def main():
    return agent("review", model="m", label="a")
`

// turnUsageJSON is the raw decode of one turn_usage journal line, keeping
// the additive turn field the shared journalLine test view does not carry.
// hasTurn records the field's raw presence, so a turn-1 line is asserted to
// OMIT it rather than decoding it through the production normTurn.
type turnUsageJSON struct {
	Key     string `json:"key"`
	Attempt int    `json:"attempt"`
	Turn    int    `json:"turn"`
	Usage   *Usage `json:"usage"`
	hasTurn bool
}

// turnUsageLines returns the journal's raw turn_usage lines for one key.
func turnUsageLines(t *testing.T, runDir, key string) []turnUsageJSON {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(runDir, "journal.jsonl"))
	if err != nil {
		t.Fatalf("reading journal: %v", err)
	}
	var out []turnUsageJSON
	for _, ln := range strings.Split(string(data), "\n") {
		if strings.TrimSpace(ln) == "" {
			continue
		}
		var head struct {
			Type string `json:"type"`
			Key  string `json:"key"`
		}
		if err := json.Unmarshal([]byte(ln), &head); err != nil {
			t.Fatalf("parsing journal line: %v", err)
		}
		if head.Type != "turn_usage" || head.Key != key {
			continue
		}
		var l turnUsageJSON
		if err := json.Unmarshal([]byte(ln), &l); err != nil {
			t.Fatalf("parsing turn_usage line: %v", err)
		}
		var raw map[string]json.RawMessage
		if err := json.Unmarshal([]byte(ln), &raw); err != nil {
			t.Fatalf("parsing turn_usage line fields: %v", err)
		}
		_, l.hasTurn = raw["turn"]
		out = append(out, l)
	}
	return out
}

// TestInfraRetryAgentSucceeds: a review turn that fails with a retryable
// infrastructure error resumes in-session under /retry1 and settles ok with
// both turns' spend merged; the journal carries the failed turn's durable
// turn_usage line, and a terminal replay makes zero executor calls.
func TestInfraRetryAgentSucceeds(t *testing.T) {
	t.Parallel()

	fake := &infraFake{
		runScript: map[string][]Outcome{
			"a": {retryableFail("a", 1, tokUsage(10, 5))},
		},
		retryScript: map[string][]Outcome{
			"a": {func() Outcome {
				out := OK("retried report", "run-a").WithUsage(tokUsage(20, 7))
				out.Turn = 2
				return out
			}()},
		},
	}
	cfg := infraConfig(t, fake, fakeResolver{})
	res, err := runScript(t, cfg, oneAgentLabelScript, "")
	if err != nil {
		t.Fatalf("run: %v", err)
	}
	if string(res) != `"retried report"` {
		t.Errorf("result %s, want the retried report", res)
	}
	if got := fake.numRetryCalls(); got != 1 {
		t.Fatalf("retry calls = %d, want 1", got)
	}
	if fake.retryCalls[0] != 1 {
		t.Errorf("retry index = %d, want 1 (/retry1)", fake.retryCalls[0])
	}
	// The journal: one dispatch, one durable turn_usage for the failed turn
	// (turn 1, field omitted), one settle carrying the merged spend.
	lines := readJournal(t, cfg.RunDir)
	if d, s := len(dispatchesOf(lines)), len(settlesOf(lines)); d != 1 || s != 1 {
		t.Fatalf("journal %d dispatches %d settles, want 1/1", d, s)
	}
	tus := turnUsageLines(t, cfg.RunDir, settlesOf(lines)[0].Key)
	if len(tus) != 1 {
		t.Fatalf("turn_usage lines = %d, want 1", len(tus))
	}
	if tus[0].hasTurn {
		t.Errorf("turn_usage line carries a raw turn field %d, want it omitted on turn 1", tus[0].Turn)
	}
	if tus[0].Usage == nil || *tus[0].Usage.InputTokens != 10 {
		t.Errorf("turn_usage usage = %+v, want the failed turn's 10 input tokens", tus[0].Usage)
	}
	settle := settlesOf(lines)[0]
	if settle.Status != StatusOK {
		t.Errorf("settle status = %s, want ok", settle.Status)
	}
	if settle.Usage == nil || *settle.Usage.InputTokens != 30 || *settle.Usage.OutputTokens != 12 {
		t.Errorf("settle usage = %+v, want merged 30 in / 12 out", settle.Usage)
	}
	// The read-only tally counts the merged settle exactly once.
	_, sum, err := ReadStateAndUsage(cfg.RunDir)
	if err != nil {
		t.Fatal(err)
	}
	if sum.Tokens == nil || *sum.Tokens != 42 {
		t.Errorf("total tokens = %v, want 42", sum.Tokens)
	}
	// A terminal replay returns the stored value with zero executor calls.
	runs, retries := len(fake.runCalls), fake.numRetryCalls()
	res2, err := runScript(t, cfg, oneAgentLabelScript, "")
	if err != nil {
		t.Fatalf("replay: %v", err)
	}
	if string(res2) != string(res) {
		t.Errorf("replay result %s, want %s", res2, res)
	}
	if len(fake.runCalls) != runs || fake.numRetryCalls() != retries {
		t.Errorf("replay made executor calls: runs %d->%d retries %d->%d", runs, len(fake.runCalls), retries, fake.numRetryCalls())
	}
}

// TestInfraRetryAgentTwoRetries: turn 1 and the /retry1 turn both fail
// retryably; /retry2 succeeds. Each failed turn's cumulative spend is
// journaled under its own turn key, and the settle carries all three turns.
func TestInfraRetryAgentTwoRetries(t *testing.T) {
	t.Parallel()

	fake := &infraFake{
		runScript: map[string][]Outcome{"a": {retryableFail("a", 1, tokUsage(10, 0))}},
		retryScript: map[string][]Outcome{
			"a": {
				retryableFail("a", 2, tokUsage(20, 0)),
				func() Outcome {
					out := OK("third turn report", "run-a").WithUsage(tokUsage(30, 0))
					out.Turn = 3
					return out
				}(),
			},
		},
	}
	cfg := infraConfig(t, fake, fakeResolver{})
	res, err := runScript(t, cfg, oneAgentLabelScript, "")
	if err != nil {
		t.Fatalf("run: %v", err)
	}
	if string(res) != `"third turn report"` {
		t.Errorf("result %s", res)
	}
	if got := fake.numRetryCalls(); got != 2 {
		t.Fatalf("retry calls = %d, want 2", got)
	}
	if fake.retryCalls[0] != 1 || fake.retryCalls[1] != 2 {
		t.Errorf("retry indices = %v, want [1 2]", fake.retryCalls)
	}
	lines := readJournal(t, cfg.RunDir)
	tus := turnUsageLines(t, cfg.RunDir, settlesOf(lines)[0].Key)
	if len(tus) != 2 {
		t.Fatalf("turn_usage lines = %d, want 2 (one per failed turn)", len(tus))
	}
	if tus[0].hasTurn {
		t.Errorf("first turn_usage line carries a raw turn field %d, want it omitted on turn 1", tus[0].Turn)
	}
	if !tus[1].hasTurn || tus[1].Turn != 2 {
		t.Errorf("second turn_usage turn = %d (present %v), want a raw turn field 2", tus[1].Turn, tus[1].hasTurn)
	}
	// The second line carries the CUMULATIVE spend through turn 2.
	if tus[1].Usage == nil || *tus[1].Usage.InputTokens != 30 {
		t.Errorf("second turn_usage usage = %+v, want cumulative 30 input tokens", tus[1].Usage)
	}
	settle := settlesOf(lines)[0]
	if settle.Usage == nil || *settle.Usage.InputTokens != 60 {
		t.Errorf("settle usage = %+v, want merged 60 input tokens", settle.Usage)
	}
	_, sum, err := ReadStateAndUsage(cfg.RunDir)
	if err != nil {
		t.Fatal(err)
	}
	if sum.Tokens == nil || *sum.Tokens != 60 {
		t.Errorf("total tokens = %v, want 60 (placeholders replaced by the settle)", sum.Tokens)
	}
}

// TestInfraRetryExhausted: every turn fails retryably with a distinct cause;
// the bound stops the loop at MaxInfraRetries and the call settles failed with
// the LAST turn's cause-first error, not an earlier turn's.
func TestInfraRetryExhausted(t *testing.T) {
	t.Parallel()

	failTurn := func(turn int, cause string) Outcome {
		out := Failed("", "run-a", cause).WithUsage(tokUsage(10, 0))
		out.Turn = turn
		out.RetryableInfra = true
		out.ResumableSession = true
		return out
	}
	fake := &infraFake{
		runScript: map[string][]Outcome{"a": {failTurn(1, "provider_error (HTTP 500): high demand (herder run run-a)")}},
		retryScript: map[string][]Outcome{
			"a": {
				failTurn(2, "provider_error (HTTP 500): still down (herder run run-a)"),
				failTurn(3, "provider_error (HTTP 503): capacity gone (herder run run-a)"),
			},
		},
	}
	cfg := infraConfig(t, fake, fakeResolver{})
	cfg.MaxInfraRetries = 2
	_, err := runScript(t, cfg, oneAgentLabelScript, "")
	if err != nil {
		t.Fatalf("run: %v (a settled failed call is not a workflow error)", err)
	}
	if got := fake.numRetryCalls(); got != 2 {
		t.Fatalf("retry calls = %d, want exactly the bound 2", got)
	}
	lines := readJournal(t, cfg.RunDir)
	settle := settlesOf(lines)[0]
	if settle.Status != StatusFailed {
		t.Errorf("settle status = %s, want failed", settle.Status)
	}
	wantErr := "provider_error (HTTP 503): capacity gone (herder run run-a)"
	if settle.Error != wantErr {
		t.Errorf("settle error %q, want the last turn's distinct cause %q", settle.Error, wantErr)
	}
	if settle.Usage == nil || *settle.Usage.InputTokens != 30 {
		t.Errorf("settle usage = %+v, want all three turns merged (30)", settle.Usage)
	}
}

// TestInfraRetryBudgetBlocks: the failed turn's spend exhausts --max-tokens;
// the retry admission refuses under r.mu, the workflow stops, the attempt
// stays open, and the failed turn's spend is still durable.
func TestInfraRetryBudgetBlocks(t *testing.T) {
	t.Parallel()

	fake := &infraFake{
		runScript: map[string][]Outcome{"a": {retryableFail("a", 1, tokUsage(20, 0))}},
	}
	cfg := infraConfig(t, fake, fakeResolver{})
	cfg.MaxTokens = 15
	_, err := runScript(t, cfg, oneAgentLabelScript, "")
	if err == nil {
		t.Fatal("run error = nil, want the budget refusal")
	}
	if !strings.Contains(err.Error(), "refusing the infra retry") {
		t.Errorf("run error %q, want it to name the refused infra retry", err)
	}
	if got := fake.numRetryCalls(); got != 0 {
		t.Errorf("retry calls = %d, want 0 (budget blocked the retry)", got)
	}
	// The attempt stays open: a dispatch and the durable turn_usage, no settle.
	lines := readJournal(t, cfg.RunDir)
	if len(settlesOf(lines)) != 0 {
		t.Errorf("settles = %d, want 0 (attempt stays open)", len(settlesOf(lines)))
	}
	tus := turnUsageLines(t, cfg.RunDir, dispatchesOf(lines)[0].Key)
	if len(tus) != 1 || tus[0].Usage == nil || *tus[0].Usage.InputTokens != 20 {
		t.Errorf("turn_usage lines = %+v, want the failed turn's durable 20 tokens", tus)
	}
	_, sum, err := ReadStateAndUsage(cfg.RunDir)
	if err != nil {
		t.Fatal(err)
	}
	if sum.Tokens == nil || *sum.Tokens != 20 {
		t.Errorf("total tokens = %v, want the durable 20", sum.Tokens)
	}
}

// TestInfraRetryDeadlineFloor: the floor knob is honored in both directions —
// a remaining deadline under the floor blocks the retry, and a floor under
// the remaining deadline lets it launch.
func TestInfraRetryDeadlineFloor(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		name        string
		deadline    time.Duration
		floor       time.Duration
		wantRetries int
		wantStatus  Status
	}{
		{"remaining under the floor blocks the retry", time.Second, 2 * time.Minute, 0, StatusFailed},
		{"floor under the remaining deadline launches", 5 * time.Second, time.Second, 1, StatusOK},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			fake := &infraFake{runScript: map[string][]Outcome{"a": {retryableFail("a", 1, tokUsage(10, 0))}}}
			cfg := infraConfig(t, fake, fakeResolver{})
			cfg.CallDeadline = tc.deadline
			cfg.InfraRetryMinDeadline = tc.floor
			_, err := runScript(t, cfg, oneAgentLabelScript, "")
			if err != nil {
				t.Fatalf("run: %v", err)
			}
			if got := fake.numRetryCalls(); got != tc.wantRetries {
				t.Errorf("retry calls = %d, want %d", got, tc.wantRetries)
			}
			settle := settlesOf(readJournal(t, cfg.RunDir))[0]
			if settle.Status != tc.wantStatus {
				t.Errorf("settle status = %s, want %s", settle.Status, tc.wantStatus)
			}
		})
	}
}

// TestInfraRetryTerminatedNever: a non-retryable failure (retryable: false,
// e.g. a terminated worker) never enters the retry loop.
func TestInfraRetryTerminatedNever(t *testing.T) {
	t.Parallel()

	terminated := Failed("", "run-a", "terminated: worker killed (herder run run-a)").WithUsage(tokUsage(10, 0))
	terminated.Turn = 1
	terminated.RetryableInfra = false
	terminated.ResumableSession = true
	fake := &infraFake{runScript: map[string][]Outcome{"a": {terminated}}}
	cfg := infraConfig(t, fake, fakeResolver{})
	_, err := runScript(t, cfg, oneAgentLabelScript, "")
	if err != nil {
		t.Fatalf("run: %v", err)
	}
	if got := fake.numRetryCalls(); got != 0 {
		t.Errorf("retry calls = %d, want 0 (non-retryable failure)", got)
	}
	settle := settlesOf(readJournal(t, cfg.RunDir))[0]
	if settle.Status != StatusFailed || settle.Error != "terminated: worker killed (herder run run-a)" {
		t.Errorf("settle = %s %q, want the terminated failure verbatim", settle.Status, settle.Error)
	}
}

// TestInfraRetryNoResumableSession: a retryable failure without a confirmed
// resumable session (or without a run ref) never retries.
func TestInfraRetryNoResumableSession(t *testing.T) {
	t.Parallel()

	noSession := retryableFail("a", 1, tokUsage(10, 0))
	noSession.ResumableSession = false
	noRef := retryableFail("a", 1, tokUsage(10, 0))
	noRef.RunRef = ""
	for name, out := range map[string]Outcome{"no session": noSession, "no run ref": noRef} {
		fake := &infraFake{runScript: map[string][]Outcome{"a": {out}}}
		cfg := infraConfig(t, fake, fakeResolver{})
		if _, err := runScript(t, cfg, oneAgentLabelScript, ""); err != nil {
			t.Errorf("%s: run: %v", name, err)
			continue
		}
		if got := fake.numRetryCalls(); got != 0 {
			t.Errorf("%s: retry calls = %d, want 0", name, got)
		}
	}
}

// gateLimiter is a SlotLimiter that withholds one model alias until the test
// grants it, then grants every acquisition and records each acquire/release.
// Withholding a sibling until the retrying call is paused in backoff makes
// the interleaving deterministic instead of racing the cap semaphore.
type gateLimiter struct {
	withhold string
	mu       sync.Mutex
	granted  bool
	events   []string
}

func (l *gateLimiter) TryAcquire(alias string, route Route) (func(), time.Duration, string, bool, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if alias == l.withhold && !l.granted {
		return nil, 10 * time.Millisecond, "withheld by the test", false, nil
	}
	l.events = append(l.events, "acquire "+alias)
	return func() {
		l.mu.Lock()
		l.events = append(l.events, "release "+alias)
		l.mu.Unlock()
	}, 0, "", true, nil
}

// grantAccess stops withholding the configured alias.
func (l *gateLimiter) grantAccess() {
	l.mu.Lock()
	l.granted = true
	l.mu.Unlock()
}

func (l *gateLimiter) snapshot() []string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return append([]string(nil), l.events...)
}

// countSettles counts settle lines in the run's journal, tolerating a
// concurrent partial append (a torn line simply is not counted yet).
func countSettles(runDir string) int {
	data, err := os.ReadFile(filepath.Join(runDir, "journal.jsonl"))
	if err != nil {
		return 0
	}
	n := 0
	for _, ln := range strings.Split(string(data), "\n") {
		if strings.Contains(ln, `"type":"settle"`) {
			n++
		}
	}
	return n
}

// waitForCondition polls cond until it holds, failing when the run finishes
// first or the deadline passes — barrier waits never hang past the run.
func waitForCondition(t *testing.T, finished chan struct{}, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for !cond() {
		select {
		case <-finished:
			t.Fatalf("run finished while waiting for %s", what)
		default:
		}
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

// TestInfraRetryReleasesSlotsDuringBackoff: with Cap 1, the retrying call
// drops both the run semaphore and its per-model slot before the backoff, so
// a sibling call on a healthy model dispatches and settles while the failed
// call sleeps; the retry then re-acquires through the limiter. The limiter
// fake withholds the sibling until the retrying call is paused in backoff,
// which makes the interleaving deterministic.
func TestInfraRetryReleasesSlotsDuringBackoff(t *testing.T) {
	t.Parallel()

	inBackoff := make(chan struct{})
	releaseBackoff := make(chan struct{})
	limiter := &gateLimiter{withhold: "mb"}
	fake := &infraFake{
		runScript: map[string][]Outcome{
			"a": {retryableFail("a", 1, tokUsage(10, 0))},
			"b": {func() Outcome {
				out := OK("b report", "run-b").WithUsage(tokUsage(5, 0))
				out.Turn = 1
				return out
			}()},
		},
		retryScript: map[string][]Outcome{
			"a": {func() Outcome {
				out := OK("a retried", "run-a").WithUsage(tokUsage(10, 0))
				out.Turn = 2
				return out
			}()},
		},
	}
	cfg := infraConfig(t, fake, fakeResolver{})
	cfg.Cap = 1
	cfg.Limiter = limiter
	cfg.InfraRetryBackoff = func(retry int, retryAfter time.Duration) time.Duration {
		close(inBackoff)
		<-releaseBackoff // the test proves the sibling progresses, then lets the retry launch
		return 0
	}
	script := `def main():
    return parallel([
        lambda: agent("a task", model="ma", label="a"),
        lambda: agent("b task", model="mb", label="b"),
    ])
`
	done := make(chan error, 1)
	finished := make(chan struct{})
	go func() {
		_, err := runScript(t, cfg, script, "")
		done <- err
		close(finished)
	}()
	<-inBackoff
	// Paused in backoff, A holds no slots: its per-model slot is released
	// while the cap semaphore is free for the withheld sibling.
	if events := limiter.snapshot(); !strings.Contains(strings.Join(events, "|"), "release ma") {
		t.Errorf("limiter events %v, want a release of ma while paused in backoff", events)
	}
	limiter.grantAccess()
	// B dispatches and settles while A backs off — with Cap 1 that proves the
	// semaphore was released. A cannot settle while backing off, so the first
	// settle line is B's.
	waitForCondition(t, finished, "sibling b to settle during a's backoff", func() bool {
		return countSettles(cfg.RunDir) >= 1
	})
	close(releaseBackoff)
	if err := <-done; err != nil {
		t.Fatalf("run: %v", err)
	}
	if got := fake.numRetryCalls(); got != 1 {
		t.Errorf("retry calls = %d, want 1", got)
	}
	// The limiter saw a's model slot released for the backoff and re-acquired
	// for the retry turn, after b's acquisition.
	events := limiter.snapshot()
	idxRelease, idxRetryAcquire := -1, -1
	for i, e := range events {
		if e == "release ma" && idxRelease < 0 {
			idxRelease = i
		}
		if e == "acquire ma" && idxRelease >= 0 && i > idxRelease {
			idxRetryAcquire = i
		}
	}
	if idxRelease < 0 || idxRetryAcquire < 0 {
		t.Errorf("limiter events %v, want release ma then a later acquire ma", events)
	}
	// Both calls settled ok.
	lines := readJournal(t, cfg.RunDir)
	if got := len(settlesOf(lines)); got != 2 {
		t.Errorf("settles = %d, want 2", got)
	}
	for _, s := range settlesOf(lines) {
		if s.Status != StatusOK {
			t.Errorf("settle %s status = %s, want ok", s.Path, s.Status)
		}
	}
}

// TestInfraRetryDirectSucceeds: an implement() writer turn that fails with a
// retryable infrastructure error resumes on the same worktree under /retry1
// and settles ok with both turns' spend merged.
func TestInfraRetryDirectSucceeds(t *testing.T) {
	t.Parallel()

	fake := &infraFake{
		directScript: map[string][]DirectOutcome{
			"a": {retryableDirectFail("a", 1, tokUsage(10, 5))},
		},
		directRetry: map[string][]DirectOutcome{
			"a": {func() DirectOutcome {
				out := DirectOK("retried", "run-a", "/wt/a", VerifyReceipt{Verdict: "pass", ScopeOK: true}).WithUsage(tokUsage(20, 7))
				out.Turn = 2
				return out
			}()},
		},
	}
	cfg := infraConfig(t, fake, fakeResolver{})
	cfg.BaseSHA = strings.Repeat("1", 40)
	cfg.DirectRepair = true
	res, err := runScript(t, cfg, oneImplementScript, "")
	if err != nil {
		t.Fatalf("run: %v", err)
	}
	var receipt map[string]any
	if err := json.Unmarshal(res, &receipt); err != nil {
		t.Fatalf("result %s: %v", res, err)
	}
	if receipt["status"] != "ok" {
		t.Errorf("receipt status = %v, want ok", receipt["status"])
	}
	if got := fake.numRetryCalls(); got != 1 {
		t.Fatalf("retry calls = %d, want 1", got)
	}
	if fake.directRetryCalls[0] != 1 {
		t.Errorf("retry index = %d, want 1", fake.directRetryCalls[0])
	}
	lines := readJournal(t, cfg.RunDir)
	settle := settlesOf(lines)[0]
	if settle.Status != StatusOK {
		t.Errorf("settle status = %s, want ok", settle.Status)
	}
	if settle.Usage == nil || *settle.Usage.InputTokens != 30 {
		t.Errorf("settle usage = %+v, want merged 30 input tokens", settle.Usage)
	}
	tus := turnUsageLines(t, cfg.RunDir, settle.Key)
	if len(tus) != 1 || tus[0].hasTurn {
		t.Errorf("turn_usage lines = %+v, want one line for failed turn 1 with the field omitted", tus)
	}
}

// TestInfraRetryDirectThenRepair: turn 1 fails with a 500, /retry1 succeeds
// but herder verify fails a check, and the v4 DirectRepair (/fix) runs
// cleanly on the same worktree, summing all three turns' usage. The repair
// turn receives the retry turn's real RepairOutput diagnostics — the delta
// brief content, not just a call count.
func TestInfraRetryDirectThenRepair(t *testing.T) {
	t.Parallel()

	const repairOutput = "$ make check\nexit 1\nboom: x.go:42: undefined: widget"
	fake := &infraFake{
		directScript: map[string][]DirectOutcome{
			"a": {retryableDirectFail("a", 1, tokUsage(10, 0))},
		},
		directRetry: map[string][]DirectOutcome{
			"a": {func() DirectOutcome {
				out := DirectVerifyFailed("writer done", "run-a", "/wt/a", failedCheckReceipt("a/x.go"), "check failed").WithUsage(tokUsage(20, 0))
				out.Turn = 2
				out.RepairOutput = repairOutput
				return out
			}()},
		},
		correctScript: map[string]DirectOutcome{
			"a": func() DirectOutcome {
				out := DirectOK("repaired", "run-a", "/wt/a", VerifyReceipt{
					Verdict: "pass", ScopeOK: true,
					Checks:       []CheckResult{{Cmd: "make a", ExitCode: intPtr(0), Passed: true}},
					ChangedFiles: []string{"a/x.go"}, TreeOID: "tree-fixed",
				}).WithUsage(tokUsage(30, 0))
				out.Turn = 3
				return out
			}(),
		},
	}
	cfg := infraConfig(t, fake, fakeResolver{})
	cfg.BaseSHA = strings.Repeat("1", 40)
	cfg.DirectRepair = true
	res, err := runScript(t, cfg, oneImplementScript, "")
	if err != nil {
		t.Fatalf("run: %v", err)
	}
	var receipt map[string]any
	if err := json.Unmarshal(res, &receipt); err != nil {
		t.Fatalf("result %s: %v", res, err)
	}
	if receipt["status"] != "ok" {
		t.Errorf("receipt status = %v, want ok after the repair", receipt["status"])
	}
	if got := fake.numRetryCalls(); got != 1 {
		t.Errorf("retry calls = %d, want 1", got)
	}
	if len(fake.correctCalls) != 1 {
		t.Fatalf("repair calls = %d, want 1", len(fake.correctCalls))
	}
	// The repair turn receives the retry turn's own outcome: its real
	// RepairOutput diagnostics and the failing-check problem text that the
	// backend renders into the delta brief.
	prev := fake.correctPrev[0]
	if prev.RepairOutput != repairOutput {
		t.Errorf("repair prev RepairOutput = %q, want the retry turn's %q", prev.RepairOutput, repairOutput)
	}
	if prev.Status() != StatusVerifyFailed {
		t.Errorf("repair prev status = %s, want verify_failed", prev.Status())
	}
	lines := readJournal(t, cfg.RunDir)
	settle := settlesOf(lines)[0]
	if settle.Status != StatusOK {
		t.Errorf("settle status = %s, want ok", settle.Status)
	}
	if settle.Usage == nil || *settle.Usage.InputTokens != 60 {
		t.Errorf("settle usage = %+v, want all three turns merged (60)", settle.Usage)
	}
	// Two durable placeholders: failed turn 1 (omitted field) and the
	// cumulative spend through turn 2 at the /fix admission.
	tus := turnUsageLines(t, cfg.RunDir, settle.Key)
	if len(tus) != 2 {
		t.Fatalf("turn_usage lines = %d, want 2", len(tus))
	}
	if tus[0].hasTurn || !tus[1].hasTurn || tus[1].Turn != 2 {
		t.Errorf("turn_usage lines = (turn present %v, %d), (turn present %v, %d), want omitted turn 1 then raw turn 2",
			tus[0].hasTurn, tus[0].Turn, tus[1].hasTurn, tus[1].Turn)
	}
	if tus[1].Usage == nil || *tus[1].Usage.InputTokens != 30 {
		t.Errorf("second placeholder = %+v, want cumulative 30 through turn 2", tus[1].Usage)
	}
	_, sum, err := ReadStateAndUsage(cfg.RunDir)
	if err != nil {
		t.Fatal(err)
	}
	if sum.Tokens == nil || *sum.Tokens != 60 {
		t.Errorf("total tokens = %v, want 60 (settle replaced the placeholders)", sum.Tokens)
	}
}

// TestInfraRetryDirectNoWorktree: a retryable direct failure without a
// managed worktree never retries.
func TestInfraRetryDirectNoWorktree(t *testing.T) {
	t.Parallel()

	out := retryableDirectFail("a", 1, tokUsage(10, 0))
	out.Worktree = ""
	fake := &infraFake{directScript: map[string][]DirectOutcome{"a": {out}}}
	cfg := infraConfig(t, fake, fakeResolver{})
	cfg.BaseSHA = strings.Repeat("1", 40)
	if _, err := runScript(t, cfg, oneImplementScript, ""); err != nil {
		t.Fatalf("run: %v", err)
	}
	if got := fake.numRetryCalls(); got != 0 {
		t.Errorf("retry calls = %d, want 0 (no managed worktree)", got)
	}
}

// TestTurnUsageMultiTurnReplay: the journal loader keys turn_usage by
// (key, attempt, turn) — not by line position — and the tally counts only
// each attempt's highest-turn (cumulative) line; a settle replaces every
// turn's placeholder. The lines below are deliberately out of turn order and
// interleaved across keys.
func TestTurnUsageMultiTurnReplay(t *testing.T) {
	t.Parallel()

	key := strings.Repeat("a", 64)
	key2 := strings.Repeat("b", 64)
	lines := []string{
		`{"type":"dispatch","time":"2026-01-01T00:00:00Z","key":"` + key + `","path":"p/a","attempt":1,"route":{"executor":"vibe","model":"m","effort":"","profile":""}}`,
		`{"type":"turn_usage","time":"2026-01-01T00:00:03Z","key":"` + key + `","path":"p/a","attempt":1,"turn":3,"usage":{"input_tokens":60,"output_tokens":20}}`,
		`{"type":"dispatch","time":"2026-01-01T00:00:00Z","key":"` + key2 + `","path":"p/b","attempt":1,"route":{"executor":"vibe","model":"m","effort":"","profile":""}}`,
		`{"type":"turn_usage","time":"2026-01-01T00:00:01Z","key":"` + key + `","path":"p/a","attempt":1,"usage":{"input_tokens":10,"output_tokens":5}}`,
		`{"type":"turn_usage","time":"2026-01-01T00:00:01Z","key":"` + key2 + `","path":"p/b","attempt":1,"usage":{"input_tokens":7,"output_tokens":3}}`,
		`{"type":"turn_usage","time":"2026-01-01T00:00:02Z","key":"` + key + `","path":"p/a","attempt":1,"turn":2,"usage":{"input_tokens":30,"output_tokens":12}}`,
	}
	data := []byte(strings.Join(lines, "\n") + "\n")
	idx, _, err := parseIndex(data)
	if err != nil {
		t.Fatalf("parseIndex: %v", err)
	}
	// Per attempt only the highest-turn cumulative line counts: key a counts
	// 60+20 (turn 3), not 10+5 + 30+12 + 60+20; key b counts its single line.
	tally := idx.effectiveUsage()
	if tally.tokens != 60+20+7+3 {
		t.Errorf("tally tokens = %d, want %d (highest-turn cumulative per attempt)", tally.tokens, 60+20+7+3)
	}
	// A settle for key a replaces every turn's placeholder with its own total.
	settle := `{"type":"settle","time":"2026-01-01T00:01:00Z","key":"` + key + `","path":"p/a","attempt":1,"status":"ok","run_ref":"run-a","value":null,"report":"","error":"","usage":{"input_tokens":100,"output_tokens":40}}` + "\n"
	idx2, _, err := parseIndex(append(data, []byte(settle)...))
	if err != nil {
		t.Fatalf("parseIndex with settle: %v", err)
	}
	tally2 := idx2.effectiveUsage()
	if tally2.tokens != 100+40+7+3 {
		t.Errorf("tally after settle = %d, want %d (settle replaced all of a's turns)", tally2.tokens, 100+40+7+3)
	}
	if len(idx2.turnUsage) != 1 {
		t.Errorf("turnUsage entries after settle = %d, want 1 (only key b's)", len(idx2.turnUsage))
	}
}

// TestInfraRetryReattachContinuesBound: a crash after /retry1 was admitted
// leaves the attempt open with turn 1's spend durable; the resume re-attaches,
// the backend's recovered outcome names turn 2, and the engine continues the
// bound from the recovered turn (next retry is /retry2, not /retry1) with
// exact cumulative accounting.
func TestInfraRetryReattachContinuesBound(t *testing.T) {
	t.Parallel()

	fake := &infraFake{
		runScript: map[string][]Outcome{"a": {retryableFail("a", 1, tokUsage(10, 0))}},
		retryErr:  map[string]error{"a": errors.New("simulated crash during the retry launch")},
	}
	cfg := infraConfig(t, fake, fakeResolver{})
	if _, err := runScript(t, cfg, oneAgentLabelScript, ""); err == nil {
		t.Fatal("first run error = nil, want the simulated crash")
	}
	// The attempt is open with turn 1's spend durable.
	lines := readJournal(t, cfg.RunDir)
	if len(settlesOf(lines)) != 0 {
		t.Fatalf("settles = %d, want 0 (open attempt)", len(settlesOf(lines)))
	}
	if got := turnUsageLines(t, cfg.RunDir, dispatchesOf(lines)[0].Key); len(got) != 1 {
		t.Fatalf("turn_usage lines = %d, want 1 durable placeholder", len(got))
	}

	// Resume: the backend recovers turn 2's outcome (failed retryably again,
	// with the authoritative summed usage of turns 1..2).
	recovered := retryableFail("a", 2, tokUsage(30, 0)) // sum of turns 1..2
	fake.recovered = map[string]Outcome{"a": recovered}
	fake.retryErr = nil
	fake.retryScript = map[string][]Outcome{
		"a": {func() Outcome {
			out := OK("resumed report", "run-a").WithUsage(tokUsage(40, 0))
			out.Turn = 3
			return out
		}()},
	}
	res, err := runScript(t, cfg, oneAgentLabelScript, "")
	if err != nil {
		t.Fatalf("resume: %v", err)
	}
	if string(res) != `"resumed report"` {
		t.Errorf("result %s", res)
	}
	// The next retry is /retry2 (the recovered turn 2 implies one retry was
	// already used), never a duplicate /retry1.
	if len(fake.retryCalls) != 2 || fake.retryCalls[0] != 1 || fake.retryCalls[1] != 2 {
		t.Errorf("retry calls = %v, want [1 2] across the crash", fake.retryCalls)
	}
	lines = readJournal(t, cfg.RunDir)
	if d := len(dispatchesOf(lines)); d != 1 {
		t.Errorf("dispatches = %d, want 1 (the re-attach writes no new line)", d)
	}
	settle := settlesOf(lines)[0]
	if settle.Status != StatusOK {
		t.Errorf("settle status = %s, want ok", settle.Status)
	}
	// Merged spend: recovered sum (30) + retry turn (40) = 70, counted once.
	if settle.Usage == nil || *settle.Usage.InputTokens != 70 {
		t.Errorf("settle usage = %+v, want 70", settle.Usage)
	}
	_, sum, err := ReadStateAndUsage(cfg.RunDir)
	if err != nil {
		t.Fatal(err)
	}
	if sum.Tokens == nil || *sum.Tokens != 70 {
		t.Errorf("total tokens = %v, want 70 (no double count with the placeholders)", sum.Tokens)
	}
}

// TestInfraRetryDisabled: MaxInfraRetries 0 (legacy runs, --no-retry) settles
// the retryable failure immediately with no retry call.
func TestInfraRetryDisabled(t *testing.T) {
	t.Parallel()

	fake := &infraFake{runScript: map[string][]Outcome{"a": {retryableFail("a", 1, tokUsage(10, 0))}}}
	cfg := infraConfig(t, fake, fakeResolver{})
	cfg.MaxInfraRetries = 0
	_, err := runScript(t, cfg, oneAgentLabelScript, "")
	if err != nil {
		t.Fatalf("run: %v", err)
	}
	if got := fake.numRetryCalls(); got != 0 {
		t.Errorf("retry calls = %d, want 0 (retry disabled)", got)
	}
	settle := settlesOf(readJournal(t, cfg.RunDir))[0]
	if settle.Status != StatusFailed {
		t.Errorf("settle status = %s, want failed", settle.Status)
	}
	if got := turnUsageLines(t, cfg.RunDir, settle.Key); len(got) != 0 {
		t.Errorf("turn_usage lines = %d, want 0 (no retry admission ran)", len(got))
	}
}

// TestInfraRetryExecutorWithoutInterface: an executor that does not implement
// InfraRetrier never retries even when enabled.
func TestInfraRetryExecutorWithoutInterface(t *testing.T) {
	t.Parallel()

	fake := &fakeExec{failFor: map[string]bool{"a": true}}
	cfg := infraConfig(t, fake, fakeResolver{})
	_, err := runScript(t, cfg, oneAgentLabelScript, "")
	if err != nil {
		t.Fatalf("run: %v", err)
	}
	settle := settlesOf(readJournal(t, cfg.RunDir))[0]
	if settle.Status != StatusFailed {
		t.Errorf("settle status = %s, want failed", settle.Status)
	}
}

// TestInfraRetryRetryTurnOwnText: a failed turn holding a valid fenced json
// block followed by an empty finished retry must trigger the schema
// correction, not return the failed turn's block — the retry turn's own text
// is the result.
func TestInfraRetryRetryTurnOwnText(t *testing.T) {
	t.Parallel()

	failed := Failed("partial findings\n\n```json\n{\"verdict\": \"approve\"}\n```\n", "run-a", "provider_error (HTTP 500): high demand (herder run run-a)").WithUsage(tokUsage(10, 0))
	failed.Turn = 1
	failed.RetryableInfra = true
	failed.ResumableSession = true
	emptyRetry := OK("", "run-a").WithUsage(tokUsage(20, 0))
	emptyRetry.Turn = 2
	fake := &infraFake{
		runScript:   map[string][]Outcome{"a": {failed}},
		retryScript: map[string][]Outcome{"a": {emptyRetry}},
	}
	cfg := infraConfig(t, fake, fakeResolver{})
	script := `def main():
    return agent("review", model="m", label="a", schema={"type": "object", "properties": {"verdict": {"type": "string"}}})
`
	res, err := runScript(t, cfg, script, "")
	if err != nil {
		t.Fatalf("run: %v", err)
	}
	// The retry turn finished empty: its own text fails the schema check, the
	// one correction runs and also fails validation, and the call settles
	// schema_null — the failed turn's valid block is never returned.
	if string(res) != "null" {
		t.Errorf("result %s, want null (schema_null), not the failed turn's block", res)
	}
	settle := settlesOf(readJournal(t, cfg.RunDir))[0]
	if settle.Status != StatusSchemaNull {
		t.Errorf("settle status = %s, want schema_null (the correction ran on the retry turn's own text)", settle.Status)
	}
	if strings.Contains(settle.Error, "approve") {
		t.Errorf("settle error %q leaks the failed turn's block", settle.Error)
	}
}

// TestInfraRetryPlainRetryTextStable: a plain retry returns the retry turn's
// own text, identically when witnessed live and when collected after a crash
// reattachment — the failed turn's partial text never prefixes the result.
func TestInfraRetryPlainRetryTextStable(t *testing.T) {
	t.Parallel()

	newFake := func() *infraFake {
		failed := Failed("partial one", "run-a", "provider_error (HTTP 500): high demand (herder run run-a)").WithUsage(tokUsage(10, 0))
		failed.Turn = 1
		failed.RetryableInfra = true
		failed.ResumableSession = true
		retried := OK("retried report", "run-a").WithUsage(tokUsage(20, 0))
		retried.Turn = 2
		return &infraFake{
			runScript:   map[string][]Outcome{"a": {failed}},
			retryScript: map[string][]Outcome{"a": {retried}},
		}
	}
	// Live: the retry turn is witnessed in the same invocation.
	live := newFake()
	cfg := infraConfig(t, live, fakeResolver{})
	res, err := runScript(t, cfg, oneAgentLabelScript, "")
	if err != nil {
		t.Fatalf("live run: %v", err)
	}
	if string(res) != `"retried report"` {
		t.Errorf("live result %s, want the retry turn's own text", res)
	}

	// Crash during the retry launch, then resume: the re-attached run collects
	// the recovered turn-2 outcome and must return the same text.
	crashed := newFake()
	crashed.retryErr = map[string]error{"a": errors.New("simulated crash during the retry launch")}
	cfg2 := infraConfig(t, crashed, fakeResolver{})
	if _, err := runScript(t, cfg2, oneAgentLabelScript, ""); err == nil {
		t.Fatal("first run error = nil, want the simulated crash")
	}
	recovered := OK("retried report", "run-a").WithUsage(tokUsage(30, 0)) // turns 1..2 summed
	recovered.Turn = 2
	crashed.recovered = map[string]Outcome{"a": recovered}
	crashed.retryErr = nil
	crashed.retryScript = nil
	res2, err := runScript(t, cfg2, oneAgentLabelScript, "")
	if err != nil {
		t.Fatalf("resume run: %v", err)
	}
	if string(res2) != string(res) {
		t.Errorf("resumed result %s, want the same %s as the live run", res2, res)
	}
}

// TestInfraRetryBackoffCrossesFloor: a proposed backoff that would leave less
// than the deadline floor blocks the retry before any sleep. The backoff is
// computed once, the floor check runs before sleeping, and the failed turn's
// spend stays durable through the admission.
func TestInfraRetryBackoffCrossesFloor(t *testing.T) {
	t.Parallel()

	fake := &infraFake{runScript: map[string][]Outcome{"a": {retryableFail("a", 1, tokUsage(10, 0))}}}
	cfg := infraConfig(t, fake, fakeResolver{})
	cfg.CallDeadline = 10 * time.Second
	cfg.InfraRetryMinDeadline = 5 * time.Second
	backoffCalls := 0
	cfg.InfraRetryBackoff = func(retry int, retryAfter time.Duration) time.Duration {
		backoffCalls++
		return 8 * time.Second // remaining ~10s minus 8s leaves ~2s, under the 5s floor
	}
	start := time.Now()
	_, err := runScript(t, cfg, oneAgentLabelScript, "")
	if err != nil {
		t.Fatalf("run: %v", err)
	}
	if elapsed := time.Since(start); elapsed > 5*time.Second {
		t.Errorf("run took %s, want no real backoff sleep", elapsed)
	}
	if backoffCalls != 1 {
		t.Errorf("backoff calls = %d, want 1 (computed once, before the floor check)", backoffCalls)
	}
	if got := fake.numRetryCalls(); got != 0 {
		t.Errorf("retry calls = %d, want 0 (the proposed backoff crosses the floor)", got)
	}
	settle := settlesOf(readJournal(t, cfg.RunDir))[0]
	if settle.Status != StatusFailed {
		t.Errorf("settle status = %s, want failed", settle.Status)
	}
	tus := turnUsageLines(t, cfg.RunDir, settle.Key)
	if len(tus) != 1 || tus[0].Usage == nil || *tus[0].Usage.InputTokens != 10 {
		t.Errorf("turn_usage lines = %+v, want the failed turn's durable 10 tokens", tus)
	}
}

// TestInfraRetrySiblingStopDuringBackoff: with Cap 1, a sibling that settles
// unresolved while the failed call backs off latches the workflow stop; the
// backing-off call must never launch its retry, whichever layer catches the
// stop (the sleep watch, the slot re-acquisition, or the post-backoff
// re-admission).
func TestInfraRetrySiblingStopDuringBackoff(t *testing.T) {
	t.Parallel()

	inBackoff := make(chan struct{})
	releaseBackoff := make(chan struct{})
	limiter := &gateLimiter{withhold: "mb"}
	fake := &infraFake{
		runScript: map[string][]Outcome{
			"a": {retryableFail("a", 1, tokUsage(10, 0))},
			"b": {Unresolved("partial b", "run-b")},
		},
		retryScript: map[string][]Outcome{
			"a": {func() Outcome {
				out := OK("a retried", "run-a").WithUsage(tokUsage(10, 0))
				out.Turn = 2
				return out
			}()},
		},
	}
	cfg := infraConfig(t, fake, fakeResolver{})
	cfg.Cap = 1
	cfg.Limiter = limiter
	cfg.InfraRetryBackoff = func(retry int, retryAfter time.Duration) time.Duration {
		close(inBackoff)
		<-releaseBackoff
		return 0
	}
	script := `def main():
    return parallel([
        lambda: agent("a task", model="ma", label="a"),
        lambda: agent("b task", model="mb", label="b"),
    ])
`
	done := make(chan error, 1)
	finished := make(chan struct{})
	go func() {
		_, err := runScript(t, cfg, script, "")
		done <- err
		close(finished)
	}()
	<-inBackoff
	// B was withheld on its model slot until now; with A's cap slot dropped
	// for the backoff, B dispatches and settles unresolved, latching the stop.
	limiter.grantAccess()
	waitForCondition(t, finished, "sibling b to settle during a's backoff", func() bool {
		return countSettles(cfg.RunDir) >= 1
	})
	close(releaseBackoff)
	if err := <-done; err == nil {
		t.Fatal("run error = nil, want the workflow stop from b's unresolved settle")
	}
	if got := fake.numRetryCalls(); got != 0 {
		t.Errorf("retry calls = %d, want 0 (the latched stop blocks the retry)", got)
	}
}

// TestInfraRetrySiblingSpendDuringBackoff: a sibling's actual settle during
// the backoff pushes the run tally over the budget; the post-backoff
// re-admission refuses the retry under r.mu even though the first admission
// passed, so the retry never launches and the attempt stays open.
func TestInfraRetrySiblingSpendDuringBackoff(t *testing.T) {
	t.Parallel()

	inBackoff := make(chan struct{})
	releaseBackoff := make(chan struct{})
	limiter := &gateLimiter{withhold: "mb"}
	fake := &infraFake{
		runScript: map[string][]Outcome{
			"a": {retryableFail("a", 1, tokUsage(10, 0))},
			"b": {func() Outcome {
				out := OK("b report", "run-b").WithUsage(tokUsage(20, 0))
				out.Turn = 1
				return out
			}()},
		},
		retryScript: map[string][]Outcome{
			"a": {func() Outcome {
				out := OK("a retried", "run-a").WithUsage(tokUsage(10, 0))
				out.Turn = 2
				return out
			}()},
		},
	}
	cfg := infraConfig(t, fake, fakeResolver{})
	cfg.MaxTokens = 25
	cfg.Limiter = limiter
	cfg.InfraRetryBackoff = func(retry int, retryAfter time.Duration) time.Duration {
		close(inBackoff)
		<-releaseBackoff
		return 0
	}
	script := `def main():
    return parallel([
        lambda: agent("a task", model="ma", label="a"),
        lambda: agent("b task", model="mb", label="b"),
    ])
`
	done := make(chan error, 1)
	finished := make(chan struct{})
	go func() {
		_, err := runScript(t, cfg, script, "")
		done <- err
		close(finished)
	}()
	<-inBackoff
	// B was withheld until A was admitted and paused; it now dispatches and
	// settles 20 tokens, pushing the tally (A's durable 10 + B's 20) over the
	// --max-tokens 25 budget while A sleeps.
	limiter.grantAccess()
	waitForCondition(t, finished, "sibling b to settle during a's backoff", func() bool {
		return countSettles(cfg.RunDir) >= 1
	})
	close(releaseBackoff)
	err := <-done
	if err == nil {
		t.Fatal("run error = nil, want the budget refusal")
	}
	if !strings.Contains(err.Error(), "refusing the infra retry") {
		t.Errorf("run error %q, want it to name the refused infra retry", err)
	}
	if got := fake.numRetryCalls(); got != 0 {
		t.Errorf("retry calls = %d, want 0 (the re-admission refuses)", got)
	}
	// The attempt stays open: only b settled, and a's failed-turn spend is
	// durable as a turn_usage placeholder.
	lines := readJournal(t, cfg.RunDir)
	settles := settlesOf(lines)
	if len(settles) != 1 || settles[0].Status != StatusOK {
		t.Errorf("settles = %+v, want only b's ok settle (a's attempt stays open)", settles)
	}
	if got := len(turnUsageLines(t, cfg.RunDir, dispatchesOf(lines)[0].Key)); got < 1 {
		t.Errorf("turn_usage lines = %d, want a's durable failed-turn spend", got)
	}
}

// TestInfraRetryNoLaunchRefusalPreservesKnownSpendAndRunRef: when herder
// refuses an infra retry before launching (NoLaunch=true, RunRef="",
// Usage=nil), both review and direct retry paths preserve the failed turn's
// known spend and run identity on settlement instead of merging nil into
// unknown spend and blocking later budgeted dispatches.
func TestInfraRetryNoLaunchRefusalPreservesKnownSpendAndRunRef(t *testing.T) {
	t.Parallel()

	t.Run("review", func(t *testing.T) {
		t.Parallel()
		refused := Failed("", "", "herder refused the launch on an isolated checkout")
		refused.NoLaunch = true
		uA := tokUsage(10, 5)
		uB := tokUsage(4, 2)
		fake := &infraFake{
			runScript: map[string][]Outcome{
				"a": {retryableFail("a", 1, uA)},
				"b": {OK("ok-b", "run-b").WithUsage(uB)},
			},
			retryScript: map[string][]Outcome{
				"a": {refused},
			},
		}
		script := `def main():
    a = agent("a", model="m", label="a")
    b = agent("b", model="m", label="b")
    return {"a": a, "b": b}
`
		cfg := infraConfig(t, fake, fakeResolver{})
		cfg.MaxTokens = 50
		if _, err := runScript(t, cfg, script, ""); err != nil {
			t.Fatalf("Run failed (unknown spend from NoLaunch refusal blocked budgeted b): %v", err)
		}
		settles := settlesOf(readJournal(t, cfg.RunDir))
		if len(settles) != 2 {
			t.Fatalf("settles = %d, want 2 (a failed with known spend, b ok)", len(settles))
		}
		states, err := ReadState(cfg.RunDir)
		if err != nil {
			t.Fatal(err)
		}
		if len(states) != 2 || states[0].Status != StatusFailed || states[0].RunRef != "run-a" || !strings.Contains(states[0].Error, "isolated checkout") {
			t.Errorf("states = %+v, want a failed with run_ref=run-a and isolated checkout error", states)
		}
		aSettle := settles[0]
		if aSettle.Usage == nil || aSettle.Usage.UnknownReason != "" || *aSettle.Usage.InputTokens != 10 || *aSettle.Usage.OutputTokens != 5 {
			t.Errorf("a settle usage = %+v, want known 10/5 from turn 1", aSettle.Usage)
		}
		if settles[1].Status != StatusOK {
			t.Errorf("b settle status = %s, want ok", settles[1].Status)
		}
	})

	t.Run("direct", func(t *testing.T) {
		t.Parallel()
		refused := DirectFailed("", "", "/wt/a", "herder refused the launch on an isolated checkout")
		refused.NoLaunch = true
		uA := tokUsage(10, 5)
		uB := tokUsage(4, 2)
		fake := &infraFake{
			directScript: map[string][]DirectOutcome{
				"a": {retryableDirectFail("a", 1, uA)},
				"b": {DirectOK("ok-b", "run-b", "/wt/b", VerifyReceipt{Verdict: "pass", ScopeOK: true, Checks: []CheckResult{{Cmd: "true", Passed: true}}}).WithUsage(uB)},
			},
			directRetry: map[string][]DirectOutcome{
				"a": {refused},
			},
		}
		script := `def main():
    a = implement("a", model="m", paths=["a"], checks=["true"], label="a")
    b = implement("b", model="m", paths=["b"], checks=["true"], label="b")
    return {"a": a["status"], "b": b["status"]}
`
		cfg := infraConfig(t, fake, fakeResolver{})
		cfg.BaseSHA = "1111111111111111111111111111111111111111"
		cfg.MaxTokens = 50
		if _, err := runScript(t, cfg, script, ""); err != nil {
			t.Fatalf("Run failed (unknown spend from direct NoLaunch refusal blocked budgeted b): %v", err)
		}
		settles := settlesOf(readJournal(t, cfg.RunDir))
		if len(settles) != 2 {
			t.Fatalf("settles = %d, want 2", len(settles))
		}
		states, err := ReadState(cfg.RunDir)
		if err != nil {
			t.Fatal(err)
		}
		if len(states) != 2 || states[0].Status != StatusFailed || states[0].RunRef != "run-a" || !strings.Contains(states[0].Error, "isolated checkout") {
			t.Errorf("states = %+v, want a failed with run_ref=run-a and isolated checkout error", states)
		}
		aSettle := settles[0]
		if aSettle.Usage == nil || aSettle.Usage.UnknownReason != "" || *aSettle.Usage.InputTokens != 10 || *aSettle.Usage.OutputTokens != 5 {
			t.Errorf("a settle usage = %+v, want known 10/5 from turn 1", aSettle.Usage)
		}
		if settles[1].Status != StatusOK {
			t.Errorf("b settle status = %s, want ok", settles[1].Status)
		}
	})

	t.Run("correction merge", func(t *testing.T) {
		t.Parallel()
		prev := OK("draft without json", "run-c").WithUsage(tokUsage(10, 5))
		refused := Failed("", "", "herder refused the launch on an isolated checkout")
		refused.NoLaunch = true
		got := mergeOutcome(prev, refused)
		if got.RunRef != "run-c" || got.Usage == nil || got.Usage.UnknownReason != "" || *got.Usage.InputTokens != 10 || *got.Usage.OutputTokens != 5 {
			t.Errorf("mergeOutcome(NoLaunch) = (runRef=%q usage=%+v), want run-c and known 10/5", got.RunRef, got.Usage)
		}
		launchedNoUsage := Failed("", "run-c", "worker died")
		if bad := mergeOutcome(prev, launchedNoUsage); bad.Usage == nil || bad.Usage.UnknownReason == "" {
			t.Errorf("mergeOutcome(launched nil usage) = %+v, want fail-closed unknown reason", bad.Usage)
		}

		dprev := DirectVerifyFailed("draft", "run-dc", "/wt/c", VerifyReceipt{Verdict: "fail", ScopeOK: true}, "check failed").WithUsage(tokUsage(10, 5))
		drefused := DirectFailed("", "", "/wt/c", "herder refused the launch on an isolated checkout")
		drefused.NoLaunch = true
		dgot := mergeDirectOutcome(dprev, drefused)
		if dgot.RunRef != "run-dc" || dgot.Usage == nil || dgot.Usage.UnknownReason != "" || *dgot.Usage.InputTokens != 10 || *dgot.Usage.OutputTokens != 5 {
			t.Errorf("mergeDirectOutcome(NoLaunch) = (runRef=%q usage=%+v), want run-dc and known 10/5", dgot.RunRef, dgot.Usage)
		}
		dlaunchedNoUsage := DirectFailed("", "run-dc", "/wt/c", "worker died")
		if dbad := mergeDirectOutcome(dprev, dlaunchedNoUsage); dbad.Usage == nil || dbad.Usage.UnknownReason == "" {
			t.Errorf("mergeDirectOutcome(launched nil usage) = %+v, want fail-closed unknown reason", dbad.Usage)
		}
	})
}

// TestInfraRetrySlotReacquireStopsAtDeadlineFloor: when slot reacquisition
// encounters a long cooldown/contention wait, the retry stops waiting as soon
// as the remaining call deadline hits InfraRetryMinDeadline and settles the
// original failure rather than parking past the deadline.
func TestInfraRetrySlotReacquireStopsAtDeadlineFloor(t *testing.T) {
	t.Parallel()

	var tries int
	lim := &refuseAfterFirstLimiter{refuseWait: time.Hour, tries: &tries}
	fake := &infraFake{
		runScript: map[string][]Outcome{
			"a": {retryableFail("a", 1, tokUsage(10, 5))},
		},
	}
	cfg := infraConfig(t, fake, fakeResolver{})
	cfg.Limiter = lim
	cfg.CallDeadline = 120 * time.Millisecond
	cfg.InfraRetryMinDeadline = 80 * time.Millisecond
	start := time.Now()
	if _, err := runScript(t, cfg, oneAgentLabelScript, ""); err != nil {
		t.Fatalf("run: %v", err)
	}
	if elapsed := time.Since(start); elapsed > 2*time.Second {
		t.Errorf("reacquire waited %v past the 40ms floor budget", elapsed)
	}
	if got := fake.numRetryCalls(); got != 0 {
		t.Errorf("retry calls = %d, want 0 (deadline floor hit during slot wait)", got)
	}
	settles := settlesOf(readJournal(t, cfg.RunDir))
	if len(settles) != 1 || settles[0].Status != StatusFailed {
		t.Errorf("settles = %+v, want original failure settled", settles)
	}
}

type refuseAfterFirstLimiter struct {
	mu         sync.Mutex
	refuseWait time.Duration
	tries      *int
}

func (l *refuseAfterFirstLimiter) TryAcquire(_ string, _ Route) (func(), time.Duration, string, bool, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	*l.tries++
	if *l.tries == 1 {
		return func() {}, 0, "", true, nil
	}
	return nil, l.refuseWait, "cooldown", false, nil
}
