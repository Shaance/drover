package herder

import (
	"context"
	"fmt"
	"math"
	"strconv"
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

// waitSettled runs the read-only wait and the stop / fresh-read state machine
// until a terminal state, then reads the report. A wait is a pure observer; an
// invocation with no usable data is a Go error and never triggers a stop. A
// stop happens only for a structured blocked or unknown state or a timed-out
// wait, and the state is re-read after any stop. Every observation must name
// this attempt's turn; notFound settles unresolved only for a replayed dispatch.
func (b *Backend) waitSettled(ctx context.Context, runID string, timeout time.Duration, replayed bool, turn int) (engine.Outcome, error) {
	out, runErr := b.run(ctx, observer, mutatorBound, "--json", "wait", runID, "--repo", b.cfg.Repo, "--timeout", waitSeconds(timeout))
	if ctx.Err() != nil {
		return engine.Outcome{}, ctx.Err()
	}
	env, perr := parseEnvelope(out)
	if perr != nil {
		return engine.Outcome{}, fmt.Errorf("herder wait %s: %w", runID, firstErr(runErr, perr))
	}
	var w waitData
	if err := observerData(env, runErr, "wait", runID, &w); err != nil {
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
	switch entry.State {
	case "finished":
		return b.settledReport(ctx, runID, engine.StatusOK, entry.State, turn)
	case "stopped", "failed":
		return b.settledReport(ctx, runID, engine.StatusFailed, entry.State, turn)
	case "blocked", "unknown":
		// Stop, then re-read whatever the stop did.
	default:
		if w.TimedOut == nil || !*w.TimedOut {
			return engine.Outcome{}, fmt.Errorf("herder wait %s: state %q with no timeout; the attempt stays open", runID, entry.State)
		}
		// A timed-out wait on a live run: stop, then re-read.
	}
	if err := b.stopRun(ctx, runID); err != nil {
		return engine.Outcome{}, err
	}
	return b.freshRead(ctx, runID, turn)
}

// stopRun sends herder stop; its own failure is not fatal (the fresh read
// decides), but a cancelled context is returned.
func (b *Backend) stopRun(ctx context.Context, runID string) error {
	_, _ = b.run(ctx, mutator, mutatorBound, "--json", "stop", runID)
	if ctx.Err() != nil {
		return ctx.Err()
	}
	return nil
}

func (b *Backend) freshRead(ctx context.Context, runID string, turn int) (engine.Outcome, error) {
	out, runErr := b.run(ctx, observer, mutatorBound, "--json", "status", runID, "--repo", b.cfg.Repo)
	if ctx.Err() != nil {
		return engine.Outcome{}, ctx.Err()
	}
	env, perr := parseEnvelope(out)
	if perr != nil {
		return engine.Outcome{}, fmt.Errorf("herder status %s: %w", runID, firstErr(runErr, perr))
	}
	var st statusData
	if err := observerData(env, runErr, "status", runID, &st); err != nil {
		return engine.Outcome{}, err
	}
	if st.Outcome == "not_found" {
		return engine.Outcome{}, fmt.Errorf("herder status %s: not_found after stop", runID)
	}
	switch st.Observation.State {
	case "finished":
		return b.settledReport(ctx, runID, engine.StatusOK, "finished", turn)
	case "stopped", "failed":
		return b.settledReport(ctx, runID, engine.StatusFailed, st.Observation.State, turn)
	default:
		return engine.Outcome{}, fmt.Errorf("herder run %s is still %s after stop; the attempt stays open for the next resume", runID, st.Observation.State)
	}
}

// settledReport checks the pin, then reads the report; a finished run needs
// content, a stopped or failed run treats a missing report as empty evidence.
func (b *Backend) settledReport(ctx context.Context, runID string, status engine.Status, state string, turn int) (engine.Outcome, error) {
	if err := b.checkPin(ctx); err != nil {
		return engine.Outcome{}, err
	}
	text, has, err := b.readReport(ctx, runID, turn)
	if err != nil {
		return engine.Outcome{}, err
	}
	if status == engine.StatusOK && !has {
		return engine.Outcome{}, fmt.Errorf("herder run %s finished but returned no report content; the attempt stays open", runID)
	}
	out := engine.Outcome{Status: status, Text: text, RunRef: runID}
	if status == engine.StatusFailed {
		out.Error = fmt.Sprintf("herder run %s settled %s", runID, state)
	}
	return out, nil
}

// readReport reads the run's report text; herder reads the file of
// run.attempt, so both turn names must match — a stale observation would
// return an earlier turn's report.
func (b *Backend) readReport(ctx context.Context, runID string, turn int) (text string, has bool, err error) {
	out, runErr := b.run(ctx, observer, mutatorBound, "--json", "report", runID, "--repo", b.cfg.Repo)
	if ctx.Err() != nil {
		return "", false, ctx.Err()
	}
	env, perr := parseEnvelope(out)
	if perr != nil {
		return "", false, fmt.Errorf("herder report %s: %w", runID, firstErr(runErr, perr))
	}
	var r reportData
	if err := observerData(env, runErr, "report", runID, &r); err != nil {
		return "", false, err
	}
	if r.Outcome == "not_found" {
		return "", false, fmt.Errorf("herder report %s: not_found", runID)
	}
	if r.ObservedAttempt != turn || r.Run.Attempt != turn {
		return "", false, fmt.Errorf("herder report %s observed turn %d (run attempt %d), want this attempt's turn %d; the attempt stays open", runID, r.ObservedAttempt, r.Run.Attempt, turn)
	}
	if r.Report != nil && r.Report.Content != nil {
		return *r.Report.Content, true, nil
	}
	return "", false, nil
}
