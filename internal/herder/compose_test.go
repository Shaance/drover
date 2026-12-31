package herder

import (
	"context"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/Shaance/drover/internal/engine"
	"github.com/Shaance/drover/internal/herdertest"
)

// reviewArgv runs one review call against a fresh stub backend and returns
// the dispatch invocation's argv.
func reviewArgv(t *testing.T, call engine.Call) []string {
	t.Helper()
	b, stateDir, _ := newTestBackend(t, herdertest.Scenario{Rules: []herdertest.Rule{finishedWait(validReport)}}, nil)
	if out := mustRun(t, b, call); out.Status() != engine.StatusOK {
		t.Fatalf("status = %s, want ok (error %q)", out.Status(), out.Error)
	}
	for _, e := range herdertest.ReadLog(t, stateDir) {
		if e.Command() == "dispatch" {
			return e.Argv
		}
	}
	t.Fatal("no dispatch in the herder log")
	return nil
}

// TestReviewBaseWorktreeArgs pins the base-pinned review argv contract: a
// review call carrying Options.BaseSHA dispatches with --worktree <C>
// alongside --expected-head <H>, and the plain review argv (no base=) keeps
// its exact pre-composition bytes.
func TestReviewBaseWorktreeArgs(t *testing.T) {
	t.Parallel()

	const composed = "0123456789abcdef0123456789abcdef01234567"
	plain := reviewArgv(t, testCall(1))
	if slices.Contains(plain, "--worktree") {
		t.Fatalf("plain review argv carries --worktree: %q", plain)
	}
	baseCall := testCall(1)
	baseCall.Options.BaseSHA = composed
	withBase := reviewArgv(t, baseCall)
	idx := slices.Index(withBase, "--worktree")
	if idx < 0 || idx+1 >= len(withBase) || withBase[idx+1] != composed {
		t.Fatalf("base-pinned review argv %q, want --worktree %s", withBase, composed)
	}
	if !slices.Contains(withBase, "abc123") {
		t.Errorf("base-pinned review argv %q lost --expected-head abc123", withBase)
	}
	// Removing the --worktree pair leaves the plain review argv, except the
	// per-run briefs path (each backend writes into its own RunDir).
	stripped := slices.Concat(withBase[:idx], withBase[idx+2:])
	if len(stripped) != len(plain) {
		t.Fatalf("base-pinned argv minus --worktree has %d args, want %d\n got: %q\nwant: %q",
			len(stripped), len(plain), stripped, plain)
	}
	briefIdx := slices.Index(plain, "--brief") + 1
	for i := range plain {
		if i == briefIdx {
			continue // the briefs path carries the backend's own RunDir
		}
		if stripped[i] != plain[i] {
			t.Errorf("argv[%d] = %q, want %q (only --worktree may differ)", i, stripped[i], plain[i])
		}
	}
}

// TestReviewBaseFailsClosedWithoutExpectedHead: a base-pinned review with no
// configured ExpectedHead fails closed rather than passing an empty
// --expected-head literal.
func TestReviewBaseFailsClosedWithoutExpectedHead(t *testing.T) {
	t.Parallel()

	bin := herdertest.BuildStub(t)
	stateDir := t.TempDir()
	cfg := Config{
		Bin: bin, Repo: "/repo", StateDir: stateDir, RunID: "run1", RunDir: t.TempDir(),
		Deadline: time.Minute,
		ExtraEnv: []string{"HOME=" + t.TempDir(), "DROVER_STUB_SCENARIO=" + herdertest.WriteScenario(t, stateDir, herdertest.Scenario{})},
	}
	b := New(cfg, noopCheckPin)
	call := testCall(1)
	call.Options.BaseSHA = "0123456789abcdef0123456789abcdef01234567"
	if _, err := b.Run(context.Background(), call); err == nil || !strings.Contains(err.Error(), "no expected head") {
		t.Fatalf("Run = %v, want the expected-head refusal", err)
	}
}

// TestCleanReview: CleanReview runs `herder --json clean <runRef>`, succeeds
// on an ok clean envelope, fails closed on a herder refusal and on an empty
// run ref.
func TestCleanReview(t *testing.T) {
	t.Parallel()

	b, stateDir, _ := newTestBackend(t, herdertest.Scenario{Rules: []herdertest.Rule{{
		Cmd: "clean", Envelope: []byte(`{"ok":true,"data":{"cleaned":"run-ok"},"error":null}`),
	}}}, nil)
	if err := b.CleanReview(context.Background(), "run-ok"); err != nil {
		t.Fatalf("CleanReview = %v, want nil", err)
	}
	entries := herdertest.ReadLog(t, stateDir)
	if len(entries) != 1 {
		t.Fatalf("CleanReview logged %d invocations, want 1", len(entries))
	}
	if entries[0].Command() != "clean" || entries[0].Argv[len(entries[0].Argv)-1] != "run-ok" {
		t.Errorf("clean argv = %q, want clean with the run ref last", entries[0].Argv)
	}

	// A refusal envelope surfaces herder's error instead of a silent nil.
	b2, _, _ := newTestBackend(t, herdertest.Scenario{Rules: []herdertest.Rule{{
		Cmd: "clean", Exit: intPtrOf(1),
		Envelope: []byte(`{"ok":false,"data":null,"error":"run is still active"}`),
	}}}, nil)
	if err := b2.CleanReview(context.Background(), "run-active"); err == nil || !strings.Contains(err.Error(), "still active") {
		t.Errorf("CleanReview refusal = %v, want herder's error text", err)
	}
	if err := b2.CleanReview(context.Background(), ""); err == nil {
		t.Error("CleanReview(\"\") = nil, want an empty-run-ref error")
	}
}

func intPtrOf(n int) *int { return &n }
