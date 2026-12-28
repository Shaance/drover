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
func receiptOf(call DirectCall, out DirectOutcome, report string) receipt {
	r := receipt{
		Status: out.Status(), RunID: out.RunRef, Worktree: out.Worktree,
		BaseSHA: call.Direct.BaseSHA(), ReportPath: report, Error: out.Error,
		Checks: []CheckResult{}, ChangedFiles: []string{},
	}
	// Only the verified variants (ok, verify_failed) carry a receipt, taken
	// by value by their constructors; failed and unresolved never verified.
	switch out.status {
	case StatusOK, StatusVerifyFailed:
		r.ScopeOK = out.verify.ScopeOK
		if out.verify.Checks != nil {
			r.Checks = out.verify.Checks
		}
		if out.verify.ChangedFiles != nil {
			r.ChangedFiles = out.verify.ChangedFiles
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
func (r *runner) answerDirect(call DirectCall, scope *pathScope) (json.RawMessage, error) {
	h := &attemptHeader{Key: call.Key, Path: call.Path, Label: call.Label, Phase: call.Phase, Route: call.Route, Kind: CallKindDirect}
	value, _, err := r.answerCall(h, []Status{StatusOK, StatusVerifyFailed}, func(s *settleLine) error {
		r.markResolved(call.Path)
		// A terminal replay still holds its paths: inside a parallel() frame
		// a replayed sibling must keep blocking an overlapping new sibling,
		// so a resume validates the frame exactly like the first invocation
		// did.
		if err := scope.reserve(call.Key, call.Direct.Paths(), call.Direct.AllowOverlap()); err != nil {
			return r.fail(fmt.Errorf("implement %s: %w", call.Path, err))
		}
		return nil
	}, func() (json.RawMessage, bool, error) {
		return r.dispatchDirect(h, call.Prompt, call.Direct, scope)
	})
	return value, err
}

// dispatchDirect runs one direct attempt under the concurrency cap. The
// executor must implement DirectExecutor (checked before any journal write),
// the clean-tracked check runs once per invocation before the first direct
// launch, and the parallel()-frame path reservation is taken before the
// launch so an overlapping sibling is refused upfront.
func (r *runner) dispatchDirect(h *attemptHeader, prompt string, spec DirectSpec, scope *pathScope) (json.RawMessage, bool, error) {
	de, ok := r.cfg.Exec.(DirectExecutor)
	if !ok {
		return nil, false, r.fail(fmt.Errorf("implement %s: executor %T does not support direct calls (no RunDirect)", h.Path, r.cfg.Exec))
	}
	if r.cfg.CleanTracks != nil {
		r.cleanOnce.Do(func() { r.cleanErr = r.cfg.CleanTracks(r.ctx) })
		if r.cleanErr != nil {
			return nil, false, r.fail(fmt.Errorf("implement %s: %w", h.Path, r.cleanErr))
		}
	}
	if err := scope.reserve(h.Key, spec.Paths(), spec.AllowOverlap()); err != nil {
		return nil, false, r.fail(fmt.Errorf("implement %s: %w", h.Path, err))
	}
	release, err := r.startAttempt(h)
	if err != nil {
		return nil, false, err
	}
	defer release()
	call := DirectCall{Key: h.Key, Path: h.Path, Attempt: h.Attempt, DispatchedAt: h.DispatchedAt, Reattached: h.Reattached, Prompt: prompt, Label: h.Label, Phase: h.Phase, Route: h.Route, Direct: spec, OnLaunched: h.OnLaunched}
	out, err := de.RunDirect(r.ctx, call)
	if ctxErr := r.ctx.Err(); ctxErr != nil {
		// Cancelled whatever the executor returned: the attempt's outcome is
		// unknown, so it stays open rather than settling.
		return nil, false, r.fail(ctxErr)
	}
	if err != nil {
		return nil, false, r.fail(fmt.Errorf("implement %s: executor: %w", h.Path, err))
	}
	if out.Status() == "" {
		return nil, false, r.fail(fmt.Errorf("implement %s: executor returned unknown status %q", h.Path, out.Status()))
	}
	return r.finishDirect(h, call, out)
}

// finishDirect persists a settled direct outcome through the shared settle
// pipeline: the settle line carries the worktree and verify receipt and the
// uniform receipt dict as its value. Direct calls never run the schema check
// or a correction.
func (r *runner) finishDirect(h *attemptHeader, call DirectCall, out DirectOutcome) (json.RawMessage, bool, error) {
	value, err := r.persistSettle(h, settleOutcome{status: out.status, text: out.Text, runRef: out.RunRef, errText: out.Error, usage: out.Usage}, func(s *settleLine) error {
		v, err := json.Marshal(receiptOf(call, out, s.Report))
		if err != nil {
			return fmt.Errorf("implement %s: receipt: %w", call.Path, err)
		}
		s.Value, s.Worktree, s.Verify = v, out.Worktree, out.Verify()
		return nil
	}, nil)
	if err != nil {
		return nil, false, err
	}
	return value, false, nil
}
