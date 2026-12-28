package herder

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"

	"github.com/Shaance/drover/internal/engine"
)

// Built-in check rows herder writes around the user commands
// (herder/src/verify.rs: SCOPE_CHECK and EVIDENCE_CHECK).
const (
	scopeCheckCommand    = "baseline scope"
	evidenceCheckCommand = "collect_evidence.sh"
)

// userChecks strips the built-in scope and collector rows, mirroring herder's
// verify.rs user_checks: the scope row is recognized only in the first
// position, the collector only in the next.
func userChecks(v verification) []verifyCheck {
	checks := v.Checks
	if len(checks) > 0 && checks[0].Command == scopeCheckCommand {
		checks = checks[1:]
	}
	if len(checks) > 0 && checks[0].Command == evidenceCheckCommand {
		checks = checks[1:]
	}
	return checks
}

// scopeOK reports the scope row's verdict: present in the first position with
// exit code 0. Any other shape fails closed.
func scopeOK(v verification) bool {
	return len(v.Checks) > 0 && v.Checks[0].Command == scopeCheckCommand &&
		v.Checks[0].ExitCode != nil && *v.Checks[0].ExitCode == 0
}

// checksMatch reports whether the verification's user commands are exactly
// the call's check list, in order.
func checksMatch(v verification, want []string) bool {
	got := userChecks(v)
	if len(got) != len(want) {
		return false
	}
	for i, c := range got {
		if c.Command != want[i] {
			return false
		}
	}
	return true
}

// matchVerification finds the latest entry naming this turn with exactly the
// call's check commands, for the pre-verify reuse path.
func matchVerification(vs []verification, turn int, checks []string) (verification, bool) {
	for i := len(vs) - 1; i >= 0; i-- {
		if vs[i].Attempt == turn && checksMatch(vs[i], checks) {
			return vs[i], true
		}
	}
	return verification{}, false
}

// reusableVerification reports whether a stored verification may certify this
// call on a re-attached attempt: the entry names this turn, carries exactly
// the two built-in rows plus this call's user checks in order, holds a valid
// verdict, and the managed worktree it verified still exists on disk. Anything
// else falls through to a fresh verify rather than combining a historical
// verdict with a different deliverable.
func reusableVerification(vs []verification, turn int, checks []string, worktree string) (verification, bool) {
	v, ok := matchVerification(vs, turn, checks)
	if !ok {
		return verification{}, false
	}
	if len(v.Checks) != 2+len(checks) {
		return verification{}, false
	}
	if v.Verdict != "pass" && v.Verdict != "fail" {
		return verification{}, false
	}
	if worktree == "" {
		return verification{}, false
	}
	fi, err := os.Stat(worktree)
	if err != nil || !fi.IsDir() {
		return verification{}, false
	}
	return v, true
}

// receiptOf builds the engine receipt from a stored verification.
func receiptOf(v verification) *engine.VerifyReceipt {
	r := &engine.VerifyReceipt{Verdict: v.Verdict, ScopeOK: scopeOK(v)}
	for _, c := range userChecks(v) {
		r.Checks = append(r.Checks, engine.CheckResult{
			Cmd:      c.Command,
			ExitCode: c.ExitCode,
			Passed:   c.ExitCode != nil && *c.ExitCode == 0,
		})
	}
	return r
}

// verifyDirect runs the verify stage of a direct call whose writer finished:
// the pre-verify status read and reuse check, the gated herder verify, and
// the settlement. text is the writer's report text, kept on the outcome.
func (b *Backend) verifyDirect(ctx context.Context, call engine.Call, launch launchReply, text string) (engine.Outcome, error) {
	runID, turn := launch.runID, launch.turn
	// The verify semaphore serializes herder verify behind the caller's cap
	// slot; the fixed acquire order (cap, then verify) cannot deadlock.
	select {
	case b.verifySem <- struct{}{}:
		defer func() { <-b.verifySem }()
	case <-ctx.Done():
		return engine.Outcome{}, ctx.Err()
	}
	var st directStatusData
	if err := b.observe(ctx, opStatus, runID, &st); err != nil {
		return engine.Outcome{}, err
	}
	if st.Outcome == "not_found" || st.Run.ID == "" {
		return engine.Outcome{}, fmt.Errorf("herder status %s: no run in the reply before verify; the attempt stays open", runID)
	}
	if st.Run.Attempt != turn {
		return engine.Outcome{}, fmt.Errorf("herder status %s records run attempt %d, want this attempt's turn %d; the attempt stays open", runID, st.Run.Attempt, turn)
	}
	if err := b.checkSourceRepo(st.Run.SourceRepo); err != nil {
		return engine.Outcome{}, err
	}
	worktree := ""
	if st.Run.WorktreeManaged {
		worktree = st.Run.Repo
	}
	prevCount := len(st.Run.Verifications)
	// Pre-verify reuse: a prior invocation may have crashed after herder
	// appended this attempt's verification and before drover settled. The
	// entry is accepted only on a re-attached attempt whose turn, check
	// commands, verdict shape and still-present managed worktree all match,
	// and still passes through settleVerified's pin check before any settle.
	if call.Reattached {
		if v, ok := reusableVerification(st.Run.Verifications, turn, call.Direct.Checks, worktree); ok {
			return b.settleVerified(ctx, call, runID, worktree, text, v)
		}
	}
	verifyArgs := []string{runID}
	for _, p := range call.Direct.Paths {
		verifyArgs = append(verifyArgs, "--path", p)
	}
	for _, c := range call.Direct.Checks {
		verifyArgs = append(verifyArgs, "--check", c)
	}
	for _, g := range call.Direct.IgnoreGlobs {
		verifyArgs = append(verifyArgs, "--ignore-glob", g)
	}
	// NO --repo flag: drover omits it and validates data.run.source_repo
	// from the reply instead. cli.rs:185 declares `requires = "accept_with"`
	// on verify's --repo, but the built 0.14.0 binary does not enforce it
	// (verified against the installed binary and a fresh build of a6322dc) —
	// --repo would silently scope the lookup, so the reply validation is the
	// real guard.
	recordPath := filepath.Join(VerifyPGIDDir(b.cfg.RunDir), fmt.Sprintf("%s-%d.json", key16(call.Key), call.Attempt))
	out, verr := b.runVerifyProcess(ctx, recordPath, runID, verifyArgs...)
	if errors.Is(verr, errVerifyTimeout) {
		// Deadline expiry with the parent alive: the pin is verified, then
		// the attempt settles verify_failed (terminal, never retried).
		if err := b.checkPin(ctx); err != nil {
			return engine.Outcome{}, fmt.Errorf("checkout pin: %w", err)
		}
		return engine.Outcome{Status: engine.StatusVerifyFailed, Text: text, RunRef: runID, Worktree: worktree,
			Verify: &engine.VerifyReceipt{Verdict: "timeout"},
			Error:  fmt.Sprintf("herder verify %s exceeded the %s verify deadline", runID, b.verifyDeadline())}, nil
	}
	if verr != nil && !errors.Is(verr, errVerifyExit) {
		// Cancelled context or a start failure: the attempt stays open.
		return engine.Outcome{}, verr
	}
	env, perr := parseEnvelope(out)
	if perr != nil {
		return engine.Outcome{}, fmt.Errorf("herder verify %s: %w", runID, perr)
	}
	var reply runReply
	if derr := observerData(env, verr, "verify", runID, &reply); derr != nil {
		return engine.Outcome{}, derr
	}
	if reply.Run.ID == "" {
		msg := reply.Message
		if msg == "" {
			msg = env.Error
		}
		return engine.Outcome{}, fmt.Errorf("herder verify %s: no run in the reply: %s; the attempt stays open", runID, msg)
	}
	if err := b.checkSourceRepo(reply.Run.SourceRepo); err != nil {
		return engine.Outcome{}, err
	}
	if reply.Run.Attempt != turn {
		return engine.Outcome{}, fmt.Errorf("herder verify %s reply records run attempt %d, want this attempt's turn %d; the attempt stays open", runID, reply.Run.Attempt, turn)
	}
	if len(reply.Run.Verifications) <= prevCount {
		return engine.Outcome{}, fmt.Errorf("herder verify %s appended no fresh verification (have %d, want more than %d); the attempt stays open",
			runID, len(reply.Run.Verifications), prevCount)
	}
	v := reply.Run.Verifications[len(reply.Run.Verifications)-1]
	if v.Attempt != turn {
		return engine.Outcome{}, fmt.Errorf("herder verify %s recorded attempt %d, want this attempt's turn %d; the attempt stays open", runID, v.Attempt, turn)
	}
	if !checksMatch(v, call.Direct.Checks) {
		return engine.Outcome{}, fmt.Errorf("herder verify %s recorded different check commands than this call requested; the attempt stays open", runID)
	}
	return b.settleVerified(ctx, call, runID, worktree, text, v)
}

// settleVerified computes changed_files read-only, then checks the
// main-checkout pin strictly before returning the settled outcome: ok iff the
// verdict is pass and the scope row passed, verify_failed otherwise. A pin
// drift is a Go error, never a settled ok.
func (b *Backend) settleVerified(ctx context.Context, call engine.Call, runID, worktree, text string, v verification) (engine.Outcome, error) {
	receipt := receiptOf(v)
	changed, err := b.changedFiles(ctx, worktree, call.Direct.BaseSHA)
	if err != nil {
		return engine.Outcome{}, err
	}
	receipt.ChangedFiles = changed
	if err := b.checkPin(ctx); err != nil {
		return engine.Outcome{}, fmt.Errorf("checkout pin: %w", err)
	}
	out := engine.Outcome{Text: text, RunRef: runID, Worktree: worktree, Verify: receipt}
	if v.Verdict == "pass" && receipt.ScopeOK {
		out.Status = engine.StatusOK
		return out, nil
	}
	out.Status = engine.StatusVerifyFailed
	out.Error = fmt.Sprintf("herder verify %s settled verdict %q (scope ok: %v)", runID, v.Verdict, receipt.ScopeOK)
	return out, nil
}

// checkSourceRepo fails closed unless the source repo herder recorded is the
// same physical directory as the configured repo.
func (b *Backend) checkSourceRepo(sourceRepo string) error {
	if sourceRepo == "" {
		return fmt.Errorf("herder run records no source_repo; refusing to verify (fail closed)")
	}
	same, err := samePhysicalPath(sourceRepo, b.cfg.Repo)
	if err != nil {
		return fmt.Errorf("source_repo check: %w", err)
	}
	if !same {
		return fmt.Errorf("herder run source_repo %s is not the configured repo %s; refusing to verify (fail closed)", sourceRepo, b.cfg.Repo)
	}
	return nil
}

// samePhysicalPath reports whether a and b resolve to the same directory.
func samePhysicalPath(a, b string) (bool, error) {
	ra, err := filepath.EvalSymlinks(a)
	if err != nil {
		return false, err
	}
	rb, err := filepath.EvalSymlinks(b)
	if err != nil {
		return false, err
	}
	fa, err := os.Stat(ra)
	if err != nil {
		return false, err
	}
	fb, err := os.Stat(rb)
	if err != nil {
		return false, err
	}
	return os.SameFile(fa, fb), nil
}

// changedFiles lists the worktree's changes against baseSHA, read-only:
// tracked differences plus untracked files, deduplicated and sorted. Both
// git listings are NUL-delimited (-z) and split on NUL without trimming, so
// filenames with spaces, quoting-triggering bytes or leading/trailing
// whitespace survive verbatim. An empty worktree (herder published no managed
// worktree) lists nothing.
func (b *Backend) changedFiles(ctx context.Context, worktree, baseSHA string) ([]string, error) {
	if worktree == "" {
		return nil, nil
	}
	seen := map[string]bool{}
	var out []string
	add := func(listing string) {
		for _, p := range strings.Split(listing, "\x00") {
			if p != "" && !seen[p] {
				seen[p] = true
				out = append(out, p)
			}
		}
	}
	diff, err := b.gitOut(ctx, worktree, "diff", "--name-only", "-z", "--no-ext-diff", "--no-renames", baseSHA, "--")
	if err != nil {
		return nil, err
	}
	add(diff)
	others, err := b.gitOut(ctx, worktree, "ls-files", "--others", "--exclude-standard", "-z")
	if err != nil {
		return nil, err
	}
	add(others)
	slices.Sort(out)
	return out, nil
}

// gitOut runs one read-only git command in dir: no optional locks, no
// fsmonitor hook, no external diff program.
func (b *Backend) gitOut(ctx context.Context, dir string, args ...string) (string, error) {
	argv := append([]string{"-C", dir, "-c", "core.fsmonitor=false"}, args...)
	cmd := exec.CommandContext(ctx, "git", argv...)
	cmd.Env = append(os.Environ(), "GIT_OPTIONAL_LOCKS=0")
	var out, errBuf bytes.Buffer
	cmd.Stdout = &out
	cmd.Stderr = &errBuf
	if err := cmd.Run(); err != nil {
		return "", fmt.Errorf("git %s: %w: %s", strings.Join(args, " "), err, strings.TrimSpace(errBuf.String()))
	}
	return out.String(), nil
}
