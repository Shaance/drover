package workflows

import (
	"encoding/json"
	"reflect"
	"strconv"
	"strings"
	"testing"

	"github.com/Shaance/drover/internal/engine"
)

// swarmSchema is the per-task audit schema, in the exact compact sorted-key
// rendering agent() must receive as its schema option.
const swarmSchema = `{"properties":{"findings":{"items":{"type":"string"},"type":"array"},"summary":{"type":"string"}},"required":["findings","summary"],"type":"object"}`

// synSchema is the synthesizer's schema in the same rendering.
const synSchema = `{"properties":{"verdict":{"type":"string"}},"required":["verdict"],"type":"object"}`

type swarmTask struct {
	ID       string          `json:"id"`
	Status   string          `json:"status"`
	Artifact *string         `json:"artifact"`
	Value    json.RawMessage `json:"value"`
}

func decodeSwarm(t *testing.T, result json.RawMessage) ([]swarmTask, json.RawMessage) {
	t.Helper()
	var out struct {
		Tasks     []swarmTask     `json:"tasks"`
		Synthesis json.RawMessage `json:"synthesis"`
	}
	if err := json.Unmarshal(result, &out); err != nil {
		t.Fatalf("result %s: %v", result, err)
	}
	return out.Tasks, out.Synthesis
}

// swarmSynArgs is a two-task fan-out with a synthesizer: tasks inherit the
// top-level defaults, the synthesizer has its own schema and artifact.
func swarmSynArgs() string {
	return `{
		"default_model": "opus",
		"default_effort": "high",
		"artifact_dir": "swarm-out",
		"tasks": [
			{"id": "t1", "prompt": "Audit the auth module.", "schema": ` + swarmSchema + `},
			{"id": "t2", "prompt": "Audit the billing module.", "schema": ` + swarmSchema + `}
		],
		"synthesizer": {
			"model": "astra", "effort": "max",
			"prompt": "Combine the audits into one report.",
			"schema": ` + synSchema + `,
			"artifact": "swarm-out/synthesis.md"
		}
	}`
}

func swarmSynReports() map[string]string {
	return map[string]string{
		"t1":         "Auth audit.\n\n```json\n{\"summary\": \"ok\", \"findings\": [\"F1\"]}\n```\n",
		"t2":         "Billing audit.\n\n```json\n{\"summary\": \"issues\", \"findings\": [\"F2\", \"F3\"]}\n```\n",
		"synthesize": "Combined.\n\n```json\n{\"verdict\": \"ship\"}\n```\n",
	}
}

// TestSwarmFanout runs the fan-out alone: default inheritance, per-task
// overrides, the shared contract, artifacts, and a null synthesis.
func TestSwarmFanout(t *testing.T) {
	t.Parallel()

	argsJSON := `{
		"default_model": "opus",
		"default_effort": "high",
		"default_schema": ` + swarmSchema + `,
		"artifact_dir": "swarm-out",
		"contract": "Read-only: edit no files.",
		"tasks": [
			{"id": "t1", "prompt": "Audit the auth module."},
			{"id": "t2", "prompt": "Audit the billing module.", "model": "astra", "effort": "max", "label": "billing", "artifact": "custom/t2.md"}
		]
	}`
	reports := map[string]string{
		"t1":      "Auth audit.\n\n```json\n{\"summary\": \"ok\", \"findings\": [\"F1\"]}\n```\n",
		"billing": "Billing audit.\n\n```json\n{\"summary\": \"issues\", \"findings\": [\"F2\"]}\n```\n",
	}
	h := newScriptRun(t, "swarm.star", argsJSON, reports, nil, nil)
	result := h.run()
	// Exact result bytes: entries in task order with sorted keys, null
	// synthesis without a synthesizer, values the validated json blocks,
	// and the additive complete/incomplete_ids completeness fields.
	want := `{"complete":true,"incomplete_ids":[],"synthesis":null,"tasks":[` +
		`{"artifact":"swarm-out/t1.md","id":"t1","status":"ok","value":{"findings":["F1"],"summary":"ok"}},` +
		`{"artifact":"custom/t2.md","id":"t2","status":"ok","value":{"findings":["F2"],"summary":"issues"}}` +
		`]}`
	if string(result) != want {
		t.Errorf("result bytes:\n got: %s\nwant: %s", result, want)
	}
	for _, w := range []struct{ label, artifact string }{{"t1", "swarm-out/t1.md"}, {"billing", "custom/t2.md"}} {
		if got := h.artifact(t, w.artifact); got != reports[w.label] {
			t.Errorf("artifact %s holds %q, want the task's final message", w.artifact, got)
		}
	}
	if n := len(h.fake.calls); n != 2 {
		t.Fatalf("want 2 executor calls, got %d", n)
	}
	byLabel := callByLabel(h.fake.calls)
	for _, w := range []struct{ label, model, effort, artifact string }{
		{"t1", "opus", "high", "swarm-out/t1.md"},
		{"billing", "astra", "max", "custom/t2.md"},
	} {
		c, ok := byLabel[w.label]
		if !ok {
			t.Errorf("no executor call with label %q", w.label)
			continue
		}
		if c.Options.Model != w.model || c.Options.Effort != w.effort {
			t.Errorf("call %s: model %q effort %q, want %q %q", w.label, c.Options.Model, c.Options.Effort, w.model, w.effort)
		}
		if string(c.Options.Schema) != swarmSchema {
			t.Errorf("call %s: schema = %s, want the inherited default schema", w.label, c.Options.Schema)
		}
		if c.Options.Artifact != w.artifact {
			t.Errorf("call %s: artifact %q, want %q", w.label, c.Options.Artifact, w.artifact)
		}
		for _, part := range []string{"Audit the", "Read-only: edit no files."} {
			if !strings.Contains(c.Prompt, part) {
				t.Errorf("call %s: prompt misses %q", w.label, part)
			}
		}
	}
	if !strings.Contains(h.progress.String(), "phase: swarm\n") {
		t.Errorf("progress %q misses the swarm phase", h.progress.String())
	}
	if strings.Contains(h.progress.String(), "phase: synthesize\n") {
		t.Errorf("synthesize phase ran although no synthesizer was given")
	}
}

// TestSwarmSynthesizer: after the fan-out, the synthesizer call receives
// every task's structured result as compact text and its own schema and
// artifact; the result carries the synthesis value.
func TestSwarmSynthesizer(t *testing.T) {
	t.Parallel()

	reports := swarmSynReports()
	h := newScriptRun(t, "swarm.star", swarmSynArgs(), reports, nil, nil)
	tasks, synthesis := decodeSwarm(t, h.run())
	if len(tasks) != 2 || tasks[0].Status != "ok" || tasks[1].Status != "ok" {
		t.Fatalf("tasks: %+v, want two ok tasks", tasks)
	}
	var v struct {
		Verdict string `json:"verdict"`
	}
	if err := json.Unmarshal(synthesis, &v); err != nil || v.Verdict != "ship" {
		t.Errorf("synthesis %s, want verdict ship", synthesis)
	}
	if n := len(h.fake.calls); n != 3 {
		t.Fatalf("want 3 executor calls (2 tasks + synthesizer), got %d", n)
	}
	syn, ok := callByLabel(h.fake.calls)["synthesize"]
	if !ok {
		t.Fatal("no executor call with the default synthesize label")
	}
	if syn.Options.Model != "astra" || syn.Options.Effort != "max" {
		t.Errorf("synthesizer: model %q effort %q", syn.Options.Model, syn.Options.Effort)
	}
	if string(syn.Options.Schema) != synSchema {
		t.Errorf("synthesizer: schema = %s, want the synthesizer schema", syn.Options.Schema)
	}
	if syn.Options.Artifact != "swarm-out/synthesis.md" {
		t.Errorf("synthesizer: artifact %q", syn.Options.Artifact)
	}
	for _, part := range []string{
		"Combine the audits into one report.",
		"Task t1 (t1):",
		"Task t2 (t2):",
		`"summary": "ok"`,
		`"findings": ["F2", "F3"]`,
	} {
		if !strings.Contains(syn.Prompt, part) {
			t.Errorf("synthesizer prompt misses %q", part)
		}
	}
	p := h.progress.String()
	is, iy := strings.Index(p, "phase: swarm\n"), strings.Index(p, "phase: synthesize\n")
	if is < 0 || iy < 0 || is > iy {
		t.Errorf("progress %q misses the ordered swarm and synthesize phases", p)
	}
	if got := h.artifact(t, "swarm-out/synthesis.md"); got != reports["synthesize"] {
		t.Errorf("synthesis artifact holds %q, want the synthesizer's final message", got)
	}
}

// TestSwarmPartialFailure: a failed task comes back None, so its entry is
// incomplete with a null value and the synthesizer prompt says so; the
// synthesizer without a schema returns its raw text.
func TestSwarmPartialFailure(t *testing.T) {
	t.Parallel()

	argsJSON := `{
		"default_model": "opus",
		"default_effort": "high",
		"tasks": [
			{"id": "t1", "prompt": "Audit the auth module.", "schema": ` + swarmSchema + `},
			{"id": "t2", "prompt": "Audit the billing module.", "schema": ` + swarmSchema + `}
		],
		"synthesizer": {"model": "astra", "effort": "max", "prompt": "Combine the audits."}
	}`
	reports := map[string]string{
		"t1":         "Auth audit.\n\n```json\n{\"summary\": \"ok\", \"findings\": [\"F1\"]}\n```\n",
		"synthesize": "One audit missing.\n",
	}
	statuses := map[string]engine.Status{"t2": engine.StatusFailed}
	h := newScriptRun(t, "swarm.star", argsJSON, reports, nil, statuses)
	tasks, synthesis := decodeSwarm(t, h.run())
	if len(tasks) != 2 {
		t.Fatalf("got %d tasks, want 2", len(tasks))
	}
	if tasks[0].Status != "ok" {
		t.Errorf("task 0: status %q, want ok", tasks[0].Status)
	}
	if tasks[1].Status != "incomplete" || string(tasks[1].Value) != "null" {
		t.Errorf("task 1: got status %q value %s, want incomplete with null value", tasks[1].Status, tasks[1].Value)
	}
	var text string
	if err := json.Unmarshal(synthesis, &text); err != nil || text != reports["synthesize"] {
		t.Errorf("synthesis %s, want the raw synthesizer text %q", synthesis, reports["synthesize"])
	}
	syn, ok := callByLabel(h.fake.calls)["synthesize"]
	if !ok {
		t.Fatal("no synthesizer call")
	}
	if !strings.Contains(syn.Prompt, "Task t2 (t2): incomplete, no result") {
		t.Errorf("synthesizer prompt does not mark the failed task:\n%s", syn.Prompt)
	}
	if syn.Options.Schema != nil {
		t.Errorf("synthesizer schema = %s, want none", syn.Options.Schema)
	}
}

// TestSwarmMissingModel: a task with no model and no default_model fails the
// run cleanly before any dispatch.
func TestSwarmMissingModel(t *testing.T) {
	t.Parallel()

	h := newScriptRun(t, "swarm.star", `{"tasks": [{"id": "t1", "prompt": "Audit."}]}`, nil, nil, nil)
	err := h.runErr()
	if err == nil || !strings.Contains(err.Error(), "swarm: task t1 has no model and no default_model") {
		t.Errorf("err = %v, want the clean missing-model failure", err)
	}
	if n := len(h.fake.calls); n != 0 {
		t.Errorf("missing model dispatched %d calls, want 0", n)
	}
}

// TestSwarmDuplicateArtifact: duplicate effective artifact destinations —
// repeated ids under artifact_dir, identical explicit artifacts, or a
// synthesizer destination overlapping a task — fail before any dispatch.
func TestSwarmDuplicateArtifact(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct{ name, argsJSON, want string }{
		{"duplicate id with artifact_dir", `{
			"default_model": "opus", "artifact_dir": "swarm-out",
			"tasks": [
				{"id": "t1", "prompt": "Audit A."},
				{"id": "t1", "prompt": "Audit B."}
			]
		}`, "duplicate artifact path swarm-out/t1.md"},
		{"duplicate explicit artifact", `{
			"default_model": "opus",
			"tasks": [
				{"id": "t1", "prompt": "Audit A.", "artifact": "out/same.md"},
				{"id": "t2", "prompt": "Audit B.", "artifact": "out/same.md"}
			]
		}`, "duplicate artifact path out/same.md"},
		{"synthesizer collides with a task", `{
			"default_model": "opus", "artifact_dir": "swarm-out",
			"tasks": [{"id": "t1", "prompt": "Audit A."}],
			"synthesizer": {"model": "astra", "effort": "max", "prompt": "Combine.", "artifact": "swarm-out/t1.md"}
		}`, "synthesizer artifact swarm-out/t1.md collides with a task artifact"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := newScriptRun(t, "swarm.star", tc.argsJSON, nil, nil, nil)
			err := h.runErr()
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Errorf("err = %v, want it to contain %q", err, tc.want)
			}
			if n := len(h.fake.calls); n != 0 {
				t.Errorf("duplicate artifact dispatched %d calls, want 0 (rejected before parallel)", n)
			}
		})
	}
}

// TestSwarmReplay: two fresh runs and a resume of the first return identical
// result bytes, and the resume makes zero executor calls.
func TestSwarmReplay(t *testing.T) {
	t.Parallel()

	checkReplay(t, "swarm.star", swarmSynArgs(), swarmSynReports())
}

// swarmStripedArgs builds a tasks list of n unpinned tasks under default_models.
func swarmStripedArgs(defaultModels string, n int) string {
	var tasks []string
	for i := 0; i < n; i++ {
		tasks = append(tasks, `{"id": "t`+strconv.Itoa(i)+`", "prompt": "Audit module `+strconv.Itoa(i)+`."}`)
	}
	return `{"default_models": ` + defaultModels + `, "default_effort": "high", "tasks": [` +
		strings.Join(tasks, ",") + `]}`
}

// swarmReportsFor returns one canned report per task label t0..t<n-1.
func swarmReportsFor(n int) map[string]string {
	reports := map[string]string{}
	for i := 0; i < n; i++ {
		reports["t"+strconv.Itoa(i)] = "Audit " + strconv.Itoa(i) + "."
	}
	return reports
}

// swarmModelSeq returns the model chosen for each task t0..t<n-1 in task order.
func swarmModelSeq(t *testing.T, h *scriptRun, n int) (models, efforts []string) {
	t.Helper()
	byLabel := callByLabel(h.fake.calls)
	for i := 0; i < n; i++ {
		label := "t" + strconv.Itoa(i)
		c, ok := byLabel[label]
		if !ok {
			t.Fatalf("no executor call with label %q", label)
		}
		models = append(models, c.Options.Model)
		efforts = append(efforts, c.Options.Effort)
	}
	return models, efforts
}

// TestSwarmDefaultModelsStriping: weights 1 vs 4 across 10 tasks stripe into
// exact counts 2 and 8, smooth enough that neither model runs 5 in a row.
func TestSwarmDefaultModelsStriping(t *testing.T) {
	t.Parallel()

	const n = 10
	argsJSON := swarmStripedArgs(`["alpha-model", {"model": "beta-model", "weight": 4}]`, n)
	h := newScriptRun(t, "swarm.star", argsJSON, swarmReportsFor(n), nil, nil)
	h.run()
	models, efforts := swarmModelSeq(t, h, n)
	counts := map[string]int{}
	run, longest := 0, 0
	for i, m := range models {
		counts[m]++
		if i > 0 && m == models[i-1] {
			run++
		} else {
			run = 1
		}
		if run > longest {
			longest = run
		}
	}
	if counts["alpha-model"] != 2 || counts["beta-model"] != 8 {
		t.Errorf("counts %v, want 2 alpha-model and 8 beta-model (got sequence %v)", counts, models)
	}
	if longest > 4 {
		t.Errorf("longest same-model run %d over %v, want at most 4 (smooth striping)", longest, models)
	}
	for i, e := range efforts {
		if e != "high" {
			t.Errorf("task %d effort %q, want the inherited default_effort high", i, e)
		}
	}
}

// TestSwarmStripingExplicitModelDoesNotAdvance: an explicit task model leaves
// the SWRR counter untouched and never inherits a striped slot's effort, so the
// unpinned tasks' ratio is exactly the same as if the pinned task were absent.
func TestSwarmStripingExplicitModelDoesNotAdvance(t *testing.T) {
	t.Parallel()

	pool := `["alpha-model", {"model": "beta-model", "effort": "max", "weight": 4}]`
	baseline := newScriptRun(t, "swarm.star", swarmStripedArgs(pool, 4), swarmReportsFor(4), nil, nil)
	baseline.run()
	wantModels, wantEfforts := swarmModelSeq(t, baseline, 4)
	// The beta slot carries effort max; the bare alpha entry carries none, so
	// its tasks fall back to default_effort high.
	seenMax, seenHigh := false, false
	for i, e := range wantEfforts {
		slot := map[string]string{"alpha-model": "high", "beta-model": "max"}[wantModels[i]]
		if e != slot {
			t.Fatalf("baseline task %d effort %q, want %q for model %q", i, e, slot, wantModels[i])
		}
		seenMax = seenMax || e == "max"
		seenHigh = seenHigh || e == "high"
	}
	if !seenMax || !seenHigh {
		t.Fatalf("baseline efforts %v did not exercise both slot and default effort", wantEfforts)
	}
	// Same 4 unpinned tasks with a pinned task spliced in after the first.
	pinned := `{"default_models": ` + pool + `, "default_effort": "high", "tasks": [` +
		`{"id": "t0", "prompt": "Audit module 0."},` +
		`{"id": "pinned", "prompt": "Audit X.", "model": "gamma-model"},` +
		`{"id": "t1", "prompt": "Audit module 1."},` +
		`{"id": "t2", "prompt": "Audit module 2."},` +
		`{"id": "t3", "prompt": "Audit module 3."}]}`
	reports := swarmReportsFor(4)
	reports["pinned"] = "Pinned."
	h := newScriptRun(t, "swarm.star", pinned, reports, nil, nil)
	h.run()
	byLabel := callByLabel(h.fake.calls)
	for i := 0; i < 4; i++ {
		c := byLabel["t"+strconv.Itoa(i)]
		if c.Options.Model != wantModels[i] || c.Options.Effort != wantEfforts[i] {
			t.Errorf("unpinned task t%d: got model %q effort %q, want %q %q (pinned task must not skew the stripe)",
				i, c.Options.Model, c.Options.Effort, wantModels[i], wantEfforts[i])
		}
	}
	p := byLabel["pinned"]
	if p.Options.Model != "gamma-model" || p.Options.Effort != "high" {
		t.Errorf("pinned task: model %q effort %q, want gamma-model high (never the slot effort max)",
			p.Options.Model, p.Options.Effort)
	}
}

// TestSwarmSlotEffortInheritance: a task-level effort wins over the slot
// effort, which wins over default_effort.
func TestSwarmSlotEffortInheritance(t *testing.T) {
	t.Parallel()

	argsJSON := `{
		"default_models": [{"model": "alpha-model", "effort": "max"}],
		"default_effort": "low",
		"tasks": [
			{"id": "t1", "prompt": "Audit A."},
			{"id": "t2", "prompt": "Audit B.", "effort": "medium"}
		]
	}`
	h := newScriptRun(t, "swarm.star", argsJSON, map[string]string{"t1": "A.", "t2": "B."}, nil, nil)
	h.run()
	byLabel := callByLabel(h.fake.calls)
	if got := byLabel["t1"].Options.Effort; got != "max" {
		t.Errorf("t1 effort %q, want the slot effort max over default_effort low", got)
	}
	if got := byLabel["t2"].Options.Effort; got != "medium" {
		t.Errorf("t2 effort %q, want its own effort medium", got)
	}
}

// TestSwarmStripingReplay: a striped run resumes with identical result bytes
// and zero executor calls, so the stripe allocation is deterministic.
func TestSwarmStripingReplay(t *testing.T) {
	t.Parallel()

	checkReplay(t, "swarm.star",
		swarmStripedArgs(`[{"model": "alpha-model", "weight": 2}, {"model": "beta-model", "weight": 3}]`, 6),
		swarmReportsFor(6))
}

// TestSwarmDefaultModelsValidation: every malformed default_models shape is
// rejected upfront, before any dispatch.
func TestSwarmDefaultModelsValidation(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct{ name, defaultModels, want string }{
		{"empty list", `[]`, "default_models must be a non-empty list"},
		{"not a list", `"alpha-model"`, "default_models must be a non-empty list"},
		{"null entry", `[null]`, "must be a model name string or a {model, effort?, weight?} dict"},
		{"empty model name", `[""]`, "is an empty model name"},
		{"missing dict model", `[{"effort": "high"}]`, "needs a non-empty model string"},
		{"empty dict model", `[{"model": ""}]`, "needs a non-empty model string"},
		{"non-string effort", `[{"model": "alpha-model", "effort": 3}]`, "effort must be a string"},
		{"unknown key", `[{"model": "alpha-model", "wieght": 2}]`, "has unknown key wieght"},
		{"zero weight", `[{"model": "alpha-model", "weight": 0}]`, "weight must be an integer 1..100"},
		{"negative weight", `[{"model": "alpha-model", "weight": -1}]`, "weight must be an integer 1..100"},
		{"heavy weight", `[{"model": "alpha-model", "weight": 101}]`, "weight must be an integer 1..100"},
		{"float weight", `[{"model": "alpha-model", "weight": 1.5}]`, "weight must be an integer 1..100"},
		{"bool weight", `[{"model": "alpha-model", "weight": true}]`, "weight must be an integer 1..100"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := newScriptRun(t, "swarm.star", swarmStripedArgs(tc.defaultModels, 1), nil, nil, nil)
			err := h.runErr()
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Errorf("err = %v, want it to contain %q", err, tc.want)
			}
			if n := len(h.fake.calls); n != 0 {
				t.Errorf("invalid default_models dispatched %d calls, want 0", n)
			}
		})
	}
}

// TestSwarmDefaultModelAndModelsConflict: supplying both default_model and
// default_models is rejected before any dispatch.
func TestSwarmDefaultModelAndModelsConflict(t *testing.T) {
	t.Parallel()

	argsJSON := `{
		"default_model": "alpha-model",
		"default_models": ["beta-model"],
		"tasks": [{"id": "t1", "prompt": "Audit A."}]
	}`
	h := newScriptRun(t, "swarm.star", argsJSON, nil, nil, nil)
	err := h.runErr()
	if err == nil || !strings.Contains(err.Error(), "swarm: specify either default_model or default_models, not both") {
		t.Errorf("err = %v, want the mutual-exclusion failure", err)
	}
	if n := len(h.fake.calls); n != 0 {
		t.Errorf("conflicting defaults dispatched %d calls, want 0", n)
	}
}

// TestSwarmCustomPhaseMatchesPlan: a custom phase arg renames the declared
// plan's first stage to match, keeping synthesize? optional.
func TestSwarmCustomPhaseMatchesPlan(t *testing.T) {
	t.Parallel()

	argsJSON := `{
		"phase": "audit",
		"default_model": "opus",
		"default_effort": "high",
		"tasks": [
			{"id": "t1", "prompt": "Audit the auth module."}
		]
	}`
	reports := map[string]string{"t1": "Auth audit.\n"}
	h := newScriptRun(t, "swarm.star", argsJSON, reports, nil, nil)
	h.run()
	want := []engine.PlanStage{{Name: "audit"}, {Name: "synthesize", Optional: true}}
	if got := planStages(t, h.cfg.RunDir); !reflect.DeepEqual(got, want) {
		t.Errorf("plan stages = %v, want %v", got, want)
	}
	if !strings.Contains(h.progress.String(), "phase: audit\n") {
		t.Errorf("progress %q misses the custom phase", h.progress.String())
	}
}

// TestSwarmFlatPrompt: the flat one-liner (Friction #2) runs one task from
// prompt alone, with id defaulting to "task" and an optional model/effort.
func TestSwarmFlatPrompt(t *testing.T) {
	t.Parallel()

	argsJSON := `{"default_model": "opus", "default_effort": "high", "prompt": "Audit the auth module."}`
	reports := map[string]string{"task": "Auth audit.\n"}
	h := newScriptRun(t, "swarm.star", argsJSON, reports, nil, nil)
	tasks, synthesis := decodeSwarm(t, h.run())
	if len(tasks) != 1 || tasks[0].ID != "task" || tasks[0].Status != "ok" {
		t.Fatalf("tasks = %+v, want one ok task with default id", tasks)
	}
	if string(synthesis) != "null" {
		t.Errorf("synthesis = %s, want null", synthesis)
	}
	if n := len(h.fake.calls); n != 1 {
		t.Fatalf("want 1 executor call, got %d", n)
	}
	c := h.fake.calls[0].Options
	if c.Label != "task" || c.Model != "opus" || c.Effort != "high" || !strings.Contains(h.fake.calls[0].Prompt, "Audit the auth module.") {
		t.Errorf("flat call: label %q model %q effort %q prompt %q", c.Label, c.Model, c.Effort, h.fake.calls[0].Prompt)
	}

	// An explicit id/model/effort overrides every default.
	h = newScriptRun(t, "swarm.star",
		`{"default_model": "opus", "default_effort": "high", "prompt": "Audit.", "id": "auth", "model": "model-a", "effort": "max"}`,
		map[string]string{"auth": "Auth audit.\n"}, nil, nil)
	h.run()
	if c := callByLabel(h.fake.calls)["auth"].Options; c.Model != "model-a" || c.Effort != "max" {
		t.Errorf("explicit flat overrides: model %q effort %q, want model-a max", c.Model, c.Effort)
	}
}

// TestSwarmFlatModelsBroadcast: a flat prompt with a models list fans out one
// task per model with deterministic slug ids, so duplicate or punctuation-
// bearing model names still get unique artifact destinations.
func TestSwarmFlatModelsBroadcast(t *testing.T) {
	t.Parallel()

	argsJSON := `{
		"default_effort": "high",
		"artifact_dir": "swarm-out",
		"prompt": "Audit the auth module.",
		"models": ["vendor/alpha:1", "vendor/alpha:1", "beta-2"]
	}`
	reports := map[string]string{
		"vendor-alpha-1":   "A.\n",
		"vendor-alpha-1-2": "B.\n",
		"beta-2":           "C.\n",
	}
	h := newScriptRun(t, "swarm.star", argsJSON, reports, nil, nil)
	tasks, _ := decodeSwarm(t, h.run())
	if len(tasks) != 3 {
		t.Fatalf("tasks = %+v, want 3 broadcast tasks", tasks)
	}
	wantIDs := []string{"vendor-alpha-1", "vendor-alpha-1-2", "beta-2"}
	for i, id := range wantIDs {
		if tasks[i].ID != id || tasks[i].Status != "ok" {
			t.Errorf("task %d = %+v, want id %q ok", i, tasks[i], id)
		}
	}
	by := callByLabel(h.fake.calls)
	for i, w := range []struct{ label, model, artifact string }{
		{"vendor-alpha-1", "vendor/alpha:1", "swarm-out/vendor-alpha-1.md"},
		{"vendor-alpha-1-2", "vendor/alpha:1", "swarm-out/vendor-alpha-1-2.md"},
		{"beta-2", "beta-2", "swarm-out/beta-2.md"},
	} {
		c, ok := by[w.label]
		if !ok {
			t.Fatalf("no call for label %q (want %s)", w.label, wantIDs[i])
		}
		if c.Options.Model != w.model || c.Options.Effort != "high" || c.Options.Artifact != w.artifact {
			t.Errorf("call %s: model %q effort %q artifact %q", w.label, c.Options.Model, c.Options.Effort, c.Options.Artifact)
		}
		if !strings.Contains(c.Prompt, "Audit the auth module.") {
			t.Errorf("call %s: prompt %q misses the flat prompt", w.label, c.Prompt)
		}
	}
}

// TestSwarmFlatDefaultModelsPool: default_models stays a pure SWRR pool for
// one flat prompt — the task has no model, so the pool picks it one model
// exactly as if it had arrived in a tasks list.
func TestSwarmFlatDefaultModelsPool(t *testing.T) {
	t.Parallel()

	argsJSON := `{
		"default_models": [{"model": "alpha-model", "effort": "max"}, "beta-model"],
		"default_effort": "high",
		"prompt": "Audit the auth module."
	}`
	h := newScriptRun(t, "swarm.star", argsJSON, map[string]string{"task": "A.\n"}, nil, nil)
	tasks, _ := decodeSwarm(t, h.run())
	if len(tasks) != 1 || tasks[0].ID != "task" {
		t.Fatalf("tasks = %+v, want one task", tasks)
	}
	c := callByLabel(h.fake.calls)["task"].Options
	// A single unpinned task always lands on the pool's first smooth slot.
	if c.Model != "alpha-model" || c.Effort != "max" {
		t.Errorf("flat prompt under default_models: model %q effort %q, want alpha-model max", c.Model, c.Effort)
	}
}

// TestSwarmFlatValidation: every malformed flat one-liner fails before any
// dispatch, and flat keys never mix with tasks or with each other.
func TestSwarmFlatValidation(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct{ name, argsJSON, want string }{
		{"empty args", `{}`, "swarm: args needs a non-empty tasks list or a flat prompt"},
		{"empty prompt", `{"prompt": ""}`, "swarm: args needs a non-empty tasks list or a flat prompt"},
		{"non-string prompt", `{"prompt": 3}`, "swarm: args needs a non-empty tasks list or a flat prompt"},
		{"empty id", `{"prompt": "A.", "id": "", "model": "m"}`, "swarm: args.id must be a non-empty string"},
		{"non-string id", `{"prompt": "A.", "id": 2, "model": "m"}`, "swarm: args.id must be a non-empty string"},
		{"non-string model", `{"prompt": "A.", "model": 2}`, "swarm: args.model must be a non-empty model name string"},
		{"empty model", `{"prompt": "A.", "model": ""}`, "swarm: args.model must be a non-empty model name string"},
		{"non-string effort", `{"prompt": "A.", "model": "m", "effort": 2}`, "swarm: args.effort must be a string"},
		{"non-string effort with models", `{"prompt": "A.", "models": ["m"], "effort": 2}`, "swarm: args.effort must be a string"},
		{"model and models", `{"prompt": "A.", "model": "m", "models": ["n"]}`, "swarm: specify either model or models, not both"},
		{"empty models", `{"prompt": "A.", "models": []}`, "swarm: models must be a non-empty list of model names"},
		{"non-list models", `{"prompt": "A.", "models": "m"}`, "swarm: models must be a non-empty list of model names"},
		{"empty model entry", `{"prompt": "A.", "models": [""]}`, "swarm: models[0] must be a non-empty model name string"},
		{"non-string model entry", `{"prompt": "A.", "models": ["m", 3]}`, "swarm: models[1] must be a non-empty model name string"},
		{"id with models", `{"prompt": "A.", "id": "x", "models": ["m"]}`, "swarm: args.id cannot be used with models"},
		{"flat prompt with tasks", `{"default_model": "opus", "prompt": "A.", "tasks": [{"id": "t1", "prompt": "B."}]}`, "cannot be mixed with tasks"},
		{"flat effort with tasks", `{"default_model": "opus", "effort": "high", "tasks": [{"id": "t1", "prompt": "B."}]}`, "cannot be mixed with tasks"},
		{"flat models with tasks", `{"default_model": "opus", "models": ["m"], "tasks": [{"id": "t1", "prompt": "B."}]}`, "cannot be mixed with tasks"},
		{"flat prompt with empty tasks", `{"default_model": "opus", "prompt": "A.", "tasks": []}`, "cannot be mixed with tasks"},
		{"empty tasks list", `{"default_model": "opus", "tasks": []}`, "swarm: args needs a non-empty tasks list"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := newScriptRun(t, "swarm.star", tc.argsJSON, nil, nil, nil)
			err := h.runErr()
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Errorf("err = %v, want it to contain %q", err, tc.want)
			}
			if n := len(h.fake.calls); n != 0 {
				t.Errorf("invalid flat args dispatched %d calls, want 0", n)
			}
		})
	}
}

// TestSwarmTaskIDPathEscape: a task id that could escape the artifact dir is
// rejected upfront in both the manifest and the flat one-liner shapes, before
// any dispatch.
func TestSwarmTaskIDPathEscape(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct{ name, argsJSON string }{
		{"manifest task id", `{"default_model": "opus", "tasks": [{"id": "../escape", "prompt": "A."}]}`},
		{"flat id", `{"default_model": "opus", "prompt": "A.", "id": "../escape"}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := newScriptRun(t, "swarm.star", tc.argsJSON, nil, nil, nil)
			err := h.runErr()
			if err == nil || !strings.Contains(err.Error(), "forbidden path character") {
				t.Errorf("err = %v, want the check_name rejection", err)
			}
			if n := len(h.fake.calls); n != 0 {
				t.Errorf("path-escape id dispatched %d calls, want 0", n)
			}
		})
	}
}

// TestSwarmFlatReplay: the flat one-liner replays identically on resume.
func TestSwarmFlatReplay(t *testing.T) {
	t.Parallel()

	checkReplay(t, "swarm.star",
		`{"default_model": "opus", "default_effort": "high", "prompt": "Audit the auth module."}`,
		map[string]string{"task": "Auth audit.\n"})
}

// TestSwarmAllowFallback: task agent() calls opt into allow_fallback=True;
// the synthesizer call never does.
func TestSwarmAllowFallback(t *testing.T) {
	t.Parallel()
	h := newScriptRun(t, "swarm.star", swarmSynArgs(), swarmSynReports(), nil, nil)
	h.run()
	if n := len(h.fake.calls); n != 3 {
		t.Fatalf("want 3 agent calls (2 tasks + 1 synthesizer), got %d", n)
	}
	by := reviewByLabel(h.fake.calls)
	for _, label := range []string{"t1", "t2"} {
		c, ok := by[label]
		if !ok {
			t.Fatalf("no task call labeled %s", label)
		}
		if !c.Options.AllowFallback {
			t.Errorf("task call %q AllowFallback = false, want true (workhorse opt-in)", label)
		}
	}
	syn, ok := by["synthesize"]
	if !ok {
		t.Fatal("no synthesizer call labeled synthesize")
	}
	if syn.Options.AllowFallback {
		t.Errorf("synthesizer AllowFallback = true, want false (synthesis never opts in)")
	}
}

// TestSwarmCompletenessGate: the additive complete/incomplete_ids fields and
// the require_complete opt-in that skips the synthesizer on a partial fan-out.
func TestSwarmCompletenessGate(t *testing.T) {
	t.Parallel()

	t.Run("complete fan-out reports complete true", func(t *testing.T) {
		t.Parallel()
		h := newScriptRun(t, "swarm.star", swarmSynArgs(), swarmSynReports(), nil, nil)
		result := h.run()
		var out struct {
			Complete      bool     `json:"complete"`
			IncompleteIDs []string `json:"incomplete_ids"`
		}
		if err := json.Unmarshal(result, &out); err != nil {
			t.Fatalf("result %s: %v", result, err)
		}
		if !out.Complete || len(out.IncompleteIDs) != 0 {
			t.Errorf("complete=%v incomplete_ids=%v, want true and empty", out.Complete, out.IncompleteIDs)
		}
	})

	t.Run("partial fan-out with default require_complete still synthesizes", func(t *testing.T) {
		t.Parallel()
		reports := swarmSynReports()
		delete(reports, "t2") // t2 returns no canned report: the call fails
		h := newScriptRun(t, "swarm.star", swarmSynArgs(), reports,
			nil, map[string]engine.Status{"t2": engine.StatusFailed})
		result := h.run()
		var out struct {
			Tasks         []swarmTask     `json:"tasks"`
			Synthesis     json.RawMessage `json:"synthesis"`
			Complete      bool            `json:"complete"`
			IncompleteIDs []string        `json:"incomplete_ids"`
		}
		if err := json.Unmarshal(result, &out); err != nil {
			t.Fatalf("result %s: %v", result, err)
		}
		if out.Complete {
			t.Errorf("complete = true, want false for a partial fan-out")
		}
		if len(out.IncompleteIDs) != 1 || out.IncompleteIDs[0] != "t2" {
			t.Errorf("incomplete_ids = %v, want [t2]", out.IncompleteIDs)
		}
		if string(out.Synthesis) == "null" {
			t.Errorf("synthesis = null, want the synthesizer to still run with require_complete unset")
		}
	})

	t.Run("require_complete true skips synthesis on a partial fan-out", func(t *testing.T) {
		t.Parallel()
		argsJSON := strings.Replace(swarmSynArgs(), `"default_model": "opus",`,
			`"default_model": "opus", "require_complete": true,`, 1)
		reports := swarmSynReports()
		delete(reports, "t2")
		h := newScriptRun(t, "swarm.star", argsJSON, reports,
			nil, map[string]engine.Status{"t2": engine.StatusFailed})
		result := h.run()
		var out struct {
			Synthesis     json.RawMessage `json:"synthesis"`
			Complete      bool            `json:"complete"`
			IncompleteIDs []string        `json:"incomplete_ids"`
		}
		if err := json.Unmarshal(result, &out); err != nil {
			t.Fatalf("result %s: %v", result, err)
		}
		if out.Complete {
			t.Errorf("complete = true, want false")
		}
		if len(out.IncompleteIDs) != 1 || out.IncompleteIDs[0] != "t2" {
			t.Errorf("incomplete_ids = %v, want [t2]", out.IncompleteIDs)
		}
		if string(out.Synthesis) != "null" {
			t.Errorf("synthesis = %s, want null (require_complete skips the synthesizer)", out.Synthesis)
		}
		// The synthesizer call was never dispatched.
		for _, c := range h.fake.calls {
			if c.Options.Label == "synthesize" {
				t.Errorf("synthesizer dispatched despite require_complete on an incomplete fan-out")
			}
		}
	})

	t.Run("require_complete rejects a non-boolean value upfront", func(t *testing.T) {
		t.Parallel()
		argsJSON := strings.Replace(swarmSynArgs(), `"default_model": "opus",`,
			`"default_model": "opus", "require_complete": "yes",`, 1)
		h := newScriptRun(t, "swarm.star", argsJSON, nil, nil, nil)
		err := h.runErr()
		if err == nil || !strings.Contains(err.Error(), "require_complete must be a boolean") {
			t.Errorf("err = %v, want a require_complete boolean failure", err)
		}
		if n := len(h.fake.calls); n != 0 {
			t.Errorf("dispatched %d calls before the validation error, want 0", n)
		}
	})
}
