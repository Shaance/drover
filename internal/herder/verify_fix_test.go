package herder

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"testing"

	"github.com/Shaance/drover/internal/engine"
	"github.com/Shaance/drover/internal/herdertest"
)

func int64p(n int64) *int64 { return &n }

// TestRunDirectPreVerifyReusePrefersStatusUsage: on the pre-verify reuse
// path, the status reply's own attempt_usage (PR B) wins over a nil
// writerUsage, matching the fresh-verify path — the reused settlement keeps
// the spend the report omitted.
func TestRunDirectPreVerifyReusePrefersStatusUsage(t *testing.T) {
	t.Parallel()

	repo, head := newDirectRepo(t)
	stateDir, runDir := t.TempDir(), t.TempDir()
	sc := herdertest.Scenario{Rules: []herdertest.Rule{
		{Cmd: "dispatch", WorktreeEdits: []herdertest.FileEdit{{Path: "src/new.txt", Content: "hello\n"}}},
		{Cmd: "wait", SetState: "finished"},
		// The first status observe (phase 1's pre-verify read) is absorbed by
		// a no-op rule; the second (phase 2's) installs the attempt usage,
		// so phase 2's report read still saw none (writerUsage nil).
		{Cmd: "status", Limit: 1},
		{Cmd: "status", Limit: 1, AttemptUsage: []herdertest.AttemptUsage{
			{Attempt: 1, EffectiveModel: "m", InputTokens: int64p(40), OutputTokens: int64p(2)},
		}},
	}}
	// Phase 1: the verify appends a passing entry, then a pin drift fails the
	// settle — the crash-between-append-and-settle window.
	drift := errors.New("drift")
	checkPin := func(context.Context) error {
		if logHasCommand(stateDir, "verify") {
			return drift
		}
		return nil
	}
	b1 := newDirectBackendAt(t, repo, head, runDir, stateDir, sc, checkPin, 0)
	call := directCall(t, head, 1, "true")
	if _, err := b1.RunDirect(context.Background(), call); !errors.Is(err, drift) {
		t.Fatalf("phase 1 err = %v, want the drift error", err)
	}
	// Phase 2: re-attach with a healthy pin. The dispatch replays, the stored
	// verification is reused with no second verify, and the settlement
	// carries the status reply's attempt usage.
	b2 := newDirectBackendAt(t, repo, head, runDir, stateDir, sc, nil, 0)
	call.Reattached = true
	out, err := b2.RunDirect(context.Background(), call)
	if err != nil {
		t.Fatalf("phase 2 RunDirect: %v", err)
	}
	if out.Status() != engine.StatusOK {
		t.Fatalf("phase 2 status = %s, want ok (error %q)", out.Status(), out.Error)
	}
	if n := countCommands(t, stateDir, "verify"); n != 1 {
		t.Errorf("verify ran %d times, want 1 (the stored entry is reused)", n)
	}
	if out.Usage == nil {
		t.Fatal("phase 2 usage = nil, want the status reply's attempt usage")
	}
	if n, ok := out.Usage.TotalTokens(); !ok || n != 42 {
		t.Errorf("phase 2 usage tokens = (%d, %v), want (42, true) from attempt_usage", n, ok)
	}
}

// TestRunDirectVerifyReplyVerificationTurnMismatch: a top-level
// data.verification (PR A) naming a different turn than this attempt's is an
// explicit mismatch — it fails closed immediately instead of falling through
// to the run.verifications scan.
func TestRunDirectVerifyReplyVerificationTurnMismatch(t *testing.T) {
	t.Parallel()

	repo, head := newDirectRepo(t)
	mismatch := fmt.Sprintf(`{"ok": true, "data": {"run": {"id": "{{run_id}}", "attempt": 1, "source_repo": %q}, "verification": {"verdict": "pass", "attempt": 2, "checks": [{"command": "baseline scope", "exit_code": 0}, {"command": "collect_evidence.sh", "exit_code": 0}, {"command": "true", "exit_code": 0}]}, "observation": {"state": "finished"}}}`, repo)
	sc := herdertest.Scenario{Rules: []herdertest.Rule{
		{Cmd: "dispatch", WorktreeEdits: []herdertest.FileEdit{{Path: "src/new.txt", Content: "hello\n"}}},
		{Cmd: "wait", SetState: "finished"},
		{Cmd: "verify", Envelope: json.RawMessage(mismatch)},
	}}
	b, stateDir, _ := newDirectBackend(t, repo, head, sc, nil, 0)
	_, err := b.RunDirect(context.Background(), directCall(t, head, 1, "true"))
	if err == nil || !strings.Contains(err.Error(), "verification for attempt 2") {
		t.Fatalf("err = %v, want the top-level verification turn mismatch rejection", err)
	}
	if n := countCommands(t, stateDir, "verify"); n != 1 {
		t.Errorf("verify ran %d times, want 1", n)
	}
}

// TestRunDirectFailedWriterFallsBackToStatusUsage: a failed direct writer
// whose report carried no usage keeps its spend from the failure-path status
// reply's attempt_usage (PR B).
func TestRunDirectFailedWriterFallsBackToStatusUsage(t *testing.T) {
	t.Parallel()

	repo, head := newDirectRepo(t)
	sc := herdertest.Scenario{Rules: []herdertest.Rule{
		{Cmd: "dispatch", WorktreeEdits: []herdertest.FileEdit{{Path: "src/new.txt", Content: "hello\n"}}},
		{Cmd: "wait", SetState: "failed", SetReport: "boom\n"},
		{Cmd: "status", AttemptUsage: []herdertest.AttemptUsage{
			{Attempt: 1, EffectiveModel: "m", InputTokens: int64p(7), OutputTokens: int64p(3)},
		}},
	}}
	b, _, _ := newDirectBackend(t, repo, head, sc, nil, 0)
	out, err := b.RunDirect(context.Background(), directCall(t, head, 1, "true"))
	if err != nil {
		t.Fatalf("RunDirect: %v", err)
	}
	if out.Status() != engine.StatusFailed {
		t.Fatalf("status = %s, want failed", out.Status())
	}
	if out.Usage == nil {
		t.Fatal("usage = nil, want the status reply's attempt usage fallback")
	}
	if n, ok := out.Usage.TotalTokens(); !ok || n != 10 {
		t.Errorf("usage tokens = (%d, %v), want (10, true)", n, ok)
	}
}

// TestRunDirectReattachedNoTreeOID: on the pre-verify reuse path (reattached
// historical verification), the receipt must NOT carry a TreeOID — it was not
// minted from a fresh pass with authoritative reply.ChangedFiles, so drover
// land must fail closed and run fresh combined verification. (R2-02/R2-03)
func TestRunDirectReattachedNoTreeOID(t *testing.T) {
	t.Parallel()

	repo, head := newDirectRepo(t)
	stateDir, runDir := t.TempDir(), t.TempDir()
	sc := herdertest.Scenario{Rules: []herdertest.Rule{
		{Cmd: "dispatch", WorktreeEdits: []herdertest.FileEdit{{Path: "src/new.txt", Content: "hello\n"}}},
		{Cmd: "wait", SetState: "finished"},
		{Cmd: "status", Limit: 1},
	}}
	// Phase 1: verify appends a passing entry, then a pin drift fails the
	// settle — the crash-between-append-and-settle window.
	drift := errors.New("drift")
	checkPin := func(context.Context) error {
		if logHasCommand(stateDir, "verify") {
			return drift
		}
		return nil
	}
	b1 := newDirectBackendAt(t, repo, head, runDir, stateDir, sc, checkPin, 0)
	call := directCall(t, head, 1, "true")
	if _, err := b1.RunDirect(context.Background(), call); !errors.Is(err, drift) {
		t.Fatalf("phase 1 err = %v, want the drift error", err)
	}
	// Phase 2: re-attach. The stored verification is reused; the settled
	// receipt must have an empty TreeOID (fail-closed for drover land).
	b2 := newDirectBackendAt(t, repo, head, runDir, stateDir, sc, nil, 0)
	call.Reattached = true
	out, err := b2.RunDirect(context.Background(), call)
	if err != nil {
		t.Fatalf("phase 2 RunDirect: %v", err)
	}
	if out.Status() != engine.StatusOK {
		t.Fatalf("phase 2 status = %s, want ok", out.Status())
	}
	if v := out.Verify(); v != nil && v.TreeOID != "" {
		t.Errorf("reattached receipt TreeOID = %q, want empty (fail-closed)", v.TreeOID)
	}
}
