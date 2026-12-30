package herder

import (
	"encoding/json"
	"fmt"
	"strings"

	"github.com/Shaance/drover/internal/engine"
)

// maxRequestID is herder's request ID limit in bytes.
const maxRequestID = 200

// envelope is herder's stable JSON reply: {ok, data, error}. Classification
// reads only structured fields, never the error text or the exit code. An
// absent or null error decodes to "".
type envelope struct {
	Data  json.RawMessage `json:"data"`
	Error string          `json:"error"`
}

func parseEnvelope(out []byte) (envelope, error) {
	var e envelope
	if err := json.Unmarshal(out, &e); err != nil {
		return e, fmt.Errorf("unreadable envelope: %w", err)
	}
	return e, nil
}

// observerData decodes an observer reply's data into v. No usable data (null
// or unreadable) is a Go error whatever the exit code said; it never triggers
// a stop. Herder's error text is included when present.
func observerData(env envelope, runErr error, what, runID string, v any) error {
	if len(env.Data) == 0 || string(env.Data) == "null" {
		if env.Error != "" {
			if runErr != nil {
				return fmt.Errorf("herder %s %s: %s: %w", what, runID, env.Error, runErr)
			}
			return fmt.Errorf("herder %s %s: %s", what, runID, env.Error)
		}
		if runErr != nil {
			return fmt.Errorf("herder %s %s: no usable data: %w", what, runID, runErr)
		}
		return fmt.Errorf("herder %s %s: no usable data", what, runID)
	}
	if err := json.Unmarshal(env.Data, v); err != nil {
		return fmt.Errorf("herder %s %s: unreadable data: %w", what, runID, err)
	}
	return nil
}

// launchData covers both launch replies; refusals are tagged by outcome.
type launchData struct {
	RunID    string `json:"run_id"`
	Outcome  string `json:"outcome"`
	Executor string `json:"executor"`
	Matched  string `json:"matched"`
	Reason   string `json:"reason"`
	Run      struct {
		ID              string         `json:"id"`
		Attempt         int            `json:"attempt"`
		RequestAttempts map[string]int `json:"request_attempts"`
	} `json:"run"`
}

func (d launchData) runIDOf() string {
	if d.RunID != "" {
		return d.RunID
	}
	return d.Run.ID
}

type waitData struct {
	Outcome        string `json:"outcome"`
	TimedOut       bool   `json:"timed_out"`
	RateLimited    bool   `json:"rate_limited,omitempty"`
	RetryAfterSecs int    `json:"retry_after_seconds,omitempty"`
	Runs           []struct {
		State          string         `json:"state"`
		Attempt        int            `json:"attempt"`
		RateLimited    bool           `json:"rate_limited,omitempty"`
		RetryAfterSecs int            `json:"retry_after_seconds,omitempty"`
		Failure        *FailureDetail `json:"failure,omitempty"`
	} `json:"runs"`
}

// FailureDetail is Herder's additive structured failure object on an
// observation or wait entry: the failure's class, whether it is retryable
// infrastructure, the HTTP status and retry-after when the class came from
// one, and a human summary. Absent on older Herder versions, which emit only
// the rate_limited / retry_after_seconds fields; the readers then synthesize
// a retryable rate_limited detail from those legacy flags.
type FailureDetail struct {
	Class             string `json:"class"`
	Retryable         bool   `json:"retryable"`
	HTTPStatus        int    `json:"http_status,omitempty"`
	RetryAfterSeconds int    `json:"retry_after_seconds,omitempty"`
	Summary           string `json:"summary,omitempty"`
}

// statusData carries the run's state; the turn names are checked at the
// report, which every settling path reads. RateLimited and
// RetryAfterSeconds are Herder's structured 429 fields (absent on herder
// <=0.15.0, where observation.evidence is the fallback). Observation.Failure
// is the additive structured failure object (absent on older Herder).
type statusData struct {
	Outcome        string `json:"outcome"`
	RateLimited    bool   `json:"rate_limited,omitempty"`
	RetryAfterSecs int    `json:"retry_after_seconds,omitempty"`
	Observation    struct {
		State       string         `json:"state"`
		Evidence    string         `json:"evidence,omitempty"`
		RateLimited bool           `json:"rate_limited,omitempty"`
		Failure     *FailureDetail `json:"failure,omitempty"`
	} `json:"observation"`
}

// Both the observed attempt and the run's own attempt must name this
// attempt's turn: herder reads the report file of run.attempt, which a stale
// observation can lag behind. An absent or null report decodes to empty
// content.
type reportData struct {
	Outcome         string `json:"outcome"`
	ObservedAttempt int    `json:"observed_attempt"`
	Run             struct {
		Attempt int `json:"attempt"`
		// AttemptUsage is Herder PR B's per-turn spend list; absent on
		// Herder 0.14.0, where every decode stays nil.
		AttemptUsage []attemptUsage `json:"attempt_usage,omitempty"`
		// Launch is herder's Launch enum (domain.rs), serde-tagged by
		// "state": "launched" carries the native session/thread identity an
		// in-session resume continues, while "failed" carries only a target
		// and an error — Launch::Failed still names a run ID, so a run ref
		// alone proves no resumable session.
		Launch runLaunch `json:"launch,omitempty"`
	} `json:"run"`
	Report struct {
		Content string `json:"content"`
	} `json:"report"`
}

// runLaunch decodes data.run.launch (herder's Launch enum, domain.rs,
// serde-tagged by "state"). Only the "launched" variant carries a native
// identity; "starting", "accepted", "pending_resume" and "failed" carry none.
type runLaunch struct {
	State  string          `json:"state"`
	Native *nativeIdentity `json:"native,omitempty"`
}

// nativeIdentity is herder's NativeRecord (domain.rs), serde-tagged by
// "executor": the session or thread ID an in-session resume continues
// (claude --resume <session_id>, vibe session_id, codex thread_id). Agy's
// conversation_id is deliberately not a session/thread identity, keeping agy
// runs non-resumable as before.
type nativeIdentity struct {
	Executor  string `json:"executor"`
	SessionID string `json:"session_id,omitempty"`
	ThreadID  string `json:"thread_id,omitempty"`
}

// resumableSession reports whether the launch confirms a launched run with a
// native session/thread identity an in-session resume can continue.
func (l runLaunch) resumableSession() bool {
	if l.State != "launched" || l.Native == nil {
		return false
	}
	return l.Native.SessionID != "" || l.Native.ThreadID != ""
}

// attemptUsage is one data.run.attempt_usage entry (Herder PR B): the turn
// number plus the spend a provider reported for it. The embedded Usage
// flattens into the same JSON keys, pointers keeping a reported zero
// distinct from an absent value.
type attemptUsage struct {
	Attempt int `json:"attempt"`
	engine.Usage
}

// attemptUsageFor reads a reply's per-turn spend for one attempt turn: the
// cumulative sum over turns 1..=turn when the launch is recovering a turn
// this invocation did not witness (launch.sumUsage), the turn's own delta
// otherwise. Nil when the reply carries no attempt_usage at all, so the
// caller's report-time fallback still applies.
func attemptUsageFor(launch launchReply, entries []attemptUsage, turn int) *engine.Usage {
	if launch.sumUsage {
		return sumAttemptUsage(entries, turn)
	}
	return usageForTurn(entries, turn)
}

// usageForTurn returns the entry naming turn as an engine.Usage, nil when
// the reply carries no attempt_usage (Herder 0.14.0) or none for this turn.
func usageForTurn(entries []attemptUsage, turn int) *engine.Usage {
	for _, e := range entries {
		if e.Attempt == turn {
			u := e.Usage
			return &u
		}
	}
	return nil
}

// verifyCheck is one row of a stored verification's checks: herder writes the
// scope row first, then the evidence collector, then the user commands
// (herder/src/verify.rs user_checks recognizes each built-in only in its own
// position). ExitCode is null when the command was killed or timed out.
type verifyCheck struct {
	Command  string `json:"command"`
	ExitCode *int   `json:"exit_code"`
	Output   string `json:"output"`
}

// verification is one entry of data.run.verifications (herder/src/domain.rs
// Verification): verdict is "pass" or "fail".
type verification struct {
	Verdict   string        `json:"verdict"`
	Checks    []verifyCheck `json:"checks"`
	Timestamp string        `json:"timestamp"`
	Attempt   int           `json:"attempt"`
}

// runView decodes the run object herder embeds in status and verify replies.
// SourceRepo and WorktreeManaged are flattened worktree metadata: both keys
// are present only for a managed worktree, absent otherwise (domain.rs
// WorktreeRecord serializes nothing when unmanaged).
type runView struct {
	ID              string         `json:"id"`
	Repo            string         `json:"repo"`
	SourceRepo      string         `json:"source_repo"`
	WorktreeManaged bool           `json:"worktree_managed"`
	Attempt         int            `json:"attempt"`
	RequestAttempts map[string]int `json:"request_attempts"`
	Verifications   []verification `json:"verifications"`
	// AttemptUsage is Herder PR B's per-turn spend list; absent on 0.14.0.
	AttemptUsage []attemptUsage `json:"attempt_usage,omitempty"`
}

// runReply decodes a status or verify reply's data; Message carries a
// rejection (herder renders Output::Rejection as data.message). Verification
// and ChangedFiles are Herder PR A's top-level data.verification and
// data.changed_files on a verify reply; both are absent on Herder 0.14.0,
// where the readers fall back to the run object and the local checkout.
// ChangedFiles is a pointer so an explicit JSON [] stays distinct from an
// absent field.
type runReply struct {
	Run          runView       `json:"run"`
	Message      string        `json:"message"`
	Verification *verification `json:"verification,omitempty"`
	ChangedFiles *[]string     `json:"changed_files,omitempty"`
}

// directStatusData decodes the pre-verify status reply of a direct call.
type directStatusData struct {
	statusData
	Run runView `json:"run"`
}

// rateLimitEvidence lists the strict rate-limit phrases Herder writes into
// observation.evidence on versions that predate the structured
// rate_limited/retry_after_seconds fields. A bare "429" never matches: it
// appears in ordinary numbers, line counts and timestamps.
var rateLimitEvidence = []string{
	"http status 429",
	"status code 429",
	"rate_limit_exceeded",
	"rate limit exceeded",
	"too many requests",
}

// rateLimitFromEvidence reports whether Herder's observation.evidence text
// carries one of the strict rate-limit phrases.
func rateLimitFromEvidence(evidence string) bool {
	s := strings.ToLower(evidence)
	for _, phrase := range rateLimitEvidence {
		if strings.Contains(s, phrase) {
			return true
		}
	}
	return false
}

// rateLimited reports whether any of the reply's structured flags or its
// observation evidence names an HTTP 429, and the retry-after to honour.
func (d statusData) rateLimited() (bool, int) {
	if d.RateLimited || d.Observation.RateLimited {
		return true, d.RetryAfterSecs
	}
	return rateLimitFromEvidence(d.Observation.Evidence), d.RetryAfterSecs
}

// rateLimited reports the wait reply's own 429 signal: the top-level fields
// or the first run entry's, whatever the state it settled in.
func (d waitData) rateLimited() (bool, int) {
	if d.RateLimited {
		return true, d.RetryAfterSecs
	}
	if len(d.Runs) > 0 && d.Runs[0].RateLimited {
		return true, d.Runs[0].RetryAfterSecs
	}
	return false, 0
}

// synthesizedRateLimit builds the retryable rate_limited detail an older
// Herder's legacy 429 flags imply.
func synthesizedRateLimit(retryAfterSecs int) *FailureDetail {
	return &FailureDetail{Class: "rate_limited", Retryable: true, HTTPStatus: 429, RetryAfterSeconds: retryAfterSecs}
}

// sumAttemptUsage sums the authoritative per-turn spend of turns 1..=lastTurn
// into one usage, for a re-attached attempt whose earlier turns this
// invocation did not witness. A turn with no reported entry makes the total
// unknown (fail closed) through MergeUsage; no entries at all (Herder
// 0.14.0) reads as no reported usage.
func sumAttemptUsage(entries []attemptUsage, lastTurn int) *engine.Usage {
	var sum *engine.Usage
	for turn := 1; turn <= lastTurn; turn++ {
		u := usageForTurn(entries, turn)
		if turn == 1 {
			sum = u
			continue
		}
		sum = engine.MergeUsage(sum, u)
	}
	return sum
}
