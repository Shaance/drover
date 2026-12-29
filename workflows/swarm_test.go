package workflows

import (
	"encoding/json"
	"reflect"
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
	// synthesis without a synthesizer, values the validated json blocks.
	want := `{"synthesis":null,"tasks":[` +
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
	checkReplay(t, "swarm.star", swarmSynArgs(), swarmSynReports())
}

// TestSwarmCustomPhaseMatchesPlan: a custom phase arg renames the declared
// plan's first stage to match, keeping synthesize? optional.
func TestSwarmCustomPhaseMatchesPlan(t *testing.T) {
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
