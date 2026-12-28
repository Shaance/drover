// Package workflows tests the council workflow script (council.star) through
// engine.Run against a fake executor and resolver written here.
package workflows

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/Shaance/drover/internal/engine"
)

// schemaJSON is the exact compact, sorted-key rendering of the REVIEW schema
// that agent() must receive as its schema option; the backend's brief
// contract renders it into the prompt, so the script never embeds it (PD3).
const schemaJSON = `{"properties":{"counts":{"properties":{"p0":{"minimum":0,"type":"integer"},"p1":{"minimum":0,"type":"integer"},"p2":{"minimum":0,"type":"integer"}},"required":["p0","p1","p2"],"type":"object"},"findings":{"items":{"properties":{"id":{"type":"string"},"location":{"type":"string"},"severity":{"enum":["P0","P1","P2","P3"],"type":"string"},"summary":{"type":"string"}},"required":["id","location","severity","summary"],"type":"object"},"type":"array"},"verdict":{"enum":["approve","changes_requested","block","review_incomplete"],"type":"string"}},"required":["counts","findings","verdict"],"type":"object"}`

// checkSchemaJSON is the same independent rendering for the CHECK schema.
const checkSchemaJSON = `{"properties":{"evidence":{"type":"string"},"verdict":{"enum":["upheld","refuted","unverifiable"],"type":"string"}},"required":["evidence","verdict"],"type":"object"}`

// fakeExec answers Run and Correct from canned report texts keyed by call
// label and records every call, read after engine.Run returns. statuses
// optionally overrides the outcome per label, for workflows that must see a
// failed call come back as None; only constructor-backed statuses are
// produced, anything else is a fake configuration error.
type fakeExec struct {
	mu       sync.Mutex
	calls    []engine.Call
	corrects []engine.Call
	reports  map[string]string
	fixes    map[string]string
	statuses map[string]engine.Status
}

func (f *fakeExec) Run(_ context.Context, call engine.Call) (engine.Outcome, error) {
	f.mu.Lock()
	f.calls = append(f.calls, call)
	text, ok := f.reports[call.Options.Label]
	status, hasStatus := f.statuses[call.Options.Label]
	f.mu.Unlock()
	if hasStatus {
		switch status {
		case engine.StatusOK:
			return engine.OK("", "run-"+call.Options.Label), nil
		case engine.StatusFailed:
			return engine.Failed("", "run-"+call.Options.Label, ""), nil
		case engine.StatusUnresolved:
			return engine.Unresolved("", "run-"+call.Options.Label), nil
		}
		return engine.Outcome{}, fmt.Errorf("fakeExec: no outcome constructor for status %q", status)
	}
	if !ok {
		return engine.Outcome{}, fmt.Errorf("no canned report for label %q", call.Options.Label)
	}
	return engine.OK(text, "run-"+call.Options.Label), nil
}

func (f *fakeExec) Correct(_ context.Context, call engine.Call, prev engine.Outcome, _ string) (engine.Outcome, error) {
	f.mu.Lock()
	f.corrects = append(f.corrects, call)
	text, ok := f.fixes[call.Options.Label]
	f.mu.Unlock()
	if !ok {
		return engine.Outcome{}, fmt.Errorf("no canned correction for label %q", call.Options.Label)
	}
	return engine.OK(text, prev.RunRef), nil
}

// fakeResolver accepts every model and effort.
type fakeResolver struct{}

func (fakeResolver) Resolve(model, effort string) (engine.Route, error) {
	if model == "" {
		return engine.Route{}, fmt.Errorf("empty model")
	}
	return engine.Route{Executor: "fake", Model: model, Effort: effort}, nil
}

type member struct {
	Model  string `json:"model"`
	Effort string `json:"effort"`
	Role   string `json:"role"`
	Family string `json:"family"`
}

type councilArgs struct {
	Target      string   `json:"target"`
	Identity    string   `json:"identity"`
	ArtifactDir string   `json:"artifact_dir"`
	Contract    string   `json:"contract"`
	Members     []member `json:"members"`
}

func (a councilArgs) memberOf(model string) member {
	for _, m := range a.Members {
		if m.Model == model {
			return m
		}
	}
	return member{}
}

func readFixture(t *testing.T, name string) string {
	t.Helper()
	b, err := os.ReadFile(filepath.Join("..", "testdata", "council", name))
	if err != nil {
		t.Fatalf("fixture %s: %v", name, err)
	}
	return string(b)
}

func loadArgs(t *testing.T, fixture string) councilArgs {
	t.Helper()
	var a councilArgs
	if err := json.Unmarshal([]byte(readFixture(t, fixture)), &a); err != nil {
		t.Fatalf("args %s: %v", fixture, err)
	}
	return a
}

// harness runs council.star in a temp run dir and work dir.
type harness struct {
	t        *testing.T
	script   []byte
	args     []byte
	cfg      engine.Config
	fake     *fakeExec
	progress *bytes.Buffer
}

func newHarness(t *testing.T, argsFixture string, reports, fixes map[string]string) *harness {
	t.Helper()
	return newHarnessJSON(t, readFixture(t, argsFixture), reports, fixes)
}

func newHarnessJSON(t *testing.T, argsJSON string, reports, fixes map[string]string) *harness {
	t.Helper()
	script, err := os.ReadFile("council.star")
	if err != nil {
		t.Fatalf("reading council.star: %v", err)
	}
	dir := t.TempDir()
	h := &harness{t: t, script: script, args: []byte(argsJSON), progress: &bytes.Buffer{}}
	h.fake = &fakeExec{reports: reports, fixes: fixes}
	h.cfg = engine.Config{
		RunDir:   filepath.Join(dir, "run"),
		WorkDir:  filepath.Join(dir, "work"),
		Exec:     h.fake,
		Routes:   fakeResolver{},
		Progress: h.progress,
	}
	return h
}

func (h *harness) run() json.RawMessage {
	h.t.Helper()
	result, err := engine.Run(context.Background(), h.cfg, h.script, "council.star", h.args)
	if err != nil {
		h.t.Fatalf("run: %v", err)
	}
	return result
}

// resume reruns the same run directory with a fresh executor.
func (h *harness) resume() json.RawMessage {
	h.t.Helper()
	h.fake = &fakeExec{reports: h.fake.reports, fixes: h.fake.fixes, statuses: h.fake.statuses}
	h.cfg.Exec = h.fake
	return h.run()
}

func (h *harness) artifact(t *testing.T, a councilArgs, model string) string {
	t.Helper()
	b, err := os.ReadFile(filepath.Join(h.cfg.WorkDir, filepath.FromSlash(a.ArtifactDir), model+".md"))
	if err != nil {
		t.Fatalf("artifact %s: %v", model, err)
	}
	return string(b)
}

// expectedPrompt builds the member prompt from the brief's literals: five
// parts separated by blank lines, the last one the exact output rule. The
// rule carries the header lines only; the schema reaches the member through
// the backend's brief contract, not through the prompt (PD3).
func expectedPrompt(a councilArgs, role string) string {
	rule := "Drover saves your final message as your review artifact, so do not write any file. Your final message is the complete review. Its first three lines are exactly:\n" +
		"Identity: " + a.Identity + "\n" +
		"Verdict: <approve|changes_requested|block|review_incomplete>\n" +
		"Counts: P0=<n>, P1=<n>, P2=<n>"
	return strings.Join([]string{
		"You are a member of a multi-model review council.",
		"Role: " + role,
		"Target: " + a.Target,
		a.Contract,
		rule,
	}, "\n\n")
}

type findingData struct{ severity, location, summary string }

// checkCalls asserts the checker calls in the log: the exact label to checker
// model mapping, no checker sharing the author's family, and each check prompt
// giving the target, the finding and the file:line instruction.
func checkCalls(t *testing.T, a councilArgs, fake *fakeExec, want map[string]string, findings map[string]findingData) {
	t.Helper()
	got := map[string]string{}
	for _, c := range fake.calls {
		label := c.Options.Label
		if !strings.HasPrefix(label, "check:") {
			continue
		}
		got[label] = c.Options.Model
		parts := strings.Split(label, ":")
		if a.memberOf(parts[1]).Family == a.memberOf(c.Options.Model).Family {
			t.Errorf("%s: checker %s shares the author's family", label, c.Options.Model)
		}
		if c.Options.Effort != a.memberOf(c.Options.Model).Effort {
			t.Errorf("%s: checker effort = %q, want the member's fixture effort %q", label, c.Options.Effort, a.memberOf(c.Options.Model).Effort)
		}
		f := findings[parts[2]]
		for _, want := range []string{a.Target, f.severity, f.location, f.summary, "file:line"} {
			if !strings.Contains(c.Prompt, want) {
				t.Errorf("%s: prompt misses %q", label, want)
			}
		}
		if c.Options.Artifact != "" {
			t.Errorf("%s: checker call must not set an artifact", label)
		}
		if string(c.Options.Schema) != checkSchemaJSON {
			t.Errorf("%s: checker schema = %s, want the CHECK literal", label, c.Options.Schema)
		}
	}
	if !maps.Equal(got, want) {
		t.Errorf("checker mapping = %v, want %v", got, want)
	}
}

// threeFamilyReports are the canned replies for the args-three.json panel.
func threeFamilyReports(t *testing.T) map[string]string {
	return map[string]string{
		"opus":           readFixture(t, "report-opus.md"),
		"astra":          readFixture(t, "report-astra.md"),
		"neon":           readFixture(t, "report-neon.md"),
		"check:opus:F1":  readFixture(t, "check-opus-F1.md"),
		"check:opus:F2":  readFixture(t, "check-opus-F2.md"),
		"check:astra:F4": readFixture(t, "check-astra-F4.md"),
		"check:neon:F5":  readFixture(t, "check-neon-F5.md"),
	}
}

// TestCouncilPanel runs three members on three families: exact result and
// artifact bytes, exact member prompts, and the checker rotation.
func TestCouncilPanel(t *testing.T) {
	a := loadArgs(t, "args-three.json")
	reports := threeFamilyReports(t)
	h := newHarness(t, "args-three.json", reports, nil)
	result := h.run()
	if want := readFixture(t, "result-three.json"); string(result) != want {
		t.Errorf("result bytes:\n got: %s\nwant: %s", result, want)
	}
	for _, m := range a.Members {
		if got := h.artifact(t, a, m.Model); got != reports[m.Model] {
			t.Errorf("artifact %s holds %q, want the member's final message", m.Model, got)
		}
	}
	// The log holds the review calls first, then the check calls; every review
	// prompt is the exact five-part prompt with the output rule and identity.
	for i, c := range h.fake.calls {
		if i >= len(a.Members) {
			continue
		}
		m := a.memberOf(c.Options.Label)
		if c.Prompt != expectedPrompt(a, m.Role) {
			t.Errorf("prompt of %s:\n got: %q\nwant: %q", c.Options.Label, c.Prompt, expectedPrompt(a, m.Role))
		}
		if c.Options.Model != m.Model || c.Options.Effort != m.Effort || c.Options.Artifact != a.ArtifactDir+"/"+m.Model+".md" {
			t.Errorf("review call %s: model %q effort %q artifact %q", c.Options.Label, c.Options.Model, c.Options.Effort, c.Options.Artifact)
		}
		if string(c.Options.Schema) != schemaJSON {
			t.Errorf("review call %s: schema = %s, want the REVIEW literal", c.Options.Label, c.Options.Schema)
		}
	}
	if n := len(h.fake.calls); n != 7 {
		t.Errorf("want 7 executor calls (3 reviews + 4 checks), got %d", n)
	}
	checkCalls(t, a, h.fake, map[string]string{
		"check:opus:F1":  "astra",
		"check:opus:F2":  "neon",
		"check:astra:F4": "opus",
		"check:neon:F5":  "astra",
	}, map[string]findingData{
		"F1": {"P0", "src/payments/ledger.go:42", "Fee applied twice"},
		"F2": {"P1", "src/payments/ledger.go:87", "Missing refund path"},
		"F4": {"P1", "src/payments/ledger.go:95", "Refund query built by string concatenation"},
		"F5": {"P0", "src/payments/ledger.go:150", "Unbounded retry loop"},
	})
	p := h.progress.String()
	ir, ic := strings.Index(p, "phase: review\n"), strings.Index(p, "phase: check\n")
	if ir < 0 || ic < 0 || ir > ic {
		t.Errorf("progress %q misses the ordered review and check phases", p)
	}
}

// TestCouncilUnchecked runs a single-family panel: no member has another
// family, so every finding stays unchecked and no check call runs.
func TestCouncilUnchecked(t *testing.T) {
	a := loadArgs(t, "args-families.json")
	reports := map[string]string{
		"opus":  readFixture(t, "report-b-opus.md"),
		"astra": readFixture(t, "report-b-astra.md"),
		"neon":  readFixture(t, "report-b-neon.md"),
	}
	h := newHarness(t, "args-families.json", reports, nil)
	result := h.run()
	if want := readFixture(t, "result-families.json"); string(result) != want {
		t.Errorf("result bytes:\n got: %s\nwant: %s", result, want)
	}
	if n := len(h.fake.calls); n != len(a.Members) {
		t.Errorf("want %d executor calls (reviews only), got %d", len(a.Members), n)
	}
	if !strings.Contains(h.progress.String(), "phase: check\n") {
		t.Errorf("check phase not entered although args.check is true")
	}
}

// TestCouncilCorrections: with check disabled, a member whose first reply has
// an invalid json block and whose correction is valid ends ok; a member
// invalid twice ends review_incomplete with no verdict or counts.
func TestCouncilCorrections(t *testing.T) {
	a := loadArgs(t, "args-corrections.json")
	reports := map[string]string{
		"opus":  readFixture(t, "report-c-opus-invalid.md"),
		"astra": readFixture(t, "report-c-astra-invalid.md"),
	}
	fixes := map[string]string{
		"opus":  readFixture(t, "report-c-opus-fix.md"),
		"astra": readFixture(t, "report-c-astra-fix.md"),
	}
	h := newHarness(t, "args-corrections.json", reports, fixes)
	result := h.run()
	if want := readFixture(t, "result-corrections.json"); string(result) != want {
		t.Errorf("result bytes:\n got: %s\nwant: %s", result, want)
	}
	var corrected []string
	for _, c := range h.fake.corrects {
		corrected = append(corrected, c.Options.Label)
	}
	slices.Sort(corrected)
	if !slices.Equal(corrected, []string{"astra", "opus"}) {
		t.Errorf("corrections = %v, want one per member", corrected)
	}
	// Artifacts hold the first turn plus the appended correction, exactly.
	for _, m := range a.Members {
		want := reports[m.Model] + "\n\n" + fixes[m.Model]
		if got := h.artifact(t, a, m.Model); got != want {
			t.Errorf("artifact %s holds %q, want %q", m.Model, got, want)
		}
	}
	if strings.Contains(h.progress.String(), "phase: check") {
		t.Errorf("check phase ran although args.check is false")
	}
}

// TestCouncilDeterminism: two fresh runs and a resume of the first return
// identical result bytes, and the resume makes zero executor calls.
func TestCouncilDeterminism(t *testing.T) {
	reports := threeFamilyReports(t)
	run := func() (json.RawMessage, *harness) {
		h := newHarness(t, "args-three.json", reports, nil)
		return h.run(), h
	}
	result1, h1 := run()
	result2, _ := run()
	if !bytes.Equal(result1, result2) {
		t.Errorf("two fresh runs differ:\n run1: %s\n run2: %s", result1, result2)
	}
	result3 := h1.resume()
	if n := len(h1.fake.calls); n != 0 {
		t.Errorf("resume made %d executor calls, want 0", n)
	}
	if n := len(h1.fake.corrects); n != 0 {
		t.Errorf("resume made %d corrections, want 0", n)
	}
	if !bytes.Equal(result1, result3) {
		t.Errorf("resume result differs:\n run1: %s\n resume: %s", result1, result3)
	}
}

// TestCouncilPromptContract (PD3+N1): the member prompt carries the exact
// Identity: header line and the optional Base:/Preset: context lines, embeds
// no raw copy of the JSON schema, and agent() still receives schema=REVIEW
// so the backend's brief contract stays the single schema source.
func TestCouncilPromptContract(t *testing.T) {
	argsJSON := `{
		"target": "src/payments/ledger.go",
		"identity": "0123456789abcdef0123456789abcdef01234567",
		"artifact_dir": ".vibe-council/round-1",
		"contract": "Review contract.",
		"base": "main",
		"preset": "council-reviewers",
		"check": false,
		"members": [
			{"model": "opus", "effort": "max", "role": "Correctness reviewer", "family": "anthropic"},
			{"model": "astra", "effort": "high", "role": "Security reviewer", "family": "openai"}
		]
	}`
	reports := map[string]string{
		"opus":  readFixture(t, "report-b-opus.md"),
		"astra": readFixture(t, "report-b-astra.md"),
	}
	h := newHarnessJSON(t, argsJSON, reports, nil)
	h.run()
	if n := len(h.fake.calls); n != 2 {
		t.Fatalf("want 2 executor calls (reviews only), got %d", n)
	}
	for _, c := range h.fake.calls {
		for _, want := range []string{
			"\nIdentity: 0123456789abcdef0123456789abcdef01234567\n",
			"\nBase: main\n",
			"\nPreset: council-reviewers\n",
		} {
			if !strings.Contains(c.Prompt, want) {
				t.Errorf("%s: prompt misses %q", c.Options.Label, want)
			}
		}
		if strings.Contains(c.Prompt, schemaJSON) {
			t.Errorf("%s: prompt still embeds the raw REVIEW schema (PD3)", c.Options.Label)
		}
		if string(c.Options.Schema) != schemaJSON {
			t.Errorf("%s: agent() schema = %s, want the REVIEW literal", c.Options.Label, c.Options.Schema)
		}
	}
}
