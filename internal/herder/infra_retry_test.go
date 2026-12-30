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

// launchedReportEnvelope scripts one report reply whose run names the given
// attempt and confirms a launched vibe session — herder's data.run.launch
// (domain.rs Launch::Launched with a Native::Vibe session identity) — so the
// settled outcome marks the session resumable. extra adds run fields such as
// attempt_usage. The stub's default replies carry no launch record, so tests
// asserting resumability script this envelope.
func launchedReportEnvelope(attempt int, extra string) json.RawMessage {
	return json.RawMessage(fmt.Sprintf(`{"ok":false,"data":{"observed_attempt":%d,"run":{"id":"{{run_id}}","attempt":%d,"launch":{"state":"launched","native":{"executor":"vibe","session_id":"sess-1","pid":4242}}%s},"report":{"path":"/tmp/report.md","message":"no report yet"}},"error":null}`, attempt, attempt, extra))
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
			// The legacy flag carries the retry-after while the failure
			// object does not: both the cooldown callback and the outcome
			// hint must receive the same non-zero duration.
			name:           "legacy retry-after with a failure object unifies both hints",
			extra:          `,"rate_limited":true,"retry_after_seconds":30,"failure":{"class":"provider_error","retryable":true,"http_status":500,"summary":"high demand"}`,
			wantErr:        "provider_error (HTTP 500): high demand (herder run %s)",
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
				// The report reply carries herder's launch evidence: a
				// launched vibe session, so the outcome is resumable.
				{Cmd: "report", Envelope: launchedReportEnvelope(1, "")},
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
			// The launch evidence confirms a launched native session.
			if !out.ResumableSession {
				t.Errorf("ResumableSession = false, want true (launched vibe session)")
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
// finished turn before /fix with AlreadyCorrecting set, and the corrective
// collection re-sends the keyed /fix resume, which herder replays to the SAME
// reserved turn (no duplicate turn) with that turn's reported usage. The retry
// and fix turns are seeded through the stub's keyed operations, so its
// receipt store stays consistent with the run record.
func TestReattachedRecoversFixAfterRetry(t *testing.T) {
	t.Parallel()

	inTok := func(n int64) *int64 { return &n }
	usage := func(turn int, in, out int64) herdertest.AttemptUsage {
		return herdertest.AttemptUsage{Attempt: turn, InputTokens: inTok(in), OutputTokens: inTok(out)}
	}
	sc := herdertest.Scenario{Rules: []herdertest.Rule{
		// Turn 1's report read records its per-turn spend.
		{Cmd: "report", Limit: 1, AttemptUsage: []herdertest.AttemptUsage{usage(1, 10, 5)}},
		// Turn 1 fails with a retryable infrastructure error.
		{Cmd: "wait", Limit: 1, Envelope: waitFailureEnvelope(`,"failure":{"class":"provider_error","retryable":true,"http_status":500,"summary":"high demand"}`)},
		// The /retry1 resume finishes turn 2 with its report and usage.
		{Cmd: "resume", Limit: 1, SetReport: "retry turn report",
			AttemptUsage: []herdertest.AttemptUsage{usage(1, 10, 5), usage(2, 20, 7)}},
		// The /fix resume finishes turn 3 the same way.
		{Cmd: "resume", Limit: 1, SetReport: "fix turn report",
			AttemptUsage: []herdertest.AttemptUsage{usage(1, 10, 5), usage(2, 20, 7), usage(3, 30, 9)}},
	}}
	b, stateDir, _ := newTestBackend(t, sc, nil)
	call := testCall(1)
	base := RequestID("run1", testKey, 1)

	// Invocation 1: turn 1 fails retryably, the infra retry resumes /retry1
	// (turn 2), the schema correction sends /fix (turn 3) — then the
	// invocation crashes before collecting anything.
	failed := mustRun(t, b, call)
	if failed.Status() != engine.StatusFailed || !failed.RetryableInfra {
		t.Fatalf("first run = %s retryable=%v, want a retryable failure", failed.Status(), failed.RetryableInfra)
	}
	runID := herdertest.RunIDs(t, stateDir)[0]
	retried, err := b.RetryInfra(context.Background(), call, failed, 1)
	if err != nil {
		t.Fatalf("RetryInfra: %v", err)
	}
	if retried.Status() != engine.StatusOK || retried.Turn != 2 {
		t.Fatalf("retry outcome = %s turn %d, want ok turn 2", retried.Status(), retried.Turn)
	}
	// The corrective turn the engine would send: the retry turn's outcome
	// with the cumulative spend of turns 1..2 merged in.
	prev := retried
	prev.Usage = engine.MergeUsage(failed.Usage, retried.Usage)
	fixed := mustCorrect(t, b, call, prev, "missing fenced json block")
	if fixed.Status() != engine.StatusOK || fixed.Turn != 3 {
		t.Fatalf("fix outcome = %s turn %d, want ok turn 3", fixed.Status(), fixed.Turn)
	}

	// Reopen over the same dirs: the saved turn-1 record re-derives the
	// pre-/fix outcome — turn 2 with its cumulative usage, AlreadyCorrecting.
	b2 := New(b.cfg, b.checkPin)
	reattached := call
	reattached.Reattached = true
	out := mustRun(t, b2, reattached)
	if out.Status() != engine.StatusOK || out.Text != "retry turn report" {
		t.Fatalf("recovered outcome = %s %q, want the saved turn-1 record", out.Status(), out.Text)
	}
	if !out.AlreadyCorrecting {
		t.Errorf("AlreadyCorrecting = false, want true (the /fix reservation is confirmed)")
	}
	if out.Turn != 2 {
		t.Errorf("Turn = %d, want 2 (the last finished turn before /fix)", out.Turn)
	}
	if out.Usage == nil || *out.Usage.InputTokens != 30 || *out.Usage.OutputTokens != 12 {
		t.Errorf("Usage = %+v, want the record's cumulative 30 in / 12 out", out.Usage)
	}

	// The corrective collection re-sends the keyed /fix resume; herder
	// replays the existing reservation instead of advancing to a duplicate
	// turn 4, and the collection waits on turn 3 with its reported usage.
	corr := mustCorrect(t, b2, reattached, out, "missing fenced json block")
	if corr.Status() != engine.StatusOK {
		t.Fatalf("correction status = %s (err %q)", corr.Status(), corr.Error)
	}
	if corr.Turn != 3 {
		t.Errorf("correction Turn = %d, want 3 (the replayed /fix turn, not a duplicate 4)", corr.Turn)
	}
	if corr.Text != "fix turn report" {
		t.Errorf("correction Text = %q, want the /fix turn's report", corr.Text)
	}
	if corr.Usage == nil || *corr.Usage.InputTokens != 30 || *corr.Usage.OutputTokens != 9 {
		t.Errorf("correction Usage = %+v, want turn 3's reported 30 in / 9 out", corr.Usage)
	}
	// The run still names attempt 3: the replayed resume advanced nothing.
	st, err := runStubStatus(t, stateDir, runID)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(st, `"attempt":3`) {
		t.Errorf("the replayed /fix resume advanced the run: %s", st)
	}
	var fixResumes int
	for _, e := range herdertest.ReadLog(t, stateDir) {
		if e.Command() == "resume" && e.Flag("request-id") == base+"/fix" {
			fixResumes++
		}
	}
	if fixResumes != 2 {
		t.Errorf("/fix resumes = %d, want 2 (the seeded send and the replayed collection)", fixResumes)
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
		// The first report read (turn 1) keeps the stub default; the
		// recovered turn's report reply carries herder's launch evidence and
		// the per-turn usage the meta rewrite recorded.
		{Cmd: "report", Limit: 1},
		{Cmd: "report", Limit: 1, Envelope: launchedReportEnvelope(2,
			`,"attempt_usage":[{"attempt":1,"input_tokens":10,"output_tokens":5},{"attempt":2,"input_tokens":20,"output_tokens":7}]`)},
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
	// The crashed invocation had admitted /retry1: herder reserved turn 2.
	// The per-turn usage rides on the scripted report reply above.
	rewriteRunMeta(t, stateDir, runID, func(m map[string]any) {
		m["attempt"] = 2
		m["request_attempts"] = map[string]int{base: 1, base + "/retry1": 2}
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
		t.Errorf("ResumableSession = false, want true (the report run confirms a launched session)")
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

// TestTurn1RecordCarriesRetryTurn: after an infra retry advanced the attempt
// to turn 2, the turn-1 record written before the corrective resume carries
// that turn number. A crash before the /fix reservation recovers turn 2 (not
// turn 1) with the record's cumulative usage, and the re-sent /fix reserves
// turn 3 exactly once.
func TestTurn1RecordCarriesRetryTurn(t *testing.T) {
	t.Parallel()

	inTok := func(n int64) *int64 { return &n }
	usage := func(turn int, in, out int64) herdertest.AttemptUsage {
		return herdertest.AttemptUsage{Attempt: turn, InputTokens: inTok(in), OutputTokens: inTok(out)}
	}
	sc := herdertest.Scenario{Rules: []herdertest.Rule{
		{Cmd: "report", Limit: 1, AttemptUsage: []herdertest.AttemptUsage{usage(1, 10, 5)}},
		{Cmd: "wait", Limit: 1, Envelope: waitFailureEnvelope(`,"failure":{"class":"provider_error","retryable":true,"http_status":500,"summary":"high demand"}`)},
		{Cmd: "resume", Limit: 1, SetReport: "retry turn report",
			AttemptUsage: []herdertest.AttemptUsage{usage(1, 10, 5), usage(2, 20, 7)}},
	}}
	b, stateDir, _ := newTestBackend(t, sc, nil)
	call := testCall(1)

	failed := mustRun(t, b, call)
	if failed.Status() != engine.StatusFailed || !failed.RetryableInfra {
		t.Fatalf("first run = %s retryable=%v, want a retryable failure", failed.Status(), failed.RetryableInfra)
	}
	retried, err := b.RetryInfra(context.Background(), call, failed, 1)
	if err != nil {
		t.Fatalf("RetryInfra: %v", err)
	}
	if retried.Turn != 2 {
		t.Fatalf("retry Turn = %d, want 2", retried.Turn)
	}
	// The engine's corrective turn carries the retry turn's outcome with the
	// cumulative spend of turns 1..2; the record is written before the /fix
	// send — then the invocation crashes before /fix is reserved.
	prev := retried
	prev.Usage = engine.MergeUsage(failed.Usage, retried.Usage)
	if err := b.writeTurn1(call, prev); err != nil {
		t.Fatalf("writeTurn1: %v", err)
	}

	// Reopen: no /fix reservation exists, so the outcome is not
	// AlreadyCorrecting — but it must still name the record's turn 2.
	b2 := New(b.cfg, b.checkPin)
	reattached := call
	reattached.Reattached = true
	out := mustRun(t, b2, reattached)
	if out.Status() != engine.StatusOK || out.Text != "retry turn report" {
		t.Fatalf("recovered outcome = %s %q, want the saved record", out.Status(), out.Text)
	}
	if out.AlreadyCorrecting {
		t.Errorf("AlreadyCorrecting = true, want false (no /fix reservation)")
	}
	if out.Turn != 2 {
		t.Errorf("Turn = %d, want 2 (the record's turn; a record without one read 1)", out.Turn)
	}
	if out.Usage == nil || *out.Usage.InputTokens != 30 || *out.Usage.OutputTokens != 12 {
		t.Errorf("Usage = %+v, want the record's cumulative 30 in / 12 out", out.Usage)
	}

	// The corrective collection re-sends /fix, which reserves turn 3 once;
	// the record's bytes (turn field included) round-trip through writeOnce.
	corr := mustCorrect(t, b2, reattached, out, "missing fenced json block")
	if corr.Status() != engine.StatusOK || corr.Turn != 3 {
		t.Errorf("correction = %s turn %d, want ok turn 3", corr.Status(), corr.Turn)
	}
	runID := herdertest.RunIDs(t, stateDir)[0]
	st, err := runStubStatus(t, stateDir, runID)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(st, `"attempt":3`) {
		t.Errorf("run status %s, want attempt 3 (one /fix turn, no duplicate)", st)
	}
}

// directRetrySeedScenario scripts a direct call whose turn 1 fails retryably
// and whose /retry1 resume finishes turn 2: report, per-turn usage for turns
// 1..2, and a worktree edit so verify has an in-scope change to certify.
func directRetrySeedScenario() herdertest.Scenario {
	inTok := func(n int64) *int64 { return &n }
	return herdertest.Scenario{Rules: []herdertest.Rule{
		{Cmd: "wait", Limit: 1, Envelope: waitFailureEnvelope(`,"failure":{"class":"provider_error","retryable":true,"http_status":500,"summary":"high demand"}`)},
		{Cmd: "resume", Limit: 1, SetReport: "retried writer report",
			AttemptUsage: []herdertest.AttemptUsage{
				{Attempt: 1, InputTokens: inTok(10), OutputTokens: inTok(5)},
				{Attempt: 2, InputTokens: inTok(20), OutputTokens: inTok(7)},
			},
			WorktreeEdits: []herdertest.FileEdit{{Path: "src/app.txt", Content: "v2\n"}}},
	}}
}

// TestReattachedDirectFinishedWriterFreshVerify: a re-attached direct call
// recovers a FINISHED /retry1 writer and verifies it fresh (no stored
// verification yet). The verify reply's per-turn usage must sum turns 1..2 —
// reading only the recovered turn's delta would overwrite turn 1's spend.
func TestReattachedDirectFinishedWriterFreshVerify(t *testing.T) {
	t.Parallel()

	repo, head := newDirectRepo(t)
	b, stateDir, _ := newDirectBackend(t, repo, head, directRetrySeedScenario(), nil, 0)
	call := directCall(t, head, 1, "test -f src/app.txt")
	first, err := b.RunDirect(context.Background(), call)
	if err != nil {
		t.Fatalf("first RunDirect: %v", err)
	}
	if first.Status() != engine.StatusFailed || first.Worktree == "" {
		t.Fatalf("first outcome = %s worktree %q, want a failed writer with its managed worktree", first.Status(), first.Worktree)
	}
	runID := herdertest.RunIDs(t, stateDir)[0]

	// Invocation 1 admitted /retry1 and crashed before collecting the turn:
	// seed the keyed resume through the stub, then stop (no wait, no verify).
	retryID, err := b.requestID(call.Key, call.Attempt, "/retry1")
	if err != nil {
		t.Fatal(err)
	}
	briefPath, err := b.writeDirectRetryBrief(call, 1)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := b.sendLaunch(context.Background(), directResumeLaunch(retryID),
		[]string{runID, "--brief", briefPath, "--request-id", retryID}); err != nil {
		t.Fatalf("seeding /retry1 resume: %v", err)
	}

	// Invocation 2 re-attaches: the replayed dispatch recovers the finished
	// /retry1 turn and verifies it fresh.
	b2 := New(b.cfg, b.checkPin)
	reattached := call
	reattached.Reattached = true
	out, err := b2.RunDirect(context.Background(), reattached)
	if err != nil {
		t.Fatalf("reattached RunDirect: %v", err)
	}
	if out.Status() != engine.StatusOK {
		t.Fatalf("status = %s (err %q), want ok", out.Status(), out.Error)
	}
	if out.Turn != 2 {
		t.Errorf("Turn = %d, want 2 (the recovered /retry1 turn)", out.Turn)
	}
	if out.Usage == nil || *out.Usage.InputTokens != 30 || *out.Usage.OutputTokens != 12 {
		t.Errorf("Usage = %+v, want the cumulative 30 in / 12 out (turn 2's delta alone is 20/7)", out.Usage)
	}
}

// TestReattachedDirectFinishedWriterVerifyReuse: the same recovered writer,
// but invocation 1 already stored a passing turn-2 verification before
// crashing. The pre-verify reuse path must still read the summed usage from
// the status reply, and no fresh verify may run.
func TestReattachedDirectFinishedWriterVerifyReuse(t *testing.T) {
	t.Parallel()

	repo, head := newDirectRepo(t)
	b, stateDir, _ := newDirectBackend(t, repo, head, directRetrySeedScenario(), nil, 0)
	call := directCall(t, head, 1, "test -f src/app.txt")
	first, err := b.RunDirect(context.Background(), call)
	if err != nil {
		t.Fatalf("first RunDirect: %v", err)
	}
	if first.Status() != engine.StatusFailed {
		t.Fatalf("first outcome = %s, want failed", first.Status())
	}
	// Invocation 1 ran the retry through verify and crashed before settling:
	// the stored turn-2 verification exists but no outcome was collected.
	retried, err := b.RetryInfraDirect(context.Background(), call, first, 1)
	if err != nil {
		t.Fatalf("RetryInfraDirect: %v", err)
	}
	if retried.Status() != engine.StatusOK {
		t.Fatalf("retry outcome = %s (err %q), want ok", retried.Status(), retried.Error)
	}

	b2 := New(b.cfg, b.checkPin)
	reattached := call
	reattached.Reattached = true
	out, err := b2.RunDirect(context.Background(), reattached)
	if err != nil {
		t.Fatalf("reattached RunDirect: %v", err)
	}
	if out.Status() != engine.StatusOK {
		t.Fatalf("status = %s (err %q), want ok", out.Status(), out.Error)
	}
	if out.Turn != 2 {
		t.Errorf("Turn = %d, want 2", out.Turn)
	}
	if out.Usage == nil || *out.Usage.InputTokens != 30 || *out.Usage.OutputTokens != 12 {
		t.Errorf("Usage = %+v, want the cumulative 30 in / 12 out (turn 2's delta alone is 20/7)", out.Usage)
	}
	// The stored verification was reused: exactly one verify ran in total.
	var verifies int
	for _, e := range herdertest.ReadLog(t, stateDir) {
		if e.Command() == "verify" {
			verifies++
		}
	}
	if verifies != 1 {
		t.Errorf("verify invocations = %d, want 1 (the reuse path runs no fresh verify)", verifies)
	}
}

// TestResumableSessionRequiresLaunchedNative: a settled failed run marks the
// session resumable only when the report run confirms a launched native
// session/thread identity. A failed launch (herder's Launch::Failed) still
// names a run ID but carries no native identity, so the outcome must not be
// resumable; the failure cause and retry hint stay independent of it.
func TestResumableSessionRequiresLaunchedNative(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		name          string
		launch        string // data.run.launch JSON, "" for no launch record
		wantResumable bool
	}{
		{"launched vibe session", `{"state":"launched","native":{"executor":"vibe","session_id":"sess-1","pid":4242}}`, true},
		{"launched codex thread", `{"state":"launched","native":{"executor":"codex","thread_id":"thr-1","pid":4242}}`, true},
		{"failed launch with a run id", `{"state":"failed","target":{"executor":"vibe"},"error":{"message":"spawn failed","remediation":"retry"}}`, false},
		{"launched without native identity", `{"state":"launched"}`, false},
		{"agy conversation is not a session thread", `{"state":"launched","native":{"executor":"agy","conversation_id":"conv-1","pid":4242}}`, false},
		{"no launch record (legacy herder)", "", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			launchField := ""
			if tc.launch != "" {
				launchField = `,"launch":` + tc.launch
			}
			report := json.RawMessage(`{"ok":false,"data":{"observed_attempt":1,"run":{"id":"{{run_id}}","attempt":1` + launchField + `},"report":{"path":"/tmp/r.md","message":"no report yet"}},"error":null}`)
			sc := herdertest.Scenario{Rules: []herdertest.Rule{
				{Cmd: "wait", Envelope: waitFailureEnvelope(`,"failure":{"class":"provider_error","retryable":true,"http_status":500,"summary":"high demand"}`)},
				{Cmd: "report", Envelope: report},
			}}
			b, stateDir, _ := newTestBackend(t, sc, nil)
			out := mustRun(t, b, testCall(1))
			runID := herdertest.RunIDs(t, stateDir)[0]
			if out.Status() != engine.StatusFailed {
				t.Fatalf("status = %s, want failed", out.Status())
			}
			if out.RunRef != runID {
				t.Errorf("RunRef = %q, want %q (a failed launch still names its run)", out.RunRef, runID)
			}
			if out.ResumableSession != tc.wantResumable {
				t.Errorf("ResumableSession = %v, want %v", out.ResumableSession, tc.wantResumable)
			}
			// The failure cause and retry hint are independent of the
			// session evidence.
			if !out.RetryableInfra {
				t.Errorf("RetryableInfra = false, want true (independent of session evidence)")
			}
			wantErr := fmt.Sprintf("provider_error (HTTP 500): high demand (herder run %s)", runID)
			if out.Error != wantErr {
				t.Errorf("Error = %q, want %q", out.Error, wantErr)
			}
		})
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

// TestRetryInfraIsolatedRefusalSetsNoLaunch: when herder refuses a /retry1
// resume before launching (isolated_repo), both RetryInfra and
// RetryInfraDirect mark NoLaunch=true so the engine preserves prior spend.
func TestRetryInfraIsolatedRefusalSetsNoLaunch(t *testing.T) {
	t.Parallel()

	isolated := json.RawMessage(`{"ok":false,"data":{"outcome":"isolated_repo","executor":"claude","matched":"work"},"error":"isolated"}`)
	b, _, _ := newTestBackend(t, herdertest.Scenario{Rules: []herdertest.Rule{
		{Cmd: "resume", Envelope: isolated},
	}}, nil)
	call := testCall(1)
	prev := engine.Failed("", "run-1", "rate_limited")
	out, err := b.RetryInfra(context.Background(), call, prev, 1)
	if err != nil {
		t.Fatalf("RetryInfra: %v", err)
	}
	if out.Status() != engine.StatusFailed || !out.NoLaunch {
		t.Errorf("RetryInfra = (status=%s noLaunch=%v), want (failed, true)", out.Status(), out.NoLaunch)
	}

	repo, head := newDirectRepo(t)
	bd, _, _ := newDirectBackend(t, repo, head, herdertest.Scenario{Rules: []herdertest.Rule{
		{Cmd: "resume", Envelope: isolated},
	}}, nil, 0)
	dcall := directCall(t, head, 1, "true")
	dprev := engine.DirectFailed("", "run-d1", "/wt/d1", "rate_limited")
	dout, err := bd.RetryInfraDirect(context.Background(), dcall, dprev, 1)
	if err != nil {
		t.Fatalf("RetryInfraDirect: %v", err)
	}
	if dout.Status() != engine.StatusFailed || !dout.NoLaunch {
		t.Errorf("RetryInfraDirect = (status=%s noLaunch=%v), want (failed, true)", dout.Status(), dout.NoLaunch)
	}
	// CorrectDirect shares the same refusal path and must propagate NoLaunch too.
	dcPrev := engine.DirectVerifyFailed("draft", "run-d1", "/wt/d1", engine.VerifyReceipt{Verdict: "fail", ScopeOK: true}, "check failed")
	dcOut, err := bd.CorrectDirect(context.Background(), dcall, dcPrev, "check failed")
	if err != nil {
		t.Fatalf("CorrectDirect: %v", err)
	}
	if dcOut.Status() != engine.StatusFailed || !dcOut.NoLaunch {
		t.Errorf("CorrectDirect = (status=%s noLaunch=%v), want (failed, true)", dcOut.Status(), dcOut.NoLaunch)
	}
}
