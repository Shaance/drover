package herder

import (
	"context"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/Shaance/drover/internal/engine"
	"github.com/Shaance/drover/internal/herdertest"
)

// TestWithinPathsAndOutOfScope: the literal path prefix matcher never lets
// "src" match "src2/..." (component boundaries only, no glob ever applied),
// and out_of_scope names only the changed files outside every prefix.
func TestWithinPathsAndOutOfScope(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		file string
		want bool
	}{
		{"src", true},
		{"src/a.go", true},
		{"src/a/b.go", true},
		{"src2/a.go", false},
		{"srcx", false},
		{"other/src/a.go", false},
	} {
		if got := withinPaths(tc.file, []string{"src"}); got != tc.want {
			t.Errorf("withinPaths(%q, [src]) = %v, want %v", tc.file, got, tc.want)
		}
	}
	got := outOfScopeFiles([]string{"src/a.go", "src2/b.go", "docs/c.md", "src/z.go"}, []string{"src"})
	if want := []string{"docs/c.md", "src2/b.go"}; !slices.Equal(got, want) {
		t.Errorf("out_of_scope = %v, want %v", got, want)
	}
}

// TestVerifyFailedCauseAndCap: the cause-first error text names out-of-scope
// files (capped at 5 with +N more), the empty-diff refusal (authoritative
// only), or the failing check commands; the "(herder verify <id>)" suffix
// comes last so a 60-char compact row shows the real cause.
func TestVerifyFailedCauseAndCap(t *testing.T) {
	t.Parallel()

	one := 1
	many := []string{"a.txt", "b.txt", "c.txt", "d.txt", "e.txt", "f.txt", "g.txt"}
	for _, tc := range []struct {
		name          string
		receipt       engine.VerifyReceipt
		authoritative bool
		want          string
	}{
		{
			name:          "out-of-scope capped at five",
			receipt:       engine.VerifyReceipt{Verdict: "fail", OutOfScope: many, ChangedFiles: many},
			authoritative: true,
			want:          "out of scope: a.txt, b.txt, c.txt, d.txt, e.txt (+2 more)",
		},
		{
			name:          "empty diff with scope_ok false",
			receipt:       engine.VerifyReceipt{Verdict: "fail", ScopeOK: false},
			authoritative: true,
			want:          "no changes under allowed paths",
		},
		{
			name:          "historical empty diff is not authoritative",
			receipt:       engine.VerifyReceipt{Verdict: "fail", ScopeOK: false},
			authoritative: false,
			want:          "scope check failed",
		},
		{
			name:          "single out-of-scope file fits the compact row",
			receipt:       engine.VerifyReceipt{Verdict: "fail", OutOfScope: []string{"docs/x.md"}, ChangedFiles: []string{"docs/x.md"}},
			authoritative: true,
			want:          "out of scope: docs/x.md",
		},
		{
			name: "failing checks with exit and killed",
			receipt: engine.VerifyReceipt{Verdict: "fail", ScopeOK: true, Checks: []engine.CheckResult{
				{Cmd: "go test", ExitCode: &one, Passed: false},
				{Cmd: "go build", ExitCode: nil, Passed: false},
				{Cmd: "true", ExitCode: &one, Passed: true},
			}},
			authoritative: true,
			want:          "check failed: go test (exit 1), go build (killed)",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := verifyFailedError("stub-0001", tc.receipt, tc.authoritative)
			if !strings.HasPrefix(got, tc.want) {
				t.Errorf("error = %q, want prefix %q", got, tc.want)
			}
			if !strings.HasSuffix(got, "(herder verify stub-0001)") {
				t.Errorf("error = %q, want the run ref last", got)
			}
			if len(tc.receipt.OutOfScope) == 1 && len(got) > 60 {
				t.Errorf("error = %q (%d chars), want <= 60 so the compact row shows the cause", got, len(got))
			}
		})
	}
}

// TestRunDirectOutOfScopeTrackedIgnoredFile: a TRACKED file matching
// ignore_globs is still a scope violation in herder (ignores only filter
// untracked artifacts), and drover reports it in out_of_scope instead of
// re-applying the ignore list in Go.
func TestRunDirectOutOfScopeTrackedIgnoredFile(t *testing.T) {
	t.Parallel()

	repo, _ := newDirectRepo(t)
	if err := os.MkdirAll(filepath.Join(repo, "other"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(repo, "other", "tracked.tmp"), []byte("v1\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	runGit(t, repo, "add", "other/tracked.tmp")
	runGit(t, repo, "commit", "-qm", "track ignored file")
	head := runGit(t, repo, "rev-parse", "HEAD")

	spec, err := engine.NewDirectSpec(head, []string{"src"}, []string{"true"}, []string{"*.tmp"}, false)
	if err != nil {
		t.Fatalf("NewDirectSpec: %v", err)
	}
	changed := []string{"other/tracked.tmp", "src/new.txt"}
	sc := herdertest.Scenario{Rules: []herdertest.Rule{
		{Cmd: "dispatch", WorktreeEdits: []herdertest.FileEdit{
			{Path: "src/new.txt", Content: "hello\n"},
			{Path: "other/tracked.tmp", Content: "v2\n"},
		}},
		{Cmd: "wait", SetState: "finished", ChangedFiles: &changed},
	}}
	b, _, _ := newDirectBackend(t, repo, head, sc, nil, 0)
	call := directCall(t, head, 1, "true")
	call.Direct = spec
	out, err := b.RunDirect(context.Background(), call)
	if err != nil {
		t.Fatalf("RunDirect: %v", err)
	}
	if out.Status() != engine.StatusVerifyFailed {
		t.Fatalf("status = %s, want verify_failed (error %q)", out.Status(), out.Error)
	}
	if out.Verify().ScopeOK {
		t.Fatalf("scope_ok = true, want the tracked ignored file to violate scope")
	}
	if !slices.Contains(out.Verify().OutOfScope, "other/tracked.tmp") {
		t.Errorf("out_of_scope = %v, want other/tracked.tmp (never filtered by ignore_globs)", out.Verify().OutOfScope)
	}
	if strings.Contains(strings.Join(out.Verify().OutOfScope, ","), "src/new.txt") {
		t.Errorf("out_of_scope = %v, want only the files outside src", out.Verify().OutOfScope)
	}
	if !strings.HasPrefix(out.Error, "out of scope: other/tracked.tmp") {
		t.Errorf("error = %q, want the cause first", out.Error)
	}
}

// TestRunDirectScopeDiagnostics: the two remaining scope shapes — an empty
// authoritative changed_files list reports "no changes under allowed paths",
// and the 0.14.0 fallback (changed == nil) computes changed files locally and
// leaves out_of_scope nil. An untracked ignored artifact is already dropped
// by herder's scope row, so it never reaches out_of_scope either way.
func TestRunDirectScopeDiagnostics(t *testing.T) {
	t.Parallel()

	t.Run("empty diff reports no changes", func(t *testing.T) {
		t.Parallel()

		repo, head := newDirectRepo(t)
		empty := []string{}
		sc := herdertest.Scenario{Rules: []herdertest.Rule{
			{Cmd: "dispatch"},
			{Cmd: "wait", SetState: "finished"},
			{Cmd: "verify", ChangedFiles: &empty},
		}}
		b, _, _ := newDirectBackend(t, repo, head, sc, nil, 0)
		out, err := b.RunDirect(context.Background(), directCall(t, head, 1, "true"))
		if err != nil {
			t.Fatalf("RunDirect: %v", err)
		}
		if out.Status() != engine.StatusVerifyFailed || out.Verify().ScopeOK || len(out.Verify().OutOfScope) != 0 {
			t.Fatalf("outcome = %+v, want verify_failed with scope_ok false and no out_of_scope", out)
		}
		if !strings.HasPrefix(out.Error, "no changes under allowed paths") {
			t.Errorf("error = %q, want the no-changes cause first", out.Error)
		}
	})

	t.Run("historical fallback omits out_of_scope", func(t *testing.T) {
		t.Parallel()

		repo, head := newDirectRepo(t)
		sc := herdertest.Scenario{Rules: []herdertest.Rule{
			{Cmd: "dispatch", WorktreeEdits: []herdertest.FileEdit{{Path: "other/evil.txt", Content: "no\n"}}},
			{Cmd: "wait", SetState: "finished"},
		}}
		b, _, _ := newDirectBackend(t, repo, head, sc, nil, 0)
		out, err := b.RunDirect(context.Background(), directCall(t, head, 1, "true"))
		if err != nil {
			t.Fatalf("RunDirect: %v", err)
		}
		if out.Status() != engine.StatusVerifyFailed || out.Verify().ScopeOK {
			t.Fatalf("outcome = %+v, want verify_failed with scope_ok false", out)
		}
		if len(out.Verify().OutOfScope) != 0 {
			t.Errorf("out_of_scope = %v, want nil on a historical (changed == nil) fallback", out.Verify().OutOfScope)
		}
		if !slices.Contains(out.Verify().ChangedFiles, "other/evil.txt") {
			t.Errorf("changed_files = %v, want the local checkout computation", out.Verify().ChangedFiles)
		}
	})

	t.Run("untracked ignored artifact never reaches out_of_scope", func(t *testing.T) {
		t.Parallel()

		repo, head := newDirectRepo(t)
		spec, err := engine.NewDirectSpec(head, []string{"src"}, []string{"true"}, []string{"*.tmp"}, false)
		if err != nil {
			t.Fatalf("NewDirectSpec: %v", err)
		}
		sc := herdertest.Scenario{Rules: []herdertest.Rule{
			{Cmd: "dispatch", WorktreeEdits: []herdertest.FileEdit{
				{Path: "src/new.txt", Content: "hello\n"},
				// An UNTRACKED ignored artifact outside the allowed path: herder
				// filters it, so it never becomes a scope violation.
				{Path: "other/junk.tmp", Content: "junk\n"},
			}},
			{Cmd: "wait", SetState: "finished"},
		}}
		b, _, _ := newDirectBackend(t, repo, head, sc, nil, 0)
		call := directCall(t, head, 1, "true")
		call.Direct = spec
		out, err := b.RunDirect(context.Background(), call)
		if err != nil {
			t.Fatalf("RunDirect: %v", err)
		}
		if out.Status() != engine.StatusOK {
			t.Fatalf("status = %s, want ok (error %q)", out.Status(), out.Error)
		}
		if len(out.Verify().OutOfScope) != 0 {
			t.Errorf("out_of_scope = %v, want empty: herder already dropped the untracked ignored artifact", out.Verify().OutOfScope)
		}
	})
}

// TestDirectRepairTransport drives one repair turn end to end: verify fails
// on turn 1, the repair resume mutates the worktree, turn 2 verifies pass and
// settles ok with a fresh tree OID. The turn-1 record and the delta brief are
// written before the resume is sent, the delta carries the failing check's
// command and exit, and the resume rides the /fix request ID.
func TestDirectRepairTransport(t *testing.T) {
	t.Parallel()

	changed := []string{"src/new.txt", "src/fix.txt"}
	head, b, stateDir, runDir := directRepairFixture(t, herdertest.Scenario{Rules: []herdertest.Rule{
		{Cmd: "dispatch", WorktreeEdits: []herdertest.FileEdit{{Path: "src/new.txt", Content: "hello\n"}}},
		{Cmd: "wait", SetState: "finished"},
		// The repair resume fixes the worktree so the check passes on turn 2,
		// carrying herder PR A's changed_files so turn 2 mints a fresh TreeOID.
		{Cmd: "resume", SetReport: "fixed it\n", ChangedFiles: &changed,
			WorktreeEdits: []herdertest.FileEdit{{Path: "src/fix.txt", Content: "fixed\n"}}},
	}})
	call := directCall(t, head, 1, "test -f src/fix.txt")
	out1, err := b.RunDirect(context.Background(), call)
	if err != nil {
		t.Fatalf("RunDirect: %v", err)
	}
	if out1.Status() != engine.StatusVerifyFailed || !out1.Verify().ScopeOK {
		t.Fatalf("turn 1 outcome = %+v, want verify_failed with scope_ok true", out1)
	}
	if len(out1.Verify().Checks) != 1 || out1.Verify().Checks[0].Passed {
		t.Fatalf("turn 1 checks = %+v, want one failing check", out1.Verify().Checks)
	}
	out2, err := b.CorrectDirect(context.Background(), call, out1, "check failed: test -f src/fix.txt (exit 1)")
	if err != nil {
		t.Fatalf("CorrectDirect: %v", err)
	}
	if out2.Status() != engine.StatusOK || out2.Verify() == nil || out2.Verify().TreeOID == "" {
		t.Fatalf("turn 2 outcome = %+v, want ok with a fresh TreeOID", out2)
	}
	if out2.Text != "fixed it\n" {
		t.Errorf("turn 2 text = %q, want the repair turn's report", out2.Text)
	}
	delta, err := os.ReadFile(filepath.Join(runDir, "briefs", key16(testKey)+"-1-fix.md"))
	if err != nil {
		t.Fatalf("reading the repair delta: %v", err)
	}
	for _, want := range []string{"test -f src/fix.txt", "exit 1", "- src", "Re-run these failing checks"} {
		if !strings.Contains(string(delta), want) {
			t.Errorf("repair delta missing %q:\n%s", want, delta)
		}
	}
	rec, ok, err := b.readDirectTurn1(call)
	if err != nil || !ok {
		t.Fatalf("readDirectTurn1 = (%v, %v), want the saved record", ok, err)
	}
	if rec.RunRef != out1.RunRef || rec.Worktree != out1.Worktree || rec.Verify.Verdict != "fail" {
		t.Errorf("turn-1 record = %+v, want the saved verify_failed outcome", rec)
	}
	resumes := 0
	for _, e := range herdertest.ReadLog(t, stateDir) {
		if e.Command() == "resume" {
			resumes++
			if !strings.HasSuffix(e.Flag("request-id"), "/fix") {
				t.Errorf("resume request ID = %q, want the /fix suffix", e.Flag("request-id"))
			}
		}
	}
	if resumes != 1 {
		t.Errorf("resume count = %d, want 1", resumes)
	}
	if n := countCommands(t, stateDir, "verify"); n != 2 {
		t.Errorf("verify count = %d, want 2 (one per turn; PGID records never collide)", n)
	}
}

// TestCorrectDirectRejections: a repair resume herder permanently rejects
// (exit 2, data null) fails fast with a Go error — no retry under the same
// request ID — and the turn-1 record stays on disk so the next run re-derives
// the same outcome. A repair turn whose WRITER fails settles failed, keeps
// the worktree for inspection, and never reuses the turn-1 verify receipt.
func TestCorrectDirectRejections(t *testing.T) {
	t.Parallel()

	t.Run("permanent resume rejection fast-fails", func(t *testing.T) {
		t.Parallel()

		repo, head := newDirectRepo(t)
		two := 2
		sc := herdertest.Scenario{Rules: []herdertest.Rule{
			{Cmd: "dispatch", WorktreeEdits: []herdertest.FileEdit{{Path: "src/new.txt", Content: "hello\n"}}},
			{Cmd: "wait", SetState: "finished"},
			{Cmd: "resume", Exit: &two, Envelope: json.RawMessage(`{"ok":false,"data":null,"error":"brief rejected"}`)},
		}}
		b, stateDir, runDir := newDirectBackend(t, repo, head, sc, nil, 0)
		call := directCall(t, head, 1, "false")
		out1, err := b.RunDirect(context.Background(), call)
		if err != nil {
			t.Fatalf("RunDirect: %v", err)
		}
		if out1.Status() != engine.StatusVerifyFailed {
			t.Fatalf("status = %s, want verify_failed", out1.Status())
		}
		if _, err := b.CorrectDirect(context.Background(), call, out1, "failed"); err == nil {
			t.Fatal("CorrectDirect error = nil, want the permanent rejection")
		}
		if n := countCommands(t, stateDir, "resume"); n != 1 {
			t.Errorf("resume ran %d times, want exactly 1 (no retry of a permanent rejection)", n)
		}
		if _, err := os.Stat(filepath.Join(runDir, "briefs", key16(testKey)+"-1-turn1.json")); err != nil {
			t.Errorf("turn-1 record missing after the rejected resume: %v", err)
		}
	})

	t.Run("failed turn-2 writer drops the receipt", func(t *testing.T) {
		t.Parallel()

		repo, head := newDirectRepo(t)
		sc := herdertest.Scenario{Rules: []herdertest.Rule{
			{Cmd: "dispatch", WorktreeEdits: []herdertest.FileEdit{{Path: "src/new.txt", Content: "hello\n"}}},
			{Cmd: "wait", Limit: 1, SetState: "finished"},
			{Cmd: "resume", WorktreeEdits: []herdertest.FileEdit{{Path: "src/mutated.txt", Content: "half\n"}}},
			{Cmd: "wait", Limit: 1, SetState: "stopped", SetReport: "gave up\n"},
		}}
		b, _, _ := newDirectBackend(t, repo, head, sc, nil, 0)
		call := directCall(t, head, 1, "false")
		out1, err := b.RunDirect(context.Background(), call)
		if err != nil {
			t.Fatalf("RunDirect: %v", err)
		}
		out2, err := b.CorrectDirect(context.Background(), call, out1, "failed")
		if err != nil {
			t.Fatalf("CorrectDirect: %v", err)
		}
		if out2.Status() != engine.StatusFailed {
			t.Fatalf("turn 2 status = %s, want failed", out2.Status())
		}
		if out2.Verify() != nil {
			t.Errorf("turn 2 failed outcome carries a verify receipt (%+v); it must never reuse turn 1's", out2.Verify())
		}
		if out2.Worktree == "" {
			t.Error("turn 2 failed outcome lost the worktree; operators need it for inspection")
		}
	})
}

// TestRunDirectReattachedAfterTurn1Record: a saved direct turn-1 record makes
// a re-attached RunDirect replay the saved verify_failed outcome with zero
// launches. The outcome is marked AlreadyCorrecting exactly when herder
// reserved the /fix turn for this request ID: a crash after the resume was
// accepted collects turn 2 without re-dispatching turn 1 or re-gating the
// budget, while a crash between the record write and the launch keeps
// AlreadyCorrecting false so admission still enforces the budget.
func TestRunDirectReattachedAfterTurn1Record(t *testing.T) {
	t.Parallel()

	t.Run("resume accepted marks AlreadyCorrecting", func(t *testing.T) {
		t.Parallel()

		repo, head := newDirectRepo(t)
		stateDir, runDir := t.TempDir(), t.TempDir()
		one := 1
		sc := herdertest.Scenario{Rules: []herdertest.Rule{
			{Cmd: "dispatch", WorktreeEdits: []herdertest.FileEdit{{Path: "src/new.txt", Content: "hello\n"}}},
			{Cmd: "wait", Limit: 1, SetState: "finished"},
			{Cmd: "resume", SetReport: "fixed\n", WorktreeEdits: []herdertest.FileEdit{{Path: "src/fix.txt", Content: "fixed\n"}}},
			// The post-resume wait fails once: the interruption leaves the
			// attempt open with the repair turn already launched.
			{Cmd: "wait", Limit: 1, Exit: &one, Envelope: json.RawMessage(`{"ok":false,"data":null,"error":"reply lost"}`)},
		}}
		b := newDirectBackendAt(t, repo, head, runDir, stateDir, sc, nil, 0)
		call := directCall(t, head, 1, "test -f src/fix.txt")
		out1, err := b.RunDirect(context.Background(), call)
		if err != nil {
			t.Fatalf("RunDirect: %v", err)
		}
		if out1.Status() != engine.StatusVerifyFailed {
			t.Fatalf("status = %s, want verify_failed", out1.Status())
		}
		if _, err := b.CorrectDirect(context.Background(), call, out1, "failed"); err == nil {
			t.Fatal("CorrectDirect error = nil, want the interrupted wait")
		}
		b2 := newDirectBackendAt(t, repo, head, runDir, stateDir, sc, nil, 0)
		re := call
		re.Reattached = true
		out2, err := b2.RunDirect(context.Background(), re)
		if err != nil {
			t.Fatalf("re-attached RunDirect: %v", err)
		}
		if out2.Status() != engine.StatusVerifyFailed || !out2.AlreadyCorrecting {
			t.Fatalf("re-attached outcome = %+v, want the saved verify_failed marked AlreadyCorrecting", out2)
		}
		if out2.RunRef != out1.RunRef || out2.Worktree != out1.Worktree {
			t.Errorf("re-attached outcome = %+v, want the saved run ref and worktree", out2)
		}
		if n := countCommands(t, stateDir, "dispatch"); n != 1 {
			t.Errorf("dispatches after re-attach = %d, want still 1", n)
		}
		if n := countCommands(t, stateDir, "verify"); n != 1 {
			t.Errorf("verifies after re-attach = %d, want still 1 (no re-verify on the saved record)", n)
		}
	})

	t.Run("resume never accepted keeps admission", func(t *testing.T) {
		t.Parallel()

		repo, head := newDirectRepo(t)
		sc := herdertest.Scenario{Rules: []herdertest.Rule{
			{Cmd: "dispatch", WorktreeEdits: []herdertest.FileEdit{{Path: "src/new.txt", Content: "hello\n"}}},
			{Cmd: "wait", SetState: "finished"},
		}}
		b, stateDir, runDir := newDirectBackend(t, repo, head, sc, nil, 0)
		call := directCall(t, head, 1, "false")
		out1, err := b.RunDirect(context.Background(), call)
		if err != nil {
			t.Fatalf("RunDirect: %v", err)
		}
		// Persist the turn-1 record without sending the resume (a crash
		// between the record write and the launch).
		if err := b.writeDirectTurn1(call, out1); err != nil {
			t.Fatalf("writeDirectTurn1: %v", err)
		}
		b2 := newDirectBackendAt(t, repo, head, runDir, stateDir, sc, nil, 0)
		re := call
		re.Reattached = true
		out2, err := b2.RunDirect(context.Background(), re)
		if err != nil {
			t.Fatalf("re-attached RunDirect: %v", err)
		}
		if out2.Status() != engine.StatusVerifyFailed {
			t.Fatalf("re-attached status = %s, want the saved verify_failed", out2.Status())
		}
		if out2.AlreadyCorrecting {
			t.Error("AlreadyCorrecting = true, want false: herder never reserved the /fix turn")
		}
	})
}

// directRepairFixture wires one direct repo and stub backend for a repair
// scenario, returning the repo base, backend, state dir and run dir.
func directRepairFixture(t *testing.T, sc herdertest.Scenario) (string, *Backend, string, string) {
	t.Helper()
	repo, head := newDirectRepo(t)
	stateDir, runDir := t.TempDir(), t.TempDir()
	return head, newDirectBackendAt(t, repo, head, runDir, stateDir, sc, nil, 0), stateDir, runDir
}

// runGit runs one git command in dir and returns trimmed stdout.
func runGit(t *testing.T, dir string, args ...string) string {
	t.Helper()
	cmd := exec.Command("git", append([]string{"-C", dir}, args...)...)
	cmd.Env = append(os.Environ(), "GIT_CONFIG_NOSYSTEM=1", "GIT_OPTIONAL_LOCKS=0")
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %s: %v\n%s", strings.Join(args, " "), err, out)
	}
	return strings.TrimSpace(string(out))
}

// TestReceiptOfBoundedFailingOutput: passing checks keep Output empty (their
// JSON stays byte-identical); failing checks carry the last 1 KiB of trimmed
// output, cut on a UTF-8 rune boundary.
func TestReceiptOfBoundedFailingOutput(t *testing.T) {
	t.Parallel()

	exit0, exit1 := 0, 1
	big := strings.Repeat("x", 2000) + "TAIL"
	v := verification{
		Verdict: "fail",
		Checks: []verifyCheck{
			{Command: scopeCheckCommand, ExitCode: &exit0},
			{Command: evidenceCheckCommand, ExitCode: &exit0},
			{Command: "go build ./...", ExitCode: &exit0, Output: "all good"},
			{Command: "go test ./...", ExitCode: &exit1, Output: "  " + big + "  "},
		},
	}
	r := receiptOf(v)
	if len(r.Checks) != 2 {
		t.Fatalf("checks = %d, want 2 user checks", len(r.Checks))
	}
	if r.Checks[0].Output != "" {
		t.Errorf("passing check Output = %q, want empty", r.Checks[0].Output)
	}
	got := r.Checks[1].Output
	if len(got) > checkOutputCap {
		t.Errorf("failing check Output len = %d, want <= %d", len(got), checkOutputCap)
	}
	if !strings.HasSuffix(got, "TAIL") {
		t.Errorf("failing check Output = %q..., want suffix TAIL", got[:min(len(got), 40)])
	}
	if strings.HasPrefix(got, " ") {
		t.Errorf("failing check Output not trimmed: %q", got[:20])
	}
	// A short failing output passes through trimmed and uncut.
	v.Checks[3].Output = "  short failure  "
	r = receiptOf(v)
	if r.Checks[1].Output != "short failure" {
		t.Errorf("short failing Output = %q, want %q", r.Checks[1].Output, "short failure")
	}
}
