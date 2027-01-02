package engine

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log"
	"math"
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
	// composed holds every commit OID compose_tree() produced or replayed in
	// this run: the only commits a script's opt-in base= argument accepts.
	// Written under mu (compose_tree and its replay), read under mu by
	// isComposedCommit.
	composed map[string]bool
	// inFlight counts the attempts holding a reservation slot: fresh
	// dispatches admitted by gate and re-attached attempts whose corrective
	// turn admitCorrection admitted — incremented and decremented under mu
	// exactly once per slot (the attempt header's reserved flag). Every
	// admission charges a fixed reservation per in-flight call (reserveCheck).
	inFlight int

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
		composed:  map[string]bool{},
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
// It returns the durable dispatch line's time and whether the dispatch was
// freshly admitted (its in-flight slot released exactly once by appendSettle
// or the attempt's release). A new dispatch
// line beyond Config.MaxCalls is refused with a call-cap error.
func (r *runner) gate(d *dispatchLine, t time.Time) (time.Time, bool, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if err := r.ctx.Err(); err != nil {
		r.stopped = true
		return time.Time{}, false, err
	}
	if r.stopped {
		if r.primary != nil {
			return time.Time{}, false, stoppedError{fmt.Sprintf("workflow already stopping: %s", errText(r.primary))}
		}
		return time.Time{}, false, stoppedError{"workflow already stopping (unresolved call)"}
	}
	if ks, ok := r.j.lookup(d.Key); ok && ks.disp.Attempt == d.Attempt {
		return ks.dispAt, false, nil
	}
	if r.cfg.MaxCalls > 0 && r.j.dispatchCount() >= r.cfg.MaxCalls {
		return time.Time{}, false, fmt.Errorf("call cap of %d reached: refusing dispatch of %s attempt %d", r.cfg.MaxCalls, d.Path, d.Attempt)
	}
	// Budget gate: a set budget stops new dispatches before they launch,
	// fail-closed on unknown prior spend. Like the call cap, a re-attached
	// open attempt writes no line and is not re-charged here. The violation
	// is a workflow stop (r.fail at the caller), never a call failure. The
	// tally read and the dispatch append share this mu hold with every settle
	// append (see appendSettle); durable turn_usage lines and the in-flight
	// reservation (reserveCheck) count too.
	tal := r.j.usageTally()
	if err := tal.check(r.cfg.MaxTokens, r.cfg.MaxUSD); err != nil {
		return time.Time{}, false, fmt.Errorf("%w: refusing dispatch of %s attempt %d", err, d.Path, d.Attempt)
	}
	if err := r.reserveCheck(tal, r.inFlight); err != nil {
		return time.Time{}, false, fmt.Errorf("%w: refusing dispatch of %s attempt %d", err, d.Path, d.Attempt)
	}
	if err := r.j.appendDispatch(d); err != nil {
		return time.Time{}, false, err
	}
	r.inFlight++
	return t, true, nil
}

// reserveAdd returns spent + n*eff, or false when the addition would overflow
// int64 (the budgets then fail closed rather than wrap).
func reserveAdd(spent, n, eff int64) (int64, bool) {
	if n > 0 && eff > (math.MaxInt64-spent)/n {
		return 0, false
	}
	return spent + n*eff, true
}

// reserveCheck enforces the in-flight reservation under r.mu: spent plus a
// fixed reservation per active in-flight call must fit the budget before
// another dispatch or corrective turn is admitted. inFlight counts the calls
// already holding a slot, excluding the incoming one (a corrective turn of a
// slotted attempt passes only its other holders). The per-call reservation is
// the configured reserve when set, else the minimum (1 token / 1 nano-dollar);
// with an explicit reserve the incoming call's own must fit too.
func (r *runner) reserveCheck(t usageTally, inFlight int) error {
	if r.cfg.MaxTokens > 0 {
		eff := r.cfg.ReserveTokens
		if eff == 0 {
			eff = 1
		}
		// Overflow fails closed through the same refusal.
		if v, ok := reserveAdd(t.tokens, int64(inFlight), eff); !ok || v >= r.cfg.MaxTokens {
			return fmt.Errorf("budget reservation: %d tokens spent plus %d in-flight calls reach --max-tokens %d", t.tokens, inFlight, r.cfg.MaxTokens)
		}
		if r.cfg.ReserveTokens > 0 {
			if v, ok := reserveAdd(t.tokens, int64(inFlight)+1, r.cfg.ReserveTokens); !ok || v > r.cfg.MaxTokens {
				return fmt.Errorf("budget reservation: %d tokens spent plus %d in-flight calls at %d tokens each exceed --max-tokens %d", t.tokens, inFlight+1, r.cfg.ReserveTokens, r.cfg.MaxTokens)
			}
		}
	}
	if r.cfg.MaxUSD > 0 {
		maxNanos, ok := usdToNanos(r.cfg.MaxUSD)
		if !ok {
			return fmt.Errorf("budget error: --max-usd %g is outside the supported range; fail closed", r.cfg.MaxUSD)
		}
		eff := int64(1)
		if r.cfg.ReserveUSD > 0 {
			if e, ok := usdToNanos(r.cfg.ReserveUSD); !ok {
				return fmt.Errorf("budget error: reserve usd %g is outside the supported range; fail closed", r.cfg.ReserveUSD)
			} else {
				eff = e
			}
		}
		if v, ok := reserveAdd(t.usdNanos, int64(inFlight), eff); !ok || v >= maxNanos {
			return fmt.Errorf("budget reservation: $%.4f spent plus %d in-flight calls reach --max-usd %g", float64(t.usdNanos)/usdScale, inFlight, r.cfg.MaxUSD)
		}
		if r.cfg.ReserveUSD > 0 {
			if v, ok := reserveAdd(t.usdNanos, int64(inFlight)+1, eff); !ok || v > maxNanos {
				return fmt.Errorf("budget reservation: $%.4f spent plus %d in-flight calls exceed --max-usd %g", float64(t.usdNanos)/usdScale, inFlight+1, r.cfg.MaxUSD)
			}
		}
	}
	return nil
}

// admitCorrection runs the shared stop and budget decision for one further
// turn of an attempt — a corrective turn (/fix) or an infra retry
// (/retry<k>) — entirely under r.mu. The completed turns' cumulative spend is
// made durable first as a turn_usage line keyed by (key, attempt, turn) — a
// sibling stop, a refusal, an admission or an interruption never loses it;
// the journal no-ops when that turn's spend is already durable or settled,
// and the settle line later replaces every turn's placeholder, so the spend
// is charged exactly once. A persistence failure latches the stop under the
// same lock hold. Then r.stopped, then the budgets with the in-flight
// reservation: a slotted attempt (alreadyReserved) reuses its slot instead of
// double-counting it; an unslotted attempt acquires its slot atomically here
// when admitted. It returns whether the attempt holds a slot after the call.
// A run without budgets and without reported usage writes nothing, keeping
// its journal byte-identical. kind names the call surface ("agent" for a
// review call, "implement" for a direct one) and phase the turn being
// admitted ("corrective turn" or "infra retry"), so error text names the
// right call and turn. turn is the backend turn whose cumulative spend is
// journaled (1-based; 1 omits the journal field).
func (r *runner) admitCorrection(kind, key, path string, attempt, turn int, u *Usage, alreadyReserved bool, phase string) (bool, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	nowReserved := alreadyReserved
	budgeted := r.cfg.MaxTokens > 0 || r.cfg.MaxUSD > 0
	if u != nil || budgeted {
		if err := r.j.appendTurnUsage(&turnUsageLine{Type: "turn_usage", Time: now(), Key: key, Path: path, Attempt: attempt, Turn: turn, Usage: u}); err != nil {
			r.stopped = true
			return nowReserved, fmt.Errorf("%s %s: journaling turn usage: %w", kind, path, err)
		}
	}
	if r.stopped {
		if r.primary != nil {
			return nowReserved, stoppedError{fmt.Sprintf("%s %s: workflow already stopping: %s", kind, path, errText(r.primary))}
		}
		return nowReserved, stoppedError{fmt.Sprintf("%s %s: workflow already stopping (unresolved call)", kind, path)}
	}
	if !budgeted {
		return nowReserved, nil
	}
	t, _ := r.j.admissionTally(attemptID{key, attempt, normTurn(turn)})
	if err := t.check(r.cfg.MaxTokens, r.cfg.MaxUSD); err != nil {
		return nowReserved, fmt.Errorf("%s %s: %w: refusing the %s", kind, path, err, phase)
	}
	otherInFlight := r.inFlight
	if alreadyReserved {
		otherInFlight--
	}
	if err := r.reserveCheck(t, otherInFlight); err != nil {
		return nowReserved, fmt.Errorf("%s %s: %w: refusing the %s", kind, path, err, phase)
	}
	if !alreadyReserved {
		r.inFlight++
		nowReserved = true
	}
	return nowReserved, nil
}

// appendTurnUsage durably journals one attempt's cumulative spend through
// one finished backend turn under r.mu, for collecting a turn already
// launched before an interruption; the journal no-ops when that turn's spend
// is already durable. A persistence failure latches the stop under the same
// lock hold.
func (r *runner) appendTurnUsage(key, path string, attempt, turn int, u *Usage) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	if err := r.j.appendTurnUsage(&turnUsageLine{Type: "turn_usage", Time: now(), Key: key, Path: path, Attempt: attempt, Turn: turn, Usage: u}); err != nil {
		r.stopped = true
		return err
	}
	return nil
}

// appendSettle appends the settle line under r.mu — the lock every budget
// admission holds — and releases the attempt's in-flight slot only after a
// successful append: on a persistence failure the charge stays durable (its
// turn_usage line) and the stop is established under the same lock hold, so
// no sibling admits against an understated tally before the caller's r.fail.
func (r *runner) appendSettle(h *attemptHeader, s *settleLine) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	if err := r.j.appendSettle(s); err != nil {
		r.stopped = true
		return err
	}
	if h.reserved {
		h.reserved = false
		r.inFlight--
	}
	return nil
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
