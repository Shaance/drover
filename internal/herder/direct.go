package herder

import (
	"context"
	"fmt"
	"strings"

	"github.com/Shaance/drover/internal/engine"
)

// RunDirect implements engine.DirectExecutor: it dispatches one direct-mode
// implement() call into a pinned managed worktree, waits for the writer, then
// verifies the worktree through herder verify under the PGID sync gate and
// settles ok or verify_failed. A Go error leaves the attempt open.
//
// A saved direct turn-1 record means a verify-repair resume was already sent
// (it is written before the send), so the outcome is the saved verify_failed
// one; saved bytes win. On a re-attached attempt herder must confirm the
// repair request already owns a turn before the outcome is marked
// AlreadyCorrecting and bypasses budget admission.
func (b *Backend) RunDirect(ctx context.Context, call engine.DirectCall) (engine.DirectOutcome, error) {
	// The one zero-value guard: engine.NewDirectSpec guarantees every other
	// field of a constructed spec, so only Go's zero DirectCall{} reaches
	// here with an empty base SHA.
	if call.Direct.BaseSHA() == "" {
		return engine.DirectOutcome{}, fmt.Errorf("direct call %s carries no direct spec", call.Path)
	}
	// --expected-head pins the --repo checkout's HEAD (herder's guard against
	// dispatching from a moved checkout) while --worktree independently selects
	// the commit to cut the managed worktree from, so the two carry different
	// values here: the run's pinned HEAD and the call's own base. Fail closed
	// rather than pass an empty --expected-head literal.
	if b.cfg.ExpectedHead == "" {
		return engine.DirectOutcome{}, fmt.Errorf("direct call %s: no expected head configured (herder Config.ExpectedHead)", call.Path)
	}
	rec, ok, err := b.readDirectTurn1(call)
	if err != nil {
		return engine.DirectOutcome{}, err
	}
	if ok {
		already := true
		// The record names the last finished turn before the repair resume;
		// a legacy record without one falls back to the /fix reservation's
		// turn minus one, else turn 1.
		turn := rec.Turn
		if turn <= 0 {
			turn = 1
		}
		if call.Reattached {
			id, err := b.requestID(call.Key, call.Attempt, "/fix")
			if err != nil {
				return engine.DirectOutcome{}, err
			}
			var st directStatusData
			if err := b.observe(ctx, opStatus, rec.RunRef, &st); err != nil {
				return engine.DirectOutcome{}, err
			}
			if st.Run.ID != rec.RunRef {
				return engine.DirectOutcome{}, fmt.Errorf("herder status %s: reply names run %q; the attempt stays open", rec.RunRef, st.Run.ID)
			}
			if err := b.checkSourceRepo(st.Run.SourceRepo); err != nil {
				return engine.DirectOutcome{}, err
			}
			// The repair request owns a turn only when herder reserved one
			// for its request ID: an independent advance (a manual resume
			// under another request ID) must not bypass budget admission.
			fixTurn, reserved := st.Run.RequestAttempts[id]
			already = reserved
			if reserved && rec.Turn == 0 && fixTurn > 1 {
				turn = fixTurn - 1
			}
		}
		out := engine.DirectVerifyFailed(rec.Text, rec.RunRef, rec.Worktree, rec.Verify, rec.Error).WithUsage(rec.Usage)
		out.AlreadyCorrecting = already
		out.Turn = turn
		return out, nil
	}
	briefPath, err := b.writeDirectBrief(call)
	if err != nil {
		return engine.DirectOutcome{}, err
	}
	id, err := b.requestID(call.Key, call.Attempt, "")
	if err != nil {
		return engine.DirectOutcome{}, err
	}
	var pathArgs []string
	for _, p := range call.Direct.Paths() {
		pathArgs = append(pathArgs, "--path", p)
	}
	args := dispatchArgs(call.Route, call.Label, id,
		[]string{"--mode", "direct", "--repo", b.cfg.Repo,
			"--worktree", call.Direct.BaseSHA(), "--expected-head", b.cfg.ExpectedHead,
			"--brief", briefPath},
		nil, pathArgs)
	if call.Reattached {
		return b.runDirectReattached(ctx, call, id, args)
	}
	// allowEmptyReport: a direct writer's deliverable is its worktree diff,
	// not a report, so an empty report never fails the call.
	launch, out, err := b.launchAndWaitRoute(ctx, call.OnLaunched, call.Deadline, call.DispatchedAt, directDispatchLaunch(id, true), args, true, call.Model, call.Route)
	if err != nil {
		// The attempt stays open.
		return engine.DirectOutcome{}, err
	}
	if launch.failed != nil {
		return engine.DirectFailed(out.Text, out.RunRef, "", out.Error).WithUsage(out.Usage), nil
	}
	return b.settleDirectLaunch(ctx, call, launch, out)
}

// runDirectReattached is runReattached for a direct call: the keyed dispatch
// replays to the original run, the latest turn this call's request family
// reserved is awaited with the authoritative summed usage, and the outcome
// settles through the same verify / failed / unresolved switch as a fresh
// launch.
func (b *Backend) runDirectReattached(ctx context.Context, call engine.DirectCall, id string, args []string) (engine.DirectOutcome, error) {
	launch, err := b.sendLaunch(ctx, directDispatchLaunch(id, false), args)
	if err != nil {
		return engine.DirectOutcome{}, err
	}
	if launch.failed != nil {
		return engine.DirectFailed("", launch.failed.RunRef, "", launch.failed.Error).WithUsage(launch.failed.Usage), nil
	}
	b.register(launch.runID)
	if call.OnLaunched != nil {
		call.OnLaunched(launch.runID)
	}
	turn, sumUsage := launch.turn, false
	if launch.replayed {
		var st directStatusData
		if err := b.observe(ctx, opStatus, launch.runID, &st); err != nil {
			return engine.DirectOutcome{}, err
		}
		// A /retry<k> turn this invocation did not witness is collected with
		// the authoritative usage summed over every turn so far. A /fix turn
		// never reaches here: its saved turn-1 record returns early in
		// RunDirect, and a retry or correction newly launched after
		// reattachment answers its own turn's delta.
		if t, phase := latestCallTurn(st.Run.RequestAttempts, RequestID(b.cfg.RunID, call.Key, call.Attempt)); t > turn && isRetryPhase(strings.TrimPrefix(phase, "/")) {
			turn, sumUsage = t, true
		}
	}
	// The recovered turn replaces the dispatch reply's turn everywhere downstream
	// (the wait, the report read and the verify all name it), and the verify
	// stage reads the summed usage the same way the wait did.
	launch.turn = turn
	launch.sumUsage = sumUsage
	out, err := b.waitSettledRoute(ctx, launch.runID, b.remaining(call.Deadline, call.DispatchedAt), launch.replayed, turn, true, call.Model, call.Route, sumUsage)
	if err != nil {
		return engine.DirectOutcome{}, err
	}
	return b.settleDirectLaunch(ctx, call, launch, out)
}

// settleDirectLaunch settles one direct writer outcome shared by the fresh,
// re-attached and retry paths: an ok writer is verified, a failed writer
// keeps its managed worktree best-effort, an unresolved replay never
// published a run.
func (b *Backend) settleDirectLaunch(ctx context.Context, call engine.DirectCall, launch launchReply, out engine.Outcome) (engine.DirectOutcome, error) {
	switch out.Status() {
	case engine.StatusOK:
		verified, err := b.verifyDirect(ctx, call, launch, out.Text, out.Usage)
		if err != nil {
			return engine.DirectOutcome{}, err
		}
		b.unregister(launch.runID)
		return verified, nil
	case engine.StatusFailed:
		b.unregister(launch.runID)
		// A stopped or failed writer keeps the managed worktree herder
		// published at launch, read best-effort, and the reply's attempt
		// usage rescues the spend the report omitted.
		return b.failedDirectOutcome(ctx, launch, out), nil
	case engine.StatusUnresolved:
		// An unresolved replay (rule 4) never published a run.
		b.unregister(launch.runID)
		return engine.DirectUnresolved(out.RunRef), nil
	case engine.StatusSchemaNull, engine.StatusVerifyFailed:
	}
	return engine.DirectOutcome{}, fmt.Errorf("direct call %s: writer settled with no usable state; the attempt stays open", call.Path)
}

// RetryInfraDirect implements engine.DirectInfraRetrier: it resumes the
// failed writer turn on the same managed worktree under the keyed request ID
// ".../retry<retry>" with a short continuation brief, then verifies the
// result exactly like RunDirect does. Idempotent per (key, attempt, retry);
// a Go error leaves the attempt open.
func (b *Backend) RetryInfraDirect(ctx context.Context, call engine.DirectCall, prev engine.DirectOutcome, retry int) (engine.DirectOutcome, error) {
	if prev.RunRef == "" {
		return engine.DirectOutcome{}, fmt.Errorf("infra retry %d for %s: no run ref to resume", retry, call.Path)
	}
	briefPath, err := b.writeDirectRetryBrief(call, retry)
	if err != nil {
		return engine.DirectOutcome{}, err
	}
	id, err := b.requestID(call.Key, call.Attempt, fmt.Sprintf("/retry%d", retry))
	if err != nil {
		return engine.DirectOutcome{}, err
	}
	b.register(prev.RunRef)
	args := []string{prev.RunRef, "--brief", briefPath, "--request-id", id}
	launch, err := b.sendLaunch(ctx, directResumeLaunch(id), args)
	if err != nil {
		return engine.DirectOutcome{}, err
	}
	if launch.failed != nil {
		b.unregister(prev.RunRef)
		out := engine.DirectFailed("", launch.failed.RunRef, prev.Worktree, launch.failed.Error)
		out.NoLaunch = launch.failed.NoLaunch
		return out, nil
	}
	b.register(launch.runID)
	if call.OnLaunched != nil {
		call.OnLaunched(launch.runID)
	}
	// The retry turn's report is a short summary, not the deliverable, so an
	// empty report never fails the turn.
	out, err := b.waitSettledRoute(ctx, launch.runID, b.remaining(call.Deadline, call.DispatchedAt), false, launch.turn, true, call.Model, call.Route, false)
	if err != nil {
		// The attempt stays open and the live run stays registered so the
		// Ctrl-C pause message lists it.
		return engine.DirectOutcome{}, err
	}
	return b.settleDirectLaunch(ctx, call, launch, out)
}

// CorrectDirect implements engine.DirectCorrector: one verify-repair turn on
// the failed call's existing worktree. The direct turn-1 record and the
// repair delta brief are persisted BEFORE the resume is sent (saved bytes
// win), so a crash re-derives the same verify_failed outcome and re-sends the
// exact same request. A permanent rejection fast-fails; a Go error leaves
// the attempt open.
func (b *Backend) CorrectDirect(ctx context.Context, call engine.DirectCall, prev engine.DirectOutcome, problem string) (engine.DirectOutcome, error) {
	// The delta brief is written before the turn-1 record so a crash between
	// the two local writes can never lose the <failure_output> block on
	// recovery: the record's presence is what marks the repair as sent.
	fixPath, err := b.writeDirectDelta(call, problem, prev.RepairOutput)
	if err != nil {
		return engine.DirectOutcome{}, err
	}
	if err := b.writeDirectTurn1(call, prev); err != nil {
		return engine.DirectOutcome{}, err
	}
	fixID, err := b.requestID(call.Key, call.Attempt, "/fix")
	if err != nil {
		return engine.DirectOutcome{}, err
	}
	// Register the known run before the send so an interrupt during the
	// resume still lists it.
	b.register(prev.RunRef)
	args := []string{prev.RunRef, "--brief", fixPath, "--request-id", fixID}
	launch, err := b.sendLaunch(ctx, directResumeLaunch(fixID), args)
	if err != nil {
		return engine.DirectOutcome{}, err
	}
	if launch.failed != nil {
		b.unregister(prev.RunRef)
		out := engine.DirectFailed("", launch.failed.RunRef, prev.Worktree, launch.failed.Error)
		out.NoLaunch = launch.failed.NoLaunch
		return out, nil
	}
	b.register(launch.runID)
	if call.OnLaunched != nil {
		call.OnLaunched(launch.runID)
	}
	// The repair turn's report is a short summary, not the deliverable, so an
	// empty report never fails the turn.
	out, err := b.waitSettledRoute(ctx, launch.runID, b.remaining(call.Deadline, call.DispatchedAt), false, launch.turn, true, call.Model, call.Route, false)
	if err != nil {
		// The attempt stays open and the live run stays registered so the
		// Ctrl-C pause message lists it.
		return engine.DirectOutcome{}, err
	}
	switch out.Status() {
	case engine.StatusOK:
		verified, err := b.verifyDirect(ctx, call, launch, out.Text, out.Usage)
		if err != nil {
			return engine.DirectOutcome{}, err
		}
		b.unregister(launch.runID)
		return verified, nil
	case engine.StatusFailed:
		b.unregister(launch.runID)
		return b.failedDirectOutcome(ctx, launch, out), nil
	case engine.StatusUnresolved:
		b.unregister(launch.runID)
		return engine.DirectUnresolved(out.RunRef), nil
	case engine.StatusSchemaNull, engine.StatusVerifyFailed:
	}
	return engine.DirectOutcome{}, fmt.Errorf("direct call %s: repair turn settled with no usable state; the attempt stays open", call.Path)
}

// failedDirectOutcome builds the failed outcome of a stopped or failed direct
// writer turn: the managed worktree herder published at launch is read
// best-effort so operators can inspect it or herder clean it, and the same
// reply's attempt usage rescues spend the report omitted. Any lookup or
// validation failure leaves the worktree empty. The writer outcome's infra
// retry hints and turn number carry over so the engine's bounded retry can
// act on them.
func (b *Backend) failedDirectOutcome(ctx context.Context, launch launchReply, out engine.Outcome) engine.DirectOutcome {
	worktree := ""
	usage := out.Usage
	var st directStatusData
	if err := b.observe(ctx, opStatus, launch.runID, &st); err == nil && st.Run.ID == launch.runID {
		if st.Run.WorktreeManaged && st.Run.Repo != "" {
			if err := b.checkSourceRepo(st.Run.SourceRepo); err == nil {
				worktree = st.Run.Repo
			}
		}
		if usage == nil {
			usage = attemptUsageFor(launch, st.Run.AttemptUsage, launch.turn)
		}
	}
	failed := engine.DirectFailed(out.Text, out.RunRef, worktree, out.Error).WithUsage(usage)
	failed.Turn = out.Turn
	failed.RetryableInfra = out.RetryableInfra
	failed.RetryAfter = out.RetryAfter
	failed.ResumableSession = out.ResumableSession
	return failed
}
