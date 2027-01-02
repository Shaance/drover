// Package workflows tests the council workflow script (council.star) through
// engine.Run against a fake executor and resolver written here.
package workflows

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"

	"github.com/Shaance/drover/internal/engine"
)

// schemaJSON is the exact compact, sorted-key rendering of the REVIEW schema
// that agent() must receive as its schema option; the backend's brief
// contract renders it into the prompt, so the script never embeds it (PD3).
const schemaJSON = `{"properties":{"counts":{"properties":{"p0":{"minimum":0,"type":"integer"},"p1":{"minimum":0,"type":"integer"},"p2":{"minimum":0,"type":"integer"}},"required":["p0","p1","p2"],"type":"object"},"findings":{"items":{"properties":{"blocking":{"type":"boolean"},"id":{"type":"string"},"location":{"type":"string"},"severity":{"enum":["P0","P1","P2","P3"],"type":"string"},"summary":{"type":"string"}},"required":["blocking","id","location","severity","summary"],"type":"object"},"type":"array"},"verdict":{"enum":["approve","changes_requested","block","review_incomplete"],"type":"string"}},"required":["counts","findings","verdict"],"type":"object"}`

// rubric is the exact severity/blocking rubric text the member prompt carries.
const rubric = "Severity and blocking rubric (set blocking on every finding):\n" +
	"P0: always blocking (critical correctness, security, data loss, core break).\n" +
	"P1 blocking=true: real correctness bug, security/isolation hole, data loss/corruption, race/deadlock, or broken external/persisted contract reachable from a production caller.\n" +
	"P1 blocking=false: rare/defensive edge case or non-critical polish; logged to backlog, does not block moving forward.\n" +
	"P2/P3: always blocking=false (backlog only, never checked)."

const testIdentity = "0123456789abcdef0123456789abcdef01234567"

// batchSchemaJSON is the hand-derived compact sorted-key rendering of the
// per-batch check schema for one chunk of cids: exact minItems/maxItems and
// an enum over the chunk's workflow keys.
func batchSchemaJSON(cids ...string) string {
	quoted := make([]string, len(cids))
	for i, c := range cids {
		quoted[i] = strconv.Quote(c)
	}
	n := strconv.Itoa(len(cids))
	return `{"properties":{"results":{"items":{"properties":{"blocking":{"type":"boolean"},"evidence":{"type":"string"},"id":{"enum":[` + strings.Join(quoted, ",") + `],"type":"string"},"verdict":{"enum":["upheld","refuted","unverifiable"],"type":"string"}},"required":["blocking","evidence","id","verdict"],"type":"object"},"maxItems":` + n + `,"minItems":` + n + `,"type":"array"}},"required":["results"],"type":"object"}`
}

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
		case engine.StatusSchemaNull, engine.StatusVerifyFailed:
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

// ---- canned-data builders -------------------------------------------------

func memberJSON(model, effort, role, family string) string {
	if family == "" {
		return fmt.Sprintf(`{"model": %q, "effort": %q, "role": %q}`, model, effort, role)
	}
	return fmt.Sprintf(`{"model": %q, "effort": %q, "role": %q, "family": %q}`, model, effort, role, family)
}

// argsJSON builds council args; extra carries optional keys like
// `, "check": false` or `, "artifact_dir": ".vibe-council/r1"`.
func argsJSON(target, extra string, members ...string) string {
	return `{"target": ` + strconv.Quote(target) + `, "identity": "` + testIdentity + `", "contract": "Review contract.", "members": [` + strings.Join(members, ", ") + `]` + extra + `}`
}

func findingJSON(id, severity, location, summary string, blocking bool) string {
	return fmt.Sprintf(`{"id": %q, "severity": %q, "location": %q, "summary": %q, "blocking": %t}`, id, severity, location, summary, blocking)
}

// reviewReport builds a member's final message: the N1 three-line header plus
// one fenced json block matching REVIEW.
func reviewReport(verdict string, p0, p1, p2 int, findings ...string) string {
	return fmt.Sprintf("Identity: %s\nVerdict: %s\nCounts: P0=%d, P1=%d, P2=%d\n\nReview prose.\n\n```json\n{\"verdict\": %q, \"counts\": {\"p0\": %d, \"p1\": %d, \"p2\": %d}, \"findings\": [%s]}\n```\n",
		testIdentity, verdict, p0, p1, p2, verdict, p0, p1, p2, strings.Join(findings, ", "))
}

func checkResultJSON(id, verdict string, blocking bool, evidence string) string {
	return fmt.Sprintf(`{"id": %q, "verdict": %q, "blocking": %t, "evidence": %q}`, id, verdict, blocking, evidence)
}

// checkReport builds a checker batch's reply: one fenced json block whose
// results array matches the per-batch schema.
func checkReport(results ...string) string {
	return "```json\n{\"results\": [" + strings.Join(results, ", ") + "]}\n```\n"
}

// ---- result decoding -------------------------------------------------------

type checkRec struct {
	By       string `json:"by"`
	Verdict  string `json:"verdict"`
	Blocking bool   `json:"blocking"`
	Evidence string `json:"evidence"`
}

type findingEntry struct {
	Author   string     `json:"author"`
	ID       string     `json:"id"`
	CID      string     `json:"cid"`
	Severity string     `json:"severity"`
	Location string     `json:"location"`
	Summary  string     `json:"summary"`
	Blocking bool       `json:"blocking"`
	Checks   []checkRec `json:"checks"`
	Check    *checkRec  `json:"check"`
	Survives bool       `json:"survives"`
	Gate     string     `json:"gate"`
}

type memberEntry struct {
	Model      string         `json:"model"`
	Status     string         `json:"status"`
	Verdict    string         `json:"verdict"`
	Counts     map[string]int `json:"counts"`
	Consistent bool           `json:"consistent"`
	Artifact   *string        `json:"artifact"`
}

type gateInfo struct {
	Status    string   `json:"status"`
	Blocking  []string `json:"blocking"`
	Backlog   []string `json:"backlog"`
	Refuted   []string `json:"refuted"`
	Unchecked []string `json:"unchecked"`
}

type councilResult struct {
	Members  []memberEntry  `json:"members"`
	Findings []findingEntry `json:"findings"`
	Gate     gateInfo       `json:"gate"`
}

func decodeResult(t *testing.T, raw json.RawMessage) councilResult {
	t.Helper()
	var r councilResult
	if err := json.Unmarshal(raw, &r); err != nil {
		t.Fatalf("decoding result: %v\n%s", err, raw)
	}
	return r
}

// ---- harness ---------------------------------------------------------------

// harness runs council.star in a temp run dir and work dir.
type harness struct {
	t        *testing.T
	script   []byte
	args     []byte
	cfg      engine.Config
	fake     *fakeExec
	progress *bytes.Buffer
}

func newHarness(t *testing.T, argsJSON string, reports, fixes map[string]string, statuses map[string]engine.Status) *harness {
	t.Helper()
	script, err := os.ReadFile("council.star")
	if err != nil {
		t.Fatalf("reading council.star: %v", err)
	}
	dir := t.TempDir()
	h := &harness{t: t, script: script, args: []byte(argsJSON), progress: &bytes.Buffer{}}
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

func (h *harness) run() json.RawMessage {
	h.t.Helper()
	result, err := engine.Run(context.Background(), h.cfg, h.script, "council.star", h.args)
	if err != nil {
		h.t.Fatalf("run: %v", err)
	}
	return result
}

func (h *harness) runErr() error {
	h.t.Helper()
	_, err := engine.Run(context.Background(), h.cfg, h.script, "council.star", h.args)
	return err
}

// resume reruns the same run directory with a fresh executor.
func (h *harness) resume() json.RawMessage {
	h.t.Helper()
	h.fake = &fakeExec{reports: h.fake.reports, fixes: h.fake.fixes, statuses: h.fake.statuses}
	h.cfg.Exec = h.fake
	return h.run()
}

func (h *harness) artifact(t *testing.T, dir, model string) string {
	t.Helper()
	b, err := os.ReadFile(filepath.Join(h.cfg.WorkDir, filepath.FromSlash(dir), model+".md"))
	if err != nil {
		t.Fatalf("artifact %s: %v", model, err)
	}
	return string(b)
}

// callsByLabel indexes the recorded executor calls by label; calls inside one
// parallel frame complete in nondeterministic order, so tests must not rely on
// slice order within a frame.
func (h *harness) callsByLabel() map[string]engine.Call {
	out := map[string]engine.Call{}
	for _, c := range h.fake.calls {
		out[c.Options.Label] = c
	}
	return out
}

func (h *harness) checkCallCount() int {
	n := 0
	for _, c := range h.fake.calls {
		if strings.HasPrefix(c.Options.Label, "check:") {
			n++
		}
	}
	return n
}

// expectedReviewPrompt rebuilds the member prompt from the brief's literals:
// seven parts separated by blank lines, the rubric, the no-full-suite-rerun
// rule and the exact N1 output rule.
func expectedReviewPrompt(target, role, contract, base, preset string) string {
	tgt := "Target: " + target
	if base != "" {
		tgt += "\nBase: " + base
	}
	if preset != "" {
		tgt += "\nPreset: " + preset
	}
	rule := "Drover saves your final message as your review artifact, so do not write any file. Your final message is the complete review. Its first three lines are exactly:\n" +
		"Identity: " + testIdentity + "\n" +
		"Verdict: <approve|changes_requested|block|review_incomplete>\n" +
		"Counts: P0=<n>, P1=<n>, P2=<n>"
	return strings.Join([]string{
		"You are a member of a multi-model review council.",
		"Role: " + role,
		tgt,
		contract,
		rubric,
		"Do not re-run the full test suite when a verification receipt is attached; only <5s probes and targeted single-test repros are acceptable.",
		"When all your findings are non-blocking, your verdict must be approve.",
		rule,
	}, "\n\n")
}

// assertCheckCall verifies one checker batch call: exact model/effort, no
// artifact, the per-batch schema, and a prompt carrying the target, every cid
// line and the file:line instruction.
func assertCheckCall(t *testing.T, c engine.Call, model, effort string, cids []string, lines []string, target string) {
	t.Helper()
	if c.Options.Model != model || c.Options.Effort != effort {
		t.Errorf("%s: model %q effort %q, want %q/%q", c.Options.Label, c.Options.Model, c.Options.Effort, model, effort)
	}
	if c.Options.Artifact != "" {
		t.Errorf("%s: checker call must not set an artifact", c.Options.Label)
	}
	if string(c.Options.Schema) != batchSchemaJSON(cids...) {
		t.Errorf("%s: schema = %s, want %s", c.Options.Label, c.Options.Schema, batchSchemaJSON(cids...))
	}
	for _, want := range append([]string{target, "file:line"}, lines...) {
		if !strings.Contains(c.Prompt, want) {
			t.Errorf("%s: prompt misses %q", c.Options.Label, want)
		}
	}
}

// ---- panel fixture (shared by the panel and determinism tests) -------------

const panelTarget = "src/payments/ledger.go: correctness and security"
const panelContract = "Review contract line one.\nReview contract line two."

func councilPanelArgs() string {
	return `{"target": ` + strconv.Quote(panelTarget) + `, "identity": "` + testIdentity + `", "artifact_dir": ".vibe-council/round-1", "contract": "Review contract line one.\nReview contract line two.", "members": [` +
		memberJSON("opus", "max", "Correctness reviewer", "anthropic") + `, ` +
		memberJSON("astra", "high", "Security reviewer", "openai") + `, ` +
		memberJSON("neon", "medium", "Performance reviewer", "google") + `], "check": true}`
}

func councilPanelReports() map[string]string {
	return map[string]string{
		"opus": reviewReport("changes_requested", 1, 1, 1,
			findingJSON("F1", "P0", "src/payments/ledger.go:42", "Fee applied twice", true),
			findingJSON("F2", "P1", "src/payments/ledger.go:87", "Missing refund path", true),
			findingJSON("F3", "P2", "src/payments/ledger.go:120", "Unclear entry naming", false)),
		"astra": reviewReport("changes_requested", 0, 1, 0,
			findingJSON("F4", "P1", "src/payments/ledger.go:95", "Refund query built by string concatenation", true)),
		"neon": reviewReport("block", 1, 0, 0,
			findingJSON("F5", "P0", "src/payments/ledger.go:150", "Unbounded retry loop", true)),
		"check:opus:b1": checkReport(
			checkResultJSON("C4", "upheld", true, "ev-opus-C4"),
			checkResultJSON("C5", "refuted", false, "ev-opus-C5")),
		"check:astra:b1": checkReport(
			checkResultJSON("C1", "refuted", false, "ev-astra-C1"),
			checkResultJSON("C2", "upheld", true, "ev-astra-C2"),
			checkResultJSON("C5", "refuted", false, "ev-astra-C5")),
		"check:neon:b1": checkReport(
			checkResultJSON("C1", "upheld", true, "ev-neon-C1")),
	}
}

// TestCouncilPanel runs three members on three families: exact member
// prompts, artifacts and schemas, the balanced batched checker assignment
// (P0 double-checked across two other families, blocking P1s round-robin by
// smallest queue), and the full gate result.
func TestCouncilPanel(t *testing.T) {
	t.Parallel()

	reports := councilPanelReports()
	h := newHarness(t, councilPanelArgs(), reports, nil, nil)
	res := decodeResult(t, h.run())

	if n := len(h.fake.calls); n != 6 {
		t.Fatalf("want 6 executor calls (3 reviews + 3 checker batches), got %d", n)
	}
	calls := h.callsByLabel()
	roles := map[string]string{"opus": "Correctness reviewer", "astra": "Security reviewer", "neon": "Performance reviewer"}
	efforts := map[string]string{"opus": "max", "astra": "high", "neon": "medium"}
	for _, m := range []string{"opus", "astra", "neon"} {
		c := calls[m]
		if c.Prompt != expectedReviewPrompt(panelTarget, roles[m], panelContract, "", "") {
			t.Errorf("prompt of %s:\n got: %q\nwant: %q", m, c.Prompt, expectedReviewPrompt(panelTarget, roles[m], panelContract, "", ""))
		}
		if c.Options.Model != m || c.Options.Effort != efforts[m] || c.Options.Artifact != ".vibe-council/round-1/"+m+".md" {
			t.Errorf("review call %s: model %q effort %q artifact %q", m, c.Options.Model, c.Options.Effort, c.Options.Artifact)
		}
		if string(c.Options.Schema) != schemaJSON {
			t.Errorf("review call %s: schema = %s, want the REVIEW literal", m, c.Options.Schema)
		}
		if got := h.artifact(t, ".vibe-council/round-1", m); got != reports[m] {
			t.Errorf("artifact %s holds %q, want the member's final message", m, got)
		}
	}
	// Balanced assignment, computed by hand from the roster order
	// (opus, astra, neon) and smallest-queue picks:
	//   C1 (P0, opus)   -> astra + neon (two distinct other families)
	//   C2 (P1, opus)   -> astra (queue tie broken by roster order)
	//   C4 (P1, astra)  -> opus
	//   C5 (P0, neon)   -> opus + astra
	assertCheckCall(t, calls["check:opus:b1"], "opus", "max", []string{"C4", "C5"}, []string{
		"- C4 (P1 at src/payments/ledger.go:95): Refund query built by string concatenation",
		"- C5 (P0 at src/payments/ledger.go:150): Unbounded retry loop",
	}, panelTarget)
	assertCheckCall(t, calls["check:astra:b1"], "astra", "high", []string{"C1", "C2", "C5"}, []string{
		"- C1 (P0 at src/payments/ledger.go:42): Fee applied twice",
		"- C2 (P1 at src/payments/ledger.go:87): Missing refund path",
		"- C5 (P0 at src/payments/ledger.go:150): Unbounded retry loop",
	}, panelTarget)
	assertCheckCall(t, calls["check:neon:b1"], "neon", "medium", []string{"C1"}, []string{
		"- C1 (P0 at src/payments/ledger.go:42): Fee applied twice",
	}, panelTarget)
	// No checker shares the author's family.
	family := map[string]string{"opus": "anthropic", "astra": "openai", "neon": "google"}
	authorOf := map[string]string{"C1": "opus", "C2": "opus", "C3": "opus", "C4": "astra", "C5": "neon"}
	batchCIDs := map[string][]string{"check:opus:b1": {"C4", "C5"}, "check:astra:b1": {"C1", "C2", "C5"}, "check:neon:b1": {"C1"}}
	for label, cids := range batchCIDs {
		for _, cid := range cids {
			if family[calls[label].Options.Model] == family[authorOf[cid]] {
				t.Errorf("%s: checker %s shares the author's family for %s", label, calls[label].Options.Model, cid)
			}
		}
	}

	// Members.
	if len(res.Members) != 3 {
		t.Fatalf("want 3 member entries, got %d", len(res.Members))
	}
	wantVerdicts := []string{"changes_requested", "changes_requested", "block"}
	for i, m := range res.Members {
		if m.Status != "ok" || m.Verdict != wantVerdicts[i] {
			t.Errorf("member %d: status %q verdict %q", i, m.Status, m.Verdict)
		}
		if m.Artifact == nil || *m.Artifact != ".vibe-council/round-1/"+m.Model+".md" {
			t.Errorf("member %s: artifact %v", m.Model, m.Artifact)
		}
	}

	// Findings, in roster order with workflow cids C1..C5.
	if len(res.Findings) != 5 {
		t.Fatalf("want 5 findings, got %d", len(res.Findings))
	}
	f := res.Findings
	if f[0].CID != "C1" || f[0].ID != "F1" || f[0].Author != "opus" || f[0].Severity != "P0" || !f[0].Blocking {
		t.Errorf("finding 0: %+v", f[0])
	}
	// C1: P0 double-checked, split verdict (refuted + upheld) keeps it blocking.
	wantC1 := []checkRec{{By: "astra", Verdict: "refuted", Blocking: false, Evidence: "ev-astra-C1"}, {By: "neon", Verdict: "upheld", Blocking: true, Evidence: "ev-neon-C1"}}
	if !slices.Equal(f[0].Checks, wantC1) || f[0].Check != nil || !f[0].Survives || f[0].Gate != "block" {
		t.Errorf("C1: checks %+v check %+v survives %v gate %q", f[0].Checks, f[0].Check, f[0].Survives, f[0].Gate)
	}
	// C2: blocking P1 upheld with blocking=true stays blocking; single check
	// keeps the backwards-compatible check field.
	wantC2 := checkRec{By: "astra", Verdict: "upheld", Blocking: true, Evidence: "ev-astra-C2"}
	if len(f[1].Checks) != 1 || f[1].Checks[0] != wantC2 || f[1].Check == nil || *f[1].Check != wantC2 || f[1].Gate != "block" {
		t.Errorf("C2: checks %+v check %+v gate %q", f[1].Checks, f[1].Check, f[1].Gate)
	}
	// C3: P2 is never checked and always backlogs.
	if f[2].CID != "C3" || f[2].Severity != "P2" || len(f[2].Checks) != 0 || f[2].Check != nil || f[2].Gate != "backlog" {
		t.Errorf("C3: %+v", f[2])
	}
	// C4: blocking P1 upheld by opus.
	if f[3].CID != "C4" || f[3].Author != "astra" || len(f[3].Checks) != 1 || f[3].Checks[0].By != "opus" || f[3].Gate != "block" {
		t.Errorf("C4: %+v", f[3])
	}
	// C5: P0 refuted by BOTH assigned checkers is retired.
	wantC5 := []checkRec{{By: "opus", Verdict: "refuted", Blocking: false, Evidence: "ev-opus-C5"}, {By: "astra", Verdict: "refuted", Blocking: false, Evidence: "ev-astra-C5"}}
	if !slices.Equal(f[4].Checks, wantC5) || f[4].Survives || f[4].Gate != "refuted" {
		t.Errorf("C5: checks %+v survives %v gate %q", f[4].Checks, f[4].Survives, f[4].Gate)
	}

	// Gate.
	g := res.Gate
	if g.Status != "block" || !slices.Equal(g.Blocking, []string{"C1", "C2", "C4"}) || !slices.Equal(g.Backlog, []string{"C3"}) || !slices.Equal(g.Refuted, []string{"C5"}) || len(g.Unchecked) != 0 {
		t.Errorf("gate = %+v", g)
	}
	p := h.progress.String()
	ir, ic := strings.Index(p, "phase: review\n"), strings.Index(p, "phase: check\n")
	if ir < 0 || ic < 0 || ir > ic {
		t.Errorf("progress %q misses the ordered review and check phases", p)
	}
}

// TestCouncilDefaults covers the safe defaults: an omitted check key defaults
// to true, an omitted artifact_dir passes no artifact option and records
// artifact null, and a member family omitted from args is inferred from the
// model prefix (two claude-* models share one family, so only the gpt model
// is an eligible checker).
func TestCouncilDefaults(t *testing.T) {
	t.Parallel()

	t.Run("omitted check and artifact_dir with inferred families", func(t *testing.T) {
		args := argsJSON("src/a.go", "",
			memberJSON("claude-opus-4", "max", "Reviewer", ""),
			memberJSON("claude-sonnet-4", "high", "Reviewer", ""),
			memberJSON("gpt-astra-1", "high", "Reviewer", ""))
		reports := map[string]string{
			"claude-opus-4":        reviewReport("changes_requested", 0, 1, 0, findingJSON("F1", "P1", "src/a.go:10", "Bug one", true)),
			"claude-sonnet-4":      reviewReport("approve", 0, 0, 0),
			"gpt-astra-1":          reviewReport("approve", 0, 0, 0),
			"check:gpt-astra-1:b1": checkReport(checkResultJSON("C1", "upheld", true, "ev1")),
		}
		h := newHarness(t, args, reports, nil, nil)
		res := decodeResult(t, h.run())
		if n := len(h.fake.calls); n != 4 {
			t.Fatalf("want 4 executor calls (3 reviews + 1 checker batch), got %d", n)
		}
		for _, c := range h.fake.calls {
			if !strings.HasPrefix(c.Options.Label, "check:") && c.Options.Artifact != "" {
				t.Errorf("review call %s set artifact %q although artifact_dir is omitted", c.Options.Label, c.Options.Artifact)
			}
		}
		// Only gpt-astra-1 is cross-family: the two claude models inferred the
		// same anthropic family, so claude-sonnet-4 was not eligible.
		c := h.callsByLabel()["check:gpt-astra-1:b1"]
		if c.Options.Model == "" {
			t.Fatalf("no checker batch for gpt-astra-1; calls: %v", h.callsByLabel())
		}
		assertCheckCall(t, c, "gpt-astra-1", "high", []string{"C1"}, []string{"- C1 (P1 at src/a.go:10): Bug one"}, "src/a.go")
		for _, m := range res.Members {
			if m.Artifact != nil {
				t.Errorf("member %s: artifact %v, want null when artifact_dir is omitted", m.Model, *m.Artifact)
			}
		}
		if len(res.Findings) != 1 || res.Findings[0].Gate != "block" || res.Gate.Status != "block" || !slices.Equal(res.Gate.Blocking, []string{"C1"}) {
			t.Errorf("result = %+v", res)
		}
	})
	t.Run("explicit check false skips the check phase", func(t *testing.T) {
		args := argsJSON("src/a.go", `, "check": false`,
			memberJSON("opus", "max", "Reviewer", "anthropic"),
			memberJSON("astra", "high", "Reviewer", "openai"))
		reports := map[string]string{
			"opus":  reviewReport("changes_requested", 0, 1, 0, findingJSON("F1", "P1", "src/a.go:10", "Bug one", true)),
			"astra": reviewReport("approve", 0, 0, 0),
		}
		h := newHarness(t, args, reports, nil, nil)
		res := decodeResult(t, h.run())
		if n := len(h.fake.calls); n != 2 {
			t.Fatalf("want 2 executor calls (reviews only), got %d", n)
		}
		if strings.Contains(h.progress.String(), "phase: check") {
			t.Errorf("check phase ran although check is false")
		}
		// Unchecked blocking P1 keeps the author's blocking flag.
		if res.Findings[0].Gate != "block" || res.Gate.Status != "block" || len(res.Findings[0].Checks) != 0 {
			t.Errorf("result = %+v", res)
		}
	})
	t.Run("non-bool check is rejected upfront", func(t *testing.T) {
		args := argsJSON("src/a.go", `, "check": "yes"`, memberJSON("opus", "max", "Reviewer", "anthropic"))
		h := newHarness(t, args, nil, nil, nil)
		err := h.runErr()
		if err == nil || !strings.Contains(err.Error(), "council: args.check must be a boolean") {
			t.Errorf("err = %v, want the non-bool check failure", err)
		}
		if n := len(h.fake.calls); n != 0 {
			t.Errorf("invalid check dispatched %d calls, want 0", n)
		}
	})
}

// TestCouncilBatchedBlockingP1s proves batching: six blocking P1 findings
// from two authors collapse into TWO checker calls (one per checker), and the
// workflow cids C1..C6 stay distinct although both authors reused the ids
// F1..F3.
func TestCouncilBatchedBlockingP1s(t *testing.T) {
	t.Parallel()

	args := argsJSON("src/a.go", "",
		memberJSON("opus", "max", "Reviewer", "anthropic"),
		memberJSON("astra", "high", "Reviewer", "openai"))
	reports := map[string]string{
		"opus": reviewReport("changes_requested", 0, 3, 0,
			findingJSON("F1", "P1", "src/a.go:1", "Bug A", true),
			findingJSON("F2", "P1", "src/a.go:2", "Bug B", true),
			findingJSON("F3", "P1", "src/a.go:3", "Bug C", true)),
		"astra": reviewReport("changes_requested", 0, 3, 0,
			findingJSON("F1", "P1", "src/a.go:4", "Bug D", true),
			findingJSON("F2", "P1", "src/a.go:5", "Bug E", true),
			findingJSON("F3", "P1", "src/a.go:6", "Bug F", true)),
		"check:opus:b1": checkReport(
			checkResultJSON("C4", "upheld", true, "ev4"),
			checkResultJSON("C5", "upheld", true, "ev5"),
			checkResultJSON("C6", "upheld", true, "ev6")),
		"check:astra:b1": checkReport(
			checkResultJSON("C1", "upheld", true, "ev1"),
			checkResultJSON("C2", "upheld", true, "ev2"),
			checkResultJSON("C3", "upheld", true, "ev3")),
	}
	h := newHarness(t, args, reports, nil, nil)
	res := decodeResult(t, h.run())
	if n := len(h.fake.calls); n != 4 {
		t.Fatalf("want 4 executor calls (2 reviews + 2 checker batches, not 6), got %d", n)
	}
	if n := h.checkCallCount(); n != 2 {
		t.Fatalf("want 2 checker calls, got %d", n)
	}
	calls := h.callsByLabel()
	assertCheckCall(t, calls["check:opus:b1"], "opus", "max", []string{"C4", "C5", "C6"}, []string{
		"- C4 (P1 at src/a.go:4): Bug D", "- C5 (P1 at src/a.go:5): Bug E", "- C6 (P1 at src/a.go:6): Bug F",
	}, "src/a.go")
	assertCheckCall(t, calls["check:astra:b1"], "astra", "high", []string{"C1", "C2", "C3"}, []string{
		"- C1 (P1 at src/a.go:1): Bug A", "- C2 (P1 at src/a.go:2): Bug B", "- C3 (P1 at src/a.go:3): Bug C",
	}, "src/a.go")
	if len(res.Findings) != 6 {
		t.Fatalf("want 6 findings, got %d", len(res.Findings))
	}
	// Colliding author ids survive next to unique workflow cids.
	if res.Findings[0].ID != "F1" || res.Findings[0].CID != "C1" || res.Findings[0].Author != "opus" {
		t.Errorf("finding 0: %+v", res.Findings[0])
	}
	if res.Findings[3].ID != "F1" || res.Findings[3].CID != "C4" || res.Findings[3].Author != "astra" {
		t.Errorf("finding 3: %+v", res.Findings[3])
	}
	for i, f := range res.Findings {
		wantBy := "astra"
		if i >= 3 {
			wantBy = "opus"
		}
		if len(f.Checks) != 1 || f.Checks[0].By != wantBy || f.Gate != "block" {
			t.Errorf("finding %d: checks %+v gate %q", i, f.Checks, f.Gate)
		}
	}
	if res.Gate.Status != "block" || !slices.Equal(res.Gate.Blocking, []string{"C1", "C2", "C3", "C4", "C5", "C6"}) {
		t.Errorf("gate = %+v", res.Gate)
	}
}

// TestCouncilBatchChunking proves check_batch_size splits one checker's queue
// into labelled chunks, and that a non-positive or non-int size fails upfront.
func TestCouncilBatchChunking(t *testing.T) {
	t.Parallel()

	args := argsJSON("src/a.go", `, "check_batch_size": 2`,
		memberJSON("opus", "max", "Reviewer", "anthropic"),
		memberJSON("astra", "high", "Reviewer", "openai"))
	reports := map[string]string{
		"opus": reviewReport("changes_requested", 0, 5, 0,
			findingJSON("F1", "P1", "src/a.go:1", "Bug A", true),
			findingJSON("F2", "P1", "src/a.go:2", "Bug B", true),
			findingJSON("F3", "P1", "src/a.go:3", "Bug C", true),
			findingJSON("F4", "P1", "src/a.go:4", "Bug D", true),
			findingJSON("F5", "P1", "src/a.go:5", "Bug E", true)),
		"astra":          reviewReport("approve", 0, 0, 0),
		"check:astra:b1": checkReport(checkResultJSON("C1", "upheld", true, "ev1"), checkResultJSON("C2", "upheld", true, "ev2")),
		"check:astra:b2": checkReport(checkResultJSON("C3", "upheld", true, "ev3"), checkResultJSON("C4", "upheld", true, "ev4")),
		"check:astra:b3": checkReport(checkResultJSON("C5", "upheld", true, "ev5")),
	}
	h := newHarness(t, args, reports, nil, nil)
	res := decodeResult(t, h.run())
	if n := len(h.fake.calls); n != 5 {
		t.Fatalf("want 5 executor calls (2 reviews + 3 chunks), got %d", n)
	}
	calls := h.callsByLabel()
	assertCheckCall(t, calls["check:astra:b1"], "astra", "high", []string{"C1", "C2"}, []string{"- C1 (P1 at src/a.go:1): Bug A", "- C2 (P1 at src/a.go:2): Bug B"}, "src/a.go")
	assertCheckCall(t, calls["check:astra:b2"], "astra", "high", []string{"C3", "C4"}, []string{"- C3 (P1 at src/a.go:3): Bug C", "- C4 (P1 at src/a.go:4): Bug D"}, "src/a.go")
	assertCheckCall(t, calls["check:astra:b3"], "astra", "high", []string{"C5"}, []string{"- C5 (P1 at src/a.go:5): Bug E"}, "src/a.go")
	if !slices.Equal(res.Gate.Blocking, []string{"C1", "C2", "C3", "C4", "C5"}) || res.Gate.Status != "block" {
		t.Errorf("gate = %+v", res.Gate)
	}
	for _, bad := range []string{`0`, `-1`, `"2"`, `2.5`, `1001`} {
		t.Run("batch_size "+bad, func(t *testing.T) {
			h := newHarness(t, argsJSON("src/a.go", `, "check_batch_size": `+bad, memberJSON("opus", "max", "Reviewer", "anthropic")), nil, nil, nil)
			err := h.runErr()
			if err == nil || !strings.Contains(err.Error(), "council: args.check_batch_size must be a positive integer") {
				t.Errorf("err = %v, want the batch-size failure", err)
			}
			if n := len(h.fake.calls); n != 0 {
				t.Errorf("invalid batch size dispatched %d calls, want 0", n)
			}
		})
	}
}

// TestCouncilP0DoubleVerification proves the P0 rule on a three-family panel:
// a split verdict (one refuted, one upheld) keeps the P0 blocking, while two
// refutations retire it.
func TestCouncilP0DoubleVerification(t *testing.T) {
	t.Parallel()

	args := argsJSON("src/a.go", "",
		memberJSON("opus", "max", "Reviewer", "anthropic"),
		memberJSON("astra", "high", "Reviewer", "openai"),
		memberJSON("neon", "medium", "Reviewer", "google"))
	base := map[string]string{
		"opus":  reviewReport("block", 1, 0, 0, findingJSON("F1", "P0", "src/a.go:1", "Critical bug", true)),
		"astra": reviewReport("approve", 0, 0, 0),
		"neon":  reviewReport("approve", 0, 0, 0),
	}
	t.Run("split verdict keeps the P0 blocking", func(t *testing.T) {
		reports := map[string]string{
			"opus": base["opus"], "astra": base["astra"], "neon": base["neon"],
			"check:astra:b1": checkReport(checkResultJSON("C1", "refuted", false, "evA")),
			"check:neon:b1":  checkReport(checkResultJSON("C1", "upheld", true, "evN")),
		}
		h := newHarness(t, args, reports, nil, nil)
		res := decodeResult(t, h.run())
		if n := h.checkCallCount(); n != 2 {
			t.Fatalf("want 2 checker calls (P0 double-verification), got %d", n)
		}
		f := res.Findings[0]
		want := []checkRec{{By: "astra", Verdict: "refuted", Blocking: false, Evidence: "evA"}, {By: "neon", Verdict: "upheld", Blocking: true, Evidence: "evN"}}
		if !slices.Equal(f.Checks, want) || !f.Survives || f.Gate != "block" || f.Check != nil {
			t.Errorf("P0: checks %+v survives %v gate %q", f.Checks, f.Survives, f.Gate)
		}
		if res.Gate.Status != "block" || !slices.Equal(res.Gate.Blocking, []string{"C1"}) || len(res.Gate.Refuted) != 0 {
			t.Errorf("gate = %+v", res.Gate)
		}
	})
	t.Run("two refutations retire the P0", func(t *testing.T) {
		reports := map[string]string{
			"opus": base["opus"], "astra": base["astra"], "neon": base["neon"],
			"check:astra:b1": checkReport(checkResultJSON("C1", "refuted", false, "evA")),
			"check:neon:b1":  checkReport(checkResultJSON("C1", "refuted", false, "evN")),
		}
		h := newHarness(t, args, reports, nil, nil)
		res := decodeResult(t, h.run())
		f := res.Findings[0]
		if f.Survives || f.Gate != "refuted" {
			t.Errorf("P0: survives %v gate %q, want refuted", f.Survives, f.Gate)
		}
		if res.Gate.Status != "pass" || len(res.Gate.Blocking) != 0 || !slices.Equal(res.Gate.Refuted, []string{"C1"}) {
			t.Errorf("gate = %+v", res.Gate)
		}
	})
}

// TestCouncilP0NeedsTwoPeerRefutations: on a two-family panel only one peer
// family is eligible to check a P0, and one peer never clears a critical
// finding, so the P0 stays blocking without going unchecked.
func TestCouncilP0NeedsTwoPeerRefutations(t *testing.T) {
	t.Parallel()

	reports := map[string]string{
		"opus":           reviewReport("block", 1, 0, 0, findingJSON("F1", "P0", "src/a.go:1", "Critical bug", true)),
		"astra":          reviewReport("approve", 0, 0, 0),
		"check:astra:b1": checkReport(checkResultJSON("C1", "refuted", false, "ev1")),
	}
	args := argsJSON("src/a.go", "", memberJSON("opus", "max", "Reviewer", "anthropic"), memberJSON("astra", "high", "Reviewer", "openai"))
	h := newHarness(t, args, reports, nil, nil)
	res := decodeResult(t, h.run())
	if n := h.checkCallCount(); n != 1 {
		t.Fatalf("two-family panel dispatched %d P0 checker calls, want 1", n)
	}
	f := res.Findings[0]
	if !f.Survives || f.Gate != "block" {
		t.Errorf("P0 with one peer refutation: survives %v gate %q, want survives + block", f.Survives, f.Gate)
	}
	if res.Gate.Status != "block" || !slices.Equal(res.Gate.Blocking, []string{"C1"}) || len(res.Gate.Unchecked) != 0 {
		t.Errorf("gate = %+v, want block with [C1] and no unchecked", res.Gate)
	}
}

// TestCouncilBlockingRubric proves the blocking rubric end to end: a
// non-blocking P1 goes straight to the backlog unchecked, a checker can
// downgrade an upheld P1 to the backlog, and check_all_p1 opts non-blocking
// P1s into checking.
func TestCouncilBlockingRubric(t *testing.T) {
	t.Parallel()

	members := []string{
		memberJSON("opus", "max", "Reviewer", "anthropic"),
		memberJSON("astra", "high", "Reviewer", "openai"),
	}
	t.Run("non-blocking P1 backlogs unchecked", func(t *testing.T) {
		// approve with only a backlogged P1 is consistent: the corrected
		// _consistent counts blocking findings (P0, or P1 with blocking=true).
		reports := map[string]string{
			"opus":  reviewReport("approve", 0, 1, 0, findingJSON("F1", "P1", "src/a.go:1", "Rare edge case", false)),
			"astra": reviewReport("approve", 0, 0, 0),
		}
		h := newHarness(t, argsJSON("src/a.go", "", members...), reports, nil, nil)
		res := decodeResult(t, h.run())
		if n := h.checkCallCount(); n != 0 {
			t.Fatalf("non-blocking P1 dispatched %d checker calls, want 0", n)
		}
		f := res.Findings[0]
		if f.Gate != "backlog" || !f.Survives || len(f.Checks) != 0 {
			t.Errorf("finding: %+v", f)
		}
		if res.Gate.Status != "pass" || !slices.Equal(res.Gate.Backlog, []string{"C1"}) || len(res.Gate.Blocking) != 0 || len(res.Gate.Unchecked) != 0 {
			t.Errorf("gate = %+v", res.Gate)
		}
	})
	t.Run("checker downgrades an upheld P1 to backlog", func(t *testing.T) {
		reports := map[string]string{
			"opus":           reviewReport("changes_requested", 0, 1, 0, findingJSON("F1", "P1", "src/a.go:1", "Real but minor bug", true)),
			"astra":          reviewReport("approve", 0, 0, 0),
			"check:astra:b1": checkReport(checkResultJSON("C1", "upheld", false, "ev1")),
		}
		h := newHarness(t, argsJSON("src/a.go", "", members...), reports, nil, nil)
		res := decodeResult(t, h.run())
		f := res.Findings[0]
		want := checkRec{By: "astra", Verdict: "upheld", Blocking: false, Evidence: "ev1"}
		if len(f.Checks) != 1 || f.Checks[0] != want || f.Check == nil || *f.Check != want || f.Gate != "backlog" || !f.Survives {
			t.Errorf("finding: %+v", f)
		}
		if res.Gate.Status != "pass" || !slices.Equal(res.Gate.Backlog, []string{"C1"}) || len(res.Gate.Blocking) != 0 {
			t.Errorf("gate = %+v", res.Gate)
		}
	})
	t.Run("check_all_p1 opts non-blocking P1s into checking", func(t *testing.T) {
		reports := map[string]string{
			"opus":           reviewReport("approve", 0, 1, 0, findingJSON("F1", "P1", "src/a.go:1", "Rare edge case", false)),
			"astra":          reviewReport("approve", 0, 0, 0),
			"check:astra:b1": checkReport(checkResultJSON("C1", "upheld", false, "ev1")),
		}
		h := newHarness(t, argsJSON("src/a.go", `, "check_all_p1": true`, members...), reports, nil, nil)
		res := decodeResult(t, h.run())
		if n := h.checkCallCount(); n != 1 {
			t.Fatalf("check_all_p1 dispatched %d checker calls, want 1", n)
		}
		if res.Findings[0].Gate != "backlog" || res.Gate.Status != "pass" || !slices.Equal(res.Gate.Backlog, []string{"C1"}) {
			t.Errorf("result = %+v", res)
		}
	})
}

// TestCouncilFailClosed proves the duplicate/missing-id guard and the None
// checker response keep findings unchecked and blocking, with gate status
// incomplete, instead of silently dropping them.
func TestCouncilFailClosed(t *testing.T) {
	t.Parallel()

	members := []string{
		memberJSON("opus", "max", "Reviewer", "anthropic"),
		memberJSON("astra", "high", "Reviewer", "openai"),
	}
	t.Run("duplicate id in one batch", func(t *testing.T) {
		reports := map[string]string{
			"opus": reviewReport("changes_requested", 0, 2, 0,
				findingJSON("F1", "P1", "src/a.go:1", "Bug A", true),
				findingJSON("F2", "P1", "src/a.go:2", "Bug B", true)),
			"astra": reviewReport("approve", 0, 0, 0),
			// Schema-valid (two results, ids inside the enum) but C1 repeats
			// and C2 is missing: the Starlark guard must fail closed.
			"check:astra:b1": checkReport(
				checkResultJSON("C1", "upheld", true, "ev1"),
				checkResultJSON("C1", "refuted", false, "ev2")),
		}
		h := newHarness(t, argsJSON("src/a.go", "", members...), reports, nil, nil)
		res := decodeResult(t, h.run())
		for i, f := range res.Findings {
			if len(f.Checks) != 0 || f.Check != nil || f.Gate != "block" {
				t.Errorf("finding %d: checks %+v gate %q, want unchecked+blocking", i, f.Checks, f.Gate)
			}
		}
		if res.Gate.Status != "incomplete" || !slices.Equal(res.Gate.Unchecked, []string{"C1", "C2"}) || !slices.Equal(res.Gate.Blocking, []string{"C1", "C2"}) {
			t.Errorf("gate = %+v", res.Gate)
		}
	})
	t.Run("None checker response", func(t *testing.T) {
		reports := map[string]string{
			"opus":  reviewReport("changes_requested", 0, 1, 0, findingJSON("F1", "P1", "src/a.go:1", "Bug A", true)),
			"astra": reviewReport("approve", 0, 0, 0),
		}
		statuses := map[string]engine.Status{"check:astra:b1": engine.StatusFailed}
		h := newHarness(t, argsJSON("src/a.go", "", members...), reports, nil, statuses)
		res := decodeResult(t, h.run())
		f := res.Findings[0]
		if len(f.Checks) != 0 || f.Gate != "block" {
			t.Errorf("finding: %+v, want unchecked+blocking", f)
		}
		if res.Gate.Status != "incomplete" || !slices.Equal(res.Gate.Unchecked, []string{"C1"}) || !slices.Equal(res.Gate.Blocking, []string{"C1"}) {
			t.Errorf("gate = %+v", res.Gate)
		}
	})
}

// TestCouncilDeterminism: two fresh runs and a resume of the first return
// identical result bytes, and the resume makes zero executor calls (journal
// replay covers the batched checker calls too).
func TestCouncilDeterminism(t *testing.T) {
	t.Parallel()

	reports := councilPanelReports()
	run := func() (json.RawMessage, *harness) {
		h := newHarness(t, councilPanelArgs(), reports, nil, nil)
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
// Identity: header line, the rubric and the optional Base:/Preset: context
// lines, embeds no raw copy of the JSON schema, and agent() still receives
// schema=REVIEW so the backend's brief contract stays the single schema
// source.
func TestCouncilPromptContract(t *testing.T) {
	t.Parallel()

	args := `{"target": "src/payments/ledger.go", "identity": "` + testIdentity + `", "artifact_dir": ".vibe-council/round-1", "contract": "Review contract.", "base": "main", "preset": "council-reviewers", "check": false, "members": [` +
		memberJSON("opus", "max", "Correctness reviewer", "anthropic") + `, ` +
		memberJSON("astra", "high", "Security reviewer", "openai") + `]}`
	reports := map[string]string{
		"opus":  reviewReport("approve", 0, 0, 0),
		"astra": reviewReport("approve", 0, 0, 0),
	}
	h := newHarness(t, args, reports, nil, nil)
	h.run()
	if n := len(h.fake.calls); n != 2 {
		t.Fatalf("want 2 executor calls (reviews only), got %d", n)
	}
	roles := map[string]string{"opus": "Correctness reviewer", "astra": "Security reviewer"}
	for _, c := range h.fake.calls {
		want := expectedReviewPrompt("src/payments/ledger.go", roles[c.Options.Label], "Review contract.", "main", "council-reviewers")
		if c.Prompt != want {
			t.Errorf("%s: prompt:\n got: %q\nwant: %q", c.Options.Label, c.Prompt, want)
		}
		for _, part := range []string{"\nIdentity: " + testIdentity + "\n", "\nBase: main\n", "\nPreset: council-reviewers\n", "P0: always blocking"} {
			if !strings.Contains(c.Prompt, part) {
				t.Errorf("%s: prompt misses %q", c.Options.Label, part)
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

// TestCouncilSingleFamily runs a panel where no member has another family:
// no checker call runs, the check phase is still entered, and the findings
// keep blocking without making the gate incomplete (no eligible family
// existed).
func TestCouncilSingleFamily(t *testing.T) {
	t.Parallel()

	args := `{"target": "src/payments/ledger.go", "identity": "` + testIdentity + `", "artifact_dir": ".vibe-council/round-2", "contract": "Review contract.", "members": [` +
		memberJSON("opus", "max", "Reviewer", "anthropic") + `, ` +
		memberJSON("astra", "high", "Reviewer", "anthropic") + `, ` +
		memberJSON("neon", "medium", "Reviewer", "anthropic") + `], "check": true}`
	reports := map[string]string{
		"opus":  reviewReport("changes_requested", 1, 0, 0, findingJSON("B1", "P0", "src/payments/ledger.go:42", "Fee applied twice", true)),
		"astra": reviewReport("changes_requested", 0, 1, 0, findingJSON("B2", "P1", "src/payments/ledger.go:87", "Missing refund path", true)),
		"neon":  reviewReport("block", 1, 0, 0, findingJSON("B3", "P0", "src/payments/ledger.go:150", "Unbounded retry loop", true)),
	}
	h := newHarness(t, args, reports, nil, nil)
	res := decodeResult(t, h.run())
	if n := len(h.fake.calls); n != 3 {
		t.Fatalf("want 3 executor calls (reviews only), got %d", n)
	}
	if !strings.Contains(h.progress.String(), "phase: check\n") {
		t.Errorf("check phase not entered although check is true")
	}
	for i, f := range res.Findings {
		if len(f.Checks) != 0 || f.Check != nil || !f.Survives || f.Gate != "block" {
			t.Errorf("finding %d: %+v, want unchecked+blocking", i, f)
		}
	}
	if res.Gate.Status != "block" || !slices.Equal(res.Gate.Blocking, []string{"C1", "C2", "C3"}) || len(res.Gate.Unchecked) != 0 {
		t.Errorf("gate = %+v, want block without incomplete", res.Gate)
	}
	for _, m := range []string{"opus", "astra", "neon"} {
		if got := h.artifact(t, ".vibe-council/round-2", m); got != reports[m] {
			t.Errorf("artifact %s holds %q, want the member's final message", m, got)
		}
	}
}

// TestCouncilCorrections: with check disabled, a member whose first reply has
// an invalid json block and whose correction is valid ends ok; a member
// invalid twice ends review_incomplete and makes the gate incomplete.
func TestCouncilCorrections(t *testing.T) {
	t.Parallel()

	args := `{"target": "src/payments/ledger.go", "identity": "` + testIdentity + `", "artifact_dir": ".vibe-council/round-3", "contract": "Review contract.", "members": [` +
		memberJSON("opus", "max", "Reviewer", "anthropic") + `, ` +
		memberJSON("astra", "high", "Reviewer", "openai") + `], "check": false}`
	opusInvalid := "Identity: " + testIdentity + "\nVerdict: approve\nCounts: P0=0, P1=0, P2=0\n\n```json\n{\"verdict\": \"approve\", \"counts\": {\"p0\": 0, \"p1\": 0, \"p2\": 0}, \"findings\": []\n```\n"
	opusFix := "Corrected block, with the one nit I found.\n\n```json\n{\"verdict\": \"approve\", \"counts\": {\"p0\": 0, \"p1\": 0, \"p2\": 1}, \"findings\": [" + findingJSON("N1", "P2", "src/payments/ledger.go:200", "Comment drift", false) + "]}\n```\n"
	astraInvalid := "Identity: " + testIdentity + "\nVerdict: block\nCounts: P0=1, P1=0, P2=0\n\n```json\n{\"verdict\": \"block\", \"counts\": {\"p0\": 1, \"p1\": 0, \"p2\": 0,}, \"findings\": []}\n```\n"
	astraFix := "I still cannot produce a valid block for this review.\n"
	reports := map[string]string{"opus": opusInvalid, "astra": astraInvalid}
	fixes := map[string]string{"opus": opusFix, "astra": astraFix}
	h := newHarness(t, args, reports, fixes, nil)
	res := decodeResult(t, h.run())
	var corrected []string
	for _, c := range h.fake.corrects {
		corrected = append(corrected, c.Options.Label)
	}
	slices.Sort(corrected)
	if !slices.Equal(corrected, []string{"astra", "opus"}) {
		t.Errorf("corrections = %v, want one per member", corrected)
	}
	if len(res.Members) != 2 || res.Members[0].Status != "ok" || res.Members[0].Verdict != "approve" {
		t.Errorf("members = %+v", res.Members)
	}
	if res.Members[1].Status != "review_incomplete" || res.Members[1].Verdict != "" {
		t.Errorf("member astra = %+v, want review_incomplete without verdict", res.Members[1])
	}
	// Artifacts hold the first turn plus the appended correction, exactly.
	for m, want := range map[string]string{"opus": opusInvalid + "\n\n" + opusFix, "astra": astraInvalid + "\n\n" + astraFix} {
		if got := h.artifact(t, ".vibe-council/round-3", m); got != want {
			t.Errorf("artifact %s holds %q, want %q", m, got, want)
		}
	}
	if strings.Contains(h.progress.String(), "phase: check") {
		t.Errorf("check phase ran although check is false")
	}
	if len(res.Findings) != 1 || res.Findings[0].ID != "N1" || res.Findings[0].CID != "C1" || res.Findings[0].Gate != "backlog" {
		t.Errorf("findings = %+v", res.Findings)
	}
	if res.Gate.Status != "incomplete" || !slices.Equal(res.Gate.Backlog, []string{"C1"}) {
		t.Errorf("gate = %+v, want incomplete with the P2 backlogged", res.Gate)
	}
}

// TestCouncilValidation proves every upfront validation fails before any
// agent() dispatch.
func TestCouncilValidation(t *testing.T) {
	t.Parallel()

	valid := memberJSON("opus", "max", "Reviewer", "anthropic")
	cases := []struct {
		name string
		args string
		want string
	}{
		{"missing target", `{"identity": "` + testIdentity + `", "contract": "x", "members": [` + valid + `]}`, "non-empty target"},
		{"missing contract", `{"target": "t", "identity": "` + testIdentity + `", "members": [` + valid + `]}`, "non-empty contract"},
		{"missing identity", `{"target": "t", "contract": "x", "members": [` + valid + `]}`, "non-empty identity"},
		{"missing members", `{"target": "t", "identity": "` + testIdentity + `", "contract": "x"}`, "non-empty members"},
		{"empty members", `{"target": "t", "identity": "` + testIdentity + `", "contract": "x", "members": []}`, "non-empty members"},
		{"duplicate model", argsJSON("t", "", valid, valid), "duplicate member model opus"},
		{"member missing role", argsJSON("t", "", `{"model": "opus", "effort": "max"}`), "every member needs model, effort and role"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			h := newHarness(t, tc.args, nil, nil, nil)
			err := h.runErr()
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Errorf("err = %v, want it to contain %q", err, tc.want)
			}
			if n := len(h.fake.calls); n != 0 {
				t.Errorf("invalid args dispatched %d calls, want 0 (rejected upfront)", n)
			}
		})
	}
}

// TestCouncilContradictoryReview (C1): a member whose reported verdict and
// counts contradict its actual findings records consistent: false and forces
// the gate to incomplete, never pass.
func TestCouncilContradictoryReview(t *testing.T) {
	t.Parallel()

	members := []string{
		memberJSON("opus", "max", "Reviewer", "anthropic"),
		memberJSON("astra", "high", "Reviewer", "openai"),
	}
	t.Run("block verdict with empty findings", func(t *testing.T) {
		reports := map[string]string{
			"opus":  reviewReport("block", 1, 0, 0),
			"astra": reviewReport("approve", 0, 0, 0),
		}
		h := newHarness(t, argsJSON("src/a.go", `, "check": false`, members...), reports, nil, nil)
		res := decodeResult(t, h.run())
		if res.Gate.Status != "incomplete" {
			t.Errorf("gate status %q, want incomplete", res.Gate.Status)
		}
		if res.Members[0].Consistent || !res.Members[1].Consistent {
			t.Errorf("members %+v, want opus inconsistent and astra consistent", res.Members)
		}
	})
	t.Run("count mismatch", func(t *testing.T) {
		reports := map[string]string{
			"opus":  reviewReport("approve", 0, 0, 0, findingJSON("F1", "P2", "src/a.go:1", "Nit", false)),
			"astra": reviewReport("approve", 0, 0, 0),
		}
		h := newHarness(t, argsJSON("src/a.go", `, "check": false`, members...), reports, nil, nil)
		res := decodeResult(t, h.run())
		if res.Gate.Status != "incomplete" {
			t.Errorf("gate status %q, want incomplete", res.Gate.Status)
		}
		if res.Members[0].Consistent {
			t.Errorf("opus counts p2=0 against one P2 finding must be inconsistent: %+v", res.Members[0])
		}
	})
	t.Run("approve with a P0 finding", func(t *testing.T) {
		reports := map[string]string{
			"opus":  reviewReport("approve", 1, 0, 0, findingJSON("F1", "P0", "src/a.go:1", "Critical", true)),
			"astra": reviewReport("approve", 0, 0, 0),
		}
		h := newHarness(t, argsJSON("src/a.go", `, "check": false`, members...), reports, nil, nil)
		res := decodeResult(t, h.run())
		if res.Gate.Status != "incomplete" {
			t.Errorf("gate status %q, want incomplete", res.Gate.Status)
		}
		if res.Members[0].Consistent {
			t.Errorf("opus approve against a P0 finding must be inconsistent: %+v", res.Members[0])
		}
	})
}

// TestCouncilCheckMode proves the check_mode arg: "p0_only" cross-checks only
// P0 findings (blocking P1s stay blocking without a check wave), "off" skips
// the check phase entirely, an unknown value fails upfront, and check=false
// combined with check_mode != "off" fails upfront.
func TestCouncilCheckMode(t *testing.T) {
	t.Parallel()

	members := []string{
		memberJSON("opus", "max", "Reviewer", "anthropic"),
		memberJSON("astra", "high", "Reviewer", "openai"),
		memberJSON("neon", "medium", "Reviewer", "google"),
	}
	t.Run("p0_only checks only P0 findings", func(t *testing.T) {
		reports := map[string]string{
			"opus": reviewReport("changes_requested", 1, 1, 0,
				findingJSON("F1", "P0", "src/a.go:1", "Critical bug", true),
				findingJSON("F2", "P1", "src/a.go:2", "Blocking P1", true)),
			"astra": reviewReport("approve", 0, 0, 0),
			"neon":  reviewReport("approve", 0, 0, 0),
			// Only the P0 (C1) gets checked; the blocking P1 (C2) is not.
			"check:astra:b1": checkReport(checkResultJSON("C1", "upheld", true, "evA")),
			"check:neon:b1":  checkReport(checkResultJSON("C1", "upheld", true, "evN")),
		}
		h := newHarness(t, argsJSON("src/a.go", `, "check_mode": "p0_only"`, members...), reports, nil, nil)
		res := decodeResult(t, h.run())
		// 3 reviews + 2 checker batches (P0 double-check); the P1 gets no checker.
		if n := len(h.fake.calls); n != 5 {
			t.Fatalf("want 5 executor calls (3 reviews + 2 P0 checkers), got %d", n)
		}
		if n := h.checkCallCount(); n != 2 {
			t.Fatalf("want 2 checker calls (P0 only), got %d", n)
		}
		// C1 (P0): checked by two other families, upheld by both, stays blocking.
		// C2 (blocking P1): NOT checked, stays blocking per the author's flag.
		if len(res.Findings) != 2 {
			t.Fatalf("want 2 findings, got %d", len(res.Findings))
		}
		if res.Findings[0].CID != "C1" || len(res.Findings[0].Checks) != 2 || res.Findings[0].Gate != "block" {
			t.Errorf("C1: %+v, want 2 checks and gate=block", res.Findings[0])
		}
		if res.Findings[1].CID != "C2" || len(res.Findings[1].Checks) != 0 || res.Findings[1].Gate != "block" {
			t.Errorf("C2: %+v, want 0 checks and gate=block (unchecked blocking P1)", res.Findings[1])
		}
		if res.Gate.Status != "block" || !slices.Equal(res.Gate.Blocking, []string{"C1", "C2"}) || len(res.Gate.Unchecked) != 0 {
			t.Errorf("gate = %+v, want block with [C1 C2] and no unchecked", res.Gate)
		}
	})
	t.Run("p0_only with only blocking P1s dispatches zero checkers", func(t *testing.T) {
		reports := map[string]string{
			"opus":  reviewReport("changes_requested", 0, 1, 0, findingJSON("F1", "P1", "src/a.go:1", "Blocking P1", true)),
			"astra": reviewReport("approve", 0, 0, 0),
			"neon":  reviewReport("approve", 0, 0, 0),
		}
		h := newHarness(t, argsJSON("src/a.go", `, "check_mode": "p0_only"`, members...), reports, nil, nil)
		res := decodeResult(t, h.run())
		if n := h.checkCallCount(); n != 0 {
			t.Fatalf("p0_only with only P1 findings dispatched %d checker calls, want 0", n)
		}
		// The blocking P1 stays blocking without a check wave; the gate is
		// block (not incomplete, since no check was expected).
		if res.Findings[0].Gate != "block" || res.Gate.Status != "block" || len(res.Gate.Unchecked) != 0 {
			t.Errorf("result = %+v, want gate=block with no unchecked", res)
		}
	})
	t.Run("off skips the check phase", func(t *testing.T) {
		reports := map[string]string{
			"opus":  reviewReport("changes_requested", 1, 0, 0, findingJSON("F1", "P0", "src/a.go:1", "Critical", true)),
			"astra": reviewReport("approve", 0, 0, 0),
			"neon":  reviewReport("approve", 0, 0, 0),
		}
		h := newHarness(t, argsJSON("src/a.go", `, "check_mode": "off"`, members...), reports, nil, nil)
		res := decodeResult(t, h.run())
		if n := len(h.fake.calls); n != 3 {
			t.Fatalf("want 3 executor calls (reviews only), got %d", n)
		}
		if strings.Contains(h.progress.String(), "phase: check") {
			t.Errorf("check phase ran although check_mode=off")
		}
		// Unchecked P0 keeps blocking; exp=0 so it is not "unchecked".
		if res.Findings[0].Gate != "block" || res.Gate.Status != "block" || len(res.Gate.Unchecked) != 0 {
			t.Errorf("result = %+v, want gate=block with no unchecked", res)
		}
	})
	t.Run("invalid check_mode fails upfront", func(t *testing.T) {
		h := newHarness(t, argsJSON("src/a.go", `, "check_mode": "bogus"`, members...), nil, nil, nil)
		err := h.runErr()
		if err == nil || !strings.Contains(err.Error(), "check_mode must be one of") {
			t.Errorf("err = %v, want the check_mode failure", err)
		}
		if n := len(h.fake.calls); n != 0 {
			t.Errorf("invalid check_mode dispatched %d calls, want 0", n)
		}
	})
	t.Run("check_false with check_mode all fails upfront", func(t *testing.T) {
		h := newHarness(t, argsJSON("src/a.go", `, "check": false, "check_mode": "all"`, members...), nil, nil, nil)
		err := h.runErr()
		if err == nil || !strings.Contains(err.Error(), "conflicts with check_mode") {
			t.Errorf("err = %v, want the conflict failure", err)
		}
		if n := len(h.fake.calls); n != 0 {
			t.Errorf("conflicting args dispatched %d calls, want 0", n)
		}
	})
	t.Run("check_false with check_mode p0_only fails upfront", func(t *testing.T) {
		h := newHarness(t, argsJSON("src/a.go", `, "check": false, "check_mode": "p0_only"`, members...), nil, nil, nil)
		err := h.runErr()
		if err == nil || !strings.Contains(err.Error(), "conflicts with check_mode") {
			t.Errorf("err = %v, want the conflict failure", err)
		}
		if n := len(h.fake.calls); n != 0 {
			t.Errorf("conflicting args dispatched %d calls, want 0", n)
		}
	})
	t.Run("check_mode null fails upfront", func(t *testing.T) {
		h := newHarness(t, argsJSON("src/a.go", `, "check_mode": null`, members...), nil, nil, nil)
		err := h.runErr()
		if err == nil || !strings.Contains(err.Error(), "args.check_mode") {
			t.Errorf("err = %v, want check_mode validation failure", err)
		}
		if n := len(h.fake.calls); n != 0 {
			t.Errorf("null check_mode dispatched %d calls, want 0", n)
		}
	})
	t.Run("check_false with check_mode off is accepted", func(t *testing.T) {
		reports := map[string]string{
			"opus":  reviewReport("approve", 0, 0, 0),
			"astra": reviewReport("approve", 0, 0, 0),
			"neon":  reviewReport("approve", 0, 0, 0),
		}
		h := newHarness(t, argsJSON("src/a.go", `, "check": false, "check_mode": "off"`, members...), reports, nil, nil)
		res := decodeResult(t, h.run())
		if n := len(h.fake.calls); n != 3 {
			t.Fatalf("want 3 executor calls (reviews only), got %d", n)
		}
		if res.Gate.Status != "pass" {
			t.Errorf("gate status %q, want pass", res.Gate.Status)
		}
	})
}

// councilIncompleteArgs is a three-family panel with check=true: one member
// per family so every P1/P0 finding has an eligible cross-family checker.
func councilIncompleteArgs() string {
	return argsJSON("src/a.go", `, "check": true`,
		memberJSON("opus", "max", "Reviewer", "anthropic"),
		memberJSON("model-a", "high", "Reviewer", "openai"),
		memberJSON("model-b", "medium", "Reviewer", "google"))
}

// councilIncompleteReports answers all three members and every check batch
// the recovered run can dispatch (labels derived by hand from the roster and
// the smallest-queue picker).
func councilIncompleteReports() map[string]string {
	return map[string]string{
		"opus":    reviewReport("changes_requested", 0, 1, 0, findingJSON("F1", "P1", "src/a.go:1", "Blocking P1", true)),
		"model-a": reviewReport("block", 1, 0, 0, findingJSON("F1", "P0", "src/a.go:2", "Critical P0", true)),
		"model-b": reviewReport("changes_requested", 0, 1, 0, findingJSON("F1", "P1", "src/a.go:3", "Blocking P1", true)),
		// C1 (opus P1) -> model-a; C2 (model-a P0) -> opus + model-b; C3 (model-b P1) -> opus.
		"check:opus:b1":    checkReport(checkResultJSON("C2", "upheld", true, "evC2"), checkResultJSON("C3", "upheld", true, "evC3")),
		"check:model-a:b1": checkReport(checkResultJSON("C1", "upheld", true, "evC1")),
		"check:model-b:b1": checkReport(checkResultJSON("C2", "upheld", true, "evC2")),
	}
}

// TestCouncilIncompleteReviewSkipsCheck (Friction #5): when one of three
// reviewers returns None, the check phase is skipped entirely — zero checker
// calls against a half-finished roster — and the gate stays incomplete.
func TestCouncilIncompleteReviewSkipsCheck(t *testing.T) {
	t.Parallel()

	statuses := map[string]engine.Status{"model-b": engine.StatusFailed}
	h := newHarness(t, councilIncompleteArgs(), councilIncompleteReports(), nil, statuses)
	res := decodeResult(t, h.run())

	if n := h.checkCallCount(); n != 0 {
		t.Fatalf("incomplete review dispatched %d checker calls, want 0", n)
	}
	if strings.Contains(h.progress.String(), "phase: check") {
		t.Errorf("check phase ran although a reviewer returned None: %q", h.progress.String())
	}
	if res.Gate.Status != "incomplete" {
		t.Errorf("gate status %q, want incomplete", res.Gate.Status)
	}
	for i, m := range res.Members {
		if m.Model == "model-b" {
			if m.Status != "review_incomplete" || m.Verdict != "" {
				t.Errorf("member %d = %+v, want review_incomplete without verdict", i, m)
			}
		} else if m.Status != "ok" {
			t.Errorf("member %d = %+v, want ok", i, m)
		}
	}
	// The two answers that did arrive keep their findings blocking/unchecked;
	// the failed member contributed nothing to check.
	if len(res.Findings) != 2 {
		t.Fatalf("findings = %+v, want the 2 from the answered members", res.Findings)
	}
	for _, f := range res.Findings {
		if len(f.Checks) != 0 || f.Gate != "block" {
			t.Errorf("finding %+v, want unchecked and blocking", f)
		}
	}
}

// TestCouncilResumeAfterReviewerRecovers (Friction #5): resuming once the
// failed reviewer recovers enters phase("check") before the review finished,
// runs all three reviews' checks in the same fixed slots a fresh run uses
// (zero replay-key shift), and reaches the same gate verdict.
func TestCouncilResumeAfterReviewerRecovers(t *testing.T) {
	t.Parallel()

	// Baseline: every reviewer answers on the first run, so the check phase
	// runs from a clean start and defines the canonical slot paths.
	baseline := newHarness(t, councilIncompleteArgs(), councilIncompleteReports(), nil, nil)
	baselineRes := decodeResult(t, baseline.run())
	wantCheckPaths := map[string]string{}
	for _, c := range baseline.fake.calls {
		if strings.HasPrefix(c.Options.Label, "check:") {
			wantCheckPaths[c.Options.Label] = c.Path
		}
	}
	if len(wantCheckPaths) != 3 {
		t.Fatalf("baseline check calls = %v, want 3 batches", wantCheckPaths)
	}

	// Run 1: model-b fails; the check phase never runs.
	statuses := map[string]engine.Status{"model-b": engine.StatusFailed}
	h := newHarness(t, councilIncompleteArgs(), councilIncompleteReports(), nil, statuses)
	res1 := decodeResult(t, h.run())
	if n := h.checkCallCount(); n != 0 {
		t.Fatalf("run 1 dispatched %d checker calls, want 0", n)
	}
	if res1.Gate.Status != "incomplete" {
		t.Fatalf("run 1 gate status %q, want incomplete", res1.Gate.Status)
	}

	// model-b recovers: check calls now clear the journal-less check slots.
	delete(h.fake.statuses, "model-b")
	reviewCallsBefore := len(h.fake.calls)
	res2 := decodeResult(t, h.resume())
	if n := h.checkCallCount(); n != 3 {
		t.Fatalf("resume dispatched %d checker calls, want 3 (one batch per family)", n)
	}
	var resumeReview, resumeCheck []engine.Call
	for _, c := range h.fake.calls {
		if c.Options.Label == "model-b" {
			resumeReview = append(resumeReview, c)
		}
		if strings.HasPrefix(c.Options.Label, "check:") {
			resumeCheck = append(resumeCheck, c)
		}
	}
	if len(resumeReview) != 1 {
		t.Fatalf("resume re-dispatched %d review calls (%v), want only model-b's retry", len(resumeReview), h.fake.calls[reviewCallsBefore:])
	}
	// The recovered reviewer fills its own fixed review slot, not a shifted one.
	if resumeReview[0].Path != "main/parallel0[2]/agent0" {
		t.Errorf("recovered review path %q, want its fixed slot main/parallel0[2]/agent0", resumeReview[0].Path)
	}
	// Every check batch lands on the same call-tree slot as the fresh run.
	for _, c := range resumeCheck {
		if want, ok := wantCheckPaths[c.Options.Label]; !ok || c.Path != want {
			t.Errorf("resume check %s path %q, want %q (zero replay-key shift)", c.Options.Label, c.Path, want)
		}
	}
	if !strings.Contains(h.progress.String(), "phase: check\n") {
		t.Errorf("progress %q never entered the check phase", h.progress.String())
	}
	// The recovered run reaches the same gate verdict as the clean baseline.
	if res2.Gate.Status != baselineRes.Gate.Status || !slices.Equal(res2.Gate.Blocking, baselineRes.Gate.Blocking) {
		t.Errorf("resume gate %+v, want baseline gate %+v", res2.Gate, baselineRes.Gate)
	}
	if len(res2.Findings) != 3 || res2.Gate.Status != "block" {
		t.Errorf("resume result = %+v, want 3 checked findings and gate=block", res2)
	}
	for _, f := range res2.Findings {
		if len(f.Checks) == 0 || f.Gate != "block" {
			t.Errorf("resume finding %+v, want checked and blocking", f)
		}
	}
}

// TestCouncilTerminalIncompleteKeepsCheck: a member that answered but
// settled review_incomplete is terminal, not a None, so the check phase still
// runs on the answers that arrived and the gate still stays incomplete.
func TestCouncilTerminalIncompleteKeepsCheck(t *testing.T) {
	t.Parallel()

	reports := map[string]string{
		"opus":             reviewReport("changes_requested", 0, 1, 0, findingJSON("F1", "P1", "src/a.go:1", "Blocking P1", true)),
		"model-a":          reviewReport("review_incomplete", 0, 0, 0),
		"model-b":          reviewReport("approve", 0, 0, 0),
		"check:model-a:b1": checkReport(checkResultJSON("C1", "upheld", true, "evC1")),
	}
	h := newHarness(t, councilIncompleteArgs(), reports, nil, nil)
	res := decodeResult(t, h.run())
	if n := h.checkCallCount(); n != 1 {
		t.Fatalf("terminal review_incomplete dispatched %d checker calls, want 1", n)
	}
	if !strings.Contains(h.progress.String(), "phase: check\n") {
		t.Errorf("check phase did not run for an answered-but-incomplete member")
	}
	if res.Gate.Status != "incomplete" {
		t.Errorf("gate status %q, want incomplete", res.Gate.Status)
	}
	if len(res.Findings) != 1 || res.Findings[0].Gate != "block" || len(res.Findings[0].Checks) != 1 {
		t.Errorf("findings = %+v, want one checked blocking finding", res.Findings)
	}
}

// TestCouncilIncompleteReservesCheckParallelSlotForComposedWorkflow: when a
// composing workflow runs another parallel() after run_council(), skipping
// checkers on an incomplete review still reserves the check stage's parallel()
// slot so downstream calls keep identical replay keys after resume recovery.
func TestCouncilIncompleteReservesCheckParallelSlotForComposedWorkflow(t *testing.T) {
	t.Parallel()

	wrapper := `load("@drover/council", "run_council")
def main():
    c = run_council(args)
    post = parallel([lambda: agent("summarize", model="opus", label="post")])
    return {"council": c, "post": post[0]}
`
	reports := map[string]string{
		"opus":             reviewReport("changes_requested", 0, 1, 0, findingJSON("F1", "P1", "src/a.go:1", "Blocking P1", true)),
		"model-a":          reviewReport("approve", 0, 0, 0),
		"model-b":          reviewReport("approve", 0, 0, 0),
		"check:model-a:b1": checkReport(checkResultJSON("C1", "upheld", true, "evC1")),
		"post":             "final summary",
	}
	statuses := map[string]engine.Status{"model-b": engine.StatusFailed}
	h := newHarness(t, councilIncompleteArgs(), reports, nil, statuses)
	h.script = []byte(wrapper)
	h.run()
	var postFirst []engine.Call
	for _, c := range h.fake.calls {
		if c.Options.Label == "post" {
			postFirst = append(postFirst, c)
		}
	}
	if len(postFirst) != 1 || postFirst[0].Path != "main/parallel2[0]/agent0" {
		t.Fatalf("first run post calls = %+v, want 1 call at main/parallel2[0]/agent0", postFirst)
	}
	// Resume: model-b recovers, check runs on parallel1, and post replays
	// without re-dispatching because its slot stayed main/parallel2[0]/agent0.
	delete(h.fake.statuses, "model-b")
	h.resume()
	var postAll []engine.Call
	var checkPaths []string
	for _, c := range h.fake.calls {
		if c.Options.Label == "post" {
			postAll = append(postAll, c)
		}
		if strings.HasPrefix(c.Options.Label, "check:") {
			checkPaths = append(checkPaths, c.Path)
		}
	}
	if len(postAll) != 0 {
		t.Fatalf("resume re-dispatched post %d times (%+v), want 0 (replayed)", len(postAll), postAll)
	}
	if len(checkPaths) != 1 || checkPaths[0] != "main/parallel1[0]/agent0" {
		t.Fatalf("check paths = %v, want [main/parallel1[0]/agent0]", checkPaths)
	}
}

// TestCouncilNoAllowFallback: council review and check calls never opt into
// allow_fallback; the opt-in is reserved for workhorse implement() and swarm
// task calls.
func TestCouncilNoAllowFallback(t *testing.T) {
	t.Parallel()
	h := newHarness(t, councilPanelArgs(), councilPanelReports(), nil, nil)
	h.run()
	if n := len(h.fake.calls); n == 0 {
		t.Fatal("no executor calls recorded")
	}
	for _, c := range h.fake.calls {
		if c.Options.AllowFallback {
			t.Errorf("council call %q AllowFallback = true, want false", c.Options.Label)
		}
	}
}

// TestCouncilConsistentBlockingCount covers the corrected _consistent contract
// from workflows/REVIEW.md: blocking findings are P0 plus P1 with blocking=true,
// so an approve may carry backlogged P1s and a blocking verdict may not carry
// zero blocking findings.
func TestCouncilConsistentBlockingCount(t *testing.T) {
	t.Parallel()

	members := []string{
		memberJSON("opus", "max", "Reviewer", "anthropic"),
		memberJSON("astra", "high", "Reviewer", "openai"),
	}
	t.Run("approve with a non-blocking P1 is consistent", func(t *testing.T) {
		reports := map[string]string{
			"opus":  reviewReport("approve", 0, 1, 0, findingJSON("F1", "P1", "src/a.go:1", "Rare edge case", false)),
			"astra": reviewReport("approve", 0, 0, 0),
		}
		h := newHarness(t, argsJSON("src/a.go", `, "check": false`, members...), reports, nil, nil)
		res := decodeResult(t, h.run())
		if !res.Members[0].Consistent {
			t.Errorf("approve over a backlogged P1 must be consistent: %+v", res.Members[0])
		}
		if res.Gate.Status != "pass" || !slices.Equal(res.Gate.Backlog, []string{"C1"}) {
			t.Errorf("gate = %+v, want pass with C1 backlogged", res.Gate)
		}
	})
	t.Run("approve with a blocking P1 is inconsistent", func(t *testing.T) {
		reports := map[string]string{
			"opus":  reviewReport("approve", 0, 1, 0, findingJSON("F1", "P1", "src/a.go:1", "Missing refund path", true)),
			"astra": reviewReport("approve", 0, 0, 0),
		}
		h := newHarness(t, argsJSON("src/a.go", `, "check": false`, members...), reports, nil, nil)
		res := decodeResult(t, h.run())
		if res.Members[0].Consistent {
			t.Errorf("approve over a blocking P1 must be inconsistent: %+v", res.Members[0])
		}
		if res.Gate.Status != "incomplete" {
			t.Errorf("gate status %q, want incomplete", res.Gate.Status)
		}
	})
	t.Run("changes_requested with only a non-blocking P1 is inconsistent", func(t *testing.T) {
		reports := map[string]string{
			"opus":  reviewReport("changes_requested", 0, 1, 0, findingJSON("F1", "P1", "src/a.go:1", "Rare edge case", false)),
			"astra": reviewReport("approve", 0, 0, 0),
		}
		h := newHarness(t, argsJSON("src/a.go", `, "check": false`, members...), reports, nil, nil)
		res := decodeResult(t, h.run())
		if res.Members[0].Consistent {
			t.Errorf("changes_requested with zero blocking findings must be inconsistent: %+v", res.Members[0])
		}
		if res.Gate.Status != "incomplete" {
			t.Errorf("gate status %q, want incomplete", res.Gate.Status)
		}
	})
}

// TestCouncilBatchPromptRubricAndThreatModel: the checker prompt carries the
// severity rubric, the threat model and the reachability/consequence rule that
// makes blocking=true mean a production caller with a real consequence.
func TestCouncilBatchPromptRubricAndThreatModel(t *testing.T) {
	t.Parallel()

	const threat = "Single-UID local CLI; repo-controlled hooks are P0."
	args := argsJSON("src/a.go", `, "check": true, "threat_model": `+strconv.Quote(threat),
		memberJSON("opus", "max", "Reviewer", "anthropic"),
		memberJSON("astra", "high", "Reviewer", "openai"),
		memberJSON("neon", "medium", "Reviewer", "google"))
	reports := map[string]string{
		"opus":           reviewReport("changes_requested", 0, 1, 0, findingJSON("F1", "P1", "src/a.go:1", "Bug one", true)),
		"astra":          reviewReport("approve", 0, 0, 0),
		"neon":           reviewReport("approve", 0, 0, 0),
		"check:astra:b1": checkReport(checkResultJSON("C1", "upheld", true, "ev1")),
	}
	h := newHarness(t, args, reports, nil, nil)
	h.run()
	c, ok := h.callsByLabel()["check:astra:b1"]
	if !ok {
		t.Fatalf("no check:astra:b1 call; calls: %v", h.callsByLabel())
	}
	for _, want := range []string{
		rubric,
		"Threat model:\n" + threat,
		"Set blocking=true ONLY when the finding meets P0 or P1 blocking=true under the rubric and threat model, naming the production caller and real-world consequence",
	} {
		if !strings.Contains(c.Prompt, want) {
			t.Errorf("checker prompt misses %q:\n%s", want, c.Prompt)
		}
	}
}

// disputedArgs is a three-family panel under check_mode="disputed".
func disputedArgs() string {
	return argsJSON("src/a.go", `, "check": true, "check_mode": "disputed"`,
		memberJSON("opus", "max", "Reviewer", "anthropic"),
		memberJSON("astra", "high", "Reviewer", "openai"),
		memberJSON("neon", "medium", "Reviewer", "google"))
}

// TestCouncilDisputedTwoDissenters: with two or more dissenters the round
// already blocks, so only P0s are checked; the unrefuted blocking P1s keep
// their author's blocking flag and still report in gate.blocking.
func TestCouncilDisputedTwoDissenters(t *testing.T) {
	t.Parallel()

	reports := map[string]string{
		"opus": reviewReport("changes_requested", 1, 1, 0,
			findingJSON("F1", "P0", "src/a.go:1", "Critical bug", true),
			findingJSON("F2", "P1", "src/a.go:2", "Blocking P1", true)),
		"astra": reviewReport("changes_requested", 0, 1, 0,
			findingJSON("F1", "P1", "src/a.go:3", "Blocking P1 two", true)),
		"neon": reviewReport("approve", 0, 0, 0),
		// C1 (P0) -> astra + neon; C2/C3 (P1s) are NOT checked.
		"check:astra:b1": checkReport(checkResultJSON("C1", "upheld", true, "evA")),
		"check:neon:b1":  checkReport(checkResultJSON("C1", "upheld", true, "evN")),
	}
	h := newHarness(t, disputedArgs(), reports, nil, nil)
	res := decodeResult(t, h.run())

	if n := h.checkCallCount(); n != 2 {
		t.Fatalf("two dissenters dispatched %d checker calls, want 2 (P0 only)", n)
	}
	if res.Findings[0].CID != "C1" || len(res.Findings[0].Checks) != 2 || res.Findings[0].Gate != "block" {
		t.Errorf("C1: %+v, want 2 checks and gate=block", res.Findings[0])
	}
	for _, f := range res.Findings[1:] {
		if len(f.Checks) != 0 || f.Gate != "block" {
			t.Errorf("%s: %+v, want unchecked and gate=block", f.CID, f)
		}
	}
	if res.Gate.Status != "block" || !slices.Equal(res.Gate.Blocking, []string{"C1", "C2", "C3"}) || len(res.Gate.Unchecked) != 0 {
		t.Errorf("gate = %+v, want block with [C1 C2 C3]", res.Gate)
	}
}

// disputedOneDissentReports answers opus (the lone dissenter) with a blocking
// P1 C1, so under check_mode="disputed" both approving peer families check C1.
func disputedOneDissentReports() map[string]string {
	return map[string]string{
		"opus":  reviewReport("changes_requested", 0, 1, 0, findingJSON("F1", "P1", "src/a.go:1", "Blocking P1", true)),
		"astra": reviewReport("approve", 0, 0, 0),
		"neon":  reviewReport("approve", 0, 0, 0),
	}
}

// TestCouncilDisputedOneDissenter: a single dissenter's blocking P1 is checked
// by two distinct peer families and blocks only when both concur on
// blocking=true, so the gate no longer oscillates with the checker pick.
func TestCouncilDisputedOneDissenter(t *testing.T) {
	t.Parallel()

	base := disputedOneDissentReports()
	base["check:astra:b1"] = checkReport(checkResultJSON("C1", "upheld", true, "evA"))
	base["check:neon:b1"] = checkReport(checkResultJSON("C1", "upheld", true, "evN"))
	t.Run("both peers uphold blocking", func(t *testing.T) {
		h := newHarness(t, disputedArgs(), base, nil, nil)
		res := decodeResult(t, h.run())
		if n := h.checkCallCount(); n != 2 {
			t.Fatalf("single dissenter dispatched %d checker calls, want 2 (two peer families)", n)
		}
		f := res.Findings[0]
		want := []checkRec{
			{By: "astra", Verdict: "upheld", Blocking: true, Evidence: "evA"},
			{By: "neon", Verdict: "upheld", Blocking: true, Evidence: "evN"},
		}
		if !slices.Equal(f.Checks, want) || !f.Survives || f.Gate != "block" || f.Check != nil {
			t.Errorf("finding: checks %+v survives %v gate %q check %+v", f.Checks, f.Survives, f.Gate, f.Check)
		}
		if res.Gate.Status != "block" || !slices.Equal(res.Gate.Blocking, []string{"C1"}) {
			t.Errorf("gate = %+v", res.Gate)
		}
	})
	t.Run("one peer downgrades to backlog", func(t *testing.T) {
		// The blocking peer answers FIRST (astra) so this proves two-peer
		// aggregation over both checks rather than reading checks[0] alone.
		reports := disputedOneDissentReports()
		reports["check:astra:b1"] = checkReport(checkResultJSON("C1", "upheld", true, "evA"))
		reports["check:neon:b1"] = checkReport(checkResultJSON("C1", "upheld", false, "evN"))
		h := newHarness(t, disputedArgs(), reports, nil, nil)
		res := decodeResult(t, h.run())
		f := res.Findings[0]
		if !f.Survives || f.Gate != "backlog" {
			t.Errorf("finding: survives %v gate %q, want survives + backlog", f.Survives, f.Gate)
		}
		if res.Gate.Status != "pass" || len(res.Gate.Blocking) != 0 || !slices.Equal(res.Gate.Backlog, []string{"C1"}) {
			t.Errorf("gate = %+v, want pass with C1 backlogged", res.Gate)
		}
	})
	t.Run("both peers refute", func(t *testing.T) {
		reports := disputedOneDissentReports()
		reports["check:astra:b1"] = checkReport(checkResultJSON("C1", "refuted", false, "evA"))
		reports["check:neon:b1"] = checkReport(checkResultJSON("C1", "refuted", false, "evN"))
		h := newHarness(t, disputedArgs(), reports, nil, nil)
		res := decodeResult(t, h.run())
		f := res.Findings[0]
		if f.Survives || f.Gate != "refuted" {
			t.Errorf("finding: survives %v gate %q, want refuted", f.Survives, f.Gate)
		}
		if res.Gate.Status != "pass" || !slices.Equal(res.Gate.Refuted, []string{"C1"}) {
			t.Errorf("gate = %+v", res.Gate)
		}
	})
	t.Run("an unverifiable peer fails closed on the author's blocking flag", func(t *testing.T) {
		reports := disputedOneDissentReports()
		reports["check:astra:b1"] = checkReport(checkResultJSON("C1", "upheld", true, "evA"))
		reports["check:neon:b1"] = checkReport(checkResultJSON("C1", "unverifiable", false, "evN"))
		h := newHarness(t, disputedArgs(), reports, nil, nil)
		res := decodeResult(t, h.run())
		f := res.Findings[0]
		if !f.Survives || f.Gate != "block" {
			t.Errorf("finding: survives %v gate %q, want survives + block (fail closed)", f.Survives, f.Gate)
		}
		if res.Gate.Status != "block" || !slices.Equal(res.Gate.Blocking, []string{"C1"}) || len(res.Gate.Unchecked) != 0 {
			t.Errorf("gate = %+v, want block with [C1] and no unchecked", res.Gate)
		}
	})
	t.Run("a checker misses, so the P1 stays unchecked and incomplete", func(t *testing.T) {
		reports := disputedOneDissentReports()
		reports["check:astra:b1"] = checkReport(checkResultJSON("C1", "upheld", true, "evA"))
		statuses := map[string]engine.Status{"check:neon:b1": engine.StatusFailed}
		h := newHarness(t, disputedArgs(), reports, nil, statuses)
		res := decodeResult(t, h.run())
		f := res.Findings[0]
		if len(f.Checks) != 1 || f.Gate != "block" {
			t.Errorf("finding: checks %+v gate %q, want one check and gate=block", f.Checks, f.Gate)
		}
		if res.Gate.Status != "incomplete" || !slices.Equal(res.Gate.Unchecked, []string{"C1"}) {
			t.Errorf("gate = %+v, want incomplete with C1 unchecked", res.Gate)
		}
	})
}

// TestCouncilDisputedNeedsTwoPeerFamilies (R2-1): the two-peer rule for a lone
// dissenter's blocking P1's whole point is TWO DISTINCT families. When the
// roster only holds ONE eligible peer family (a two-member panel), that single
// peer must never retire or downgrade the finding: the blocking P1 keeps its
// author's blocking flag and the gate blocks, exactly like a P0 only one peer
// can ever check. An assigned peer that does answer still records its check,
// and nothing is reported unchecked.
func TestCouncilDisputedNeedsTwoPeerFamilies(t *testing.T) {
	t.Parallel()

	// Two members on two families: the lone dissenter (opus) has exactly one
	// eligible peer family (openai/astra), never the two the disputed rule asks for.
	args := argsJSON("src/a.go", `, "check_mode": "disputed"`,
		memberJSON("opus", "max", "Reviewer", "anthropic"),
		memberJSON("astra", "high", "Reviewer", "openai"))
	reports := func(peerVerdict string, peerBlocking bool) map[string]string {
		return map[string]string{
			"opus":           reviewReport("changes_requested", 0, 1, 0, findingJSON("F1", "P1", "src/a.go:1", "Blocking P1", true)),
			"astra":          reviewReport("approve", 0, 0, 0),
			"check:astra:b1": checkReport(checkResultJSON("C1", peerVerdict, peerBlocking, "evA")),
		}
	}
	for _, tc := range []struct {
		name     string
		verdict  string
		blocking bool
	}{
		{"the lone peer refutes", "refuted", false},
		{"the lone peer downgrades to backlog", "upheld", false},
		{"the lone peer upholds blocking", "upheld", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			h := newHarness(t, args, reports(tc.verdict, tc.blocking), nil, nil)
			res := decodeResult(t, h.run())
			if n := h.checkCallCount(); n != 1 {
				t.Fatalf("a two-family roster dispatched %d checker calls, want 1 (the one eligible peer)", n)
			}
			f := res.Findings[0]
			if !f.Survives || f.Gate != "block" {
				t.Errorf("finding: survives %v gate %q, want survives + block (one peer cannot settle a two-peer rule)", f.Survives, f.Gate)
			}
			if len(f.Checks) != 1 || f.Checks[0].Verdict != tc.verdict {
				t.Errorf("finding checks %+v, want the lone peer's %s check recorded", f.Checks, tc.verdict)
			}
			if res.Gate.Status != "block" || !slices.Equal(res.Gate.Blocking, []string{"C1"}) || len(res.Gate.Unchecked) != 0 {
				t.Errorf("gate = %+v, want block with [C1] and nothing unchecked", res.Gate)
			}
		})
	}
	// A P0 in the same short roster keeps the same fail-closed shape: one
	// refutation can never retire it.
	t.Run("a P0 in a two-family roster keeps blocking after one refutation", func(t *testing.T) {
		t.Parallel()
		reportsP0 := map[string]string{
			"opus":           reviewReport("block", 1, 0, 0, findingJSON("F1", "P0", "src/a.go:1", "Critical", true)),
			"astra":          reviewReport("approve", 0, 0, 0),
			"check:astra:b1": checkReport(checkResultJSON("C1", "refuted", false, "evA")),
		}
		h := newHarness(t, args, reportsP0, nil, nil)
		res := decodeResult(t, h.run())
		f := res.Findings[0]
		if !f.Survives || f.Gate != "block" {
			t.Errorf("P0 finding: survives %v gate %q, want survives + block", f.Survives, f.Gate)
		}
		if res.Gate.Status != "block" {
			t.Errorf("gate = %+v, want block", res.Gate)
		}
	})
}

// TestCouncilUnansweredCheckerAlwaysIncomplete (R2-2): ANY assigned checker that
// never answered makes the gate incomplete, not just one checking a P0 or a
// blocking P1. With check_all_p1 a retry of that checker can later promote an
// originally non-blocking P1 to blocking, so the round it missed must not read
// as settled. A downgraded non-blocking P1 stays backlogged either way.
func TestCouncilUnansweredCheckerAlwaysIncomplete(t *testing.T) {
	t.Parallel()

	members := []string{
		memberJSON("opus", "max", "Reviewer", "anthropic"),
		memberJSON("astra", "high", "Reviewer", "openai"),
	}
	reports := map[string]string{
		// C1 is a non-blocking P1 opted into checking by check_all_p1.
		"opus":  reviewReport("approve", 0, 1, 0, findingJSON("F1", "P1", "src/a.go:1", "Rare edge case", false)),
		"astra": reviewReport("approve", 0, 0, 0),
	}
	statuses := map[string]engine.Status{"check:astra:b1": engine.StatusFailed}
	h := newHarness(t, argsJSON("src/a.go", `, "check_all_p1": true`, members...), reports, nil, statuses)
	res := decodeResult(t, h.run())
	if n := h.checkCallCount(); n != 1 {
		t.Fatalf("check_all_p1 dispatched %d checker calls, want 1", n)
	}
	f := res.Findings[0]
	if len(f.Checks) != 0 || f.Gate != "backlog" {
		t.Errorf("finding: checks %+v gate %q, want unchecked + backlog", f.Checks, f.Gate)
	}
	if res.Gate.Status != "incomplete" || !slices.Equal(res.Gate.Unchecked, []string{"C1"}) {
		t.Errorf("gate = %+v, want incomplete with C1 unchecked (any missed checker leaves the round unsettled)", res.Gate)
	}
}

// recheckArgs builds a mode="recheck" council over a pinned prior round.
func recheckArgs(extra string) string {
	r1 := `{"r1_identity": "` + testIdentity + `", "r1_head": "a70bb39deadbeef", "findings": [` +
		`{"cid": "C2", "severity": "P1", "location": "src/a.go:10", "summary": "Missing refund path"}]}`
	return argsJSON("src/a.go", `, "mode": "recheck", "recheck": `+r1+extra,
		memberJSON("opus", "max", "Reviewer", "anthropic"),
		memberJSON("astra", "high", "Reviewer", "openai"))
}

// TestCouncilRecheckScope: mode="recheck" renders the scoped Round-2+ prompt
// (prior round identity/head, the delta, the prior blocking findings, the
// deferred list and the no-untouched-files rule) and a clean approval passes.
func TestCouncilRecheckScope(t *testing.T) {
	t.Parallel()

	deferred := `, "deferred": [{"cid": "C3", "severity": "P2", "location": "src/b.go:5", "summary": "Naming nit", "reason": "backlogged in round 1"}]`
	args := recheckArgs(deferred)
	reports := map[string]string{
		"opus":  reviewReport("approve", 0, 0, 0),
		"astra": reviewReport("approve", 0, 0, 0),
	}
	h := newHarness(t, args, reports, nil, nil)
	res := decodeResult(t, h.run())
	if n := len(h.fake.calls); n != 2 {
		t.Fatalf("want 2 executor calls (two recheck reviewers), got %d", n)
	}
	opus := h.callsByLabel()["opus"]
	if !strings.Contains(opus.Prompt, "scoped Round-2+ recheck of a prior council round") {
		t.Errorf("recheck prompt misses the scoped-recheck instruction:\n%s", opus.Prompt)
	}
	for _, want := range []string{
		"Prior council round: identity " + testIdentity + ", head a70bb39deadbeef.",
		"git diff a70bb39deadbeef..HEAD",
		"the full enclosing functions around each modified hunk, and any affected callers or dependencies",
		"Do NOT re-audit untouched files outside the delta and its affected callers/dependencies.",
		"Prior blocking findings to verify closed:\n- C2 (P1 at src/a.go:10): Missing refund path",
		rubric,
		"C3 P2 at src/b.go:5: Naming nit (reason: backlogged in round 1)",
		"Identity: " + testIdentity + "\nVerdict: <approve|changes_requested|block|review_incomplete>\nCounts: P0=<n>, P1=<n>, P2=<n>",
	} {
		if !strings.Contains(opus.Prompt, want) {
			t.Errorf("recheck prompt misses %q:\n%s", want, opus.Prompt)
		}
	}
	if strings.Contains(opus.Prompt, schemaJSON) {
		t.Errorf("recheck prompt embeds the raw REVIEW schema (PD3)")
	}
	if len(res.Findings) != 0 || res.Gate.Status != "pass" {
		t.Errorf("result = %+v, want no findings and gate pass", res)
	}
}

// TestCouncilRecheckValidation proves an incomplete recheck manifest fails
// upfront, before any agent() dispatch.
func TestCouncilRecheckValidation(t *testing.T) {
	t.Parallel()

	members := []string{memberJSON("opus", "max", "Reviewer", "anthropic")}
	cases := []struct {
		name string
		args string
		want string
	}{
		{"missing recheck dict", argsJSON("t", `, "mode": "recheck"`, members...), "needs a recheck dict"},
		{"missing r1_head", argsJSON("t", `, "mode": "recheck", "recheck": {"r1_identity": "abc", "findings": [{"cid": "C1", "severity": "P1", "location": "a", "summary": "s"}]}`, members...), "non-empty r1_head"},
		{"missing r1_identity", argsJSON("t", `, "mode": "recheck", "recheck": {"r1_head": "abc", "findings": [{"cid": "C1", "severity": "P1", "location": "a", "summary": "s"}]}`, members...), "non-empty r1_identity"},
		{"empty findings", argsJSON("t", `, "mode": "recheck", "recheck": {"r1_identity": "abc", "r1_head": "def", "findings": []}`, members...), "non-empty findings list"},
		{"finding missing cid", argsJSON("t", `, "mode": "recheck", "recheck": {"r1_identity": "abc", "r1_head": "def", "findings": [{"severity": "P1", "location": "a", "summary": "s"}]}`, members...), "non-empty cid"},
		{"finding non-string summary", argsJSON("t", `, "mode": "recheck", "recheck": {"r1_identity": "abc", "r1_head": "def", "findings": [{"cid": "C1", "severity": "P1", "location": "a", "summary": 3}]}`, members...), "non-empty summary"},
		{"finding not a dict", argsJSON("t", `, "mode": "recheck", "recheck": {"r1_identity": "abc", "r1_head": "def", "findings": ["C1"]}`, members...), "findings entry must be a dict"},
		{"non-string r1_head", argsJSON("t", `, "mode": "recheck", "recheck": {"r1_identity": "abc", "r1_head": 7, "findings": [{"cid": "C1", "severity": "P1", "location": "a", "summary": "s"}]}`, members...), "non-empty r1_head"},
		{"non-string delta_ref", argsJSON("t", `, "mode": "recheck", "recheck": {"r1_identity": "abc", "r1_head": "def", "delta_ref": 7, "findings": [{"cid": "C1", "severity": "P1", "location": "a", "summary": "s"}]}`, members...), "delta_ref must be a non-empty string"},
		{"empty delta_ref", argsJSON("t", `, "mode": "recheck", "recheck": {"r1_identity": "abc", "r1_head": "def", "delta_ref": "", "findings": [{"cid": "C1", "severity": "P1", "location": "a", "summary": "s"}]}`, members...), "delta_ref must be a non-empty string"},
		{"null delta_ref", argsJSON("t", `, "mode": "recheck", "recheck": {"r1_identity": "abc", "r1_head": "def", "delta_ref": null, "findings": [{"cid": "C1", "severity": "P1", "location": "a", "summary": "s"}]}`, members...), "delta_ref must be a non-empty string"},
		{"bad mode", argsJSON("t", `, "mode": "audit"`, members...), `mode must be one of "review", "recheck"`},
		{"null mode", argsJSON("t", `, "mode": null`, members...), `mode must be one of "review", "recheck"`},
		{"empty mode string", argsJSON("t", `, "mode": ""`, members...), `mode must be one of "review", "recheck"`},
		{"non-string mode", argsJSON("t", `, "mode": 1`, members...), `mode must be one of "review", "recheck"`},
		{"deferred not a list", argsJSON("t", `, "deferred": "C3"`, members...), "args.deferred must be a list"},
		{"deferred entry not a dict", argsJSON("t", `, "deferred": ["C3"]`, members...), "deferred entry must be a dict"},
		{"deferred non-string location", argsJSON("t", `, "deferred": [{"location": 5, "summary": "s"}]`, members...), "non-empty location and summary"},
		{"deferred non-string cid", argsJSON("t", `, "deferred": [{"cid": 5, "location": "a", "summary": "s"}]`, members...), "deferred entry cid must be a string"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			h := newHarness(t, tc.args, nil, nil, nil)
			err := h.runErr()
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Errorf("err = %v, want it to contain %q", err, tc.want)
			}
			if n := len(h.fake.calls); n != 0 {
				t.Errorf("invalid args dispatched %d calls, want 0", n)
			}
		})
	}
}

// TestCouncilUsesNoComposition: workflows/lib/council.star is loaded by the
// standalone council.star, and ScriptUsesComposition walks EVERY loaded module.
// A compose_tree() reference or a base= keyword inside the library would bump a
// council run from metaVersion 5 to 8, silently refusing resume for pre-v8
// binaries. The library therefore keeps no composition surface at all, while the
// ship workflow that composes trees does (its own entrypoint is unaffected by
// this invariant).
func TestCouncilUsesNoComposition(t *testing.T) {
	t.Parallel()

	script, err := os.ReadFile("council.star")
	if err != nil {
		t.Fatalf("reading council.star: %v", err)
	}
	modules, err := engine.ResolveModules(script, "", "", ModuleSource)
	if err != nil {
		t.Fatalf("ResolveModules: %v", err)
	}
	if _, ok := modules["@drover/council"]; !ok {
		t.Fatalf("resolved modules %v, want @drover/council among them", modules)
	}
	if engine.ScriptUsesComposition(script, modules) {
		t.Error("ScriptUsesComposition(council.star + its modules) = true, want false: the council library must stay composition-free so a standalone council run keeps metaVersion 5")
	}
}

// TestShipUsesComposition guards the other half of the same contract: the ship
// workflow DOES compose trees and pass base=, so ScriptUsesComposition must be
// true there — a refactor that moved every base= out of ship.star would
// silently downgrade an integrated ship run's metaVersion.
func TestShipUsesComposition(t *testing.T) {
	t.Parallel()

	script, err := os.ReadFile("ship.star")
	if err != nil {
		t.Fatalf("reading ship.star: %v", err)
	}
	modules, err := engine.ResolveModules(script, "", "", ModuleSource)
	if err != nil {
		t.Fatalf("ResolveModules: %v", err)
	}
	if !engine.ScriptUsesComposition(script, modules) {
		t.Error("ScriptUsesComposition(ship.star + its modules) = false, want true: ship composes trees and pins base=")
	}
}
