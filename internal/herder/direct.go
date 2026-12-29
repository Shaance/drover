package herder

import (
	"context"
	"fmt"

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
	rec, ok, err := b.readDirectTurn1(call)
	if err != nil {
		return engine.DirectOutcome{}, err
	}
	if ok {
		already := true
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
			_, already = st.Run.RequestAttempts[id]
		}
		out := engine.DirectVerifyFailed(rec.Text, rec.RunRef, rec.Worktree, rec.Verify, rec.Error).WithUsage(rec.Usage)
		out.AlreadyCorrecting = already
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
			"--worktree", call.Direct.BaseSHA(), "--expected-head", call.Direct.BaseSHA(),
			"--brief", briefPath},
		nil, pathArgs)
	// allowEmptyReport: a direct writer's deliverable is its worktree diff,
	// not a report, so an empty report never fails the call.
	launch, out, err := b.launchAndWaitRoute(ctx, call.OnLaunched, call.DispatchedAt, directDispatchLaunch(id, !call.Reattached), args, true, call.Model, call.Route)
	if err != nil {
		// The attempt stays open.
		return engine.DirectOutcome{}, err
	}
	if launch.failed != nil {
		return engine.DirectFailed(out.Text, out.RunRef, "", out.Error).WithUsage(out.Usage), nil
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
		// A stopped or failed writer keeps the managed worktree herder
		// published at launch, read best-effort, and the reply's attempt
		// usage rescues the spend the report omitted.
		return b.failedDirectOutcome(ctx, call, launch, out), nil
	case engine.StatusUnresolved:
		// An unresolved replay (rule 4) never published a run.
		b.unregister(launch.runID)
		return engine.DirectUnresolved(out.RunRef), nil
	}
	return engine.DirectOutcome{}, fmt.Errorf("direct call %s: writer settled with no usable state; the attempt stays open", call.Path)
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
		return engine.DirectFailed("", launch.failed.RunRef, prev.Worktree, launch.failed.Error), nil
	}
	b.register(launch.runID)
	if call.OnLaunched != nil {
		call.OnLaunched(launch.runID)
	}
	// The repair turn's report is a short summary, not the deliverable, so an
	// empty report never fails the turn.
	out, err := b.waitSettledRoute(ctx, launch.runID, b.cfg.Deadline, false, launch.turn, true, call.Model, call.Route)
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
		return b.failedDirectOutcome(ctx, call, launch, out), nil
	case engine.StatusUnresolved:
		b.unregister(launch.runID)
		return engine.DirectUnresolved(out.RunRef), nil
	}
	return engine.DirectOutcome{}, fmt.Errorf("direct call %s: repair turn settled with no usable state; the attempt stays open", call.Path)
}

// failedDirectOutcome builds the failed outcome of a stopped or failed direct
// writer turn: the managed worktree herder published at launch is read
// best-effort so operators can inspect it or herder clean it, and the same
// reply's attempt usage rescues spend the report omitted. Any lookup or
// validation failure leaves the worktree empty.
func (b *Backend) failedDirectOutcome(ctx context.Context, call engine.DirectCall, launch launchReply, out engine.Outcome) engine.DirectOutcome {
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
			usage = usageForTurn(st.Run.AttemptUsage, launch.turn)
		}
	}
	return engine.DirectFailed(out.Text, out.RunRef, worktree, out.Error).WithUsage(usage)
}
