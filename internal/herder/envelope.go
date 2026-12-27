package herder

import (
	"encoding/json"
	"fmt"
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
	Outcome  string `json:"outcome"`
	TimedOut bool   `json:"timed_out"`
	Runs     []struct {
		State   string `json:"state"`
		Attempt int    `json:"attempt"`
	} `json:"runs"`
}

// statusData carries the run's state; the turn names are checked at the
// report, which every settling path reads.
type statusData struct {
	Outcome     string `json:"outcome"`
	Observation struct {
		State string `json:"state"`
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
	} `json:"run"`
	Report struct {
		Content string `json:"content"`
	} `json:"report"`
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
}

// runReply decodes a status or verify reply's data; Message carries a
// rejection (herder renders Output::Rejection as data.message).
type runReply struct {
	Run     runView `json:"run"`
	Message string  `json:"message"`
}

// directStatusData decodes the pre-verify status reply of a direct call.
type directStatusData struct {
	Outcome     string `json:"outcome"`
	Observation struct {
		State string `json:"state"`
	} `json:"observation"`
	Run runView `json:"run"`
}
