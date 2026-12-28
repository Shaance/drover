package main

import (
	"encoding/json"
	"maps"
	"strings"
	"testing"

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
