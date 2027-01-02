package engine

import (
	"fmt"
	"time"
)

// Status is the settle status of a call.
type Status string

const (
	StatusOK           Status = "ok"
	StatusSchemaNull   Status = "schema_null"
	StatusFailed       Status = "failed"
	StatusVerifyFailed Status = "verify_failed"
	StatusUnresolved   Status = "unresolved"
)

// statused is the one method both settled outcome types share, so the infra
// retry loop can read the status of either kind's retry reply.
type statused interface {
	Status() Status
}

// Outcome is what an Executor returns for one review attempt. Backends
// return ok, failed or unresolved; the engine decides schema_null. The
// status is unexported: build one with OK, Failed or Unresolved, so a review
// outcome can never carry the direct-only verify_failed status or an
// arbitrary string. The zero Outcome marks an error path (the attempt stays
// open).
type Outcome struct {
	status              Status
	Text, RunRef, Error string
	// Usage is the attempt's reported spend, nil when the executor reported
	// none. Constructors leave it nil; backends attach it with WithUsage.
	Usage *Usage
	// AlreadyCorrecting reports that the executor already launched this
	// attempt's corrective turn before an interruption (herder's saved
	// turn-1 record). The engine then collects the corrective turn without a
	// fresh budget admission: the turn-2 spend is already incurred.
	AlreadyCorrecting bool
	// Turn is the backend turn (1-based) this outcome settled on within the
	// attempt: 1 for the initial dispatch, k+1 for the /retry<k> resume, and
	// so on. 0 means unknown (legacy backends) and reads as turn 1. The
	// engine keys durable turn_usage lines by it; it is never part of a
	// journal call key.
	Turn int
	// RetryableInfra reports that the failure was a transient infrastructure
	// error (provider 429/5xx) the engine's bounded in-session retry may act
	// on. It is an executor-reported hint only: never stored in journal.jsonl
	// call keys or settle lines.
	RetryableInfra bool
	// RetryAfter is the backend's requested backoff before a retry (a 429
	// retry-after), zero when none was given.
	RetryAfter time.Duration
	// ResumableSession reports that the backend confirmed a resumable native
	// session behind RunRef (a launched non-agy run with a confirmed
	// session), so an in-session resume can continue the attempt.
	ResumableSession bool
	// NoLaunch reports that the backend confirmed no worker launched for this
	// turn (for example, an isolated_repo refusal before launch), so zero new
	// spend occurred and an infra retry preserves prior turns' known usage
	// and run identity rather than merging nil into unknown spend.
	NoLaunch bool
}

// Status is the outcome's settle status; "" on the zero Outcome.
func (o Outcome) Status() Status { return o.status }

// checkStatus fails closed on an outcome no constructor built: every status the
// engine settles is set by a constructor, so an empty one means the executor
// returned a zero outcome. It is checked once per executor reply, so every
// later reader holds a built outcome. kind is the call kind and reply names the
// reply it came from ("executor", "correction", "infra retry 1").
func checkStatus(status Status, kind, path, reply string) error {
	if status == "" {
		return fmt.Errorf("%s %s: %s returned unknown status %q", kind, path, reply, status)
	}
	return nil
}

// WithUsage returns the outcome carrying u as its reported spend.
func (o Outcome) WithUsage(u *Usage) Outcome { o.Usage = u; return o }

// OK builds an ok review outcome carrying the report text and run ref.
func OK(text, runRef string) Outcome {
	return Outcome{status: StatusOK, Text: text, RunRef: runRef}
}

// Failed builds a failed review outcome with its error text.
func Failed(text, runRef, errText string) Outcome {
	return Outcome{status: StatusFailed, Text: text, RunRef: runRef, Error: errText}
}

// Unresolved builds an unresolved review outcome; its partial report text is
// still persisted so the next Run can report it.
func Unresolved(text, runRef string) Outcome {
	return Outcome{status: StatusUnresolved, Text: text, RunRef: runRef}
}

// DirectOutcome is what a DirectExecutor returns for one direct attempt. The
// status is unexported: build one with DirectOK, DirectVerifyFailed,
// DirectFailed or DirectUnresolved. The verified variants take their
// VerifyReceipt by value, so a verified outcome without a receipt is
// unrepresentable, while DirectFailed and DirectUnresolved carry none. The
// zero DirectOutcome marks an error path (the attempt stays open).
type DirectOutcome struct {
	status              Status
	Text, RunRef, Error string
	Worktree            string
	verify              VerifyReceipt
	// Usage is the writer attempt's reported spend, nil when none was
	// reported; attach it with WithUsage.
	Usage *Usage
	// AlreadyCorrecting reports that the executor already launched this
	// attempt's verify-repair turn before an interruption (herder's saved
	// direct turn-1 record). The engine then collects the repair turn
	// without a fresh budget admission: the turn-2 spend is already
	// incurred.
	AlreadyCorrecting bool
	// Turn, RetryableInfra, RetryAfter and ResumableSession mean exactly what
	// they mean on Outcome; for a direct call the engine's infra retry
	// additionally requires a managed Worktree.
	Turn             int
	RetryableInfra   bool
	RetryAfter       time.Duration
	ResumableSession bool
	NoLaunch         bool
	// RepairOutput is the bounded failing-check output carried to the repair
	// brief. It is display/build input for the delta, never persisted in
	// journal.jsonl.
	RepairOutput string
}

// Status is the outcome's settle status; "" on the zero DirectOutcome.
func (o DirectOutcome) Status() Status { return o.status }

// WithUsage returns the outcome carrying u as its reported spend.
func (o DirectOutcome) WithUsage(u *Usage) DirectOutcome { o.Usage = u; return o }

// Verify returns the receipt the settle line persists: non-nil exactly on
// the verified variants (ok, verify_failed), whose constructors always carry
// one; failed and unresolved never verified.
func (o DirectOutcome) Verify() *VerifyReceipt {
	switch o.status {
	case StatusOK, StatusVerifyFailed:
		return &o.verify
	case StatusSchemaNull, StatusFailed, StatusUnresolved:
		return nil
	}
	return nil
}

// DirectOK builds a verified ok direct outcome.
func DirectOK(text, runRef, worktree string, verify VerifyReceipt) DirectOutcome {
	return DirectOutcome{status: StatusOK, Text: text, RunRef: runRef, Worktree: worktree, verify: verify}
}

// DirectVerifyFailed builds a verify_failed direct outcome: the writer
// finished but verification failed or timed out. Terminal, never retried.
func DirectVerifyFailed(text, runRef, worktree string, verify VerifyReceipt, errText string) DirectOutcome {
	return DirectOutcome{status: StatusVerifyFailed, Text: text, RunRef: runRef, Worktree: worktree, verify: verify, Error: errText}
}

// DirectFailed builds a failed direct outcome (the writer never finished);
// no verification ran, so it carries no receipt.
func DirectFailed(text, runRef, worktree, errText string) DirectOutcome {
	return DirectOutcome{status: StatusFailed, Text: text, RunRef: runRef, Worktree: worktree, Error: errText}
}

// DirectUnresolved builds an unresolved direct outcome: a replayed dispatch
// whose run was never published (rule 4).
func DirectUnresolved(runRef string) DirectOutcome {
	return DirectOutcome{status: StatusUnresolved, RunRef: runRef}
}
