package herder

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/Shaance/drover/internal/engine"
	"github.com/Shaance/drover/internal/herdertest"
)

// rateLimitBackend wires a Backend whose Config carries an OnRateLimit
// recorder, alongside the stub herder and a state dir.
func rateLimitBackend(t *testing.T, rules []herdertest.Rule) (*Backend, *rateLimitRecorder) {
	t.Helper()
	rec := &rateLimitRecorder{}
	b, _, _ := newTestBackend(t, herdertest.Scenario{Rules: rules}, nil)
	b.cfg.OnRateLimit = rec.record
	return b, rec
}

// rateLimitRecorder captures OnRateLimit callbacks.
type rateLimitRecorder struct {
	calls []rateLimitCall
}

type rateLimitCall struct {
	alias string
	route engine.Route
	after time.Duration
}

func (r *rateLimitRecorder) record(alias string, route engine.Route, after time.Duration) {
	r.calls = append(r.calls, rateLimitCall{alias: alias, route: route, after: after})
}

func (r *rateLimitRecorder) count() int { return len(r.calls) }

// TestRateLimitedStructuredFields: Herder's structured rate_limited and
// retry_after_seconds on a settled failed wait tag the outcome error
// "rate_limited (HTTP 429): ..." and invoke OnRateLimit with the retry-after.
func TestRateLimitedStructuredFields(t *testing.T) {
	t.Parallel()

	exit1 := 1
	rules := []herdertest.Rule{
		{Cmd: "wait", Limit: 1, SetState: "failed", SetReport: "partial", Exit: &exit1, Envelope: json.RawMessage(
			`{"ok":false,"data":{"outcome":"run","rate_limited":true,"retry_after_seconds":45,"runs":[{"id":"{{run_id}}","state":"failed","attempt":1}]},"error":null}`)},
	}
	b, rec := rateLimitBackend(t, rules)
	out := mustRun(t, b, testCall(1))
	if out.Status() != engine.StatusFailed {
		t.Fatalf("status = %s, want failed", out.Status())
	}
	if !strings.HasPrefix(out.Error, "rate_limited (HTTP 429): ") {
		t.Errorf("error = %q, want the rate_limited prefix", out.Error)
	}
	if rec.count() != 1 {
		t.Fatalf("OnRateLimit calls = %d, want 1", rec.count())
	}
	if got := rec.calls[0].after; got != 45*time.Second {
		t.Errorf("retryAfter = %v, want 45s", got)
	}
	if got := rec.calls[0].route; got.Model != "m" || got.Executor != "vibe" {
		t.Errorf("route = %+v, want the call's route", got)
	}
}

// TestRateLimitedObservationEvidence: on Herder <=0.15.0 the structured
// fields are absent, so the strict observation.evidence phrases are the
// fallback: they invoke OnRateLimit and tag the outcome error the same way.
func TestRateLimitedObservationEvidence(t *testing.T) {
	t.Parallel()

	phrases := []string{
		"HTTP Status 429 from gateway",
		"upstream returned status code 429",
		"provider error: rate_limit_exceeded",
		"Rate limit exceeded, retry later",
		"gateway answered Too Many Requests",
	}
	for _, phrase := range phrases {
		t.Run(phrase, func(t *testing.T) {
			t.Parallel()
			// A blocked wait sends drover through stop then the post-stop
			// status read: that status reply is what carries
			// observation.evidence on Herder <=0.15.0.
			rules := []herdertest.Rule{
				{Cmd: "wait", Limit: 1, SetState: "blocked"},
				{Cmd: "status", SetState: "failed", Envelope: json.RawMessage(
					`{"ok":true,"data":{"outcome":"run","run":{"id":"{{run_id}}","attempt":1},"observation":{"state":"failed","evidence":"` + phrase + `"}},"error":null}`)},
			}
			b, rec := rateLimitBackend(t, rules)
			out := mustRun(t, b, testCall(1))
			if out.Status() != engine.StatusFailed {
				t.Fatalf("status = %s, want failed", out.Status())
			}
			if !strings.HasPrefix(out.Error, "rate_limited (HTTP 429): ") {
				t.Errorf("error = %q, want the rate_limited prefix", out.Error)
			}
			if rec.count() != 1 {
				t.Errorf("OnRateLimit calls = %d, want 1", rec.count())
			}
			if got := rec.calls[0].after; got != 0 {
				t.Errorf("retryAfter = %v, want 0 (no structured field)", got)
			}
		})
	}
}

// TestBare429DoesNotTrigger: a bare "429" in observation evidence (a line
// count, a timestamp, an ordinary number) must never trip the rate-limit
// path. Only the strict phrases do.
func TestBare429DoesNotTrigger(t *testing.T) {
	t.Parallel()

	for _, evidence := range []string{"line 429", "elapsed 429ms", "request 1429 failed", "evidence 4290 tokens"} {
		t.Run(evidence, func(t *testing.T) {
			t.Parallel()
			rules := []herdertest.Rule{
				{Cmd: "wait", Limit: 1, SetState: "blocked"},
				{Cmd: "status", SetState: "failed", Envelope: json.RawMessage(
					`{"ok":true,"data":{"outcome":"run","run":{"id":"{{run_id}}","attempt":1},"observation":{"state":"failed","evidence":"` + evidence + `"}},"error":null}`)},
			}
			b, rec := rateLimitBackend(t, rules)
			out := mustRun(t, b, testCall(1))
			if out.Status() != engine.StatusFailed {
				t.Fatalf("status = %s, want failed", out.Status())
			}
			if rec.count() != 0 {
				t.Errorf("OnRateLimit calls = %d, want 0 for bare 429 evidence %q", rec.count(), evidence)
			}
			if strings.Contains(out.Error, "rate_limited") {
				t.Errorf("error = %q, must not be tagged rate_limited", out.Error)
			}
		})
	}
}

// TestRateLimitedOnFinishedDoesNotTrip: a finished run is an ok settle even
// if a stale rate-limit flag lingered: only a stopped or failed settlement
// records the cooldown and tags the error.
func TestRateLimitedOnFinishedDoesNotTrip(t *testing.T) {
	t.Parallel()

	rules := []herdertest.Rule{
		{Cmd: "wait", Limit: 1, SetState: "finished", SetReport: validReport, Envelope: json.RawMessage(
			`{"ok":true,"data":{"outcome":"run","rate_limited":true,"retry_after_seconds":30,"runs":[{"id":"{{run_id}}","state":"finished","attempt":1}]},"error":null}`)},
	}
	b, rec := rateLimitBackend(t, rules)
	out := mustRun(t, b, testCall(1))
	if out.Status() != engine.StatusOK {
		t.Fatalf("status = %s, want ok", out.Status())
	}
	if rec.count() != 0 {
		t.Errorf("OnRateLimit calls = %d, want 0 for a finished run", rec.count())
	}
}

// TestRateLimitedWithoutCallbackStillTags: OnRateLimit nil (an unconfigured
// run) still tags the outcome error so an operator can see the 429.
func TestRateLimitedWithoutCallbackStillTags(t *testing.T) {
	t.Parallel()

	exit1 := 1
	b, _, _ := newTestBackend(t, herdertest.Scenario{Rules: []herdertest.Rule{
		{Cmd: "wait", Limit: 1, SetState: "failed", SetReport: "partial", Exit: &exit1, Envelope: json.RawMessage(
			`{"ok":false,"data":{"outcome":"run","rate_limited":true,"runs":[{"id":"{{run_id}}","state":"failed","attempt":1}]},"error":null}`)},
	}}, nil)
	out := mustRun(t, b, testCall(1))
	if !strings.HasPrefix(out.Error, "rate_limited (HTTP 429): ") {
		t.Errorf("error = %q, want the rate_limited prefix", out.Error)
	}
}

// TestRateLimitedDirectOutcome: a direct-run writer settlement that is
// rate-limited surfaces the same tag through the direct path.
func TestRateLimitedDirectOutcome(t *testing.T) {
	t.Parallel()

	repo, head := newDirectRepo(t)
	exit1 := 1
	sc := herdertest.Scenario{Rules: []herdertest.Rule{
		{Cmd: "dispatch", WorktreeEdits: []herdertest.FileEdit{{Path: "src/new.txt", Content: "hello\n"}}},
		{Cmd: "wait", Limit: 1, SetState: "failed", SetReport: "partial", Exit: &exit1, Envelope: json.RawMessage(
			`{"ok":false,"data":{"outcome":"run","rate_limited":true,"retry_after_seconds":20,"runs":[{"id":"{{run_id}}","state":"failed","attempt":1}]},"error":null}`)},
	}}
	b, _, _ := newDirectBackend(t, repo, head, sc, nil, 0)
	rec := &rateLimitRecorder{}
	b.cfg.OnRateLimit = rec.record
	call := directCall(t, head, 1, "true")
	call.Model = "fast"
	out, err := b.RunDirect(context.Background(), call)
	if err != nil {
		t.Fatalf("RunDirect: %v", err)
	}
	if out.Status() != engine.StatusFailed {
		t.Fatalf("status = %s, want failed", out.Status())
	}
	if !strings.HasPrefix(out.Error, "rate_limited (HTTP 429): ") {
		t.Errorf("direct outcome error = %q, want the rate_limited prefix", out.Error)
	}
	if rec.count() != 1 {
		t.Errorf("OnRateLimit calls = %d, want 1", rec.count())
	}
	if got := rec.calls[0].after; got != 20*time.Second {
		t.Errorf("retryAfter = %v, want 20s", got)
	}
	if got := rec.calls[0].route; got.Model != "m" || got.Executor != "vibe" {
		t.Errorf("route = %+v, want the call's route", got)
	}
	if got := rec.calls[0].alias; got != "fast" {
		t.Errorf("alias = %q, want the call's requested model %q", got, "fast")
	}
}
