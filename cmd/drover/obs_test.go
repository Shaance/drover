package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"
	"unicode"

	"github.com/Shaance/drover/internal/checkout"
	"github.com/Shaance/drover/internal/engine"
	"github.com/Shaance/drover/internal/herdertest"
	"github.com/Shaance/drover/internal/proc"
)

// ---- helpers ----

// runInDir executes the CLI with the child's working directory set to dir.
func runInDir(e *cliEnv, dir string, args ...string) (string, string, int) {
	c := e.startChildDir(dir, args...)
	code := c.wait(e.t)
	return c.stdout.String(), c.stderr.String(), code
}

// craftRun writes a run directory with the given meta and journal lines,
// returning the run directory. HerderBin and HerderStateDir default to the
// test's stub and store.
func craftRun(t *testing.T, e *cliEnv, id string, m *meta, journalLines ...string) string {
	t.Helper()
	runDir := filepath.Join(e.stateDir, "runs", id)
	mustMkdir(t, runDir)
	m.RunID = id
	if m.HerderBin == "" {
		m.HerderBin = e.stubBin
	}
	if m.HerderStateDir == "" {
		m.HerderStateDir = e.herderDir
	}
	if m.Started == "" {
		m.Started = time.Now().UTC().Format(time.RFC3339Nano)
	}
	if err := writeMeta(runDir, m); err != nil {
		t.Fatal(err)
	}
	if len(journalLines) > 0 {
		writeJournalLines(t, runDir, journalLines...)
	}
	return runDir
}

func obsDispatch(key, path, label, tm string, attempt int) string {
	return fmt.Sprintf(`{"type":"dispatch","time":%q,"key":%q,"path":%q,"attempt":%d,`+
		`"route":{"executor":"vibe","model":"m","effort":"","profile":""},"label":%q}`, tm, key, path, attempt, label)
}

func obsSettle(key, path, tm string, attempt int, status, runRef, extra string) string {
	return fmt.Sprintf(`{"type":"settle","time":%q,"key":%q,"path":%q,"attempt":%d,`+
		`"status":%q,"run_ref":%q,"value":null,"report":"","error":""%s}`, tm, key, path, attempt, status, runRef, extra)
}

// ---- validRunID ----

func TestValidRunID(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	for _, id := range []string{"", ".", "..", "a/b", `a\b`, "a..b", "x/../y"} {
		if err := validateRunDir(dir, id); err == nil {
			t.Errorf("validateRunDir(%q) = nil, want an error", id)
		}
	}
	if err := validateRunDir(dir, "20261226-183000-a3f7"); err != nil {
		t.Errorf("validateRunDir(good) = %v", err)
	}
	// A symlinked run directory is refused even though it resolves inside.
	real := filepath.Join(dir, "real")
	mustMkdir(t, real)
	if err := os.Symlink(real, filepath.Join(dir, "link")); err != nil {
		t.Skipf("symlink: %v", err)
	}
	if err := validateRunDir(dir, "link"); err == nil {
		t.Errorf("validateRunDir(symlink) = nil, want a refusal")
	}
}

// ---- drover ls ----

func TestLSListsRuns(t *testing.T) {
	t.Parallel()

	e := newCLIEnv(t, herdertest.Scenario{})
	now := time.Now().UTC()
	at := func(d time.Duration) string { return now.Add(-d).UTC().Format(time.RFC3339Nano) }
	// Live run with one ok and one failed call (done/seen/failed projection).
	liveDir := craftRun(t, e, "run-live", &meta{Status: "running", ScriptName: "w.star", Repo: "/other/repo", Started: at(time.Minute)},
		obsDispatch("k1", "main/a0", "x", at(2*time.Minute), 1),
		obsSettle("k1", "main/a0", at(90*time.Second), 1, "ok", "h1", ""),
		obsDispatch("k2", "main/a1", "y", at(2*time.Minute), 1),
		obsSettle("k2", "main/a1", at(80*time.Second), 1, "failed", "h2", ""),
	)
	lock, err := proc.TryLock(lockPath(liveDir))
	if err != nil {
		t.Fatal(err)
	}
	defer lock.Close()
	craftRun(t, e, "run-orphan", &meta{Status: "running", ScriptName: "o.star", Repo: "/other/repo", Started: at(5 * time.Minute)})
	canon, err := canonicalRepo(e.repo)
	if err != nil {
		t.Fatal(err)
	}
	craftRun(t, e, "run-ok", &meta{Status: "ok", ScriptName: "f.star", Repo: canon, Started: at(10 * time.Minute)})
	badDir := filepath.Join(e.stateDir, "runs", "run-bad")
	mustMkdir(t, badDir)
	mustWrite(t, filepath.Join(badDir, "meta.json"), []byte("{not json"))

	stdout, stderr, code := e.run("ls")
	if code != 0 {
		t.Fatalf("ls exit %d\n%s", code, stderr)
	}
	for _, want := range []string{"RUN_ID", "WORKFLOW", "STATUS", "CALLS", "ELAPSED", "REPO", "run-live", "run-orphan", "run-ok", "run-bad", "orphaned", "corrupt", "1/2!1"} {
		if !strings.Contains(stdout, want) {
			t.Errorf("ls stdout missing %q\n%s", want, stdout)
		}
	}
	// Live first, then non-live by latest Started descending.
	order := []string{"run-live", "run-orphan", "run-ok", "run-bad"}
	prev := -1
	for _, id := range order {
		i := strings.Index(stdout, id)
		if i < 0 {
			t.Fatalf("ls stdout missing %s\n%s", id, stdout)
		}
		if i < prev {
			t.Errorf("ls order wrong: %s before %s\n%s", id, order[0], stdout)
		}
		prev = i
	}

	// --json: structured rows with tier-2 counts only on the live row.
	stdout, _, code = e.run("ls", "--json")
	if code != 0 {
		t.Fatalf("ls --json exit %d", code)
	}
	var rows []map[string]any
	if err := json.Unmarshal([]byte(stdout), &rows); err != nil {
		t.Fatalf("ls --json unparsable: %v\n%s", err, stdout)
	}
	if len(rows) != 4 {
		t.Fatalf("ls --json got %d rows, want 4", len(rows))
	}
	byID := map[string]map[string]any{}
	for _, r := range rows {
		byID[r["run_id"].(string)] = r
	}
	live := byID["run-live"]
	if live["live"] != true || live["status"] != "running" || live["done"] != float64(1) || live["seen"] != float64(2) || live["failed"] != float64(1) {
		t.Errorf("live row %v", live)
	}
	if _, ok := live["elapsed_s"]; !ok {
		t.Errorf("live row missing elapsed_s: %v", live)
	}
	if byID["run-orphan"]["status"] != "orphaned" || byID["run-orphan"]["live"] != false {
		t.Errorf("orphan row %v", byID["run-orphan"])
	}
	if _, ok := byID["run-orphan"]["done"]; ok {
		t.Errorf("orphan row carries tier-2 counts: %v", byID["run-orphan"])
	}
	if byID["run-ok"]["status"] != "ok" || byID["run-bad"]["status"] != "corrupt" {
		t.Errorf("terminal rows %v %v", byID["run-ok"], byID["run-bad"])
	}

	// Filters.
	stdout, _, _ = e.run("ls", "--running")
	if strings.Contains(stdout, "run-ok") || !strings.Contains(stdout, "run-live") {
		t.Errorf("ls --running stdout\n%s", stdout)
	}
	stdout, _, _ = e.run("ls", "--limit", "1")
	if !strings.Contains(stdout, "run-live") || !strings.Contains(stdout, "run-orphan") || strings.Contains(stdout, "run-ok") {
		t.Errorf("ls --limit 1 stdout\n%s", stdout)
	}
	stdout, _, _ = e.run("ls", "--all")
	if !strings.Contains(stdout, "run-bad") {
		t.Errorf("ls --all stdout\n%s", stdout)
	}
	stdout, _, _ = e.run("ls", "--repo", e.repo)
	if !strings.Contains(stdout, "run-ok") || strings.Contains(stdout, "run-live") {
		t.Errorf("ls --repo stdout\n%s", stdout)
	}
	if _, _, code := e.run("ls", "--limit", "0"); code != 2 {
		t.Errorf("ls --limit 0 exit %d, want 2", code)
	}
}

// ---- drover ls terminal summary ----

// lsRow returns the text table line carrying runID, "" when absent.
func lsRow(stdout, runID string) string {
	for _, ln := range strings.Split(stdout, "\n") {
		if strings.Contains(ln, runID) {
			return ln
		}
	}
	return ""
}

func TestLSCompletedRunSummarySurvivesJournalRemoval(t *testing.T) {
	t.Parallel()

	e := newCLIEnv(t, herdertest.Scenario{Rules: []herdertest.Rule{finishedWaitRule()}})
	script := e.writeScript("one.star", `def main():
    return agent("review", model="m")
`)
	if _, stderr, code := e.run("run", script, "--repo", e.repo, "--route", "m=vibe:m1"); code != 0 {
		t.Fatalf("run exit %d\n%s", code, stderr)
	}
	runID := e.runs()[0]
	runDir := e.runDir()
	// The terminal meta.json carries the display summary.
	m := e.readMeta(t, runDir)
	if m["status"] != "ok" {
		t.Fatalf("meta status %v, want ok", m["status"])
	}
	if _, ok := m["finished"].(string); !ok {
		t.Errorf("meta missing finished: %v", m)
	}
	for k, want := range map[string]float64{"calls_done": 1, "calls_seen": 1, "calls_failed": 0} {
		if m[k] != want {
			t.Errorf("meta %s = %v, want %v", k, m[k], want)
		}
	}
	// Drop the journal and telemetry: ls must still render the summary from
	// meta.json alone, proving zero historical journal scan.
	for _, f := range []string{"journal.jsonl", "progress.jsonl"} {
		if err := os.Remove(filepath.Join(runDir, f)); err != nil {
			t.Fatal(err)
		}
	}
	stdout, _, code := e.run("ls")
	if code != 0 {
		t.Fatalf("ls exit %d", code)
	}
	line := lsRow(stdout, runID)
	if f := strings.Fields(line); len(f) < 5 || f[3] != "1/1" || f[4] == "-" {
		t.Errorf("ls row %q, want CALLS 1/1 and a real ELAPSED\n%s", line, stdout)
	}
	stdout, _, code = e.run("ls", "--json")
	if code != 0 {
		t.Fatalf("ls --json exit %d", code)
	}
	var rows []map[string]any
	if err := json.Unmarshal([]byte(stdout), &rows); err != nil {
		t.Fatalf("ls --json unparsable: %v\n%s", err, stdout)
	}
	for _, r := range rows {
		if r["run_id"] != runID {
			continue
		}
		if r["done"] != float64(1) || r["seen"] != float64(1) || r["failed"] != float64(0) {
			t.Errorf("json row %v, want done=1 seen=1 failed=0", r)
		}
		if es, ok := r["elapsed_s"].(float64); !ok || es < 0 {
			t.Errorf("json row elapsed_s %v, want a non-negative number", r["elapsed_s"])
		}
		return
	}
	t.Errorf("ls --json missing row for %s\n%s", runID, stdout)
}

func TestLSResumeClearsTerminalSummary(t *testing.T) {
	t.Parallel()

	fifo := herdertest.Mkfifo(t, t.TempDir(), "gate")
	e := newCLIEnv(t, herdertest.Scenario{Rules: []herdertest.Rule{
		{Cmd: "wait", SetState: "finished", SetReport: stubReport, Limit: 1},
		{Cmd: "wait", Fifo: fifo},
	}})
	script := e.writeScript("one.star", `def main():
    return agent("review", model="m")
`)
	if _, stderr, code := e.run("run", script, "--repo", e.repo, "--route", "m=vibe:m1"); code != 0 {
		t.Fatalf("run exit %d\n%s", code, stderr)
	}
	runID := e.runs()[0]
	runDir := e.runDir()
	if m := e.readMeta(t, runDir); m["finished"] == nil {
		t.Fatalf("completed run meta missing finished: %v", m)
	}
	// A resume with a changed route re-dispatches under a new key and blocks
	// on the FIFO: the summary must be cleared when it marks the run running.
	c := e.startChild("resume", runID, "--route", "m=vibe:m2")
	e.waitLogAtLeast("wait", 2)
	m := e.readMeta(t, runDir)
	if m["status"] != "running" {
		t.Fatalf("mid-resume meta status %v, want running", m["status"])
	}
	for _, k := range []string{"finished", "calls_done", "calls_seen", "calls_failed"} {
		if v, ok := m[k]; ok {
			t.Errorf("mid-resume meta still carries %s=%v", k, v)
		}
	}
	// Kill the resume: the run is orphaned and must not show the stale
	// summary's counts or elapsed.
	c.kill(t)
	stdout, _, code := e.run("ls")
	if code != 0 {
		t.Fatalf("ls exit %d", code)
	}
	line := lsRow(stdout, runID)
	if f := strings.Fields(line); len(f) < 5 || f[2] != "orphaned" || f[3] != "-" || f[4] != "-" {
		t.Errorf("orphaned ls row %q, want orphaned with - CALLS and ELAPSED\n%s", line, stdout)
	}
	// Let the orphaned stub wait finish instead of lingering on the FIFO.
	herdertest.ReleaseFifo(t, fifo)
}

func TestLSPreUpgradeMetaShowsDash(t *testing.T) {
	t.Parallel()

	e := newCLIEnv(t, herdertest.Scenario{})
	now := time.Now().UTC()
	at := func(d time.Duration) string { return now.Add(-d).UTC().Format(time.RFC3339Nano) }
	// A pre-upgrade meta.json (no summary fields) whose journal holds a
	// settled call: ls shows "-" for CALLS and ELAPSED and never opens the
	// journal for a non-live row.
	craftRun(t, e, "run-old", &meta{Status: "ok", ScriptName: "old.star", Repo: "/other/repo", Started: at(10 * time.Minute)},
		obsDispatch("k1", "main/a0", "x", at(9*time.Minute), 1),
		obsSettle("k1", "main/a0", at(8*time.Minute), 1, "ok", "h1", ""),
	)
	stdout, _, code := e.run("ls")
	if code != 0 {
		t.Fatalf("ls exit %d", code)
	}
	line := lsRow(stdout, "run-old")
	if f := strings.Fields(line); len(f) < 5 || f[3] != "-" || f[4] != "-" {
		t.Errorf("pre-upgrade ls row %q, want - CALLS and ELAPSED\n%s", line, stdout)
	}
	stdout, _, code = e.run("ls", "--json")
	if code != 0 {
		t.Fatalf("ls --json exit %d", code)
	}
	var rows []map[string]any
	if err := json.Unmarshal([]byte(stdout), &rows); err != nil {
		t.Fatalf("ls --json unparsable: %v\n%s", err, stdout)
	}
	for _, r := range rows {
		if r["run_id"] != "run-old" {
			continue
		}
		for _, k := range []string{"done", "seen", "failed", "elapsed_s"} {
			if _, ok := r[k]; ok {
				t.Errorf("pre-upgrade json row carries %s: %v", k, r)
			}
		}
		return
	}
	t.Errorf("ls --json missing run-old\n%s", stdout)
}

// ---- resolveRun matrix ----

func TestStatusExplicitEmptyRunArgExits2(t *testing.T) {
	t.Parallel()

	e := newCLIEnv(t, herdertest.Scenario{})
	now := time.Now().UTC()
	craftRun(t, e, "run-d", &meta{Status: "ok", Repo: "/other/repo", Started: now.Add(-time.Minute).UTC().Format(time.RFC3339Nano)})
	// No live runs: a no-arg status prints the recent-runs table (exit 0),
	// but an explicit empty <run> must fail exit 2, never auto-select.
	if _, _, code := e.run("status"); code != 0 {
		t.Fatalf("no-arg status exit %d, want 0 (recent-runs table)", code)
	}
	_, stderr, code := e.run("status", "")
	if code != 2 {
		t.Errorf("status \"\" exit %d, want 2 (stderr %q)", code, stderr)
	}
	if _, _, code := e.run("result", ""); code != 2 {
		t.Errorf("result \"\" exit %d, want 2", code)
	}
}

func TestResolveRunMatrix(t *testing.T) {
	t.Parallel()

	now := time.Now().UTC()
	at := func(d time.Duration) string { return now.Add(-d).UTC().Format(time.RFC3339Nano) }

	t.Run("one live run in cwd repo is selected", func(t *testing.T) {
		t.Parallel()

		e := newCLIEnv(t, herdertest.Scenario{})
		canon, err := canonicalRepo(e.repo)
		if err != nil {
			t.Fatal(err)
		}
		dir := craftRun(t, e, "run-a", &meta{Status: "running", Repo: canon, Started: at(time.Minute)})
		lock, err := proc.TryLock(lockPath(dir))
		if err != nil {
			t.Fatal(err)
		}
		defer lock.Close()
		stdout, stderr, code := runInDir(e, e.repo, "status")
		if code != 0 || !strings.Contains(stdout, "run-a") {
			t.Errorf("status exit %d stdout %q stderr %q", code, stdout, stderr)
		}
		// result resolves the same run and refuses it as still running.
		_, stderr, code = runInDir(e, e.repo, "result")
		if code != 1 || !strings.Contains(stderr, "run-a is still running") {
			t.Errorf("result exit %d stderr %q", code, stderr)
		}
	})

	t.Run("one live run globally is selected and its repo shown", func(t *testing.T) {
		t.Parallel()

		e := newCLIEnv(t, herdertest.Scenario{})
		other := t.TempDir()
		otherCanon, err := canonicalRepo(other)
		if err != nil {
			t.Fatal(err)
		}
		dir := craftRun(t, e, "run-b", &meta{Status: "running", Repo: otherCanon, Started: at(time.Minute)})
		lock, err := proc.TryLock(lockPath(dir))
		if err != nil {
			t.Fatal(err)
		}
		defer lock.Close()
		stdout, _, code := runInDir(e, e.repo, "status")
		if code != 0 || !strings.Contains(stdout, "run-b") || !strings.Contains(stdout, "repo: "+otherCanon) {
			t.Errorf("status exit %d stdout %q, want the run and its repo", code, stdout)
		}
	})

	t.Run("multiple live runs render stacked", func(t *testing.T) {
		t.Parallel()

		e := newCLIEnv(t, herdertest.Scenario{})
		canon, err := canonicalRepo(e.repo)
		if err != nil {
			t.Fatal(err)
		}
		var locks []proc.Lock
		for _, id := range []string{"run-c1", "run-c2"} {
			dir := craftRun(t, e, id, &meta{Status: "running", Repo: canon, Started: at(time.Minute)})
			l, err := proc.TryLock(lockPath(dir))
			if err != nil {
				t.Fatal(err)
			}
			locks = append(locks, *l)
		}
		defer func() {
			for i := range locks {
				locks[i].Close()
			}
		}()
		// Human mode renders all live runs stacked, exit 0.
		stdout, _, code := runInDir(e, e.repo, "status")
		if code != 0 || !strings.Contains(stdout, "2 live runs") || !strings.Contains(stdout, "run-c1") || !strings.Contains(stdout, "run-c2") {
			t.Errorf("status exit %d stdout %q, want exit 0 with both runs stacked", code, stdout)
		}
		// --json still refuses with a diagnostic naming the run IDs.
		stdout, stderr, code := runInDir(e, e.repo, "status", "--json")
		if code != 2 || stdout != "" || !strings.Contains(stderr, "run-c1") || !strings.Contains(stderr, "run-c2") {
			t.Errorf("status --json exit %d stdout %q stderr %q, want exit 2, zero stdout, both IDs on stderr", code, stdout, stderr)
		}
	})

	t.Run("no live runs anywhere", func(t *testing.T) {
		t.Parallel()

		e := newCLIEnv(t, herdertest.Scenario{})
		craftRun(t, e, "run-d", &meta{Status: "ok", Repo: "/other/repo", Started: at(time.Minute)})
		stdout, _, code := runInDir(e, e.repo, "status")
		if code != 0 || !strings.Contains(stdout, "no live runs") || !strings.Contains(stdout, "run-d") {
			t.Errorf("status exit %d stdout %q, want the recent-runs table", code, stdout)
		}
		stdout, _, code = runInDir(e, e.repo, "status", "--json")
		if code != 2 || stdout != "" {
			t.Errorf("status --json exit %d stdout %q, want exit 2 and zero stdout", code, stdout)
		}
		// -w waits for the next run (blocking); tested separately with SIGINT.
		if _, _, code := e.run("result"); code != 2 {
			t.Errorf("result exit %d, want 2", code)
		}
		if _, _, code := e.run("logs", "--call", "x"); code != 2 {
			t.Errorf("logs exit %d, want 2", code)
		}
	})
}

// ---- compact renderer (unit, Compact: true) ----

func compactFixture() (*snapshot, time.Time) {
	now := time.Now()
	tok := int64(1500)
	cost := 0.03
	s := &snapshot{
		RunID: "run0001", Script: "wave.star", Status: "running", Alive: true, hasMeta: true,
		Routes: []string{"m=vibe:m1"},
		Calls: []*callView{
			{Path: "main/wave0[0]/agent0", Key: "k1", Label: "review", Phase: "Wave", State: stOK, Attempt: 1, HerderRunID: "h1", ElapsedS: 12, Tokens: &tok, CostUSD: &cost},
			{Path: "main/wave0[1]/agent0", Key: "k2", Label: "review", Phase: "Wave", State: stRunning, Attempt: 1, HerderRunID: "h2", ElapsedS: 30, reqID: "drover:run0001:k2:1", noStream: true},
			{Path: "main/agent9", Key: "k3", Label: "solo", Phase: "Wave", State: stUnresolved, Attempt: 2, reqID: "drover:run0001:k3:2"},
			{Path: "main/agent9", Key: "k3", Label: "solo", Phase: "Wave", State: stRunning, Attempt: 1, Superseded: true, supersededBy: 2, reqID: "drover:run0001:k3:1"},
			{Path: "main/agent10", Key: "k4", Label: "vf", Phase: "Wave", State: stVerifyFailed, Attempt: 1, HerderRunID: "h4", ElapsedS: 5},
		},
		Phases: []*phaseView{{Name: "Wave", Done: 1, Seen: 4, Failed: 1}},
	}
	return s, now
}

func TestCompactRenderWaveLabels(t *testing.T) {
	t.Parallel()

	s, now := compactFixture()
	out := renderText(s, renderOpts{Compact: true}, now)
	if strings.Contains(out, "routes:") {
		t.Errorf("compact output carries the routes wall:\n%s", out)
	}
	for _, want := range []string{
		"wave · run0001 · running",          // header strips .star and the drover prefix
		"▸ Wave  1/4",                       // phase header with done/seen and failure count
		"  ✓ review (main/wave0[0]/agent0)", // rows indented 2 spaces, duplicate label disambiguated by path
		"  ● review (main/wave0[1]/agent0)",
		"✗ vf",                     // verify failed glyph and label
		"verify failed (terminal)", // verify failed state (column-aligned)
		"1.5k tok",                 // compact usage gloss
		"  ! solo  needs check",    // unique label leads without a path suffix
	} {
		if !strings.Contains(out, want) {
			t.Errorf("compact output missing %q\n%s", want, out)
		}
	}
	if strings.Contains(out, "solo (") {
		t.Errorf("unique label carries a disambiguation suffix:\n%s", out)
	}
	// Routine rows hide their request ID and the raw herder run ID.
	if strings.Contains(out, "drover:run0001:k2:1") {
		t.Errorf("compact running row leaks its request ID:\n%s", out)
	}
	if strings.Contains(out, "herder run") {
		t.Errorf("compact output leaks the raw herder run ID:\n%s", out)
	}
	// The header strips .star from the workflow name.
	if strings.Contains(out, "wave.star") {
		t.Errorf("compact header keeps the .star suffix:\n%s", out)
	}
}

func TestCompactRenderNarrowWidth(t *testing.T) {
	t.Parallel()

	s, now := compactFixture()
	out := renderText(s, renderOpts{Compact: true, Width: 40}, now)
	for _, ln := range strings.Split(strings.TrimSuffix(out, "\n"), "\n") {
		if len([]rune(ln)) > 40 {
			t.Errorf("line over 40 cells: %q", ln)
		}
	}
}

func TestCompactRenderUnresolvedPreservesReqID(t *testing.T) {
	t.Parallel()

	s, now := compactFixture()
	out := renderText(s, renderOpts{Compact: true}, now)
	// The unresolved row and the superseded row always keep their request ID:
	// they carry no herder run ID, so the request ID is the recovery identity.
	for _, want := range []string{"drover:run0001:k3:2", "drover:run0001:k3:1", "superseded"} {
		if !strings.Contains(out, want) {
			t.Errorf("compact output missing %q\n%s", want, out)
		}
	}
}

// TestRenderCallLabelGlossNonTTY: non-TTY rows append the call's label on
// every settled and in-flight state while the legacy prefix stays intact; an
// empty label or one repeating the path adds nothing, and the unresolved row
// keeps its request-ID identity without a label gloss.
func TestRenderCallLabelGlossNonTTY(t *testing.T) {
	t.Parallel()

	now := time.Now()
	tok := int64(1500)
	cost := 0.03
	s := &snapshot{RunID: "run0001"}
	base := func(state callState, label string) *callView {
		return &callView{
			Path: "main/agent0", Key: "k1", Label: label, Phase: "Wave", State: state,
			Attempt: 1, HerderRunID: "h1", ElapsedS: 12, Tokens: &tok, CostUSD: &cost,
			reqID: "drover:run0001:k1:1", startedAt: now.Add(-12 * time.Second),
		}
	}
	for _, tc := range []struct {
		state      callState
		wantPrefix string
	}{
		{stOK, "main/agent0: ok (attempt 1, herder run h1) · 12s"},
		{stSchemaNull, "main/agent0: null after retry (attempt 1, herder run h1) · 12s"},
		{stFailed, "main/agent0: failed (attempt 1, herder run h1) · 12s"},
		{stVerifyFailed, "✗ main/agent0: verify failed (terminal) (attempt 1, herder run h1) · 12s"},
		{stRunning, "main/agent0: open attempt 1 (dispatched 12s ago, request ID drover:run0001:k1:1)"},
		{stCorrecting, "main/agent0: open attempt 1 (dispatched 12s ago, request ID drover:run0001:k1:1)"},
	} {
		got := renderCall(s, base(tc.state, "reviewer-7"), now)
		if !strings.HasPrefix(got, tc.wantPrefix) {
			t.Errorf("%s row %q, want the legacy prefix %q intact", tc.state, got, tc.wantPrefix)
		}
		if !strings.HasSuffix(got, " · reviewer-7") {
			t.Errorf("%s row %q, want the appended label suffix", tc.state, got)
		}
	}
	// A label repeating the path adds nothing: no duplicated path gloss.
	if got := renderCall(s, base(stOK, "main/agent0"), now); strings.Contains(got, " · main/agent0") {
		t.Errorf("path-equal label duplicated the path: %q", got)
	}
	// An empty label keeps the legacy row byte-identical.
	want := "main/agent0: ok (attempt 1, herder run h1) · 12s · 1.5k tok · $0.03"
	if got := renderCall(s, base(stOK, ""), now); got != want {
		t.Errorf("label-less ok row = %q, want the legacy %q", got, want)
	}
	// The unresolved row keeps its request-ID identity, no label gloss.
	if got := renderCall(s, base(stUnresolved, "reviewer-7"), now); strings.Contains(got, "reviewer-7") {
		t.Errorf("unresolved row gained a label gloss: %q", got)
	}
	// The queued row already rendered its label; it still does.
	if got := renderCall(s, base(stQueued, "reviewer-7"), now); !strings.Contains(got, "queued · reviewer-7 · waiting for a slot") {
		t.Errorf("queued row = %q, want the label between the state and the wait gloss", got)
	}
	// The non-TTY status frame carries the labeled row end to end.
	integ := &snapshot{
		RunID: "run0001", Script: "wave.star", Status: "ok", hasMeta: true,
		Calls:  []*callView{base(stOK, "reviewer-7")},
		Phases: []*phaseView{{Name: "Wave", Done: 1, Seen: 1, Complete: true, WallS: 12}},
	}
	if out := renderText(integ, renderOpts{}, now); !strings.Contains(out, want+" · reviewer-7") {
		t.Errorf("non-TTY status output missing the labeled row:\n%s", out)
	}
}

// ---- drover result ----

func TestResultPrintsStored(t *testing.T) {
	t.Parallel()

	e := newCLIEnv(t, herdertest.Scenario{Rules: []herdertest.Rule{finishedWaitRule()}})
	script := e.writeScript("one.star", `def main():
    return agent("review", model="m")
`)
	stdout, stderr, code := e.run("run", script, "--repo", e.repo, "--route", "m=vibe:m1")
	if code != 0 {
		t.Fatalf("run exit %d\n%s", code, stderr)
	}
	runID := e.runs()[0]
	stored := mustRead(t, filepath.Join(e.runDir(), "result.json"))
	stdout, _, code = e.run("result", runID)
	if code != 0 {
		t.Fatalf("result exit %d", code)
	}
	want := string(stored)
	if !strings.HasSuffix(want, "\n") {
		want += "\n"
	}
	if stdout != want {
		t.Errorf("result stdout %q, want the stored bytes %q", stdout, want)
	}
}

func TestResultRefusesInFlightResume(t *testing.T) {
	t.Parallel()

	fifo := herdertest.Mkfifo(t, t.TempDir(), "gate")
	exit1 := 1
	e := newCLIEnv(t, herdertest.Scenario{Rules: []herdertest.Rule{
		{Cmd: "wait", SetState: "finished", SetReport: stubReport, Limit: 1},
		{Cmd: "wait", Fifo: fifo, Envelope: json.RawMessage(`{"ok":false,"data":null,"error":"boom"}`), Exit: &exit1},
	}})
	script := e.writeScript("one.star", `def main():
    return agent("review", model="m")
`)
	if _, stderr, code := e.run("run", script, "--repo", e.repo, "--route", "m=vibe:m1"); code != 0 {
		t.Fatalf("run exit %d\n%s", code, stderr)
	}
	runID := e.runs()[0]
	runDir := e.runDir()
	stored := mustRead(t, filepath.Join(runDir, "result.json"))
	if len(stored) == 0 {
		t.Fatal("run 1 left no result.json")
	}
	// Resume with a changed route re-dispatches under a new key and blocks on
	// the FIFO: an in-flight resume with a prior result.json.
	c := e.startChild("resume", runID, "--route", "m=vibe:m2")
	e.waitLogAtLeast("wait", 2)
	if _, err := os.Stat(filepath.Join(runDir, "result.json")); !os.IsNotExist(err) {
		t.Errorf("stale result.json survives the resume start (err %v)", err)
	}
	_, stderr, code := e.run("result", runID)
	if code != 1 || !strings.Contains(stderr, "run "+runID+" is still running") {
		t.Errorf("result during in-flight resume: exit %d stderr %q", code, stderr)
	}
	herdertest.ReleaseFifo(t, fifo)
	if code := c.wait(t); code == 0 {
		t.Errorf("resume exit 0, want a failure after the boom answer")
	}
	if m := e.readMeta(t, runDir); m["status"] != "error" {
		t.Errorf("meta status %v, want error", m["status"])
	}
	// The failed resume must not leave the stale result masquerading as current:
	// status "error" is refused up front, whatever result.json remains.
	_, stderr, code = e.run("result", runID)
	if code != 1 || !strings.Contains(stderr, `has status "error"`) {
		t.Errorf("result after failed resume: exit %d stderr %q, want the error-status refusal", code, stderr)
	}
}

// ---- drover logs ----

func TestResultRefusesErrorStatusWithLeftoverResult(t *testing.T) {
	t.Parallel()

	e := newCLIEnv(t, herdertest.Scenario{})
	runDir := craftRun(t, e, "run-err", &meta{Status: "error"})
	mustWrite(t, filepath.Join(runDir, "result.json"), []byte("STALE RESULT\n"))
	stdout, stderr, code := e.run("result", "run-err")
	if code != 1 {
		t.Errorf("result exit %d, want 1 for a non-ok status", code)
	}
	if !strings.Contains(stderr, `has status "error"`) {
		t.Errorf("stderr %q, want the run status named", stderr)
	}
	if strings.Contains(stdout, "STALE RESULT") {
		t.Errorf("stdout leaked the stale result.json:\n%s", stdout)
	}
}

func TestLogsRefusesAmbiguousLabel(t *testing.T) {
	t.Parallel()

	e := newCLIEnv(t, herdertest.Scenario{})
	now := time.Now().UTC().Format(time.RFC3339Nano)
	craftRun(t, e, "run-amb", &meta{Status: "ok"},
		obsDispatch("k1", "main/a0", "rev", now, 1),
		obsSettle("k1", "main/a0", now, 1, "ok", "h1", ""),
		obsDispatch("k2", "main/a1", "rev", now, 1),
		obsSettle("k2", "main/a1", now, 1, "ok", "h2", ""),
	)
	_, stderr, code := e.run("logs", "run-amb", "--call", "rev")
	if code != 2 {
		t.Errorf("logs exit %d, want 2 for an ambiguous label", code)
	}
	if !strings.Contains(stderr, "main/a0") || !strings.Contains(stderr, "main/a1") {
		t.Errorf("stderr %q, want both matching paths listed", stderr)
	}
	// Exact path and herder run ID still resolve.
	if _, _, code := e.run("logs", "run-amb", "--call", "main/a0", "--tail", "1"); code == 2 {
		t.Errorf("logs by path refused as ambiguous")
	}
	if _, _, code := e.run("logs", "run-amb", "--call", "h2", "--tail", "1"); code == 2 {
		t.Errorf("logs by herder run ID refused as ambiguous")
	}
}

func TestLogsTail(t *testing.T) {
	t.Parallel()

	now := time.Now().UTC().Format(time.RFC3339Nano)
	tailEnv := json.RawMessage(`{"ok":true,"data":{"tail":{"lines":["line one","line two"]}},"error":null}`)
	e := newCLIEnv(t, herdertest.Scenario{Rules: []herdertest.Rule{{Cmd: "status", Envelope: tailEnv}}})
	craftRun(t, e, "run-t", &meta{Status: "ok"},
		obsDispatch("k1", "main/agent0", "rev", now, 1),
		obsSettle("k1", "main/agent0", now, 1, "ok", "h1", ""),
	)
	stdout, stderr, code := e.run("logs", "run-t", "--call", "rev", "--tail", "5")
	if code != 0 || stdout != "line one\nline two\n" {
		t.Errorf("logs --tail 5: exit %d stdout %q stderr %q", code, stdout, stderr)
	}
	entries := herdertest.ReadLog(t, e.herderDir)
	if len(entries) == 0 || entries[len(entries)-1].Command() != "status" || entries[len(entries)-1].Flag("tail") != "5" {
		t.Errorf("herder log %v, want a status call with --tail 5", entries)
	}
	// Default mode is a bounded --tail 40.
	if _, _, code := e.run("logs", "run-t", "--call", "main/agent0"); code != 0 {
		t.Fatalf("logs default exit %d", code)
	}
	entries = herdertest.ReadLog(t, e.herderDir)
	if entries[len(entries)-1].Flag("tail") != "40" {
		t.Errorf("default tail = %q, want 40", entries[len(entries)-1].Flag("tail"))
	}
	if _, _, code := e.run("logs", "run-t", "--call", "rev", "--tail", "0"); code != 2 {
		t.Errorf("logs --tail 0 exit %d, want 2", code)
	}
	if _, _, code := e.run("logs", "run-t", "--call", "rev", "--tail", "1001"); code != 2 {
		t.Errorf("logs --tail 1001 exit %d, want 2", code)
	}
}

func TestLogsTailEmptyAndQueued(t *testing.T) {
	t.Parallel()

	now := time.Now().UTC().Format(time.RFC3339Nano)
	t.Run("empty tail gets a plain-English message", func(t *testing.T) {
		t.Parallel()

		e := newCLIEnv(t, herdertest.Scenario{Rules: []herdertest.Rule{
			{Cmd: "status", Envelope: json.RawMessage(`{"ok":true,"data":{},"error":null}`)},
		}})
		craftRun(t, e, "run-e", &meta{Status: "ok"},
			obsDispatch("k1", "main/agent0", "rev", now, 1),
			obsSettle("k1", "main/agent0", now, 1, "ok", "h1", ""),
		)
		stdout, _, code := e.run("logs", "run-e", "--call", "rev")
		if code != 0 || !strings.Contains(stdout, "no output recorded") {
			t.Errorf("exit %d stdout %q", code, stdout)
		}
	})
	t.Run("call with no herder run yet", func(t *testing.T) {
		t.Parallel()

		e := newCLIEnv(t, herdertest.Scenario{})
		craftRun(t, e, "run-q", &meta{Status: "running"},
			obsDispatch("k1", "main/agent0", "rev", now, 1),
		)
		stdout, _, code := e.run("logs", "run-q", "--call", "rev")
		if code != 0 || !strings.Contains(stdout, "no herder run yet") {
			t.Errorf("exit %d stdout %q", code, stdout)
		}
	})
}

func TestLogsReport(t *testing.T) {
	t.Parallel()

	now := time.Now().UTC().Format(time.RFC3339Nano)
	t.Run("settled report file preferred", func(t *testing.T) {
		t.Parallel()

		e := newCLIEnv(t, herdertest.Scenario{})
		runDir := craftRun(t, e, "run-r", &meta{Status: "ok"},
			obsDispatch("k1", "main/agent0", "rev", now, 1),
			obsSettle("k1", "main/agent0", now, 1, "ok", "h1", `,"report":"reports/k1-1.md"`),
		)
		mustMkdir(t, filepath.Join(runDir, "reports"))
		mustWrite(t, filepath.Join(runDir, "reports", "k1-1.md"), []byte("LOCAL REPORT"))
		stdout, _, code := e.run("logs", "run-r", "--call", "rev", "--report")
		if code != 0 || stdout != "LOCAL REPORT\n" {
			t.Errorf("exit %d stdout %q", code, stdout)
		}
		if n := e.logCount("report"); n != 0 {
			t.Errorf("herder report called %d times, want the local file preferred", n)
		}
	})
	t.Run("herder report fallback", func(t *testing.T) {
		t.Parallel()

		e := newCLIEnv(t, herdertest.Scenario{Rules: []herdertest.Rule{
			{Cmd: "report", Envelope: json.RawMessage(`{"ok":true,"data":{"report":{"content":"HERDER BODY"}},"error":null}`)},
		}})
		craftRun(t, e, "run-r2", &meta{Status: "ok"},
			obsDispatch("k1", "main/agent0", "rev", now, 1),
			obsSettle("k1", "main/agent0", now, 1, "ok", "h1", ""),
		)
		stdout, _, code := e.run("logs", "run-r2", "--call", "rev", "--report")
		if code != 0 || !strings.Contains(stdout, "HERDER BODY") {
			t.Errorf("exit %d stdout %q", code, stdout)
		}
	})
	t.Run("ok:false no report yet surfaces the herder message", func(t *testing.T) {
		t.Parallel()

		exit1 := 1
		e := newCLIEnv(t, herdertest.Scenario{Rules: []herdertest.Rule{
			{Cmd: "report", Envelope: json.RawMessage(`{"ok":false,"data":{"report":{"message":"no report yet"}},"error":null}`), Exit: &exit1},
		}})
		craftRun(t, e, "run-nr", &meta{Status: "ok"},
			obsDispatch("k1", "main/agent0", "rev", now, 1),
			obsSettle("k1", "main/agent0", now, 1, "ok", "h1", ""),
		)
		stdout, stderr, code := e.run("logs", "run-nr", "--call", "rev", "--report")
		if code != 0 || !strings.Contains(stdout, "no report yet") {
			t.Errorf("exit %d stdout %q stderr %q, want a clean no-report-yet message", code, stdout, stderr)
		}
	})
}

func TestLogsDiffUntracked(t *testing.T) {
	t.Parallel()

	now := time.Now().UTC().Format(time.RFC3339Nano)
	// A worktree with a tracked edit and a new untracked file.
	wt := filepath.Join(t.TempDir(), "wt")
	mustMkdir(t, wt)
	initRepo(t, wt)
	head := strings.TrimSpace(git(t, wt, "rev-parse", "HEAD"))
	mustWrite(t, filepath.Join(wt, "file.txt"), []byte("changed\n"))
	mustWrite(t, filepath.Join(wt, "new.txt"), []byte("brand new\n"))

	e := newCLIEnv(t, herdertest.Scenario{})
	craftRun(t, e, "run-diff", &meta{Status: "ok", Pin: checkout.Pin{Head: head}},
		obsDispatch("k1", "main/implement0", "impl", now, 1),
		obsSettle("k1", "main/implement0", now, 1, "ok", "h1", `,"worktree":`+fmt.Sprintf("%q", wt)),
	)
	stdout, stderr, code := e.run("logs", "run-diff", "--call", "impl", "--diff")
	if code != 0 {
		t.Fatalf("logs --diff exit %d\n%s", code, stderr)
	}
	for _, want := range []string{
		"worktree " + wt, "tracked diff vs " + head, "file.txt", "+changed",
		"untracked files (1):", "--- new.txt ---", "brand new",
	} {
		if !strings.Contains(stdout, want) {
			t.Errorf("logs --diff stdout missing %q\n%s", want, stdout)
		}
	}

	t.Run("in-flight worktree from run.json only when managed", func(t *testing.T) {
		t.Parallel()

		e := newCLIEnv(t, herdertest.Scenario{})
		canon, err := canonicalRepo(e.repo)
		if err != nil {
			t.Fatal(err)
		}
		runDir := craftRun(t, e, "run-live-diff", &meta{Status: "running", Repo: canon, Pin: checkout.Pin{Head: head}},
			obsDispatch("k1", "main/implement0", "impl", now, 1),
		)
		mustWrite(t, filepath.Join(runDir, "progress.jsonl"), []byte(
			fmt.Sprintf("{\"type\":\"launched\",\"time\":%q,\"key\":\"k1\",\"attempt\":1,\"run_ref\":\"h9\"}\n", now)))
		runJSON := filepath.Join(e.herderDir, "runs", "h9", "run.json")
		mustMkdir(t, filepath.Dir(runJSON))
		mustWrite(t, runJSON, []byte(fmt.Sprintf(`{"repo":%q,"source_repo":%q,"worktree_managed":true}`, wt, e.repo)))
		stdout, _, code := e.run("logs", "run-live-diff", "--call", "impl", "--diff")
		if code != 0 || !strings.Contains(stdout, "live (herder run.json") || !strings.Contains(stdout, "brand new") {
			t.Errorf("in-flight --diff exit %d stdout\n%s", code, stdout)
		}
		// Unmanaged run.json is refused: meta.Repo is never substituted.
		mustWrite(t, runJSON, []byte(fmt.Sprintf(`{"repo":%q,"source_repo":%q,"worktree_managed":false}`, wt, e.repo)))
		_, stderr, code := e.run("logs", "run-live-diff", "--call", "impl", "--diff")
		if code != 1 || !strings.Contains(stderr, "no worktree") {
			t.Errorf("unmanaged --diff exit %d stderr %q", code, stderr)
		}
		// A source_repo outside this run's own repo is refused too.
		mustWrite(t, runJSON, []byte(fmt.Sprintf(`{"repo":%q,"source_repo":%q,"worktree_managed":true}`, wt, t.TempDir())))
		_, stderr, code = e.run("logs", "run-live-diff", "--call", "impl", "--diff")
		if code != 1 || !strings.Contains(stderr, "no worktree") {
			t.Errorf("foreign source_repo --diff exit %d stderr %q", code, stderr)
		}
	})
}

// ---- drover logs --diff untracked symlink ----

func TestLogsDiffUntrackedSymlink(t *testing.T) {
	t.Parallel()

	now := time.Now().UTC().Format(time.RFC3339Nano)
	wt := filepath.Join(t.TempDir(), "wt")
	mustMkdir(t, wt)
	initRepo(t, wt)
	head := strings.TrimSpace(git(t, wt, "rev-parse", "HEAD"))
	// An untracked symlink whose target lives outside the worktree.
	secret := filepath.Join(t.TempDir(), "secret.txt")
	mustWrite(t, secret, []byte("TOP SECRET\n"))
	if err := os.Symlink(secret, filepath.Join(wt, "link.txt")); err != nil {
		t.Skipf("symlink: %v", err)
	}
	e := newCLIEnv(t, herdertest.Scenario{})
	craftRun(t, e, "run-sym", &meta{Status: "ok", Pin: checkout.Pin{Head: head}},
		obsDispatch("k1", "main/implement0", "impl", now, 1),
		obsSettle("k1", "main/implement0", now, 1, "ok", "h1", `,"worktree":`+fmt.Sprintf("%q", wt)),
	)
	stdout, stderr, code := e.run("logs", "run-sym", "--call", "impl", "--diff")
	if code != 0 {
		t.Fatalf("logs --diff exit %d\n%s", code, stderr)
	}
	if !strings.Contains(stdout, "symlink -> "+secret) {
		t.Errorf("stdout missing the symlink target line:\n%s", stdout)
	}
	if strings.Contains(stdout, "TOP SECRET") {
		t.Errorf("stdout read through the symlink and leaked the target:\n%s", stdout)
	}
}

// ---- status --json request_id ----

func TestStatusJSONRequestID(t *testing.T) {
	t.Parallel()

	e := newCLIEnv(t, herdertest.Scenario{})
	now := time.Now().UTC().Format(time.RFC3339Nano)
	craftRun(t, e, "run-j", &meta{Status: "running"},
		obsDispatch("k1", "main/open0", "a", now, 1),
		obsDispatch("k2", "main/done0", "b", now, 1),
		obsSettle("k2", "main/done0", now, 1, "ok", "h2", ""),
	)
	stdout, _, code := e.run("status", "run-j", "--json")
	if code != 0 {
		t.Fatalf("status --json exit %d", code)
	}
	var snap struct {
		Calls []struct {
			Path      string `json:"path"`
			State     string `json:"state"`
			RequestID string `json:"request_id"`
		} `json:"calls"`
	}
	if err := json.Unmarshal([]byte(stdout), &snap); err != nil {
		t.Fatalf("unparsable: %v\n%s", err, stdout)
	}
	open, settled := 0, 0
	for _, c := range snap.Calls {
		switch c.Path {
		case "main/open0":
			open++
			if c.RequestID != "drover:run-j:k1:1" {
				t.Errorf("open call request_id %q, want drover:run-j:k1:1", c.RequestID)
			}
		case "main/done0":
			settled++
			if c.RequestID != "" {
				t.Errorf("settled call carries request_id %q", c.RequestID)
			}
		}
	}
	if open != 1 || settled != 1 {
		t.Errorf("calls open=%d settled=%d, want 1 each", open, settled)
	}
}

// ---- help ----

func TestObsHelp(t *testing.T) {
	t.Parallel()

	e := newCLIEnv(t, herdertest.Scenario{})
	for _, args := range [][]string{{"ls", "--help"}, {"result", "--help"}, {"logs", "--help"}, {"status", "--help"}} {
		stdout, stderr, code := e.run(args...)
		if code != 0 || !strings.Contains(stdout, "Usage:") || stderr != "" {
			t.Errorf("%v: exit %d stdout %q stderr %q", args, code, stdout, stderr)
		}
	}
	stdout, _, code := e.run("--help")
	if code != 0 {
		t.Fatalf("--help exit %d", code)
	}
	for _, want := range []string{"run", "workflows", "ls", "resume", "status", "result", "logs", "land"} {
		if !strings.Contains(stdout, want) {
			t.Errorf("top-level usage missing %q", want)
		}
	}
}

// ---- plan projection and rendering ----

// planFixture builds a snapshot with a rawPlan and calls in various states,
// then runs projectPlan to compute the display statuses.
func planFixture(t *testing.T, rawPlan []engine.PlanStage, calls []*callView, latestPhase, status string) *snapshot {
	t.Helper()
	s := &snapshot{
		RunID: "run-plan", Script: "ship.star", Status: status, hasMeta: true,
		Calls: calls, rawPlan: rawPlan, latestPhase: latestPhase,
	}
	s.countAndGroup()
	s.projectPlan()
	return s
}

func TestPlanStageStatuses(t *testing.T) {
	t.Parallel()
	now := time.Now()
	at := func(d time.Duration) time.Time { return now.Add(-d) }

	// done: all calls settled ok; active: latest phase or open calls;
	// failed: any failed/verify_failed/unresolved call; skipped: optional
	// stage when a later stage started; pending: nothing yet.
	calls := []*callView{
		{Path: "main/a0", Key: "k1", Phase: "implement", State: stOK, Attempt: 1, startedAt: at(10 * time.Minute), settled: at(6 * time.Minute), ElapsedS: 240},
		{Path: "main/a1", Key: "k2", Phase: "review", State: stRunning, Attempt: 1, startedAt: at(5 * time.Minute), ElapsedS: 300},
	}
	s := planFixture(t,
		[]engine.PlanStage{{Name: "implement"}, {Name: "review"}, {Name: "fix", Optional: true}, {Name: "recheck", Optional: true}},
		calls, "review", "running")

	if len(s.Plan) != 4 {
		t.Fatalf("plan stages %d, want 4", len(s.Plan))
	}
	want := []struct {
		name   string
		status planStageStatus
	}{
		{"implement", planDone},
		{"review", planActive},
		{"fix", planPending},
		{"recheck", planPending},
	}
	for i, w := range want {
		if s.Plan[i].Name != w.name || s.Plan[i].Status != w.status {
			t.Errorf("stage %d = %s/%s, want %s/%s", i, s.Plan[i].Name, s.Plan[i].Status, w.name, w.status)
		}
	}
}

func TestPlanStageFailedAndSkipped(t *testing.T) {
	t.Parallel()
	now := time.Now()
	at := func(d time.Duration) time.Time { return now.Add(-d) }

	// implement failed; review done; fix optional and skipped because recheck
	// (a later stage) has started; recheck active.
	calls := []*callView{
		{Path: "main/a0", Key: "k1", Phase: "implement", State: stFailed, Attempt: 1, startedAt: at(10 * time.Minute), settled: at(9 * time.Minute), ElapsedS: 60},
		{Path: "main/a1", Key: "k2", Phase: "review", State: stOK, Attempt: 1, startedAt: at(8 * time.Minute), settled: at(7 * time.Minute), ElapsedS: 60},
		{Path: "main/a2", Key: "k3", Phase: "recheck", State: stRunning, Attempt: 1, startedAt: at(2 * time.Minute), ElapsedS: 120},
	}
	s := planFixture(t,
		[]engine.PlanStage{{Name: "implement"}, {Name: "review"}, {Name: "fix", Optional: true}, {Name: "recheck", Optional: true}},
		calls, "recheck", "running")

	want := []planStageStatus{planFailed, planDone, planSkipped, planActive}
	for i, w := range want {
		if s.Plan[i].Status != w {
			t.Errorf("stage %d (%s) = %s, want %s", i, s.Plan[i].Name, s.Plan[i].Status, w)
		}
	}
}

func TestPlanStageSkippedOnRunOK(t *testing.T) {
	t.Parallel()
	now := time.Now()
	at := func(d time.Duration) time.Time { return now.Add(-d) }

	// Run finished ok; optional stages that never ran are skipped, not pending.
	calls := []*callView{
		{Path: "main/a0", Key: "k1", Phase: "implement", State: stOK, Attempt: 1, startedAt: at(10 * time.Minute), settled: at(9 * time.Minute), ElapsedS: 60},
		{Path: "main/a1", Key: "k2", Phase: "review", State: stOK, Attempt: 1, startedAt: at(8 * time.Minute), settled: at(7 * time.Minute), ElapsedS: 60},
	}
	s := planFixture(t,
		[]engine.PlanStage{{Name: "implement"}, {Name: "review"}, {Name: "fix", Optional: true}, {Name: "recheck", Optional: true}},
		calls, "review", "ok")

	want := []planStageStatus{planDone, planDone, planSkipped, planSkipped}
	for i, w := range want {
		if s.Plan[i].Status != w {
			t.Errorf("stage %d (%s) = %s, want %s", i, s.Plan[i].Name, s.Plan[i].Status, w)
		}
	}
}

func TestPlanStageNotSkippedOnInterrupted(t *testing.T) {
	t.Parallel()
	now := time.Now()
	at := func(d time.Duration) time.Time { return now.Add(-d) }

	// Run interrupted: optional stages that never ran stay pending, NOT skipped.
	calls := []*callView{
		{Path: "main/a0", Key: "k1", Phase: "implement", State: stOK, Attempt: 1, startedAt: at(10 * time.Minute), settled: at(9 * time.Minute), ElapsedS: 60},
	}
	s := planFixture(t,
		[]engine.PlanStage{{Name: "implement"}, {Name: "review"}, {Name: "fix", Optional: true}},
		calls, "implement", "interrupted")

	want := []planStageStatus{planDone, planPending, planPending}
	for i, w := range want {
		if s.Plan[i].Status != w {
			t.Errorf("stage %d (%s) = %s, want %s (interrupted must not skip)", i, s.Plan[i].Name, s.Plan[i].Status, w)
		}
	}
}

func TestPlanStageUnresolvedNotDone(t *testing.T) {
	t.Parallel()
	now := time.Now()
	at := func(d time.Duration) time.Time { return now.Add(-d) }

	// A stage with an unresolved call is failed, never done.
	calls := []*callView{
		{Path: "main/a0", Key: "k1", Phase: "implement", State: stOK, Attempt: 1, startedAt: at(10 * time.Minute), settled: at(9 * time.Minute), ElapsedS: 60},
		{Path: "main/a1", Key: "k2", Phase: "implement", State: stUnresolved, Attempt: 1, startedAt: at(8 * time.Minute), settled: at(7 * time.Minute), ElapsedS: 60},
	}
	s := planFixture(t,
		[]engine.PlanStage{{Name: "implement"}, {Name: "review"}},
		calls, "implement", "running")

	if s.Plan[0].Status != planFailed {
		t.Errorf("implement = %s, want failed (unresolved call present)", s.Plan[0].Status)
	}
}

func TestPlanEmptyCallsRendersTree(t *testing.T) {
	t.Parallel()
	now := time.Now()
	s := &snapshot{
		RunID: "run-plan", Script: "ship.star", Status: "running", hasMeta: true,
		rawPlan:     []engine.PlanStage{{Name: "implement"}, {Name: "review"}, {Name: "fix", Optional: true}},
		latestPhase: "implement",
	}
	s.countAndGroup()
	s.projectPlan()

	out := renderText(s, renderOpts{Compact: true}, now)
	if strings.Contains(out, "no calls journaled") {
		t.Errorf("plan tree not rendered when calls are empty:\n%s", out)
	}
	for _, want := range []string{"implement", "review", "fix", "(if needed)"} {
		if !strings.Contains(out, want) {
			t.Errorf("plan tree missing %q:\n%s", want, out)
		}
	}
	// Status glyphs: implement is active (latest phase), review and fix pending.
	if !strings.Contains(out, "●") {
		t.Errorf("plan tree missing active glyph:\n%s", out)
	}
	if !strings.Contains(out, "○") {
		t.Errorf("plan tree missing pending glyph:\n%s", out)
	}
}

func TestPlanTreeRendersUnplannedPhasesAfter(t *testing.T) {
	t.Parallel()
	now := time.Now()
	at := func(d time.Duration) time.Time { return now.Add(-d) }

	// A runtime phase not in the plan appends after the planned stages.
	calls := []*callView{
		{Path: "main/a0", Key: "k1", Phase: "implement", State: stOK, Attempt: 1, startedAt: at(10 * time.Minute), settled: at(9 * time.Minute), ElapsedS: 60},
		{Path: "main/a1", Key: "k2", Phase: "custom", State: stOK, Attempt: 1, startedAt: at(8 * time.Minute), settled: at(7 * time.Minute), ElapsedS: 60},
	}
	s := planFixture(t,
		[]engine.PlanStage{{Name: "implement"}, {Name: "review"}},
		calls, "custom", "running")

	out := renderText(s, renderOpts{Compact: true}, now)
	// The planned stages render first, then the unplanned "custom" phase.
	ip := strings.Index(out, "implement")
	cp := strings.Index(out, "custom")
	if ip < 0 || cp < 0 || ip > cp {
		t.Errorf("unplanned phase not appended after plan:\n%s", out)
	}
}

func TestCompactAlignedColumns(t *testing.T) {
	t.Parallel()
	now := time.Now()
	tok := int64(1500)
	s := &snapshot{
		RunID: "run0001", Script: "wave.star", Status: "running", Alive: true, hasMeta: true,
		Calls: []*callView{
			{Path: "main/a0", Key: "k1", Label: "x", Phase: "Wave", State: stOK, Attempt: 1, ElapsedS: 5, Tokens: &tok},
			{Path: "main/a1", Key: "k2", Label: "much-longer-label", Phase: "Wave", State: stRunning, Attempt: 1, ElapsedS: 120, noStream: true},
			{Path: "main/a2", Key: "k3", Label: "mid", Phase: "Wave", State: stFailed, Attempt: 1, ElapsedS: 30},
		},
		Phases: []*phaseView{{Name: "Wave", Done: 1, Seen: 3, Failed: 1}},
	}
	out := renderText(s, renderOpts{Compact: true}, now)
	// Rows are sorted by rank: failed(1), running(3), ok(5). The label column
	// pads to the widest label (17 cells for "much-longer-label"), so the
	// state column aligns across all rows.
	for _, want := range []string{
		"  ✗ mid                failed",
		"  ● much-longer-label  running",
		"  ✓ x                  ok",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("aligned output missing %q:\n%s", want, out)
		}
	}
}

// TestStatusWatchMultiRun: "drover status -w" with 2 live runs renders both
// stacked, then exits 0 on Ctrl-C.
func TestStatusWatchMultiRun(t *testing.T) {
	t.Parallel()
	e := newCLIEnv(t, herdertest.Scenario{})
	now := time.Now().UTC()
	at := func(d time.Duration) string { return now.Add(-d).UTC().Format(time.RFC3339Nano) }
	canon, err := canonicalRepo(e.repo)
	if err != nil {
		t.Fatal(err)
	}
	var locks []proc.Lock
	for _, id := range []string{"run-w1", "run-w2"} {
		dir := craftRun(t, e, id, &meta{Status: "running", Repo: canon, Started: at(time.Minute), ScriptName: "ship.star"})
		l, err := proc.TryLock(lockPath(dir))
		if err != nil {
			t.Fatal(err)
		}
		locks = append(locks, *l)
	}
	defer func() {
		for i := range locks {
			locks[i].Close()
		}
	}()

	c := e.startChildDir(e.repo, "status", "-w", "--interval", "100ms")
	// Wait for both runs to appear in the output.
	waitForCondition(t, "both runs in watch output", func() bool {
		out := c.stdout.String()
		return strings.Contains(out, "run-w1") && strings.Contains(out, "run-w2")
	})
	// status does not lead a process group, so signal the process directly.
	if err := c.cmd.Process.Signal(syscall.SIGINT); err != nil {
		t.Fatalf("signalling: %v", err)
	}
	if code := c.wait(t); code != 0 {
		t.Errorf("status -w exit %d, want 0 on Ctrl-C\nstdout:\n%s\nstderr:\n%s", code, c.stdout, c.stderr)
	}
}

// TestStatusWatchWaitsForNextRun: "drover status -w" with 0 live runs prints
// the waiting line and exits 0 on Ctrl-C.
func TestStatusWatchWaitsForNextRun(t *testing.T) {
	t.Parallel()
	e := newCLIEnv(t, herdertest.Scenario{})
	c := e.startChildDir(e.repo, "status", "-w", "--interval", "100ms")
	waitForCondition(t, "waiting line", func() bool {
		return strings.Contains(c.stdout.String(), "waiting for next run")
	})
	if err := c.cmd.Process.Signal(syscall.SIGINT); err != nil {
		t.Fatalf("signalling: %v", err)
	}
	if code := c.wait(t); code != 0 {
		t.Errorf("status -w exit %d, want 0 on Ctrl-C\nstdout:\n%s\nstderr:\n%s", code, c.stdout, c.stderr)
	}
}

// TestStatusWatchJSONStreamsNDJSON: "drover status -w --json" with one live
// run in the cwd repo (while another repo also has a live run) resolves the
// cwd run with resolveRun precedence and streams NDJSON frames until Ctrl-C;
// it never exits after a single one-shot snapshot.
func TestStatusWatchJSONStreamsNDJSON(t *testing.T) {
	t.Parallel()
	e := newCLIEnv(t, herdertest.Scenario{})
	now := time.Now().UTC()
	at := func(d time.Duration) string { return now.Add(-d).UTC().Format(time.RFC3339Nano) }
	canon, err := canonicalRepo(e.repo)
	if err != nil {
		t.Fatal(err)
	}
	other := t.TempDir()
	otherCanon, err := canonicalRepo(other)
	if err != nil {
		t.Fatal(err)
	}
	dir := craftRun(t, e, "run-j1", &meta{Status: "running", Repo: canon, Started: at(time.Minute), ScriptName: "ship.star"})
	lock, err := proc.TryLock(lockPath(dir))
	if err != nil {
		t.Fatal(err)
	}
	defer lock.Close()
	// A second live run in a different repo must not steal the resolution.
	dir2 := craftRun(t, e, "run-j2", &meta{Status: "running", Repo: otherCanon, Started: at(time.Minute), ScriptName: "ship.star"})
	lock2, err := proc.TryLock(lockPath(dir2))
	if err != nil {
		t.Fatal(err)
	}
	defer lock2.Close()

	c := e.startChildDir(e.repo, "status", "-w", "--json", "--interval", "100ms")
	// Two or more NDJSON lines prove a stream, not a one-shot exit.
	waitForCondition(t, "2 NDJSON frames", func() bool {
		return strings.Count(c.stdout.String(), "\n") >= 2
	})
	for _, ln := range strings.Split(strings.TrimSpace(c.stdout.String()), "\n") {
		var m map[string]any
		if err := json.Unmarshal([]byte(ln), &m); err != nil || m["run_id"] != "run-j1" {
			t.Errorf("line not a snapshot of the cwd run run-j1: %v %s", err, ln)
		}
	}
	if err := c.cmd.Process.Signal(syscall.SIGINT); err != nil {
		t.Fatalf("signalling: %v", err)
	}
	if code := c.wait(t); code != 0 {
		t.Errorf("status -w --json exit %d, want 0 on Ctrl-C\nstdout:\n%s\nstderr:\n%s", code, c.stdout, c.stderr)
	}
}

// TestStatusRepoFiltersRecentFallback: "drover status --repo <dir>" with no
// live runs in <dir> (while another repo has live and recent runs) filters
// the recent-runs fallback to <dir> strictly, before the 10-row cap.
func TestStatusRepoFiltersRecentFallback(t *testing.T) {
	t.Parallel()
	e := newCLIEnv(t, herdertest.Scenario{})
	now := time.Now().UTC()
	at := func(d time.Duration) string { return now.Add(-d).UTC().Format(time.RFC3339Nano) }
	canon, err := canonicalRepo(e.repo)
	if err != nil {
		t.Fatal(err)
	}
	other := t.TempDir()
	otherCanon, err := canonicalRepo(other)
	if err != nil {
		t.Fatal(err)
	}
	// 12 newer settled runs in the other repo would fill the whole 10-row
	// table if the repo filter ran after the cap.
	for i := 0; i < 12; i++ {
		craftRun(t, e, fmt.Sprintf("run-other-%02d", i), &meta{Status: "ok", Repo: otherCanon, Started: at(time.Duration(i) * time.Minute), ScriptName: "ship.star"})
	}
	// One live run in the other repo: --repo must still fall back to the
	// target repo's own recent history.
	dirLive := craftRun(t, e, "run-other-live", &meta{Status: "running", Repo: otherCanon, Started: at(time.Minute), ScriptName: "ship.star"})
	lock, err := proc.TryLock(lockPath(dirLive))
	if err != nil {
		t.Fatal(err)
	}
	defer lock.Close()
	// Two older settled runs in the target repo.
	for _, id := range []string{"run-mine-1", "run-mine-2"} {
		craftRun(t, e, id, &meta{Status: "ok", Repo: canon, Started: at(30 * time.Minute), ScriptName: "ship.star"})
	}

	stdout, stderr, code := runInDir(e, e.repo, "status", "--repo", e.repo)
	if code != 0 {
		t.Fatalf("status --repo exit %d, stderr %q", code, stderr)
	}
	for _, id := range []string{"run-mine-1", "run-mine-2"} {
		if !strings.Contains(stdout, id) {
			t.Errorf("recent fallback missing %s:\n%s", id, stdout)
		}
	}
	if strings.Contains(stdout, "run-other-") {
		t.Errorf("recent fallback leaked the other repo's runs:\n%s", stdout)
	}
}

// TestPlanCleanCouncilCheckSkipped: a completed clean council run (status
// ok, latest phase "check", zero check calls) projects the optional check?
// stage as skipped, never active (0/0): latestPhase only counts while the
// run is running.
func TestPlanCleanCouncilCheckSkipped(t *testing.T) {
	t.Parallel()
	now := time.Now()
	at := func(d time.Duration) time.Time { return now.Add(-d) }
	calls := []*callView{
		{Path: "main/c0", Key: "k1", Phase: "review", State: stOK, Attempt: 1, startedAt: at(10 * time.Minute), settled: at(9 * time.Minute), ElapsedS: 60},
	}
	// council.star declares plan(["review", "check?"]); the run finished ok
	// after phase("check") with no check calls journaled.
	s := planFixture(t,
		[]engine.PlanStage{{Name: "review"}, {Name: "check", Optional: true}},
		calls, "check", "ok")

	if s.Plan[0].Status != planDone {
		t.Errorf("review = %s, want done", s.Plan[0].Status)
	}
	if s.Plan[1].Status != planSkipped {
		t.Errorf("check = %s, want skipped (zero-call optional stage on a finished ok run)", s.Plan[1].Status)
	}
	out := renderText(s, renderOpts{Compact: true}, now)
	if !strings.Contains(out, "(skipped)") {
		t.Errorf("plan tree missing the (skipped) hint:\n%s", out)
	}
	if strings.Contains(out, "0/0") {
		t.Errorf("zero-call check stage rendered with an active 0/0 count:\n%s", out)
	}
}

// TestCompactLongLabelTruncatesAligned: a label longer than the 32-cell
// label column is ellipsized so the state and elapsed columns stay strictly
// aligned with shorter rows.
func TestCompactLongLabelTruncatesAligned(t *testing.T) {
	t.Parallel()
	now := time.Now()
	long := strings.Repeat("x", 40)
	s := &snapshot{
		RunID: "run0001", Script: "wave.star", Status: "running", Alive: true, hasMeta: true,
		Calls: []*callView{
			{Path: "main/a0", Key: "k1", Label: long, Phase: "Wave", State: stOK, Attempt: 1, ElapsedS: 5},
			{Path: "main/a1", Key: "k2", Label: "short", Phase: "Wave", State: stRunning, Attempt: 1, ElapsedS: 120, noStream: true},
		},
		Phases: []*phaseView{{Name: "Wave", Done: 1, Seen: 2}},
	}
	out := renderText(s, renderOpts{Compact: true}, now)
	if !strings.Contains(out, "…") {
		t.Errorf("long label not ellipsized:\n%s", out)
	}
	if strings.Contains(out, long) {
		t.Errorf("long label rendered in full:\n%s", out)
	}
	// The state column must start at the same cell offset on both rows.
	var okRow, runRow string
	for _, ln := range strings.Split(out, "\n") {
		if strings.Contains(ln, "✓") {
			okRow = ln
		}
		if strings.Contains(ln, "●") {
			runRow = ln
		}
	}
	if okRow == "" || runRow == "" {
		t.Fatalf("missing call rows:\n%s", out)
	}
	stateOff := func(line, state string) int {
		return cellWidth(line[:strings.Index(line, state)])
	}
	if stateOff(okRow, "ok") != stateOff(runRow, "running") {
		t.Errorf("state column misaligned:\n%q\n%q", okRow, runRow)
	}
}

// ---- run titles ----

// TestRunTitleExplicitPersistsAndRenders: an explicit --title lands in
// meta.json, rides along in the --json rows and snapshot, and leads the
// human TTY views (the ls TITLE column and the compact status header), while
// every piped and legacy surface keeps its exact byte layout.
func TestRunTitleExplicitPersistsAndRenders(t *testing.T) {
	t.Parallel()
	e := newCLIEnv(t, herdertest.Scenario{Rules: []herdertest.Rule{finishedWaitRule()}})
	script := e.writeScript("one.star", `def main():
    return 1
`)
	_, stderr, code := e.run("run", script, "--repo", e.repo, "--route", "m=vibe:m1", "--title", "Fix the auth bug")
	if code != 0 {
		t.Fatalf("run exit %d\n%s", code, stderr)
	}
	runID := runIDFrom(t, stderr)
	runDir := e.runDir()
	if m := e.readMeta(t, runDir); m["title"] != "Fix the auth bug" {
		t.Errorf("meta title %v, want %q", m["title"], "Fix the auth bug")
	}
	// Piped ls keeps the legacy table byte layout even for a titled run:
	// no TITLE column, and the title appears nowhere in the text rows.
	stdout, _, code := e.run("ls")
	if code != 0 {
		t.Fatalf("ls exit %d", code)
	}
	if strings.Contains(stdout, "TITLE") {
		t.Errorf("piped ls gained a TITLE column; the machine contract must stay legacy:\n%s", stdout)
	}
	if line := lsRow(stdout, runID); strings.Contains(line, "Fix the auth bug") {
		t.Errorf("piped ls row %q carries the title; piped text must stay legacy", line)
	}
	// The human TTY table carries the TITLE column and the title.
	var tty, piped strings.Builder
	rows, err := scanRuns(e.stateDir)
	if err != nil {
		t.Fatal(err)
	}
	printLSRowsView(&tty, rows, true, true)
	printLSRowsView(&piped, rows, true, false)
	if !strings.Contains(tty.String(), "TITLE") || !strings.Contains(lsRow(tty.String(), runID), "Fix the auth bug") {
		t.Errorf("TTY ls table missing the title:\n%s", tty.String())
	}
	if strings.Contains(piped.String(), "TITLE") || strings.Contains(piped.String(), "Fix the auth bug") {
		t.Errorf("legacy ls table shifted for a titled run:\n%s", piped.String())
	}
	// --json rows expose the title additively.
	stdout, _, code = e.run("ls", "--json")
	if code != 0 {
		t.Fatalf("ls --json exit %d", code)
	}
	var rowsJSON []map[string]any
	if err := json.Unmarshal([]byte(stdout), &rowsJSON); err != nil {
		t.Fatalf("ls --json unparsable: %v\n%s", err, stdout)
	}
	found := false
	for _, r := range rowsJSON {
		if r["run_id"] == runID {
			found = true
			if r["title"] != "Fix the auth bug" {
				t.Errorf("ls --json row title %v", r["title"])
			}
		}
	}
	if !found {
		t.Errorf("ls --json missing row for %s\n%s", runID, stdout)
	}
	// The status --json snapshot carries it too.
	stdout, _, code = e.run("status", runID, "--json")
	if code != 0 {
		t.Fatalf("status --json exit %d", code)
	}
	var snap map[string]any
	if err := json.Unmarshal([]byte(stdout), &snap); err != nil {
		t.Fatalf("status --json unparsable: %v\n%s", err, stdout)
	}
	if snap["title"] != "Fix the auth bug" {
		t.Errorf("status --json title %v", snap["title"])
	}
	// Compact TTY header: <title> · <workflow> · <status> · <elapsed>, the
	// run ID yielding to the title. Legacy non-compact stays byte-compatible.
	s, err := buildSnapshot(runDir, runID, time.Now(), false)
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now()
	header := strings.SplitN(renderText(s, renderOpts{Compact: true}, now), "\n", 2)[0]
	if !strings.Contains(header, "Fix the auth bug · one · ok") {
		t.Errorf("compact header %q, want <title> · <workflow> · <status>", header)
	}
	if strings.Contains(header, runID) {
		t.Errorf("compact header %q still shows the run ID next to the title", header)
	}
	legacyHeader := strings.SplitN(renderText(s, renderOpts{}, now), "\n", 2)[0]
	if !strings.Contains(legacyHeader, "drover "+runID) || !strings.Contains(legacyHeader, "one.star") {
		t.Errorf("legacy header %q changed", legacyHeader)
	}
	if strings.Contains(legacyHeader, "Fix the auth bug") {
		t.Errorf("legacy header %q gained the title; piped output must stay backward compatible", legacyHeader)
	}
	// The real piped status path renders the legacy header too.
	stdout, _, code = e.run("status", runID)
	if code != 0 {
		t.Fatalf("status exit %d", code)
	}
	first := strings.SplitN(stdout, "\n", 2)[0]
	if !strings.Contains(first, "drover "+runID) || strings.Contains(first, "Fix the auth bug") {
		t.Errorf("piped status header %q not backward compatible", first)
	}
}

// TestRunTitleStripsTerminalControls: a repository-supplied title cannot
// inject terminal escape sequences — controls are stripped at derivation
// (meta.json stays clean) and again at the display boundary (a hand-edited
// meta.json cannot smuggle them into the TTY views either).
func TestRunTitleStripsTerminalControls(t *testing.T) {
	t.Parallel()
	e := newCLIEnv(t, herdertest.Scenario{Rules: []herdertest.Rule{finishedWaitRule()}})
	script := e.writeScript("one.star", `def main():
    return 1
`)
	evil := "Fix\x1b[31m the \x1b]0;owned\x07auth\x1b[0m bug"
	_, stderr, code := e.run("run", script, "--repo", e.repo, "--route", "m=vibe:m1", "--title", evil)
	if code != 0 {
		t.Fatalf("run exit %d\n%s", code, stderr)
	}
	runID := runIDFrom(t, stderr)
	runDir := e.runDir()
	m := e.readMeta(t, runDir)
	title, _ := m["title"].(string)
	if strings.IndexFunc(title, func(r rune) bool { return r < 0x20 || r == 0x7f }) >= 0 {
		t.Errorf("meta title %q still carries control characters", title)
	}
	// A hand-edited meta.json with raw escapes is neutralized at display.
	m["title"] = evil
	raw, err := json.Marshal(m)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(runDir, "meta.json"), raw, 0o644); err != nil {
		t.Fatal(err)
	}
	s, err := buildSnapshot(runDir, runID, time.Now(), false)
	if err != nil {
		t.Fatal(err)
	}
	header := strings.SplitN(renderText(s, renderOpts{Compact: true}, time.Now()), "\n", 2)[0]
	if strings.ContainsRune(header, '\x1b') || strings.ContainsRune(header, '\x07') {
		t.Errorf("compact header %q carries terminal control characters", header)
	}
	rows, err := scanRuns(e.stateDir)
	if err != nil {
		t.Fatal(err)
	}
	var tty strings.Builder
	printLSRowsView(&tty, rows, true, true)
	if strings.ContainsRune(tty.String(), '\x1b') || strings.ContainsRune(tty.String(), '\x07') {
		t.Errorf("TTY ls table carries terminal control characters:\n%q", tty.String())
	}
}

// TestDeriveRunTitle: the auto-title precedence chain — explicit --title,
// args.title, args.target's first clause, args.packets' ids, else empty.
func TestDeriveRunTitle(t *testing.T) {
	t.Parallel()
	long := strings.Repeat("x", 100)
	capped := func(s string, n int) string { r := []rune(s); return string(r[:n-1]) + "…" }
	for _, tc := range []struct {
		name, flag, script, args, want string
	}{
		{"empty everything", "", "ship.star", `{}`, ""},
		{"malformed args yield no title", "", "ship.star", `{not json`, ""},
		{"explicit flag trimmed", "  My Title  ", "ship.star", `{}`, "My Title"},
		{"explicit flag flattened to one line", "line one\nline two", "ship.star", `{}`, "line one line two"},
		{"explicit flag capped at 80 runes", long, "ship.star", `{}`, capped(long, 80)},
		{"whitespace flag falls through", "   ", "ship.star", `{"title":"T"}`, "T"},
		{"flag beats args title", "Flag", "ship.star", `{"title":"Args"}`, "Flag"},
		{"args title", "", "ship.star", `{"title":"From args"}`, "From args"},
		{"args title empty falls through", "", "ship.star", `{"title":""}`, ""},
		{"args title beats target", "", "ship.star", `{"title":"T","target":"X"}`, "T"},
		{"target clause before paren", "", "ship.star", `{"target":"Fix the auth bug (P1): details"}`, "Fix the auth bug"},
		{"target clause before colon", "", "ship.star", `{"target":"Add feature: implement X"}`, "Add feature"},
		{"target first line only", "", "ship.star", "{\"target\":\"First line\\nsecond line\"}", "First line"},
		{"target capped at 72 runes", "", "ship.star", `{"target":"` + long + `"}`, capped(long, 72)},
		{"target beats packets", "", "ship.star", `{"target":"T","packets":[{"id":"p1"}]}`, "T"},
		{"target empty falls to packets", "", "ship.star", `{"target":"","packets":[{"id":"p1"}]}`, "ship: p1"},
		{"packets object ids", "", "ship.star", `{"packets":[{"id":"p1"},{"id":"p2"}]}`, "ship: p1, p2"},
		{"packets string elements", "", "ship.star", `{"packets":["a","b"]}`, "ship: a, b"},
		{"packets strips the .star suffix", "", "wave.star", `{"packets":[{"id":"p1"}]}`, "wave: p1"},
		{"packets capped at 72 runes", "", "ship.star", `{"packets":[{"id":"` + long + `"}]}`, capped("ship: "+long, 72)},
		{"packets empty list", "", "ship.star", `{"packets":[]}`, ""},
		{"packets without usable ids", "", "ship.star", `{"packets":[{"noid":1}]}`, ""},
		{"flag strips terminal escapes", "\x1b[31mRed\x1b[0m", "ship.star", `{}`, "[31mRed[0m"},
		{"args title strips controls", "", "ship.star", `{"title":"a\tb\u0007c"}`, "a bc"},
		{"target strips controls", "", "ship.star", "{\"target\":\"x\\u001b[2Jy\"}", "x[2Jy"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := deriveRunTitle(tc.flag, tc.script, []byte(tc.args))
			if got != tc.want {
				t.Errorf("deriveRunTitle(%q, %q, %s) = %q, want %q", tc.flag, tc.script, tc.args, got, tc.want)
			}
			if strings.IndexFunc(got, func(r rune) bool { return r < 0x20 || r == 0x7f }) >= 0 {
				t.Errorf("deriveRunTitle(%q, %q, %s) = %q carries control characters", tc.flag, tc.script, tc.args, got)
			}
		})
	}
}

// TestRunAutoTitleFromArgs: with --title omitted, the title derives from
// args.target and args.packets end to end and persists in meta.json.
func TestRunAutoTitleFromArgs(t *testing.T) {
	t.Parallel()
	t.Run("target", func(t *testing.T) {
		t.Parallel()

		e := newCLIEnv(t, herdertest.Scenario{Rules: []herdertest.Rule{finishedWaitRule()}})
		script := e.writeScript("one.star", `def main():
    return 1
`)
		_, stderr, code := e.run("run", script, "--repo", e.repo, "--route", "m=vibe:m1",
			"--arg", "target=Fix the auth bug (P1): details here")
		if code != 0 {
			t.Fatalf("run exit %d\n%s", code, stderr)
		}
		if m := e.readMeta(t, e.runDir()); m["title"] != "Fix the auth bug" {
			t.Errorf("meta title %v, want %q", m["title"], "Fix the auth bug")
		}
	})
	t.Run("packets", func(t *testing.T) {
		t.Parallel()

		e := newCLIEnv(t, herdertest.Scenario{Rules: []herdertest.Rule{finishedWaitRule()}})
		script := e.writeScript("ship.star", `def main():
    return 1
`)
		_, stderr, code := e.run("run", script, "--repo", e.repo, "--route", "m=vibe:m1",
			"--arg-json", `packets=[{"id":"p1"},{"id":"p2"}]`)
		if code != 0 {
			t.Fatalf("run exit %d\n%s", code, stderr)
		}
		runID := runIDFrom(t, stderr)
		if m := e.readMeta(t, e.runDir()); m["title"] != "ship: p1, p2" {
			t.Errorf("meta title %v, want %q", m["title"], "ship: p1, p2")
		}
		// The derived title rides in the --json row and the TTY table.
		stdout, _, code := e.run("ls", "--json")
		if code != 0 {
			t.Fatalf("ls --json exit %d", code)
		}
		if !strings.Contains(stdout, `"title":"ship: p1, p2"`) {
			t.Errorf("ls --json missing the derived title:\n%s", stdout)
		}
		rows, err := scanRuns(e.stateDir)
		if err != nil {
			t.Fatal(err)
		}
		var tty strings.Builder
		printLSRowsView(&tty, rows, true, true)
		if line := lsRow(tty.String(), runID); !strings.Contains(line, "ship: p1, p2") {
			t.Errorf("TTY ls row %q missing the derived title\n%s", line, tty.String())
		}
	})
	// A run with no title-ish args records no title key at all (omitempty).
	t.Run("no args means no title key", func(t *testing.T) {
		t.Parallel()

		e := newCLIEnv(t, herdertest.Scenario{Rules: []herdertest.Rule{finishedWaitRule()}})
		script := e.writeScript("one.star", `def main():
    return 1
`)
		if _, stderr, code := e.run("run", script, "--repo", e.repo, "--route", "m=vibe:m1"); code != 0 {
			t.Fatalf("run exit %d\n%s", code, stderr)
		}
		if m := e.readMeta(t, e.runDir()); m["title"] != nil {
			t.Errorf("meta carries title %v for an untitled run", m["title"])
		}
	})
}

// TestRunQuietAndPlain: --quiet drops every progress line on stderr while
// stdout still carries the result JSON and errors still print; --plain keeps
// line-oriented stderr progress with no ANSI escapes. Neither flag changes
// the result or the exit code.
func TestRunQuietAndPlain(t *testing.T) {
	t.Parallel()

	e := newCLIEnv(t, herdertest.Scenario{Rules: []herdertest.Rule{finishedWaitRule()}})
	script := e.writeScript("talk.star", `def main():
    log("progress note")
    print("print line")
    return agent("review", model="m")
`)
	stdout, stderr, code := e.run("run", script, "--repo", e.repo, "--route", "m=vibe:m1", "--quiet")
	if code != 0 || stderr != "" || strings.TrimSpace(stdout) == "" {
		t.Fatalf("--quiet: exit %d, stderr %q, stdout %q; want exit 0, silent stderr, JSON stdout", code, stderr, stdout)
	}
	if _, err := os.Stat(filepath.Join(e.runDir(), "result.json")); err != nil {
		t.Errorf("result.json missing under --quiet: %v", err)
	}
	stdout2, stderr, code := e.run("run", script, "--repo", e.repo, "--route", "m=vibe:m1", "--plain")
	if code != 0 || stdout2 != stdout {
		t.Fatalf("--plain: exit %d, stdout %q; want exit 0 and the same result %q", code, stdout2, stdout)
	}
	if strings.ContainsRune(stderr, '\x1b') || !strings.Contains(stderr, "drover: run ") {
		t.Errorf("--plain stderr = %q, want the run line and no ANSI escapes", stderr)
	}

	// Errors still print under --quiet.
	bad := e.writeScript("bad.star", `def main():
    fail("boom")
`)
	if _, stderr, code := e.run("run", bad, "--repo", e.repo, "--quiet"); code != 1 || !strings.Contains(stderr, "boom") {
		t.Errorf("--quiet failing workflow: exit %d stderr %q, want exit 1 naming boom", code, stderr)
	}
}

// TestLiveViewPlainQuietModes: --plain turns a terminal into the non-ANSI
// line view, TERM=dumb does the same without a flag, and a quiet view drops
// progress while handing error output the underlying writer.
func TestLiveViewPlainQuietModes(t *testing.T) {
	devNull, err := os.OpenFile(os.DevNull, os.O_WRONLY, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer devNull.Close()
	t.Setenv("TERM", "xterm-256color")
	if !liveTTY(devNull, false) || liveTTY(devNull, true) {
		t.Errorf("liveTTY(char device) = %v/%v, want true for the default view and false under --plain", liveTTY(devNull, false), liveTTY(devNull, true))
	}
	t.Setenv("TERM", "dumb")
	if liveTTY(devNull, false) {
		t.Errorf("liveTTY(char device) = true under TERM=dumb, want the plain line view")
	}

	var buf bytes.Buffer
	v := newLiveView(&buf, t.TempDir(), "r1", nil, liveOpts{Quiet: true})
	if n, err := v.Write([]byte("script line\n")); n != len("script line\n") || err != nil {
		t.Errorf("quiet Write = %d, %v; want the full count and nil", n, err)
	}
	v.Close()
	if buf.Len() != 0 {
		t.Errorf("quiet view emitted %q, want nothing", buf.String())
	}
	if w, ok := v.errWriter().(*bytes.Buffer); !ok || w != &buf {
		t.Errorf("quiet errWriter = %T, want the underlying writer so errors print", v.errWriter())
	}
}

// TestStatusVerifyFailedPrintsCheckOutput: a stVerifyFailed call whose verify
// receipt carries a failed check with non-empty CheckResult.Output prints a
// bounded excerpt of that output underneath the call row, in both the legacy
// and compact renderers; an empty Output prints nothing extra.
func TestStatusVerifyFailedPrintsCheckOutput(t *testing.T) {
	t.Parallel()
	now := time.Now()
	exit1 := 1
	mkCall := func(output string) *callView {
		return &callView{
			Path: "main/implement0", Key: "k1", Label: "impl", Phase: "implement",
			State: stVerifyFailed, Attempt: 1, HerderRunID: "h1", ElapsedS: 5,
			Kind: engine.CallKindDirect,
			Verify: &engine.VerifyReceipt{
				Verdict: "fail", ScopeOK: true,
				Checks: []engine.CheckResult{
					{Cmd: "make build", ExitCode: &exit1, Passed: false, Output: output},
					{Cmd: "make lint", ExitCode: &exit1, Passed: true},
				},
			},
		}
	}
	snap := func(c *callView) *snapshot {
		return &snapshot{
			RunID: "run0001", Script: "ship.star", Status: "ok", hasMeta: true,
			Calls:  []*callView{c},
			Phases: []*phaseView{{Name: "implement", Done: 1, Seen: 1, Complete: true, WallS: 5}},
		}
	}

	t.Run("legacy renderer prints the excerpt", func(t *testing.T) {
		t.Parallel()
		out := renderText(snap(mkCall("line one\nline two\nFAIL: TestFoo expected true\n")), renderOpts{}, now)
		if !strings.Contains(out, "✗ main/implement0: verify failed (terminal)") {
			t.Errorf("missing the main verify-failed row:\n%s", out)
		}
		for _, want := range []string{"line one", "line two", "FAIL: TestFoo expected true"} {
			if !strings.Contains(out, want) {
				t.Errorf("output missing %q:\n%s", want, out)
			}
		}
		// The passing check's (empty) output prints nothing.
		if strings.Contains(out, "make lint") {
			t.Errorf("passing check leaked into the excerpt:\n%s", out)
		}
	})

	t.Run("compact renderer prints the excerpt", func(t *testing.T) {
		t.Parallel()
		out := renderText(snap(mkCall("FAIL: TestFoo expected true\n")), renderOpts{Compact: true}, now)
		if !strings.Contains(out, "FAIL: TestFoo expected true") {
			t.Errorf("compact output missing the check output:\n%s", out)
		}
	})

	t.Run("empty Output prints nothing extra", func(t *testing.T) {
		t.Parallel()
		withOutput := renderText(snap(mkCall("some failure detail\n")), renderOpts{}, now)
		withoutOutput := renderText(snap(mkCall("")), renderOpts{}, now)
		if strings.Contains(withoutOutput, "some failure detail") {
			t.Errorf("empty Output leaked excerpt lines:\n%s", withoutOutput)
		}
		// The main row is byte-identical whether or not Output is populated.
		rowOf := func(out string) string {
			for _, ln := range strings.Split(out, "\n") {
				if strings.Contains(ln, "verify failed") {
					return ln
				}
			}
			return ""
		}
		if rowOf(withOutput) != rowOf(withoutOutput) {
			t.Errorf("main row changed with Output populated:\nwith:    %q\nwithout: %q",
				rowOf(withOutput), rowOf(withoutOutput))
		}
	})

	t.Run("excerpt is bounded to the last few lines", func(t *testing.T) {
		t.Parallel()
		var b strings.Builder
		for i := 0; i < 10; i++ {
			fmt.Fprintf(&b, "line %d\n", i)
		}
		out := renderText(snap(mkCall(b.String())), renderOpts{}, now)
		if strings.Contains(out, "line 0") || strings.Contains(out, "line 5") {
			t.Errorf("excerpt not bounded to the last lines:\n%s", out)
		}
		for _, want := range []string{"line 7", "line 8", "line 9"} {
			if !strings.Contains(out, want) {
				t.Errorf("bounded excerpt missing %q:\n%s", want, out)
			}
		}
	})

	t.Run("no Verify receipt prints nothing extra", func(t *testing.T) {
		t.Parallel()
		c := mkCall("ignored")
		c.Verify = nil
		out := renderText(snap(c), renderOpts{}, now)
		if strings.Contains(out, "ignored") {
			t.Errorf("nil Verify leaked output:\n%s", out)
		}
	})

	t.Run("terminal control sequences are neutralized", func(t *testing.T) {
		t.Parallel()
		// CSI color codes, a BEL, an OSC title sequence and bold codes ride
		// in the captured check output; none may reach the terminal, while
		// the printable text around them survives.
		out := renderText(snap(mkCall("\x1b[31mboom\x1b[0m\x07\n\x1b]0;evil-title\x07after-osc\nplain\x1b[1m bold\x1b[0m\n")), renderOpts{}, now)
		for _, want := range []string{"boom", "after-osc", "plain bold"} {
			if !strings.Contains(out, want) {
				t.Errorf("output missing printable text %q:\n%q", want, out)
			}
		}
		if strings.Contains(out, "evil-title") || strings.Contains(out, "31m") {
			t.Errorf("escape sequence payload leaked into the output:\n%q", out)
		}
		for _, r := range out {
			if r != '\n' && unicode.IsControl(r) {
				t.Errorf("rendered output carries control rune %q:\n%q", r, out)
				break
			}
		}
		// The compact renderer neutralizes the same output.
		cout := renderText(snap(mkCall("\x1b[31mboom\x1b[0m\x07\n")), renderOpts{Compact: true}, now)
		if strings.ContainsRune(cout, '\x1b') || strings.ContainsRune(cout, '\x07') || !strings.Contains(cout, "boom") {
			t.Errorf("compact output not neutralized:\n%q", cout)
		}
	})
}

// TestStatusWatchCompactOnPipe: `drover status <id> -w --compact` renders the
// compact glyph frame even when stdout is a pipe; the default non-TTY watch
// stays legacy lossless. watchStatusV's --verbose wins over --compact (the
// CLI refuses the combination, so the override is pinned at that seam).
func TestStatusWatchCompactOnPipe(t *testing.T) {
	t.Parallel()

	e := newCLIEnv(t, herdertest.Scenario{Rules: []herdertest.Rule{finishedWaitRule()}})
	script := e.writeScript("one.star", oneAgentScript)
	_, stderr, code := e.run("run", script, "--repo", e.repo, "--route", "m=vibe:m1")
	if code != 0 {
		t.Fatalf("run exit %d\n%s", code, stderr)
	}
	runID := runIDFrom(t, stderr)

	watch := func(t *testing.T, extra ...string) string {
		t.Helper()
		args := append([]string{"status", runID, "--watch", "--interval", "150ms"}, extra...)
		stdout, errOut, c := e.run(args...)
		if c != 0 {
			t.Fatalf("status %v exit %d\nstdout: %s\nstderr: %s", args, c, stdout, errOut)
		}
		// The CLI test's stdout is a pipe, never a TTY: --compact is the only
		// way to reach the compact view from here.
		return stdout
	}

	// The compact frame is recognizable by its header (workflow name without
	// .star, no "drover " prefix, no routes wall) — never by a glyph alone,
	// since both views carry the phase check mark.
	compactFrame := func(out string) bool {
		return !strings.Contains(out, "routes:") && !strings.Contains(out, "drover "+runID)
	}
	compactOut := watch(t, "--compact")
	if !compactFrame(compactOut) {
		t.Errorf("--compact on a pipe did not render the compact frame:\n%s", compactOut)
	}
	if !strings.Contains(compactOut, "one · ") {
		t.Errorf("compact watch frame has no compact header:\n%s", compactOut)
	}
	// The default non-TTY watch stays legacy lossless.
	defaultOut := watch(t)
	if compactFrame(defaultOut) {
		t.Errorf("default non-TTY watch rendered the compact frame:\n%s", defaultOut)
	}
	if !strings.Contains(defaultOut, "drover "+runID) {
		t.Errorf("default non-TTY watch missing the legacy header:\n%s", defaultOut)
	}
	if !strings.Contains(defaultOut, "routes:") {
		t.Errorf("default non-TTY watch dropped the routes wall:\n%s", defaultOut)
	}

	// --verbose wins over --compact, per watchStatusV's seam contract (the
	// CLI refuses the combination outright, so the override is pinned here).
	runDir := e.runDir()
	var verboseOut, errBuf bytes.Buffer
	if c := watchStatusV(runDir, runID, 150*time.Millisecond, false, false, true, true, &verboseOut, &errBuf); c != 0 {
		t.Fatalf("watchStatusV exit %d\n%s", c, errBuf.String())
	}
	if compactFrame(verboseOut.String()) {
		t.Errorf("watchStatusV verbose over compact rendered the compact frame:\n%s", verboseOut.String())
	}
	if !strings.Contains(verboseOut.String(), "drover "+runID) {
		t.Errorf("watchStatusV verbose over compact missing the legacy header:\n%s", verboseOut.String())
	}
}

// TestRenderCallLabelSanitized: a call label carrying newlines or terminal
// control sequences is flattened and neutralized by the row gloss, so no
// ESC/BEL/newline byte from a label reaches the terminal in a rendered call
// row or in the plain live view.
func TestRenderCallLabelSanitized(t *testing.T) {
	t.Parallel()

	now := time.Now()
	evil := "fix\x1b[31m the\nbug\x1b]0;owned\x07\n"
	mkCall := func(state callState, label string) *callView {
		return &callView{
			Path: "main/agent0", Key: "k1", Label: label, Phase: "Work",
			State: state, Attempt: 1, HerderRunID: "h1", ElapsedS: 5,
		}
	}
	snap := func(c *callView) *snapshot {
		return &snapshot{
			RunID: "run0001", Script: "one.star", Status: "ok", hasMeta: true,
			Calls:  []*callView{c},
			Phases: []*phaseView{{Name: "Work", Done: 1, Seen: 1, Complete: true, WallS: 5}},
		}
	}

	t.Run("callLabelGloss sanitizes the label", func(t *testing.T) {
		t.Parallel()
		gloss := callLabelGloss(mkCall(stOK, evil))
		if !strings.HasPrefix(gloss, " · ") {
			t.Fatalf("gloss = %q, want the \" · \" suffix", gloss)
		}
		if strings.ContainsAny(gloss, "\x1b\x07\n\r") {
			t.Errorf("gloss carries a control byte: %q", gloss)
		}
		if !strings.Contains(gloss, "fix the bug") {
			t.Errorf("gloss = %q, want the printable label text on one line", gloss)
		}
		// A label that only repeated the path adds nothing once its control
		// bytes are gone, and neither does one with no printable text.
		if g := callLabelGloss(mkCall(stOK, "main/agent0\x1b[0m\n")); g != "" {
			t.Errorf("gloss = %q, want empty for a label that only repeats the path", g)
		}
		if g := callLabelGloss(mkCall(stOK, "\x1b[0m\n\t")); g != "" {
			t.Errorf("gloss = %q, want empty for a label with no printable text", g)
		}
	})

	// The legacy row glosses the label, so the evil label rides there.
	t.Run("legacy row carries no control bytes", func(t *testing.T) {
		t.Parallel()
		out := renderText(snap(mkCall(stOK, evil)), renderOpts{}, now)
		if !strings.Contains(out, "· fix the bug") {
			t.Errorf("legacy row missing the sanitized label gloss:\n%q", out)
		}
		assertNoControlBytes(t, out)
	})

	// The compact TTY view leads with the label, so the same evil label rides
	// the leading name column; the row keeps its glue on one line.
	t.Run("compact row sanitizes the leading label", func(t *testing.T) {
		t.Parallel()
		out := renderText(snap(mkCall(stOK, evil)), renderOpts{Compact: true}, now)
		if !strings.Contains(out, "fix the bug") {
			t.Errorf("compact row missing the sanitized label:\n%q", out)
		}
		assertNoControlBytes(t, out)
		if n := strings.Count(out, "\n"); n != 3 {
			t.Errorf("compact row broke into %d lines, want 3 (header, one row, blank):\n%q", n, out)
		}
	})

	// Two calls whose labels collide once sanitized still disambiguate: the
	// duplicate map is keyed on the sanitized label, and the appended path
	// carries no control byte from either label.
	t.Run("compact duplicate labels disambiguate on the sanitized text", func(t *testing.T) {
		t.Parallel()
		first := mkCall(stOK, evil)
		second := mkCall(stOK, "fix the bug\x1b[1m")
		second.Path, second.Key, second.HerderRunID = "main/agent1", "k2", "h2"
		s := snap(first)
		s.Calls = []*callView{first, second}
		out := renderText(s, renderOpts{Compact: true}, now)
		if !strings.Contains(out, "main/agent0") || !strings.Contains(out, "main/agent1") {
			t.Errorf("compact rows did not disambiguate the colliding labels:\n%q", out)
		}
		if strings.Count(out, "fix the bug") < 2 {
			t.Errorf("compact rows lost a sanitized label:\n%q", out)
		}
		assertNoControlBytes(t, out)
	})

	// A queued row prints the label in its legacy text, not only through the
	// gloss, so it must be sanitized there too.
	t.Run("queued row carries no control bytes", func(t *testing.T) {
		t.Parallel()
		out := renderText(snap(mkCall(stQueued, evil)), renderOpts{}, now)
		if !strings.Contains(out, "fix the bug") {
			t.Errorf("queued row missing the sanitized label:\n%q", out)
		}
		assertNoControlBytes(t, out)
		if n := strings.Count(out, "\n"); n != 3 {
			t.Errorf("queued row broke into %d lines, want 3 (header, one row, blank):\n%q", n, out)
		}
	})

	// The plain live view prints its transition lines through the same gloss.
	t.Run("plain live output carries no control bytes", func(t *testing.T) {
		t.Parallel()
		var buf bytes.Buffer
		v := &liveView{w: &buf, runID: "run0001", seen: map[string]callState{}}
		v.emitTransitionsLocked(snap(mkCall(stOK, evil)), now)
		out := buf.String()
		if !strings.Contains(out, "fix the bug") {
			t.Errorf("live transition line missing the sanitized label:\n%q", out)
		}
		assertNoControlBytes(t, out)
	})
}

// assertNoControlBytes asserts one rendered frame carries no ESC, BEL or
// other C0 control byte besides its own newlines.
func assertNoControlBytes(t *testing.T, out string) {
	t.Helper()
	for _, r := range out {
		if r != '\n' && unicode.IsControl(r) {
			t.Errorf("rendered frame carries control rune %q:\n%q", r, out)
			break
		}
	}
}
