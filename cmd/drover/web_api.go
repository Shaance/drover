package main

import (
	"errors"
	"fmt"
	"math"
	"net/http"
	"os"
	"path/filepath"
	"time"

	"github.com/Shaance/drover/internal/checkout"
	"github.com/Shaance/drover/internal/engine"
	"github.com/Shaance/drover/internal/proc"
)

// runSummary is one /api/runs row: the flat fields app.js's normalizeRunSummary
// reads. Failed sums every bad call state; the client's summary path counts
// only this one field.
type runSummary struct {
	RunID      string             `json:"run_id"`
	Title      string             `json:"title,omitempty"`
	Repo       string             `json:"repo"`
	RepoName   string             `json:"repo_name"`
	Script     string             `json:"script"`
	Workflow   string             `json:"workflow"`
	Status     string             `json:"status"`
	Live       bool               `json:"live"`
	Started    string             `json:"started"`
	Finished   string             `json:"finished,omitempty"`
	ElapsedS   float64            `json:"elapsed_s"`
	SlotsUsed  int                `json:"slots_used"`
	SlotsCap   int                `json:"slots_cap"`
	Queued     int                `json:"queued"`
	Running    int                `json:"running"`
	Correcting int                `json:"correcting"`
	Done       int                `json:"done"`
	Seen       int                `json:"seen"`
	Failed     int                `json:"failed"`
	Stalled    bool               `json:"stalled"`
	StallAgeS  float64            `json:"stall_age_s,omitempty"`
	Phases     []*phaseView       `json:"phases,omitempty"`
	Plan       []planStage        `json:"plan,omitempty"`
	Landed     []landedRecord     `json:"landed,omitempty"`
	HasResult  bool               `json:"has_result"`
	ActiveCall *activeCallSummary `json:"active_call,omitempty"`
}

// activeCallSummary is the live overview's heartbeat source: the lead in-flight
// call's own projected fields, so the card renders a real heartbeat before the
// client has ever loaded the run's snapshot.
type activeCallSummary struct {
	Label        string          `json:"label"`
	Route        string          `json:"route"`
	State        string          `json:"state"`
	Kind         engine.CallKind `json:"kind,omitempty"`
	LastActivity string          `json:"last_activity,omitempty"`
	QuietS       *int            `json:"quiet_s,omitempty"`
}

// runsPayload is the /api/runs body and the SSE "runs" event payload.
type runsPayload struct {
	GeneratedAt string       `json:"generated_at"`
	Runs        []runSummary `json:"runs"`
}

// metaSummary is the detail's meta block: meta.json plus the derived display
// fields app.js reads (title, repo_name, workflow, live, pin.Head).
type metaSummary struct {
	RunID      string       `json:"run_id"`
	Title      string       `json:"title,omitempty"`
	Repo       string       `json:"repo"`
	RepoName   string       `json:"repo_name"`
	ScriptName string       `json:"script_name"`
	Workflow   string       `json:"workflow"`
	Status     string       `json:"status"`
	Live       bool         `json:"live"`
	Started    string       `json:"started"`
	Finished   string       `json:"finished,omitempty"`
	Pin        checkout.Pin `json:"pin"`
}

// runDetail is GET /api/runs/{id} and the SSE "snapshot" event payload.
type runDetail struct {
	Meta      metaSummary    `json:"meta"`
	Snapshot  *snapshot      `json:"snapshot"`
	Plan      []planStage    `json:"plan,omitempty"`
	Landed    []landedRecord `json:"landed,omitempty"`
	HasResult bool           `json:"has_result"`
}

// webRun is one loaded run: meta, a fresh snapshot, and the display status (a
// running run with a free lock reads "orphaned", as in ls).
type webRun struct {
	m      *meta
	snap   *snapshot
	dir    string
	status string
	live   bool
}

func (s *webServer) loadMeta(id string) (*meta, string, error) {
	if err := validateRunDir(runsDir(s.stateDir), id); err != nil {
		return nil, "", fmt.Errorf("%w %q", errBadRunID, id)
	}
	dir := runDirPath(s.stateDir, id)
	m, err := readMeta(dir)
	if err != nil {
		if os.IsNotExist(err) {
			err = fmt.Errorf("%w %q", errNoSuchRun, id)
		}
		return nil, "", err
	}
	return m, dir, nil
}

func (s *webServer) loadWebRun(id string, now time.Time) (*webRun, error) {
	m, dir, err := s.loadMeta(id)
	if err != nil {
		return nil, err
	}
	snap, err := buildSnapshot(dir, id, now, false)
	if err != nil {
		return nil, err
	}
	held, _, perr := proc.Probe(lockPath(dir))
	status, live := classifyRun(m.Status, perr == nil && held)
	return &webRun{m: m, snap: snap, dir: dir, status: status, live: live}, nil
}

// writeRunErr maps a load failure to its HTTP status.
func writeRunErr(w http.ResponseWriter, err error) {
	code := http.StatusInternalServerError
	switch {
	case errors.Is(err, errBadRunID):
		code = http.StatusBadRequest
	case errors.Is(err, errNoSuchRun):
		code = http.StatusNotFound
	}
	respondErr(w, code, err.Error())
}

// resolveCallHTTP loads the {id} run and resolves {call}, writing the error
// response itself; ok is false when it did.
func (s *webServer) resolveCallHTTP(w http.ResponseWriter, r *http.Request) (*webRun, *callView, bool) {
	wr, err := s.loadWebRun(r.PathValue("id"), time.Now())
	if err != nil {
		writeRunErr(w, err)
		return nil, nil, false
	}
	c, err := resolveCall(wr.snap, r.PathValue("call"))
	if err != nil {
		respondErr(w, http.StatusNotFound, err.Error())
		return nil, nil, false
	}
	return wr, c, true
}

// runHasResult reports whether a run's result.json is servable: status ok, not
// live, and a regular file per resultFile. Every has_result field reads it.
func runHasResult(status string, live bool, dir string) bool {
	return status == "ok" && !live && hasResultFile(dir)
}

func (s *webServer) handleRuns(w http.ResponseWriter, r *http.Request) {
	respondJSON(w, s.runsPayload(time.Now()))
}

// summarize projects one scan row into its API shape. Live runs get a fresh
// buildSnapshot (tier-2 journal read); finished runs are populated directly
// from tier-1 meta.json with zero journal reads, so 1s SSE ticks stay fast
// even with hundreds of historical runs. A corrupt or vanished run still
// lists with its tier-1 scan fields only.
func (s *webServer) summarize(row runRow, now time.Time) runSummary {
	sum := runSummary{RunID: row.RunID, Repo: row.Repo, RepoName: repoBase(row.Repo),
		Script: row.Script, Workflow: workflowDisplayName(row.Script), Status: row.Status,
		Live: row.Live, Started: row.Started}
	if !row.Live {
		// Finished historical run: tier-1 meta.json only, zero journal reads.
		dir := runDirPath(s.stateDir, row.RunID)
		m, err := readMeta(dir)
		if err != nil {
			return sum
		}
		sum.Title = webRunTitle(m, dir)
		sum.Finished = m.Finished
		// Preserve row.Status (which classifies released-lock "running" as "orphaned").
		sum.Done, sum.Seen, sum.Failed = deref(row.Done), deref(row.Seen), deref(row.Failed)
		sum.ElapsedS = deref(row.ElapsedS)
		sum.HasResult = runHasResult(row.Status, row.Live, dir)
		sum.Landed, _ = readLandedForWeb(dir)
		sum.Phases = s.finishedPhases(dir, m, row)
		return sum
	}
	wr, err := s.loadWebRun(row.RunID, now)
	if err != nil {
		return sum
	}
	m, snap := wr.m, wr.snap
	sum.Title = webRunTitle(m, wr.dir)
	sum.Finished = m.Finished
	sum.Status, sum.Live = wr.status, wr.live
	sum.HasResult = runHasResult(m.Status, wr.live, wr.dir)
	sum.ElapsedS = snap.ElapsedS
	sum.SlotsUsed, sum.SlotsCap = snap.SlotsUsed, snap.SlotsCap
	sum.Queued, sum.Running, sum.Correcting = snap.Counts.Queued, snap.Counts.Running, snap.Counts.Correcting
	sum.Done, sum.Seen, sum.Failed = headlineCounts(snap)
	sum.Stalled = snap.Stalled
	sum.StallAgeS = snap.StallAgeS
	sum.Phases = snap.Phases
	sum.Plan = snap.Plan
	sum.Landed, _ = readLandedForWeb(wr.dir)
	sum.ActiveCall = leadActiveCall(snap.Calls)
	return sum
}

// deref reads an optional scan-row field, zero when the pointer is nil.
func deref[T any](p *T) T {
	var zero T
	if p != nil {
		return *p
	}
	return zero
}

// finishedPhases projects a finished run's phase rollup for the overview's
// STAGES dots. A run that stamped meta.Phases answers with zero journal reads;
// a legacy run lacking them falls back to one engine.ReadState behind the
// (mtime, size) cache, so repeat 1s ticks stay O(1) per run.
func (s *webServer) finishedPhases(dir string, m *meta, row runRow) []*phaseView {
	rollup := m.Phases
	if len(rollup) == 0 {
		rollup = s.cachedLegacyPhases(dir, row.RunID)
	}
	return phasePointers(rollup)
}

// cachedLegacyPhases answers a legacy finished run's phase rollup from the
// bounded cache, computing it from one engine.ReadState on a miss. Any rewrite
// of meta.json or journal.jsonl changes the fingerprint, so stale entries never
// serve.
func (s *webServer) cachedLegacyPhases(dir, runID string) []metaPhase {
	ms, err := os.Stat(metaPath(dir))
	if err != nil {
		return nil
	}
	fp := phaseFingerprint{metaMod: ms.ModTime().UnixNano(), metaSize: ms.Size()}
	if js, jerr := os.Stat(filepath.Join(dir, "journal.jsonl")); jerr == nil {
		fp.journalMod, fp.journalSize = js.ModTime().UnixNano(), js.Size()
	}
	rollup, hit := s.cachedPhases(runID, fp)
	if !hit {
		states, rerr := engine.ReadState(dir)
		if rerr != nil {
			return nil
		}
		rollup = rollupPhases(states)
		s.storePhases(runID, fp, rollup)
	}
	return rollup
}

// phasePointers lifts a phase rollup into runSummary's pointer slice.
func phasePointers(rollup []metaPhase) []*phaseView {
	out := make([]*phaseView, 0, len(rollup))
	for _, p := range rollup {
		out = append(out, &phaseView{Name: p.Name, Done: p.Done, Seen: p.Seen, Failed: p.Failed, Complete: p.Complete})
	}
	return out
}

// leadActiveCall picks the live overview's heartbeat call from the snapshot's
// calls: non-superseded in-flight only, correcting preferred over running, and
// the oldest running call when nothing is correcting.
func leadActiveCall(calls []*callView) *activeCallSummary {
	var lead *callView
	for _, c := range calls {
		if c.Superseded || !c.State.isInFlight() {
			continue
		}
		if lead == nil || (c.State == stCorrecting && lead.State != stCorrecting) ||
			(c.State == lead.State && c.startedAt.Before(lead.startedAt)) {
			lead = c
		}
	}
	if lead == nil {
		return nil
	}
	ac := &activeCallSummary{Label: lead.Label, Route: lead.Route.Model,
		State: string(lead.State), Kind: lead.Kind, LastActivity: lead.LastActivity}
	if lead.QuietS != nil {
		q := int(math.Round(*lead.QuietS))
		ac.QuietS = &q
	}
	return ac
}

func (s *webServer) handleRunDetail(w http.ResponseWriter, r *http.Request) {
	wr, err := s.loadWebRun(r.PathValue("id"), time.Now())
	if err != nil {
		writeRunErr(w, err)
		return
	}
	respondJSON(w, s.detailPayload(wr))
}

// readLandedForWeb returns only landed records with status == "landed",
// never exposing "pending" crash intents as landed to the dashboard.
func readLandedForWeb(runDir string) ([]landedRecord, error) {
	recs, err := readLanded(runDir)
	if err != nil {
		return nil, err
	}
	out := recs[:0]
	for _, r := range recs {
		if r.Status != "pending" {
			out = append(out, r)
		}
	}
	return out, nil
}

func (s *webServer) detailPayload(wr *webRun) runDetail {
	m := wr.m
	d := runDetail{
		Meta: metaSummary{RunID: m.RunID, Title: webRunTitle(m, wr.dir), Repo: m.Repo,
			RepoName: repoBase(m.Repo), ScriptName: m.ScriptName,
			Workflow: workflowDisplayName(m.ScriptName), Status: wr.status, Live: wr.live,
			Started: m.Started, Finished: m.Finished, Pin: m.Pin},
		Snapshot:  wr.snap,
		Plan:      wr.snap.Plan,
		HasResult: runHasResult(m.Status, wr.live, wr.dir),
	}
	d.Landed, _ = readLandedForWeb(wr.dir)
	return d
}
