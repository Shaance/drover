package main

import (
	"bytes"
	"encoding/json"
	"maps"
	"strings"
	"testing"
	"time"

	"github.com/Shaance/drover/internal/herdertest"
)

// TestCLIStatusJSON: --json emits one self-describing snapshot with the
// top-level rollup, per-call state enums and plain-English labels, and reads
// the run directory without writing to it.
func TestCLIStatusJSON(t *testing.T) {
	t.Parallel()

	e := newCLIEnv(t, herdertest.Scenario{Rules: []herdertest.Rule{finishedWaitRule()}})
	script := e.writeScript("one.star", `def main():
    phase("Review")
    return agent("review", model="m", label="rev")
`)
	if _, stderr, code := e.run("run", script, "--repo", e.repo, "--route", "m=vibe:m1"); code != 0 {
		t.Fatalf("run: exit %d\n%s", code, stderr)
	}
	runID := e.runs()[0]
	before := snapshotDir(t, e.runDir())
	stdout, _, code := e.run("status", runID, "--json")
	if code != 0 {
		t.Fatalf("status --json exit %d", code)
	}
	var snap struct {
		RunID             string `json:"run_id"`
		Script            string `json:"script"`
		Status            string `json:"status"`
		Alive             bool   `json:"alive"`
		RecommendedAction string `json:"recommended_action"`
		Counts            struct {
			OK int `json:"ok"`
		} `json:"counts"`
		Calls []struct {
			Path        string `json:"path"`
			Key         string `json:"key"`
			Label       string `json:"label"`
			Phase       string `json:"phase"`
			State       string `json:"state"`
			StateLabel  string `json:"state_label"`
			Attempt     int    `json:"attempt"`
			HerderRunID string `json:"herder_run_id"`
			Route       struct {
				Executor string `json:"executor"`
				Model    string `json:"model"`
			} `json:"route"`
		} `json:"calls"`
		Phases []struct {
			Name     string `json:"name"`
			Done     int    `json:"done"`
			Seen     int    `json:"seen"`
			Complete bool   `json:"complete"`
		} `json:"phases"`
	}
	if err := json.Unmarshal([]byte(stdout), &snap); err != nil {
		t.Fatalf("status --json not one JSON object: %v\n%s", err, stdout)
	}
	if snap.RunID != runID || snap.Script != "one.star" || snap.Status != "ok" || snap.Alive {
		t.Errorf("snapshot header %+v", snap)
	}
	if snap.Counts.OK != 1 {
		t.Errorf("counts.ok %d, want 1", snap.Counts.OK)
	}
	if snap.RecommendedAction != "none (completed ok)" {
		t.Errorf("recommended_action %q", snap.RecommendedAction)
	}
	if len(snap.Calls) != 1 {
		t.Fatalf("calls %d, want 1", len(snap.Calls))
	}
	c := snap.Calls[0]
	if c.Path != "main/agent0" || c.Key == "" || c.Label != "rev" || c.Phase != "Review" ||
		c.State != "ok" || c.StateLabel != "ok" || c.Attempt != 1 || c.HerderRunID == "" ||
		c.Route.Executor != "vibe" || c.Route.Model != "m1" {
		t.Errorf("call entry %+v", c)
	}
	if len(snap.Phases) != 1 || snap.Phases[0].Name != "Review" || !snap.Phases[0].Complete ||
		snap.Phases[0].Done != 1 || snap.Phases[0].Seen != 1 {
		t.Errorf("phases %+v", snap.Phases)
	}
	if after := snapshotDir(t, e.runDir()); !maps.Equal(before, after) {
		t.Errorf("status --json wrote to the run dir:\nbefore %v\nafter %v", before, after)
	}
}

// TestCLIStatusHeaderShowsMetaStatus: PD7. The one-shot status header shows
// the recorded meta.status, which status never printed before.
func TestCLIStatusHeaderShowsMetaStatus(t *testing.T) {
	t.Parallel()

	e := newCLIEnv(t, herdertest.Scenario{Rules: []herdertest.Rule{finishedWaitRule()}})
	script := e.writeScript("one.star", `def main():
    return agent("review", model="m")
`)
	if _, stderr, code := e.run("run", script, "--repo", e.repo, "--route", "m=vibe:m1"); code != 0 {
		t.Fatalf("run: exit %d\n%s", code, stderr)
	}
	stdout, _, code := e.run("status", e.runs()[0])
	if code != 0 {
		t.Fatalf("status exit %d", code)
	}
	first := strings.SplitN(stdout, "\n", 2)[0]
	if !strings.Contains(first, "· ok ·") {
		t.Errorf("header %q, want the meta.status ok shown", first)
	}
}

// TestCLIStatusWatchJSONFinished: --watch --json on a finished run prints
// NDJSON snapshots and exits 0 on its own.
func TestCLIStatusWatchJSONFinished(t *testing.T) {
	t.Parallel()

	e := newCLIEnv(t, herdertest.Scenario{Rules: []herdertest.Rule{finishedWaitRule()}})
	script := e.writeScript("one.star", `def main():
    return agent("review", model="m")
`)
	if _, stderr, code := e.run("run", script, "--repo", e.repo, "--route", "m=vibe:m1"); code != 0 {
		t.Fatalf("run: exit %d\n%s", code, stderr)
	}
	c := e.startChild("status", e.runs()[0], "--watch", "--json", "--interval", "1s")
	if code := c.wait(t); code != 0 {
		t.Fatalf("watch exit %d, want 0\nstderr:\n%s", code, c.stderr.String())
	}
	lines := strings.Split(strings.TrimSpace(c.stdout.String()), "\n")
	if len(lines) == 0 {
		t.Fatal("no NDJSON lines")
	}
	for _, ln := range lines {
		var m map[string]any
		if err := json.Unmarshal([]byte(ln), &m); err != nil {
			t.Fatalf("NDJSON line not JSON: %v\n%s", err, ln)
		}
		if m["run_id"] == nil || m["recommended_action"] == nil || m["counts"] == nil {
			t.Errorf("NDJSON line missing self-describing fields: %s", ln)
		}
	}
}

// TestCLIStatusWatchExitsOnCompletion: --watch follows a live run and exits
// 0 when the run finishes, without signalling it.
func TestCLIStatusWatchExitsOnCompletion(t *testing.T) {
	t.Parallel()

	fifo := herdertest.Mkfifo(t, t.TempDir(), "gate")
	e := newCLIEnv(t, herdertest.Scenario{Rules: []herdertest.Rule{
		{Cmd: "wait", Fifo: fifo, Limit: 1, SetState: "finished", SetReport: stubReport},
		finishedWaitRule(),
	}})
	script := e.writeScript("one.star", `def main():
    return agent("review", model="m")
`)
	run := e.startChild("run", script, "--repo", e.repo, "--route", "m=vibe:m1")
	e.waitLogAtLeast("wait", 1)
	runID := e.runs()[0]
	w := e.startChild("status", runID, "--watch", "--interval", "1s")
	waitForCondition(t, "the watcher to print a frame", func() bool {
		return strings.Contains(w.stdout.String(), "drover "+runID)
	})
	herdertest.ReleaseFifo(t, fifo)
	if code := run.wait(t); code != 0 {
		t.Fatalf("run exit %d, want 0\nstderr:\n%s", code, run.stderr.String())
	}
	if code := w.wait(t); code != 0 {
		t.Fatalf("watch exit %d, want 0\nstderr:\n%s", code, w.stderr.String())
	}
	if !strings.Contains(w.stdout.String(), "· ok ·") {
		t.Errorf("watch output never showed the finished status:\n%s", w.stdout.String())
	}
}

// TestCLIStatusQueuedCall: a call waiting on the cap semaphore has no journal
// line yet; progress.jsonl makes it visible as queued next to the running one.
func TestCLIStatusQueuedCall(t *testing.T) {
	t.Parallel()

	fifo := herdertest.Mkfifo(t, t.TempDir(), "gate")
	e := newCLIEnv(t, herdertest.Scenario{Rules: []herdertest.Rule{
		{Cmd: "wait", Fifo: fifo, Limit: 1, SetState: "finished", SetReport: stubReport},
		finishedWaitRule(),
	}})
	script := e.writeScript("two.star", `def main():
    def a():
        return agent("pa", model="m", label="a")
    def b():
        return agent("pb", model="m", label="b")
    return parallel([a, b])
`)
	run := e.startChild("run", script, "--repo", e.repo, "--route", "m=vibe:m1", "--cap", "1")
	e.waitLogAtLeast("wait", 1)
	runID := e.runs()[0]
	stdout, _, code := e.run("status", runID)
	if code != 0 {
		t.Fatalf("status exit %d", code)
	}
	if !strings.Contains(stdout, "waiting for a slot") {
		t.Errorf("status stdout %q, want the queued call visible", stdout)
	}
	jsonOut, _, code := e.run("status", runID, "--json")
	if code != 0 {
		t.Fatalf("status --json exit %d", code)
	}
	var snap struct {
		Counts struct {
			Queued  int `json:"queued"`
			Running int `json:"running"`
		} `json:"counts"`
		RecommendedAction string `json:"recommended_action"`
	}
	if err := json.Unmarshal([]byte(jsonOut), &snap); err != nil {
		t.Fatal(err)
	}
	if snap.Counts.Queued != 1 || snap.Counts.Running != 1 {
		t.Errorf("counts %+v, want 1 queued and 1 running", snap.Counts)
	}
	if !strings.Contains(snap.RecommendedAction, "wait") {
		t.Errorf("recommended_action %q, want a wait action", snap.RecommendedAction)
	}
	herdertest.ReleaseFifo(t, fifo)
	if code := run.wait(t); code != 0 {
		t.Fatalf("run exit %d, want 0\nstderr:\n%s", code, run.stderr.String())
	}
}

// TestCLIRunTransitionLines: with stderr piped (not a TTY), a call open across
// a one-second tick produces a timestamped transition line, while the pinned
// drover: run line stays verbatim.
func TestCLIRunTransitionLines(t *testing.T) {
	t.Parallel()

	fifo := herdertest.Mkfifo(t, t.TempDir(), "gate")
	e := newCLIEnv(t, herdertest.Scenario{Rules: []herdertest.Rule{
		{Cmd: "wait", Fifo: fifo, Limit: 1, SetState: "finished", SetReport: stubReport},
		finishedWaitRule(),
	}})
	script := e.writeScript("one.star", `def main():
    return agent("review", model="m")
`)
	c := e.startChild("run", script, "--repo", e.repo, "--route", "m=vibe:m1")
	e.waitLogAtLeast("wait", 1)
	waitForCondition(t, "the dispatched transition line", func() bool {
		return strings.Contains(c.stderr.String(), "dispatched (attempt 1)")
	})
	if !strings.Contains(c.stderr.String(), "drover: run ") {
		t.Errorf("stderr %q, want the pinned drover: run line", c.stderr.String())
	}
	herdertest.ReleaseFifo(t, fifo)
	if code := c.wait(t); code != 0 {
		t.Fatalf("run exit %d, want 0\nstderr:\n%s", code, c.stderr.String())
	}
	waitForCondition(t, "the settled transition line", func() bool {
		return strings.Contains(c.stderr.String(), "✓ main/agent0 ok")
	})
}

// TestCLIStatusBadInterval: a non-positive --interval is a usage error.
func TestCLIStatusBadInterval(t *testing.T) {
	t.Parallel()

	e := newCLIEnv(t, herdertest.Scenario{})
	if _, _, code := e.run("status", "20260101-000000-0000", "--interval", "0s"); code != 2 {
		t.Errorf("exit %d, want 2", code)
	}
	if _, _, code := e.run("status", "20260101-000000-0000", "--interval", "bogus"); code != 2 {
		t.Errorf("exit %d, want 2", code)
	}
}

// TestCLIPlainTransitionsCarryLabels: piped run output names the call's label
// on every settled and in-flight transition as a strictly additive trailing
// suffix — the legacy line text (herder run ref included) stays an exact
// prefix — while a label-less call keeps its exact legacy line.
func TestCLIPlainTransitionsCarryLabels(t *testing.T) {
	t.Parallel()

	now := time.Date(2026, 3, 1, 12, 0, 0, 0, time.UTC)
	var buf bytes.Buffer
	v := &liveView{w: &buf, seen: map[string]callState{}}
	v.emitTransitionsLocked(&snapshot{Calls: []*callView{
		{Path: "main/a0", Key: "k0", Label: "reviewer-7", Attempt: 1, State: stRunning},
		{Path: "main/a1", Key: "k1", Label: "reviewer-7", Attempt: 1, State: stCorrecting},
		{Path: "main/a2", Key: "k2", Label: "reviewer-7", Attempt: 1, State: stOK, HerderRunID: "h2", ElapsedS: 5},
		{Path: "main/a3", Key: "k3", Label: "reviewer-7", Attempt: 1, State: stSchemaNull, HerderRunID: "h3", ElapsedS: 5},
		{Path: "main/a4", Key: "k4", Label: "reviewer-7", Attempt: 1, State: stFailed, HerderRunID: "h4", ElapsedS: 5},
		{Path: "main/a5", Key: "k5", Label: "reviewer-7", Attempt: 1, State: stVerifyFailed, HerderRunID: "h5", ElapsedS: 5},
		{Path: "main/a6", Key: "k6", Attempt: 1, State: stOK, HerderRunID: "h6", ElapsedS: 5},
	}}, now)
	lines := strings.Split(strings.TrimRight(buf.String(), "\n"), "\n")
	if len(lines) != 7 {
		t.Fatalf("transitions = %d lines, want 7:\n%s", len(lines), buf.String())
	}
	legacy := []string{
		"12:00:00 ● main/a0 dispatched (attempt 1)",
		"12:00:00 ◐ main/a1 correcting (attempt 1)",
		"12:00:00 ✓ main/a2 ok 5s (herder run h2)",
		"12:00:00 ◌ main/a3 null after retry 5s (herder run h3)",
		"12:00:00 ✗ main/a4 failed 5s (herder run h4)",
		"12:00:00 ✗ main/a5 verify failed (terminal) 5s (herder run h5)",
		"12:00:00 ✓ main/a6 ok 5s (herder run h6)",
	}
	for i, want := range []string{
		"12:00:00 ● main/a0 dispatched (attempt 1) · reviewer-7",
		"12:00:00 ◐ main/a1 correcting (attempt 1) · reviewer-7",
		"12:00:00 ✓ main/a2 ok 5s (herder run h2) · reviewer-7",
		"12:00:00 ◌ main/a3 null after retry 5s (herder run h3) · reviewer-7",
		"12:00:00 ✗ main/a4 failed 5s (herder run h4) · reviewer-7",
		"12:00:00 ✗ main/a5 verify failed (terminal) 5s (herder run h5) · reviewer-7",
		"12:00:00 ✓ main/a6 ok 5s (herder run h6)",
	} {
		if lines[i] != want {
			t.Errorf("line %d = %q, want %q", i, lines[i], want)
		}
		// The legacy line text is an exact prefix before the " · <label>"
		// suffix (byte-identical for the label-less call).
		if !strings.HasPrefix(lines[i], legacy[i]) {
			t.Errorf("line %d = %q, want the legacy prefix %q preserved", i, lines[i], legacy[i])
		}
		if i < 6 && !strings.HasPrefix(lines[i][len(legacy[i]):], " · reviewer-7") {
			t.Errorf("line %d = %q, want the label suffix after the legacy prefix", i, lines[i])
		}
	}
}

// TestCLIPlainHeartbeatCarriesLabel: the 30s plain-mode heartbeat names the
// oldest open call's label as an additive suffix after the legacy
// "(oldest <path> <age>)" text, so a background pane sees which packet is
// still running while the legacy prefix stays byte-identical.
func TestCLIPlainHeartbeatCarriesLabel(t *testing.T) {
	t.Parallel()

	e := newCLIEnv(t, herdertest.Scenario{})
	now := time.Now().UTC()
	at := func(d time.Duration) string { return now.Add(-d).UTC().Format(time.RFC3339Nano) }
	dir := craftRun(t, e, "run-hb1", &meta{Status: "running", ScriptName: "w.star", Repo: e.repo, Started: at(10 * time.Minute)},
		obsDispatch("k1", "main/a0", "reviewer-7", at(9*time.Minute), 1),
	)
	var buf bytes.Buffer
	v := &liveView{w: &buf, runDir: dir, runID: "run-hb1", seen: map[string]callState{}}
	v.openSince = now.Add(-31 * time.Second)
	v.plainTickLocked(now)
	out := buf.String()
	if !strings.Contains(out, "(oldest main/a0 ") {
		t.Errorf("heartbeat %q, want the legacy oldest-call prefix", out)
	}
	// The label rides after the closing paren, not inside it.
	if !strings.Contains(out, ") · reviewer-7\n") {
		t.Errorf("heartbeat %q, want the label suffix after the legacy prefix", out)
	}
	if strings.Contains(out, "(oldest main/a0 ·") {
		t.Errorf("heartbeat %q, the label moved inside the legacy parens", out)
	}
}
