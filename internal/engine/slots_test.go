package engine

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// fakeLimiter is the test SlotLimiter: per-model capacity, per-model
// concurrency counters and an optional wait reason, with no files involved.
type fakeLimiter struct {
	mu       sync.Mutex
	caps     map[string]int // model -> max concurrent (0 unlimited)
	active   map[string]int
	joined   map[string]int // total successful acquires per model
	foreign  map[string]int // slots held by an outside process (tests)
	reason   string
	waitHint time.Duration
}

func newFakeLimiter(caps map[string]int) *fakeLimiter {
	return &fakeLimiter{caps: caps, active: map[string]int{}, joined: map[string]int{}, foreign: map[string]int{}}
}

// occupy fills one slot for model from outside the engine (a sibling drover
// process), without counting as an engine acquire.
func (l *fakeLimiter) occupy(model string) func() {
	l.mu.Lock()
	l.foreign[model]++
	l.mu.Unlock()
	var once sync.Once
	return func() {
		once.Do(func() {
			l.mu.Lock()
			l.foreign[model]--
			l.mu.Unlock()
		})
	}
}

func (l *fakeLimiter) TryAcquire(alias string, route Route) (func(), time.Duration, string, bool, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	capN, ok := l.caps[route.Model]
	if !ok {
		capN = 0
	}
	if capN > 0 && l.active[route.Model]+l.foreign[route.Model] >= capN {
		reason := l.reason
		if reason == "" {
			reason = "slots"
		}
		wait := l.waitHint
		if wait <= 0 {
			wait = 20 * time.Millisecond
		}
		return nil, wait, reason, false, nil
	}
	l.active[route.Model]++
	l.joined[route.Model]++
	var once sync.Once
	release := func() {
		once.Do(func() {
			l.mu.Lock()
			l.active[route.Model]--
			l.mu.Unlock()
		})
	}
	return release, 0, "", true, nil
}

func (l *fakeLimiter) activeSlots(model string) int {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.active[model]
}

func (l *fakeLimiter) acquires(model string) int {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.joined[model]
}

// TestLimiterMixedSwarmNoStarvation: with --cap 2, model A saturated at 1
// global slot and model B free, model B completes immediately rather than
// queueing behind A. This is the try-both-or-yield invariant: the run-level
// semaphore is released before sleeping, so a saturated model cannot occupy a
// cap slot that a healthy model needs.
func TestLimiterMixedSwarmNoStarvation(t *testing.T) {
	t.Parallel()

	lim := newFakeLimiter(map[string]int{"model-a": 1, "model-b": 8})
	// Hold model A's only slot from outside, so every A attempt must yield.
	blocker := lim.occupy("model-a")
	defer blocker()

	fake := &fakeExec{}
	cfg := testConfig(t, fake, fakeResolver{})
	cfg.Cap = 2
	cfg.Limiter = lim
	// The script makes 2 model-a calls (blocked) and 1 model-b call (free).
	// model-b must finish even while both a-calls are still waiting.
	script := `
def main():
    return parallel([
        lambda: agent("a1", model="model-a", label="a1"),
        lambda: agent("a2", model="model-a", label="a2"),
        lambda: agent("b1", model="model-b", label="b1"),
    ])
`
	done := make(chan error, 1)
	var result2 []byte
	go func() {
		var rerr error
		var res []byte
		res, rerr = runScript(t, cfg, script, "")
		result2 = res
		done <- rerr
	}()
	// Wait bounded for b1 to complete while model-a is still saturated.
	deadline := time.Now().Add(5 * time.Second)
	for {
		fake.mu.Lock()
		doneB := false
		for _, l := range fake.completed {
			if l == "b1" {
				doneB = true
			}
		}
		fake.mu.Unlock()
		if doneB {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("model-b call did not complete while model-a was saturated: starvation")
		}
		time.Sleep(10 * time.Millisecond)
	}
	// Release model-a's blocker and let the run finish.
	blocker()
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("run: %v", err)
		}
	case <-time.After(15 * time.Second):
		t.Fatal("run did not finish after the blocker was released")
	}
	if len(result2) == 0 {
		t.Error("empty result")
	}
	if got := lim.acquires("model-b"); got != 1 {
		t.Errorf("model-b acquires = %d, want 1", got)
	}
	if got := lim.activeSlots("model-a"); got != 0 {
		t.Errorf("model-a leaked %d active slots", got)
	}
	if got := lim.activeSlots("model-b"); got != 0 {
		t.Errorf("model-b leaked %d active slots", got)
	}
	if got := lim.activeSlots("model-a"); got > 1 {
		t.Errorf("model-a concurrency %d exceeded its cap", got)
	}
}

// TestLimiterStopWakesQueuedWaiter: a workflow stop latches while calls are
// queued on a saturated model slot, and the queued waiters wake promptly
// (polling r.isStopped()) instead of parking until launch. Context
// cancellation wakes them too.
func TestLimiterStopWakesQueuedWaiter(t *testing.T) {
	t.Parallel()

	t.Run("stop latch", func(t *testing.T) {
		t.Parallel()
		lim := newFakeLimiter(map[string]int{"model-a": 1})
		blocker := lim.occupy("model-a")
		defer blocker()

		// u1 settles unresolved, which latches the workflow stop; a1 and a2
		// are both parked in the limiter waiting for model-a's single slot.
		fake := &fakeExec{unresolvedFor: map[string]bool{"u1": true}}
		cfg := testConfig(t, fake, fakeResolver{})
		cfg.Cap = 3
		cfg.Limiter = lim
		script := `
def main():
    return parallel([
        lambda: agent("a1", model="model-a", label="a1"),
        lambda: agent("a2", model="model-a", label="a2"),
        lambda: agent("u1", model="model-b", label="u1"),
    ])
`
		start := time.Now()
		done := make(chan error, 1)
		go func() {
			_, err := runScript(t, cfg, script, "")
			done <- err
		}()
		select {
		case err := <-done:
			if err == nil {
				t.Fatal("want the unresolved call to end the run with an error")
			}
		case <-time.After(5 * time.Second):
			t.Fatal("a queued slot waiter never woke after the workflow stop latched")
		}
		if d := time.Since(start); d > 3*time.Second {
			t.Errorf("stop waking took %v, want the queued waiters to wake promptly", d)
		}
		if got := lim.activeSlots("model-a"); got != 0 {
			t.Errorf("model-a leaked %d active slots", got)
		}
	})

	t.Run("context cancel", func(t *testing.T) {
		t.Parallel()
		lim := newFakeLimiter(map[string]int{"model-a": 1})
		blocker := lim.occupy("model-a")
		defer blocker()

		fake := &fakeExec{}
		cfg := testConfig(t, fake, fakeResolver{})
		cfg.Cap = 2
		cfg.Limiter = lim
		script := `
def main():
    return parallel([
        lambda: agent("a1", model="model-a", label="a1"),
        lambda: agent("a2", model="model-a", label="a2"),
    ])
`
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		done := make(chan error, 1)
		go func() {
			_, err := Run(ctx, cfg, []byte(script), "test.star", nil)
			done <- err
		}()
		time.Sleep(300 * time.Millisecond)
		cancel()
		select {
		case <-done:
		case <-time.After(3 * time.Second):
			t.Fatal("cancelling the context did not wake the queued slot waiter")
		}
		if got := lim.activeSlots("model-a"); got != 0 {
			t.Errorf("model-a leaked %d active slots after cancellation", got)
		}
	})
}

// TestLimiterReattachedSkipsModelWait: a re-attached attempt (an open journal
// dispatch with no settle) must not wait on the per-model pool, so already
// running workers are harvested promptly even while the pool is saturated.
func TestLimiterReattachedSkipsModelWait(t *testing.T) {
	t.Parallel()

	lim := newFakeLimiter(map[string]int{"model-a": 1})
	// Saturate the pool from outside: a re-attached attempt would block
	// forever if it consulted the limiter.
	blocker := lim.occupy("model-a")
	defer blocker()

	fake := &fakeExec{}
	cfg := testConfig(t, fake, fakeResolver{})
	cfg.Cap = 2
	cfg.Limiter = lim
	script := `def main():
    return agent("p", model="model-a", label="a1")
`
	// Seed an open dispatch (a crash mid-call) in the journal.
	seedOpenDispatch(t, cfg.RunDir, script, fakeResolver{}, "model-a")
	if _, err := runScript(t, cfg, script, ""); err != nil {
		t.Fatalf("re-attached run: %v", err)
	}
	if got := lim.acquires("model-a"); got != 0 {
		t.Errorf("re-attached attempt consulted the model pool %d times, want 0", got)
	}
	if n := fake.numCalls(); n != 1 {
		t.Errorf("re-attached attempt made %d executor calls, want 1", n)
	}
	if got := lim.activeSlots("model-a"); got != 0 {
		t.Errorf("model-a leaked %d active slots", got)
	}
}

// TestLimiterCorrectReusesHeldSlot: with model max_concurrent 1, an attempt
// that needs a schema correction runs its Correct turn inside the held slot
// without re-acquiring, so the cap-1 model never deadlocks on itself.
func TestLimiterCorrectReusesHeldSlot(t *testing.T) {
	t.Parallel()

	lim := newFakeLimiter(map[string]int{"model-a": 1})
	fake := &fakeExec{
		reportText:  map[string]string{"c1": "first turn without a block"},
		correctText: map[string]string{"c1": "Corrected.\n```json\n{\"x\": 2}\n```\n"},
	}
	cfg := testConfig(t, fake, fakeResolver{})
	cfg.Cap = 2
	cfg.Limiter = lim
	script := `
SCHEMA = {"type": "object", "properties": {"x": {"type": "integer"}}, "required": ["x"]}

def main():
    return agent("p", model="model-a", label="c1", schema=SCHEMA)
`
	done := make(chan error, 1)
	go func() {
		_, err := runScript(t, cfg, script, "")
		done <- err
	}()
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("run: %v", err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("corrective turn deadlocked on a cap-1 model slot")
	}
	if got := lim.acquires("model-a"); got != 1 {
		t.Errorf("model-a acquires = %d, want 1 (the correction reuses the held slot)", got)
	}
	if len(fake.correctCalls) != 1 {
		t.Errorf("Correct calls = %d, want 1", len(fake.correctCalls))
	}
	if got := lim.activeSlots("model-a"); got != 0 {
		t.Errorf("model-a leaked %d active slots", got)
	}
}

// TestLimiterQueuedReasonTelemetry: the queued line carries the limiter's
// wait reason only when it changes, and the reason is omitted (keeping the
// legacy bytes) when the limiter reports none.
func TestLimiterQueuedReasonTelemetry(t *testing.T) {
	t.Parallel()

	lim := newFakeLimiter(map[string]int{"model-a": 1})
	lim.reason = "cooldown"
	lim.waitHint = 5 * time.Millisecond
	blocker := lim.occupy("model-a")
	cfg := testConfig(t, &fakeExec{}, fakeResolver{})
	cfg.Cap = 2
	cfg.Limiter = lim
	script := `def main():
    return agent("p", model="model-a", label="a1")
`
	done := make(chan error, 1)
	go func() {
		_, err := runScript(t, cfg, script, "")
		done <- err
	}()
	time.Sleep(120 * time.Millisecond)
	blocker()
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("run: %v", err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("run did not finish")
	}
	events, err := ReadProgress(cfg.RunDir)
	if err != nil {
		t.Fatal(err)
	}
	reasons := map[string]int{}
	for _, e := range events {
		if e.Type == ProgressQueued && e.Reason != "" {
			reasons[e.Reason]++
		}
	}
	if reasons["cooldown"] != 1 {
		t.Errorf("queued reason emits = %v, want exactly one cooldown event", reasons)
	}
}

// seedOpenDispatch writes a journal with one open dispatch line for the
// script's single call, so the next Run re-attaches to it instead of
// dispatching fresh.
func seedOpenDispatch(t *testing.T, runDir, script string, res Resolver, model string) {
	t.Helper()
	route, err := res.Resolve(model, "")
	if err != nil {
		t.Fatal(err)
	}
	key := mustCallKey(t, script, model, route)
	line := `{"type":"dispatch","time":"2026-01-01T00:00:00Z","key":"` + key +
		`","path":"main/agent0","attempt":1,"route":{"executor":"` + route.Executor +
		`","model":"` + route.Model + `","effort":"","profile":""}}` + "\n"
	if err := os.WriteFile(filepath.Join(runDir, "journal.jsonl"), []byte(line), 0o644); err != nil {
		t.Fatal(err)
	}
}

// mustCallKey computes the engine's call key for the single agent() call in
// script by running it against a fresh diskless-ish run dir with a stub
// executor that reports the key it was called with.
func mustCallKey(t *testing.T, script, model string, _ Route) string {
	t.Helper()
	cap := &keyCapture{}
	dir := t.TempDir()
	cfg := Config{RunDir: dir, WorkDir: dir, Exec: cap, Routes: fakeResolver{}}
	if _, err := Run(context.Background(), cfg, []byte(script), "test.star", nil); err != nil {
		t.Fatalf("key capture run: %v", err)
	}
	if cap.key == "" {
		t.Fatal("key capture saw no call")
	}
	return cap.key
}

// keyCapture is a test Executor that records the call key it was handed.
type keyCapture struct{ key string }

func (k *keyCapture) Run(_ context.Context, call Call) (Outcome, error) {
	k.key = call.Key
	return OK("ok", "run-x"), nil
}

func (k *keyCapture) Correct(_ context.Context, call Call, prev Outcome, _ string) (Outcome, error) {
	return prev, nil
}

// TestLimiterNoSleepWhileHoldingSem: an attempt that is refused by the model
// pool must release the run-level semaphore before sleeping, so a second
// model's call can run at full cap.
func TestLimiterNoSleepWhileHoldingSem(t *testing.T) {
	t.Parallel()

	lim := newFakeLimiter(map[string]int{"model-a": 1})
	blocker := lim.occupy("model-a")
	defer blocker()

	var bInFlight int32
	fake := &fakeExec{onRun: func(call Call) {
		if call.Route.Model == "model-b" {
			atomic.AddInt32(&bInFlight, 1)
		}
	}}
	cfg := testConfig(t, fake, fakeResolver{})
	cfg.Cap = 1 // a single global slot: holding it while sleeping would block b forever
	cfg.Limiter = lim
	script := `
def main():
    return parallel([
        lambda: agent("a1", model="model-a", label="a1"),
        lambda: agent("b1", model="model-b", label="b1"),
    ])
`
	done := make(chan error, 1)
	go func() {
		_, err := runScript(t, cfg, script, "")
		done <- err
	}()
	deadline := time.Now().Add(5 * time.Second)
	for {
		if atomic.LoadInt32(&bInFlight) == 1 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("model-b never ran with cap 1: the model-a waiter slept while holding the semaphore")
		}
		time.Sleep(10 * time.Millisecond)
	}
	blocker()
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("run: %v", err)
		}
	case <-time.After(15 * time.Second):
		t.Fatal("run did not finish")
	}
	labels := strings.Join(fake.labels(), ",")
	if !strings.Contains(labels, "b1") {
		t.Errorf("model-b call missing from labels %q", labels)
	}
}
