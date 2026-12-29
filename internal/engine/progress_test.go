package engine

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// dispatchView is the test view of a dispatch line, including the optional
// phase field.
type dispatchView struct {
	Type  string    `json:"type"`
	Path  string    `json:"path"`
	Label string    `json:"label"`
	Phase string    `json:"phase"`
	Route routeJSON `json:"route"`
}

func readDispatches(t *testing.T, runDir string) []dispatchView {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(runDir, "journal.jsonl"))
	if err != nil {
		t.Fatalf("reading journal: %v", err)
	}
	var out []dispatchView
	for _, ln := range strings.Split(string(data), "\n") {
		if strings.TrimSpace(ln) == "" {
			continue
		}
		var head struct {
			Type string `json:"type"`
		}
		if err := json.Unmarshal([]byte(ln), &head); err != nil {
			t.Fatalf("parsing journal line: %v", err)
		}
		if head.Type != "dispatch" {
			continue
		}
		var d dispatchView
		if err := json.Unmarshal([]byte(ln), &d); err != nil {
			t.Fatalf("parsing dispatch line: %v", err)
		}
		out = append(out, d)
	}
	return out
}

// TestPhaseInheritanceAndProjection: a phase() title inherits per thread into
// agent() calls that name no phase, an explicit phase= wins for that call
// only, the title lands on the dispatch line as an additive optional field,
// and ReadState projects Label, Phase, Route and Error.
func TestPhaseInheritanceAndProjection(t *testing.T) {
	t.Parallel()

	fake := &fakeExec{failFor: map[string]bool{"bad": true}}
	cfg := testConfig(t, fake, fakeResolver{})
	script := `def main():
    phase("Review")
    a = agent("p1", model="m", label="one")
    b = agent("p2", model="m", phase="Other", label="two")
    c = agent("p3", model="m", label="bad")
    def branch():
        return agent("p4", model="m", label="four")
    d = parallel([branch])
    return [a, b, c, d]
`
	if _, err := runScript(t, cfg, script, ""); err != nil {
		// A failed call returns None within one Run and is not retried
		// until the next Run, so the workflow itself completes.
		t.Fatalf("run: %v", err)
	}
	got := map[string]dispatchView{}
	for _, d := range readDispatches(t, cfg.RunDir) {
		got[d.Path] = d
	}
	for path, want := range map[string]string{
		"main/agent0":              "Review",
		"main/agent1":              "Other", // explicit phase= wins for this call
		"main/agent2":              "Review",
		"main/parallel0[0]/agent0": "Review", // inherited by the fanout thread
	} {
		d, ok := got[path]
		if !ok {
			t.Errorf("no dispatch line for %s", path)
			continue
		}
		if d.Phase != want {
			t.Errorf("%s phase %q, want %q", path, d.Phase, want)
		}
	}
	// The explicit phase= on one call must not clobber the thread's title.
	if got["main/agent2"].Phase != "Review" {
		t.Errorf("agent2 phase %q, want Review (the explicit phase must not leak)", got["main/agent2"].Phase)
	}

	states, err := ReadState(cfg.RunDir)
	if err != nil {
		t.Fatal(err)
	}
	for _, cs := range states {
		if cs.Route.Executor != "fake" || cs.Route.Model != "m" {
			t.Errorf("%s route %+v, want fake:m", cs.Path, cs.Route)
		}
		switch cs.Path {
		case "main/agent0":
			if cs.Label != "one" || cs.Phase != "Review" || cs.Status != StatusOK {
				t.Errorf("agent0 state %+v", cs)
			}
		case "main/agent2":
			if cs.Status != StatusFailed || cs.Error != "fake failure of bad" {
				t.Errorf("agent2 state %+v, want failed with its error", cs)
			}
		}
	}
}

// TestReadStateOldJournal: a journal written before the phase field existed
// decodes with Phase "" and still projects label, route and error.
func TestReadStateOldJournal(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	lines := `{"type":"dispatch","time":"2026-12-27T10:00:00Z","key":"k1","path":"main/agent0","attempt":1,"route":{"executor":"vibe","model":"m1","effort":"","profile":""},"label":"old"}
{"type":"settle","time":"2026-12-27T10:01:00Z","key":"k1","path":"main/agent0","attempt":1,"status":"failed","run_ref":"r1","value":null,"report":"","error":"boom"}
`
	if err := os.WriteFile(filepath.Join(dir, "journal.jsonl"), []byte(lines), 0o644); err != nil {
		t.Fatal(err)
	}
	states, err := ReadState(dir)
	if err != nil {
		t.Fatal(err)
	}
	if len(states) != 1 {
		t.Fatalf("got %d states, want 1", len(states))
	}
	cs := states[0]
	if cs.Phase != "" || cs.Label != "old" || cs.Route.Executor != "vibe" || cs.Route.Model != "m1" || cs.Error != "boom" || cs.RunRef != "r1" {
		t.Errorf("old journal projection %+v", cs)
	}
}

// TestProgressEvents: the invocation's start marker, then phase, queued and
// launched events land in progress.jsonl in order, with the fields a viewer
// needs; the launched event arrives through the executor's OnLaunched hook
// while the call is in flight.
func TestProgressEvents(t *testing.T) {
	t.Parallel()

	fake := &fakeExec{}
	fake.onRun = func(call Call) {
		if call.OnLaunched == nil {
			t.Error("OnLaunched not set before Exec.Run")
			return
		}
		call.OnLaunched("herder-run-1")
	}
	cfg := testConfig(t, fake, fakeResolver{})
	script := `def main():
    phase("Review")
    return agent("p", model="m", label="x")
`
	if _, err := runScript(t, cfg, script, ""); err != nil {
		t.Fatalf("run: %v", err)
	}
	events, err := ReadProgress(cfg.RunDir)
	if err != nil {
		t.Fatal(err)
	}
	var types []string
	for _, e := range events {
		types = append(types, string(e.Type))
	}
	if len(types) != 4 || types[0] != "start" || types[1] != "phase" || types[2] != "queued" || types[3] != "launched" {
		t.Fatalf("event types %v, want [start phase queued launched]", types)
	}
	if events[0].Time.IsZero() {
		t.Errorf("start event %+v, want a time", events[0])
	}
	if events[1].Title != "Review" || events[1].Time.IsZero() {
		t.Errorf("phase event %+v", events[1])
	}
	q := events[2]
	if q.Path != "main/agent0" || q.Label != "x" || q.Phase != "Review" || q.Key == "" ||
		q.Route.Executor != "fake" || q.Route.Model != "m" {
		t.Errorf("queued event %+v", q)
	}
	l := events[3]
	if l.RunRef != "herder-run-1" || l.Attempt != 1 || l.Key != q.Key {
		t.Errorf("launched event %+v", l)
	}
}

// TestCorrectingEvent: a schema call whose first turn is invalid emits a
// correcting event carrying the attempt and the first turn's run ref.
func TestCorrectingEvent(t *testing.T) {
	t.Parallel()

	fake := &fakeExec{invalidFor: map[string]bool{"x": true}}
	cfg := testConfig(t, fake, fakeResolver{})
	script := `def main():
    return agent("p", model="m", label="x", schema={"type": "object", "required": ["missing-field"]})
`
	if _, err := runScript(t, cfg, script, ""); err != nil {
		t.Fatalf("run: %v", err)
	}
	events, err := ReadProgress(cfg.RunDir)
	if err != nil {
		t.Fatal(err)
	}
	var correcting *ProgressEvent
	for i := range events {
		if events[i].Type == "correcting" {
			correcting = &events[i]
		}
	}
	if correcting == nil {
		t.Fatalf("no correcting event in %v", events)
	}
	if correcting.Attempt != 1 || correcting.RunRef != "run-x" || correcting.Key == "" {
		t.Errorf("correcting event %+v, want attempt 1 with the first turn's run ref", *correcting)
	}
}

// TestStartMarkerPerInvocation: every Run appends a "start" marker to
// progress.jsonl, so a viewer can scope queued events to the latest
// invocation across resumes (the file appends; it is never truncated).
func TestStartMarkerPerInvocation(t *testing.T) {
	t.Parallel()

	fake := &fakeExec{}
	cfg := testConfig(t, fake, fakeResolver{})
	script := `def main():
    return agent("p", model="m", label="x")
`
	for i := 0; i < 2; i++ {
		if _, err := runScript(t, cfg, script, ""); err != nil {
			t.Fatalf("run %d: %v", i, err)
		}
	}
	events, err := ReadProgress(cfg.RunDir)
	if err != nil {
		t.Fatal(err)
	}
	starts := 0
	for _, e := range events {
		if e.Type == "start" {
			starts++
		}
	}
	if starts != 2 {
		t.Errorf("got %d start events across 2 runs, want 2 (one per invocation)", starts)
	}
}

// TestReadProgressTolerance: a missing file reads as empty and is not
// created; torn and malformed lines are skipped so a partial telemetry write
// never breaks a viewer.
func TestReadProgressTolerance(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	if events, err := ReadProgress(dir); err != nil || events != nil {
		t.Fatalf("missing file: events %v, err %v", events, err)
	}
	if _, err := os.Stat(progressPath(dir)); !os.IsNotExist(err) {
		t.Fatal("ReadProgress created the file")
	}
	good := `{"type":"phase","time":"2026-12-27T10:00:00Z","title":"Review"}` + "\n"
	data := good + "{torn" + "\n" + `{"type":"queued","key":"k1"}` // no trailing newline
	if err := os.WriteFile(progressPath(dir), []byte(data), 0o644); err != nil {
		t.Fatal(err)
	}
	events, err := ReadProgress(dir)
	if err != nil {
		t.Fatal(err)
	}
	if len(events) != 2 || events[0].Type != "phase" || events[1].Type != "queued" {
		t.Errorf("events %v, want the two well-formed lines", events)
	}
}

// TestPlanEventEmittedToProgressNotJournal: plan([...]) emits a single "plan"
// event to progress.jsonl and writes nothing to journal.jsonl (which fails
// closed on unknown line types). Optional stages strip the trailing "?".
func TestPlanEventEmittedToProgressNotJournal(t *testing.T) {
	t.Parallel()

	fake := &fakeExec{}
	cfg := testConfig(t, fake, fakeResolver{})
	script := `def main():
    plan(["implement", "review", "fix?", "recheck?"])
    phase("implement")
    return agent("p", model="m", label="one")
`
	if _, err := runScript(t, cfg, script, ""); err != nil {
		t.Fatalf("run: %v", err)
	}
	// progress.jsonl carries exactly one plan event with the parsed stages.
	events, err := ReadProgress(cfg.RunDir)
	if err != nil {
		t.Fatal(err)
	}
	var plans []ProgressEvent
	for _, e := range events {
		if e.Type == ProgressPlan {
			plans = append(plans, e)
		}
	}
	if len(plans) != 1 {
		t.Fatalf("plan events %d, want exactly 1", len(plans))
	}
	stages := plans[0].Stages
	if len(stages) != 4 {
		t.Fatalf("stages %v, want 4", stages)
	}
	want := []PlanStage{
		{Name: "implement"}, {Name: "review"},
		{Name: "fix", Optional: true}, {Name: "recheck", Optional: true},
	}
	for i, w := range want {
		if stages[i].Name != w.Name || stages[i].Optional != w.Optional {
			t.Errorf("stage %d = %+v, want %+v", i, stages[i], w)
		}
	}
	// journal.jsonl has no plan line: only dispatch and settle lines exist.
	data, err := os.ReadFile(filepath.Join(cfg.RunDir, "journal.jsonl"))
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(data), `"plan"`) {
		t.Errorf("journal.jsonl carries a plan line: %s", data)
	}
}

// TestPlanValidation: empty lists, duplicate names, non-string entries and
// calls during module load or inside parallel() all fail the workflow.
func TestPlanValidation(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		name   string
		script string
		want   string
	}{
		{"empty list", `def main():
    plan([])
    return 1
`, "non-empty"},
		{"duplicate", `def main():
    plan(["a", "b", "a"])
    return 1
`, "duplicate"},
		{"non-string", `def main():
    plan(["a", 42])
    return 1
`, "not a string"},
		{"empty name", `def main():
    plan([""])
    return 1
`, "empty name"},
		{"during load", `plan(["a"])
def main():
    return 1
`, "module is loading"},
		{"inside parallel", `def main():
    def branch():
        plan(["a"])
        return 1
    return parallel([branch])
`, "inside a parallel"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			fake := &fakeExec{}
			cfg := testConfig(t, fake, fakeResolver{})
			_, err := runScript(t, cfg, tc.script, "")
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Errorf("err %v, want it to name %q", err, tc.want)
			}
		})
	}
}

// TestPlanFirstCallWins: a second plan() call in the same run is a no-op;
// only the first declaration is emitted.
func TestPlanFirstCallWins(t *testing.T) {
	t.Parallel()

	fake := &fakeExec{}
	cfg := testConfig(t, fake, fakeResolver{})
	script := `def main():
    plan(["a", "b"])
    plan(["x", "y", "z"])
    return 1
`
	if _, err := runScript(t, cfg, script, ""); err != nil {
		t.Fatalf("run: %v", err)
	}
	events, err := ReadProgress(cfg.RunDir)
	if err != nil {
		t.Fatal(err)
	}
	var plans []ProgressEvent
	for _, e := range events {
		if e.Type == ProgressPlan {
			plans = append(plans, e)
		}
	}
	if len(plans) != 1 {
		t.Fatalf("plan events %d, want exactly 1 (first call wins)", len(plans))
	}
	if len(plans[0].Stages) != 2 || plans[0].Stages[0].Name != "a" {
		t.Errorf("stages %v, want the first declaration [a b]", plans[0].Stages)
	}
}
