package engine

import (
	"fmt"
	"time"
)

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
// promptly); a retry turn (forRetry) always waits on the model pool.
func (r *runner) acquireTurnSlots(h *attemptHeader, forRetry bool) (func(), error) {
	if r.cfg.Limiter != nil && (forRetry || !h.Reattached) {
		return r.acquireSlots(h)
	}
	select {
	case r.sem <- struct{}{}:
		return nil, nil
	case <-r.ctx.Done():
		return nil, r.ctx.Err()
	}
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

// infraDeadlineRemaining reports whether the attempt's remaining call
// deadline still covers the configured floor, so a retry never launches
// without enough budget left to finish.
func (r *runner) infraDeadlineRemaining(h *attemptHeader) bool {
	if r.cfg.CallDeadline <= 0 {
		return true // no call deadline configured: no floor to check
	}
	floor := r.cfg.InfraRetryMinDeadline
	if floor <= 0 {
		floor = defaultInfraRetryMinDeadline
	}
	return r.cfg.CallDeadline-time.Since(h.DispatchedAt) >= floor
}

// infraRetryReview runs the bounded in-session infra retry loop for one
// review attempt: while the held outcome is a retryable infrastructure
// failure on a resumable session, the retry budget remains, and the call
// deadline still covers the floor, it journals the failed turn's cumulative
// spend, admits the retry turn under the same budget/stop gate as a
// corrective turn, drops the cap and model slots, sleeps the backoff
// (interruptible like any slot wait), re-acquires the slots, and resumes the
// herder run under the keyed /retry<k> request ID. The retry turns' spend
// merges cumulatively into the returned outcome, so the settle line carries
// every turn's total. Any error leaves the attempt open (no settle line).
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
		if err := r.sleepSlotWait(r.infraBackoff(k, out.RetryAfter)); err != nil {
			return out, err
		}
		if err := slots.reacquire(); err != nil {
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
		out = mergeOutcome(prev, next)
		if next.Turn > 0 {
			turn = next.Turn
		} else {
			turn++
		}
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
		if err := r.sleepSlotWait(r.infraBackoff(k, out.RetryAfter)); err != nil {
			return out, err
		}
		if err := slots.reacquire(); err != nil {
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
		out = mergeDirectOutcome(prev, next)
		if next.Turn > 0 {
			turn = next.Turn
		} else {
			turn++
		}
	}
	return out, nil
}
