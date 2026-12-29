package engine

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"sync"
	"time"
)

// ProgressEventType is the kind of one progress.jsonl line.
type ProgressEventType string

const (
	ProgressStart      ProgressEventType = "start"
	ProgressPhase      ProgressEventType = "phase"
	ProgressQueued     ProgressEventType = "queued"
	ProgressLaunched   ProgressEventType = "launched"
	ProgressCorrecting ProgressEventType = "correcting"
	ProgressPlan       ProgressEventType = "plan"
)

// PlanStage is one stage of a plan([...]) declaration: its display name and
// whether the stage is optional (declared with a trailing "?").
type PlanStage struct {
	Name     string `json:"name"`
	Optional bool   `json:"optional,omitempty"`
}

// progressLine is the JSON wire format of one progress.jsonl line. Field
// names, order and omitempty tags are the persisted contract: progress.jsonl
// bytes must not change by a single byte.
type progressLine struct {
	Type    string      `json:"type"`
	Time    string      `json:"time"`
	Title   string      `json:"title,omitempty"`   // phase
	Key     string      `json:"key,omitempty"`     // queued, launched, correcting
	Path    string      `json:"path,omitempty"`    // queued
	Label   string      `json:"label,omitempty"`   // queued
	Phase   string      `json:"phase,omitempty"`   // queued
	Route   *routeJSON  `json:"route,omitempty"`   // queued
	Attempt int         `json:"attempt,omitempty"` // launched, correcting
	RunRef  string      `json:"run_ref,omitempty"` // launched, correcting
	Stages  []PlanStage `json:"stages,omitempty"`  // plan
	// Reason names why a queued call is waiting ("slots", "cooldown",
	// "pace") when the per-model slot pool is in play. Additive omitempty:
	// an empty reason keeps every existing queued line byte-identical.
	Reason string `json:"reason,omitempty"` // queued
}

// ProgressEvent is one line of <RunDir>/progress.jsonl: non-authoritative UI
// telemetry for the live progress view. Replay never reads this file — the
// journal stays the only authority — so a lost or torn event can never change
// what a run does, only what a viewer shows. Time is parsed once at
// ReadProgress (zero when missing or unparseable) and Route is a value, so
// readers never re-parse a timestamp or guard a nil pointer.
type ProgressEvent struct {
	Type    ProgressEventType
	Time    time.Time
	Title   string      // phase
	Key     string      // queued, launched, correcting
	Path    string      // queued
	Label   string      // queued
	Phase   string      // queued
	Route   Route       // queued
	Attempt int         // launched, correcting
	RunRef  string      // launched, correcting
	Stages  []PlanStage // plan
	Reason  string      // queued: why the call is waiting
}

func progressPath(runDir string) string { return filepath.Join(runDir, "progress.jsonl") }

// progressLog is the best-effort append-only progress.jsonl writer. Every
// error is ignored by design: telemetry must never fail a workflow or affect
// crash safety. The file is opened lazily on the first event, so a run that
// emits nothing leaves no file behind.
type progressLog struct {
	mu   sync.Mutex
	path string
	f    *os.File
}

func newProgressLog(runDir string) *progressLog { return &progressLog{path: progressPath(runDir)} }

// emitLine appends one event line, ignoring every error.
func (p *progressLog) emitLine(ln progressLine) {
	b, err := json.Marshal(ln)
	if err != nil {
		return
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.f == nil {
		f, err := os.OpenFile(p.path, os.O_CREATE|os.O_APPEND|os.O_RDWR, 0o644)
		if err != nil {
			return
		}
		// Repair a torn tail left by a crash so the next line cannot fuse
		// onto partial bytes; readers also skip malformed lines.
		if st, err := f.Stat(); err == nil && st.Size() > 0 {
			var last [1]byte
			if _, err := f.ReadAt(last[:], st.Size()-1); err == nil && last[0] != '\n' {
				_, _ = f.Write([]byte("\n"))
			}
		}
		p.f = f
	}
	_, _ = p.f.Write(append(b, '\n'))
}

// emitStart marks one Run invocation: progress.jsonl appends across resumes,
// so a viewer uses the latest "start" to tell this invocation's queued events
// from an earlier invocation's abandoned ones.
func (p *progressLog) emitStart() {
	p.emitLine(progressLine{Type: string(ProgressStart), Time: now()})
}

// emitPhase records a phase() title.
func (p *progressLog) emitPhase(title string) {
	p.emitLine(progressLine{Type: string(ProgressPhase), Time: now(), Title: title})
}

// emitQueued records a call waiting for a cap slot, before any journal line
// exists. The route rides along so a viewer can show where the call will run;
// reason names the per-model pool wait when there is one, and stays empty
// otherwise so the line is byte-identical to earlier drovers.
func (p *progressLog) emitQueued(key, path, label, phase, reason string, route Route) {
	rj := routeOf(route)
	p.emitLine(progressLine{Type: string(ProgressQueued), Time: now(), Key: key, Path: path,
		Label: label, Phase: phase, Route: &rj, Reason: reason})
}

// emitLaunched records the executor's live backend run ID for an attempt.
func (p *progressLog) emitLaunched(key string, attempt int, runRef string) {
	p.emitLine(progressLine{Type: string(ProgressLaunched), Time: now(), Key: key, Attempt: attempt, RunRef: runRef})
}

// emitCorrecting records an attempt entering its corrective turn: a schema
// correction for a review call, a verification repair for a direct call.
// path, label, phase and route ride along so a viewer can place the attempt
// without the dispatch line; runRef is the backend run the correction rides
// on.
func (p *progressLog) emitCorrecting(key, path, label, phase string, route Route, attempt int, runRef string) {
	rj := routeOf(route)
	p.emitLine(progressLine{Type: string(ProgressCorrecting), Time: now(), Key: key, Path: path,
		Label: label, Phase: phase, Route: &rj, Attempt: attempt, RunRef: runRef})
}

// emitPlan records the upfront pipeline tree declared by plan([...]). It goes
// to progress.jsonl only, never journal.jsonl: the journal fails closed on
// unknown line types, and the plan is UI telemetry, not replay authority.
func (p *progressLog) emitPlan(stages []PlanStage) {
	p.emitLine(progressLine{Type: string(ProgressPlan), Time: now(), Stages: stages})
}

func (p *progressLog) close() {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.f != nil {
		_ = p.f.Close()
		p.f = nil
	}
}

// ReadProgress returns the run's progress events, read-only. A missing file
// reads as empty; torn, malformed or unknown-type lines are skipped so a
// partial telemetry write never breaks a viewer. It never creates, truncates
// or writes the file.
func ReadProgress(runDir string) ([]ProgressEvent, error) {
	data, err := os.ReadFile(progressPath(runDir))
	if err != nil {
		if os.IsNotExist(err) {
			return nil, nil
		}
		return nil, err
	}
	var out []ProgressEvent
	for _, ln := range bytes.Split(data, []byte("\n")) {
		if len(bytes.TrimSpace(ln)) == 0 {
			continue
		}
		var pl progressLine
		if err := json.Unmarshal(ln, &pl); err != nil {
			continue
		}
		e := ProgressEvent{
			Type:    ProgressEventType(pl.Type),
			Title:   pl.Title,
			Key:     pl.Key,
			Path:    pl.Path,
			Label:   pl.Label,
			Phase:   pl.Phase,
			Attempt: pl.Attempt,
			RunRef:  pl.RunRef,
			Stages:  pl.Stages,
			Reason:  pl.Reason,
		}
		switch e.Type {
		case ProgressStart, ProgressPhase, ProgressQueued, ProgressLaunched, ProgressCorrecting, ProgressPlan:
		default:
			continue // unknown event type
		}
		if pl.Time != "" {
			if t, err := time.Parse(time.RFC3339Nano, pl.Time); err == nil {
				e.Time = t
			}
		}
		if pl.Route != nil {
			e.Route = routeFromJSON(*pl.Route)
		}
		out = append(out, e)
	}
	return out, nil
}
