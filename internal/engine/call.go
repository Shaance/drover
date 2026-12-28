package engine

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"time"

	"github.com/santhosh-tekuri/jsonschema/v6"
)

// answer answers one agent() invocation: from the journal when the key has
// settled lines, otherwise by dispatching to the Executor. It returns the
// value as JSON, whether the script should see None, and a workflow error.
func (r *runner) answer(call Call) (json.RawMessage, bool, error) {
	return r.answerCall(call, []Status{StatusOK, StatusSchemaNull}, func(s *settleLine) error {
		if err := r.writeArtifact(call, s.Report); err != nil {
			return r.fail(err)
		}
		r.markResolved(call.Path)
		return nil
	}, r.dispatch)
}

// answerCall is the replay, stop-gate and re-attach controller shared by
// review (agent) and direct (implement) calls. results lists the settled
// statuses that return the stored value; onResult runs for one before the
// value returns (the review artifact publish, the direct path reservation)
// and marks the path resolved. dispatch runs a fresh or re-attached attempt.
func (r *runner) answerCall(call Call, results []Status, onResult func(*settleLine) error, dispatch func(Call) (json.RawMessage, bool, error)) (json.RawMessage, bool, error) {
	ks, ok := r.j.idx.lookup(call.Key)
	terminal := ok && ks.settled()
	if r.isStopped() {
		if terminal {
			r.stoppedHit(call.Path, ks.sett.Status)
		}
		return nil, false, stoppedError{"workflow already stopping"}
	}
	if terminal {
		s := ks.sett
		switch {
		case slices.Contains(results, s.Status):
			if err := onResult(s); err != nil {
				return nil, false, err
			}
			return s.Value, s.Status == StatusSchemaNull, nil
		case s.Status == StatusFailed:
			call.Attempt = s.Attempt + 1 // a resume retries a failed call
			return dispatch(call)
		case s.Status == StatusUnresolved:
			r.addUnresolved(call.Path)
			return nil, false, unresolvedError{call.Path}
		}
	}
	if ok {
		// Dispatch without settle: the run crashed mid-call. Re-attach to the
		// same attempt and its journaled label, so a replayed dispatch sends
		// the same --name; the gate writes no second dispatch line. The label
		// is not part of the call key, so the script may name it differently
		// on resume.
		call.Attempt = ks.disp.Attempt
		call.Options.Label = ks.disp.Label
		call.Reattached = true
		return dispatch(call)
	}
	call.Attempt = 1
	return dispatch(call)
}

// dispatch runs one review attempt under the concurrency cap: the schema
// compiles before any journal write, then the shared attempt guard runs the
// executor and finish persists the settled outcome.
func (r *runner) dispatch(call Call) (json.RawMessage, bool, error) {
	var sch *jsonschema.Schema
	if call.Options.Schema != nil {
		var err error
		sch, err = r.vals.compile(call.Options.Schema)
		if err != nil {
			return nil, false, r.fail(fmt.Errorf("agent %s: schema does not compile: %s", call.Path, oneLine(err.Error())))
		}
	}
	return r.runAttempt(call, "agent", r.cfg.Exec.Run, reviewSettleable, func(call Call, out Outcome) (json.RawMessage, bool, error) {
		return r.finish(call, out, sch)
	})
}

// runAttempt executes one attempt under the concurrency cap, shared by review
// and direct calls: the startAttempt prologue, the executor run, and the
// cancel, error and status gates. An attempt whose outcome is unknown (a
// cancelled context, an executor error or a status the call kind does not
// settle from) stays open (no settle line) and stops the workflow. what names
// the call kind in errors, run is Executor.Run or DirectExecutor.RunDirect,
// accepts gates the outcome status, and finish persists the settled outcome.
func (r *runner) runAttempt(call Call, what string, run func(context.Context, Call) (Outcome, error), accepts func(Status) bool, finish func(Call, Outcome) (json.RawMessage, bool, error)) (json.RawMessage, bool, error) {
	call, release, err := r.startAttempt(call)
	if err != nil {
		return nil, false, err
	}
	defer release()
	out, err := run(r.ctx, call)
	if ctxErr := r.ctx.Err(); ctxErr != nil {
		// Cancelled whatever the executor returned: the attempt's outcome is
		// unknown, so it stays open rather than settling.
		return nil, false, r.fail(ctxErr)
	}
	if err != nil {
		return nil, false, r.fail(fmt.Errorf("%s %s: executor: %w", what, call.Path, err))
	}
	if !accepts(out.Status) {
		return nil, false, r.fail(fmt.Errorf("%s %s: executor returned unknown status %q", what, call.Path, out.Status))
	}
	return finish(call, out)
}

// startAttempt is the dispatch prologue shared by review and direct calls:
// the queued telemetry, the cap slot, the journaled dispatch line through
// the gate, and the launched hook. The returned Call carries DispatchedAt
// and OnLaunched; the caller must invoke release when the attempt ends.
func (r *runner) startAttempt(call Call) (Call, func(), error) {
	// Telemetry: the call is queued until it holds a cap slot, so a viewer
	// sees it now, before any journal line exists. Best-effort only.
	r.telemetry.emit(ProgressEvent{Type: "queued", Time: now(), Key: call.Key, Path: call.Path,
		Label: call.Options.Label, Phase: call.Options.Phase, Route: routeRef(call.Route)})
	select {
	case r.sem <- struct{}{}:
	case <-r.ctx.Done():
		return call, nil, r.fail(r.ctx.Err())
	}
	release := func() { <-r.sem }
	t := time.Now().UTC().Round(0)
	d := &dispatchLine{
		Type: "dispatch", Time: t.Format(time.RFC3339Nano), Key: call.Key, Path: call.Path,
		Attempt: call.Attempt, Route: routeOf(call.Route), Label: call.Options.Label, Phase: call.Options.Phase,
		Kind: call.Kind,
	}
	dispatchedAt, err := r.gate(d, t)
	if err != nil {
		release()
		return call, nil, r.fail(err)
	}
	call.DispatchedAt = dispatchedAt
	// The executor reports the live backend run ID through this hook while
	// the call is in flight (internal/herder wires the call in a follow-up).
	call.OnLaunched = func(runRef string) {
		r.telemetry.emit(ProgressEvent{Type: "launched", Time: now(), Key: call.Key, Attempt: call.Attempt, RunRef: runRef})
	}
	return call, release, nil
}

// validated runs the schema check and the one correction. It returns the
// final outcome and the value JSON; a non-nil error means the attempt stays
// open (no settle line) and the workflow stops.
func (r *runner) validated(call Call, out Outcome, sch *jsonschema.Schema) (Outcome, json.RawMessage, error) {
	if out.Status != StatusOK {
		return out, nil, nil
	}
	if sch == nil {
		v, _ := json.Marshal(out.Text) // no schema: the report text is the value
		return out, v, nil
	}
	v, problem := checkReport(sch, out.Text)
	if problem == "" {
		return out, v, nil
	}
	if ctxErr := r.ctx.Err(); ctxErr != nil {
		return out, nil, ctxErr
	}
	// Telemetry: the attempt enters its corrective turn, so a viewer shows
	// it as correcting until the settle line lands.
	r.telemetry.emit(ProgressEvent{Type: "correcting", Time: now(), Key: call.Key, Attempt: call.Attempt, RunRef: out.RunRef})
	call.OnLaunched = func(runRef string) {
		r.telemetry.emit(ProgressEvent{Type: "launched", Time: now(), Key: call.Key, Attempt: call.Attempt, RunRef: runRef})
	}
	corr, err := r.cfg.Exec.Correct(r.ctx, call, out, problem)
	if ctxErr := r.ctx.Err(); ctxErr != nil {
		return out, nil, ctxErr
	}
	if err != nil {
		return out, nil, fmt.Errorf("agent %s: correction: %w", call.Path, err)
	}
	if !reviewSettleable(corr.Status) {
		return out, nil, fmt.Errorf("agent %s: correction returned unknown status %q", call.Path, corr.Status)
	}
	out = mergeOutcome(out, corr)
	if out.Status != StatusOK {
		return out, nil, nil
	}
	// The corrective reply is validated on its own, not on the merged report:
	// two incomplete turns must not combine into a valid answer.
	if v, problem = checkReport(sch, corr.Text); problem != "" {
		out.Status = StatusSchemaNull
		out.Error = problem
		return out, nil, nil
	}
	return out, v, nil
}

// checkReport validates the report's last fenced json block and checks the
// value the way the script will read it (Starlark json.decode), so a value
// the script cannot decode never settles ok.
func checkReport(sch *jsonschema.Schema, text string) (json.RawMessage, string) {
	v, problem := validateReport(sch, text)
	if problem == "" {
		if err := scriptDecode(v); err != nil {
			problem = "value is not readable by the script: " + oneLine(err.Error())
		}
	}
	return v, problem
}

// finish persists a settled review outcome: the schema validation and one
// correction, then the shared settle pipeline with the artifact publish as
// its post-settle hook.
func (r *runner) finish(call Call, out Outcome, sch *jsonschema.Schema) (json.RawMessage, bool, error) {
	out, value, err := r.validated(call, out, sch)
	if err != nil {
		return nil, false, r.fail(err)
	}
	none := out.Status == StatusSchemaNull || out.Status == StatusFailed
	if _, err := r.persistSettle(call, out, func(s *settleLine) error {
		s.Value = value
		return nil
	}, func(report string) error {
		// Only a result (ok or schema_null) is published as an artifact; a
		// failed or unresolved call's partial text stays under reports/.
		// Resolution tracking: fresh settlements via the journal's latest map,
		// replay hits in answerCall.
		if out.Status == StatusOK || out.Status == StatusSchemaNull {
			return r.writeArtifact(call, report)
		}
		return nil
	}); err != nil {
		return nil, false, err
	}
	return value, none, nil
}

// persistSettle is the crash-safe settle pipeline shared by review and
// direct calls. An unresolved outcome is registered before any write, so no
// sibling dispatch starts while a write blocks. The report is written before
// the settle line that references it: a write failure leaves a non-unresolved
// attempt open (no settle line), while an unresolved outcome still settles,
// because rule 4 never re-dispatches it and the next Run must report it.
// line fills the settle line's value (and the direct worktree and verify
// fields); post runs after the settle line lands (the review artifact
// publish). Cancellation is checked last before the append, and a settle
// already written is never reversed. It returns the settle line's value.
func (r *runner) persistSettle(call Call, out Outcome, line func(*settleLine) error, post func(report string) error) (json.RawMessage, error) {
	if out.Status == StatusUnresolved {
		r.addUnresolved(call.Path)
	}
	report := ""
	var writeErr error
	if out.Text != "" {
		rel, err := r.writeReport(call, out.Text)
		if err != nil {
			writeErr = fmt.Errorf("writing report for %s: %w", call.Path, err)
			if out.Status != StatusUnresolved {
				return nil, r.fail(writeErr)
			}
		} else {
			report = rel
		}
	}
	s := &settleLine{
		Type: "settle", Time: now(), Key: call.Key, Path: call.Path, Attempt: call.Attempt,
		Status: out.Status, RunRef: out.RunRef, Report: report, Error: out.Error,
	}
	if err := line(s); err != nil {
		return nil, r.fail(err)
	}
	// Last decision before the settle line: a cancellation observed here
	// leaves the attempt open; a settle already written is never reversed.
	if ctxErr := r.ctx.Err(); ctxErr != nil {
		return nil, r.fail(ctxErr)
	}
	if err := r.j.appendSettle(s); err != nil {
		return nil, r.fail(fmt.Errorf("journaling settle for %s: %w", call.Path, err))
	}
	if post != nil {
		if err := post(report); err != nil {
			return nil, r.fail(err)
		}
	}
	if writeErr != nil {
		return nil, r.fail(writeErr)
	}
	if out.Status == StatusUnresolved {
		return nil, unresolvedError{call.Path}
	}
	return s.Value, nil
}

// mergeOutcome applies a corrective turn's outcome over the previous one:
// the reply is appended to the first turn's report (a blank line between),
// and text and run ref stay the first turn's when the correction left them
// empty.
func mergeOutcome(prev, corr Outcome) Outcome {
	if corr.Text != "" {
		if prev.Text == "" {
			prev.Text = corr.Text
		} else {
			prev.Text = prev.Text + "\n\n" + corr.Text
		}
	}
	if corr.RunRef != "" {
		prev.RunRef = corr.RunRef
	}
	prev.Status = corr.Status
	if corr.Error != "" {
		prev.Error = corr.Error
	}
	return prev
}
