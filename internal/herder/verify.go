package herder

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"

	"github.com/Shaance/drover/internal/checkout"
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
func receiptOf(v verification) engine.VerifyReceipt {
	r := engine.VerifyReceipt{Verdict: v.Verdict, ScopeOK: scopeOK(v)}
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
// the settlement. text is the writer's report text, kept on the outcome;
// writerUsage is the writer turn's reported spend (Herder PR B), nil when
// none was reported.
func (b *Backend) verifyDirect(ctx context.Context, call engine.DirectCall, launch launchReply, text string, writerUsage *engine.Usage) (engine.DirectOutcome, error) {
	runID, turn := launch.runID, launch.turn
	// The verify semaphore serializes herder verify behind the caller's cap
	// slot; the fixed acquire order (cap, then verify) cannot deadlock.
	select {
	case b.verifySem <- struct{}{}:
		defer func() { <-b.verifySem }()
	case <-ctx.Done():
		return engine.DirectOutcome{}, ctx.Err()
	}
	var st directStatusData
	if err := b.observe(ctx, opStatus, runID, &st); err != nil {
		return engine.DirectOutcome{}, err
	}
	if err := b.checkDirectRun(opStatus, runID, st.Outcome, turn, st.Run, ""); err != nil {
		return engine.DirectOutcome{}, err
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
		if v, ok := reusableVerification(st.Run.Verifications, turn, call.Direct.Checks(), worktree); ok {
			// Prefer the status reply's own attempt usage (PR B), matching
			// the fresh-verify path; fall back to the writer's report-time
			// spend when the reply carries none (Herder 0.14.0).
			usage := usageForTurn(st.Run.AttemptUsage, turn)
			if usage == nil {
				usage = writerUsage
			}
			return b.settleVerified(ctx, call, runID, worktree, text, v, usage, nil)
		}
	}
	verifyArgs := []string{runID}
	for _, p := range call.Direct.Paths() {
		verifyArgs = append(verifyArgs, "--path", p)
	}
	for _, c := range call.Direct.Checks() {
		verifyArgs = append(verifyArgs, "--check", c)
	}
	for _, g := range call.Direct.IgnoreGlobs() {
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
			return engine.DirectOutcome{}, fmt.Errorf("checkout pin: %w", err)
		}
		return engine.DirectVerifyFailed(text, runID, worktree, engine.VerifyReceipt{Verdict: "timeout"},
			fmt.Sprintf("herder verify %s exceeded the %s verify deadline", runID, b.verifyDeadline())).WithUsage(writerUsage), nil
	}
	if verr != nil && !errors.Is(verr, errVerifyExit) {
		// Cancelled context or a start failure: the attempt stays open.
		return engine.DirectOutcome{}, verr
	}
	env, perr := parseEnvelope(out)
	if perr != nil {
		return engine.DirectOutcome{}, fmt.Errorf("herder verify %s: %w", runID, perr)
	}
	var reply runReply
	if derr := observerData(env, verr, "verify", runID, &reply); derr != nil {
		return engine.DirectOutcome{}, derr
	}
	msg := reply.Message
	if msg == "" {
		msg = env.Error
	}
	if err := b.checkDirectRun(opVerify, runID, "", turn, reply.Run, msg); err != nil {
		return engine.DirectOutcome{}, err
	}
	// Herder PR A carries the fresh verification as top-level data.verification;
	// prefer it, validating the same row shape the scanned path checks.
	// Herder 0.14.0 omits it and the scan below answers. PR #60's
	// VerifySummary always serializes attempt, so a top-level verification
	// naming a different turn is an explicit mismatch: fail closed
	// immediately instead of falling through to the scan.
	var v verification
	if reply.Verification != nil {
		if reply.Verification.Attempt != turn {
			return engine.DirectOutcome{}, fmt.Errorf("herder verify %s returned a verification for attempt %d, want this attempt's turn %d; the attempt stays open", runID, reply.Verification.Attempt, turn)
		}
		v = *reply.Verification
	} else {
		if len(reply.Run.Verifications) <= prevCount {
			return engine.DirectOutcome{}, fmt.Errorf("herder verify %s appended no fresh verification (have %d, want more than %d); the attempt stays open",
				runID, len(reply.Run.Verifications), prevCount)
		}
		v = reply.Run.Verifications[len(reply.Run.Verifications)-1]
		if v.Attempt != turn {
			return engine.DirectOutcome{}, fmt.Errorf("herder verify %s recorded attempt %d, want this attempt's turn %d; the attempt stays open", runID, v.Attempt, turn)
		}
	}
	if !checksMatch(v, call.Direct.Checks()) {
		return engine.DirectOutcome{}, fmt.Errorf("herder verify %s recorded different check commands than this call requested; the attempt stays open", runID)
	}
	// The verify reply's own attempt_usage (PR B) wins over the writer
	// turn's report-time spend; either may be absent (Herder 0.14.0).
	usage := usageForTurn(reply.Run.AttemptUsage, turn)
	if usage == nil {
		usage = writerUsage
	}
	return b.settleVerified(ctx, call, runID, worktree, text, v, usage, reply.ChangedFiles)
}

// settleVerified computes changed_files — preferring the verify reply's
// top-level data.changed_files (Herder PR A) when present, an explicit empty
// list included, and falling back to the read-only local checkout computation
// on Herder 0.14.0 — then checks the main-checkout pin strictly before
// returning the settled outcome: ok iff the verdict is pass and the scope row
// passed, verify_failed otherwise. A pin drift is a Go error, never a settled
// ok. usage is the writer turn's reported spend, attached to the outcome.
//
// TreeOID is minted ONLY on a fresh verification pass where the reply carried
// authoritative changed_files (changed != nil) AND the post-verify live
// LandChangedFiles still matches the verified set, catching any out-of-scope
// file a check generated. Reattached historical verifications and the Herder
// 0.14.0 fallback (changed == nil) leave TreeOID empty so drover land fails
// closed and runs fresh combined verification.
func (b *Backend) settleVerified(ctx context.Context, call engine.DirectCall, runID, worktree, text string, v verification, usage *engine.Usage, changed *[]string) (engine.DirectOutcome, error) {
	receipt := receiptOf(v)
	if changed != nil {
		receipt.ChangedFiles = *changed
	} else {
		local, err := checkout.ChangedFiles(ctx, worktree, call.Direct.BaseSHA())
		if err != nil {
			return engine.DirectOutcome{}, err
		}
		receipt.ChangedFiles = local
	}
	if changed != nil && v.Verdict == "pass" && receipt.ScopeOK && worktree != "" && len(receipt.ChangedFiles) > 0 {
		live, err := checkout.LandChangedFiles(ctx, worktree, call.Direct.BaseSHA())
		expected := slices.Clone(receipt.ChangedFiles)
		slices.Sort(expected)
		if err == nil && slices.Equal(live, expected) {
			if tree, _, err := checkout.Snapshot(ctx, checkout.LandPacket{
				ID: runID, Worktree: worktree, BaseSHA: call.Direct.BaseSHA(), ChangedFiles: receipt.ChangedFiles,
			}); err == nil {
				receipt.TreeOID = tree
			}
		}
	}
	if err := b.checkPin(ctx); err != nil {
		return engine.DirectOutcome{}, fmt.Errorf("checkout pin: %w", err)
	}
	if v.Verdict == "pass" && receipt.ScopeOK {
		return engine.DirectOK(text, runID, worktree, receipt).WithUsage(usage), nil
	}
	return engine.DirectVerifyFailed(text, runID, worktree, receipt,
		fmt.Sprintf("herder verify %s settled verdict %q (scope ok: %v)", runID, v.Verdict, receipt.ScopeOK)).WithUsage(usage), nil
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

// checkDirectRun validates a direct run's identity in a status or verify
// reply: a run must come back, recorded against the configured source repo,
// naming this attempt's turn. Any failure is a Go error that leaves the
// attempt open. what is the reply's op (opStatus before the verify, opVerify
// after) and selects the error wording; outcome is the status reply's
// outcome, where not_found means no run came back; fallbackMsg is the verify
// reply's rejection message, shown when the verify returns no run.
func (b *Backend) checkDirectRun(what op, runID, outcome string, turn int, run runView, fallbackMsg string) error {
	if outcome == "not_found" || run.ID == "" {
		if what == opVerify {
			return fmt.Errorf("herder verify %s: no run in the reply: %s; the attempt stays open", runID, fallbackMsg)
		}
		return fmt.Errorf("herder status %s: no run in the reply before verify; the attempt stays open", runID)
	}
	if err := b.checkSourceRepo(run.SourceRepo); err != nil {
		return err
	}
	if run.Attempt != turn {
		if what == opVerify {
			return fmt.Errorf("herder verify %s reply records run attempt %d, want this attempt's turn %d; the attempt stays open", runID, run.Attempt, turn)
		}
		return fmt.Errorf("herder status %s records run attempt %d, want this attempt's turn %d; the attempt stays open", runID, run.Attempt, turn)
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
