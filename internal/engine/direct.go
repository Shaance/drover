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
	value, _, err := r.answerCall(call, []Status{StatusOK, StatusVerifyFailed}, func(s *settleLine) error {
		r.markResolved(call.Path)
		// A terminal replay still holds its paths: inside a parallel() frame
		// a replayed sibling must keep blocking an overlapping new sibling,
		// so a resume validates the frame exactly like the first invocation
		// did.
		if err := scope.reserve(call.Key, call.Direct.Paths, call.Direct.AllowOverlap); err != nil {
			return r.fail(fmt.Errorf("implement %s: %w", call.Path, err))
		}
		return nil
	}, func(call Call) (json.RawMessage, bool, error) {
		return r.dispatchDirect(call, scope)
	})
	return value, err
}

// dispatchDirect runs one direct attempt under the concurrency cap. The
// executor must implement DirectExecutor (checked before any journal write),
// the clean-tracked check runs once per invocation before the first direct
// launch, and the parallel()-frame path reservation is taken before the
// launch so an overlapping sibling is refused upfront.
func (r *runner) dispatchDirect(call Call, scope *pathScope) (json.RawMessage, bool, error) {
	de, ok := r.cfg.Exec.(DirectExecutor)
	if !ok {
		return nil, false, r.fail(fmt.Errorf("implement %s: executor %T does not support direct calls (no RunDirect)", call.Path, r.cfg.Exec))
	}
	if r.cfg.CleanTracks != nil {
		r.cleanOnce.Do(func() { r.cleanErr = r.cfg.CleanTracks(r.ctx) })
		if r.cleanErr != nil {
			return nil, false, r.fail(fmt.Errorf("implement %s: %w", call.Path, r.cleanErr))
		}
	}
	if err := scope.reserve(call.Key, call.Direct.Paths, call.Direct.AllowOverlap); err != nil {
		return nil, false, r.fail(fmt.Errorf("implement %s: %w", call.Path, err))
	}
	return r.runAttempt(call, "implement", de.RunDirect, settleable, r.finishDirect)
}

// finishDirect persists a settled direct outcome through the shared settle
// pipeline: the settle line carries the worktree and verify receipt and the
// uniform receipt dict as its value. Direct calls never run the schema check
// or a correction.
func (r *runner) finishDirect(call Call, out Outcome) (json.RawMessage, bool, error) {
	value, err := r.persistSettle(call, out, func(s *settleLine) error {
		v, err := json.Marshal(receiptOf(call, out, s.Report))
		if err != nil {
			return fmt.Errorf("implement %s: receipt: %w", call.Path, err)
		}
		s.Value, s.Worktree, s.Verify = v, out.Worktree, out.Verify
		return nil
	}, nil)
	if err != nil {
		return nil, false, err
	}
	return value, false, nil
}
