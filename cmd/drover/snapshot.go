package main

import (
	"cmp"
	"maps"
	"os"
	"slices"
	"time"

	"github.com/Shaance/drover/internal/engine"
	"github.com/Shaance/drover/internal/proc"
)

const (
	stQueued       = "queued"
	stRunning      = "running"
	stCorrecting   = "correcting"
	stOK           = "ok"
	stSchemaNull   = "schema_null"
	stFailed       = "failed"
	stVerifyFailed = "verify_failed"
	stUnresolved   = "unresolved"
)

// stateLabel is the plain-English rendering of a state for humans.
func stateLabel(state string) string {
	switch state {
	case stSchemaNull:
		return "null after retry"
	case stVerifyFailed:
		return "verify failed (terminal)"
	case stUnresolved:
		return "needs check (interrupted launch)"
	default:
		return state
	}
}

// isTerminalState reports the closed set of settled call states; queued,
// running and correcting are open. A key's Settled time keeps a prior
// attempt's settle while a newer attempt is open, so only terminal states
// may contribute their settle to durations.
func isTerminalState(state string) bool {
	switch state {
	case stOK, stSchemaNull, stFailed, stVerifyFailed, stUnresolved:
		return true
	}
	return false
}

type routeView struct {
	Executor string `json:"executor"`
	Model    string `json:"model"`
	Effort   string `json:"effort"`
}

// callView is one call attempt: the headline attempt of a path, a superseded
// diagnostic, or a queued call that has no journal line yet.
type callView struct {
	Path         string    `json:"path"`
	Key          string    `json:"key"`
	Label        string    `json:"label"`
	Phase        string    `json:"phase"`
	Route        routeView `json:"route"`
	Attempt      int       `json:"attempt"`
	State        string    `json:"state"`
	StateLabel   string    `json:"state_label"`
	ElapsedS     float64   `json:"elapsed_s"`
	DispatchedAt string    `json:"dispatched_at,omitempty"`
	SettledAt    string    `json:"settled_at,omitempty"`
	HerderRunID  string    `json:"herder_run_id,omitempty"`
	Worktree     string    `json:"worktree,omitempty"`
	LastActivity string    `json:"last_activity,omitempty"`
	QuietS       *float64  `json:"quiet_s,omitempty"`
	Error        string    `json:"error,omitempty"`
	Superseded   bool      `json:"superseded"`

	reqID        string    // herder request ID, for open/unresolved rows
	supersededBy int       // attempt that superseded this one
	dispatched   time.Time // raw times, for refresh and sorting
	settled      time.Time
	queuedAt     time.Time
	activityAt   time.Time // event stream mtime
	noStream     bool      // executor records no event stream (claude)
	noActivity   bool      // stream file not written yet
}

type phaseView struct {
	Name     string  `json:"name"`
	Done     int     `json:"done"`
	Seen     int     `json:"seen"`
	Failed   int     `json:"failed"`
	Queued   int     `json:"queued"`
	Complete bool    `json:"complete"`
	WallS    float64 `json:"wall_s"`
}

type countsView struct {
	Queued       int `json:"queued"`
	Running      int `json:"running"`
	Correcting   int `json:"correcting"`
	OK           int `json:"ok"`
	SchemaNull   int `json:"schema_null"`
	Failed       int `json:"failed"`
	VerifyFailed int `json:"verify_failed"`
	Unresolved   int `json:"unresolved"`
}

type snapshot struct {
	RunID             string       `json:"run_id"`
	Script            string       `json:"script"`
	Status            string       `json:"status"`
	Alive             bool         `json:"alive"`
	PID               int          `json:"pid"`
	ElapsedS          float64      `json:"elapsed_s"`
	SlotsUsed         int          `json:"slots_used"`
	SlotsCap          int          `json:"slots_cap"`
	Counts            countsView   `json:"counts"`
	Stalled           bool         `json:"stalled"`
	StallAgeS         float64      `json:"stall_age_s,omitempty"`
	RecommendedAction string       `json:"recommended_action"`
	Routes            []string     `json:"routes"`
	Phases            []*phaseView `json:"phases"`
	Calls             []*callView  `json:"calls"`

	hasMeta    bool
	orphaned   bool
	noCalls    bool
	started    time.Time
	stallFrom  time.Time
	stallPID   int
	herderDir  string
	lastSettle time.Time
}

// buildSnapshot reads one frame of runDir. inProcess marks the caller as the
// run's own drover process (the live run/resume view): the lock is then held
// by definition, so no probe is needed.
func buildSnapshot(runDir, runID string, now time.Time, inProcess bool) (*snapshot, error) {
	s := &snapshot{RunID: runID, Status: "unknown"}
	m, err := readMeta(runDir)
	if err != nil && !os.IsNotExist(err) {
		return nil, err
	}
	s.hasMeta = err == nil
	if s.hasMeta {
		s.Script = m.ScriptName
		if m.Status != "" {
			s.Status = m.Status
		}
		s.SlotsCap = m.Cap
		s.herderDir = m.HerderStateDir
		pairs, err := routePairs(m)
		if err != nil {
			return nil, err
		}
		s.Routes = pairs
		if t, err := time.Parse(time.RFC3339Nano, m.Started); err == nil {
			s.started = t
		}
	}
	states, err := engine.ReadState(runDir)
	if err != nil {
		return nil, err
	}
	// Telemetry is supplementary: an unreadable progress.jsonl (permission
	// error, a directory in its place) never hides the authoritative
	// journal, it just leaves the queued/launched glosses empty.
	events, err := engine.ReadProgress(runDir)
	if err != nil {
		events = nil
	}
	held, pid := false, 0
	if inProcess {
		held, pid = true, os.Getpid()
	} else if h, p, err := proc.Probe(lockPath(runDir)); err == nil {
		held, pid = h, p
	}
	s.Alive = held
	s.PID = pid
	s.orphaned = s.hasMeta && s.Status == "running" && !held

	// Headline attempt per path, exactly the rule status has always used.
	byPath := map[string][]engine.CallState{}
	for _, cs := range states {
		byPath[cs.Path] = append(byPath[cs.Path], cs)
	}
	journalKeys := map[string]bool{}
	journalPaths := map[string]bool{}
	for _, cs := range states {
		journalKeys[cs.Key] = true
		journalPaths[cs.Path] = true
	}
	for _, path := range slices.Sorted(maps.Keys(byPath)) {
		group := byPath[path]
		latest := group[0]
		for _, cs := range group[1:] {
			if laterAttempt(cs, latest) {
				latest = cs
			}
		}
		s.Calls = append(s.Calls, s.projectCall(latest, events, now, runID, false, 0))
		for _, cs := range group {
			if cs.Key == latest.Key {
				continue
			}
			// Only open and unresolved superseded attempts stay visible as
			// diagnostics; a superseded settle is history.
			if cs.Status != "" && cs.Status != engine.StatusUnresolved {
				continue
			}
			s.Calls = append(s.Calls, s.projectCall(cs, events, now, runID, true, latest.Attempt))
		}
	}
	// Queued calls have no journal line yet: only progress.jsonl sees them.
	// They are shown while the run is live or orphaned; once the run finished
	// they were refused or never reached, and resume re-derives them. Only
	// events since the latest invocation's "start" marker count: progress.jsonl
	// appends across resumes, and an abandoned queued event from an earlier
	// crashed or interrupted invocation must never be resurrected as active.
	lastStart := -1
	for i, e := range events {
		if e.Type == "start" {
			lastStart = i
		}
	}
	queuedByPath := map[string]engine.ProgressEvent{}
	for _, e := range events[lastStart+1:] {
		// The journal wins over telemetry by key AND by path: a rerouted
		// path (route change means a new key) whose old key is journaled
		// shows once, as its journaled headline, until the new dispatch
		// lands — never as two non-superseded rows. Deduplicating queued
		// events by path as well preserves the one-headline-per-path rule
		// when telemetry emits multiple queued keys for one unjournaled path.
		if e.Type == "queued" && !journalKeys[e.Key] && !journalPaths[e.Path] {
			slot := e.Path
			if slot == "" {
				slot = e.Key
			}
			queuedByPath[slot] = e
		}
	}
	if !s.hasMeta || s.Status == "running" {
		// Sorted by (key, path): map iteration order must never shuffle
		// calls[], and distinct paths sharing one key all survive instead
		// of being nondeterministically overwritten in a re-keyed map.
		queued := slices.Collect(maps.Values(queuedByPath))
		slices.SortFunc(queued, func(a, b engine.ProgressEvent) int {
			if c := cmp.Compare(a.Key, b.Key); c != 0 {
				return c
			}
			return cmp.Compare(a.Path, b.Path)
		})
		for _, e := range queued {
			s.Calls = append(s.Calls, s.projectQueued(e, now))
		}
	}
	s.noCalls = len(s.Calls) == 0
	s.countAndGroup()
	s.computeStall(states, held, pid, now)
	s.ElapsedS = s.runElapsed(now)
	s.RecommendedAction = s.recommend()
	return s, nil
}

// projectCall builds the view of one journaled attempt.
