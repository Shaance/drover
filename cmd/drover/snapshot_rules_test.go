package main

// snapshot_rules_test.go is the carry-back test file from the rebuild-to-learn
// pass 2 race. Every test encodes a RULES.md rule that the frozen original
// (c54fcec) violates: each test FAILS on frozen and PASSES on the fixed
// working copy. The file deliberately uses only symbols that exist in both
// versions so the failures are behavioral, not compile errors. Helpers for
// the new internals (scanEventTail) live in snapshot_tail_test.go.
//
// Fault tags refer to RULES.md / REPORT.md: F1 phase wall_s, F2 finished
// elapsed freeze, F3 deterministic calls[], F4 rerouted queued dedup,
// F5a >16KiB events tail, F5c non-negative durations, F6a-F6e decision
// table, D13 verify_failed transition, D15 overflow schema_null.

import (
	"bytes"
	"encoding/json"
	"fmt"
	"math/rand"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/Shaance/drover/internal/engine"
)

// ---------- helpers ----------

func rulesWrite(t *testing.T, path, content string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
}

func rulesDispatch(key, path string, attempt int, at time.Time, phase string) string {
	return fmt.Sprintf(`{"type":"dispatch","time":%q,"key":%q,"path":%q,"attempt":%d,"route":{"executor":"vibe","model":"m1","effort":"","profile":""},"phase":%q}`,
		at.UTC().Format(time.RFC3339Nano), key, path, attempt, phase)
}

func rulesSettle(key, path string, attempt int, at time.Time, status, runRef string) string {
	return fmt.Sprintf(`{"type":"settle","time":%q,"key":%q,"path":%q,"attempt":%d,"status":%q,"run_ref":%q,"value":null,"report":"","error":""}`,
		at.UTC().Format(time.RFC3339Nano), key, path, attempt, status, runRef)
}

func rulesJournal(t *testing.T, runDir string, lines ...string) {
	t.Helper()
	rulesWrite(t, filepath.Join(runDir, "journal.jsonl"), strings.Join(lines, "\n")+"\n")
}

func rulesProgress(t *testing.T, runDir string, lines ...string) {
	t.Helper()
	rulesWrite(t, filepath.Join(runDir, "progress.jsonl"), strings.Join(lines, "\n")+"\n")
}

func rulesMeta(t *testing.T, runDir, runID, status string, started time.Time, herderDir string) {
	t.Helper()
	m := fmt.Sprintf(`{"version":1,"run_id":%q,"script_name":"wf.star","herder_state_dir":%q,"max_calls":200,"cap":4,"deadline":"30m0s","started":%q,"status":%q}`,
		runID, herderDir, started.UTC().Format(time.RFC3339Nano), status)
	rulesWrite(t, filepath.Join(runDir, "meta.json"), m)
}

func rulesQueued(at time.Time, key, path string) string {
	return fmt.Sprintf(`{"type":"queued","time":%q,"key":%q,"path":%q,"attempt":1}`,
		at.UTC().Format(time.RFC3339Nano), key, path)
}

func rulesLaunched(at time.Time, key string, attempt int, runRef string) string {
	return fmt.Sprintf(`{"type":"launched","time":%q,"key":%q,"attempt":%d,"run_ref":%q}`,
		at.UTC().Format(time.RFC3339Nano), key, attempt, runRef)
}

func rulesStart(at time.Time) string {
	return fmt.Sprintf(`{"type":"start","time":%q}`, at.UTC().Format(time.RFC3339Nano))
}

func rulesBuild(t *testing.T, runDir, runID string, now time.Time, inProcess bool) *snapshot {
	t.Helper()
	s, err := buildSnapshot(runDir, runID, now, inProcess)
	if err != nil {
		t.Fatalf("buildSnapshot: %v", err)
	}
	return s
}

func rulesCallsJSON(t *testing.T, s *snapshot) string {
	t.Helper()
	b, err := json.Marshal(s.Calls)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

// ---------- F1: phase wall_s never uses a prior attempt's settle ----------

func TestRulesF1PhaseWallSkipsPriorAttemptSettle(t *testing.T) {
	t.Parallel()

	now := time.Date(2026, 3, 1, 12, 0, 0, 0, time.UTC)
	runDir := t.TempDir()
	t1 := now.Add(-10 * time.Minute)
	s1 := t1.Add(30 * time.Second)
	t2 := s1.Add(5 * time.Minute) // retry dispatched after the prior settle
	rulesMeta(t, runDir, "r1", "running", t1.Add(-time.Minute), "")
	rulesJournal(t, runDir,
		rulesDispatch("k0", "main/a0", 1, t1, "review"),
		rulesSettle("k0", "main/a0", 1, s1, "failed", "hr-old"),
		rulesDispatch("k0", "main/a0", 2, t2, "review"),
	)
	s := rulesBuild(t, runDir, "r1", now, true)
	if len(s.Phases) != 1 {
		t.Fatalf("phases = %d, want 1", len(s.Phases))
	}
	// The headline attempt is open, so the phase has no own settle: wall_s
	// is unset (0), never negative and never the prior attempt's settle.
	if s.Phases[0].WallS != 0 {
		t.Errorf("wall_s = %v, want 0 (open retry has no own settle)", s.Phases[0].WallS)
	}
	if s.Phases[0].WallS < 0 {
		t.Errorf("wall_s = %v, negative", s.Phases[0].WallS)
	}
}

// ---------- F2: finished runs freeze elapsed_s ----------

func TestRulesF2FinishedRunElapsedFreezes(t *testing.T) {
	t.Parallel()

	now := time.Date(2026, 3, 1, 12, 0, 0, 0, time.UTC)
	runDir := t.TempDir()
	started := now.Add(-2 * time.Hour)
	disp := started.Add(time.Minute)
	set := disp.Add(5 * time.Minute)
	rulesMeta(t, runDir, "r1", "ok", started, "")
	rulesJournal(t, runDir,
		rulesDispatch("k0", "main/a0", 1, disp, "review"),
		rulesSettle("k0", "main/a0", 1, set, "ok", "hr0"),
	)
	s := rulesBuild(t, runDir, "r1", now, false)
	want := round1(set.Sub(started).Seconds())
	if s.ElapsedS != want {
		t.Errorf("elapsed_s = %v, want frozen at last settle %v", s.ElapsedS, want)
	}
	s.refresh(now.Add(time.Hour))
	if s.ElapsedS != want {
		t.Errorf("elapsed_s after refresh = %v, want still frozen at %v", s.ElapsedS, want)
	}
}

// ---------- F3: calls[] order is deterministic ----------

func TestRulesF3QueuedCallsDeterministicOrder(t *testing.T) {
	t.Parallel()

	now := time.Date(2026, 3, 1, 12, 0, 0, 0, time.UTC)
	runDir := t.TempDir()
	rulesMeta(t, runDir, "r1", "running", now.Add(-time.Hour), "")
	lines := []string{rulesStart(now.Add(-30 * time.Minute))}
	for i := 0; i < 8; i++ {
		lines = append(lines, rulesQueued(now.Add(-time.Minute), fmt.Sprintf("qk%d", i), fmt.Sprintf("main/q%d", i)))
	}
	rulesProgress(t, runDir, lines...)
	var first string
	for i := 0; i < 10; i++ {
		s := rulesBuild(t, runDir, "r1", now, true)
		got := rulesCallsJSON(t, s)
		if i == 0 {
			first = got
			// Sorted key order qk0..qk7.
			for j := 0; j < 8; j++ {
				if !strings.Contains(got, fmt.Sprintf(`"key":"qk%d"`, j)) {
					t.Fatalf("calls missing qk%d: %s", j, got)
				}
			}
			prev := -1
			for j := 0; j < 8; j++ {
				idx := strings.Index(got, fmt.Sprintf(`"key":"qk%d"`, j))
				if idx < prev {
					t.Fatalf("calls not in sorted key order: %s", got)
				}
				prev = idx
			}
			continue
		}
		if got != first {
			t.Fatalf("calls[] order changed between identical builds:\nfirst: %s\nnow:   %s", first, got)
		}
	}
}

// ---------- F4: rerouted queued path is deduplicated by path ----------

func TestRulesF4ReroutedQueuedPathDedup(t *testing.T) {
	t.Parallel()

	now := time.Date(2026, 3, 1, 12, 0, 0, 0, time.UTC)
	runDir := t.TempDir()
	t0 := now.Add(-10 * time.Minute)
	rulesMeta(t, runDir, "r1", "running", t0.Add(-time.Minute), "")
	rulesJournal(t, runDir,
		rulesDispatch("kOld", "main/a0", 1, t0, "review"),
		rulesSettle("kOld", "main/a0", 1, t0.Add(time.Minute), "failed", "hr-old"),
	)
	rulesProgress(t, runDir,
		rulesStart(now.Add(-5*time.Minute)),
		rulesQueued(now.Add(-time.Minute), "kNew", "main/a0"),
	)
	s := rulesBuild(t, runDir, "r1", now, true)
	n := 0
	for _, c := range s.Calls {
		if c.Path == "main/a0" && !c.Superseded {
			n++
		}
	}
	if n != 1 {
		t.Errorf("non-superseded calls for main/a0 = %d, want 1 (journal wins over the queued telemetry)", n)
	}
	if s.Counts.Queued != 0 || s.Counts.Failed != 1 {
		t.Errorf("counts = %+v, want failed 1 queued 0", s.Counts)
	}
}

// ---------- F5a: the tail scan reads lines larger than 16 KiB ----------

func TestRulesF5aTailReadsBigLastLine(t *testing.T) {
	t.Parallel()

	now := time.Date(2026, 3, 1, 12, 0, 0, 0, time.UTC)
	runDir := t.TempDir()
	herderDir := t.TempDir()
	t0 := now.Add(-10 * time.Minute)
	rulesMeta(t, runDir, "r1", "running", t0.Add(-time.Minute), herderDir)
	rulesJournal(t, runDir, rulesDispatch("k0", "main/a0", 1, t0, "review"))
	rulesProgress(t, runDir,
		rulesStart(t0.Add(-time.Minute)),
		rulesLaunched(t0.Add(time.Second), "k0", 1, "hr1"),
	)
	big := fmt.Sprintf(`{"type":"tool_call","title":"apply_patch","output":"%s"}`, strings.Repeat("A", 20*1024))
	events := fmt.Sprintf("{\"type\":\"tool_call\",\"title\":\"bash\"}\n%s\n", big)
	ep := filepath.Join(herderDir, "runs", "hr1", "events.jsonl")
	rulesWrite(t, ep, events)
	mt := now.Add(-45 * time.Second)
	if err := os.Chtimes(ep, mt, mt); err != nil {
		t.Fatal(err)
	}
	s := rulesBuild(t, runDir, "r1", now, true)
	if len(s.Calls) != 1 {
		t.Fatalf("calls = %d, want 1", len(s.Calls))
	}
	c := s.Calls[0]
	if c.LastActivity != "apply_patch" {
		t.Errorf("last_activity = %q, want %q (the 20 KiB last line must be read whole)", c.LastActivity, "apply_patch")
	}
	if c.QuietS == nil {
		t.Errorf("quiet_s unset, want now - mtime")
	} else if *c.QuietS < 44 || *c.QuietS > 46 {
		t.Errorf("quiet_s = %v, want ~45", *c.QuietS)
	}
}

// ---------- F5c: durations are never negative ----------

func TestRulesF5cDurationsNeverNegative(t *testing.T) {
	t.Parallel()

	now := time.Date(2026, 3, 1, 12, 0, 0, 0, time.UTC)
	runDir := t.TempDir()
	herderDir := t.TempDir()
	// Clock skew: started and dispatch in the future, events mtime future.
	rulesMeta(t, runDir, "r1", "running", now.Add(time.Hour), herderDir)
	rulesJournal(t, runDir, rulesDispatch("k0", "main/a0", 1, now.Add(30*time.Minute), "review"))
	rulesProgress(t, runDir,
		rulesStart(now.Add(-time.Minute)),
		rulesLaunched(now.Add(-time.Minute), "k0", 1, "hr1"),
	)
	ep := filepath.Join(herderDir, "runs", "hr1", "events.jsonl")
	rulesWrite(t, ep, "{\"title\":\"bash\"}\n")
	mt := now.Add(10 * time.Minute)
	if err := os.Chtimes(ep, mt, mt); err != nil {
		t.Fatal(err)
	}
	s := rulesBuild(t, runDir, "r1", now, true)
	if s.ElapsedS < 0 {
		t.Errorf("elapsed_s = %v, negative", s.ElapsedS)
	}
	for _, c := range s.Calls {
		if c.ElapsedS < 0 {
			t.Errorf("call %s elapsed_s = %v, negative", c.Path, c.ElapsedS)
		}
		if c.QuietS != nil && *c.QuietS < 0 {
			t.Errorf("call %s quiet_s = %v, negative", c.Path, *c.QuietS)
		}
	}
	for _, p := range s.Phases {
		if p.WallS < 0 {
			t.Errorf("phase %s wall_s = %v, negative", p.Name, p.WallS)
		}
	}
}

func TestRulesRound1ClampsAndRounds(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct{ in, want float64 }{
		{-5, 0}, {-0.04, 0}, {0, 0}, {0.04, 0}, {0.05, 0.1}, {0.15, 0.2},
		{2.25, 2.3}, {1.26, 1.3}, {45.04, 45},
	} {
		if got := round1(tc.in); got != tc.want {
			t.Errorf("round1(%v) = %v, want %v", tc.in, got, tc.want)
		}
	}
}

// ---------- F6: decision table ----------

func TestRulesF6aLiveZeroOpenWaits(t *testing.T) {
	t.Parallel()

	s := &snapshot{RunID: "r1", Status: "running", Alive: true, hasMeta: true, Counts: countsView{OK: 1}}
	got := s.recommend()
	if got != "wait (run is live; no calls open yet)" {
		t.Errorf("recommend = %q, want the live-idle wait action", got)
	}
}

func TestRulesF6bDebrisWithoutMetaNeverRecommendsResume(t *testing.T) {
	t.Parallel()

	s := &snapshot{RunID: "r1", Status: "unknown", Counts: countsView{Running: 1}}
	got := s.recommend()
	if !strings.Contains(got, "inspect crash debris") {
		t.Errorf("recommend = %q, want the crash-debris inspection action", got)
	}
	if strings.Contains(got, "run: drover resume") {
		t.Errorf("recommend = %q recommends resume, impossible without meta.json", got)
	}
	foot := footerLines(s, renderOpts{})
	if len(foot) != 1 || !strings.Contains(foot[0], "no meta.json") {
		t.Errorf("footer = %v, want the debris hint", foot)
	}
}

// TestRulesF6fFooterMatchesRecommendOnCheckError pins the F6 invariant on
// the error action: footerLines (human text) and recommend (--json) render
// the same guidance from the one shared classification.
func TestRulesF6fFooterMatchesRecommendOnCheckError(t *testing.T) {
	t.Parallel()

	for _, counts := range []countsView{{Running: 1}, {}} {
		s := &snapshot{RunID: "r1", Status: "error", hasMeta: true, Counts: counts}
		if got := s.action(); got != actCheckError {
			t.Fatalf("action = %v, want actCheckError (counts %+v)", got, counts)
		}
		rec := s.recommend()
		if !strings.Contains(rec, "check the run error") || !strings.Contains(rec, "drover resume r1") {
			t.Errorf("recommend = %q, want the error/resume guidance (counts %+v)", rec, counts)
		}
		foot := footerLines(s, renderOpts{})
		if len(foot) != 1 || !strings.Contains(foot[0], "check the run error") || !strings.Contains(foot[0], "drover resume r1 retries open calls") {
			t.Errorf("footer = %v, want the same error/resume guidance as recommend (counts %+v)", foot, counts)
		}
	}
}

func TestRulesF6cMixedVerifyFailedAndFailed(t *testing.T) {
	t.Parallel()

	s := &snapshot{RunID: "r1", Status: "ok", hasMeta: true,
		Counts: countsView{VerifyFailed: 1, Failed: 1}}
	got := s.recommend()
	if !strings.Contains(got, "inspect failed verification worktree(s)") {
		t.Errorf("recommend = %q, want the terminal verification guidance", got)
	}
	if !strings.Contains(got, "drover resume r1") {
		t.Errorf("recommend = %q, want the resume hint for the retriable failed call", got)
	}
}

func TestRulesF6dInterruptedBeatsFailed(t *testing.T) {
	t.Parallel()

	s := &snapshot{RunID: "r1", Status: "interrupted", hasMeta: true,
		Counts: countsView{Failed: 1, Running: 1}}
	got := s.recommend()
	if !strings.Contains(got, "interrupted") {
		t.Errorf("recommend = %q, want the interrupted action to win over failed", got)
	}
	if !strings.Contains(got, "1 call(s) open") || !strings.Contains(got, "1 failed") {
		t.Errorf("recommend = %q, want both the open and failed counts", got)
	}
}

func TestRulesF6eRefreshFlipsStalledBothWays(t *testing.T) {
	t.Parallel()

	now := time.Date(2026, 3, 1, 12, 0, 0, 0, time.UTC)
	s := &snapshot{RunID: "r1", Status: "running", Alive: true, hasMeta: true}
	s.stallFrom = now.Add(-19 * time.Minute)
	s.refresh(now)
	if s.Stalled {
		t.Fatalf("stalled at 19m, want false (threshold is 20m)")
	}
	s.refresh(now.Add(2 * time.Minute))
	if !s.Stalled {
		t.Errorf("stalled after crossing 20m, want true (refresh must flip it)")
	}
	if s.StallAgeS < 20*60 || s.StallAgeS > 22*60 {
		t.Errorf("stall_age_s = %v, want ~21m", s.StallAgeS)
	}
	s.refresh(now)
	if s.Stalled {
		t.Errorf("stalled after refreshing backwards, want false")
	}
}

func TestRulesRecommendTable(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		name string
		snap *snapshot
		want []string // substrings recommend() must contain
		not  []string // substrings it must not contain
	}{
		{"unresolved", &snapshot{RunID: "r1", Status: "running", hasMeta: true,
			Counts: countsView{Unresolved: 1}, Calls: []*callView{{Path: "p", State: stUnresolved, HerderRunID: "hr1"}}},
			[]string{"herder status hr1", "not auto-retried"}, []string{"drover resume"}},
		{"orphaned", &snapshot{RunID: "r1", Status: "running", hasMeta: true,
			Counts: countsView{Running: 1}}, []string{"drover resume r1", "drover exited"}, nil},
		{"verify only finished", &snapshot{RunID: "r1", Status: "ok", hasMeta: true,
			Counts: countsView{VerifyFailed: 1}}, []string{"inspect failed verification worktree(s)"}, []string{"drover resume"}},
		{"failed finished", &snapshot{RunID: "r1", Status: "ok", hasMeta: true,
			Counts: countsView{Failed: 2}}, []string{"drover resume r1", "2 call(s) failed"}, nil},
		{"wait running", &snapshot{RunID: "r1", Status: "running", Alive: true, hasMeta: true,
			Counts: countsView{Running: 1, Queued: 2}}, []string{"wait (1 calls running, 2 queued)"}, nil},
		{"completed ok", &snapshot{RunID: "r1", Status: "ok", hasMeta: true,
			Counts: countsView{OK: 1}}, []string{"none (completed ok)"}, nil},
		{"error", &snapshot{RunID: "r1", Status: "error", hasMeta: true},
			[]string{"check the run error", "drover resume r1"}, nil},
		{"unknown idle", &snapshot{RunID: "r1", Status: "unknown"}, []string{"none"}, nil},
		{"live zero open (F6a)", &snapshot{RunID: "r1", Status: "running", Alive: true, hasMeta: true,
			Counts: countsView{OK: 1}}, []string{"wait (run is live; no calls open yet)"}, []string{"none"}},
		{"debris no meta (F6b)", &snapshot{RunID: "r1", Status: "unknown",
			Counts: countsView{Running: 1}}, []string{"inspect crash debris"}, []string{"run: drover resume"}},
		{"mixed verify+failed (F6c)", &snapshot{RunID: "r1", Status: "ok", hasMeta: true,
			Counts: countsView{VerifyFailed: 1, Failed: 1}},
			[]string{"inspect failed verification worktree(s)", "drover resume r1"}, nil},
		{"interrupted+failed (F6d)", &snapshot{RunID: "r1", Status: "interrupted", hasMeta: true,
			Counts: countsView{Failed: 1, Running: 1}},
			[]string{"interrupted", "1 call(s) open", "1 failed"}, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := tc.snap.recommend()
			for _, w := range tc.want {
				if !strings.Contains(got, w) {
					t.Errorf("recommend = %q, want substring %q", got, w)
				}
			}
			for _, w := range tc.not {
				if strings.Contains(got, w) {
					t.Errorf("recommend = %q, must not contain %q", got, w)
				}
			}
		})
	}
}

// ---------- D13: verify_failed gets a plain-mode transition line ----------

func TestRulesD13VerifyFailedTransition(t *testing.T) {
	t.Parallel()

	now := time.Date(2026, 3, 1, 12, 0, 0, 0, time.UTC)
	var buf bytes.Buffer
	v := &liveView{w: &buf, seen: map[string]callState{}}
	c := &callView{Path: "main/a0", Key: "k0", Attempt: 1, State: stVerifyFailed,
		HerderRunID: "hr1", ElapsedS: 5}
	v.emitTransitionsLocked(&snapshot{Calls: []*callView{c}}, now)
	out := buf.String()
	if !strings.Contains(out, "verify failed") {
		t.Errorf("transitions = %q, want a verify_failed line", out)
	}
	if !strings.Contains(out, "herder run hr1") {
		t.Errorf("transitions = %q, want the herder run ref", out)
	}
}

// ---------- D15: overflow summary counts schema_null honestly ----------

func TestRulesD15OverflowCountsSchemaNullSeparately(t *testing.T) {
	t.Parallel()

	rows := []*callView{
		{Path: "main/a", State: stOK, ElapsedS: 3, Label: "la"},
		{Path: "main/b", State: stSchemaNull, ElapsedS: 5, Label: "lb"},
		{Path: "main/c", State: stQueued},
	}
	got := summarizeOverflow(rows)
	if !strings.Contains(got, "1 ok") {
		t.Errorf("overflow = %q, want the ok count", got)
	}
	if !strings.Contains(got, "1 null after retry") {
		t.Errorf("overflow = %q, want schema_null counted as null after retry", got)
	}
	if strings.Contains(got, "2 ok") {
		t.Errorf("overflow = %q reports schema_null as ok", got)
	}
	if !strings.Contains(got, "1 queued") {
		t.Errorf("overflow = %q, want the queued count", got)
	}
}

// ---------- seeded property tests ----------

// rulesRandomCase writes one random run directory mixing valid and
// fault-injected shapes: retries with prior settles, reroutes (second key or
// queued event on a journaled path), queued telemetry, clock skew, finished
// and live statuses.
func rulesRandomCase(t *testing.T, rng *rand.Rand, dir string, now time.Time) {
	t.Helper()
	runDir := filepath.Join(dir, "run")
	herderDir := filepath.Join(dir, "herder")
	if err := os.MkdirAll(runDir, 0o755); err != nil {
		t.Fatal(err)
	}
	statuses := []string{"running", "ok", "error", "interrupted"}
	status := statuses[rng.Intn(len(statuses))]
	started := now.Add(-time.Duration(rng.Intn(7200)) * time.Second)
	if rng.Float64() < 0.15 {
		started = now.Add(time.Duration(rng.Intn(3600)) * time.Second) // clock skew
	}
	rulesMeta(t, runDir, "r1", status, started, herderDir)

	var jl []string
	nKeys := rng.Intn(4)
	paths := map[string]bool{}
	for k := 0; k < nKeys; k++ {
		key := fmt.Sprintf("k%d", k)
		path := fmt.Sprintf("main/a%d", k)
		if k > 0 && rng.Float64() < 0.3 {
			path = fmt.Sprintf("main/a%d", rng.Intn(k)) // reroute: same path, new key
		}
		paths[path] = true
		t0 := now.Add(-time.Duration(rng.Intn(3600)+60) * time.Second)
		nAtt := 1 + rng.Intn(2)
		for a := 1; a <= nAtt; a++ {
			jl = append(jl, rulesDispatch(key, path, a, t0, "review"))
			if a < nAtt || rng.Float64() < 0.6 {
				set := t0.Add(time.Duration(rng.Intn(600)+5) * time.Second)
				if rng.Float64() < 0.1 {
					set = t0.Add(-time.Duration(rng.Intn(120)) * time.Second) // skew
				}
				st := []string{"ok", "schema_null", "failed", "verify_failed", "unresolved"}[rng.Intn(5)]
				jl = append(jl, rulesSettle(key, path, a, set, st, fmt.Sprintf("hr-%s-%d", key, a)))
				t0 = set.Add(time.Duration(rng.Intn(300)+1) * time.Second)
			}
		}
	}
	if len(jl) > 0 {
		rulesJournal(t, runDir, jl...)
	}
	var pl []string
	if rng.Float64() < 0.7 {
		pl = append(pl, rulesStart(now.Add(-time.Duration(rng.Intn(3600)+60)*time.Second)))
	}
	for q := 0; q < rng.Intn(6); q++ {
		path := fmt.Sprintf("main/q%d", q)
		if rng.Float64() < 0.3 && len(paths) > 0 {
			for p := range paths {
				path = p // queued event on a journaled path (reroute)
				break
			}
		}
		pl = append(pl, rulesQueued(now.Add(-time.Duration(rng.Intn(600)+1)*time.Second), fmt.Sprintf("qk%d", q), path))
	}
	if len(pl) > 0 {
		rulesProgress(t, runDir, pl...)
	}
}

func TestRulesPropertyNonNegativeDurations(t *testing.T) {
	t.Parallel()

	const seed = 20260214
	t.Logf("seed=%d", seed)
	rng := rand.New(rand.NewSource(seed))
	now := time.Date(2026, 3, 1, 12, 0, 0, 0, time.UTC)
	for i := 0; i < 200; i++ {
		dir := t.TempDir()
		rulesRandomCase(t, rng, dir, now)
		s := rulesBuild(t, filepath.Join(dir, "run"), "r1", now, rng.Float64() < 0.5)
		check := func(tag string, s *snapshot) {
			if s.ElapsedS < 0 || s.StallAgeS < 0 {
				t.Fatalf("case %d %s: negative run duration elapsed=%v stall=%v", i, tag, s.ElapsedS, s.StallAgeS)
			}
			for _, c := range s.Calls {
				if c.ElapsedS < 0 {
					t.Fatalf("case %d %s: call %s elapsed_s=%v", i, tag, c.Path, c.ElapsedS)
				}
				if c.QuietS != nil && *c.QuietS < 0 {
					t.Fatalf("case %d %s: call %s quiet_s=%v", i, tag, c.Path, *c.QuietS)
				}
			}
			for _, p := range s.Phases {
				if p.WallS < 0 {
					t.Fatalf("case %d %s: phase %s wall_s=%v", i, tag, p.Name, p.WallS)
				}
			}
		}
		check("build", s)
		s.refresh(now.Add(time.Duration(rng.Intn(7200)) * time.Second))
		check("refresh", s)
	}
}

func TestRulesPropertyDeterministicCalls(t *testing.T) {
	t.Parallel()

	const seed = 20260215
	t.Logf("seed=%d", seed)
	rng := rand.New(rand.NewSource(seed))
	now := time.Date(2026, 3, 1, 12, 0, 0, 0, time.UTC)
	for i := 0; i < 100; i++ {
		dir := t.TempDir()
		rulesRandomCase(t, rng, dir, now)
		runDir := filepath.Join(dir, "run")
		first := rulesCallsJSON(t, rulesBuild(t, runDir, "r1", now, true))
		for j := 0; j < 2; j++ {
			got := rulesCallsJSON(t, rulesBuild(t, runDir, "r1", now, true))
			if got != first {
				t.Fatalf("case %d: calls[] order changed between identical builds", i)
			}
		}
	}
}

func TestRulesPropertyOneHeadlinePerPath(t *testing.T) {
	t.Parallel()

	const seed = 20260216
	t.Logf("seed=%d", seed)
	rng := rand.New(rand.NewSource(seed))
	now := time.Date(2026, 3, 1, 12, 0, 0, 0, time.UTC)
	for i := 0; i < 100; i++ {
		dir := t.TempDir()
		rulesRandomCase(t, rng, dir, now)
		s := rulesBuild(t, filepath.Join(dir, "run"), "r1", now, true)
		seen := map[string]int{}
		for _, c := range s.Calls {
			if !c.Superseded {
				seen[c.Path]++
			}
		}
		for p, n := range seen {
			if n > 1 {
				t.Fatalf("case %d: path %s has %d non-superseded calls", i, p, n)
			}
		}
	}
}

func TestRulesPropertyFinishedElapsedFrozen(t *testing.T) {
	t.Parallel()

	const seed = 20260217
	t.Logf("seed=%d", seed)
	rng := rand.New(rand.NewSource(seed))
	now := time.Date(2026, 3, 1, 12, 0, 0, 0, time.UTC)
	checked := 0
	for i := 0; i < 100; i++ {
		dir := t.TempDir()
		rulesRandomCase(t, rng, dir, now)
		runDir := filepath.Join(dir, "run")
		s := rulesBuild(t, runDir, "r1", now, false)
		if !s.hasMeta || (s.Status != "ok" && s.Status != "error" && s.Status != "interrupted") {
			continue
		}
		checked++
		before := s.ElapsedS
		s.refresh(now.Add(time.Hour))
		if s.ElapsedS != before {
			t.Fatalf("case %d: finished run (status %s) elapsed_s grew %v -> %v on refresh",
				i, s.Status, before, s.ElapsedS)
		}
	}
	if checked == 0 {
		t.Fatal("no finished cases generated")
	}
	t.Logf("checked %d finished cases", checked)
}

// TestRulesQueuedDedupByPath pins the judge finding: multiple queued progress
// events for the same unjournaled path with different keys collapse to one
// headline (the latest queued event) rather than duplicating the path.
func TestRulesQueuedDedupByPath(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	runDir := filepath.Join(dir, "run")
	now := time.Date(2026, 3, 1, 12, 0, 0, 0, time.UTC)
	rulesMeta(t, runDir, "r1", "running", now.Add(-time.Minute), "")
	rulesProgress(t, runDir,
		rulesStart(now.Add(-50*time.Second)),
		fmt.Sprintf(`{"type":"queued","time":%q,"key":"qk-alpha","path":"main/shared","label":"old"}`, now.Add(-40*time.Second).Format(time.RFC3339Nano)),
		fmt.Sprintf(`{"type":"queued","time":%q,"key":"qk-beta","path":"main/shared","label":"new"}`, now.Add(-30*time.Second).Format(time.RFC3339Nano)),
	)
	s := rulesBuild(t, runDir, "r1", now, true)
	if len(s.Calls) != 1 || s.Counts.Queued != 1 || s.Calls[0].Label != "new" || s.Calls[0].Attempt != 0 {
		t.Fatalf("got %d calls (queued=%d, calls=%+v), want 1 headline with label=new, attempt=0",
			len(s.Calls), s.Counts.Queued, s.Calls)
	}
	// Existing telemetry carrying an explicit nonzero attempt preserves it (PD6).
	rulesProgress(t, runDir,
		rulesStart(now.Add(-50*time.Second)),
		rulesQueued(now.Add(-30*time.Second), "qk-legacy", "main/legacy"),
	)
	s2 := rulesBuild(t, runDir, "r1", now, true)
	if len(s2.Calls) != 1 || s2.Calls[0].Attempt != 1 {
		t.Fatalf("legacy queued attempt = %+v, want Attempt=1", s2.Calls)
	}
}

// TestRulesQueuedDistinctPathsSharedEmptyKey pins the pass-2 review finding:
// two distinct unjournaled paths that share an empty key must both survive
// (sorted by key then path), never collapse into one nondeterministic
// map-entry overwrite.
func TestRulesQueuedDistinctPathsSharedEmptyKey(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	runDir := filepath.Join(dir, "run")
	now := time.Date(2026, 3, 1, 12, 0, 0, 0, time.UTC)
	rulesMeta(t, runDir, "r1", "running", now.Add(-time.Minute), "")
	rulesProgress(t, runDir,
		rulesStart(now.Add(-50*time.Second)),
		rulesQueued(now.Add(-40*time.Second), "", "main/b"),
		rulesQueued(now.Add(-30*time.Second), "", "main/a"),
	)
	for i := 0; i < 10; i++ {
		s := rulesBuild(t, runDir, "r1", now, true)
		if len(s.Calls) != 2 || s.Counts.Queued != 2 {
			t.Fatalf("build %d: got %d calls (queued=%d), want both paths to survive the shared empty key",
				i, len(s.Calls), s.Counts.Queued)
		}
		if s.Calls[0].Path != "main/a" || s.Calls[1].Path != "main/b" {
			t.Fatalf("build %d: calls = %+v, want deterministic (key, path) order main/a then main/b", i, s.Calls)
		}
	}
}

// TestRulesEventsDirectoryNoActivity pins the judge finding: if events.jsonl
// is a directory rather than a regular file, readActivity leaves activityAt
// zero and QuietS nil instead of reporting the directory's mtime as quiet_s.
func TestRulesEventsDirectoryNoActivity(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	runDir := filepath.Join(dir, "run")
	herderDir := filepath.Join(dir, "herder")
	if err := os.MkdirAll(filepath.Join(herderDir, "runs", "hr1", "events.jsonl"), 0o755); err != nil {
		t.Fatal(err)
	}
	now := time.Date(2026, 3, 1, 12, 0, 0, 0, time.UTC)
	rulesMeta(t, runDir, "r1", "running", now.Add(-5*time.Minute), herderDir)
	rulesJournal(t, runDir, rulesDispatch("k1", "main/a", 1, now.Add(-4*time.Minute), ""))
	rulesProgress(t, runDir,
		rulesStart(now.Add(-5*time.Minute)),
		rulesLaunched(now.Add(-4*time.Minute), "k1", 1, "hr1"),
	)
	s := rulesBuild(t, runDir, "r1", now, true)
	if len(s.Calls) != 1 || !s.Calls[0].activityAt.IsZero() || s.Calls[0].QuietS != nil {
		t.Fatalf("got calls=%+v, want activityAt zero and QuietS=nil for directory events.jsonl", s.Calls)
	}
}

// TestCallStateExhaustive: every callState has a non-empty label, a defined
// rank, non-empty renderCall output, and explicit handling in countAndGroup.
// Adding a 9th state to allCallStates without handling it everywhere must
// fail here.
func TestCallStateExhaustive(t *testing.T) {
	t.Parallel()

	now := time.Date(2026, 3, 1, 12, 0, 0, 0, time.UTC)
	for _, state := range allCallStates {
		if state.label() == "" {
			t.Errorf("state %q has empty label()", state)
		}
		if r := state.rank(); r < 0 || r > 6 {
			t.Errorf("state %q rank() = %d, want 0..6", state, r)
		}
		c := &callView{Path: "p", Key: "k", Attempt: 1, State: state, StateLabel: state.label()}
		if out := renderCall(&snapshot{}, c, now); out == "" {
			t.Errorf("state %q renders empty renderCall output", state)
		}
	}
	// countAndGroup handles every state explicitly: one call per state
	// increments exactly its own counter, so the total equals the state count.
	s := &snapshot{}
	for _, state := range allCallStates {
		s.Calls = append(s.Calls, &callView{Path: "p-" + string(state), State: state})
	}
	s.countAndGroup()
	total := s.Counts.Queued + s.Counts.Running + s.Counts.Correcting +
		s.Counts.OK + s.Counts.SchemaNull + s.Counts.Failed +
		s.Counts.VerifyFailed + s.Counts.Unresolved
	if total != len(allCallStates) {
		t.Errorf("countAndGroup counted %d calls, want %d (one per state)", total, len(allCallStates))
	}
}

// TestCallViewProjectsKindAndVerify: the snapshot call view projects the
// direct-call settle record — kind ("direct") and the verify receipt,
// including out_of_scope — and omits both for a review call so review
// snapshots keep their exact bytes.
func TestCallViewProjectsKindAndVerify(t *testing.T) {
	t.Parallel()

	now := time.Now()
	at := now.Add(-time.Minute)
	runDir := t.TempDir()
	rulesMeta(t, runDir, "r1", "ok", now.Add(-2*time.Minute), "")
	rulesJournal(t, runDir,
		rulesDispatch("kd", "main/implement0", 1, at, "impl")[:len(rulesDispatch("kd", "main/implement0", 1, at, "impl"))-1]+`,"kind":"direct"}`,
		rulesSettle("kd", "main/implement0", 1, at.Add(time.Second), "verify_failed", "hr1")[:len(rulesSettle("kd", "main/implement0", 1, at.Add(time.Second), "verify_failed", "hr1"))-1]+
			`,"worktree":"/wt/a","verify":{"verdict":"fail","scope_ok":false,"checks":[{"cmd":"make","exit_code":1,"passed":false}],"changed_files":["other/x.go"],"out_of_scope":["other/x.go"]}}`,
	)
	s := rulesBuild(t, runDir, "r1", now, true)
	var direct *callView
	for _, c := range s.Calls {
		if c.Path == "main/implement0" {
			direct = c
		}
	}
	if direct == nil {
		t.Fatalf("no call for main/implement0 in %+v", s.Calls)
	}
	if direct.Kind != engine.CallKindDirect {
		t.Errorf("kind = %q, want direct", direct.Kind)
	}
	if direct.Verify == nil || direct.Verify.ScopeOK || !slices.Equal(direct.Verify.OutOfScope, []string{"other/x.go"}) {
		t.Errorf("verify = %+v, want the receipt with out_of_scope", direct.Verify)
	}
	// The JSON render carries the additive keys.
	raw, err := json.Marshal(direct)
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{`"kind":"direct"`, `"verify":`, `"out_of_scope":["other/x.go"]`} {
		if !strings.Contains(string(raw), want) {
			t.Errorf("callView JSON %s missing %s", raw, want)
		}
	}

	// A review call omits both keys (additive, omitempty).
	reviewDir := t.TempDir()
	rulesMeta(t, reviewDir, "r2", "ok", now.Add(-2*time.Minute), "")
	rulesJournal(t, reviewDir,
		rulesDispatch("kr", "main/agent0", 1, at, "Review"),
		rulesSettle("kr", "main/agent0", 1, at.Add(time.Second), "ok", "hr2"),
	)
	s2 := rulesBuild(t, reviewDir, "r2", now, true)
	if len(s2.Calls) != 1 {
		t.Fatalf("review calls = %+v, want 1", s2.Calls)
	}
	raw2, err := json.Marshal(s2.Calls[0])
	if err != nil {
		t.Fatal(err)
	}
	for _, forbidden := range []string{`"kind"`, `"verify"`} {
		if strings.Contains(string(raw2), forbidden) {
			t.Errorf("review callView JSON %s carries %s, want it omitted", raw2, forbidden)
		}
	}
}

// TestRollupPhaseCountsUnresolvedAsFailed: an unresolved call inside a phase
// counts in that phase's Failed column (and a dynaically-counted phase is
// incomplete), matching the plan stage rule that unresolved is a failure.
func TestRollupPhaseCountsUnresolvedAsFailed(t *testing.T) {
	t.Parallel()

	now := time.Now()
	runDir := t.TempDir()
	rulesMeta(t, runDir, "r1", "ok", now.Add(-2*time.Minute), "")
	at := now.Add(-time.Minute)
	rulesJournal(t, runDir,
		rulesDispatch("k1", "main/agent0", 1, at, "Review"),
		rulesSettle("k1", "main/agent0", 1, at.Add(time.Second), "unresolved", ""),
	)
	s := rulesBuild(t, runDir, "r1", now, true)
	if len(s.Phases) != 1 {
		t.Fatalf("phases = %+v, want 1", s.Phases)
	}
	p := s.Phases[0]
	if p.Name != "Review" || p.Seen != 1 || p.Failed != 1 || p.Done != 0 || p.Complete {
		t.Errorf("phase = %+v, want Review seen=1 failed=1 done=0 incomplete (unresolved counts as failed)", p)
	}
}

// TestRenderCorrectingDirectVsReview: the correcting row names a direct
// call's repair ("repairing verification") and a review call's schema fix.
func TestRenderCorrectingDirectVsReview(t *testing.T) {
	t.Parallel()

	now := time.Now()
	base := callView{Path: "main/implement0", Key: "k", Attempt: 1, State: stCorrecting, startedAt: now.Add(-time.Second), reqID: "req-1"}
	direct := base
	direct.Kind = engine.CallKindDirect
	if got := renderCall(&snapshot{}, &direct, now); !strings.Contains(got, "correcting (repairing verification)") {
		t.Errorf("direct correcting row = %q, want the repair phrasing", got)
	}
	review := base
	if got := renderCall(&snapshot{}, &review, now); !strings.Contains(got, "correcting (schema fix)") {
		t.Errorf("review correcting row = %q, want the schema-fix phrasing", got)
	}
}
