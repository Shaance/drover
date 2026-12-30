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

// fallbackResolver is a fakeResolver that also implements FallbackResolver.
type fallbackResolver struct {
	fakeResolver
	fallbacks map[string][]string
}

func (r fallbackResolver) Fallbacks(alias string) []string {
	return r.fallbacks[alias]
}

// TestFallbackSpillover: with allow_fallback=True and a configured fallback
// chain, a primary pool refusal on "slots" or "cooldown" spills the attempt
// to the first fallback whose pool admits; the dispatch line journals the
// chosen alias and route; the call key still hashes the primary (K2).
func TestFallbackSpillover(t *testing.T) {
	t.Parallel()

	newCfg := func(t *testing.T, lim *fakeLimiter, fb map[string][]string) (Config, *fakeExec) {
		fake := &fakeExec{}
		cfg := testConfig(t, fake, fallbackResolver{fallbacks: fb})
		cfg.Limiter = lim
		return cfg, fake
	}

	t.Run("spills on slots full", func(t *testing.T) {
		lim := newFakeLimiter(map[string]int{"primary": 1, "fallback": 4})
		blocker := lim.occupy("primary")
		defer blocker()
		cfg, fake := newCfg(t, lim, map[string][]string{"primary": {"fallback"}})
		script := `def main():
    return agent("hello", model="primary", allow_fallback=True)
`
		if _, err := runScript(t, cfg, script, ""); err != nil {
			t.Fatalf("run: %v", err)
		}
		// The executor saw the fallback model, not the primary.
		if got := fake.labels(); len(got) != 1 {
			t.Fatalf("labels = %v, want 1 call", got)
		}
		// The limiter recorded the acquire against the fallback.
		if n := lim.acquires("fallback"); n != 1 {
			t.Errorf("fallback acquires = %d, want 1", n)
		}
		if n := lim.acquires("primary"); n != 0 {
			t.Errorf("primary acquires = %d, want 0 (spilled before acquiring)", n)
		}
	})

	t.Run("no spill without allow_fallback", func(t *testing.T) {
		lim := newFakeLimiter(map[string]int{"primary": 1, "fallback": 4})
		blocker := lim.occupy("primary")
		defer blocker()
		cfg, _ := newCfg(t, lim, map[string][]string{"primary": {"fallback"}})
		script := `def main():
    return agent("hello", model="primary")
`
		done := make(chan error, 1)
		go func() { _, err := runScript(t, cfg, script, ""); done <- err }()
		// The call blocks on the primary; release after a short wait and it
		// proceeds on the primary, never spilling.
		time.Sleep(200 * time.Millisecond)
		blocker()
		select {
		case err := <-done:
			if err != nil {
				t.Fatalf("run: %v", err)
			}
		case <-time.After(5 * time.Second):
			t.Fatal("run did not finish after releasing the primary slot")
		}
		if n := lim.acquires("fallback"); n != 0 {
			t.Errorf("fallback acquires = %d, want 0 (no allow_fallback)", n)
		}
	})

	t.Run("no spill on pace reason", func(t *testing.T) {
		lim := newFakeLimiter(map[string]int{"primary": 1, "fallback": 4})
		lim.reason = "pace"
		blocker := lim.occupy("primary")
		defer blocker()
		cfg, _ := newCfg(t, lim, map[string][]string{"primary": {"fallback"}})
		script := `def main():
    return agent("hello", model="primary", allow_fallback=True)
`
		done := make(chan error, 1)
		go func() { _, err := runScript(t, cfg, script, ""); done <- err }()
		time.Sleep(200 * time.Millisecond)
		blocker()
		lim.reason = ""
		select {
		case err := <-done:
			if err != nil {
				t.Fatalf("run: %v", err)
			}
		case <-time.After(5 * time.Second):
			t.Fatal("run did not finish")
		}
		if n := lim.acquires("fallback"); n != 0 {
			t.Errorf("fallback acquires = %d, want 0 (pace never spills)", n)
		}
	})

	t.Run("spills on cooldown reason", func(t *testing.T) {
		lim := newFakeLimiter(map[string]int{"primary": 1, "fallback": 4})
		lim.reason = "cooldown"
		blocker := lim.occupy("primary")
		defer blocker()
		cfg, _ := newCfg(t, lim, map[string][]string{"primary": {"fallback"}})
		script := `def main():
    return agent("hello", model="primary", allow_fallback=True)
`
		if _, err := runScript(t, cfg, script, ""); err != nil {
			t.Fatalf("run: %v", err)
		}
		if n := lim.acquires("fallback"); n != 1 {
			t.Errorf("fallback acquires = %d, want 1 (cooldown spills)", n)
		}
	})

	t.Run("all fallbacks busy waits and retries", func(t *testing.T) {
		lim := newFakeLimiter(map[string]int{"primary": 1, "fb1": 1, "fb2": 1})
		blockP := lim.occupy("primary")
		blockF1 := lim.occupy("fb1")
		blockF2 := lim.occupy("fb2")
		defer blockP()
		defer blockF1()
		defer blockF2()
		cfg, _ := newCfg(t, lim, map[string][]string{"primary": {"fb1", "fb2"}})
		script := `def main():
    return agent("hello", model="primary", allow_fallback=True)
`
		done := make(chan error, 1)
		go func() { _, err := runScript(t, cfg, script, ""); done <- err }()
		// All pools busy: the attempt waits. Release fb2 and it spills there.
		time.Sleep(200 * time.Millisecond)
		blockF2()
		select {
		case err := <-done:
			if err != nil {
				t.Fatalf("run: %v", err)
			}
		case <-time.After(5 * time.Second):
			t.Fatal("run did not finish after releasing fb2")
		}
		if n := lim.acquires("fb2"); n != 1 {
			t.Errorf("fb2 acquires = %d, want 1", n)
		}
	})
}

// TestDisableFallbacks: cfg.DisableFallbacks turns spillover off at runtime
// even when the call passes allow_fallback=True, so a pre-v6 run can never
// write a chosen_alias dispatch line. The attempt waits on its primary pool
// and launches there once a slot frees, exactly as if it had not opted in.
func TestDisableFallbacks(t *testing.T) {
	t.Parallel()

	lim := newFakeLimiter(map[string]int{"primary": 1, "fallback": 4})
	blocker := lim.occupy("primary")
	fake := &fakeExec{}
	cfg := testConfig(t, fake, fallbackResolver{fallbacks: map[string][]string{"primary": {"fallback"}}})
	cfg.Limiter = lim
	cfg.DisableFallbacks = true
	script := `def main():
    return agent("hello", model="primary", allow_fallback=True)
`
	done := make(chan error, 1)
	go func() { _, err := runScript(t, cfg, script, ""); done <- err }()
	// The primary is full and a fallback is free: without the gate the
	// attempt would spill immediately. Release the primary after a short
	// wait and the call must launch there instead.
	time.Sleep(200 * time.Millisecond)
	blocker()
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("run: %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("run did not finish after releasing the primary slot")
	}
	if n := lim.acquires("fallback"); n != 0 {
		t.Errorf("fallback acquires = %d, want 0 (DisableFallbacks gates spillover)", n)
	}
	if n := lim.acquires("primary"); n != 1 {
		t.Errorf("primary acquires = %d, want 1 (the attempt waited on its primary)", n)
	}
	// The journal carries no chosen_alias dispatch line.
	data, err := os.ReadFile(filepath.Join(cfg.RunDir, "journal.jsonl"))
	if err != nil {
		t.Fatalf("read journal: %v", err)
	}
	if strings.Contains(string(data), "chosen_alias") {
		t.Errorf("journal carries a chosen_alias dispatch line under DisableFallbacks:\n%s", data)
	}
}

// TestFallbackChosenAliasJournaled: a spilled attempt's dispatch line carries
// chosen_alias and the chosen route; a re-attached attempt reuses them.
func TestFallbackChosenAliasJournaled(t *testing.T) {
	t.Parallel()

	lim := newFakeLimiter(map[string]int{"primary": 1, "fallback": 4})
	blocker := lim.occupy("primary")
	defer blocker()
	fake := &fakeExec{}
	cfg := testConfig(t, fake, fallbackResolver{fallbacks: map[string][]string{"primary": {"fallback"}}})
	cfg.Limiter = lim
	script := `def main():
    return agent("hello", model="primary", allow_fallback=True)
`
	if _, err := runScript(t, cfg, script, ""); err != nil {
		t.Fatalf("run: %v", err)
	}
	// Read the journal: the dispatch line carries chosen_alias="fallback".
	data, err := os.ReadFile(filepath.Join(cfg.RunDir, "journal.jsonl"))
	if err != nil {
		t.Fatalf("read journal: %v", err)
	}
	if !strings.Contains(string(data), `"chosen_alias":"fallback"`) {
		t.Errorf("journal missing chosen_alias:\n%s", data)
	}
	// The dispatch route is the fallback's resolved route.
	if !strings.Contains(string(data), `"model":"fallback"`) {
		t.Errorf("journal dispatch route missing the fallback model:\n%s", data)
	}
}

// TestFallbackReattachOpenAttempt: a crash mid-call leaves an unsettled
// spilled dispatch line (chosen_alias + the fallback route) in the journal.
// The resume re-attaches to that attempt: the executor sees the persisted
// fallback alias and route — never the primary — no second dispatch line is
// written, and when the collected outcome is a retryable 429 the infra
// retry's slot re-acquisition targets the FALLBACK pool that actually ran,
// so the cooldown pressure lands on the fallback, not the primary.
func TestFallbackReattachOpenAttempt(t *testing.T) {
	t.Parallel()

	script := `def main():
    return agent("hello", model="primary", allow_fallback=True, label="a1")
`
	// The primary pool is saturated from outside: any slot acquisition that
	// targeted the primary would block here, so the assertions below prove
	// the re-attached attempt and its retry stayed on the fallback.
	lim := newFakeLimiter(map[string]int{"primary": 1, "fallback": 4})
	blocker := lim.occupy("primary")
	defer blocker()

	rateLimited := Failed("", "run-a1", "rate_limited (HTTP 429): slow down")
	rateLimited.Turn = 1
	rateLimited.RetryableInfra = true
	rateLimited.ResumableSession = true
	fake := &infraFake{
		recovered: map[string]Outcome{"a1": rateLimited},
		retryScript: map[string][]Outcome{
			"a1": {OK("recovered report", "run-a1")},
		},
	}
	cfg := testConfig(t, fake, fallbackResolver{fallbacks: map[string][]string{"primary": {"fallback"}}})
	cfg.Limiter = lim
	cfg.MaxInfraRetries = 1
	cfg.InfraRetryBackoff = func(retry int, retryAfter time.Duration) time.Duration { return 0 }

	// Seed the crash window: an unsettled spilled dispatch line whose key
	// hashed the PRIMARY route but whose route and chosen_alias record the
	// fallback that actually ran.
	key := mustCallKey(t, script, "primary", Route{})
	line := `{"type":"dispatch","time":"2026-01-01T00:00:00Z","key":"` + key +
		`","path":"main/agent0","attempt":1,"route":{"executor":"fake","model":"fallback","effort":"","profile":""},` +
		`"label":"a1","chosen_alias":"fallback"}` + "\n"
	if err := os.WriteFile(filepath.Join(cfg.RunDir, "journal.jsonl"), []byte(line), 0o644); err != nil {
		t.Fatal(err)
	}

	if _, err := runScript(t, cfg, script, ""); err != nil {
		t.Fatalf("resume: %v", err)
	}
	// The re-attached collection saw the persisted fallback alias and route.
	if len(fake.runCalls) != 1 {
		t.Fatalf("executor Run calls = %d, want 1 (the re-attached collection)", len(fake.runCalls))
	}
	call := fake.runCalls[0]
	if !call.Reattached {
		t.Errorf("call.Reattached = false, want the open attempt re-attached")
	}
	if call.Options.Model != "fallback" || call.Route.Model != "fallback" {
		t.Errorf("call model/route = %q/%q, want the persisted fallback alias and route", call.Options.Model, call.Route.Model)
	}
	// No second dispatch line: the re-attach writes none.
	data, err := os.ReadFile(filepath.Join(cfg.RunDir, "journal.jsonl"))
	if err != nil {
		t.Fatal(err)
	}
	if n := strings.Count(string(data), `"type":"dispatch"`); n != 1 {
		t.Errorf("dispatch lines = %d, want 1 (the re-attach writes none)", n)
	}
	// The retryable 429 drove one retry turn, and its slot re-acquisition
	// cooled the FALLBACK pool that actually ran — never the primary.
	if len(fake.retryCalls) != 1 || fake.retryCalls[0] != 1 {
		t.Errorf("retry calls = %v, want [1]", fake.retryCalls)
	}
	if n := lim.acquires("fallback"); n != 1 {
		t.Errorf("fallback acquires = %d, want 1 (the retry turn re-acquired the fallback pool)", n)
	}
	if n := lim.acquires("primary"); n != 0 {
		t.Errorf("primary acquires = %d, want 0 (the re-attached attempt never targets the primary)", n)
	}
}
