package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/Shaance/drover/internal/engine"
	"github.com/Shaance/drover/internal/herdertest"
)

// TestMetaVersion: an unbudgeted --no-retry run writes meta.json version 1
// (byte-identical to pre-F1); a newer version fails closed on resume and
// status; a v0 meta without any version still resumes.
func TestMetaVersion(t *testing.T) {
	t.Parallel()

	e := newCLIEnv(t, herdertest.Scenario{Rules: []herdertest.Rule{finishedWaitRule()}})
	script := e.writeScript("one.star", oneAgentScript)
	if _, stderr, code := e.run("run", script, "--repo", e.repo, "--route", "m=vibe:m1", "--no-retry"); code != 0 {
		t.Fatalf("run exit %d\n%s", code, stderr)
	}
	runDir := e.runDir()
	m := e.readMeta(t, runDir)
	if got := m["version"]; got != float64(1) {
		t.Fatalf("unbudgeted meta.json version = %v, want 1", got)
	}
	mp := metaPath(runDir)
	data, err := os.ReadFile(mp)
	if err != nil {
		t.Fatal(err)
	}
	// A newer version refuses resume and status before anything else. The
	// sentinel is metaVersion+1, so it stays "newer than this drover" across
	// every version bump.
	newerVersion := metaVersion + 1
	newer := bytes.Replace(data, []byte(`"version": 1`), []byte(fmt.Sprintf(`"version": %d`, newerVersion)), 1)
	if bytes.Equal(newer, data) {
		t.Fatal(`"version": 1 not found in meta.json`)
	}
	if err := os.WriteFile(mp, newer, 0o644); err != nil {
		t.Fatal(err)
	}
	wantVersion := fmt.Sprintf("version %d", newerVersion)
	for _, args := range [][]string{{"resume", e.runs()[0]}, {"status", e.runs()[0]}} {
		_, stderr, code := e.run(args...)
		if code != 1 || !strings.Contains(stderr, wantVersion) {
			t.Errorf("%v: exit %d stderr %q, want exit 1 naming %s", args, code, stderr, wantVersion)
		}
	}
	// A v0 meta without the version field stays resumable.
	v0 := bytes.Replace(data, []byte("  \"version\": 1,\n"), nil, 1)
	if bytes.Equal(v0, data) {
		t.Fatal("version line not found in meta.json")
	}
	if err := os.WriteFile(mp, v0, 0o644); err != nil {
		t.Fatal(err)
	}
	if _, stderr, code := e.run("resume", e.runs()[0]); code != 0 {
		t.Errorf("v0 resume: exit %d, want 0\n%s", code, stderr)
	}
}

// TestMetaVersionBudgeted: a --no-retry run with F1 budgets writes meta.json
// version 2 — the version a pre-F1 drover (which understands only version 1)
// refuses — while an unbudgeted --no-retry run keeps version 1; resuming with
// a budget override upgrades a version-1 meta to version 2 (resume never
// upgrades into the v5 retry lifecycle).
func TestMetaVersionBudgeted(t *testing.T) {
	t.Parallel()

	e := newCLIEnv(t, herdertest.Scenario{Rules: []herdertest.Rule{finishedWaitRule()}})
	script := e.writeScript("one.star", oneAgentScript)
	if _, stderr, code := e.run("run", script, "--repo", e.repo, "--route", "m=vibe:m1", "--max-tokens", "1000", "--no-retry"); code != 0 {
		t.Fatalf("budgeted run exit %d\n%s", code, stderr)
	}
	m := e.readMeta(t, e.runDir())
	if got := m["version"]; got != float64(2) {
		t.Fatalf("budgeted meta.json version = %v, want 2 (a pre-F1 drover refuses it)", got)
	}
	// Resume without overrides keeps version 2; a version-1 run gaining a
	// budget override on resume is upgraded to version 2.
	e2 := newCLIEnv(t, herdertest.Scenario{Rules: []herdertest.Rule{finishedWaitRule()}})
	script2 := e2.writeScript("one.star", oneAgentScript)
	if _, stderr, code := e2.run("run", script2, "--repo", e2.repo, "--route", "m=vibe:m1", "--no-retry"); code != 0 {
		t.Fatalf("run exit %d\n%s", code, stderr)
	}
	if got := e2.readMeta(t, e2.runDir())["version"]; got != float64(1) {
		t.Fatalf("unbudgeted meta.json version = %v, want 1", got)
	}
	if _, stderr, code := e2.run("resume", e2.runs()[0], "--max-usd", "5"); code != 0 {
		t.Fatalf("resume with --max-usd exit %d\n%s", code, stderr)
	}
	m2 := e2.readMeta(t, e2.runDir())
	if got := m2["version"]; got != float64(2) {
		t.Errorf("resumed-with-budget meta.json version = %v, want 2", got)
	}
	if got := m2["max_usd"]; got != float64(5) {
		t.Errorf("resumed max_usd = %v, want 5", got)
	}
}

// TestVerifyFlags: --verify-cap and --verify-deadline parse, validate, persist
// into meta.json for resume, and appear in the run help.
func TestVerifyFlags(t *testing.T) {
	t.Parallel()

	e := newCLIEnv(t, herdertest.Scenario{Rules: []herdertest.Rule{finishedWaitRule()}})
	script := e.writeScript("one.star", oneAgentScript)
	for _, tc := range []struct{ name, flag, value string }{
		{"cap zero", "--verify-cap", "0"},
		{"cap negative", "--verify-cap", "-1"},
		{"cap non-numeric", "--verify-cap", "many"},
		{"deadline unparsable", "--verify-deadline", "soon"},
		{"deadline zero", "--verify-deadline", "0s"},
		{"deadline negative", "--verify-deadline", "-5m"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, _, code := e.run("run", script, "--repo", e.repo, tc.flag, tc.value)
			if code != 2 {
				t.Errorf("exit %d, want 2 (usage error)", code)
			}
		})
	}
	stdout, _, code := e.run("run", "--help")
	if code != 0 || !strings.Contains(stdout, "--verify-cap") || !strings.Contains(stdout, "--verify-deadline") {
		t.Errorf("run --help misses the verify flags: exit %d\n%s", code, stdout)
	}
	if _, stderr, code := e.run("run", script, "--repo", e.repo, "--route", "m=vibe:m1",
		"--verify-cap", "3", "--verify-deadline", "5m"); code != 0 {
		t.Fatalf("run exit %d\n%s", code, stderr)
	}
	m := e.readMeta(t, e.runDir())
	if m["verify_cap"] != float64(3) || m["verify_deadline"] != "5m0s" {
		t.Errorf("meta.json verify_cap %v verify_deadline %v, want 3 and 5m0s", m["verify_cap"], m["verify_deadline"])
	}
	// A corrupt stored verify_deadline refuses the resume like a bad deadline.
	mp := metaPath(e.runDir())
	data, err := os.ReadFile(mp)
	if err != nil {
		t.Fatal(err)
	}
	corrupt := bytes.Replace(data, []byte(`"verify_deadline": "5m0s"`), []byte(`"verify_deadline": "bogus"`), 1)
	if bytes.Equal(corrupt, data) {
		t.Fatal("verify_deadline not found in meta.json")
	}
	if err := os.WriteFile(mp, corrupt, 0o644); err != nil {
		t.Fatal(err)
	}
	_, stderr, code := e.run("resume", e.runs()[0])
	if code != 1 || !strings.Contains(stderr, "bad verify_deadline") {
		t.Errorf("resume: exit %d stderr %q, want exit 1 naming the bad verify_deadline", code, stderr)
	}
}

// craftVerifyFailedJournal appends a direct dispatch + verify_failed settle
// pair to the run's journal, as a crashed earlier invocation would have
// written them.
func craftVerifyFailedJournal(t *testing.T, runDir string) {
	t.Helper()
	key := strings.Repeat("a", 64)
	now := time.Now().UTC().Format(time.RFC3339Nano)
	checks := []any{map[string]any{"cmd": "make", "exit_code": 1, "passed": false}}
	dispatch := map[string]any{
		"type": "dispatch", "time": now, "key": key, "path": "main/implement0", "attempt": 1,
		"route": map[string]any{"executor": "vibe", "model": "m1", "effort": "", "profile": ""},
		"label": "p1", "kind": "direct",
	}
	receipt := map[string]any{
		"status": "verify_failed", "run_id": "run-p1", "worktree": "/wt/p1",
		"base_sha": strings.Repeat("1", 40), "scope_ok": true,
		"checks": checks, "changed_files": []any{"a.go"}, "report_path": "", "error": "check failed",
	}
	settle := map[string]any{
		"type": "settle", "time": now, "key": key, "path": "main/implement0", "attempt": 1,
		"status": "verify_failed", "run_ref": "run-p1", "value": receipt, "report": "", "error": "check failed",
		"worktree": "/wt/p1",
		"verify":   map[string]any{"verdict": "fail", "scope_ok": true, "checks": checks, "changed_files": []any{"a.go"}},
	}
	var buf bytes.Buffer
	for _, line := range []map[string]any{dispatch, settle} {
		b, err := json.Marshal(line)
		if err != nil {
			t.Fatal(err)
		}
		buf.Write(b)
		buf.WriteByte('\n')
	}
	f, err := os.OpenFile(filepath.Join(runDir, "journal.jsonl"), os.O_APPEND|os.O_WRONLY, 0o644)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.Write(buf.Bytes()); err != nil {
		f.Close()
		t.Fatal(err)
	}
	if err := f.Close(); err != nil {
		t.Fatal(err)
	}
}

// TestExit3ReplayedVerifyFailed: a verify_failed that settled in an earlier
// invocation still exits 3 on every later resume, with the terminal
// non-retry guidance, and status renders it in text and --json.
func TestExit3ReplayedVerifyFailed(t *testing.T) {
	t.Parallel()

	e := newCLIEnv(t, herdertest.Scenario{})
	script := e.writeScript("noop.star", "def main():\n    return 1\n")
	if _, stderr, code := e.run("run", script, "--repo", e.repo); code != 0 {
		t.Fatalf("run exit %d\n%s", code, stderr)
	}
	runID := e.runs()[0]
	craftVerifyFailedJournal(t, e.runDir())
	for i := 0; i < 2; i++ {
		_, stderr, code := e.run("resume", runID)
		if code != 3 {
			t.Fatalf("resume %d: exit %d, want 3\n%s", i+1, code, stderr)
		}
		if !strings.Contains(stderr, "verify_failed") || !strings.Contains(stderr, "terminal verification failure") ||
			!strings.Contains(stderr, "drover status "+runID) || !strings.Contains(stderr, "not retried on resume") {
			t.Errorf("resume %d stderr %q, want the terminal verify_failed guidance", i+1, stderr)
		}
		if strings.Contains(stderr, "retries them") {
			t.Errorf("resume %d stderr %q, must not give retry guidance for verify_failed", i+1, stderr)
		}
	}
	// --json: counts, the call's state, label and worktree, and the action.
	stdout, _, code := e.run("status", runID, "--json")
	if code != 0 {
		t.Fatalf("status --json exit %d", code)
	}
	var snap struct {
		Counts struct {
			VerifyFailed int `json:"verify_failed"`
		} `json:"counts"`
		Calls []struct {
			State      string `json:"state"`
			StateLabel string `json:"state_label"`
			Worktree   string `json:"worktree"`
		} `json:"calls"`
		Phases []struct {
			Name   string `json:"name"`
			Seen   int    `json:"seen"`
			Failed int    `json:"failed"`
		} `json:"phases"`
		RecommendedAction string `json:"recommended_action"`
	}
	if err := json.Unmarshal([]byte(stdout), &snap); err != nil {
		t.Fatalf("status --json: %v\n%s", err, stdout)
	}
	if snap.Counts.VerifyFailed != 1 {
		t.Errorf("counts.verify_failed = %d, want 1", snap.Counts.VerifyFailed)
	}
	if len(snap.Phases) != 1 || snap.Phases[0].Seen != 1 || snap.Phases[0].Failed != 1 {
		t.Errorf("phases = %+v, want one phase with seen 1 and failed 1 (verify_failed counts as failed)", snap.Phases)
	}
	if len(snap.Calls) != 1 || snap.Calls[0].State != "verify_failed" ||
		snap.Calls[0].StateLabel != "verify failed (terminal)" || snap.Calls[0].Worktree != "/wt/p1" {
		t.Errorf("calls %+v, want one verify_failed call labeled terminal with its worktree", snap.Calls)
	}
	if !strings.Contains(snap.RecommendedAction, "inspect failed verification worktree(s) (terminal; not retried on resume)") {
		t.Errorf("recommended_action %q, want the terminal inspection guidance", snap.RecommendedAction)
	}
	// Human text: the ✗ glyph, the terminal label and the worktree.
	stdout, _, code = e.run("status", runID)
	if code != 0 {
		t.Fatalf("status exit %d", code)
	}
	for _, want := range []string{"✗", "verify failed (terminal)", "/wt/p1", "1 verify failed"} {
		if !strings.Contains(stdout, want) {
			t.Errorf("status text misses %q:\n%s", want, stdout)
		}
	}
}

// TestExitFailuresUnit pins the accounting split directly: failed counts only
// what settled during this invocation, verify_failed counts even when it
// settled earlier and was only replayed — but only on a path's headline
// (latest) attempt, so a superseded verify_failed after a successful reroute
// exits 0, not 3.
func TestExitFailuresUnit(t *testing.T) {
	t.Parallel()

	vf := engine.CallState{Key: "k1", Path: "p1", Attempt: 1, Status: engine.StatusVerifyFailed}
	failed, verifyFailed := exitFailures([]engine.CallState{vf}, []engine.CallState{vf})
	if len(failed) != 0 || len(verifyFailed) != 1 || verifyFailed[0] != "p1" {
		t.Errorf("replayed verify_failed: failed %v verifyFailed %v, want [] and [p1]", failed, verifyFailed)
	}
	f := engine.CallState{Key: "k2", Path: "p2", Attempt: 1, Status: engine.StatusFailed}
	failed, verifyFailed = exitFailures(nil, []engine.CallState{f, vf})
	if len(failed) != 1 || failed[0] != "p2" || len(verifyFailed) != 1 {
		t.Errorf("fresh failed + replayed verify_failed: failed %v verifyFailed %v", failed, verifyFailed)
	}
	// A failed key already settled before this invocation does not count.
	failed, _ = exitFailures([]engine.CallState{f}, []engine.CallState{f})
	if len(failed) != 0 {
		t.Errorf("previously settled failed: failed %v, want none", failed)
	}
	// A superseded verify_failed key whose path's headline attempt settled ok
	// after a reroute does not force exit 3.
	t1 := time.Now().Add(-time.Hour)
	t2 := time.Now()
	old := engine.CallState{Key: "k-old", Path: "p3", Attempt: 1, Status: engine.StatusVerifyFailed, Settled: t1}
	headline := engine.CallState{Key: "k-new", Path: "p3", Attempt: 1, Status: engine.StatusOK, Settled: t2}
	failed, verifyFailed = exitFailures(nil, []engine.CallState{old, headline})
	if len(failed) != 0 || len(verifyFailed) != 0 {
		t.Errorf("superseded verify_failed + ok reroute: failed %v verifyFailed %v, want both empty (exit 0)", failed, verifyFailed)
	}
	// The reverse — the verify_failed key is the headline (later settle) — still counts.
	vfHeadline := engine.CallState{Key: "k-vf", Path: "p3", Attempt: 2, Status: engine.StatusVerifyFailed, Settled: t2}
	okOlder := engine.CallState{Key: "k-ok", Path: "p3", Attempt: 1, Status: engine.StatusOK, Settled: t1}
	failed, verifyFailed = exitFailures(nil, []engine.CallState{okOlder, vfHeadline})
	if len(verifyFailed) != 1 || verifyFailed[0] != "p3" {
		t.Errorf("headline verify_failed: failed %v verifyFailed %v, want [p3]", failed, verifyFailed)
	}
}

// TestRecommendVerifyFailedGating: the inspect-worktrees recommendation fires
// only once the run is no longer running; while a wave is live, polling agents
// are still told to wait.
func TestRecommendVerifyFailedGating(t *testing.T) {
	t.Parallel()

	live := &snapshot{RunID: "r1", Status: "running", Alive: true,
		Counts: countsView{VerifyFailed: 1, Running: 1}}
	if got := live.recommend(); strings.Contains(got, "inspect failed verification") || !strings.Contains(got, "wait") {
		t.Errorf("live recommend = %q, want waiting guidance while running", got)
	}
	done := &snapshot{RunID: "r1", Status: "ok", Counts: countsView{VerifyFailed: 1}}
	if got := done.recommend(); !strings.Contains(got, "inspect failed verification worktree(s)") {
		t.Errorf("finished recommend = %q, want the terminal inspection guidance", got)
	}
}

// TestCLIImplementE2E drives real direct implement() calls end to end through
// drover run, drover status --json, and drover resume using the stub herder:
// one passing packet and one terminal verify_failed packet (exit 3 on both run
// and resume with zero new dispatches on resume).
func TestCLIImplementE2E(t *testing.T) {
	t.Parallel()

	sc := herdertest.Scenario{Rules: []herdertest.Rule{
		{
			Cmd: "dispatch", Match: map[string]string{"executor": "vibe"}, CreateRun: true, SetState: "finished",
			WorktreeEdits: []herdertest.FileEdit{{Path: "a/one.txt", Content: "ok\n"}},
		},
		{
			Cmd: "dispatch", Match: map[string]string{"executor": "codex"}, CreateRun: true, SetState: "finished",
			WorktreeEdits: []herdertest.FileEdit{{Path: "b/two.txt", Content: "bad\n"}},
		},
		{Cmd: "wait"},
		{Cmd: "report"},
		{Cmd: "status"},
		{Cmd: "verify"},
	}}
	e := newCLIEnv(t, sc)
	script := e.writeScript("wave_e2e.star", `def main():
    return parallel([
        lambda: implement("edit a", model="m1", paths=["a"], checks=["true"], label="p1"),
        lambda: implement("edit b", model="m2", paths=["b"], checks=["false"], label="p2"),
    ])
`)
	stdout, stderr, code := e.run("run", script, "--repo", e.repo, "--route", "m1=vibe:v1", "--route", "m2=codex:c1", "--verify-cap", "1")
	if code != 3 {
		t.Fatalf("run exit %d, want 3\nstdout: %s\nstderr: %s", code, stdout, stderr)
	}
	if !strings.Contains(stderr, "verify_failed") {
		t.Errorf("stderr %q, want verify_failed guidance", stderr)
	}
	var res []map[string]any
	if err := json.Unmarshal([]byte(stdout), &res); err != nil || len(res) != 2 {
		t.Fatalf("stdout JSON = %q (err %v), want 2 receipts", stdout, err)
	}
	statuses := map[string]int{}
	for _, r := range res {
		statuses[r["status"].(string)]++
		if r["worktree"] == "" {
			t.Errorf("receipt %v missing worktree", r)
		}
	}
	if statuses["ok"] != 1 || statuses["verify_failed"] != 1 {
		t.Fatalf("statuses = %v, want 1 ok and 1 verify_failed", statuses)
	}
	dispatchesBefore := e.logCount("dispatch")
	if dispatchesBefore != 2 {
		t.Fatalf("dispatches = %d, want 2", dispatchesBefore)
	}
	runID := runIDFrom(t, stderr)
	stOut, stErr, stCode := e.run("status", runID, "--json")
	if stCode != 0 {
		t.Fatalf("status --json exit %d\n%s", stCode, stErr)
	}
	var snap struct {
		Counts struct {
			OK           int `json:"ok"`
			VerifyFailed int `json:"verify_failed"`
		} `json:"counts"`
		Calls []struct {
			Worktree string `json:"worktree"`
		} `json:"calls"`
	}
	if err := json.Unmarshal([]byte(stOut), &snap); err != nil {
		t.Fatalf("status --json parse: %v\n%s", err, stOut)
	}
	if snap.Counts.OK != 1 || snap.Counts.VerifyFailed != 1 {
		t.Errorf("status counts = %+v, want ok=1 verify_failed=1", snap.Counts)
	}
	for _, c := range snap.Calls {
		if c.Worktree == "" {
			t.Errorf("status --json call missing worktree: %s", stOut)
		}
	}
	// Resume must replay both terminal calls with zero new dispatches and still exit 3.
	_, resErr, resCode := e.run("resume", runID)
	if resCode != 3 {
		t.Fatalf("resume exit %d, want 3\n%s", resCode, resErr)
	}
	if got := e.logCount("dispatch"); got != dispatchesBefore {
		t.Errorf("resume dispatched %d times, want 0 new dispatches (total %d)", got-dispatchesBefore, dispatchesBefore)
	}
}

// directRepairPhase1Rules is the stub scenario for a direct implement() call
// whose turn-1 check fails (a/check.txt is absent) and whose repair resume is
// permanently rejected (exit 2, data null): the attempt stays open with the
// turn-1 verify_failed outcome and the delta brief saved, the exact crash
// window a resume re-enters.
func directRepairPhase1Rules() []herdertest.Rule {
	two := 2
	return []herdertest.Rule{
		{Cmd: "dispatch", CreateRun: true, SetState: "finished",
			WorktreeEdits: []herdertest.FileEdit{{Path: "a/one.txt", Content: "ok\n"}}},
		{Cmd: "wait"},
		{Cmd: "verify"},
		{Cmd: "resume", Exit: &two,
			Envelope: json.RawMessage(`{"ok":false,"data":null,"error":"brief rejected"}`)},
	}
}

// directRepairPhase2Rules is the recovery scenario: the repair resume writes
// a/check.txt so the turn-2 verify passes.
func directRepairPhase2Rules() []herdertest.Rule {
	return []herdertest.Rule{
		{Cmd: "resume", SetReport: "fixed\n",
			WorktreeEdits: []herdertest.FileEdit{{Path: "a/check.txt", Content: "ok\n"}}},
		{Cmd: "verify"},
	}
}

const directRepairImplementScript = `def main():
    return implement("edit a", model="m", paths=["a"], checks=["test -f a/check.txt"], label="p1")
`

// TestCLIImplementMetaVersion4: a script calling implement() writes meta.json
// version 4 and actually executes the one-turn verify repair: the attempt is
// parked after a rejected resume, and the v4 resume re-sends the repair, whose
// worktree edit makes turn-2 verify pass and settles ok (exit 0). Flipping the
// DirectRepair version gate in engineFor to either constant breaks this test.
func TestCLIImplementMetaVersion4(t *testing.T) {
	t.Parallel()

	e := newCLIEnv(t, herdertest.Scenario{Rules: directRepairPhase1Rules()})
	script := e.writeScript("impl.star", directRepairImplementScript)
	_, stderr, _ := e.run("run", script, "--repo", e.repo, "--route", "m=vibe:v1", "--no-retry")
	runID := runIDFrom(t, stderr)
	if got := e.readMeta(t, e.runDir())["version"]; got != float64(4) {
		t.Errorf("implement() meta.json version = %v, want 4", got)
	}
	resumesBefore := e.logCount("resume")
	verifiesBefore := e.logCount("verify")
	e.scenario = herdertest.WriteScenario(t, t.TempDir(), herdertest.Scenario{Rules: directRepairPhase2Rules()})
	if _, stderr, code := e.run("resume", runID); code != 0 {
		t.Fatalf("v4 repair resume exit %d, want 0 (repair settles ok)\n%s", code, stderr)
	}
	if got := e.logCount("resume"); got != resumesBefore+1 {
		t.Errorf("v4 repair resumes = %d, want %d (one repair turn executed)", got, resumesBefore+1)
	}
	if got := e.logCount("verify"); got != verifiesBefore+1 {
		t.Errorf("v4 verifies = %d, want %d (turn-2 verify ran)", got, verifiesBefore+1)
	}
	// The repair settled ok, so result.json is on disk.
	if _, err := os.Stat(filepath.Join(e.runDir(), "result.json")); err != nil {
		t.Errorf("result.json missing after the settled repair: %v", err)
	}
	// A review-only --no-retry script keeps version 1 (no budgets, no modules).
	e2 := newCLIEnv(t, herdertest.Scenario{Rules: []herdertest.Rule{finishedWaitRule()}})
	script2 := e2.writeScript("rev.star", oneAgentScript)
	if _, stderr, code := e2.run("run", script2, "--repo", e2.repo, "--route", "m=vibe:m1", "--no-retry"); code != 0 {
		t.Fatalf("review run exit %d\n%s", code, stderr)
	}
	if got := e2.readMeta(t, e2.runDir())["version"]; got != float64(1) {
		t.Errorf("review-only meta.json version = %v, want 1 (no repair lifecycle)", got)
	}
	// metaVersionFor keeps the pre-v6 tiers without fallbacks, writes 5
	// whenever the retry lifecycle is enabled, writes 6 only when fallbacks
	// are active, writes 7 for a dirty-base run and 8 for a composition.
	if got := metaVersionFor(0, 0, true, false, false, false, false, false); got != 3 {
		t.Errorf("metaVersionFor(modules, no repair, no retry, no fallback) = %d, want 3", got)
	}
	if got := metaVersionFor(100, 1, true, true, false, false, false, false); got != 4 {
		t.Errorf("metaVersionFor(modules + repair, no retry, no fallback) = %d, want 4", got)
	}
	if got := metaVersionFor(0, 0, false, false, true, false, false, false); got != 5 {
		t.Errorf("metaVersionFor(retry enabled, no fallback) = %d, want 5", got)
	}
	if got := metaVersionFor(0, 0, false, false, false, true, false, false); got != 6 {
		t.Errorf("metaVersionFor(fallback active) = %d, want 6", got)
	}
	if got := metaVersionFor(0, 0, false, false, true, true, false, false); got != 6 {
		t.Errorf("metaVersionFor(retry + fallback) = %d, want 6", got)
	}
	if got := metaVersionFor(0, 0, false, true, true, true, true, false); got != 7 {
		t.Errorf("metaVersionFor(dirty base) = %d, want 7", got)
	}
	if got := metaVersionFor(0, 0, true, true, true, true, true, true); got != 8 {
		t.Errorf("metaVersionFor(composed) = %d, want 8", got)
	}
}

// TestCLIResumeLegacyVersionKeepsNoRepair: resuming a stored v3 run never
// upgrades it into the v4 repair lifecycle. The same parked attempt is pinned
// to legacy v3 and resumed against the scenario whose repair resume WOULD make
// the check pass: with DirectRepair off the run executes ZERO repair turns and
// settles terminal verify_failed (exit 3). Flipping the DirectRepair version
// gate in engineFor to either constant breaks this test.
func TestCLIResumeLegacyVersionKeepsNoRepair(t *testing.T) {
	t.Parallel()

	e := newCLIEnv(t, herdertest.Scenario{Rules: directRepairPhase1Rules()})
	script := e.writeScript("impl.star", directRepairImplementScript)
	_, stderr, _ := e.run("run", script, "--repo", e.repo, "--route", "m=vibe:v1", "--no-retry")
	runID := runIDFrom(t, stderr)
	runDir := e.runDir()
	// Pin the stored meta to legacy v3 (no repair lifecycle) and resume.
	m, err := readMeta(runDir)
	if err != nil {
		t.Fatal(err)
	}
	m.Version = 3
	if err := writeMeta(runDir, m); err != nil {
		t.Fatal(err)
	}
	resumesBefore := e.logCount("resume")
	e.scenario = herdertest.WriteScenario(t, t.TempDir(), herdertest.Scenario{Rules: directRepairPhase2Rules()})
	if _, stderr, code := e.run("resume", runID); code != 3 {
		t.Fatalf("legacy v3 resume exit %d, want 3 (terminal verify_failed, no repair)\n%s", code, stderr)
	}
	if got := e.logCount("resume"); got != resumesBefore {
		t.Errorf("legacy v3 repair resumes = %d, want %d (zero new repair turns)", got, resumesBefore)
	}
	if got := e.readMeta(t, runDir)["version"]; got != float64(3) {
		t.Errorf("legacy v3 resume meta version = %v, want 3 (never silently upgraded to 4)", got)
	}
}

// TestCLIResumeCapOverride: --cap on resume overrides the stored cap (1..32),
// persists it, and rejects out-of-range or non-integer values with exit 2.
func TestCLIResumeCapOverride(t *testing.T) {
	t.Parallel()

	e := newCLIEnv(t, herdertest.Scenario{Rules: []herdertest.Rule{finishedWaitRule()}})
	script := e.writeScript("one.star", oneAgentScript)
	if _, stderr, code := e.run("run", script, "--repo", e.repo, "--route", "m=vibe:m1", "--cap", "4"); code != 0 {
		t.Fatalf("run exit %d\n%s", code, stderr)
	}
	runID := e.runs()[0]
	if got := e.readMeta(t, e.runDir())["cap"]; got != float64(4) {
		t.Fatalf("stored cap = %v, want 4", got)
	}
	for _, bad := range []string{"0", "33", "many"} {
		if _, _, code := e.run("resume", runID, "--cap", bad); code != 2 {
			t.Errorf("resume --cap %s exit %d, want 2", bad, code)
		}
	}
	// A valid override persists and becomes the run's cap.
	if _, stderr, code := e.run("resume", runID, "--cap", "12"); code != 0 {
		t.Fatalf("resume --cap 12 exit %d\n%s", code, stderr)
	}
	if got := e.readMeta(t, e.runDir())["cap"]; got != float64(12) {
		t.Errorf("resumed cap = %v, want 12 (persisted)", got)
	}
	// Resume without --cap keeps the stored cap.
	if _, stderr, code := e.run("resume", runID); code != 0 {
		t.Fatalf("resume exit %d\n%s", code, stderr)
	}
	if got := e.readMeta(t, e.runDir())["cap"]; got != float64(12) {
		t.Errorf("resume without --cap changed cap to %v, want 12", got)
	}
	// resume --help advertises the flag.
	stdout, _, code := e.run("resume", "--help")
	if code != 0 || !strings.Contains(stdout, "--cap") {
		t.Errorf("resume --help misses --cap: exit %d\n%s", code, stdout)
	}
}

// TestRollupPhasesInterleaved: phases whose dispatches interleave across the
// run keep every call's counts even when appending a later phase reallocates
// the result slice. The rollup must never hold a pointer into a backing array
// an append has since replaced.
func TestRollupPhasesInterleaved(t *testing.T) {
	t.Parallel()

	// Four phases, dispatched in an interleaved order so a phase is appended,
	// then a new one appended (reallocating the slice), then the first phase is
	// counted again. Two calls per phase so a lost count is visible.
	order := []string{"alpha", "beta", "gamma", "delta"}
	var states []engine.CallState
	at := time.Now()
	for round := 0; round < 2; round++ {
		for _, name := range order {
			status := engine.StatusOK
			if name == "beta" {
				status = engine.StatusVerifyFailed
			}
			at = at.Add(time.Second)
			id := name + string(rune('0'+round))
			states = append(states, engine.CallState{
				Key:        id,
				Path:       "p-" + id,
				Phase:      name,
				Attempt:    1,
				Status:     status,
				Dispatched: at,
				Settled:    at.Add(time.Second),
			})
		}
	}
	got := rollupPhases(states)
	if len(got) != len(order) {
		t.Fatalf("phases = %d, want %d", len(got), len(order))
	}
	for i, name := range order {
		p := got[i]
		if p.Name != name {
			t.Errorf("phase %d = %q, want %q (earliest-dispatch order)", i, p.Name, name)
			continue
		}
		wantDone, wantFailed := 2, 0
		if name == "beta" {
			wantDone, wantFailed = 0, 2
		}
		if p.Seen != 2 || p.Done != wantDone || p.Failed != wantFailed {
			t.Errorf("phase %q = seen %d done %d failed %d, want seen 2 done %d failed %d",
				name, p.Seen, p.Done, p.Failed, wantDone, wantFailed)
		}
		if want := wantFailed == 0; p.Complete != want {
			t.Errorf("phase %q complete = %v, want %v", name, p.Complete, want)
		}
	}
}

// TestMetaPhasesStampedAndCleared: the terminal meta.json carries the
// per-phase rollup in earliest-dispatch order with the (default) fallback,
// counts unresolved as failed, and a resume clears the rollup.
func TestMetaPhasesStampedAndCleared(t *testing.T) {
	t.Parallel()

	states := []engine.CallState{
		{Key: "k2", Path: "p2", Phase: "Review", Attempt: 1, Status: engine.StatusOK,
			Dispatched: time.Now().Add(time.Minute), Settled: time.Now().Add(2 * time.Minute)},
		{Key: "k1", Path: "p1", Phase: "", Attempt: 1, Status: engine.StatusOK,
			Dispatched: time.Now(), Settled: time.Now().Add(time.Minute)},
		{Key: "k3", Path: "p3", Phase: "Review", Attempt: 1, Status: engine.StatusVerifyFailed,
			Dispatched: time.Now().Add(2 * time.Minute), Settled: time.Now().Add(3 * time.Minute)},
		{Key: "k4", Path: "p4", Phase: "Fix", Attempt: 1, Status: engine.StatusUnresolved,
			Dispatched: time.Now().Add(3 * time.Minute), Settled: time.Now().Add(3 * time.Minute)},
	}
	got := rollupPhases(states)
	if len(got) != 3 {
		t.Fatalf("phases = %+v, want 3 (default, Review, Fix)", got)
	}
	if got[0].Name != "(default)" || got[0].Done != 1 || got[0].Seen != 1 || got[0].Failed != 0 || !got[0].Complete {
		t.Errorf("phase 0 = %+v, want the (default) phase complete with the earliest dispatch", got[0])
	}
	if got[1].Name != "Review" || got[1].Done != 1 || got[1].Seen != 2 || got[1].Failed != 1 || got[1].Complete {
		t.Errorf("phase 1 = %+v, want Review 1 done, 2 seen, 1 failed, incomplete", got[1])
	}
	// unresolved counts in Failed, so the Fix phase is incomplete.
	if got[2].Name != "Fix" || got[2].Failed != 1 || got[2].Complete {
		t.Errorf("phase 2 = %+v, want the unresolved call counted in Failed", got[2])
	}
	// rollupCalls agrees with meta.Phases: unresolved counts as failed there too.
	if _, _, failed := rollupCalls(states); failed != 2 {
		t.Errorf("rollupCalls failed = %d, want 2 (verify_failed + unresolved)", failed)
	}

	// End to end: the finished run's meta.json carries phases; resume clears them.
	fifo := herdertest.Mkfifo(t, t.TempDir(), "gate")
	e := newCLIEnv(t, herdertest.Scenario{Rules: []herdertest.Rule{
		{Cmd: "wait", SetState: "finished", SetReport: stubReport, Limit: 1},
		{Cmd: "wait", Fifo: fifo},
	}})
	script := e.writeScript("one.star", `def main():
    phase("Review")
    return agent("review", model="m")
`)
	if _, stderr, code := e.run("run", script, "--repo", e.repo, "--route", "m=vibe:m1"); code != 0 {
		t.Fatalf("run exit %d\n%s", code, stderr)
	}
	runID := e.runs()[0]
	runDir := e.runDir()
	raw := e.readMeta(t, runDir)["phases"]
	phases, ok := raw.([]any)
	if !ok || len(phases) != 1 {
		t.Fatalf("meta phases = %v, want one phase", raw)
	}
	p0, _ := phases[0].(map[string]any)
	if p0["name"] != "Review" || p0["done"] != float64(1) || p0["seen"] != float64(1) ||
		p0["failed"] != float64(0) || p0["complete"] != true {
		t.Errorf("meta phase = %v, want Review done=1 seen=1 failed=0 complete=true", p0)
	}
	// A resume clears the rollup while it marks the run running.
	c := e.startChild("resume", runID, "--route", "m=vibe:m2")
	e.waitLogAtLeast("wait", 2)
	if v, ok := e.readMeta(t, runDir)["phases"]; ok {
		t.Errorf("mid-resume meta still carries phases=%v", v)
	}
	c.kill(t)
}

// TestSchedulingConfigNeverBumpsMetaVersion: a --no-retry run whose
// routes.toml carries [gateway] and [limits.<model>] tables keeps metaVersion
// 1, keeps its routes snapshot byte-identical to a run without them, and its
// per-model slot pool files live outside the run directory.
func TestSchedulingConfigNeverBumpsMetaVersion(t *testing.T) {
	t.Parallel()

	run := func(t *testing.T, routesTOML string) (map[string]any, string) {
		t.Helper()
		e := newCLIEnv(t, herdertest.Scenario{Rules: []herdertest.Rule{finishedWaitRule()}})
		dir := filepath.Join(e.home, ".config", "drover")
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, "routes.toml"), []byte(routesTOML), 0o644); err != nil {
			t.Fatal(err)
		}
		script := e.writeScript("one.star", oneAgentScript)
		stdout, stderr, code := e.run("run", script, "--repo", e.repo, "--route", "m=vibe:m1", "--no-retry")
		if code != 0 {
			t.Fatalf("run exit %d\n%s", code, stderr)
		}
		return e.readMeta(t, e.runDir()), stdout
	}
	base := "[models.\"m1\"]\nexecutor = \"vibe\"\nmodel = \"m1\"\n"
	withScheduling := base + `
[gateway]
base_url = "http://127.0.0.1:1"
cache_ttl = "1h"

[limits."m1"]
max_concurrent = 2
rpm_limit = 60
`
	plainMeta, plainOut := run(t, base)
	schedMeta, schedOut := run(t, withScheduling)
	if got := schedMeta["version"]; got != float64(1) {
		t.Errorf("scheduling config bumped metaVersion to %v, want 1", got)
	}
	plainRoutes, _ := json.Marshal(plainMeta["routes"])
	schedRoutes, _ := json.Marshal(schedMeta["routes"])
	if string(plainRoutes) != string(schedRoutes) {
		t.Errorf("meta.json routes snapshot changed by [limits]/[gateway]:\n plain %s\n  sched %s", plainRoutes, schedRoutes)
	}
	if plainOut != schedOut {
		t.Errorf("result output changed by scheduling config: %q vs %q", plainOut, schedOut)
	}
	if _, leaked := schedMeta["limits"]; leaked {
		t.Error("meta.json carries a limits key; scheduling must stay out of the run record")
	}
}

// TestWaitReasonProjection: a queued progress event carrying a per-model wait
// reason projects onto callView.WaitReason, the snapshot JSON adds the
// additive wait_reason key only when set, and the text view glosses it while
// an empty reason keeps the legacy line byte-identical.
func TestWaitReasonProjection(t *testing.T) {
	t.Parallel()

	now := time.Date(2026, 1, 1, 0, 2, 0, 0, time.UTC)
	build := func(reason string) *snapshot {
		t.Helper()
		runDir := t.TempDir()
		rulesMeta(t, runDir, "run-1", "running", now.Add(-1*time.Minute), "")
		q := `{"type":"queued","time":"2026-01-01T00:01:00Z","key":"k1","path":"main/a0","label":"a1","phase":"p","route":{"executor":"vibe","model":"alpha-model","effort":"","profile":""}`
		if reason != "" {
			q += `,"reason":"` + reason + `"`
		}
		rulesProgress(t, runDir, rulesStart(now.Add(-time.Minute)), q+"}")
		return rulesBuild(t, runDir, "run-1", now, true)
	}
	legacy := build("")
	cooled := build("cooldown")

	if got := legacy.Calls[0].WaitReason; got != "" {
		t.Errorf("legacy queued WaitReason = %q, want empty", got)
	}
	if got := cooled.Calls[0].WaitReason; got != "cooldown" {
		t.Fatalf("cooldown queued WaitReason = %q, want cooldown", got)
	}
	// Additive omitempty: the idle snapshot JSON carries no wait_reason key.
	if strings.Contains(rulesCallsJSON(t, legacy), "wait_reason") {
		t.Errorf("legacy call JSON carries wait_reason: %s", rulesCallsJSON(t, legacy))
	}
	if !strings.Contains(rulesCallsJSON(t, cooled), `"wait_reason":"cooldown"`) {
		t.Errorf("cooled call JSON missing wait_reason: %s", rulesCallsJSON(t, cooled))
	}
	// Text views: the empty reason keeps the legacy line, and the reason
	// glosses the queued row.
	legacyText := renderText(legacy, renderOpts{}, now)
	if !strings.Contains(legacyText, "waiting for a slot\n") {
		t.Errorf("legacy queued line changed:\n%s", legacyText)
	}
	if strings.Contains(legacyText, "model 429 cooldown") {
		t.Errorf("legacy text gained a reason gloss:\n%s", legacyText)
	}
	cooledText := renderText(cooled, renderOpts{}, now)
	if !strings.Contains(cooledText, "model 429 cooldown") {
		t.Errorf("cooled text missing the cooldown gloss:\n%s", cooledText)
	}
	compact := renderText(cooled, renderOpts{Compact: true}, now)
	if !strings.Contains(compact, "model 429 cooldown") {
		t.Errorf("compact text missing the cooldown gloss:\n%s", compact)
	}
}
