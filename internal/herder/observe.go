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

// remaining is the call's deadline counted from the journaled dispatch time.
func (b *Backend) remaining(call engine.Call) time.Duration {
	rem := b.cfg.Deadline - time.Since(call.DispatchedAt)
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

// settleStatus maps a herder run state to the engine status it settles; false means it settles nothing.
func settleStatus(state string) (engine.Status, bool) {
	switch state {
	case "finished":
		return engine.StatusOK, true
	case "stopped", "failed":
		return engine.StatusFailed, true
	}
	return "", false
}

// waitSettled runs the read-only wait and the stop / fresh-read state machine
// until a terminal state, then reads the report. A stop happens only for a
// structured blocked or unknown state or a timed-out wait, and the state is
// re-read after any stop. Every observation must name this attempt's turn;
// notFound settles unresolved only for a replayed dispatch. allowEmptyReport
// decides how a finished run with no usable report settles (see settledReport).
func (b *Backend) waitSettled(ctx context.Context, runID string, timeout time.Duration, replayed bool, turn int, allowEmptyReport bool) (engine.Outcome, error) {
	var w waitData
	if err := b.observe(ctx, opWait, runID, &w, "--timeout", waitSeconds(timeout)); err != nil {
		return engine.Outcome{}, err
	}
	if w.Outcome == "not_found" {
		if replayed {
			// The receipt exists but the run was never published: rule 4.
			return engine.Outcome{Status: engine.StatusUnresolved, RunRef: runID}, nil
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
	if status, ok := settleStatus(entry.State); ok {
		return b.settledReport(ctx, runID, status, entry.State, turn, allowEmptyReport)
	}
	if entry.State != "blocked" && entry.State != "unknown" && !w.TimedOut {
		return engine.Outcome{}, fmt.Errorf("herder wait %s: state %q with no timeout; the attempt stays open", runID, entry.State)
	}
	// blocked, unknown or timed out: stop, then re-read whatever the stop did.
	if err := b.stopRun(ctx, runID); err != nil {
		return engine.Outcome{}, err
	}
	return b.freshRead(ctx, runID, turn, allowEmptyReport)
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

func (b *Backend) freshRead(ctx context.Context, runID string, turn int, allowEmptyReport bool) (engine.Outcome, error) {
	var st statusData
	if err := b.observe(ctx, opStatus, runID, &st); err != nil {
		return engine.Outcome{}, err
	}
	if st.Outcome == "not_found" {
		return engine.Outcome{}, fmt.Errorf("herder status %s: not_found after stop", runID)
	}
	if status, ok := settleStatus(st.Observation.State); ok {
		return b.settledReport(ctx, runID, status, st.Observation.State, turn, allowEmptyReport)
	}
	return engine.Outcome{}, fmt.Errorf("herder run %s is still %s after stop; the attempt stays open for the next resume", runID, st.Observation.State)
}

// settledReport checks the pin, then reads the report. A finished run whose
// report is missing, empty or whitespace-only never leaves the attempt open:
// a schema call settles ok with the text as is ("" when the report is
// missing), so the engine's schema check sends its one correction and then
// settles schema_null; a schema-free review call settles failed with an error
// naming the run; a direct call settles ok either way and proceeds to verify,
// because a direct writer's deliverable is its worktree diff, not a report.
// A stopped or failed run keeps its handling: a missing report is empty
// evidence.
func (b *Backend) settledReport(ctx context.Context, runID string, status engine.Status, state string, turn int, allowEmptyReport bool) (engine.Outcome, error) {
	if err := b.checkPin(ctx); err != nil {
		return engine.Outcome{}, fmt.Errorf("checkout pin: %w", err)
	}
	text, has, err := b.readReport(ctx, runID, turn)
	if err != nil {
		return engine.Outcome{}, err
	}
	if status == engine.StatusOK && !has && !allowEmptyReport {
		return engine.Outcome{Status: engine.StatusFailed, RunRef: runID,
			Error: fmt.Sprintf("herder run %s finished with an empty report", runID)}, nil
	}
	out := engine.Outcome{Status: status, Text: text, RunRef: runID}
	if status == engine.StatusFailed {
		out.Error = fmt.Sprintf("herder run %s settled %s", runID, state)
	}
	return out, nil
}

// readReport reads the run's report text; herder reads the file of
// run.attempt, so both turn names must match — a stale observation would
// return an earlier turn's report. has reports usable content: false when the
// report is missing or its content is empty or whitespace-only, the exact
// text still returned either way.
func (b *Backend) readReport(ctx context.Context, runID string, turn int) (text string, has bool, err error) {
	var r reportData
	if err := b.observe(ctx, opReport, runID, &r); err != nil {
		return "", false, err
	}
	if r.Outcome == "not_found" {
		return "", false, fmt.Errorf("herder report %s: not_found", runID)
	}
	if r.ObservedAttempt != turn || r.Run.Attempt != turn {
		return "", false, fmt.Errorf("herder report %s observed turn %d (run attempt %d), want this attempt's turn %d; the attempt stays open", runID, r.ObservedAttempt, r.Run.Attempt, turn)
	}
	return r.Report.Content, strings.TrimSpace(r.Report.Content) != "", nil
}
