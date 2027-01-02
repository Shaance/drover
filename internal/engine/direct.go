package engine

import (
	"encoding/json"
	"fmt"
	"strings"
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
	case StatusSchemaNull, StatusFailed, StatusUnresolved:
	}
	return r
}

// directSpecJSON projects a DirectSpec onto its additive journal form: the
// base commit the worktree is cut from, the allowed paths, the verify
// commands and the ignore globs. Paths, Checks and IgnoreGlobs are the spec's
// own copies, so the journaled line cannot alias the frozen contract.
func directSpecJSON(spec DirectSpec) *DirectSpecJSON {
	return &DirectSpecJSON{BaseSHA: spec.BaseSHA(), Paths: spec.Paths(), Checks: spec.Checks(), IgnoreGlobs: spec.IgnoreGlobs()}
}

// answerDirect answers one implement() invocation: from the journal when the
// key has settled lines, otherwise by dispatching to the DirectExecutor.
// ok and verify_failed are terminal: a replay returns the stored receipt
// with zero executor calls. failed returns its receipt in the current run
// and is retried at attempt+1 on the next run. unresolved aborts the
// workflow via unresolvedError (rule 4, never returns to Starlark). scope is
// the enclosing frame's path-reservation binding, nil outside every frame.
func (r *runner) answerDirect(call DirectCall, scope *scopeBinding) (json.RawMessage, error) {
	h := &attemptHeader{Key: call.Key, Path: call.Path, Label: call.Label, Phase: call.Phase, Model: call.Model, Route: call.Route, Kind: CallKindDirect, AllowFallback: call.AllowFallback, RequestedEffort: call.RequestedEffort, Direct: directSpecJSON(call.Direct), Deadline: r.attemptDeadline(call.Deadline)}
	value, _, err := r.answerCall(h, []Status{StatusOK, StatusVerifyFailed}, func(s *settleLine) error {
		r.markResolved(call.Path)
		// A terminal replay still holds its paths: inside a parallel() frame
		// a replayed sibling must keep blocking an overlapping new sibling,
		// so a resume validates the frame exactly like the first invocation
		// did.
		if err := scope.reserve(call.Direct.Paths(), call.Direct.AllowOverlap()); err != nil {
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
// launch, and the frame's path reservation is taken before the launch so an
// overlapping sibling is refused upfront. scope is the enclosing frame's
// binding passed through from answerDirect.
func (r *runner) dispatchDirect(h *attemptHeader, prompt string, spec DirectSpec, scope *scopeBinding) (json.RawMessage, bool, error) {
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
	if err := scope.reserve(spec.Paths(), spec.AllowOverlap()); err != nil {
		return nil, false, r.fail(fmt.Errorf("implement %s: %w", h.Path, err))
	}
	slots, err := r.startAttempt(h)
	if err != nil {
		return nil, false, err
	}
	defer slots.release()
	// When spillover fired, h.Model is already the chosen fallback alias
	// (set by acquireSlots), so the executor and OnRateLimit target the
	// fallback pool that actually ran.
	call := DirectCall{Key: h.Key, Path: h.Path, Attempt: h.Attempt, DispatchedAt: h.DispatchedAt, Reattached: h.Reattached, Prompt: prompt, Label: h.Label, Phase: h.Phase, Model: h.Model, Route: h.Route, Deadline: h.Deadline, Direct: spec, AllowFallback: h.AllowFallback, OnLaunched: h.OnLaunched}
	out, err := de.RunDirect(r.ctx, call)
	if ctxErr := r.ctx.Err(); ctxErr != nil {
		// Cancelled whatever the executor returned: the attempt's outcome is
		// unknown, so it stays open rather than settling.
		return nil, false, r.fail(ctxErr)
	}
	if err != nil {
		return nil, false, r.fail(fmt.Errorf("implement %s: executor: %w", h.Path, err))
	}
	if err := checkStatus(out.Status(), "implement", h.Path, "executor"); err != nil {
		return nil, false, r.fail(err)
	}
	if out, err = r.infraRetryDirect(h, &call, out, slots); err != nil {
		return nil, false, r.fail(err)
	}
	return r.finishDirect(h, call, out)
}

// finishDirect persists a settled direct outcome through the shared settle
// pipeline: the settle line carries the worktree and verify receipt and the
// uniform receipt dict as its value. A verify failure the one-turn repair may
// act on runs its corrective turn first (repairDirect); an error from that
// turn leaves the attempt open.
func (r *runner) finishDirect(h *attemptHeader, call DirectCall, out DirectOutcome) (json.RawMessage, bool, error) {
	repaired, err := r.repairDirect(h, call, out)
	if err != nil {
		return nil, false, r.fail(err)
	}
	out = repaired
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

// directRepairEligible reports whether a verify failure is one the one-turn
// repair may act on: the scope row passed (a scope violation is never
// repaired), the verify did not time out, the attempt has a runnable run and
// worktree, and at least one user check failed. Every condition is required;
// any other verify_failed settles terminal immediately.
func directRepairEligible(out DirectOutcome) bool {
	if out.Status() != StatusVerifyFailed {
		return false
	}
	v := out.Verify()
	if v == nil || !v.ScopeOK || v.Verdict == "timeout" || out.RunRef == "" || out.Worktree == "" {
		return false
	}
	return failingChecks(v) > 0
}

// failingChecks counts the user checks that did not pass.
func failingChecks(v *VerifyReceipt) int {
	n := 0
	for _, c := range v.Checks {
		if !c.Passed {
			n++
		}
	}
	return n
}

// repairDirect runs the attempt's one verify-repair turn when the strict
// trigger holds, returning the merged outcome. Without a triggered repair it
// returns out unchanged. Any error leaves the attempt open (no settle line):
// a cancelled context, a failed turn-1 spend append, a refused budget
// admission, or a Go error from the executor.
func (r *runner) repairDirect(h *attemptHeader, call DirectCall, out DirectOutcome) (DirectOutcome, error) {
	if !r.cfg.DirectRepair || !directRepairEligible(out) {
		return out, nil
	}
	dc, ok := r.cfg.Exec.(DirectCorrector)
	if !ok {
		return out, nil
	}
	if ctxErr := r.ctx.Err(); ctxErr != nil {
		return out, ctxErr
	}
	if out.AlreadyCorrecting {
		// Collection of a repair turn already launched before an
		// interruption: never budget-gated, the turn-2 spend is already
		// incurred. The prior turns' cumulative spend is made durable while
		// it collects; the settle line later replaces the placeholder with
		// the merged total.
		if out.Usage != nil || r.cfg.MaxTokens > 0 || r.cfg.MaxUSD > 0 {
			if err := r.appendTurnUsage(h.Key, h.Path, h.Attempt, directOutcomeTurn(out), out.Usage); err != nil {
				return out, fmt.Errorf("implement %s: journaling turn usage: %w", h.Path, err)
			}
		}
	} else {
		var err error
		h.reserved, err = r.admitCorrection("implement", h.Key, h.Path, h.Attempt, directOutcomeTurn(out), out.Usage, h.reserved, "corrective turn")
		if err != nil {
			// A refused repair is a workflow stop, never a call failure; the
			// attempt stays open and its turn-1 spend is already durable.
			return out, err
		}
	}
	// Telemetry: the attempt enters its repair turn, so a viewer shows it as
	// correcting until the settle line lands.
	r.telemetry.emitCorrecting(h.Key, h.Path, h.Label, h.Phase, h.Route, h.Attempt, out.RunRef)
	corr, err := dc.CorrectDirect(r.ctx, call, out, directRepairProblem(out))
	if ctxErr := r.ctx.Err(); ctxErr != nil {
		return out, ctxErr
	}
	if err != nil {
		return out, fmt.Errorf("implement %s: repair: %w", h.Path, err)
	}
	if err := checkStatus(corr.Status(), "implement", h.Path, "repair"); err != nil {
		return out, err
	}
	return mergeDirectOutcome(out, corr), nil
}

// directRepairProblem builds the problem text the repair turn receives: the
// failing user checks with their exit status. The backend composes it with
// the bounded failure output it captured (RepairOutput) into the repair
// delta brief.
func directRepairProblem(out DirectOutcome) string {
	v := out.Verify()
	var sb strings.Builder
	sb.WriteString("herder verify failed:")
	for _, c := range v.Checks {
		if c.Passed {
			continue
		}
		sb.WriteString("\n- ")
		sb.WriteString(c.Cmd)
		sb.WriteString(" (")
		sb.WriteString(checkExitText(c.ExitCode))
		sb.WriteString(")")
	}
	return sb.String()
}

// checkExitText renders one check's exit status: "exit N" or "killed" when
// the command died without an exit code.
func checkExitText(code *int) string {
	if code == nil {
		return "killed"
	}
	return fmt.Sprintf("exit %d", *code)
}

// mergeDirectOutcome applies a verify-repair turn's outcome over the previous
// one: the reply text is appended (a blank line between), spend merges
// fail-closed on unknown, and the settled status is the later turn's own, with
// its turn number and infra-retry hints. A later verify failure settles
// terminal verify_failed with the later turn's receipt (no third turn); a
// failed later writer settles failed and NEVER reuses the earlier receipt,
// because the worktree may hold mutated content; unresolved keeps rule 4.
func mergeDirectOutcome(prev, corr DirectOutcome) DirectOutcome {
	merged := DirectOutcome{status: corr.status, Text: prev.Text, RunRef: corr.RunRef, Error: corr.Error}
	if corr.Text != "" {
		if merged.Text == "" {
			merged.Text = corr.Text
		} else {
			merged.Text = merged.Text + "\n\n" + corr.Text
		}
	}
	if merged.RunRef == "" {
		merged.RunRef = prev.RunRef
	}
	if corr.Turn > 0 {
		merged.Turn = corr.Turn
	} else {
		merged.Turn = prev.Turn
	}
	merged.RetryableInfra = corr.RetryableInfra
	merged.RetryAfter = corr.RetryAfter
	merged.ResumableSession = corr.ResumableSession
	if corr.NoLaunch {
		merged.Usage = prev.Usage
	} else {
		merged.Usage = MergeUsage(prev.Usage, corr.Usage)
	}
	switch corr.status {
	case StatusOK, StatusVerifyFailed:
		// Verified variants carry their own receipt; the later turn's
		// worktree and receipt replace the earlier ones outright.
		merged.Worktree = corr.Worktree
		merged.verify = corr.verify
	case StatusFailed:
		merged.Worktree = corr.Worktree
		if merged.Worktree == "" {
			merged.Worktree = prev.Worktree
		}
	case StatusSchemaNull, StatusUnresolved:
	}
	return merged
}
