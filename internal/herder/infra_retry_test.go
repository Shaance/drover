package herder

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/Shaance/drover/internal/engine"
	"github.com/Shaance/drover/internal/herdertest"
)

// newInfraBackend wires a Backend to the stub with an optional OnRateLimit
// recorder, mirroring newTestBackendAt.
func newInfraBackend(t *testing.T, sc herdertest.Scenario, onRateLimit func(alias string, route engine.Route, retryAfter time.Duration)) (*Backend, string, string) {
	t.Helper()
	bin := herdertest.BuildStub(t)
	stateDir := t.TempDir()
	runDir := t.TempDir()
	cfg := Config{
		Bin: bin, Repo: "/repo", StateDir: stateDir, RunID: "run1", RunDir: runDir,
		ExpectedHead: "abc123", Deadline: time.Minute, OnRateLimit: onRateLimit,
		ExtraEnv: []string{
			"HOME=" + t.TempDir(),
			"DROVER_STUB_FIFO_SELF_TIMEOUT=30s",
			"DROVER_STUB_SCENARIO=" + herdertest.WriteScenario(t, stateDir, sc),
		},
	}
	return New(cfg, noopCheckPin), stateDir, runDir
}

// waitFailureEnvelope scripts one wait reply whose single run entry settled
// failed with the given extra entry fields (failure object, legacy flags).
func waitFailureEnvelope(extra string) json.RawMessage {
	return json.RawMessage(`{"ok":false,"data":{"runs":[{"id":"{{run_id}}","state":"failed","attempt":1` + extra + `}],"timed_out":false},"error":null}`)
}

// TestInfraFailureDetailCauseFirst: the additive failure object decodes on the
// wait entry and settledReport leads the error text with the actionable cause,
// sets the engine's retry hints, and stays byte-compatible with older Herder
// replies that carry only the legacy rate_limited flags or nothing at all.
func TestInfraFailureDetailCauseFirst(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		name           string
		extra          string
		wantErr        string // %s is the herder run ID
		wantRetryable  bool
		wantRetryAfter time.Duration
		wantRateCall   bool
	}{
		{
			name:          "provider error with HTTP status",
			extra:         `,"failure":{"class":"provider_error","retryable":true,"http_status":500,"summary":"high demand"}`,
			wantErr:       "provider_error (HTTP 500): high demand (herder run %s)",
			wantRetryable: true,
		},
		{
			name:          "rate limited without HTTP status",
			extra:         `,"failure":{"class":"rate_limited","retryable":true,"summary":"rate limit exceeded"}`,
			wantErr:       "rate_limited: rate limit exceeded (herder run %s)",
			wantRetryable: true,
			wantRateCall:  true,
		},
		{
			name:           "rate limited with retry after",
			extra:          `,"failure":{"class":"rate_limited","retryable":true,"http_status":429,"retry_after_seconds":30,"summary":"slow down"}`,
			wantErr:        "rate_limited (HTTP 429): slow down (herder run %s)",
			wantRetryable:  true,
			wantRetryAfter: 30 * time.Second,
			wantRateCall:   true,
		},
		{
			name:          "failure without summary",
			extra:         `,"failure":{"class":"provider_error","retryable":true,"http_status":503}`,
			wantErr:       "provider_error (HTTP 503) (herder run %s)",
			wantRetryable: true,
		},
		{
			name:          "terminated is not retryable",
			extra:         `,"failure":{"class":"terminated","retryable":false,"summary":"worker killed"}`,
			wantErr:       "terminated: worker killed (herder run %s)",
			wantRetryable: false,
		},
		{
			name:           "legacy rate limited flags synthesize retryable",
			extra:          `,"rate_limited":true,"retry_after_seconds":30`,
			wantErr:        "rate_limited (HTTP 429): herder run %s settled failed",
			wantRetryable:  true,
			wantRetryAfter: 30 * time.Second,
			wantRateCall:   true,
		},
		{
			name:    "plain legacy failure keeps the old text",
			extra:   "",
			wantErr: "herder run %s settled failed",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			var rateCalls []time.Duration
			sc := herdertest.Scenario{Rules: []herdertest.Rule{
				{Cmd: "wait", Envelope: waitFailureEnvelope(tc.extra)},
			}}
			b, stateDir, _ := newInfraBackend(t, sc, func(_ string, _ engine.Route, after time.Duration) {
				rateCalls = append(rateCalls, after)
			})
			out := mustRun(t, b, testCall(1))
			runID := herdertest.RunIDs(t, stateDir)[0]
			if out.Status() != engine.StatusFailed {
				t.Fatalf("status = %s, want failed", out.Status())
			}
			if out.RunRef != runID {
				t.Errorf("RunRef = %q, want %q", out.RunRef, runID)
			}
			wantErr := fmt.Sprintf(tc.wantErr, runID)
			if out.Error != wantErr {
				t.Errorf("Error = %q, want %q", out.Error, wantErr)
			}
			if out.RetryableInfra != tc.wantRetryable {
				t.Errorf("RetryableInfra = %v, want %v", out.RetryableInfra, tc.wantRetryable)
			}
			if out.RetryAfter != tc.wantRetryAfter {
				t.Errorf("RetryAfter = %v, want %v", out.RetryAfter, tc.wantRetryAfter)
			}
			if out.Turn != 1 {
				t.Errorf("Turn = %d, want 1", out.Turn)
			}
			// The launch succeeded on a non-agy executor: the session is resumable.
			if !out.ResumableSession {
				t.Errorf("ResumableSession = false, want true (launched vibe run)")
			}
			if tc.wantRateCall && len(rateCalls) != 1 {
				t.Errorf("OnRateLimit calls = %d, want 1", len(rateCalls))
			}
			if !tc.wantRateCall && len(rateCalls) != 0 {
				t.Errorf("OnRateLimit calls = %d, want 0", len(rateCalls))
			}
			if tc.wantRateCall && tc.wantRetryAfter > 0 && rateCalls[0] != tc.wantRetryAfter {
				t.Errorf("OnRateLimit retryAfter = %v, want %v", rateCalls[0], tc.wantRetryAfter)
			}
		})
	}
}

// rewriteRunMeta mutates one stub run's meta.json through a map so tests can
// advance its turn state without depending on the stub's unexported shape.
func rewriteRunMeta(t *testing.T, stateDir, runID string, fn func(m map[string]any)) {
	t.Helper()
	path := filepath.Join(stateDir, "runs", runID, "meta.json")
	var m map[string]any
	if err := json.Unmarshal(mustRead(t, path), &m); err != nil {
		t.Fatalf("decoding run meta: %v", err)
	}
	fn(m)
	out, err := json.Marshal(m)
	if err != nil {
		t.Fatal(err)
	}
	mustWrite(t, path, out, 0o644)
}

// TestReattachedRecoversRetryTurn: a re-attached review call whose run
// advanced to /retry1 resumes waiting on that latest reserved turn (not turn
// 1) and sums the authoritative per-turn usage over every turn so far.
func TestReattachedRecoversRetryTurn(t *testing.T) {
	t.Parallel()

	b, stateDir, _ := newTestBackend(t, herdertest.Scenario{Rules: []herdertest.Rule{finishedWaitOnce("turn one report")}}, nil)
	call := testCall(1)
	first := mustRun(t, b, call)
	if first.Status() != engine.StatusOK {
		t.Fatalf("first run status = %s", first.Status())
	}
	runID := herdertest.RunIDs(t, stateDir)[0]
	base := RequestID("run1", testKey, 1)

	// The crashed invocation had admitted /retry1: herder reserved turn 2 and
	// recorded per-turn usage for both turns.
	rewriteRunMeta(t, stateDir, runID, func(m map[string]any) {
		m["attempt"] = 2
		m["request_attempts"] = map[string]int{base: 1, base + "/retry1": 2}
		m["attempt_usage"] = []map[string]any{
			{"attempt": 1, "input_tokens": 10, "output_tokens": 5},
			{"attempt": 2, "input_tokens": 20, "output_tokens": 7},
		}
	})
	herdertest.SetRunState(t, stateDir, runID, "finished")
	herdertest.SetRunReport(t, stateDir, runID, "recovered report")

	// Resume with a fresh backend over the same dirs: the keyed dispatch
	// replays to the original run and the recovery collects turn 2.
	b2 := New(b.cfg, b.checkPin)
	reattached := call
	reattached.Reattached = true
	out := mustRun(t, b2, reattached)
	if out.Status() != engine.StatusOK {
		t.Fatalf("status = %s, want ok (err %q)", out.Status(), out.Error)
	}
	if out.Text != "recovered report" {
		t.Errorf("Text = %q, want the recovered turn's report", out.Text)
	}
	if out.Turn != 2 {
		t.Errorf("Turn = %d, want 2 (the /retry1 turn)", out.Turn)
	}
	if out.Usage == nil || out.Usage.InputTokens == nil || *out.Usage.InputTokens != 30 || *out.Usage.OutputTokens != 12 {
		t.Errorf("Usage = %+v, want the authoritative sum over turns 1..2 (30 in / 12 out)", out.Usage)
	}
	// The replay advanced nothing: the run still names attempt 2.
	st, err := runStubStatus(t, stateDir, runID)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(st, `"attempt":2`) {
		t.Errorf("run advanced during recovery: %s", st)
	}
}

// TestReattachedRecoversFixAfterRetry: a crash after /retry1 then /fix were
// sent recovers through the saved turn-1 record: the outcome names the last
// finished turn (fix turn minus one) with AlreadyCorrecting set, and the
// corrective collection resends the keyed /fix resume idempotently.
func TestReattachedRecoversFixAfterRetry(t *testing.T) {
	t.Parallel()

	b, stateDir, runDir := newTestBackend(t, herdertest.Scenario{Rules: []herdertest.Rule{finishedWaitOnce("turn one report")}}, nil)
	call := testCall(1)
	mustRun(t, b, call)
	runID := herdertest.RunIDs(t, stateDir)[0]
	base := RequestID("run1", testKey, 1)

	rewriteRunMeta(t, stateDir, runID, func(m map[string]any) {
		m["attempt"] = 3
		m["request_attempts"] = map[string]int{base: 1, base + "/retry1": 2, base + "/fix": 3}
		m["attempt_usage"] = []map[string]any{
			{"attempt": 1, "input_tokens": 10, "output_tokens": 5},
			{"attempt": 2, "input_tokens": 20, "output_tokens": 7},
			{"attempt": 3, "input_tokens": 30, "output_tokens": 9},
		}
	})
	herdertest.SetRunState(t, stateDir, runID, "finished")
	herdertest.SetRunReport(t, stateDir, runID, "fix turn report")

	// The turn-1 record the crashed invocation wrote before sending /fix; its
	// usage is the cumulative spend through the last finished turn (turn 2).
	recBytes := []byte(fmt.Sprintf(`{"text":"turn one text","run_ref":%q,"usage":{"input_tokens":30,"output_tokens":12}}`, runID))
	mustWrite(t, filepath.Join(runDir, "briefs", testKey+"-1-turn1.json"), recBytes, 0o644)

	b2 := New(b.cfg, b.checkPin)
	reattached := call
	reattached.Reattached = true
	out := mustRun(t, b2, reattached)
	if out.Status() != engine.StatusOK || out.Text != "turn one text" {
		t.Fatalf("recovered outcome = %s %q, want the saved turn-1 record", out.Status(), out.Text)
	}
	if !out.AlreadyCorrecting {
		t.Errorf("AlreadyCorrecting = false, want true (the /fix reservation is confirmed)")
	}
	if out.Turn != 2 {
		t.Errorf("Turn = %d, want 2 (the last finished turn before /fix)", out.Turn)
	}
	if out.Usage == nil || *out.Usage.InputTokens != 30 {
		t.Errorf("Usage = %+v, want the record's cumulative 30 input tokens", out.Usage)
	}

	// The corrective collection re-sends the keyed /fix resume; the stub
	// advances to turn 4 and the collection waits on that turn.
	corr := mustCorrect(t, b2, reattached, out, "missing fenced json block")
	if corr.Status() != engine.StatusOK {
		t.Fatalf("correction status = %s (err %q)", corr.Status(), corr.Error)
	}
	if corr.Turn != 4 {
		t.Errorf("correction Turn = %d, want 4 (the /fix turn)", corr.Turn)
	}
	if corr.Text != "fix turn report" {
		t.Errorf("correction Text = %q, want the /fix turn's report", corr.Text)
	}
	var sawFixResume bool
	for _, e := range herdertest.ReadLog(t, stateDir) {
		if e.Command() == "resume" && e.Flag("request-id") == base+"/fix" {
			sawFixResume = true
		}
	}
	if !sawFixResume {
		t.Errorf("no resume with request ID %s in the log", base+"/fix")
	}
}

// TestRetryInfraResume: RetryInfra resumes the failed run under the keyed
// /retry<k> request ID with the continuation brief, waits on the reserved
// turn, and replays idempotently on a repeated call.
func TestRetryInfraResume(t *testing.T) {
	t.Parallel()

	sc := herdertest.Scenario{Rules: []herdertest.Rule{
		{Cmd: "wait", Limit: 1, Envelope: waitFailureEnvelope(`,"failure":{"class":"provider_error","retryable":true,"http_status":500,"summary":"high demand"}`)},
		{Cmd: "resume", SetReport: "retried report"},
	}}
	b, stateDir, runDir := newTestBackend(t, sc, nil)
	call := testCall(1)
	failed := mustRun(t, b, call)
	if failed.Status() != engine.StatusFailed || !failed.RetryableInfra {
		t.Fatalf("first run = %s retryable=%v, want a retryable failure", failed.Status(), failed.RetryableInfra)
	}

	out, err := b.RetryInfra(context.Background(), call, failed, 1)
	if err != nil {
		t.Fatalf("RetryInfra: %v", err)
	}
	if out.Status() != engine.StatusOK || out.Text != "retried report" {
		t.Fatalf("retry outcome = %s %q, want ok with the retried report", out.Status(), out.Text)
	}
	if out.Turn != 2 {
		t.Errorf("Turn = %d, want 2 (the /retry1 turn)", out.Turn)
	}
	// The resume carried the keyed request ID and the continuation brief.
	wantID := RequestID("run1", testKey, 1) + "/retry1"
	var sawResume bool
	for _, e := range herdertest.ReadLog(t, stateDir) {
		if e.Command() == "resume" {
			sawResume = true
			if e.Flag("request-id") != wantID {
				t.Errorf("resume request-id = %q, want %q", e.Flag("request-id"), wantID)
			}
		}
	}
	if !sawResume {
		t.Fatal("no resume invocation in the stub log")
	}
	brief := mustRead(t, filepath.Join(runDir, "briefs", testKey[:16]+"-1-retry1.md"))
	if !strings.Contains(string(brief), "transient infrastructure error") {
		t.Errorf("retry brief missing the continuation explanation:\n%s", brief)
	}
	if !strings.Contains(string(brief), "review this code") {
		t.Errorf("retry brief missing the original task:\n%s", brief)
	}

	// Idempotent replay: the same call re-sends the same request ID and brief
	// bytes; herder replays the reservation and the outcome is identical.
	out2, err := b.RetryInfra(context.Background(), call, failed, 1)
	if err != nil {
		t.Fatalf("replayed RetryInfra: %v", err)
	}
	if out2.Status() != out.Status() || out2.Text != out.Text || out2.Turn != out.Turn {
		t.Errorf("replayed outcome = %s %q turn %d, want %s %q turn %d",
			out2.Status(), out2.Text, out2.Turn, out.Status(), out.Text, out.Turn)
	}
	runID := herdertest.RunIDs(t, stateDir)[0]
	st, err := runStubStatus(t, stateDir, runID)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(st, `"attempt":2`) {
		t.Errorf("the replay advanced the run: %s", st)
	}
}

// TestReattachedDirectRecoversRetryTurn: the direct-mode recovery mirrors the
// review path — the replayed dispatch finds the latest reserved /retry1 turn,
// waits on it with the summed usage, and the failed outcome carries the
// managed worktree plus the retry hints.
func TestReattachedDirectRecoversRetryTurn(t *testing.T) {
	t.Parallel()

	repo, head := newDirectRepo(t)
	sc := herdertest.Scenario{Rules: []herdertest.Rule{
		{Cmd: "wait", Limit: 1, Envelope: waitFailureEnvelope(`,"failure":{"class":"provider_error","retryable":true,"http_status":500,"summary":"high demand"}`)},
		{Cmd: "wait", Envelope: json.RawMessage(`{"ok":false,"data":{"runs":[{"id":"{{run_id}}","state":"failed","attempt":2,"failure":{"class":"provider_error","retryable":true,"http_status":500,"summary":"still down"}}],"timed_out":false},"error":null}`)},
	}}
	b, stateDir, _ := newDirectBackend(t, repo, head, sc, nil, 0)
	call := directCall(t, head, 1, "test -f src/app.txt")
	first, err := b.RunDirect(context.Background(), call)
	if err != nil {
		t.Fatalf("first RunDirect: %v", err)
	}
	if first.Status() != engine.StatusFailed || first.Worktree == "" {
		t.Fatalf("first outcome = %s worktree %q, want a failed writer with its managed worktree", first.Status(), first.Worktree)
	}
	runID := herdertest.RunIDs(t, stateDir)[0]
	base := RequestID("run1", testKey, 1)
	rewriteRunMeta(t, stateDir, runID, func(m map[string]any) {
		m["attempt"] = 2
		m["request_attempts"] = map[string]int{base: 1, base + "/retry1": 2}
		m["attempt_usage"] = []map[string]any{
			{"attempt": 1, "input_tokens": 10, "output_tokens": 5},
			{"attempt": 2, "input_tokens": 20, "output_tokens": 7},
		}
	})
	herdertest.SetRunState(t, stateDir, runID, "failed")

	b2 := New(b.cfg, b.checkPin)
	reattached := call
	reattached.Reattached = true
	out, err := b2.RunDirect(context.Background(), reattached)
	if err != nil {
		t.Fatalf("reattached RunDirect: %v", err)
	}
	if out.Status() != engine.StatusFailed {
		t.Fatalf("status = %s, want failed", out.Status())
	}
	if out.Turn != 2 {
		t.Errorf("Turn = %d, want 2 (the recovered /retry1 turn)", out.Turn)
	}
	if !out.RetryableInfra {
		t.Errorf("RetryableInfra = false, want the recovered failure object carried")
	}
	if !out.ResumableSession {
		t.Errorf("ResumableSession = false, want true")
	}
	if out.Worktree == "" {
		t.Errorf("Worktree = %q, want the managed worktree read from the status reply", out.Worktree)
	}
	if out.Usage == nil || *out.Usage.InputTokens != 30 || *out.Usage.OutputTokens != 12 {
		t.Errorf("Usage = %+v, want the summed 30 in / 12 out", out.Usage)
	}
	wantErr := fmt.Sprintf("provider_error (HTTP 500): still down (herder run %s)", runID)
	if out.Error != wantErr {
		t.Errorf("Error = %q, want %q", out.Error, wantErr)
	}
}

// TestLatestCallTurn: the request-family inspection picks the highest reserved
// turn and ignores foreign request IDs.
func TestLatestCallTurn(t *testing.T) {
	t.Parallel()

	base := RequestID("run1", testKey, 1)
	for _, tc := range []struct {
		name      string
		attempts  map[string]int
		wantTurn  int
		wantPhase string
	}{
		{"base only", map[string]int{base: 1}, 1, ""},
		{"retry1", map[string]int{base: 1, base + "/retry1": 2}, 2, "/retry1"},
		{"descending fix wins", map[string]int{base: 1, base + "/retry1": 2, base + "/retry2": 3, base + "/fix": 4}, 4, "/fix"},
		{"retry2 over retry1", map[string]int{base: 1, base + "/retry1": 2, base + "/retry2": 3}, 3, "/retry2"},
		{"foreign ids ignored", map[string]int{base: 1, base + "/retry1": 2, "drover:run1:otherkey:1": 9, base + "x/retry9": 9, "manual": 5}, 2, "/retry1"},
		{"bad suffixes ignored", map[string]int{base: 1, base + "/retry0": 7, base + "/retryx": 8, base + "/fixup": 9}, 1, ""},
	} {
		turn, phase := latestCallTurn(tc.attempts, base)
		if turn != tc.wantTurn || phase != tc.wantPhase {
			t.Errorf("%s: latestCallTurn = (%d, %q), want (%d, %q)", tc.name, turn, phase, tc.wantTurn, tc.wantPhase)
		}
	}
}

// TestSumAttemptUsage: the authoritative per-turn sum merges every turn,
// fails closed on a missing turn, and reads no entries as no usage.
func TestSumAttemptUsage(t *testing.T) {
	t.Parallel()

	ip := func(n int64) *int64 { return &n }
	entries := []attemptUsage{
		{Attempt: 1, Usage: engine.Usage{InputTokens: ip(10), OutputTokens: ip(5)}},
		{Attempt: 2, Usage: engine.Usage{InputTokens: ip(20), OutputTokens: ip(7)}},
	}
	sum := sumAttemptUsage(entries, 2)
	if sum == nil || *sum.InputTokens != 30 || *sum.OutputTokens != 12 {
		t.Errorf("sum = %+v, want 30 in / 12 out", sum)
	}
	// A missing turn makes the total unknown (fail closed).
	partial := sumAttemptUsage(entries[:1], 2)
	if partial == nil || partial.UnknownReason == "" {
		t.Errorf("partial sum = %+v, want an unknown-usage marker", partial)
	}
	// No entries at all (Herder 0.14.0) reads as no reported usage.
	if none := sumAttemptUsage(nil, 3); none != nil {
		t.Errorf("empty sum = %+v, want nil", none)
	}
	// Turns beyond lastTurn are excluded.
	extended := append(append([]attemptUsage{}, entries...), attemptUsage{Attempt: 3, Usage: engine.Usage{InputTokens: ip(99), OutputTokens: ip(99)}})
	if s := sumAttemptUsage(extended, 2); *s.InputTokens != 30 {
		t.Errorf("sum with a later turn = %+v, want 30 (turn 3 excluded)", s)
	}
}

// TestRetryBriefsPassLinter: the retry continuation briefs satisfy herder's
// brief linter in their modes, like the original briefs do.
func TestRetryBriefsPassLinter(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	review := filepath.Join(dir, "retry-review.md")
	call := testCall(1)
	if err := os.WriteFile(review, renderRetryBrief(call, 1), 0o644); err != nil {
		t.Fatal(err)
	}
	linter := filepath.Join("..", "..", "testdata", "herder", "check_brief.sh")
	if _, err := os.Stat(linter); err != nil {
		t.Skipf("check_brief.sh not available: %v", err)
	}
	out, err := exec.Command("bash", linter, review, "review").CombinedOutput()
	if err != nil {
		t.Errorf("review retry brief fails the linter: %v\n%s", err, out)
	}

	repo, head := newDirectRepo(t)
	_ = repo
	spec, err := engine.NewDirectSpec(head, []string{"src"}, []string{"make check"}, []string{"*.log"}, false)
	if err != nil {
		t.Fatal(err)
	}
	dcall := engine.DirectCall{Key: testKey, Path: "main/implement0", Attempt: 1, Prompt: "implement the feature", Label: "impl", Direct: spec,
		Route: engine.Route{Executor: "vibe", Model: "m", Effort: "high"}}
	direct := filepath.Join(dir, "retry-direct.md")
	if err := os.WriteFile(direct, renderDirectRetryBrief(dcall, 1), 0o644); err != nil {
		t.Fatal(err)
	}
	out, err = exec.Command("bash", linter, direct, "direct").CombinedOutput()
	if err != nil {
		t.Errorf("direct retry brief fails the linter: %v\n%s", err, out)
	}
}
