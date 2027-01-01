package herder

import (
	"context"
	"fmt"
	"math"
	"strconv"
	"strings"
	"time"

	"github.com/Shaance/drover/internal/engine"
)

// callDeadline is the deadline that bounds one call: the call's own per-call
// deadline when the script set one, else the run default from Config.Deadline.
func (b *Backend) callDeadline(callDeadline time.Duration) time.Duration {
	if callDeadline > 0 {
		return callDeadline
	}
	return b.cfg.Deadline
}

// remaining is the call's remaining deadline counted from the journaled
// dispatch time: the call's own per-call deadline when the script set one,
// else the run default from Config.Deadline. A zero dispatchedAt (no journaled
// dispatch time) yields the full deadline rather than subtracting the whole
// wall clock.
func (b *Backend) remaining(callDeadline time.Duration, dispatchedAt time.Time) time.Duration {
	d := b.callDeadline(callDeadline)
	if dispatchedAt.IsZero() {
		return d
	}
	rem := d - time.Since(dispatchedAt)
	if rem < 0 {
		rem = 0
	}
	return rem
}

// waitSeconds rounds up with a floor of 1: herder rejects --timeout 0 with --repo.
func waitSeconds(d time.Duration) string {
	s := int(math.Ceil(d.Seconds()))
	if s < 1 {
		s = 1
	}
	return strconv.Itoa(s)
}

// observe runs one read-only herder op against runID, always scoped to the
// configured repo with --repo, and decodes its reply into v. Real herder
// 0.14.0 only includes attempt and timed_out in a scoped wait and only
// answers the structured not_found on a scoped missing run, so an unscoped
// observation can never settle (rule 4 wedges on resume). A cancelled
// context, an unreadable envelope or no usable data is a Go error and never
// triggers a stop.
func (b *Backend) observe(ctx context.Context, o op, runID string, v any, extra ...string) error {
	args := append([]string{runID, "--repo", b.cfg.Repo}, extra...)
	out, runErr := b.run(ctx, mutatorBound, o, args...)
	if ctx.Err() != nil {
		return ctx.Err()
	}
	env, perr := parseEnvelope(out)
	if perr != nil {
		return fmt.Errorf("herder %s %s: %w", o.name, runID, firstErr(runErr, perr))
	}
	return observerData(env, runErr, o.name, runID, v)
}

// infraSignal is the structured infrastructure-failure signal one wait or
// status reply carries into settledReport: Herder's additive failure object
// when present, plus the legacy structured 429 flag and retry-after.
type infraSignal struct {
	failure    *FailureDetail
	limited    bool
	retryAfter time.Duration
}

// signalOf folds a reply's failure object, rate-limit flag and retry-after
// seconds into the signal settledReport consumes.
func signalOf(failure *FailureDetail, limited bool, retryAfterSecs int) infraSignal {
	sig := infraSignal{failure: failure, limited: limited}
	if limited && retryAfterSecs > 0 {
		sig.retryAfter = time.Duration(retryAfterSecs) * time.Second
	}
	return sig
}

// effectiveFailure returns the signal's failure detail, synthesizing a
// retryable rate_limited one from the legacy 429 flag when the reply carried
// no failure object (older Herder versions).
func (s infraSignal) effectiveFailure() *FailureDetail {
	if s.failure != nil {
		return s.failure
	}
	if s.limited {
		return synthesizedRateLimit(int(s.retryAfter / time.Second))
	}
	return nil
}

// rateLimited reports whether the signal names an HTTP 429, from the failure
// object or the legacy flag, so the slot pool cools the model down either
// way.
func (s infraSignal) rateLimited() bool {
	if s.limited {
		return true
	}
	f := s.failure
	return f != nil && (f.Class == "rate_limited" || f.HTTPStatus == 429)
}

// waitSettledRoute runs the read-only wait and the stop / fresh-read state
// machine until a terminal state, then reads the report. A stop happens only
// for a structured blocked or unknown state or a timed-out wait, and the
// state is re-read after any stop. Every observation must name this attempt's
// turn; notFound settles unresolved only for a replayed dispatch.
// allowEmptyReport decides how a finished run with no usable report settles
// (see settledReport). sumUsage sums the authoritative per-turn usage over
// turns 1..=turn instead of reading only this turn's, for a re-attached
// attempt recovering a turn this invocation did not witness. alias and route
// are passed through only so a rate-limited settlement can record its
// cooldown against the right model.
func (b *Backend) waitSettledRoute(ctx context.Context, runID string, timeout time.Duration, replayed bool, turn int, allowEmptyReport bool, alias string, route engine.Route, sumUsage bool) (engine.Outcome, error) {
	var w waitData
	if err := b.observe(ctx, opWait, runID, &w, "--timeout", waitSeconds(timeout)); err != nil {
		return engine.Outcome{}, err
	}
	if w.Outcome == "not_found" {
		if replayed {
			// The receipt exists but the run was never published: rule 4.
			return engine.Unresolved("", runID), nil
		}
		return engine.Outcome{}, fmt.Errorf("herder wait %s: not_found after a fresh dispatch", runID)
	}
	if len(w.Runs) == 0 {
		return engine.Outcome{}, fmt.Errorf("herder wait %s: no run in the reply; the attempt stays open", runID)
	}
	entry := w.Runs[0]
	if entry.Attempt != turn {
		return engine.Outcome{}, fmt.Errorf("herder wait %s observed turn %d, want this attempt's turn %d; the attempt stays open", runID, entry.Attempt, turn)
	}
	limited, after := w.rateLimited()
	sig := signalOf(entry.Failure, limited, after)
	switch entry.State {
	case "finished", "stopped", "failed":
		return b.settledReport(ctx, runID, entry.State, turn, allowEmptyReport, alias, route, sig, sumUsage)
	case "blocked", "unknown":
		// Stop, then re-read whatever the stop did.
	default:
		if !w.TimedOut {
			return engine.Outcome{}, fmt.Errorf("herder wait %s: state %q with no timeout; the attempt stays open", runID, entry.State)
		}
	}
	// blocked, unknown or timed out: stop, then re-read whatever the stop did.
	if err := b.stopRun(ctx, runID); err != nil {
		return engine.Outcome{}, err
	}
	return b.freshRead(ctx, runID, turn, allowEmptyReport, alias, route, sumUsage)
}

// stopRun sends herder stop; its own failure is not fatal (the fresh read
// decides), but a cancelled context is returned.
func (b *Backend) stopRun(ctx context.Context, runID string) error {
	_, _ = b.run(ctx, mutatorBound, opStop, runID)
	if ctx.Err() != nil {
		return ctx.Err()
	}
	return nil
}

func (b *Backend) freshRead(ctx context.Context, runID string, turn int, allowEmptyReport bool, alias string, route engine.Route, sumUsage bool) (engine.Outcome, error) {
	var st statusData
	if err := b.observe(ctx, opStatus, runID, &st); err != nil {
		return engine.Outcome{}, err
	}
	if st.Outcome == "not_found" {
		return engine.Outcome{}, fmt.Errorf("herder status %s: not_found after stop", runID)
	}
	limited, after := st.rateLimited()
	sig := signalOf(st.Observation.Failure, limited, after)
	switch st.Observation.State {
	case "finished", "stopped", "failed":
		return b.settledReport(ctx, runID, st.Observation.State, turn, allowEmptyReport, alias, route, sig, sumUsage)
	}
	return engine.Outcome{}, fmt.Errorf("herder run %s is still %s after stop; the attempt stays open for the next resume", runID, st.Observation.State)
}

// settledReport checks the pin, then reads the report and builds the settled
// outcome from the herder run state. A finished run whose report is missing,
// empty or whitespace-only never leaves the attempt open: a schema call
// settles ok with the text as is ("" when the report is missing), so the
// engine's schema check sends its one correction and then settles
// schema_null; a schema-free review call settles failed with an error naming
// the run; a direct call settles ok either way and proceeds to verify,
// because a direct writer's deliverable is its worktree diff, not a report.
// A stopped or failed run keeps its handling: a missing report is empty
// evidence.
//
// The error text leads with the actionable cause FIRST, so the compact
// view's truncated error column shows the real failure instead of
// "herder run <id>...": with a failure object carrying an HTTP status,
// "<class> (HTTP <status>): <summary> (herder run <id>)"; without one,
// "<class>: <summary> (herder run <id>)"; with no failure object at all, the
// legacy "herder run <id> settled <state>" (prefixing "rate_limited
// (HTTP 429): " on the legacy 429 signal). The outcome carries the
// structured retry hints — RetryableInfra, RetryAfter, ResumableSession and
// Turn — for the engine's bounded in-session infra retry; they never reach
// the journal. A rate-limited settlement (failure object or legacy flag)
// invokes Config.OnRateLimit so the slot pool can cool the model down.
func (b *Backend) settledReport(ctx context.Context, runID, state string, turn int, allowEmptyReport bool, alias string, route engine.Route, sig infraSignal, sumUsage bool) (engine.Outcome, error) {
	if err := b.checkPin(ctx); err != nil {
		return engine.Outcome{}, fmt.Errorf("checkout pin: %w", err)
	}
	text, has, usage, resumable, err := b.readReport(ctx, runID, turn, sumUsage)
	if err != nil {
		return engine.Outcome{}, err
	}
	switch state {
	case "finished":
		if !has && !allowEmptyReport {
			out := engine.Failed("", runID, fmt.Sprintf("herder run %s finished with an empty report", runID)).WithUsage(usage)
			out.Turn = turn
			return out, nil
		}
		out := engine.OK(text, runID).WithUsage(usage)
		out.Turn = turn
		return out, nil
	case "stopped", "failed":
		errText := fmt.Sprintf("herder run %s settled %s", runID, state)
		if f := sig.failure; f != nil {
			errText = causeFirstError(f, runID)
		} else if sig.limited {
			errText = "rate_limited (HTTP 429): " + errText
		}
		// One retry-after duration serves both the cooldown callback and the
		// outcome's hint: the legacy structured flag first, then the failure
		// object's own retry_after_seconds, so the two never disagree.
		after := sig.retryAfter
		if after <= 0 {
			if f := sig.effectiveFailure(); f != nil && f.RetryAfterSeconds > 0 {
				after = time.Duration(f.RetryAfterSeconds) * time.Second
			}
		}
		if sig.rateLimited() && b.cfg.OnRateLimit != nil {
			b.cfg.OnRateLimit(alias, route, after)
		}
		out := engine.Failed(text, runID, errText).WithUsage(usage)
		out.Turn = turn
		// ResumableSession rests on the report run's own launch evidence — a
		// launched run with a native session/thread identity — never on the
		// run ref alone, which a failed launch also carries. It stays
		// independent of the failure cause and the cooldown above.
		out.ResumableSession = resumable
		if f := sig.effectiveFailure(); f != nil {
			out.RetryableInfra = f.Retryable
		}
		if after > 0 {
			out.RetryAfter = after
		}
		return out, nil
	}
	return engine.Outcome{}, fmt.Errorf("herder run %s settled in state %q; the attempt stays open", runID, state)
}

// causeFirstError renders a settled failed run's error text lead with the
// actionable cause: "<class> (HTTP <status>): <summary> (herder run <id>)"
// when the failure carries an HTTP status, "<class>: <summary> (herder run
// <id>)" without one, dropping the summary segment when it is empty.
func causeFirstError(f *FailureDetail, runID string) string {
	var sb strings.Builder
	sb.WriteString(f.Class)
	if f.HTTPStatus != 0 {
		fmt.Fprintf(&sb, " (HTTP %d)", f.HTTPStatus)
	}
	if f.Summary != "" {
		sb.WriteString(": ")
		sb.WriteString(f.Summary)
	}
	fmt.Fprintf(&sb, " (herder run %s)", runID)
	return sb.String()
}

// readReport reads the run's report text; herder reads the file of
// run.attempt, so both turn names must match — a stale observation would
// return an earlier turn's report. has reports usable content: false when the
// report is missing or its content is empty or whitespace-only, the exact
// text still returned either way. usage is the turn's reported spend from the
// reply's attempt_usage (Herder PR B), nil on Herder 0.14.0; with sumUsage it
// is the authoritative sum over turns 1..=turn instead, for a re-attached
// attempt recovering a turn this invocation did not witness. resumable reports
// whether the report run's launch confirms a launched native session/thread
// an in-session resume can continue.
func (b *Backend) readReport(ctx context.Context, runID string, turn int, sumUsage bool) (text string, has bool, usage *engine.Usage, resumable bool, err error) {
	var r reportData
	if err := b.observe(ctx, opReport, runID, &r); err != nil {
		return "", false, nil, false, err
	}
	if r.Outcome == "not_found" {
		return "", false, nil, false, fmt.Errorf("herder report %s: not_found", runID)
	}
	if r.ObservedAttempt != turn || r.Run.Attempt != turn {
		return "", false, nil, false, fmt.Errorf("herder report %s observed turn %d (run attempt %d), want this attempt's turn %d; the attempt stays open", runID, r.ObservedAttempt, r.Run.Attempt, turn)
	}
	usage = usageForTurn(r.Run.AttemptUsage, turn)
	if sumUsage {
		usage = sumAttemptUsage(r.Run.AttemptUsage, turn)
	}
	return r.Report.Content, strings.TrimSpace(r.Report.Content) != "", usage, r.Run.Launch.resumableSession(), nil
}
