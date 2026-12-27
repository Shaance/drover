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
	// The main-checkout pin is checked before dispatch and again strictly
	// before any settle (see settleVerified).
	if err := b.checkPin(ctx); err != nil {
		return engine.Outcome{}, fmt.Errorf("checkout pin: %w", err)
	}
	briefPath, err := b.writeDirectBrief(call)
	if err != nil {
		return engine.Outcome{}, err
	}
	id, err := b.requestID(call, "")
	if err != nil {
		return engine.Outcome{}, err
	}
	args := []string{"--mode", "direct",
		"--repo", b.cfg.Repo,
		"--worktree", call.Direct.BaseSHA,
		"--expected-head", call.Direct.BaseSHA,
		"--brief", briefPath,
		"--executor", call.Route.Executor,
		"--model", call.Route.Model,
		"--request-id", id}
	if call.Route.Effort != "" {
		args = append(args, "--effort", call.Route.Effort)
	}
	for _, p := range call.Direct.Paths {
		args = append(args, "--path", p)
	}
	if call.Options.Label != "" {
		args = append(args, "--name", call.Options.Label)
	}
	launch, err := b.sendLaunch(ctx, directDispatchLaunch(id, !call.Reattached), args)
	if err != nil {
		return engine.Outcome{}, err
	}
	if launch.failed != nil {
		return *launch.failed, nil
	}
	b.register(launch.runID)
	if call.OnLaunched != nil {
		call.OnLaunched(launch.runID)
	}
	// Direct observations carry no --repo: the run ID is exact and the
	// source_repo check on the status and verify replies fails closed.
	out, err := b.waitSettled(ctx, launch.runID, b.remaining(call), launch.replayed, launch.turn, waitOpts{direct: true})
	if err != nil {
		// The attempt stays open; the possibly-live run stays registered.
		return engine.Outcome{}, err
	}
	if out.Status != engine.StatusOK {
		// A stopped or failed writer settles failed with no worktree; an
		// unresolved replay keeps rule 4.
		b.unregister(launch.runID)
		out.Worktree = ""
		return out, nil
	}
	out, err = b.verifyDirect(ctx, call, launch, out.Text)
	if err != nil {
		return engine.Outcome{}, err
	}
	b.unregister(launch.runID)
	return out, nil
}
