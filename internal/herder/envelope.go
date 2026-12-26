package herder

import (
	"encoding/json"
	"fmt"
)

// maxRequestID is herder's request ID limit in bytes.
const maxRequestID = 200

// envelope is herder's stable JSON reply: {ok, data, error}. Classification
// reads only structured fields, never the error text or the exit code.
type envelope struct {
	Data  json.RawMessage `json:"data"`
	Error *string         `json:"error"`
}

func parseEnvelope(out []byte) (envelope, error) {
	var e envelope
	if err := json.Unmarshal(out, &e); err != nil {
		return e, fmt.Errorf("unreadable envelope: %w", err)
	}
	return e, nil
}

func (e envelope) errText() string {
	if e.Error == nil {
		return ""
	}
	return *e.Error
}

// observerData decodes an observer reply's data into v. No usable data (null
// or unreadable) is a Go error whatever the exit code said; it never triggers
// a stop. Herder's error text is included when present.
func observerData(env envelope, runErr error, what, runID string, v any) error {
	if len(env.Data) == 0 || string(env.Data) == "null" {
		if text := env.errText(); text != "" {
			if runErr != nil {
				return fmt.Errorf("herder %s %s: %s: %w", what, runID, text, runErr)
			}
			return fmt.Errorf("herder %s %s: %s", what, runID, text)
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
	TimedOut *bool  `json:"timed_out"`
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
// observation can lag behind.
type reportData struct {
	Outcome         string `json:"outcome"`
	ObservedAttempt int    `json:"observed_attempt"`
	Run             struct {
		Attempt int `json:"attempt"`
	} `json:"run"`
	Report *struct {
		Content *string `json:"content"`
	} `json:"report"`
}
