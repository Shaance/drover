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
func (b *Backend) RunDirect(ctx context.Context, call engine.DirectCall) (engine.DirectOutcome, error) {
	// The one zero-value guard: engine.NewDirectSpec guarantees every other
	// field of a constructed spec, so only Go's zero DirectCall{} reaches
	// here with an empty base SHA.
	if call.Direct.BaseSHA() == "" {
		return engine.DirectOutcome{}, fmt.Errorf("direct call %s carries no direct spec", call.Path)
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
	launch, out, err := b.launchAndWait(ctx, call.OnLaunched, call.DispatchedAt, directDispatchLaunch(id, !call.Reattached), args, true)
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
		// published at launch: best-effort status read so operators can
		// inspect it or herder clean it. Any lookup or validation
		// failure leaves the worktree empty. The same reply's attempt
		// usage (PR B) rescues the spend when the report omitted it.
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
		return engine.DirectFailed(out.Text, out.RunRef, worktree, out.Error).WithUsage(usage), nil
	case engine.StatusUnresolved:
		// An unresolved replay (rule 4) never published a run.
		b.unregister(launch.runID)
		return engine.DirectUnresolved(out.RunRef), nil
	}
	return engine.DirectOutcome{}, fmt.Errorf("direct call %s: writer settled with no usable state; the attempt stays open", call.Path)
}
