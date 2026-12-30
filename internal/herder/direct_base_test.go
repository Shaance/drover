package herder

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/Shaance/drover/internal/engine"
	"github.com/Shaance/drover/internal/herdertest"
)

// TestRunDirectDecoupledExpectedHead pins that --worktree carries the call's
// own base commit while --expected-head carries the run's pinned HEAD, so a
// call cut from an earlier commit dispatches into a worktree based at that
// earlier commit and is still verified, diffed and snapshotted against it.
func TestRunDirectDecoupledExpectedHead(t *testing.T) {
	t.Parallel()

	repo, baseA := newDirectRepo(t)
	// Commit B advances the run's pinned HEAD past the call's base A.
	if err := os.WriteFile(filepath.Join(repo, "src/other.txt"), []byte("b\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	runGit(t, repo, "add", "src/other.txt")
	runGit(t, repo, "-c", "user.email=t@e", "-c", "user.name=t", "commit", "-q", "-m", "commit B")
	headB := runGit(t, repo, "rev-parse", "HEAD")
	if headB == baseA {
		t.Fatal("commit B did not move HEAD")
	}

	stateDir, runDir := t.TempDir(), t.TempDir()
	b := newDirectBackendAt(t, repo, headB, runDir, stateDir, directHappyScenario(), nil, 0)
	// The direct call's base is A, while the backend's ExpectedHead is B.
	out, err := b.RunDirect(context.Background(), directCall(t, baseA, 1, "true"))
	if err != nil {
		t.Fatalf("RunDirect: %v", err)
	}
	if out.Status() != engine.StatusOK {
		t.Fatalf("status = %s, want ok (error %q)", out.Status(), out.Error)
	}

	var dispatch, verify *herdertest.LogEntry
	for _, e := range herdertest.ReadLog(t, stateDir) {
		e := e
		switch e.Command() {
		case "dispatch":
			dispatch = &e
		case "verify":
			verify = &e
		}
	}
	if dispatch == nil || verify == nil {
		t.Fatalf("log missing dispatch or verify: %v", logCommands(t, stateDir))
	}
	if got := dispatch.Flag("worktree"); got != baseA {
		t.Errorf("dispatch --worktree = %q, want the call's base %s", got, baseA)
	}
	if got := dispatch.Flag("expected-head"); got != headB {
		t.Errorf("dispatch --expected-head = %q, want the run's pinned HEAD %s", got, headB)
	}
	// The verify path still measures the packet against the call's own base:
	// the changed-file set is the writer's edit against A, not against B.
	if out.Verify() == nil {
		t.Fatal("verify receipt is nil")
	}
	// The worktree sits at A while the pinned HEAD is B, so a diff taken
	// against B would report commit B's own file as deleted. Getting exactly
	// the writer's edit proves the diff used the call's base.
	if !slices.Equal(out.Verify().ChangedFiles, []string{"src/new.txt"}) {
		t.Errorf("changed_files = %v, want [src/new.txt] (diffed against the call's base, not the pinned HEAD)",
			out.Verify().ChangedFiles)
	}
	if got := verify.Flag("path"); got != "src" {
		t.Errorf("verify --path = %q, want src", got)
	}
}

// TestRunDirectMissingExpectedHeadFailsClosed pins the guard: a backend with
// no pinned head refuses a direct call instead of passing an empty
// --expected-head literal to herder.
func TestRunDirectMissingExpectedHeadFailsClosed(t *testing.T) {
	t.Parallel()

	repo, head := newDirectRepo(t)
	stateDir, runDir := t.TempDir(), t.TempDir()
	b := newDirectBackendAt(t, repo, "", runDir, stateDir, directHappyScenario(), nil, 0)
	_, err := b.RunDirect(context.Background(), directCall(t, head, 1, "true"))
	if err == nil {
		t.Fatal("RunDirect with no ExpectedHead returned nil error, want a refusal")
	}
	if !strings.Contains(err.Error(), "expected head") {
		t.Errorf("err = %q, want it to name the missing expected head", err)
	}
	if n := countCmd(t, stateDir, "dispatch"); n != 0 {
		t.Errorf("herder dispatch ran %d times, want 0 (the call must fail closed before any launch)", n)
	}
}
