package engine

import (
	"errors"
	"fmt"
	"time"
)

// errRetryDeadlineFloor signals that a retry turn's slot wait hit the
// remaining-deadline floor before reacquiring slots, so the retry loop stops
// waiting and settles the original failed outcome.
var errRetryDeadlineFloor = errors.New("infra retry deadline floor reached")

// attemptSlots owns the run-level cap slot and the per-model slot for one
// attempt of a call, separate from the attempt's in-flight budget reservation
// (the header's reserved flag). The infra retry drops both slots before
// sleeping for backoff — so a healthy sibling model never starves behind a
// 429/5xx cooldown and per-model cooldowns apply naturally — and re-acquires
// them afterwards; the reservation stays held across the backoff.
type attemptSlots struct {
	r     *runner
	h     *attemptHeader
	model func() // per-model release, nil when no limiter slot is held
	held  bool   // the cap slot (and model slot) are currently held
}

// drop releases the cap slot and the per-model slot, keeping the in-flight
// reservation. Idempotent.
func (s *attemptSlots) drop() {
	if !s.held {
		return
	}
	s.held = false
	releaseModel(s.model)
	s.model = nil
	<-s.r.sem
}

// release drops the slots and releases the attempt's in-flight reservation
// exactly once (the header flag makes it idempotent against appendSettle).
func (s *attemptSlots) release() {
	s.drop()
	s.r.mu.Lock()
	if s.h.reserved {
		s.h.reserved = false
		s.r.inFlight--
	}
	s.r.mu.Unlock()
}

// reacquire takes the cap slot and the per-model slot again after a backoff,
// through the same try-both-or-yield path a fresh dispatch uses, so per-model
// cooldowns and cross-run limits apply to the retry turn too.
func (s *attemptSlots) reacquire() error {
	if s.held {
		return nil
	}
	model, err := s.r.acquireTurnSlots(s.h, true)
	if err != nil {
		return err
	}
	s.model, s.held = model, true
	return nil
}

// acquireTurnSlots takes the run-level cap slot and, when a limiter is
// configured, the per-model slot together. A re-attached attempt's FIRST turn
// skips the model wait (its worker is already running and must be harvested
// promptly); a retry turn (forRetry) always waits on the model pool. Without a
// limiter the cap slot is polled through sleepSlotWait with stop-latch checks,
// so a stopped run never blocks or launches after the stop latches.
func (r *runner) acquireTurnSlots(h *attemptHeader, forRetry bool) (func(), error) {
	if r.cfg.Limiter != nil && (forRetry || !h.Reattached) {
		return r.acquireSlots(h, forRetry)
	}
	for {
		if err := r.ctx.Err(); err != nil {
			return nil, err
		}
		if r.isStopped() {
			return nil, stoppedError{"workflow already stopping"}
		}
		if forRetry && !r.infraDeadlineRemaining(h) {
			return nil, errRetryDeadlineFloor
		}
		select {
		case r.sem <- struct{}{}:
			return nil, nil
		default:
			d := slotPollMin + jitterDuration(slotPollJitterRange)
			var err error
			if forRetry {
				err = r.retryWaitSleep(h, d)
			} else {
				err = r.sleepSlotWait(d)
			}
			if err != nil {
				return nil, err
			}
		}
	}
}

// retryWaitSleep sleeps up to d while honoring r.ctx, r.isStopped, and the
// attempt's infra-retry deadline floor: if the floor is already reached it
// returns errRetryDeadlineFloor immediately, and otherwise clamps the sleep so
// a retry wait never outlasts the floor.
func (r *runner) retryWaitSleep(h *attemptHeader, d time.Duration) error {
	if r.cfg.CallDeadline > 0 {
		budget := r.deadlineRemaining(h) - r.infraFloor()
		if budget <= 0 {
			return errRetryDeadlineFloor
		}
		if d > budget {
			d = budget
		}
	}
	return r.sleepSlotWait(d)
}

// outcomeTurn returns the backend turn an outcome settled on, reading an
// unknown (0) turn as 1.
func outcomeTurn(o Outcome) int { return normTurn(o.Turn) }

// directOutcomeTurn is outcomeTurn for DirectOutcome.
func directOutcomeTurn(o DirectOutcome) int { return normTurn(o.Turn) }

// reviewInfraRetryable reports whether a review outcome is one the bounded
// in-session infra retry may act on: a failed turn on a confirmed resumable
// session whose failure the backend marked retryable infrastructure.
func reviewInfraRetryable(out Outcome) bool {
	return out.Status() == StatusFailed && out.RetryableInfra && out.RunRef != "" && out.ResumableSession
}

// directInfraRetryable is reviewInfraRetryable for a direct call, which
// additionally requires the managed worktree the retry resumes on.
func directInfraRetryable(out DirectOutcome) bool {
	return out.Status() == StatusFailed && out.RetryableInfra && out.RunRef != "" && out.ResumableSession && out.Worktree != ""
}

// Default infra retry timing bounds: the remaining-deadline floor, the cap on
// a honored retry-after, and the jitter ranges of the default backoff.
const (
	defaultInfraRetryMinDeadline = 2 * time.Minute
	infraRetryAfterCap           = 5 * time.Minute
	infraRetryAfterJitter        = 5 * time.Second
	infraRetryBackoffJitter      = 10 * time.Second
)

// defaultInfraBackoff is the default backoff before infra retry number retry
// (1-based): a rate-limited outcome honors its RetryAfter (capped) plus small
// jitter; any other retryable infrastructure failure backs off wider, growing
// with the retry index (20s on retry 1, 45s from retry 2) plus jitter.
func defaultInfraBackoff(retry int, retryAfter time.Duration) time.Duration {
	if retryAfter > 0 {
		d := retryAfter
		if d > infraRetryAfterCap {
			d = infraRetryAfterCap
		}
		return d + jitterDuration(infraRetryAfterJitter)
	}
	base := 20 * time.Second
	if retry >= 2 {
		base = 45 * time.Second
	}
	return base + jitterDuration(infraRetryBackoffJitter)
}

// infraBackoff returns the configured or default backoff for one retry.
func (r *runner) infraBackoff(retry int, retryAfter time.Duration) time.Duration {
	if r.cfg.InfraRetryBackoff != nil {
		return r.cfg.InfraRetryBackoff(retry, retryAfter)
	}
	return defaultInfraBackoff(retry, retryAfter)
}

// infraFloor returns the minimum remaining call deadline an infra retry
// requires, defaulting to defaultInfraRetryMinDeadline.
func (r *runner) infraFloor() time.Duration {
	floor := r.cfg.InfraRetryMinDeadline
	if floor <= 0 {
		floor = defaultInfraRetryMinDeadline
	}
	return floor
}

// deadlineRemaining is the attempt's remaining call deadline, negative once
// expired. CallDeadline <= 0 means no deadline is configured.
func (r *runner) deadlineRemaining(h *attemptHeader) time.Duration {
	return r.cfg.CallDeadline - time.Since(h.DispatchedAt)
}

// infraDeadlineRemaining reports whether the attempt's remaining call
// deadline still covers the configured floor, so a retry never launches
// without enough budget left to finish.
func (r *runner) infraDeadlineRemaining(h *attemptHeader) bool {
	if r.cfg.CallDeadline <= 0 {
		return true // no call deadline configured: no floor to check
	}
	return r.deadlineRemaining(h) >= r.infraFloor()
}

// infraRetryReview runs the bounded in-session infra retry loop for one
// review attempt: while the held outcome is a retryable infrastructure
// failure on a resumable session, the retry budget remains, and the call
// deadline still covers the floor, it journals the failed turn's cumulative
// spend, admits the retry turn under the same budget/stop gate as a
// corrective turn, drops the cap and model slots, sleeps the backoff
// (interruptible like any slot wait), re-acquires the slots, re-gates the
// deadline and the admission, and resumes the herder run under the keyed
// /retry<k> request ID. The retry turn's own outcome is the result — the
// failed turn's text never leaks into it — with only the spend merged
// cumulatively, so the settle line carries every turn's total. Any error
// leaves the attempt open (no settle line).
func (r *runner) infraRetryReview(h *attemptHeader, call *Call, out Outcome, slots *attemptSlots) (Outcome, error) {
	retrier, ok := r.cfg.Exec.(InfraRetrier)
	if !ok || r.cfg.MaxInfraRetries <= 0 {
		return out, nil
	}
	turn := outcomeTurn(out)
	for turn-1 < r.cfg.MaxInfraRetries && reviewInfraRetryable(out) && r.infraDeadlineRemaining(h) {
		k := turn // the failed turn's number is the next retry's index
		var err error
		h.reserved, err = r.admitCorrection("agent", call.Key, call.Path, call.Attempt, turn, out.Usage, h.reserved, "infra retry")
		if err != nil {
			// A refused retry is a workflow stop, never a call failure; the
			// attempt stays open and the failed turn's spend is durable.
			return out, err
		}
		slots.drop()
		backoff := r.infraBackoff(k, out.RetryAfter)
		if r.cfg.CallDeadline > 0 && r.deadlineRemaining(h)-backoff < r.infraFloor() {
			// The proposed backoff would leave less than the floor: never
			// sleep or retry without enough deadline left to finish.
			break
		}
		if err := r.sleepSlotWait(backoff); err != nil {
			return out, err
		}
		if err := slots.reacquire(); err != nil {
			if errors.Is(err, errRetryDeadlineFloor) {
				break
			}
			return out, err
		}
		// Re-gate after the backoff: the remaining deadline may have shrunk
		// below the floor, and a sibling may have latched a stop or spent the
		// budget while this attempt slept. The re-admission is idempotent —
		// the reservation is already held and the turn's spend durable.
		if !r.infraDeadlineRemaining(h) {
			break
		}
		h.reserved, err = r.admitCorrection("agent", call.Key, call.Path, call.Attempt, turn, out.Usage, h.reserved, "infra retry")
		if err != nil {
			return out, err
		}
		prev := out
		next, err := retrier.RetryInfra(r.ctx, *call, prev, k)
		if ctxErr := r.ctx.Err(); ctxErr != nil {
			return out, ctxErr
		}
		if err != nil {
			return out, fmt.Errorf("agent %s: infra retry %d: %w", call.Path, k, err)
		}
		if next.Status() == "" {
			return out, fmt.Errorf("agent %s: infra retry %d returned unknown status %q", call.Path, k, next.Status())
		}
		// The retry turn's own outcome is the result: the failed turn's text
		// (which may hold a valid fenced json block) never leaks into the
		// retry's report. For a confirmed pre-launch refusal (NoLaunch), zero
		// new spend occurred so prior turns' known usage and run identity
		// stand; otherwise spend merges cumulatively over all turns.
		if next.RunRef == "" {
			next.RunRef = prev.RunRef
		}
		if next.NoLaunch {
			next.Usage = prev.Usage
			next.Turn = turn
		} else {
			next.Usage = MergeUsage(prev.Usage, next.Usage)
			if next.Turn > 0 {
				turn = next.Turn
			} else {
				turn++
				next.Turn = turn
			}
		}
		out = next
	}
	return out, nil
}

// infraRetryDirect is infraRetryReview for one direct implement() attempt:
// the retry resumes the failed writer turn on the same managed worktree and
// verifies the result, and the trigger additionally requires the worktree.
func (r *runner) infraRetryDirect(h *attemptHeader, call *DirectCall, out DirectOutcome, slots *attemptSlots) (DirectOutcome, error) {
	retrier, ok := r.cfg.Exec.(DirectInfraRetrier)
	if !ok || r.cfg.MaxInfraRetries <= 0 {
		return out, nil
	}
	turn := directOutcomeTurn(out)
	for turn-1 < r.cfg.MaxInfraRetries && directInfraRetryable(out) && r.infraDeadlineRemaining(h) {
		k := turn
		var err error
		h.reserved, err = r.admitCorrection("implement", h.Key, h.Path, h.Attempt, turn, out.Usage, h.reserved, "infra retry")
		if err != nil {
			return out, err
		}
		slots.drop()
		backoff := r.infraBackoff(k, out.RetryAfter)
		if r.cfg.CallDeadline > 0 && r.deadlineRemaining(h)-backoff < r.infraFloor() {
			break
		}
		if err := r.sleepSlotWait(backoff); err != nil {
			return out, err
		}
		if err := slots.reacquire(); err != nil {
			if errors.Is(err, errRetryDeadlineFloor) {
				break
			}
			return out, err
		}
		// Re-gate after the backoff, exactly like the review loop: the
		// deadline may have shrunk below the floor, and a sibling may have
		// latched a stop or spent the budget during the sleep.
		if !r.infraDeadlineRemaining(h) {
			break
		}
		h.reserved, err = r.admitCorrection("implement", h.Key, h.Path, h.Attempt, turn, out.Usage, h.reserved, "infra retry")
		if err != nil {
			return out, err
		}
		prev := out
		next, err := retrier.RetryInfraDirect(r.ctx, *call, prev, k)
		if ctxErr := r.ctx.Err(); ctxErr != nil {
			return out, ctxErr
		}
		if err != nil {
			return out, fmt.Errorf("implement %s: infra retry %d: %w", call.Path, k, err)
		}
		if next.Status() == "" {
			return out, fmt.Errorf("implement %s: infra retry %d returned unknown status %q", call.Path, k, next.Status())
		}
		// The retry turn's own outcome is the result — its verify receipt and
		// RepairOutput diagnostics included, so a retried writer whose checks
		// failed passes its real failure output to the repair turn. For a
		// confirmed pre-launch refusal (NoLaunch), zero new spend occurred so
		// prior turns' known usage and run identity stand; otherwise spend
		// merges cumulatively over all turns.
		if next.RunRef == "" {
			next.RunRef = prev.RunRef
		}
		if next.NoLaunch {
			next.Usage = prev.Usage
			next.Turn = turn
		} else {
			next.Usage = MergeUsage(prev.Usage, next.Usage)
			if next.Turn > 0 {
				turn = next.Turn
			} else {
				turn++
				next.Turn = turn
			}
		}
		out = next
	}
	return out, nil
}
