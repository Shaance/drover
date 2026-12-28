package engine

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log"
	"slices"
	"strings"
	"sync"
	"time"

	"go.starlark.net/starlark"
)

// stoppedError marks an error that is a consequence of an earlier stop, not a
// cause; it never becomes the run's primary error.
type stoppedError struct{ msg string }

func (e stoppedError) Error() string { return e.msg }

// unresolvedError marks a call that settled unresolved; it is reported through
// the run error's unresolved paths instead of becoming the primary error.
type unresolvedError struct{ path string }

func (e unresolvedError) Error() string { return "call " + e.path + " settled unresolved" }

// runner carries one Run invocation: the configuration, the cap semaphore,
// the workflow stop state and the journal. mu guards the stop state; the
// dispatch gate holds it across the stop check and the dispatch append so no
// dispatch starts after a stop. Lock order: mu, then journal.mu.
type runner struct {
	cfg       Config
	ctx       context.Context
	sem       chan struct{}
	prog      *log.Logger
	vals      *validator
	j         *journal
	telemetry *progressLog

	mu         sync.Mutex
	stopped    bool
	primary    error
	unresolved []string
	resolved   map[string]bool // paths whose terminal replay hit returned a result this run
	// pendingUsage reserves the in-flight first-turn spend of attempts whose
	// corrective turn was admitted and is awaiting/running, keyed by call
	// key+attempt, until the settle line records the merged usage. Guarded by
	// mu and consulted by every budget admission, so parallel siblings cannot
	// all pass against the same unreserved balance.
	pendingUsage map[attemptID]*Usage

	// cleanOnce/cleanErr latch the one CleanTracks check per invocation: it
	// runs lazily on the first direct dispatch, so review-only runs and
	// fully replayed resumes never touch the checkout.
	cleanOnce sync.Once
	cleanErr  error
}

func openRunner(ctx context.Context, cfg Config, capLimit int) (*runner, error) {
	j, err := openJournal(journalPath(cfg.RunDir))
	if err != nil {
		return nil, err
	}
	w := cfg.Progress
	if w == nil {
		w = io.Discard
	}
	r := &runner{
		cfg:       cfg,
		ctx:       ctx,
		sem:       make(chan struct{}, capLimit),
		prog:      log.New(w, "", 0),
		vals:      &validator{},
		j:         j,
		telemetry: newProgressLog(cfg.RunDir),
		resolved:  map[string]bool{},
	}
	// Telemetry: mark the invocation boundary. progress.jsonl appends across
	// resumes, so a viewer uses the latest "start" to tell this invocation's
	// queued events from an earlier invocation's abandoned ones.
	r.telemetry.emitStart()
	return r, nil
}

func (r *runner) close() error {
	r.telemetry.close()
	return r.j.close()
}

// gate appends the dispatch line if the workflow is still running and the
// context is live, and writes no second line for a (key, attempt) that is
// already durably dispatched (an orphan replay re-uses the first line, keeping
// the original dispatch time). It holds r.mu across the checks and the append.
// It returns the durable dispatch line's time: the journal's original time on
// a re-attach, the just-written line's time on a fresh dispatch. A new dispatch
// line beyond Config.MaxCalls is refused with a call-cap error.
func (r *runner) gate(d *dispatchLine, t time.Time) (time.Time, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if err := r.ctx.Err(); err != nil {
		r.stopped = true
		return time.Time{}, err
	}
	if r.stopped {
		if r.primary != nil {
			return time.Time{}, stoppedError{fmt.Sprintf("workflow already stopping: %s", errText(r.primary))}
		}
		return time.Time{}, stoppedError{"workflow already stopping (unresolved call)"}
	}
	if ks, ok := r.j.idx.lookup(d.Key); ok && ks.disp.Attempt == d.Attempt {
		return ks.dispAt, nil
	}
	if r.cfg.MaxCalls > 0 && r.j.dispatchCount() >= r.cfg.MaxCalls {
		return time.Time{}, fmt.Errorf("call cap of %d reached: refusing dispatch of %s attempt %d", r.cfg.MaxCalls, d.Path, d.Attempt)
	}
	// Budget gate: a set budget stops new dispatches before they launch,
	// fail-closed on unknown prior spend. Like the call cap, a re-attached
	// open attempt writes no line and is not re-charged here. The violation
	// is a workflow stop (r.fail at the caller), never a call failure. The
	// tally read and the dispatch append share this mu hold with every settle
	// append (see appendSettle), so no settlement can interleave between them;
	// in-flight corrective reservations count too.
	tal := r.j.usageTally()
	for _, p := range r.pendingUsage {
		tal.add(p)
	}
	if err := tal.check(r.cfg.MaxTokens, r.cfg.MaxUSD); err != nil {
		return time.Time{}, fmt.Errorf("%s: refusing dispatch of %s attempt %d", err, d.Path, d.Attempt)
	}
	if err := r.j.appendDispatch(d); err != nil {
		return time.Time{}, err
	}
	return t, nil
}

// admitCorrection runs the shared stop and budget decision for a corrective
// turn, entirely under r.mu: r.stopped first, then settled spend + in-flight
// reservations + this turn's first-turn spend against the budgets. Admission
// reserves the first-turn spend in r.pendingUsage until the settle line
// records the merged usage (cleared in appendSettle); refusal durably
// journals it as a turn_usage line first, so it survives resume. An attempt
// whose spend is already durable is neither charged nor reserved again. A
// run without budgets admits freely.
func (r *runner) admitCorrection(key, path string, attempt int, u *Usage) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.stopped {
		if r.primary != nil {
			return stoppedError{fmt.Sprintf("agent %s: workflow already stopping: %s", path, errText(r.primary))}
		}
		return stoppedError{fmt.Sprintf("agent %s: workflow already stopping (unresolved call)", path)}
	}
	if r.cfg.MaxTokens <= 0 && r.cfg.MaxUSD <= 0 {
		return nil
	}
	id := attemptID{key, attempt}
	t, durable := r.j.admissionTally(id)
	for pid, p := range r.pendingUsage {
		if pid != id {
			t.add(p)
		}
	}
	if !durable {
		t.add(u)
	}
	if err := t.check(r.cfg.MaxTokens, r.cfg.MaxUSD); err != nil {
		if !durable {
			// Refused: make the first turn's spend durable before the stop.
			if aerr := r.j.appendTurnUsage(&turnUsageLine{Type: "turn_usage", Time: now(), Key: key, Path: path, Attempt: attempt, Usage: u}); aerr != nil {
				return fmt.Errorf("agent %s: journaling turn usage: %w", path, aerr)
			}
		}
		return fmt.Errorf("agent %s: %s: refusing the corrective turn", path, err)
	}
	if !durable {
		if r.pendingUsage == nil {
			r.pendingUsage = map[attemptID]*Usage{}
		}
		r.pendingUsage[id] = u
	}
	return nil
}

// appendTurnUsage durably journals one attempt's first-turn spend under
// r.mu, for collecting a corrective turn already launched before an
// interruption; the journal no-ops when the spend is already durable.
func (r *runner) appendTurnUsage(key, path string, attempt int, u *Usage) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.j.appendTurnUsage(&turnUsageLine{Type: "turn_usage", Time: now(), Key: key, Path: path, Attempt: attempt, Usage: u})
}

// appendSettle appends the settle line under r.mu — the lock every budget
// admission holds — so the accounting is atomic against them, and clears the
// attempt's in-flight reservation exactly when the merged usage is recorded.
func (r *runner) appendSettle(h *attemptHeader, s *settleLine) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	delete(r.pendingUsage, attemptID{h.Key, h.Attempt})
	return r.j.appendSettle(s)
}

func (r *runner) stop(err error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	var se stoppedError
	var ue unresolvedError
	if errors.As(err, &se) || errors.As(err, &ue) {
		r.stopped = true
		return
	}
	// Keep the first cause, but upgrade it to the Starlark EvalError wrapping
	// it, so the run error keeps the backtrace with file:line. The stop flag
	// itself is set immediately, before any unwinding.
	if r.primary == nil || errors.Is(err, r.primary) {
		r.primary = err
	}
	r.stopped = true
}

func (r *runner) fail(err error) error {
	r.stop(err)
	return err
}

func (r *runner) addUnresolved(path string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.unresolved = append(r.unresolved, path)
	r.stopped = true
}

// markResolved records a path whose terminal replay hit returned a result
// this run; fresh settlements are covered by the journal's latest-status map,
// which updates on append, so a stale unresolved line is not reported forever.
func (r *runner) markResolved(path string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.resolved[path] = true
}

// stoppedHit records a terminal hit for the diagnostic when a sibling stopped
// the run first. A primary error does not close the unresolved list, and only
// an unresolved stop opens it. A terminal result hit (ok, schema_null or
// verify_failed) marks the path resolved unconditionally, even before any
// unresolved sibling has opened the list, so the diagnostic never depends on
// sibling completion order; the unresolved append keeps its guard.
func (r *runner) stoppedHit(path string, status Status) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if status == StatusOK || status == StatusSchemaNull || status == StatusVerifyFailed {
		r.resolved[path] = true
		return
	}
	if len(r.unresolved) == 0 {
		return
	}
	if status == StatusUnresolved {
		r.unresolved = append(r.unresolved, path)
	}
}

func (r *runner) isStopped() bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.stopped
}

// runError is the run's final error: the display text (unresolved paths plus
// the primary cause's expanded trace) and the primary cause itself, so
// callers can classify the failure with errors.Is and errors.As.
type runError struct {
	msg     string
	primary error
}

func (e *runError) Error() string { return e.msg }
func (e *runError) Unwrap() error { return e.primary }

// stateErr builds the run's error: the unresolved paths plus the first
// workflow error with its backtrace. Journal history is consulted only when
// this run ends on an unresolved call; the supplement is the latest settle
// per path in journal order, overridden by this run's replay-hit resolutions
// and live unresolved paths. The per-key index stays the only replay
// authority. Nil when the run recorded no stop.
func (r *runner) stateErr() error {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.primary == nil && len(r.unresolved) == 0 {
		return nil
	}
	var paths []string
	if len(r.unresolved) > 0 {
		paths = append(paths, r.unresolved...)
		r.j.mu.Lock()
		for p, st := range r.j.idx.latest {
			if st == StatusUnresolved && !r.resolved[p] {
				paths = append(paths, p)
			}
		}
		r.j.mu.Unlock()
		slices.Sort(paths)
		paths = slices.Compact(paths)
	}
	var parts []string
	if len(paths) > 0 {
		parts = append(parts, "unresolved calls: "+strings.Join(paths, ", "))
	}
	if r.primary != nil {
		parts = append(parts, errText(r.primary))
	}
	return &runError{msg: strings.Join(parts, "; "), primary: r.primary}
}

// errText renders an error for the run result, expanding a Starlark
// EvalError to its backtrace; an outer call-site wrapper keeps its text.
func errText(err error) string {
	var cs *callSiteError
	if errors.As(err, &cs) {
		return cs.site + ": " + errText(cs.err)
	}
	var ee *starlark.EvalError
	if errors.As(err, &ee) {
		return strings.TrimSpace(ee.Backtrace())
	}
	return err.Error()
}
