package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Shaance/drover/internal/herdertest"
)

// writeRunMeta writes a minimal meta.json for a fabricated run directory and
// returns the record so a test can flip its status mid-watch.
func writeRunMeta(t *testing.T, runDir, runID, status string) *meta {
	t.Helper()
	m := &meta{RunID: runID, Status: status, ScriptName: "s.star", Cap: 4, MaxCalls: 200, Deadline: "30m0s"}
	if err := writeMeta(runDir, m); err != nil {
		t.Fatal(err)
	}
	return m
}

// ---- item 1: liveView ----

// TestLiveViewSeenKeyAttempt: the plain-mode seen map keys on
// (key, attempt), so a retried attempt of the same key emits its own
// transition lines instead of being suppressed as an unchanged state, while
// a genuine state change within one attempt still emits.
func TestLiveViewSeenKeyAttempt(t *testing.T) {
	t.Parallel()

	now := time.Now()
	mkSnap := func(attempt int, state callState) *snapshot {
		return &snapshot{Calls: []*callView{{Path: "main/agent0", Key: "k1", Attempt: attempt, State: state}}}
	}
	newView := func(buf *bytes.Buffer) *liveView {
		return &liveView{w: buf, runID: "r1", seen: map[string]callState{}}
	}

	var buf bytes.Buffer
	v := newView(&buf)
	v.emitTransitionsLocked(mkSnap(1, stFailed), now)
	v.emitTransitionsLocked(mkSnap(2, stFailed), now)
	if n := strings.Count(buf.String(), "✗ main/agent0 failed"); n != 2 {
		t.Errorf("failed attempt 1 then retry attempt 2: got %d transition lines, want 2 (one per attempt)\n%s", n, buf.String())
	}

	buf.Reset()
	v = newView(&buf)
	v.emitTransitionsLocked(mkSnap(1, stRunning), now)
	v.emitTransitionsLocked(mkSnap(2, stRunning), now)
	if n := strings.Count(buf.String(), "dispatched (attempt"); n != 2 {
		t.Errorf("running attempt 1 then retry attempt 2: got %d dispatched lines, want 2\n%s", n, buf.String())
	}

	// A state change within one attempt still emits.
	buf.Reset()
	v = newView(&buf)
	v.emitTransitionsLocked(mkSnap(1, stRunning), now)
	v.emitTransitionsLocked(mkSnap(1, stOK), now)
	if !strings.Contains(buf.String(), "dispatched (attempt 1)") || !strings.Contains(buf.String(), "✓ main/agent0 ok") {
		t.Errorf("same-attempt running then ok: want both transitions\n%s", buf.String())
	}

	// The unresolved transition must not recommend resume: the engine
	// refuses to redispatch unresolved attempts.
	buf.Reset()
	v = newView(&buf)
	v.emitTransitionsLocked(&snapshot{Calls: []*callView{{Path: "main/agent0", Key: "k1", Attempt: 1, State: stUnresolved}}}, now)
	if strings.Contains(buf.String(), "drover resume") {
		t.Errorf("unresolved transition recommends resume:\n%s", buf.String())
	}
	if !strings.Contains(buf.String(), "needs check") {
		t.Errorf("unresolved transition missing the needs-check guidance:\n%s", buf.String())
	}
}

// TestLiveViewConcurrentTickWriteClose exercises the TTY view under -race:
// concurrent script-line writes, ticker ticks and Close all render through
// the same mutex, with the inFlight callback installed at construction.
func TestLiveViewConcurrentTickWriteClose(t *testing.T) {
	t.Parallel()

	runDir := t.TempDir()
	writeRunMeta(t, runDir, "r1", "running")
	f, err := os.Create(filepath.Join(t.TempDir(), "tty"))
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	v := &liveView{
		w: f, runDir: runDir, runID: "r1", tty: true,
		stop: make(chan struct{}), done: make(chan struct{}),
		seen:     map[string]callState{},
		inFlight: func() []string { return []string{"herder-1"} },
	}
	go v.loop()
	var wg sync.WaitGroup
	for i := 0; i < 4; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for j := 0; j < 20; j++ {
				v.Write([]byte("script line\n"))
			}
		}()
	}
	wg.Add(1)
	go func() {
		defer wg.Done()
		time.Sleep(1200 * time.Millisecond) // let at least one tick fire
		v.Close()
	}()
	wg.Wait()
	v.Close() // idempotent
}

// TestLiveViewDrawTruncatesToTermWidth: every rendered TTY line is capped at
// the terminal width (80 when unknown) so a long row never wraps and breaks
// the cursor-up repaint accounting, which counts newlines, not physical rows.
func TestLiveViewDrawTruncatesToTermWidth(t *testing.T) {
	t.Parallel()

	runDir := t.TempDir()
	writeRunMeta(t, runDir, "r1", "running")
	longPath := "main/" + strings.Repeat("x", 200)
	tm := time.Now().UTC().Format(time.RFC3339Nano)
	writeJournalLines(t, runDir,
		fmt.Sprintf(`{"type":"dispatch","time":%q,"key":"k1","path":%q,"attempt":1,`+
			`"route":{"executor":"vibe","model":"m","effort":"","profile":""},"label":"a"}`, tm, longPath))
	f, err := os.Create(filepath.Join(t.TempDir(), "tty"))
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	// A regular file is not a TTY, so termWidth falls back to 80.
	v := &liveView{w: f, runDir: runDir, runID: "r1", tty: true, seen: map[string]callState{}, inFlight: func() []string { return nil }}
	v.drawLocked(time.Now())
	data, err := os.ReadFile(f.Name())
	if err != nil {
		t.Fatal(err)
	}
	truncated := false
	for _, ln := range strings.Split(strings.TrimSuffix(string(data), "\n"), "\n") {
		if n := len([]rune(ln)); n > 80 {
			t.Errorf("rendered line is %d runes, want <= 80 (termWidth): %q", n, ln)
		}
		if strings.Contains(ln, "…") {
			truncated = true
		}
	}
	if !truncated {
		t.Errorf("no line was truncated; the 200-char path should have been capped:\n%s", data)
	}
}

// TestCLIRunTransitionsPrecedeExitSummary: the live view closes as soon as
// the engine returns, so in plain mode the flushed transition lines precede
// the final drover: exit summary instead of following it.
func TestCLIRunTransitionsPrecedeExitSummary(t *testing.T) {
	t.Parallel()

	e := newCLIEnv(t, herdertest.Scenario{Rules: []herdertest.Rule{
		{Cmd: "wait", SetState: "failed"},
	}})
	script := e.writeScript("one.star", `def main():
    return agent("review", model="m")
`)
	_, stderr, code := e.run("run", script, "--repo", e.repo, "--route", "m=vibe:m1")
	if code != 3 {
		t.Fatalf("exit %d, want 3\n%s", code, stderr)
	}
	trans := strings.Index(stderr, "✗ main/agent0 failed")
	summary := strings.Index(stderr, "drover: main/agent0 settled failed")
	if trans < 0 || summary < 0 {
		t.Fatalf("stderr missing the transition or the exit summary:\n%s", stderr)
	}
	if trans > summary {
		t.Errorf("transition line printed after the drover: exit summary:\n%s", stderr)
	}
}

// ---- item 2: watchStatus ----

// TestWatchStatusImmediateFirstFrame: the first frame renders on entry, not
// after the first tick; a finished run exits at once with exactly one
// snapshot even at a 5s interval.
func TestWatchStatusImmediateFirstFrame(t *testing.T) {
	t.Parallel()

	runDir := t.TempDir()
	writeRunMeta(t, runDir, "r1", "ok")
	var out, errBuf bytes.Buffer
	start := time.Now()
	code := watchStatus(runDir, "r1", 5*time.Second, false, true, &out, &errBuf)
	elapsed := time.Since(start)
	if code != 0 {
		t.Fatalf("exit %d, want 0\nstderr: %s", code, errBuf.String())
	}
	if elapsed > 500*time.Millisecond {
		t.Errorf("first frame took %s, want immediate (old code waited for the 1s tick)", elapsed)
	}
	lines := strings.Split(strings.TrimSpace(out.String()), "\n")
	if len(lines) != 1 {
		t.Fatalf("got %d NDJSON lines, want exactly 1 for a finished run", len(lines))
	}
	var m map[string]any
	if err := json.Unmarshal([]byte(lines[0]), &m); err != nil || m["run_id"] != "r1" {
		t.Errorf("first line not a snapshot of r1: %v %s", err, lines[0])
	}
}

// TestWatchStatusSubSecondIntervalJSON: --interval below 1s is honored for
// --json: one fresh snapshot per interval starting immediately, not one per
// 1s tick.
func TestWatchStatusSubSecondIntervalJSON(t *testing.T) {
	t.Parallel()

	runDir := t.TempDir()
	m := writeRunMeta(t, runDir, "r1", "running")
	var out, errBuf bytes.Buffer
	go func() {
		time.Sleep(350 * time.Millisecond)
		m.Status = "ok"
		_ = writeMeta(runDir, m)
	}()
	start := time.Now()
	code := watchStatus(runDir, "r1", 200*time.Millisecond, false, true, &out, &errBuf)
	elapsed := time.Since(start)
	if code != 0 {
		t.Fatalf("exit %d, want 0\nstderr: %s", code, errBuf.String())
	}
	lines := strings.Split(strings.TrimSpace(out.String()), "\n")
	if len(lines) < 2 {
		t.Errorf("got %d NDJSON lines in %s, want >= 2 (immediate first frame + 200ms cadence)", len(lines), elapsed)
	}
	if elapsed > time.Second {
		t.Errorf("watch took %s, want well under 1s at a 200ms interval", elapsed)
	}
	for _, ln := range lines {
		var mm map[string]any
		if err := json.Unmarshal([]byte(ln), &mm); err != nil || mm["run_id"] != "r1" {
			t.Errorf("line not a snapshot of r1: %v %s", err, ln)
		}
	}
}

// TestWatchStatusJSONNoStaleRepeat: with --interval above 1s, --json emits
// one fresh snapshot per interval — never extra stale copies on a 1s clock.
func TestWatchStatusJSONNoStaleRepeat(t *testing.T) {
	t.Parallel()

	runDir := t.TempDir()
	m := writeRunMeta(t, runDir, "r1", "running")
	var out, errBuf bytes.Buffer
	go func() {
		time.Sleep(1500 * time.Millisecond)
		m.Status = "ok"
		_ = writeMeta(runDir, m)
	}()
	start := time.Now()
	code := watchStatus(runDir, "r1", 2*time.Second, false, true, &out, &errBuf)
	elapsed := time.Since(start)
	if code != 0 {
		t.Fatalf("exit %d, want 0\nstderr: %s", code, errBuf.String())
	}
	lines := strings.Split(strings.TrimSpace(out.String()), "\n")
	if len(lines) != 2 {
		t.Errorf("got %d NDJSON lines in %s, want exactly 2 (t=0 and t=2s; no 1s stale repeats)", len(lines), elapsed)
	}
	if elapsed > 2500*time.Millisecond {
		t.Errorf("watch took %s, want ~2s (one frame per interval)", elapsed)
	}
	var last map[string]any
	if err := json.Unmarshal([]byte(lines[len(lines)-1]), &last); err != nil {
		t.Fatal(err)
	}
	if last["status"] != "ok" {
		t.Errorf("last snapshot status %v, want ok (the frame at t=2s must be a fresh poll)", last["status"])
	}
}

// ---- item 3: snapshot / rollup / progress ----

// TestCLIStatusCorruptRoutesExit1: a meta.json whose routes snapshot is valid
// JSON of the wrong shape fails status with exit 1, naming the routes error,
// instead of silently rendering an empty routes list.
func TestCLIStatusCorruptRoutesExit1(t *testing.T) {
	t.Parallel()

	e := newCLIEnv(t, herdertest.Scenario{Rules: []herdertest.Rule{finishedWaitRule()}})
	script := e.writeScript("one.star", `def main():
    return agent("review", model="m")
`)
	if _, stderr, code := e.run("run", script, "--repo", e.repo, "--route", "m=vibe:m1"); code != 0 {
		t.Fatalf("run exit %d\n%s", code, stderr)
	}
	runID := e.runs()[0]
	mp := filepath.Join(e.runDir(), "meta.json")
	data, err := os.ReadFile(mp)
	if err != nil {
		t.Fatal(err)
	}
	var doc map[string]any
	if err := json.Unmarshal(data, &doc); err != nil {
		t.Fatal(err)
	}
	doc["routes"] = map[string]any{"models": "bogus"} // valid JSON, wrong shape
	corrupt, err := json.Marshal(doc)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(mp, corrupt, 0o644); err != nil {
		t.Fatal(err)
	}
	_, stderr, code := e.run("status", runID)
	if code != 1 {
		t.Errorf("status exit %d, want 1 on corrupt recorded routes", code)
	}
	if !strings.Contains(stderr, "meta.json routes") {
		t.Errorf("stderr %q, want the routes error named", stderr)
	}
}

// TestCLIStatusUnreadableProgressNonFatal: an unreadable progress.jsonl (here
// a directory in its place) never breaks status: the authoritative journal
// still renders.
func TestCLIStatusUnreadableProgressNonFatal(t *testing.T) {
	t.Parallel()

	e := newCLIEnv(t, herdertest.Scenario{Rules: []herdertest.Rule{finishedWaitRule()}})
	script := e.writeScript("one.star", `def main():
    return agent("review", model="m")
`)
	if _, stderr, code := e.run("run", script, "--repo", e.repo, "--route", "m=vibe:m1"); code != 0 {
		t.Fatalf("run exit %d\n%s", code, stderr)
	}
	runID := e.runs()[0]
	pp := filepath.Join(e.runDir(), "progress.jsonl")
	if err := os.Remove(pp); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(pp, 0o755); err != nil {
		t.Fatal(err)
	}
	stdout, stderr, code := e.run("status", runID)
	if code != 0 {
		t.Fatalf("status exit %d, want 0 with unreadable telemetry\nstderr: %s", code, stderr)
	}
	if !strings.Contains(stdout, "main/agent0: ok") {
		t.Errorf("stdout %q, want the journaled call still rendered", stdout)
	}
}

// TestSnapshotStaleQueuedAfterStart: only queued events since the latest
// "start" marker count as currently queued, so an abandoned queued event from
// an earlier invocation is never resurrected on resume. A progress.jsonl
// written before the marker existed (no start event) keeps the old behavior.
func TestSnapshotStaleQueuedAfterStart(t *testing.T) {
	t.Parallel()

	tm := time.Now().UTC().Format(time.RFC3339Nano)
	writeProgress := func(t *testing.T, runDir string, lines ...string) {
		t.Helper()
		if err := os.WriteFile(filepath.Join(runDir, "progress.jsonl"), []byte(strings.Join(lines, "\n")+"\n"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	queuedLine := func(key, path string) string {
		return fmt.Sprintf(`{"type":"queued","time":%q,"key":%q,"path":%q,"label":"l"}`, tm, key, path)
	}

	t.Run("stale queued from an earlier invocation is dropped", func(t *testing.T) {
		t.Parallel()

		runDir := t.TempDir()
		writeRunMeta(t, runDir, "r1", "running")
		writeProgress(t, runDir,
			`{"type":"start","time":`+fmt.Sprintf("%q", tm)+`}`,
			queuedLine("kOld", "main/agent9"),
			`{"type":"start","time":`+fmt.Sprintf("%q", tm)+`}`,
			queuedLine("kNew", "main/agent0"),
		)
		s, err := buildSnapshot(runDir, "r1", time.Now(), false)
		if err != nil {
			t.Fatal(err)
		}
		if s.Counts.Queued != 1 {
			t.Errorf("counts.queued = %d, want 1 (only the post-start queued event)", s.Counts.Queued)
		}
		for _, c := range s.Calls {
			if c.Key == "kOld" {
				t.Errorf("stale queued key kOld resurrected as %+v", c)
			}
		}
	})

	t.Run("no start marker keeps the old behavior", func(t *testing.T) {
		t.Parallel()

		runDir := t.TempDir()
		writeRunMeta(t, runDir, "r1", "running")
		writeProgress(t, runDir, queuedLine("kOld", "main/agent9"))
		s, err := buildSnapshot(runDir, "r1", time.Now(), false)
		if err != nil {
			t.Fatal(err)
		}
		if s.Counts.Queued != 1 {
			t.Errorf("counts.queued = %d, want 1 (pre-marker files keep working)", s.Counts.Queued)
		}
	})
}

// ---- item 4: unresolved wording ----

// TestUnresolvedRecommendationWording: unresolved calls are not auto-retried
// on resume (the engine refuses to redispatch them), so no rendered surface
// may recommend plain resume as the fix.
func TestUnresolvedRecommendationWording(t *testing.T) {
	t.Parallel()

	c := &callView{Path: "main/agent0", Key: "k1", Attempt: 1, State: stUnresolved, HerderRunID: "hr1", reqID: "req1"}
	s := &snapshot{RunID: "r1", Status: "running", Alive: true, hasMeta: true, Calls: []*callView{c}}
	s.Counts.Unresolved = 1

	action := s.recommend()
	if !strings.Contains(action, "herder status hr1") {
		t.Errorf("recommended_action %q, want the herder status ref", action)
	}
	if strings.Contains(action, "drover resume") {
		t.Errorf("recommended_action %q recommends resume for an unresolved call", action)
	}
	if !strings.Contains(action, "not auto-retried") {
		t.Errorf("recommended_action %q, want the not-auto-retried explanation", action)
	}

	out := renderText(s, renderOpts{}, time.Now())
	if strings.Contains(out, "drover resume") {
		t.Errorf("rendered frame recommends resume for an unresolved call:\n%s", out)
	}
	if !strings.Contains(out, "herder status hr1") {
		t.Errorf("rendered frame misses the herder status ref:\n%s", out)
	}
	if row := renderCall(s, c, time.Now()); strings.Contains(row, "drover resume") {
		t.Errorf("unresolved row recommends resume: %q", row)
	}
}

// ---- item 7: helpRequested / cmdStatus args ----

// TestCLIHelpNotAFlagValue: --help consumed as another flag's value is not a
// help request; it flows through flag parsing and fails as a bad value.
func TestCLIHelpNotAFlagValue(t *testing.T) {
	t.Parallel()

	e := newCLIEnv(t, herdertest.Scenario{})
	script := e.writeScript("one.star", `def main():
    return 1
`)
	stdout, stderr, code := e.run("run", script, "--repo", e.repo, "--route", "--help")
	if code != 2 {
		t.Errorf("run --route --help: exit %d, want 2 (the value flows to --route)", code)
	}
	if !strings.Contains(stderr, "invalid --route value") {
		t.Errorf("stderr %q, want the bad --route value error", stderr)
	}
	if strings.Contains(stdout, "Usage:") {
		t.Errorf("stdout %q, want no usage: --help was a flag value, not a help request", stdout)
	}

	// A real help request still wins, and the run usage describes --deadline
	// as per call.
	stdout, _, code = e.run("run", "--help")
	if code != 0 || !strings.Contains(stdout, "Usage:") {
		t.Errorf("run --help: exit %d stdout %q, want usage", code, stdout)
	}
	if !strings.Contains(stdout, "Bounds each call") {
		t.Errorf("run usage %q, want --deadline described as per call", stdout)
	}
}

// TestCmdStatusDoesNotMutateArgs: the -w to --watch rewrite works on a copy,
// never on the caller's slice.
func TestCmdStatusDoesNotMutateArgs(t *testing.T) {
	t.Parallel()

	args := []string{"20260101-000000-0000", "-w"}
	orig := append([]string(nil), args...)
	if code := cmdStatus(args, io.Discard, io.Discard); code != 2 {
		t.Errorf("exit %d, want 2 (no such run)", code)
	}
	for i := range args {
		if args[i] != orig[i] {
			t.Errorf("cmdStatus mutated args[%d]: %q, want %q", i, args[i], orig[i])
		}
	}
}
