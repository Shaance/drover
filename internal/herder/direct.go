package herder

import (
	"context"
	"fmt"

	"github.com/Shaance/drover/internal/engine"
)

// isPinnedSHA reports whether s is a full 40-char lowercase hex commit ID.
// herder hashes the literal --worktree spec string, so a short or symbolic
// ref would pin something other than the reviewed HEAD.
func isPinnedSHA(s string) bool {
	if len(s) != 40 {
		return false
	}
	for _, c := range s {
		if (c < '0' || c > '9') && (c < 'a' || c > 'f') {
			return false
		}
	}
	return true
}

// RunDirect implements engine.DirectExecutor: it dispatches one direct-mode
// implement() call into a pinned managed worktree, waits for the writer, then
// verifies the worktree through herder verify under the PGID sync gate and
// settles ok or verify_failed. A Go error leaves the attempt open.
func (b *Backend) RunDirect(ctx context.Context, call engine.Call) (engine.Outcome, error) {
	if call.Direct == nil {
		return engine.Outcome{}, fmt.Errorf("direct call %s carries no Direct spec", call.Path)
	}
	if !isPinnedSHA(call.Direct.BaseSHA) {
		return engine.Outcome{}, fmt.Errorf("direct call %s: base SHA %q is not a pinned 40-char commit", call.Path, call.Direct.BaseSHA)
	}
	if len(call.Direct.Paths) == 0 || len(call.Direct.Checks) == 0 {
		return engine.Outcome{}, fmt.Errorf("direct call %s: paths and checks must both be non-empty", call.Path)
	}
	briefPath, err := b.writeDirectBrief(call)
	if err != nil {
		return engine.Outcome{}, err
	}
	id, err := b.requestID(call, "")
	if err != nil {
		return engine.Outcome{}, err
	}
	var pathArgs []string
	for _, p := range call.Direct.Paths {
		pathArgs = append(pathArgs, "--path", p)
	}
	args := dispatchArgs(call, id,
		[]string{"--mode", "direct", "--repo", b.cfg.Repo,
			"--worktree", call.Direct.BaseSHA, "--expected-head", call.Direct.BaseSHA,
			"--brief", briefPath},
		nil, pathArgs)
	// allowEmptyReport: a direct writer's deliverable is its worktree diff,
	// not a report, so an empty report never fails the call.
	launch, out, err := b.launchAndWait(ctx, call, directDispatchLaunch(id, !call.Reattached), args, true)
	if err != nil {
		// The attempt stays open.
		return engine.Outcome{}, err
	}
	if launch.failed != nil {
		return out, nil
	}
	if out.Status != engine.StatusOK {
		b.unregister(launch.runID)
		if out.Status == engine.StatusFailed {
			// A stopped or failed writer keeps the managed worktree herder
			// published at launch: best-effort status read so operators can
			// inspect it or herder clean it. Any lookup or validation
			// failure leaves the worktree empty; an unresolved replay
			// (rule 4) never published a run and keeps it empty too.
			var st directStatusData
			if err := b.observe(ctx, opStatus, launch.runID, &st); err == nil &&
				st.Run.ID == launch.runID && st.Run.WorktreeManaged && st.Run.Repo != "" {
				if err := b.checkSourceRepo(st.Run.SourceRepo); err == nil {
					out.Worktree = st.Run.Repo
				}
			}
		}
		return out, nil
	}
	out, err = b.verifyDirect(ctx, call, launch, out.Text)
	if err != nil {
		return engine.Outcome{}, err
	}
	b.unregister(launch.runID)
	return out, nil
}
