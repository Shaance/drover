package main

import (
	"errors"
	"fmt"
	"net/http"
	"os"
	"time"

	"github.com/Shaance/drover/internal/checkout"
	"github.com/Shaance/drover/internal/proc"
)

// runSummary is one /api/runs row: the flat fields app.js's normalizeRunSummary
// reads. Failed sums every bad call state; the client's summary path counts
// only this one field.
type runSummary struct {
	RunID      string         `json:"run_id"`
	Title      string         `json:"title,omitempty"`
	Repo       string         `json:"repo"`
	RepoName   string         `json:"repo_name"`
	Script     string         `json:"script"`
	Workflow   string         `json:"workflow"`
	Status     string         `json:"status"`
	Live       bool           `json:"live"`
	Started    string         `json:"started"`
	Finished   string         `json:"finished,omitempty"`
	ElapsedS   float64        `json:"elapsed_s"`
	SlotsUsed  int            `json:"slots_used"`
	SlotsCap   int            `json:"slots_cap"`
	Queued     int            `json:"queued"`
	Running    int            `json:"running"`
	Correcting int            `json:"correcting"`
	Done       int            `json:"done"`
	Seen       int            `json:"seen"`
	Failed     int            `json:"failed"`
	Stalled    bool           `json:"stalled"`
	Phases     []*phaseView   `json:"phases,omitempty"`
	Plan       []planStage    `json:"plan,omitempty"`
	Landed     []landedRecord `json:"landed,omitempty"`
	HasResult  bool           `json:"has_result"`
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
	live := perr == nil && held && m.Status == "running"
	status := m.Status
	if status == "running" && !live {
		status = "orphaned"
	}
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
		if row.Done != nil {
			sum.Done = *row.Done
		}
		if row.Seen != nil {
			sum.Seen = *row.Seen
		}
		if row.Failed != nil {
			sum.Failed = *row.Failed
		}
		if row.ElapsedS != nil {
			sum.ElapsedS = *row.ElapsedS
		}
		sum.HasResult = row.Status == "ok" && hasResultFile(dir)
		sum.Landed, _ = readLandedForWeb(dir)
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
	sum.HasResult = m.Status == "ok" && !wr.live && hasResultFile(wr.dir)
	sum.ElapsedS = snap.ElapsedS
	sum.SlotsUsed, sum.SlotsCap = snap.SlotsUsed, snap.SlotsCap
	sum.Queued, sum.Running, sum.Correcting = snap.Counts.Queued, snap.Counts.Running, snap.Counts.Correcting
	sum.Failed = snap.Counts.Failed + snap.Counts.VerifyFailed + snap.Counts.Unresolved
	sum.Stalled = snap.Stalled
	sum.Phases = snap.Phases
	sum.Plan = snap.Plan
	sum.Landed, _ = readLandedForWeb(wr.dir)
	for _, p := range snap.Phases {
		sum.Done += p.Done
		sum.Seen += p.Seen
	}
	return sum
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
		HasResult: m.Status == "ok" && !wr.live && hasResultFile(wr.dir),
	}
	d.Landed, _ = readLandedForWeb(wr.dir)
	return d
}
