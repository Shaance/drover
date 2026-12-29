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
	directRecovered  map[string]DirectOutcome
	correctScript    map[string]DirectOutcome
	runCalls         []Call
	retryCalls       []int
	directCalls      []DirectCall
	directRetryCalls []int
	correctCalls     []DirectCall
	// onRetry, when set, runs on the retry goroutine before the retry turn
	// answers; the backoff test uses it to prove slot release.
	onRetry func(label string, retry int)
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
	onRetry := f.onRetry
	script := f.retryScript[label]
	var out Outcome
	var err error
	if len(script) > 0 {
		out = script[0]
		f.retryScript[label] = script[1:]
	}
	err = f.retryErr[label]
	f.mu.Unlock()
	if onRetry != nil {
		onRetry(label, retry)
	}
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
	if call.Reattached {
		if out, ok := f.directRecovered[label]; ok {
			return out, nil
		}
	}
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
	onRetry := f.onRetry
	script := f.directRetry[label]
	var out DirectOutcome
	if len(script) > 0 {
		out = script[0]
		f.directRetry[label] = script[1:]
	}
	f.mu.Unlock()
	if onRetry != nil {
		onRetry(label, retry)
	}
	if out.Status() == "" {
		return DirectOK("retried "+label, prev.RunRef, prev.Worktree, VerifyReceipt{Verdict: "pass", ScopeOK: true}), nil
	}
	return out, nil
}

func (f *infraFake) CorrectDirect(_ context.Context, call DirectCall, prev DirectOutcome, problem string) (DirectOutcome, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.correctCalls = append(f.correctCalls, call)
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
type turnUsageJSON struct {
	Key     string `json:"key"`
	Attempt int    `json:"attempt"`
	Turn    int    `json:"turn"`
	Usage   *Usage `json:"usage"`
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
		out = append(out, l)
	}
	return out
}

// journalLineTurn decodes a turn_usage line's turn the way the loader does.
func journalLineTurn(l turnUsageJSON) int { return normTurn(l.Turn) }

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
	if got := journalLineTurn(tus[0]); got != 1 {
		t.Errorf("turn_usage turn = %d, want 1 (omitted field)", got)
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
	if got := journalLineTurn(tus[0]); got != 1 {
		t.Errorf("first turn_usage turn = %d, want 1", got)
	}
	if got := journalLineTurn(tus[1]); got != 2 {
		t.Errorf("second turn_usage turn = %d, want 2", got)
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

// TestInfraRetryExhausted: every turn fails retryably; the bound stops the
// loop at MaxInfraRetries and the call settles failed with the last turn's
// cause-first error.
func TestInfraRetryExhausted(t *testing.T) {
	t.Parallel()

	fake := &infraFake{
		runScript: map[string][]Outcome{"a": {retryableFail("a", 1, tokUsage(10, 0))}},
		retryScript: map[string][]Outcome{
			"a": {retryableFail("a", 2, tokUsage(10, 0)), retryableFail("a", 3, tokUsage(10, 0))},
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
	if !strings.Contains(settle.Error, "provider_error (HTTP 500)") {
		t.Errorf("settle error %q, want the last turn's cause-first text", settle.Error)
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

// TestInfraRetryDeadlineFloor: with the remaining call deadline under the
// floor, the retry never launches and the call settles failed at once.
func TestInfraRetryDeadlineFloor(t *testing.T) {
	t.Parallel()

	fake := &infraFake{
		runScript: map[string][]Outcome{"a": {retryableFail("a", 1, tokUsage(10, 0))}},
	}
	cfg := infraConfig(t, fake, fakeResolver{})
	cfg.CallDeadline = time.Second
	cfg.InfraRetryMinDeadline = 2 * time.Minute
	_, err := runScript(t, cfg, oneAgentLabelScript, "")
	if err != nil {
		t.Fatalf("run: %v", err)
	}
	if got := fake.numRetryCalls(); got != 0 {
		t.Errorf("retry calls = %d, want 0 (deadline floor)", got)
	}
	settle := settlesOf(readJournal(t, cfg.RunDir))[0]
	if settle.Status != StatusFailed {
		t.Errorf("settle status = %s, want failed", settle.Status)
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

// recordingLimiter is a SlotLimiter that records every acquisition and
// release per model alias.
type recordingLimiter struct {
	mu     sync.Mutex
	events []string
}

func (l *recordingLimiter) TryAcquire(alias string, route Route) (func(), time.Duration, string, bool, error) {
	l.mu.Lock()
	l.events = append(l.events, "acquire "+alias)
	l.mu.Unlock()
	return func() {
		l.mu.Lock()
		l.events = append(l.events, "release "+alias)
		l.mu.Unlock()
	}, 0, "", true, nil
}

func (l *recordingLimiter) snapshot() []string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return append([]string(nil), l.events...)
}

// TestInfraRetryReleasesSlotsDuringBackoff: with Cap 1, the retrying call
// drops both the run semaphore and its per-model slot before the backoff, so
// a sibling call on a healthy model dispatches and settles while the failed
// call sleeps; the retry then re-acquires through the limiter.
func TestInfraRetryReleasesSlotsDuringBackoff(t *testing.T) {
	t.Parallel()

	inBackoff := make(chan struct{})
	releaseBackoff := make(chan struct{})
	limiter := &recordingLimiter{}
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
	go func() {
		_, err := runScript(t, cfg, script, "")
		done <- err
	}()
	<-inBackoff
	// While A backs off with Cap 1, B must dispatch and settle: the sem and
	// A's model slot were released before the sleep.
	deadline := time.Now().Add(10 * time.Second)
	for {
		fake.mu.Lock()
		bSettled := false
		for _, c := range fake.runCalls {
			if c.Options.Label == "b" {
				bSettled = true
			}
		}
		fake.mu.Unlock()
		if bSettled {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("sibling b never dispatched during a's backoff: slots were not released")
		}
		time.Sleep(5 * time.Millisecond)
	}
	// B must also have SETTLED (not just dispatched) before the retry launches.
	// A cannot settle while it backs off, so any settle line must be B's.
	for {
		if len(settlesOf(readJournal(t, cfg.RunDir))) >= 1 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("sibling b never settled during a's backoff")
		}
		time.Sleep(5 * time.Millisecond)
	}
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
	join := strings.Join(events, "|")
	if !strings.Contains(join, "release ma") {
		t.Errorf("limiter events %v, want a release of ma during the backoff", events)
	}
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
	if len(tus) != 1 || journalLineTurn(tus[0]) != 1 {
		t.Errorf("turn_usage lines = %+v, want one line for failed turn 1", tus)
	}
}

// TestInfraRetryDirectThenRepair: turn 1 fails with a 500, /retry1 succeeds
// but herder verify fails a check, and the v4 DirectRepair (/fix) runs
// cleanly on the same worktree, summing all three turns' usage.
func TestInfraRetryDirectThenRepair(t *testing.T) {
	t.Parallel()

	fake := &infraFake{
		directScript: map[string][]DirectOutcome{
			"a": {retryableDirectFail("a", 1, tokUsage(10, 0))},
		},
		directRetry: map[string][]DirectOutcome{
			"a": {func() DirectOutcome {
				out := DirectVerifyFailed("writer done", "run-a", "/wt/a", failedCheckReceipt("a/x.go"), "check failed").WithUsage(tokUsage(20, 0))
				out.Turn = 2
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
		t.Errorf("repair calls = %d, want 1", len(fake.correctCalls))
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
	if journalLineTurn(tus[0]) != 1 || journalLineTurn(tus[1]) != 2 {
		t.Errorf("turn_usage turns = %d, %d, want 1, 2", journalLineTurn(tus[0]), journalLineTurn(tus[1]))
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
// (key, attempt, turn) and the tally counts only each attempt's highest-turn
// (cumulative) line; a settle replaces every turn's placeholder.
func TestTurnUsageMultiTurnReplay(t *testing.T) {
	t.Parallel()

	key := strings.Repeat("a", 64)
	key2 := strings.Repeat("b", 64)
	lines := []string{
		`{"type":"dispatch","time":"2026-01-01T00:00:00Z","key":"` + key + `","path":"p/a","attempt":1,"route":{"executor":"vibe","model":"m","effort":"","profile":""}}`,
		`{"type":"turn_usage","time":"2026-01-01T00:00:01Z","key":"` + key + `","path":"p/a","attempt":1,"usage":{"input_tokens":10,"output_tokens":5}}`,
		`{"type":"turn_usage","time":"2026-01-01T00:00:02Z","key":"` + key + `","path":"p/a","attempt":1,"turn":2,"usage":{"input_tokens":30,"output_tokens":12}}`,
		`{"type":"turn_usage","time":"2026-01-01T00:00:03Z","key":"` + key + `","path":"p/a","attempt":1,"turn":3,"usage":{"input_tokens":60,"output_tokens":20}}`,
		`{"type":"dispatch","time":"2026-01-01T00:00:00Z","key":"` + key2 + `","path":"p/b","attempt":1,"route":{"executor":"vibe","model":"m","effort":"","profile":""}}`,
		`{"type":"turn_usage","time":"2026-01-01T00:00:01Z","key":"` + key2 + `","path":"p/b","attempt":1,"usage":{"input_tokens":7,"output_tokens":3}}`,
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
