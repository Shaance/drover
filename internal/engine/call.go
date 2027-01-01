package engine

import (
	"encoding/json"
	"fmt"
	"math/rand/v2"
	"slices"
	"time"

	"github.com/santhosh-tekuri/jsonschema/v6"
)

// attemptHeader is the engine-internal identity of one call attempt, shared
// by the review (agent) and direct (implement) pipelines: everything the
// replay controller, the dispatch gate, the telemetry and the settle
// pipeline read or write. The executor-facing Call and DirectCall are built
// from it at the run boundary, so neither pipeline's machinery can mix the
// two call kinds.
type attemptHeader struct {
	Key, Path string
	Attempt   int
	Label     string
	Phase     string
	// Model is the script's requested model name, carried alongside the
	// resolved Route so a per-model limit keyed by the alias still resolves.
	// After spillover it becomes the chosen fallback alias.
	Model        string
	Route        Route
	Kind         CallKind
	DispatchedAt time.Time
	Reattached   bool
	OnLaunched   func(runRef string)
	// AllowFallback opts the attempt into pre-launch spillover to the
	// model's configured fallback chain. Not part of the call key (K2).
	AllowFallback bool
	// RequestedEffort is the script's requested effort (before primary effort
	// mapping or @effort pinning) used when resolving fallback candidates.
	RequestedEffort string
	// ChosenAlias is the fallback alias the attempt dispatched under when
	// spillover fired; empty when the primary alias was used. Set before
	// the dispatch line is journaled and restored from it on reattachment.
	ChosenAlias string
	// Direct is the implement() call's direct contract, journaled on the
	// dispatch line (omitempty) so a later reader can diff the packet against
	// the commit it was actually cut from. Nil for review calls. Additive:
	// replay never reads it.
	Direct *DirectSpecJSON
	// BaseSHA is the composed commit a base-pinned review (agent(..., base=C))
	// runs its temporary detached worktree in, journaled on the dispatch line
	// (omitempty) so a reader can diff that worktree against C instead of the
	// run's pinned HEAD. Empty for ordinary reviews, whose dispatch bytes stay
	// exactly as they were. Additive: replay never reads it.
	BaseSHA string
	// Deadline is the call's effective per-call deadline for this invocation
	// (the script's deadline= when it set one, else the run default). It is
	// never journaled and never part of a call key: it only bounds this
	// attempt's waits, so a resume with a larger deadline replays settled
	// calls and re-waits open ones with the new budget.
	Deadline time.Duration
	// reserved marks the attempt's reservation slot: set when gate admitted
	// a fresh dispatch or admitCorrection admitted a re-attached attempt's
	// corrective turn, cleared exactly once by appendSettle's success or by
	// the attempt's release when it returns without settling.
	reserved bool
}

// settleOutcome is the outcome data the shared settle pipeline persists,
// projected from either an Outcome or a DirectOutcome: the two executor
// protocols share the settle line's status, report text, run ref, error and
// reported spend.
type settleOutcome struct {
	status  Status
	text    string
	runRef  string
	errText string
	usage   *Usage
}

// attemptDeadline is the effective per-call deadline for one call: the
// script's own deadline= when it set one, else the run default, raised to
// Config.CallDeadlineFloor when this invocation set one (`drover resume
// --deadline D`). The floor means an explicit resume override can raise the
// run default without weakening a call whose script asked for a larger budget
// (max(script, D)); a call with no script deadline takes the run default,
// which the resume flag already replaced. It bounds both the backend's waits
// and the engine's infra-retry floor; it is never part of a call key, so a
// resume with a larger deadline replays settled calls.
func (r *runner) attemptDeadline(opt time.Duration) time.Duration {
	d := opt
	if d <= 0 {
		d = r.cfg.CallDeadline
	}
	if r.cfg.CallDeadlineFloor > d {
		d = r.cfg.CallDeadlineFloor
	}
	return d
}

// answer answers one agent() invocation: from the journal when the key has
// settled lines, otherwise by dispatching to the Executor. It returns the
// value as JSON, whether the script should see None, and a workflow error.
func (r *runner) answer(call Call) (json.RawMessage, bool, error) {
	h := &attemptHeader{Key: call.Key, Path: call.Path, Label: call.Options.Label, Phase: call.Options.Phase, Model: call.Options.Model, Route: call.Route, Kind: CallKindReview, AllowFallback: call.Options.AllowFallback, RequestedEffort: call.Options.Effort, BaseSHA: call.Options.BaseSHA, Deadline: r.attemptDeadline(call.Options.Deadline)}
	return r.answerCall(h, []Status{StatusOK, StatusSchemaNull}, func(s *settleLine) error {
		if err := r.writeArtifact(call, s.Report); err != nil {
			return r.fail(err)
		}
		r.markResolved(call.Path)
		return nil
	}, func() (json.RawMessage, bool, error) {
		return r.dispatchReview(h, call.Prompt, call.Options)
	})
}

// answerCall is the replay, stop-gate and re-attach controller shared by
// review (agent) and direct (implement) calls. results lists the settled
// statuses that return the stored value; onResult runs for one before the
// value returns (the review artifact publish, the direct path reservation)
// and marks the path resolved. dispatch runs a fresh or re-attached attempt.
func (r *runner) answerCall(h *attemptHeader, results []Status, onResult func(*settleLine) error, dispatch func() (json.RawMessage, bool, error)) (json.RawMessage, bool, error) {
	ks, ok := r.j.lookup(h.Key)
	terminal := ok && ks.settled()
	if r.isStopped() {
		if terminal {
			r.stoppedHit(h.Path, ks.sett.Status)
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
			h.Attempt = s.Attempt + 1 // a resume retries a failed call
			return dispatch()
		case s.Status == StatusUnresolved:
			r.addUnresolved(h.Path)
			return nil, false, unresolvedError{h.Path}
		}
	}
	if ok {
		// Dispatch without settle: the run crashed mid-call. Re-attach to the
		// same attempt and its journaled label, so a replayed dispatch sends
		// the same --name; the gate writes no second dispatch line. The label
		// is not part of the call key, so the script may name it differently
		// on resume. A spilled attempt also restores the chosen fallback
		// route and alias from the journal, so the re-attached dispatch and
		// any rate-limit cooldown target the fallback that actually ran.
		h.Attempt = ks.disp.Attempt
		h.Label = ks.disp.Label
		h.Reattached = true
		if ks.disp.ChosenAlias != "" {
			h.ChosenAlias = ks.disp.ChosenAlias
			h.Model = ks.disp.ChosenAlias
			h.Route = routeFromJSON(ks.disp.Route)
		}
		return dispatch()
	}
	h.Attempt = 1
	return dispatch()
}

// dispatchReview runs one review attempt under the concurrency cap: the
// schema compiles before any journal write, then the shared attempt guard
// runs the executor and finish persists the settled outcome.
func (r *runner) dispatchReview(h *attemptHeader, prompt string, opts Options) (json.RawMessage, bool, error) {
	var sch *jsonschema.Schema
	if opts.Schema != nil {
		var err error
		sch, err = r.vals.compile(opts.Schema)
		if err != nil {
			return nil, false, r.fail(fmt.Errorf("agent %s: schema does not compile: %s", h.Path, oneLine(err.Error())))
		}
	}
	slots, err := r.startAttempt(h)
	if err != nil {
		return nil, false, err
	}
	defer slots.release()
	opts.Label, opts.Phase = h.Label, h.Phase
	// When spillover fired, the executor sees the chosen fallback alias as
	// the model (so OnRateLimit cools the fallback pool that actually ran)
	// and the chosen route. The call key still hashes the primary (K2).
	if h.ChosenAlias != "" {
		opts.Model = h.ChosenAlias
	}
	call := Call{Key: h.Key, Path: h.Path, Attempt: h.Attempt, DispatchedAt: h.DispatchedAt, Reattached: h.Reattached, Prompt: prompt, Options: opts, Route: h.Route, Deadline: h.Deadline, OnLaunched: h.OnLaunched}
	out, err := r.cfg.Exec.Run(r.ctx, call)
	if ctxErr := r.ctx.Err(); ctxErr != nil {
		// Cancelled whatever the executor returned: the attempt's outcome is
		// unknown, so it stays open rather than settling.
		return nil, false, r.fail(ctxErr)
	}
	if err != nil {
		return nil, false, r.fail(fmt.Errorf("agent %s: executor: %w", h.Path, err))
	}
	if err := checkStatus(out.Status(), "agent", h.Path, "executor"); err != nil {
		return nil, false, r.fail(err)
	}
	if out, err = r.infraRetryReview(h, &call, out, slots); err != nil {
		return nil, false, r.fail(err)
	}
	return r.finish(h, call, out, sch)
}

// startAttempt is the dispatch prologue shared by review and direct calls:
// the queued telemetry, the cap slot and the optional per-model slot, the
// journaled dispatch line through the gate, and the launched hook. It updates
// the header's DispatchedAt and OnLaunched in place; the caller must invoke
// the returned slots' release when the attempt ends. The release frees the
// cap slot, the model slot and the in-flight reservation when the attempt
// returns without settling (appendSettle already released the reservation on
// a successful settle; the header flag makes the release exactly once). The
// infra retry drops and re-acquires the slots around its backoff through the
// same struct.
//
// With Config.Limiter set and a fresh attempt, admission is try-both-or-yield:
// the run-level semaphore is tried non-blockingly, then the model flock is
// tried non-blockingly while holding it. When the model pool refuses, the
// semaphore is dropped BEFORE sleeping, so neither lock is ever held across a
// sleep and a saturated model cannot starve a healthy one. Re-attached
// attempts skip the model wait entirely: their workers are already running
// and must be harvested promptly.
func (r *runner) startAttempt(h *attemptHeader) (*attemptSlots, error) {
	// Telemetry: the call is queued until it holds a cap slot, so a viewer
	// sees it now, before any journal line exists. Best-effort only.
	r.telemetry.emitQueued(h.Key, h.Path, h.Label, h.Phase, "", h.Route)
	model, err := r.acquireTurnSlots(h, false)
	if err != nil {
		return nil, r.fail(err)
	}
	slots := &attemptSlots{r: r, h: h, model: model, held: true}
	t := time.Now().UTC().Round(0)
	d := &dispatchLine{
		Type: "dispatch", Time: t.Format(time.RFC3339Nano), Key: h.Key, Path: h.Path,
		Attempt: h.Attempt, Route: routeOf(h.Route), Label: h.Label, Phase: h.Phase,
		Kind: h.Kind, ChosenAlias: h.ChosenAlias, Direct: h.Direct,
		BaseSHA: h.BaseSHA,
	}
	dispatchedAt, fresh, err := r.gate(d, t)
	if err != nil {
		slots.drop()
		return nil, r.fail(err)
	}
	h.DispatchedAt = dispatchedAt
	h.reserved = fresh
	// The executor reports the live backend run ID through this hook while
	// the call is in flight (internal/herder wires the call in a follow-up).
	h.OnLaunched = func(runRef string) {
		r.telemetry.emitLaunched(h.Key, h.Attempt, runRef)
	}
	return slots, nil
}

// releaseModel frees the per-model flock when one was acquired.
func releaseModel(release func()) {
	if release != nil {
		release()
	}
}

// acquireSlots takes the run-level cap slot and the per-model slot together
// or holds neither: a non-blocking semaphore try, then a non-blocking model
// try while holding it; a refusal drops the semaphore before sleeping. Both
// r.ctx.Done() and r.isStopped() are checked on every iteration so a stopped
// workflow wakes queued waiters promptly instead of parking until launch.
// When forRetry is true and CallDeadline is set, waiting also stops as soon
// as the remaining call deadline crosses InfraRetryMinDeadline, returning
// errRetryDeadlineFloor so the retry loop settles the original failure.
//
// Fallback spillover: when h.AllowFallback is set, the attempt is fresh (not
// re-attached, not a retry), and the primary model pool refuses with "slots"
// or "cooldown" (never "pace"), each configured fallback alias is tried in
// order. The first fallback whose (alias, requested effort) resolves and
// whose pool admits becomes the chosen route: h.Model, h.Route and
// h.ChosenAlias are updated in place before the dispatch line is journaled,
// so the journal records the fallback that actually ran and a re-attached
// attempt cools the fallback pool that actually 429'd. The call key still
// hashes the primary route only (K2).
func (r *runner) acquireSlots(h *attemptHeader, forRetry bool) (func(), error) {
	lastReason := ""
	sleep := func(d time.Duration) error {
		if forRetry {
			return r.retryWaitSleep(h, d)
		}
		return r.sleepSlotWait(d)
	}
	// spillEligible reports whether this attempt may spill to a fallback:
	// only a fresh, pre-launch, non-retry attempt that opted in, and only
	// when the run permits fallbacks at all. cfg.DisableFallbacks gates the
	// pre-v6 runs, whose chosen_alias dispatch line an older binary could
	// not read.
	spillEligible := !r.cfg.DisableFallbacks && h.AllowFallback && !forRetry && !h.Reattached && h.ChosenAlias == ""
	var fallbacks []string
	if spillEligible {
		if fr, ok := r.cfg.Routes.(FallbackResolver); ok {
			fallbacks = fr.Fallbacks(h.Model)
		}
	}
	for {
		if err := r.ctx.Err(); err != nil {
			return nil, err
		}
		if r.isStopped() {
			return nil, stoppedError{"workflow already stopping"}
		}
		if forRetry && !r.infraDeadlineRemaining(h) {
			return nil, errRetryDeadlineFloor
		}
		select {
		case r.sem <- struct{}{}:
		default:
			// Cap slot busy: hold nothing and wait a short jittered beat.
			if err := sleep(slotPollMin + jitterDuration(slotPollJitterRange)); err != nil {
				return nil, err
			}
			continue
		}
		release, wait, reason, ok, err := r.cfg.Limiter.TryAcquire(h.Model, h.Route)
		if err != nil {
			<-r.sem
			return nil, err
		}
		if ok {
			return release, nil
		}
		// Primary refused. Before dropping the cap slot, try the fallback
		// chain when spillover is eligible and the refusal reason is one
		// spillover acts on ("slots" or "cooldown", never "pace").
		if spillEligible && len(fallbacks) > 0 && (reason == "slots" || reason == "cooldown") {
			fbRelease, fbAlias, fbRoute, fbWait, fbOK := r.tryFallbacks(h, fallbacks)
			if fbOK {
				h.Model = fbAlias
				h.Route = fbRoute
				h.ChosenAlias = fbAlias
				return fbRelease, nil
			}
			// Every candidate busy: wait on the shortest of the primary and
			// fallback waits, then loop.
			if fbWait > 0 && (wait <= 0 || fbWait < wait) {
				wait = fbWait
			}
		}
		// Model slot refused: release the cap slot IMMEDIATELY so a healthy
		// model's sibling can use it, emit a reason change, then sleep.
		<-r.sem
		if reason != "" && reason != lastReason {
			lastReason = reason
			r.telemetry.emitQueued(h.Key, h.Path, h.Label, h.Phase, reason, h.Route)
		}
		d := wait
		if d <= 0 || d > slotPollMax {
			d = slotPollMax
		}
		if err := sleep(d + jitterDuration(slotPollJitterRange)); err != nil {
			return nil, err
		}
	}
}

// tryFallbacks walks the configured fallback chain in order while the caller
// holds the run-level cap slot. For each alias it resolves (alias, requested
// effort) through the router; a fallback whose effort is incompatible with
// the request is skipped (never a replay failure: effort resolution stays
// after replay classification). The first fallback whose pool admits wins:
// it returns the pool release, the chosen alias, the chosen route and ok=true.
// When every candidate is busy or unresolvable it returns ok=false and the
// shortest wait across all candidates, so the caller sleeps on the soonest
// possible retry.
func (r *runner) tryFallbacks(h *attemptHeader, fallbacks []string) (release func(), alias string, route Route, shortestWait time.Duration, ok bool) {
	reqEffort := h.RequestedEffort
	for _, fbAlias := range fallbacks {
		fbRoute, err := r.cfg.Routes.Resolve(fbAlias, reqEffort)
		if err != nil {
			// An incompatible effort on a fallback candidate skips that
			// candidate; it never fails the attempt (the primary already
			// resolved, so replay classification is unaffected).
			continue
		}
		rel, wait, _, acquired, err := r.cfg.Limiter.TryAcquire(fbAlias, fbRoute)
		if err != nil {
			continue
		}
		if acquired {
			return rel, fbAlias, fbRoute, 0, true
		}
		if wait > 0 && (shortestWait == 0 || wait < shortestWait) {
			shortestWait = wait
		}
	}
	return nil, "", Route{}, shortestWait, false
}

// sleepSlotWait waits d while watching r.ctx and r.isStopped, so a cancelled
// context or a latched stop ends the wait at once with that error. Stop is
// polled at slotStopPoll granularity: the latch is not a channel, and a
// stopped workflow must not park a queued waiter until its slot frees.
func (r *runner) sleepSlotWait(d time.Duration) error {
	deadline := time.Now().Add(d)
	for {
		if err := r.ctx.Err(); err != nil {
			return err
		}
		if r.isStopped() {
			return stoppedError{"workflow already stopping"}
		}
		rem := time.Until(deadline)
		if rem <= 0 {
			return nil
		}
		if rem > slotStopPoll {
			rem = slotStopPoll
		}
		timer := time.NewTimer(rem)
		select {
		case <-timer.C:
		case <-r.ctx.Done():
			timer.Stop()
			return r.ctx.Err()
		}
	}
}

// Slot admission polling bounds: a queued attempt sleeps 150–250ms between
// tries, caps any limiter-supplied wait hint at 250ms, and re-checks the stop
// latch every 25ms.
const (
	slotPollMin         = 150 * time.Millisecond
	slotPollJitterRange = 100 * time.Millisecond
	slotPollMax         = 250 * time.Millisecond
	slotStopPoll        = 25 * time.Millisecond
)

// jitterDuration returns a uniform random duration in [0, n).
func jitterDuration(n time.Duration) time.Duration {
	if n <= 0 {
		return 0
	}
	return time.Duration(rand.Int64N(int64(n)))
}

// validated runs the schema check and the one correction. It returns the
// final outcome and the value JSON; a non-nil error means the attempt stays
// open (no settle line) and the workflow stops. The header carries the
// attempt's reservation slot through the corrective admission.
func (r *runner) validated(h *attemptHeader, call Call, out Outcome, sch *jsonschema.Schema) (Outcome, json.RawMessage, error) {
	if out.Status() != StatusOK {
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
	if out.AlreadyCorrecting {
		// Collection of a corrective turn the executor already launched
		// before an interruption (herder confirmed the corrective request
		// owns a turn): never budget-gated — the turn-2 spend is already
		// incurred. The prior turns' cumulative spend is made durable while
		// it collects; the settle line later replaces that placeholder with
		// the merged total.
		if out.Usage != nil || r.cfg.MaxTokens > 0 || r.cfg.MaxUSD > 0 {
			if err := r.appendTurnUsage(call.Key, call.Path, call.Attempt, outcomeTurn(out), out.Usage); err != nil {
				return out, nil, r.fail(fmt.Errorf("agent %s: journaling turn usage: %w", call.Path, err))
			}
		}
	} else {
		var err error
		h.reserved, err = r.admitCorrection("agent", call.Key, call.Path, call.Attempt, outcomeTurn(out), out.Usage, h.reserved, "corrective turn")
		if err != nil {
			// A refused correction is a workflow stop, never a call failure;
			// the attempt stays open and its first-turn spend is already durable.
			return out, nil, err
		}
	}
	// Telemetry: the attempt enters its corrective turn, so a viewer shows
	// it as correcting until the settle line lands.
	r.telemetry.emitCorrecting(call.Key, call.Path, call.Options.Label, call.Options.Phase, call.Route, call.Attempt, out.RunRef)
	call.OnLaunched = func(runRef string) {
		r.telemetry.emitLaunched(call.Key, call.Attempt, runRef)
	}
	corr, err := r.cfg.Exec.Correct(r.ctx, call, out, problem)
	if ctxErr := r.ctx.Err(); ctxErr != nil {
		return out, nil, ctxErr
	}
	if err != nil {
		return out, nil, fmt.Errorf("agent %s: correction: %w", call.Path, err)
	}
	if err := checkStatus(corr.Status(), "agent", call.Path, "correction"); err != nil {
		return out, nil, err
	}
	out = mergeOutcome(out, corr)
	if out.Status() != StatusOK {
		return out, nil, nil
	}
	// The corrective reply is validated on its own, not on the merged report:
	// two incomplete turns must not combine into a valid answer.
	if v, problem = checkReport(sch, corr.Text); problem != "" {
		out.status = StatusSchemaNull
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
func (r *runner) finish(h *attemptHeader, call Call, out Outcome, sch *jsonschema.Schema) (json.RawMessage, bool, error) {
	out, value, err := r.validated(h, call, out, sch)
	if err != nil {
		return nil, false, r.fail(err)
	}
	none := out.Status() == StatusSchemaNull || out.Status() == StatusFailed
	if _, err := r.persistSettle(h, settleOutcome{status: out.status, text: out.Text, runRef: out.RunRef, errText: out.Error, usage: out.Usage}, func(s *settleLine) error {
		s.Value = value
		return nil
	}, func(report string) error {
		// A base-pinned review ran in a temporary detached worktree of the
		// composed commit: it is removed here, strictly AFTER the settle
		// line landed and BEFORE any artifact is published, so a resumed
		// RetryInfra or Correct still found its run intact and an artifact
		// write failure can never leak the temporary worktree. Best-effort
		// only: a failed clean warns and never undoes a settled call.
		if call.Options.BaseSHA != "" && out.RunRef != "" {
			if rc, ok := r.cfg.Exec.(ReviewCleaner); ok {
				if err := rc.CleanReview(r.ctx, out.RunRef); err != nil {
					r.prog.Printf("warning: cleaning review worktree for %s (%s): %v\n", call.Path, out.RunRef, err)
				}
			}
		}
		// Only a result (ok or schema_null) is published as an artifact; a
		// failed or unresolved call's partial text stays under reports/.
		// Resolution tracking: fresh settlements via the journal's latest map,
		// replay hits in answerCall.
		if out.Status() == StatusOK || out.Status() == StatusSchemaNull {
			if err := r.writeArtifact(call, report); err != nil {
				return err
			}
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
func (r *runner) persistSettle(h *attemptHeader, out settleOutcome, line func(*settleLine) error, post func(report string) error) (json.RawMessage, error) {
	if out.status == StatusUnresolved {
		r.addUnresolved(h.Path)
	}
	report := ""
	var writeErr error
	if out.text != "" {
		rel, err := r.writeReport(h.Key, h.Attempt, out.text)
		if err != nil {
			writeErr = fmt.Errorf("writing report for %s: %w", h.Path, err)
			if out.status != StatusUnresolved {
				return nil, r.fail(writeErr)
			}
		} else {
			report = rel
		}
	}
	s := &settleLine{
		Type: "settle", Time: now(), Key: h.Key, Path: h.Path, Attempt: h.Attempt,
		Status: out.status, RunRef: out.runRef, Report: report, Error: out.errText,
		Usage: out.usage,
	}
	if err := line(s); err != nil {
		return nil, r.fail(err)
	}
	// Last decision before the settle line: a cancellation observed here
	// leaves the attempt open; a settle already written is never reversed.
	if ctxErr := r.ctx.Err(); ctxErr != nil {
		return nil, r.fail(ctxErr)
	}
	if err := r.appendSettle(h, s); err != nil {
		return nil, r.fail(fmt.Errorf("journaling settle for %s: %w", h.Path, err))
	}
	if post != nil {
		if err := post(report); err != nil {
			return nil, r.fail(err)
		}
	}
	if writeErr != nil {
		return nil, r.fail(writeErr)
	}
	if out.status == StatusUnresolved {
		return nil, unresolvedError{h.Path}
	}
	return s.Value, nil
}

// mergeOutcome applies a corrective turn's outcome over the previous one: the
// reply is appended to the earlier report (a blank line between), text and run
// ref stay the earlier turn's when the later turn left them empty, and the
// later turn's status, error, turn number and infra-retry hints win. The settle
// line carries the merged spend of all turns; a side that reported nothing
// makes the total unknown (fail closed), and two absent sides merge to nil so
// usage-free runs keep their journal bytes.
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
	prev.status = corr.status
	// A recovered turn clears the earlier failure's error text; a failed later
	// turn's own cause wins, and a failed turn without one keeps the earlier
	// cause rather than losing it.
	if corr.status == StatusOK {
		prev.Error = ""
	} else if corr.Error != "" {
		prev.Error = corr.Error
	}
	if corr.Turn > 0 {
		prev.Turn = corr.Turn
	}
	prev.RetryableInfra = corr.RetryableInfra
	prev.RetryAfter = corr.RetryAfter
	prev.ResumableSession = corr.ResumableSession
	// The settle line carries the merged spend of both turns; a confirmed
	// pre-launch refusal (corr.NoLaunch) spent nothing so prev.Usage stands,
	// whereas a launched turn that reported nothing makes the total unknown
	// (fail closed), and two absent sides merge to nil.
	if !corr.NoLaunch {
		prev.Usage = MergeUsage(prev.Usage, corr.Usage)
	}
	return prev
}
