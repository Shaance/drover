package workflows

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/Shaance/drover/internal/engine"
)

// panelSchema is the decision schema the panel tests pass through args, in
// the exact compact sorted-key rendering agent() must receive as its schema
// option (starlark's json.encode sorts object keys).
const panelSchema = `{"properties":{"confidence":{"type":"integer"},"decision":{"type":"string"}},"required":["decision","confidence"],"type":"object"}`

// scriptRun runs one workflow script in a temp run dir against the fake
// executor and resolver shared with the council tests.
type scriptRun struct {
	t        *testing.T
	code     []byte
	name     string
	args     json.RawMessage
	cfg      engine.Config
	fake     *fakeExec
	progress *bytes.Buffer
}

func newScriptRun(t *testing.T, name, argsJSON string, reports, fixes map[string]string, statuses map[string]engine.Status) *scriptRun {
	t.Helper()
	code, err := os.ReadFile(name)
	if err != nil {
		t.Fatalf("reading %s: %v", name, err)
	}
	dir := t.TempDir()
	h := &scriptRun{t: t, code: code, name: name, args: json.RawMessage(argsJSON), progress: &bytes.Buffer{}}
	h.fake = &fakeExec{reports: reports, fixes: fixes, statuses: statuses}
	h.cfg = engine.Config{
		RunDir:       filepath.Join(dir, "run"),
		WorkDir:      filepath.Join(dir, "work"),
		Exec:         h.fake,
		Routes:       fakeResolver{},
		Progress:     h.progress,
		ModuleLookup: ModuleSource,
	}
	return h
}

func (h *scriptRun) run() json.RawMessage {
	h.t.Helper()
	result, err := engine.Run(context.Background(), h.cfg, h.code, h.name, h.args)
	if err != nil {
		h.t.Fatalf("run %s: %v", h.name, err)
	}
	return result
}

func (h *scriptRun) runErr() error {
	h.t.Helper()
	_, err := engine.Run(context.Background(), h.cfg, h.code, h.name, h.args)
	return err
}

// resume reruns the same run directory with a fresh executor.
func (h *scriptRun) resume() json.RawMessage {
	h.t.Helper()
	h.fake = &fakeExec{reports: h.fake.reports, fixes: h.fake.fixes, statuses: h.fake.statuses}
	h.cfg.Exec = h.fake
	return h.run()
}

func (h *scriptRun) artifact(t *testing.T, rel string) string {
	t.Helper()
	b, err := os.ReadFile(filepath.Join(h.cfg.WorkDir, filepath.FromSlash(rel)))
	if err != nil {
		t.Fatalf("artifact %s: %v", rel, err)
	}
	return string(b)
}

// callByLabel indexes the recorded executor calls by label; parallel dispatch
// order is racy, so tests must not assume call order.
func callByLabel(calls []engine.Call) map[string]engine.Call {
	byLabel := map[string]engine.Call{}
	for _, c := range calls {
		byLabel[c.Options.Label] = c
	}
	return byLabel
}

// checkReplay asserts the determinism contract for one scenario: two fresh
// runs return identical result bytes, and a resume of the first replays the
// journal with zero executor calls and identical bytes.
func checkReplay(t *testing.T, script, argsJSON string, reports map[string]string) {
	t.Helper()
	run := func() (json.RawMessage, *scriptRun) {
		h := newScriptRun(t, script, argsJSON, reports, nil, nil)
		return h.run(), h
	}
	result1, h1 := run()
	result2, _ := run()
	if !bytes.Equal(result1, result2) {
		t.Errorf("%s: two fresh runs differ:\n run1: %s\n run2: %s", script, result1, result2)
	}
	result3 := h1.resume()
	if n := len(h1.fake.calls); n != 0 {
		t.Errorf("%s: resume made %d executor calls, want 0", script, n)
	}
	if !bytes.Equal(result1, result3) {
		t.Errorf("%s: resume result differs:\n run1: %s\n resume: %s", script, result1, result3)
	}
}

// panelArgs is a three-member decision panel: two roles share the opus model
// under custom labels (artifact files are named by label), and the third
// member's label defaults to its model.
func panelArgs() string {
	return `{
		"prompt": "Decide: do we ship the retry policy change?",
		"artifact_dir": "panel-out",
		"schema": ` + panelSchema + `,
		"members": [
			{"model": "opus", "effort": "max", "role": "Decider", "label": "decider"},
			{"model": "opus", "effort": "high", "role": "Skeptic", "label": "skeptic"},
			{"model": "astra", "effort": "high", "role": "Advisor"}
		]
	}`
}

func panelReports() map[string]string {
	return map[string]string{
		"decider": "Looks good.\n\n```json\n{\"decision\": \"ship\", \"confidence\": 3}\n```\n",
		"skeptic": "Too risky.\n\n```json\n{\"decision\": \"hold\", \"confidence\": 2}\n```\n",
		"astra":   "Fine either way.\n\n```json\n{\"decision\": \"ship\", \"confidence\": 1}\n```\n",
	}
}

type panelMember struct {
	Model    string          `json:"model"`
	Label    string          `json:"label"`
	Status   string          `json:"status"`
	Artifact *string         `json:"artifact"`
	Value    json.RawMessage `json:"value"`
}

func decodePanel(t *testing.T, result json.RawMessage) []panelMember {
	t.Helper()
	var out struct {
		Members []panelMember `json:"members"`
	}
	if err := json.Unmarshal(result, &out); err != nil {
		t.Fatalf("result %s: %v", result, err)
	}
	return out.Members
}

// TestPanelMembers runs three parallel members with schema-validated JSON:
// exact result bytes and artifact files, schema pass-through, custom and
// default labels, and the default read-only contract in every prompt.
func TestPanelMembers(t *testing.T) {
	t.Parallel()

	reports := panelReports()
	h := newScriptRun(t, "panel.star", panelArgs(), reports, nil, nil)
	result := h.run()
	// Entries in member order with sorted keys; values are the validated json
	// blocks; artifacts are named by label, so two opus roles do not collide.
	want := `{"members":[` +
		`{"artifact":"panel-out/decider.md","label":"decider","model":"opus","status":"ok","value":{"confidence":3,"decision":"ship"}},` +
		`{"artifact":"panel-out/skeptic.md","label":"skeptic","model":"opus","status":"ok","value":{"confidence":2,"decision":"hold"}},` +
		`{"artifact":"panel-out/astra.md","label":"astra","model":"astra","status":"ok","value":{"confidence":1,"decision":"ship"}}` +
		`]}`
	if string(result) != want {
		t.Errorf("result bytes:\n got: %s\nwant: %s", result, want)
	}
	for _, label := range []string{"decider", "skeptic", "astra"} {
		if got := h.artifact(t, "panel-out/"+label+".md"); got != reports[label] {
			t.Errorf("artifact %s holds %q, want the member's final message", label, got)
		}
	}
	// One call per member, keyed by label; each carries the schema, the
	// label-derived artifact and the contract.
	if n := len(h.fake.calls); n != 3 {
		t.Fatalf("want 3 executor calls, got %d", n)
	}
	byLabel := callByLabel(h.fake.calls)
	for _, w := range []struct{ label, model, effort string }{
		{"decider", "opus", "max"},
		{"skeptic", "opus", "high"},
		{"astra", "astra", "high"},
	} {
		c, ok := byLabel[w.label]
		if !ok {
			t.Errorf("no executor call with label %q", w.label)
			continue
		}
		if c.Options.Model != w.model || c.Options.Effort != w.effort {
			t.Errorf("call %s: model %q effort %q", w.label, c.Options.Model, c.Options.Effort)
		}
		if string(c.Options.Schema) != panelSchema {
			t.Errorf("call %s: schema = %s, want the panel schema passed through", w.label, c.Options.Schema)
		}
		if c.Options.Artifact != "panel-out/"+w.label+".md" {
			t.Errorf("call %s: artifact %q", w.label, c.Options.Artifact)
		}
		for _, part := range []string{"Role: ", "Decide: do we ship the retry policy change?", "Read-only: do not edit any file"} {
			if !strings.Contains(c.Prompt, part) {
				t.Errorf("call %s: prompt misses %q", w.label, part)
			}
		}
	}
	if !strings.Contains(h.progress.String(), "phase: panel\n") {
		t.Errorf("progress %q misses the panel phase", h.progress.String())
	}
}

// TestPanelPartialFailure: a member whose call fails comes back None, so its
// entry is incomplete with a null value while the others stay ok.
func TestPanelPartialFailure(t *testing.T) {
	t.Parallel()

	argsJSON := `{
		"prompt": "Review the retry policy.",
		"schema": ` + panelSchema + `,
		"members": [
			{"model": "opus", "effort": "max", "role": "Decider"},
			{"model": "astra", "effort": "high", "role": "Skeptic"}
		]
	}`
	reports := map[string]string{
		"opus": "Looks good.\n\n```json\n{\"decision\": \"ship\", \"confidence\": 3}\n```\n",
	}
	statuses := map[string]engine.Status{"astra": engine.StatusFailed}
	h := newScriptRun(t, "panel.star", argsJSON, reports, nil, statuses)
	members := decodePanel(t, h.run())
	if len(members) != 2 {
		t.Fatalf("got %d members, want 2", len(members))
	}
	if members[0].Status != "ok" || members[0].Label != "opus" {
		t.Errorf("member 0: got %+v, want ok opus", members[0])
	}
	if members[1].Status != "incomplete" || string(members[1].Value) != "null" {
		t.Errorf("member 1: got status %q value %s, want incomplete with null value", members[1].Status, members[1].Value)
	}
	for i, m := range members {
		if m.Artifact != nil {
			t.Errorf("member %d: artifact %v, want null without artifact_dir", i, *m.Artifact)
		}
	}
}

// TestPanelNoSchema: with the schema omitted a member's value is its raw
// final-message text, brief_path is read in the checkout, a custom contract
// replaces the default, and no artifact is written without artifact_dir.
func TestPanelNoSchema(t *testing.T) {
	t.Parallel()

	argsJSON := `{
		"brief_path": "reviews/brief.md",
		"contract": "Answer in one paragraph.",
		"members": [
			{"model": "neon", "effort": "medium", "role": "Reader"}
		]
	}`
	reports := map[string]string{"neon": "Free-form analysis without any json block.\n"}
	h := newScriptRun(t, "panel.star", argsJSON, reports, nil, nil)
	members := decodePanel(t, h.run())
	if len(members) != 1 || members[0].Status != "ok" {
		t.Fatalf("members: %+v, want one ok member", members)
	}
	var text string
	if err := json.Unmarshal(members[0].Value, &text); err != nil || text != reports["neon"] {
		t.Errorf("value %s, want the raw report text %q", members[0].Value, reports["neon"])
	}
	if members[0].Artifact != nil {
		t.Errorf("artifact %v, want null without artifact_dir", *members[0].Artifact)
	}
	if n := len(h.fake.calls); n != 1 {
		t.Fatalf("want 1 executor call, got %d", n)
	}
	c := h.fake.calls[0]
	if c.Options.Schema != nil {
		t.Errorf("schema = %s, want none", c.Options.Schema)
	}
	for _, part := range []string{"Read the brief at reviews/brief.md in the checkout", "Answer in one paragraph."} {
		if !strings.Contains(c.Prompt, part) {
			t.Errorf("prompt misses %q", part)
		}
	}
	if strings.Contains(c.Prompt, "Read-only: do not edit any file") {
		t.Errorf("default contract applied although args.contract was given")
	}
}

// TestPanelMissingBrief: neither prompt nor brief_path fails the run cleanly
// before any dispatch.
func TestPanelMissingBrief(t *testing.T) {
	t.Parallel()

	h := newScriptRun(t, "panel.star", `{"members": [{"model": "opus", "effort": "max", "role": "Decider"}]}`, nil, nil, nil)
	err := h.runErr()
	if err == nil || !strings.Contains(err.Error(), "panel: args needs prompt or brief_path") {
		t.Errorf("err = %v, want the clean missing-brief failure", err)
	}
	if n := len(h.fake.calls); n != 0 {
		t.Errorf("missing brief dispatched %d calls, want 0", n)
	}
}

// TestPanelDuplicateArtifact: two members resolving to the same artifact
// path fail before any dispatch — parallel publication would otherwise be
// last-writer-wins on the shared file, and replay could republish both.
func TestPanelDuplicateArtifact(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct{ name, argsJSON, wantPath string }{
		{"same label", `{
			"prompt": "Decide.",
			"artifact_dir": "panel-out",
			"members": [
				{"model": "opus", "effort": "max", "role": "Decider", "label": "dup"},
				{"model": "astra", "effort": "high", "role": "Skeptic", "label": "dup"}
			]
		}`, "panel-out/dup.md"},
		{"same model without labels", `{
			"prompt": "Decide.",
			"artifact_dir": "panel-out",
			"members": [
				{"model": "opus", "effort": "max", "role": "Decider"},
				{"model": "opus", "effort": "high", "role": "Skeptic"}
			]
		}`, "panel-out/opus.md"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := newScriptRun(t, "panel.star", tc.argsJSON, nil, nil, nil)
			err := h.runErr()
			if err == nil || !strings.Contains(err.Error(), "duplicate artifact path "+tc.wantPath) {
				t.Errorf("err = %v, want the duplicate artifact failure naming %s", err, tc.wantPath)
			}
			if n := len(h.fake.calls); n != 0 {
				t.Errorf("duplicate artifact dispatched %d calls, want 0 (rejected before parallel)", n)
			}
		})
	}
}

// TestPanelMemberLabelPathEscape: a member label that could escape the
// artifact dir is rejected before any dispatch.
func TestPanelMemberLabelPathEscape(t *testing.T) {
	t.Parallel()

	h := newScriptRun(t, "panel.star", `{
		"prompt": "Decide.",
		"artifact_dir": "panel-out",
		"members": [
			{"model": "opus", "effort": "max", "role": "Decider", "label": "../escape"}
		]
	}`, nil, nil, nil)
	err := h.runErr()
	if err == nil || !strings.Contains(err.Error(), "forbidden path character") {
		t.Errorf("err = %v, want the check_name rejection", err)
	}
	if n := len(h.fake.calls); n != 0 {
		t.Errorf("path-escape label dispatched %d calls, want 0", n)
	}
}

// TestPanelReplay: two fresh runs and a resume of the first return identical
// result bytes, and the resume makes zero executor calls.
func TestPanelReplay(t *testing.T) {
	t.Parallel()

	checkReplay(t, "panel.star", panelArgs(), panelReports())
}

// planStages returns the stages of a run's declared plan([...]) read back
// from its progress.jsonl telemetry, failing when no plan event was emitted.
func planStages(t *testing.T, runDir string) []engine.PlanStage {
	t.Helper()
	events, err := engine.ReadProgress(runDir)
	if err != nil {
		t.Fatalf("reading progress.jsonl: %v", err)
	}
	for _, e := range events {
		if e.Type == engine.ProgressPlan {
			return e.Stages
		}
	}
	t.Fatalf("no plan event in %s", runDir)
	return nil
}

// TestPanelCustomPhaseMatchesPlan: a custom phase arg renames the declared
// plan's only stage to match the phase the run actually enters.
func TestPanelCustomPhaseMatchesPlan(t *testing.T) {
	t.Parallel()

	argsJSON := `{
		"phase": "council",
		"prompt": "Decide: do we ship the retry policy change?",
		"members": [
			{"model": "opus", "effort": "max", "role": "Decider"}
		]
	}`
	reports := map[string]string{"opus": "Ship it.\n"}
	h := newScriptRun(t, "panel.star", argsJSON, reports, nil, nil)
	h.run()
	want := []engine.PlanStage{{Name: "council"}}
	if got := planStages(t, h.cfg.RunDir); !reflect.DeepEqual(got, want) {
		t.Errorf("plan stages = %v, want %v", got, want)
	}
	if !strings.Contains(h.progress.String(), "phase: council\n") {
		t.Errorf("progress %q misses the custom phase", h.progress.String())
	}
}

// TestPanelNoAllowFallback: panel member calls never opt into allow_fallback;
// the opt-in is reserved for workhorse implement() and swarm task calls.
func TestPanelNoAllowFallback(t *testing.T) {
	t.Parallel()
	argsJSON := `{
		"prompt": "Decide: ship the retry policy?",
		"members": [
			{"model": "rev1", "effort": "high", "role": "Decider"},
			{"model": "rev2", "effort": "high", "role": "Critic"}
		]
	}`
	reports := map[string]string{"rev1": "Ship it.", "rev2": "Wait."}
	h := newScriptRun(t, "panel.star", argsJSON, reports, nil, nil)
	h.run()
	if n := len(h.fake.calls); n != 2 {
		t.Fatalf("want 2 member calls, got %d", n)
	}
	for _, c := range h.fake.calls {
		if c.Options.AllowFallback {
			t.Errorf("panel member %q AllowFallback = true, want false", c.Options.Label)
		}
	}
}
