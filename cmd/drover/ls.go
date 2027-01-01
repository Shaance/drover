package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/Shaance/drover/internal/proc"
)

// errNoLiveRuns: resolveRun found no <run> argument and no live run anywhere.
var errNoLiveRuns = errors.New("no live runs anywhere; pass a run ID explicitly (drover ls lists runs)")

// validateRunDir rejects run IDs that could escape the runs directory: empty, a
// separator or ".." inside, or a symlink under runsDir (Lstat never follows it).
func validateRunDir(runsDir, id string) error {
	if !validRunID(id) || strings.Contains(id, "..") {
		return fmt.Errorf("invalid run ID %q", id)
	}
	fi, err := os.Lstat(filepath.Join(runsDir, id))
	if err != nil && !os.IsNotExist(err) {
		return err
	}
	if err == nil && fi.Mode()&os.ModeSymlink != 0 {
		return fmt.Errorf("invalid run ID %q: symlinked run directory refused", id)
	}
	return nil
}

// runRow is one ls listing row: tier-1 meta.json metadata plus the lock probe;
// tier-2 counts are projected only for visible live rows.
type runRow struct {
	RunID    string   `json:"run_id"`
	Script   string   `json:"script"`
	Title    string   `json:"title,omitempty"`
	Repo     string   `json:"repo"`
	Status   string   `json:"status"`
	Live     bool     `json:"live"`
	Started  string   `json:"started"`
	ElapsedS *float64 `json:"elapsed_s,omitempty"`
	Done     *int     `json:"done,omitempty"`
	Seen     *int     `json:"seen,omitempty"`
	Failed   *int     `json:"failed,omitempty"`

	started time.Time
}

// scanRuns is the tier-1 fast scan: ReadDir runsDir, decode meta.json per entry,
// probe the lock via proc.Probe ONLY when meta.Status is "running" (never
// TryLock: read-only). Running with a free lock is orphaned, not live; an
// unreadable meta is corrupt. Rows sort live first, then Started desc.
func scanRuns(stateDir string) ([]runRow, error) {
	dir := runsDir(stateDir)
	ents, err := os.ReadDir(dir)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, nil
		}
		return nil, err
	}
	rows := make([]runRow, 0, len(ents))
	for _, ent := range ents {
		if !ent.IsDir() {
			continue
		}
		id := ent.Name()
		row := runRow{RunID: id, Status: "corrupt"}
		if m, merr := readMeta(filepath.Join(dir, id)); merr == nil {
			held := false
			if m.Status == "running" {
				// Only a run that says it is running needs its lock probed;
				// --json and the human table both read the classification.
				if h, _, perr := proc.Probe(lockPath(filepath.Join(dir, id))); perr == nil {
					held = h
				}
			}
			row.Status, row.Live = classifyRun(m.Status, held)
			row.Script, row.Repo, row.Started = m.ScriptName, m.Repo, m.Started
			row.Title = m.Title
			row.started, _ = time.Parse(time.RFC3339Nano, m.Started)
			if !row.Live {
				// A finished run's summary comes from meta.json alone, zero
				// journal reads; live rows keep the tier-2 projection.
				if m.CallsSeen != nil {
					row.Done, row.Seen, row.Failed = m.CallsDone, m.CallsSeen, m.CallsFailed
				}
				if fin, ferr := time.Parse(time.RFC3339Nano, m.Finished); ferr == nil && !row.started.IsZero() {
					e := round1(fin.Sub(row.started).Seconds())
					row.ElapsedS = &e
				}
			}
		}
		rows = append(rows, row)
	}
	slices.SortStableFunc(rows, func(a, b runRow) int {
		if a.Live != b.Live {
			if a.Live {
				return -1
			}
			return 1
		}
		if c := b.started.Compare(a.started); c != 0 {
			return c
		}
		return strings.Compare(b.RunID, a.RunID)
	})
	return rows, nil
}

// canonicalRepo resolves dir to the physical absolute path the way cmdRun
// records meta.Repo, so repo scope matching compares like with like.
func canonicalRepo(dir string) (string, error) {
	abs, err := absNoClean(dir)
	if err != nil {
		return "", err
	}
	if resolved, rerr := filepath.EvalSymlinks(abs); rerr == nil {
		return resolved, nil
	}
	return abs, nil
}

// resolvedRun is resolveRun's answer: the run plus the repo to display when
// the run was picked outside the caller's repo scope (repo non-empty).
type resolvedRun struct{ id, dir, repo string }

// resolveRun resolves the target run for status, result and logs: an explicit
// <run> (validated), or — when omitted — the single live run per the matrix:
// one live run in the caller's repo (physical match on repoFlag, else cwd)
// wins; else one live run globally wins and its repo is returned for display;
// more than one in the winning scope refuses with the candidates; none
// anywhere returns errNoLiveRuns.
func resolveRun(runArg string, hasArg bool, repoFlag, stateDir string) (resolvedRun, error) {
	if hasArg {
		if err := validateRunDir(runsDir(stateDir), runArg); err != nil {
			return resolvedRun{}, err
		}
		runDir := runDirPath(stateDir, runArg)
		if fi, err := os.Stat(runDir); err != nil || !fi.IsDir() {
			return resolvedRun{}, fmt.Errorf("no such run %s", runArg)
		}
		return resolvedRun{id: runArg, dir: runDir}, nil
	}
	rows, err := scanRuns(stateDir)
	if err != nil {
		return resolvedRun{}, err
	}
	scope := repoFlag
	if scope == "" {
		scope, _ = os.Getwd()
	}
	canon, cerr := canonicalRepo(scope)
	var live, scoped []runRow
	for _, r := range rows {
		if r.Live {
			live = append(live, r)
			if cerr == nil && r.Repo == canon {
				scoped = append(scoped, r)
			}
		}
	}
	pick, global := live, true
	if repoFlag != "" {
		if cerr != nil {
			return resolvedRun{}, fmt.Errorf("repo: %w", cerr)
		}
		pick, global = scoped, false
	} else if len(scoped) > 0 {
		pick, global = scoped, false
	}
	if len(pick) == 0 {
		return resolvedRun{}, errNoLiveRuns
	}
	if len(pick) > 1 {
		ids := make([]string, 0, len(pick))
		for _, r := range pick {
			ids = append(ids, r.RunID)
		}
		return resolvedRun{}, fmt.Errorf("multiple live runs: %s; pass one explicitly", strings.Join(ids, " "))
	}
	res := resolvedRun{id: pick[0].RunID, dir: runDirPath(stateDir, pick[0].RunID)}
	if global {
		res.repo = pick[0].Repo
	}
	return res, nil
}

// scanLiveRuns returns all live runs, optionally filtered to one canonical
// repo path. Rows sort newest first. A repoFilter of "" matches all repos.
func scanLiveRuns(stateDir, repoFilter string) ([]runRow, error) {
	rows, err := scanRuns(stateDir)
	if err != nil {
		return nil, err
	}
	var canon string
	if repoFilter != "" {
		c, err := canonicalRepo(repoFilter)
		if err != nil {
			return nil, err
		}
		canon = c
	}
	var live []runRow
	for _, r := range rows {
		if !r.Live {
			continue
		}
		if canon != "" && r.Repo != canon {
			continue
		}
		live = append(live, r)
	}
	return live, nil
}

// headlineCounts is the one owner of a snapshot's done/seen/failed triple: the
// live ls row and the web overview's live path both read it, so the same run
// reports the same Failed number on either surface. done/seen project the
// phases' Done/Seen (never Done/Total: conditional phases make a total
// unknowable); failed sums every bad settled state, Unresolved included.
func headlineCounts(s *snapshot) (done, seen, failed int) {
	for _, p := range s.Phases {
		done += p.Done
		seen += p.Seen
	}
	return done, seen, s.Counts.Failed + s.Counts.VerifyFailed + s.Counts.Unresolved
}

// projectLiveCounts fills the tier-2 counts and elapsed for one visible live
// row from a fresh snapshot.
func projectLiveCounts(stateDir string, row *runRow, now time.Time) {
	s, err := buildSnapshot(runDirPath(stateDir, row.RunID), row.RunID, now, false)
	if err != nil {
		return
	}
	done, seen, failed := headlineCounts(s)
	row.Done, row.Seen, row.Failed = &done, &seen, &failed
	if !row.started.IsZero() {
		e := round1(now.Sub(row.started).Seconds())
		row.ElapsedS = &e
	}
}

// printLSRows renders the text table on the writer's own TTY detection: a
// human terminal gets the TITLE column, anything else (piped, redirected,
// verbose fallback) keeps the legacy table byte-identical so the stable
// machine contract never shifts.
func printLSRows(w io.Writer, rows []runRow, stripStar bool) {
	printLSRowsView(w, rows, stripStar, isTTY(w))
}

// printLSRowsView renders the text table: RUN_ID WORKFLOW STATUS CALLS
// ELAPSED REPO, plus a TITLE column after RUN_ID when human is set (the TTY
// human view). CALLS is done/seen with !N when failed > 0, "-" when
// unavailable. The TTY human STATUS column shows "partial" for a run whose
// persisted status is ok but whose calls settled failed (exit 3), while the
// persisted status, --json and every other reader keep "ok". When stripStar is
// set the WORKFLOW column drops the .star suffix for human readability (the
// drover ls table); the legacy status fallback passes false so piped and
// --verbose status output keeps the exact script filename. --json always keeps
// the exact script filename and carries the title as an additive omitempty
// field either way.
func printLSRowsView(w io.Writer, rows []runRow, stripStar, human bool) {
	if human {
		fmt.Fprintf(w, "%-22s %-32s %-18s %-12s %-10s %-8s %s\n", "RUN_ID", "TITLE", "WORKFLOW", "STATUS", "CALLS", "ELAPSED", "REPO")
	} else {
		fmt.Fprintf(w, "%-22s %-18s %-12s %-10s %-8s %s\n", "RUN_ID", "WORKFLOW", "STATUS", "CALLS", "ELAPSED", "REPO")
	}
	for _, r := range rows {
		calls, elapsed := "-", "-"
		if r.Done != nil && r.Seen != nil {
			calls = fmt.Sprintf("%d/%d", *r.Done, *r.Seen)
			if r.Failed != nil && *r.Failed > 0 {
				calls += fmt.Sprintf("!%d", *r.Failed)
			}
		}
		if r.ElapsedS != nil {
			elapsed = ageString(secs(*r.ElapsedS))
		}
		script := r.Script
		if stripStar {
			script = workflowDisplayName(script)
		}
		// The human view adds the TITLE column after RUN_ID; piped and legacy
		// output keeps the exact legacy table.
		if human {
			// A finished run whose calls settled failed (exit 3: meta.Status
			// stays "ok" so every reader of the persisted status, --json and
			// the land gate keep seeing ok) reads "partial" in the human
			// STATUS column, so a glance at the table shows it needs work.
			status := r.Status
			if status == "ok" && r.Failed != nil && *r.Failed > 0 {
				status = "partial"
			}
			fmt.Fprintf(w, "%-22s %-32s %-18s %-12s %-10s %-8s %s\n",
				r.RunID, titleLine(r.Title, 32), oneLine(script, 18), oneLine(status, 12), calls, elapsed, filepath.Base(r.Repo))
		} else {
			fmt.Fprintf(w, "%-22s %-18s %-12s %-10s %-8s %s\n",
				r.RunID, oneLine(script, 18), oneLine(r.Status, 12), calls, elapsed, filepath.Base(r.Repo))
		}
	}
}

func cmdLS(args []string, stdout, stderr io.Writer) int {
	var cli lsCLI
	if code := parseCommandArgs("ls", args, &cli, stdout, stderr); code >= 0 {
		return code
	}
	stateDir, err := stateDir()
	if err != nil {
		return fail(stderr, 2, "%v", err)
	}
	rows, err := scanRuns(stateDir)
	if err != nil {
		return fail(stderr, 2, "%v", err)
	}
	if cli.Repo != "" {
		canon, err := canonicalRepo(cli.Repo)
		if err != nil {
			return fail(stderr, 2, "%v", err)
		}
		rows = slices.DeleteFunc(rows, func(r runRow) bool { return r.Repo != canon })
	}
	limit := 10
	if cli.Limit != "" {
		n, err := strconv.Atoi(cli.Limit)
		if err != nil || n < 1 {
			return fail(stderr, 2, "bad --limit %q", cli.Limit)
		}
		limit = n
	}
	runningOnly, showAll := cli.Running, cli.All
	vis := make([]runRow, 0, len(rows))
	nonLive := 0
	for _, r := range rows {
		if r.Live {
			vis = append(vis, r)
		} else if !runningOnly && (showAll || nonLive < limit) {
			vis = append(vis, r)
			nonLive++
		}
	}
	now := time.Now()
	for i := range vis {
		if vis[i].Live {
			projectLiveCounts(stateDir, &vis[i], now)
		}
	}
	if cli.JSON {
		if err := json.NewEncoder(stdout).Encode(vis); err != nil {
			return fail(stderr, 1, "%v", err)
		}
		return 0
	}
	printLSRows(stdout, vis, true)
	return 0
}
