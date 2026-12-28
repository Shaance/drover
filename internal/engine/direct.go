package engine

import (
	"encoding/json"
	"fmt"
)

// receipt is the uniform Starlark-visible result of an implement() call. It
// is stored as the settle line's value, so a terminal replay returns the
// exact same dict with zero executor calls.
type receipt struct {
	Status       Status        `json:"status"`
	RunID        string        `json:"run_id"`
	Worktree     string        `json:"worktree"`
	BaseSHA      string        `json:"base_sha"`
	ScopeOK      bool          `json:"scope_ok"`
	Checks       []CheckResult `json:"checks"`
	ChangedFiles []string      `json:"changed_files"`
	ReportPath   string        `json:"report_path"`
	Error        string        `json:"error"`
}

// receiptOf builds the receipt for one settled direct outcome. Checks and
// changed_files stay empty (never null) when no verification ran, so the
// script always reads lists.
func receiptOf(call Call, out Outcome, report string) receipt {
	r := receipt{
		Status: out.Status, RunID: out.RunRef, Worktree: out.Worktree,
		BaseSHA: call.Direct.BaseSHA, ReportPath: report, Error: out.Error,
		Checks: []CheckResult{}, ChangedFiles: []string{},
	}
	if out.Verify != nil {
		r.ScopeOK = out.Verify.ScopeOK
		if out.Verify.Checks != nil {
			r.Checks = out.Verify.Checks
		}
		if out.Verify.ChangedFiles != nil {
			r.ChangedFiles = out.Verify.ChangedFiles
		}
	}
	return r
}

// answerDirect answers one implement() invocation: from the journal when the
// key has settled lines, otherwise by dispatching to the DirectExecutor.
// ok and verify_failed are terminal: a replay returns the stored receipt
// with zero executor calls. failed returns its receipt in the current run
// and is retried at attempt+1 on the next run. unresolved aborts the
// workflow via unresolvedError (rule 4, never returns to Starlark).
func (r *runner) answerDirect(call Call, scope *pathScope) (json.RawMessage, error) {
	ks, ok := r.j.idx.lookup(call.Key)
	terminal := ok && ks.settled()
	if r.isStopped() {
		if terminal {
			r.stoppedHit(call.Path, ks.sett.Status)
		}
		return nil, stoppedError{"workflow already stopping"}
	}
	if terminal {
		s := ks.sett
		switch s.Status {
		case StatusOK, StatusVerifyFailed:
			r.markResolved(call.Path)
			// A terminal replay still holds its paths: inside a parallel()
			// frame a replayed sibling must keep blocking an overlapping new
			// sibling, so a resume validates the frame exactly like the first
			// invocation did.
			if err := scope.reserve(call.Key, call.Direct.Paths, call.Direct.AllowOverlap); err != nil {
				return nil, r.fail(fmt.Errorf("implement %s: %w", call.Path, err))
			}
			return s.Value, nil
		case StatusFailed:
			call.Attempt = s.Attempt + 1 // a resume retries a failed call
			return r.dispatchDirect(call, scope)
		case StatusUnresolved:
			r.addUnresolved(call.Path)
			return nil, unresolvedError{call.Path}
		}
	}
	if ok {
		// Dispatch without settle: the run crashed mid-call. Re-attach to
		// the same attempt and its journaled label; the gate writes no
		// second dispatch line.
		call.Attempt = ks.disp.Attempt
		call.Options.Label = ks.disp.Label
		call.Reattached = true
		return r.dispatchDirect(call, scope)
	}
	call.Attempt = 1
	return r.dispatchDirect(call, scope)
}

// dispatchDirect runs one direct attempt under the concurrency cap. The
// executor must implement DirectExecutor (checked before any journal write),
// the clean-tracked check runs once per invocation before the first direct
// launch, and the parallel()-frame path reservation is taken before the
// launch so an overlapping sibling is refused upfront.
func (r *runner) dispatchDirect(call Call, scope *pathScope) (json.RawMessage, error) {
	de, ok := r.cfg.Exec.(DirectExecutor)
	if !ok {
		return nil, r.fail(fmt.Errorf("implement %s: executor %T does not support direct calls (no RunDirect)", call.Path, r.cfg.Exec))
	}
	if r.cfg.CleanTracks != nil {
		r.cleanOnce.Do(func() { r.cleanErr = r.cfg.CleanTracks(r.ctx) })
		if r.cleanErr != nil {
			return nil, r.fail(fmt.Errorf("implement %s: %w", call.Path, r.cleanErr))
		}
	}
	if err := scope.reserve(call.Key, call.Direct.Paths, call.Direct.AllowOverlap); err != nil {
		return nil, r.fail(fmt.Errorf("implement %s: %w", call.Path, err))
	}
	call, release, err := r.startAttempt(call)
	if err != nil {
		return nil, err
	}
	defer release()
	out, err := de.RunDirect(r.ctx, call)
	if ctxErr := r.ctx.Err(); ctxErr != nil {
		// Cancelled whatever the executor returned: the attempt stays open.
		return nil, r.fail(ctxErr)
	}
	if err != nil {
		return nil, r.fail(fmt.Errorf("implement %s: executor: %w", call.Path, err))
	}
	if !settleable(out.Status) {
		return nil, r.fail(fmt.Errorf("implement %s: executor returned unknown status %q", call.Path, out.Status))
	}
	return r.finishDirect(call, out)
}

// finishDirect persists a settled direct outcome: report file, settle line
// carrying the worktree and verify receipt, and the uniform receipt dict as
// the settle value. An unresolved outcome is registered before any write and
// still settles when its report cannot be persisted (rule 4). Direct calls
// never run the schema check or a correction.
func (r *runner) finishDirect(call Call, out Outcome) (json.RawMessage, error) {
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
	value, err := json.Marshal(receiptOf(call, out, report))
	if err != nil {
		return nil, r.fail(fmt.Errorf("implement %s: receipt: %w", call.Path, err))
	}
	s := &settleLine{
		Type: "settle", Time: now(), Key: call.Key, Path: call.Path, Attempt: call.Attempt,
		Status: out.Status, RunRef: out.RunRef, Value: value, Report: report, Error: out.Error,
		Worktree: out.Worktree, Verify: out.Verify,
	}
	// Last decision before the settle line: a cancellation observed here
	// leaves the attempt open; a settle already written is never reversed.
	if ctxErr := r.ctx.Err(); ctxErr != nil {
		return nil, r.fail(ctxErr)
	}
	if err := r.j.appendSettle(s); err != nil {
		return nil, r.fail(fmt.Errorf("journaling settle for %s: %w", call.Path, err))
	}
	if writeErr != nil {
		return nil, r.fail(writeErr)
	}
	if out.Status == StatusUnresolved {
		return nil, unresolvedError{call.Path}
	}
	return value, nil
}
