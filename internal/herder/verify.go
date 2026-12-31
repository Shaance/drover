package herder

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"unicode/utf8"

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

// checkOutputCap bounds one failing check's output tail carried on the
// receipt, in bytes.
const checkOutputCap = 1024

// boundCheckOutput returns the last checkOutputCap bytes of s's trimmed
// output without cutting a UTF-8 rune. Passing checks never call it: their
// Output stays empty so their JSON stays byte-identical.
func boundCheckOutput(s string) string {
	s = strings.TrimSpace(s)
	if len(s) <= checkOutputCap {
		return s
	}
	cut := len(s) - checkOutputCap
	for cut < len(s) && !utf8.RuneStart(s[cut]) {
		cut++
	}
	return s[cut:]
}

// receiptOf builds the engine receipt from a stored verification.
func receiptOf(v verification) engine.VerifyReceipt {
	r := engine.VerifyReceipt{Verdict: v.Verdict, ScopeOK: scopeOK(v)}
	for _, c := range userChecks(v) {
		passed := c.ExitCode != nil && *c.ExitCode == 0
		cr := engine.CheckResult{
			Cmd:      c.Command,
			ExitCode: c.ExitCode,
			Passed:   passed,
		}
		if !passed {
			cr.Output = boundCheckOutput(c.Output)
		}
		r.Checks = append(r.Checks, cr)
	}
	return r
}

// withinPaths reports whether f sits under one of the allowed path prefixes
// under literal component-boundary matching: "src" covers "src" and
// "src/a.go", never "src2/a.go". Globs are never applied here — the paths
// were already validated as literal prefixes.
func withinPaths(f string, paths []string) bool {
	for _, p := range paths {
		if f == p || strings.HasPrefix(f, p+"/") {
			return true
		}
	}
	return false
}

// outOfScopeFiles returns the changed files matching no allowed path prefix,
// sorted. It is the explicit diagnostic behind a failed scope row, computed
// only from a fresh authoritative herder changed_files list; ignore_globs are
// deliberately NOT applied, because herder already filtered untracked
// ignored artifacts and intentionally keeps tracked scope violations.
func outOfScopeFiles(changed, paths []string) []string {
	var out []string
	for _, f := range changed {
		if !withinPaths(f, paths) {
			out = append(out, f)
		}
	}
	slices.Sort(out)
	return out
}

// outOfScopeCap is how many out-of-scope paths the verify_failed error names
// before collapsing the rest into "+N more".
const outOfScopeCap = 5

// verifyFailedError renders the verify_failed error with the actionable cause
// first, so a 60-char compact status row shows the real reason before the
// run reference.
func verifyFailedError(runID string, receipt engine.VerifyReceipt, authoritative bool) string {
	return fmt.Sprintf("%s (herder verify %s)", verifyFailedCause(receipt, authoritative), runID)
}

// verifyFailedCause names why verification failed: the out-of-scope files,
// the empty-diff refusal, the failing check commands, or the verdict.
func verifyFailedCause(receipt engine.VerifyReceipt, authoritative bool) string {
	if len(receipt.OutOfScope) > 0 {
		files := receipt.OutOfScope
		capped := strings.Join(files[:min(len(files), outOfScopeCap)], ", ")
		if len(files) > outOfScopeCap {
			capped += fmt.Sprintf(" (+%d more)", len(files)-outOfScopeCap)
		}
		return "out of scope: " + capped
	}
	if authoritative && !receipt.ScopeOK && len(receipt.ChangedFiles) == 0 {
		return "no changes under allowed paths"
	}
	var failing []string
	for _, c := range receipt.Checks {
		if !c.Passed {
			failing = append(failing, fmt.Sprintf("%s (%s)", c.Cmd, exitStatusText(c.ExitCode)))
		}
	}
	if len(failing) > 0 {
		return "check failed: " + strings.Join(failing, ", ")
	}
	if !receipt.ScopeOK {
		return "scope check failed"
	}
	return fmt.Sprintf("verdict %q (scope ok: %v)", receipt.Verdict, receipt.ScopeOK)
}

// exitStatusText renders one check's exit status: "exit N" or "killed" when
// the command died without an exit code.
func exitStatusText(code *int) string {
	if code == nil {
		return "killed"
	}
	return fmt.Sprintf("exit %d", *code)
}

// repairOutputCap bounds one failing check's output carried to the repair
// brief, in bytes.
const repairOutputCap = 4096

// boundRepairOutput caps one check's output at repairOutputCap bytes without
// cutting a UTF-8 rune, marking a cut output so the writer knows more was
// elided.
func boundRepairOutput(s string) string {
	if len(s) <= repairOutputCap {
		return s
	}
	const marker = "\n[output truncated]\n"
	cut := repairOutputCap - len(marker)
	for cut > 0 && !utf8.RuneStart(s[cut]) {
		cut--
	}
	return s[:cut] + marker
}

// directRepairOutput renders the failing user checks' command, exit status
// and bounded output for the repair delta brief. Empty when no user check
// failed.
func directRepairOutput(v verification) string {
	var sb strings.Builder
	for _, c := range userChecks(v) {
		if c.ExitCode != nil && *c.ExitCode == 0 {
			continue
		}
		if sb.Len() > 0 {
			sb.WriteString("\n")
		}
		sb.WriteString("$ ")
		sb.WriteString(c.Command)
		sb.WriteString("\n")
		sb.WriteString(exitStatusText(c.ExitCode))
		sb.WriteString("\n")
		sb.WriteString(boundRepairOutput(c.Output))
	}
	return sb.String()
}

// verifyWording is what the two verify callers differ on: the error wording
// (a direct call reopens the attempt, a reverify refuses), whether the verify
// reply must still name the worktree the status reply did, and whether a
// top-level data.verification naming another attempt fails closed before the
// scan.
type verifyWording struct {
	reopen         string // "; the attempt stays open" or "; cannot reverify"
	turnRef        string // "this attempt's turn" or "this run's attempt"
	requested      string // "this call requested" or "requested"
	checkReplyRepo bool
	topRowCheck    bool
}

var (
	directVerifyWording = verifyWording{reopen: "the attempt stays open", turnRef: "this attempt's turn", requested: "this call requested", topRowCheck: true}
	reverifyWording     = verifyWording{reopen: "cannot reverify", turnRef: "this run's attempt", requested: "requested", checkReplyRepo: true}
)

// verifyStageInput is one gated verify's inputs: the run, the contract to
// verify, the pre-verify verification count, the record path the verify
// process writes its PGID to, and the worktree a reverify reply must name.
type verifyStageInput struct {
	runID, recordPath string
	spec              engine.DirectSpec
	worktree          string // the worktree a verify reply must name, checked when wording asks
	turn, prevCount   int
	wording           verifyWording
}

// verifyStage runs the gated herder verify both callers share: herder's verify
// args from spec, the bounded process, the decoded reply, and the verification
// validated into a verifiedTurn whose check list is exactly spec's.
// errVerifyTimeout is the caller's to settle; any other error leaves the
// attempt open.
func (b *Backend) verifyStage(ctx context.Context, in verifyStageInput) (verification, runReply, error) {
	args := []string{in.runID}
	for _, p := range in.spec.Paths() {
		args = append(args, "--path", p)
	}
	for _, c := range in.spec.Checks() {
		args = append(args, "--check", c)
	}
	for _, g := range in.spec.IgnoreGlobs() {
		args = append(args, "--ignore-glob", g)
	}
	// NO --repo flag: drover omits it and validates data.run.source_repo
	// from the reply instead. cli.rs:185 declares `requires = "accept_with"`
	// on verify's --repo, but the built 0.14.0 binary does not enforce it
	// (verified against the installed binary and a fresh build of a6322dc) —
	// --repo would silently scope the lookup, so the reply validation is the
	// real guard. NO --timeout flag either: runVerifyProcess already bounds
	// the verify by b.verifyDeadline() and kills its process group, so a
	// second herder-side timeout only duplicates that bound.
	out, verr := b.runVerifyProcess(ctx, in.recordPath, in.runID, args...)
	if errors.Is(verr, errVerifyTimeout) {
		return verification{}, runReply{}, errVerifyTimeout
	}
	if verr != nil && !errors.Is(verr, errVerifyExit) {
		// Cancelled context or a start failure: the attempt stays open.
		return verification{}, runReply{}, verr
	}
	env, perr := parseEnvelope(out)
	if perr != nil {
		return verification{}, runReply{}, fmt.Errorf("herder verify %s: %w", in.runID, perr)
	}
	var reply runReply
	if derr := observerData(env, verr, "verify", in.runID, &reply); derr != nil {
		return verification{}, runReply{}, derr
	}
	msg := reply.Message
	if msg == "" {
		msg = env.Error
	}
	if err := b.checkDirectRun(opVerify, in.runID, "", in.turn, reply.Run, msg); err != nil {
		return verification{}, runReply{}, err
	}
	// The verify reply must still name the same worktree the status reply did
	// (an absent repo field on an older herder leaves the status path's own
	// check as the guard).
	if in.wording.checkReplyRepo && reply.Run.Repo != "" && reply.Run.Repo != in.worktree {
		return verification{}, runReply{}, fmt.Errorf("herder verify %s names worktree %s, want %s; refusing (fail closed)", in.runID, reply.Run.Repo, in.worktree)
	}
	// Herder PR A carries the fresh verification as top-level data.verification;
	// prefer it, validating the same row shape the scanned path checks. Herder
	// 0.14.0 omits it and the scan answers. PR #60's VerifySummary always
	// serializes attempt, so a top-level verification naming a different turn
	// is an explicit mismatch, never a fall-through to the scan.
	w := in.wording
	var v verification
	if reply.Verification != nil {
		if w.topRowCheck && reply.Verification.Attempt != in.turn {
			return verification{}, runReply{}, fmt.Errorf("herder verify %s returned a verification for attempt %d, want %s %d; %s",
				in.runID, reply.Verification.Attempt, w.turnRef, in.turn, w.reopen)
		}
		v = *reply.Verification
	} else {
		if len(reply.Run.Verifications) <= in.prevCount {
			return verification{}, runReply{}, fmt.Errorf("herder verify %s appended no fresh verification (have %d, want more than %d); %s",
				in.runID, len(reply.Run.Verifications), in.prevCount, w.reopen)
		}
		v = reply.Run.Verifications[len(reply.Run.Verifications)-1]
	}
	if v.Attempt != in.turn {
		return verification{}, runReply{}, fmt.Errorf("herder verify %s recorded attempt %d, want %s %d; %s", in.runID, v.Attempt, w.turnRef, in.turn, w.reopen)
	}
	if !checksMatch(v, in.spec.Checks()) {
		return verification{}, runReply{}, fmt.Errorf("herder verify %s recorded different check commands than %s; %s", in.runID, w.requested, w.reopen)
	}
	return v, reply, nil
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
			// spend when the reply carries none (Herder 0.14.0). A launch
			// recovering a /retry<k> turn reads the summed spend so prior
			// turns are not overwritten by the recovered turn's delta.
			usage := attemptUsageFor(launch, st.Run.AttemptUsage, turn)
			if usage == nil {
				usage = writerUsage
			}
			out, err := b.settleVerified(ctx, call, runID, worktree, text, v, usage, nil)
			out.Turn = turn
			return out, err
		}
	}
	recordPath := filepath.Join(VerifyPGIDDir(b.cfg.RunDir), fmt.Sprintf("%s-%d-t%d.json", key16(call.Key), call.Attempt, turn))
	v, reply, verr := b.verifyStage(ctx, verifyStageInput{
		runID: runID, worktree: worktree, recordPath: recordPath, spec: call.Direct,
		turn: turn, prevCount: prevCount, wording: directVerifyWording,
	})
	if errors.Is(verr, errVerifyTimeout) {
		// Deadline expiry with the parent alive: the pin is verified, then
		// the attempt settles verify_failed (terminal, never retried).
		if err := b.checkPin(ctx); err != nil {
			return engine.DirectOutcome{}, fmt.Errorf("checkout pin: %w", err)
		}
		out := engine.DirectVerifyFailed(text, runID, worktree, engine.VerifyReceipt{Verdict: "timeout"},
			fmt.Sprintf("herder verify %s exceeded the %s verify deadline", runID, b.verifyDeadline())).WithUsage(writerUsage)
		out.Turn = turn
		return out, nil
	}
	if verr != nil {
		return engine.DirectOutcome{}, verr
	}
	// The verify reply's own attempt_usage (PR B) wins over the writer turn's
	// report-time spend; either may be absent (Herder 0.14.0). A launch
	// recovering a /retry<k> turn reads the summed spend.
	usage := attemptUsageFor(launch, reply.Run.AttemptUsage, turn)
	if usage == nil {
		usage = writerUsage
	}
	settled, err := b.settleVerified(ctx, call, runID, worktree, text, v, usage, reply.ChangedFiles)
	settled.Turn = turn
	return settled, err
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
	receipt, err := verifiedReceipt(ctx, call.Direct, runID, worktree, v, changed)
	if err != nil {
		return engine.DirectOutcome{}, err
	}
	if err := b.checkPin(ctx); err != nil {
		return engine.DirectOutcome{}, fmt.Errorf("checkout pin: %w", err)
	}
	if v.Verdict == "pass" && receipt.ScopeOK {
		return engine.DirectOK(text, runID, worktree, receipt).WithUsage(usage), nil
	}
	out := engine.DirectVerifyFailed(text, runID, worktree, receipt,
		verifyFailedError(runID, receipt, changed != nil)).WithUsage(usage)
	// The failing checks' bounded output rides on the outcome for the repair
	// delta brief only; it is never persisted in journal.jsonl.
	out.RepairOutput = directRepairOutput(v)
	return out, nil
}

// verifiedReceipt builds the engine receipt for one stored verification of
// spec's worktree. changed_files prefers the verify reply's top-level
// data.changed_files (Herder PR A) when present, an explicit empty list
// included, and falls back to the read-only local checkout computation on
// Herder 0.14.0. out_of_scope exists only when a fresh authoritative
// changed_files proves the scope row failed: a historical or 0.14.0 receipt
// leaves it nil. TreeOID is minted ONLY on a fresh verification pass where
// the reply carried authoritative changed_files (changed != nil) AND the
// post-verify live LandChangedFiles still matches the verified set, catching
// any out-of-scope file a check generated. Reattached historical
// verifications and the Herder 0.14.0 fallback (changed == nil) leave TreeOID
// empty so drover land fails closed and runs fresh combined verification.
//
// Shared by settleVerified (which then checks the main-checkout pin) and
// Reverify (which never does, because post-run recovery may run after other
// packets landed onto the repo), so the receipt rules live in one place.
func verifiedReceipt(ctx context.Context, spec engine.DirectSpec, runID, worktree string, v verification, changed *[]string) (engine.VerifyReceipt, error) {
	receipt := receiptOf(v)
	if changed != nil {
		receipt.ChangedFiles = *changed
		if !receipt.ScopeOK {
			receipt.OutOfScope = outOfScopeFiles(receipt.ChangedFiles, spec.Paths())
		}
	} else {
		local, err := checkout.ChangedFiles(ctx, worktree, spec.BaseSHA())
		if err != nil {
			return engine.VerifyReceipt{}, err
		}
		receipt.ChangedFiles = local
	}
	if changed != nil && v.Verdict == "pass" && receipt.ScopeOK && worktree != "" && len(receipt.ChangedFiles) > 0 {
		live, err := checkout.LandChangedFiles(ctx, worktree, spec.BaseSHA())
		expected := slices.Clone(receipt.ChangedFiles)
		slices.Sort(expected)
		if err == nil && slices.Equal(live, expected) {
			if tree, _, err := checkout.Snapshot(ctx, checkout.LandPacket{
				ID: runID, Worktree: worktree, BaseSHA: spec.BaseSHA(), ChangedFiles: receipt.ChangedFiles,
			}); err == nil {
				receipt.TreeOID = tree
			}
		}
	}
	return receipt, nil
}

// checkWorktreePath fails closed unless wt is the absolute path of an
// existing, real directory that is a managed herder worktree: herder verify
// runs checks inside it, so the post-run target must be a real worktree the
// operator can inspect and never a symlink (whose resolution could redirect a
// verification, and whose checks, into the source checkout or anywhere else).
//
// The final component is checked with Lstat — a symlink there is refused even
// when it points at a directory — and the resolved path is then compared
// against the configured source repo: verifying inside the source checkout is
// never legitimate. When the configured state directory has the herder layout
// the resolved path must also sit under <stateDir>/worktrees, so a path
// outside the managed root cannot be reached through an intermediate symlink.
func (b *Backend) checkWorktreePath(wt string) error {
	if wt == "" {
		return fmt.Errorf("run records no worktree path; refusing (fail closed)")
	}
	if !filepath.IsAbs(wt) {
		return fmt.Errorf("worktree path %q is not absolute; refusing (fail closed)", wt)
	}
	fi, err := os.Lstat(wt)
	if err != nil {
		return fmt.Errorf("worktree %s: %w", wt, err)
	}
	if fi.Mode()&os.ModeSymlink != 0 {
		return fmt.Errorf("worktree %s is a symlink; refusing (fail closed)", wt)
	}
	if !fi.IsDir() {
		return fmt.Errorf("worktree %s is not a directory", wt)
	}
	evalWT, err := filepath.EvalSymlinks(wt)
	if err != nil {
		return fmt.Errorf("worktree %s: %w", wt, err)
	}
	evalRepo, err := filepath.EvalSymlinks(b.cfg.Repo)
	if err != nil {
		return fmt.Errorf("source repo %s: %w", b.cfg.Repo, err)
	}
	if evalWT == evalRepo {
		return fmt.Errorf("worktree %s resolves to the source checkout %s; refusing to verify inside it (fail closed)", wt, evalRepo)
	}
	if b.cfg.StateDir != "" {
		evalState, err := filepath.EvalSymlinks(b.cfg.StateDir)
		if err != nil {
			return fmt.Errorf("herder state dir %s: %w", b.cfg.StateDir, err)
		}
		root := filepath.Join(evalState, "worktrees")
		// The managed root itself is no worktree: a path must be a strict
		// child directory of <stateDir>/worktrees.
		if rel, err := filepath.Rel(root, evalWT); err != nil || rel == "." || rel == ".." ||
			strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
			return fmt.Errorf("worktree %s is outside the managed worktree root %s; refusing (fail closed)", evalWT, root)
		}
	}
	return nil
}

// Reverify runs a fresh post-run herder verify against an inactive, terminal
// managed-worktree run (e.g. a verify_failed or stopped/failed packet),
// returning the confirmed worktree path, fresh VerifyReceipt (with TreeOID
// when passing and authoritative changed_files match live LandChangedFiles),
// and whether the verification passed. It never checks the main-checkout pin
// (post-run recovery may run after other packets landed onto the repo), and
// fails closed if the worker is still live, if the run's source repo or
// worktree disagrees, or if herder returns a mismatched check list.
func (b *Backend) Reverify(ctx context.Context, runID string, spec engine.DirectSpec) (worktree string, receipt engine.VerifyReceipt, passed bool, err error) {
	// The verify semaphore serializes herder verify behind the verify cap;
	// no other lock is taken here, so it cannot deadlock.
	select {
	case b.verifySem <- struct{}{}:
		defer func() { <-b.verifySem }()
	case <-ctx.Done():
		return "", engine.VerifyReceipt{}, false, ctx.Err()
	}
	var st directStatusData
	if err := b.observe(ctx, opStatus, runID, &st); err != nil {
		return "", engine.VerifyReceipt{}, false, err
	}
	if st.Outcome == "not_found" || st.Run.ID == "" {
		return "", engine.VerifyReceipt{}, false, fmt.Errorf("herder status %s: no run in the reply; cannot reverify", runID)
	}
	if err := b.checkSourceRepo(st.Run.SourceRepo); err != nil {
		return "", engine.VerifyReceipt{}, false, err
	}
	// A live or unresolved worker may still mutate its worktree: only a
	// terminal inactive run may be re-verified post-run.
	switch state := st.Observation.State; state {
	case "finished", "stopped", "failed":
	default:
		return "", engine.VerifyReceipt{}, false, fmt.Errorf("herder run %s is %q; reverify requires a terminal inactive run (finished, stopped or failed)", runID, state)
	}
	if !st.Run.WorktreeManaged || st.Run.Repo == "" {
		return "", engine.VerifyReceipt{}, false, fmt.Errorf("herder run %s records no managed worktree; cannot reverify", runID)
	}
	worktree = st.Run.Repo
	if err := b.checkWorktreePath(worktree); err != nil {
		return "", engine.VerifyReceipt{}, false, fmt.Errorf("herder run %s: %w", runID, err)
	}
	turn := st.Run.Attempt
	if turn < 1 {
		return "", engine.VerifyReceipt{}, false, fmt.Errorf("herder run %s records attempt %d; cannot reverify", runID, turn)
	}
	prevCount := len(st.Run.Verifications)
	// Bound the worktree content BEFORE herder verify runs: the receipt's
	// TreeOID is minted from the post-verify live worktree, so without a
	// pre-verify snapshot a check command that edits an already-changed file
	// would certify bytes no check ever saw.
	preFiles, lerr := checkout.LandChangedFiles(ctx, worktree, spec.BaseSHA())
	if lerr != nil {
		return "", engine.VerifyReceipt{}, false, lerr
	}
	preTree := ""
	if len(preFiles) > 0 {
		tree, _, serr := checkout.Snapshot(ctx, checkout.LandPacket{
			ID: runID, Worktree: worktree, BaseSHA: spec.BaseSHA(), ChangedFiles: preFiles,
		})
		if serr != nil {
			return "", engine.VerifyReceipt{}, false, serr
		}
		preTree = tree
	}
	recordPath := filepath.Join(VerifyPGIDDir(b.cfg.RunDir), fmt.Sprintf("reverify-%s-t%d.json", key16(runID), turn))
	v, reply, verr := b.verifyStage(ctx, verifyStageInput{
		runID: runID, worktree: worktree, recordPath: recordPath, spec: spec,
		turn: turn, prevCount: prevCount, wording: reverifyWording,
	})
	if errors.Is(verr, errVerifyTimeout) {
		return "", engine.VerifyReceipt{}, false, fmt.Errorf("herder verify %s exceeded the %s verify deadline", runID, b.verifyDeadline())
	}
	if verr != nil {
		return "", engine.VerifyReceipt{}, false, verr
	}
	receipt, rerr := verifiedReceipt(ctx, spec, runID, worktree, v, reply.ChangedFiles)
	if rerr != nil {
		return "", engine.VerifyReceipt{}, false, rerr
	}
	// A passing, in-scope verify over non-empty changes must bind the exact
	// verified content: without an authoritative changed_files list the live
	// worktree cannot be proven to match what herder verified, so fail closed
	// rather than hand drover land an unbound receipt.
	if v.Verdict == "pass" && receipt.ScopeOK && len(receipt.ChangedFiles) > 0 && receipt.TreeOID == "" {
		return "", engine.VerifyReceipt{}, false, fmt.Errorf("herder verify %s passed with %d changed file(s) but authoritative post-verify tree verification could not be established (herder returned no authoritative changed_files, or live worktree files drifted after verify); refusing",
			runID, len(receipt.ChangedFiles))
	}
	// A check command must not change what is being certified: the verified
	// file set must be exactly the set the worktree held before herder verify
	// ran (including when a check removes every previously changed file), and
	// the minted TreeOID must match preTree. Any difference means a check
	// mutated the deliverable mid-verify, so refuse to certify those bytes.
	if v.Verdict == "pass" && receipt.ScopeOK {
		expected := slices.Clone(receipt.ChangedFiles)
		slices.Sort(expected)
		if !slices.Equal(preFiles, expected) || receipt.TreeOID != preTree {
			return "", engine.VerifyReceipt{}, false, fmt.Errorf("herder verify %s: worktree content changed while herder verify ran; refusing to certify modified bytes", runID)
		}
	}
	return worktree, receipt, v.Verdict == "pass" && receipt.ScopeOK, nil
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
