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

// callState is the closed set of call states a snapshot can show. The
// underlying string is the wire format in --json; the typed constants make
// arbitrary states unrepresentable and catch-all switch defaults useless.
type callState string

const (
	stQueued       callState = "queued"
	stRunning      callState = "running"
	stCorrecting   callState = "correcting"
	stOK           callState = "ok"
	stSchemaNull   callState = "schema_null"
	stFailed       callState = "failed"
	stVerifyFailed callState = "verify_failed"
	stUnresolved   callState = "unresolved"
)

// stateInfo is one callState's whole classification. Every per-state question
// the package asks — label, rank, glyph, in-flight/settled/success — reads
// this table, so a new state is one row rather than a new case in eight
// switches.
type stateInfo struct {
	label    string // plain-English rendering for humans
	glyph    string // compact TTY width-1 status glyph
	rank     int    // row order within a phase: bad news first, ok last
	inFlight bool   // an open attempt the executor is working on
	settled  bool   // reached a terminal state; its settle may date a duration
	success  bool   // settled with a usable result
}

// callStateInfo is the authoritative classification of the closed callState
// domain.
var callStateInfo = map[callState]stateInfo{
	stQueued:       {label: string(stQueued), glyph: "…", rank: 4},
	stRunning:      {label: string(stRunning), glyph: "●", rank: 3, inFlight: true},
	stCorrecting:   {label: string(stCorrecting), glyph: "◐", rank: 2, inFlight: true},
	stOK:           {label: string(stOK), glyph: "✓", rank: 5, settled: true, success: true},
	stSchemaNull:   {label: "null after retry", glyph: "◌", rank: 6, settled: true, success: true},
	stFailed:       {label: string(stFailed), glyph: "✗", rank: 1, settled: true},
	stVerifyFailed: {label: "verify failed (terminal)", glyph: "✗", rank: 1, settled: true},
	stUnresolved:   {label: "needs check (interrupted launch)", glyph: "!", rank: 0, settled: true},
}

// allCallStates lists every callState for table-completeness testing.
var allCallStates = []callState{stQueued, stRunning, stCorrecting, stOK, stSchemaNull, stFailed, stVerifyFailed, stUnresolved}

// info returns the state's table row. An unknown state — a wire value from a
// newer producer — reads as no classification at all, so it can never be
// mistaken for a live attempt or a usable result.
func (s callState) info() stateInfo {
	if i, ok := callStateInfo[s]; ok {
		return i
	}
	return stateInfo{rank: stateInfoFallbackRank}
}

// stateInfoFallbackRank is the row order an unclassified state takes: last,
// behind every known state.
const stateInfoFallbackRank = 7

// label is the plain-English rendering of a state for humans.
func (s callState) label() string {
	if i := s.info(); i.label != "" {
		return i.label
	}
	return string(s)
}

// isInFlight reports whether the call is actively running or correcting.
func (s callState) isInFlight() bool { return s.info().inFlight }

// isOpen reports whether the call has not settled yet: queued, running or
// correcting.
func (s callState) isOpen() bool { return s == stQueued || s.isInFlight() }

// isSettled reports the closed set of settled call states. A key's Settled
// time keeps a prior attempt's settle while a newer attempt is open, so only
// settled states may contribute their settle to durations.
func (s callState) isSettled() bool { return s.info().settled }

// isSuccess reports whether the call settled with a usable result: ok or
// null after retry.
func (s callState) isSuccess() bool { return s.info().success }

// rank orders rows within a phase: needs-check and failed first, then
// correcting, running (oldest first), queued, and settled ok last.
func (s callState) rank() int { return s.info().rank }

// glyph is the state's width-1 status glyph for the compact TTY view.
func (s callState) glyph() string { return s.info().glyph }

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
	State        callState `json:"state"`
	StateLabel   string    `json:"state_label"`
	ElapsedS     float64   `json:"elapsed_s"`
	DispatchedAt string    `json:"dispatched_at,omitempty"`
	SettledAt    string    `json:"settled_at,omitempty"`
	HerderRunID  string    `json:"herder_run_id,omitempty"`
	RequestID    string    `json:"request_id,omitempty"` // additive: recovery identity for open/unresolved rows
	Worktree     string    `json:"worktree,omitempty"`
	LastActivity string    `json:"last_activity,omitempty"`
	QuietS       *float64  `json:"quiet_s,omitempty"`
	Error        string    `json:"error,omitempty"`
	Superseded   bool      `json:"superseded"`
	// Kind and Verify project the direct-call settle record: the call kind
	// ("direct" for implement(), omitted for review calls) and the
	// verification receipt (verdict, scope, checks, changed files,
	// tree_oid, out_of_scope). Both additive and omitempty, so review-only
	// snapshots keep their exact bytes.
	Kind   engine.CallKind       `json:"kind,omitempty"`
	Verify *engine.VerifyReceipt `json:"verify,omitempty"`
	// Tokens, CostUSD, EffectiveModel and UsageUnknown project the settle
	// line's reported spend; all omitempty, so runs without usage keep their
	// snapshot bytes identical.
	Tokens         *int64   `json:"tokens,omitempty"`
	CostUSD        *float64 `json:"cost_usd,omitempty"`
	EffectiveModel string   `json:"effective_model,omitempty"`
	UsageUnknown   string   `json:"usage_unknown,omitempty"`
	// WaitReason is the queued call's per-model slot wait ("slots",
	// "cooldown" or "pace"), additive omitempty from progress.jsonl.
	WaitReason string `json:"wait_reason,omitempty"`

	reqID        string    // herder request ID, for open/unresolved rows
	baseSHA      string    // the call's own journaled direct base, "" for a legacy journal
	supersededBy int       // attempt that superseded this one
	startedAt    time.Time // dispatch or queue time, for refresh and sorting
	settled      time.Time
	activityAt   time.Time // event stream mtime; zero means no output yet
	noStream     bool      // executor records no event stream (claude)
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

// planStageStatus is the closed set of statuses a planned stage can show.
type planStageStatus string

const (
	planDone    planStageStatus = "done"
	planActive  planStageStatus = "active"
	planFailed  planStageStatus = "failed"
	planSkipped planStageStatus = "skipped"
	planPending planStageStatus = "pending"
)

// planStage is one stage of the upfront plan([...]) tree, projected from the
// progress.jsonl "plan" event and the run's calls. Status is computed by
// projectPlan in rollup.go.
type planStage struct {
	Name     string          `json:"name"`
	Optional bool            `json:"optional,omitempty"`
	Status   planStageStatus `json:"status"`
	Done     int             `json:"done,omitempty"`
	Seen     int             `json:"seen,omitempty"`
	WallS    float64         `json:"wall_s,omitempty"`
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
	Title             string       `json:"title,omitempty"`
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
	Plan              []planStage  `json:"plan,omitempty"`
	// TotalTokens, TotalCostUSD, TokensPartial and CostPartial aggregate the
	// spend of ALL journaled settles plus open attempts' durable turn_usage
	// lines, superseded attempts included; all omitempty, so runs without
	// usage keep their snapshot bytes identical. The partial markers are per
	// dimension: an exact token total never carries a cost partiality marker.
	TotalTokens   *int64   `json:"total_tokens,omitempty"`
	TotalCostUSD  *float64 `json:"total_cost_usd,omitempty"`
	TokensPartial bool     `json:"tokens_partial,omitempty"`
	CostPartial   bool     `json:"cost_partial,omitempty"`

	hasMeta    bool
	started    time.Time
	stallFrom  time.Time
	herderDir  string
	lastSettle time.Time
	// rawPlan holds the first plan() declaration from progress.jsonl and
	// latestPhase the most recent phase() title; projectPlan computes the
	// displayed Plan from them after countAndGroup.
	rawPlan     []engine.PlanStage
	latestPhase string
}

// isOrphaned reports whether the run's drover process exited while the run
// was still marked running: meta.json exists, the status is "running", and
// the lock is not held.
func (s *snapshot) isOrphaned() bool {
	return s.hasMeta && s.Status == "running" && !s.Alive
}

// classifyRun is the one owner of "what is this run's status right now?": a run
// whose meta says running while its lock is free is orphaned, not live. The ls
// scan and the web run loader both read it.
func classifyRun(status string, held bool) (display string, live bool) {
	if status != "running" {
		return status, false
	}
	if held {
		return status, true
	}
	return "orphaned", false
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
		s.Title = m.Title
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
	// One read of journal.jsonl for both the per-key states and the spend
	// totals, so calls and totals come from the same frame; the totals
	// aggregate every journaled settle plus open attempts' durable
	// turn_usage lines, superseded attempts included.
	states, sum, err := engine.ReadStateAndUsage(runDir)
	if err != nil {
		return nil, err
	}
	s.TotalTokens, s.TotalCostUSD = sum.Tokens, sum.CostUSD
	s.TokensPartial, s.CostPartial = sum.TokensPartial, sum.CostPartial
	// Telemetry is supplementary: an unreadable progress.jsonl (permission
	// error, a directory in its place) never hides the authoritative
	// journal, it just leaves the queued/launched glosses empty.
	events, err := engine.ReadProgress(runDir)
	if err != nil {
		events = nil
	}
	// The plan declaration and the latest phase title ride the same
	// telemetry: the first "plan" event wins (a resume re-emits nothing),
	// and the latest "phase" event marks the currently active stage.
	for _, e := range events {
		if e.Type == engine.ProgressPlan && s.rawPlan == nil {
			s.rawPlan = e.Stages
		}
		if e.Type == engine.ProgressPhase {
			s.latestPhase = e.Title
		}
	}
	held, pid := false, 0
	if inProcess {
		held, pid = true, os.Getpid()
	} else if h, p, err := proc.Probe(lockPath(runDir)); err == nil {
		held, pid = h, p
	}
	s.Alive = held
	s.PID = pid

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
		if e.Type == engine.ProgressStart {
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
		if e.Type == engine.ProgressQueued && !journalKeys[e.Key] && !journalPaths[e.Path] {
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
	s.countAndGroup()
	s.projectPlan()
	for _, c := range s.Calls {
		c.RequestID = c.reqID // additive --json identity for open/unresolved rows
	}
	s.computeStall(states, now)
	s.ElapsedS = s.runElapsed(now)
	s.RecommendedAction = s.recommend()
	return s, nil
}

// projectCall builds the view of one journaled attempt.
