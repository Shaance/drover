package workflows

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/Shaance/drover/internal/engine"
)

// judgeSchemaJSON is the exact compact, sorted-key rendering of race.star's
// JUDGE_SCHEMA that agent() must receive as its schema option; the backend's
// brief contract renders it into the prompt, so the script never embeds it
// (PD3).
const judgeSchemaJSON = `{"properties":{"ranking":{"items":{"type":"string"},"type":"array"},"reasons":{"type":"object"},"summary":{"type":"string"},"winner":{"type":"string"}},"required":["winner","ranking","summary"],"type":"object"}`

// directFake is the race and ship tests' executor: Run answers agent() calls
// from canned reports or statuses, RunDirect answers implement() calls from
// canned outcomes, and both record their calls.
type directFake struct {
	mu       sync.Mutex
	calls    []engine.Call
	directs  []engine.DirectCall
	reports  map[string]string
	outcomes map[string]engine.DirectOutcome
	statuses map[string]engine.Status
}

func (f *directFake) Run(_ context.Context, call engine.Call) (engine.Outcome, error) {
	f.mu.Lock()
	f.calls = append(f.calls, call)
	text, ok := f.reports[call.Options.Label]
	status, hasStatus := f.statuses[call.Options.Label]
	f.mu.Unlock()
	if hasStatus {
		switch status {
		case engine.StatusOK:
			return engine.OK(text, "run-"+call.Options.Label), nil
		case engine.StatusFailed:
			return engine.Failed(text, "run-"+call.Options.Label, "canned failure"), nil
		case engine.StatusSchemaNull, engine.StatusVerifyFailed, engine.StatusUnresolved:
		}
		return engine.Outcome{}, fmt.Errorf("directFake: no outcome constructor for status %q", status)
	}
	if !ok {
		return engine.Outcome{}, fmt.Errorf("no canned report for label %q", call.Options.Label)
	}
	return engine.OK(text, "run-"+call.Options.Label), nil
}

func (f *directFake) Correct(_ context.Context, _ engine.Call, _ engine.Outcome, _ string) (engine.Outcome, error) {
	return engine.Outcome{}, fmt.Errorf("no corrections in directFake tests")
}

func (f *directFake) RunDirect(_ context.Context, call engine.DirectCall) (engine.DirectOutcome, error) {
	f.mu.Lock()
	f.directs = append(f.directs, call)
	out, ok := f.outcomes[call.Label]
	f.mu.Unlock()
	if !ok {
		return engine.DirectOutcome{}, fmt.Errorf("no canned outcome for label %q", call.Label)
	}
	return out, nil
}

func (f *directFake) numCalls() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.calls) + len(f.directs)
}

// directRun runs one workflow script that dispatches implement() calls in a
// temp run dir against a directFake.
type directRun struct {
	t        *testing.T
	code     []byte
	name     string
	args     json.RawMessage
	cfg      engine.Config
	fake     *directFake
	progress *bytes.Buffer
}

func newDirectRun(t *testing.T, name, argsJSON string, outcomes map[string]engine.DirectOutcome, reports map[string]string, statuses map[string]engine.Status) *directRun {
	t.Helper()
	code, err := os.ReadFile(name)
	if err != nil {
		t.Fatalf("reading %s: %v", name, err)
	}
	dir := t.TempDir()
	h := &directRun{t: t, code: code, name: name, args: json.RawMessage(argsJSON), progress: &bytes.Buffer{}}
	h.fake = &directFake{outcomes: outcomes, reports: reports, statuses: statuses}
	h.cfg = engine.Config{
		RunDir:       filepath.Join(dir, "run"),
		WorkDir:      filepath.Join(dir, "work"),
		BaseSHA:      waveBaseSHA,
		Exec:         h.fake,
		Routes:       fakeResolver{},
		Progress:     h.progress,
		ModuleLookup: ModuleSource,
	}
	return h
}

func (h *directRun) run() json.RawMessage {
	h.t.Helper()
	result, err := engine.Run(context.Background(), h.cfg, h.code, h.name, h.args)
	if err != nil {
		h.t.Fatalf("run %s: %v", h.name, err)
	}
	return result
}

func (h *directRun) runErr() error {
	h.t.Helper()
	_, err := engine.Run(context.Background(), h.cfg, h.code, h.name, h.args)
	return err
}

// resume reruns the same run directory with a fresh executor.
func (h *directRun) resume() json.RawMessage {
	h.t.Helper()
	h.fake = &directFake{outcomes: h.fake.outcomes, reports: h.fake.reports, statuses: h.fake.statuses}
	h.cfg.Exec = h.fake
	return h.run()
}

func (h *directRun) artifact(t *testing.T, rel string) string {
	t.Helper()
	b, err := os.ReadFile(filepath.Join(h.cfg.WorkDir, filepath.FromSlash(rel)))
	if err != nil {
		t.Fatalf("artifact %s: %v", rel, err)
	}
	return string(b)
}

// raceArgs is the happy-path race: a1 inherits every top-level default, a2
// overrides model, effort, paths, checks and ignore_globs and adds a suffix.
func raceArgs() string {
	return `{
		"prompt": "Implement the retry policy.",
		"paths": ["x"],
		"checks": ["make x"],
		"default_model": "opus",
		"default_effort": "high",
		"artifact_dir": "race-out",
		"arms": [
			{"id": "a1"},
			{"id": "a2", "model": "astra", "effort": "max", "prompt_suffix": "Prefer table tests.",
			 "paths": ["y"], "checks": ["make y"], "ignore_globs": ["*.log"]}
		],
		"judge": {"model": "neon", "role": "Frontier judge", "contract": "Be strict."}
	}`
}

// judgeReport builds a schema-valid judge reply picking winner.
func judgeReport(winner string, ranking ...string) string {
	block, err := json.Marshal(map[string]any{
		"winner": winner, "ranking": ranking, "summary": "picked " + winner,
		"reasons": map[string]string{winner: "cleanest diff"},
	})
	if err != nil {
		panic(err)
	}
	return "After inspecting every diff.\n\n```json\n" + string(block) + "\n```\n"
}

func raceOkOutcome(run, wt string, files ...string) engine.DirectOutcome {
	return engine.DirectOK("", run, wt, engine.VerifyReceipt{Verdict: "pass", ScopeOK: true, ChangedFiles: files})
}

type raceResult struct {
	Arms []struct {
		ID      string      `json:"id"`
		Receipt waveReceipt `json:"receipt"`
	} `json:"arms"`
	Passed        []string        `json:"passed"`
	Failed        []string        `json:"failed"`
	Winner        *string         `json:"winner"`
	Judge         json.RawMessage `json:"judge"`
	JudgeArtifact *string         `json:"judge_artifact"`
}

func decodeRace(t *testing.T, result json.RawMessage) raceResult {
	t.Helper()
	var out raceResult
	if err := json.Unmarshal(result, &out); err != nil {
		t.Fatalf("result %s: %v", result, err)
	}
	return out
}

// TestRaceHappyPath: two passing arms, one blind judge call that sees both
// worktrees and picks a winner; arms inherit or override every default.
func TestRaceHappyPath(t *testing.T) {
	t.Parallel()

	outcomes := map[string]engine.DirectOutcome{
		"a1": raceOkOutcome("run-a1", "/wt/a1", "x/a.go"),
		"a2": raceOkOutcome("run-a2", "/wt/a2", "y/b.go"),
	}
	reports := map[string]string{"judge": judgeReport("a2", "a2", "a1")}
	h := newDirectRun(t, "race.star", raceArgs(), outcomes, reports, nil)
	res := decodeRace(t, h.run())
	if strings.Join(res.Passed, ",") != "a1,a2" || len(res.Failed) != 0 {
		t.Errorf("passed %v failed %v, want [a1 a2] and none", res.Passed, res.Failed)
	}
	if res.Winner == nil || *res.Winner != "a2" {
		t.Errorf("winner %v, want a2", res.Winner)
	}
	if res.JudgeArtifact == nil || *res.JudgeArtifact != "race-out/judge.md" {
		t.Errorf("judge_artifact %v, want race-out/judge.md", res.JudgeArtifact)
	}
	var judge struct {
		Winner  string   `json:"winner"`
		Ranking []string `json:"ranking"`
	}
	if err := json.Unmarshal(res.Judge, &judge); err != nil || judge.Winner != "a2" || strings.Join(judge.Ranking, ",") != "a2,a1" {
		t.Errorf("judge value %s, want winner a2 ranking [a2 a1] (%v)", res.Judge, err)
	}
	if len(res.Arms) != 2 || res.Arms[0].ID != "a1" || res.Arms[0].Receipt.Status != "ok" || res.Arms[0].Receipt.Worktree != "/wt/a1" {
		t.Errorf("arms %+v, want both ok receipts in arm order", res.Arms)
	}
	// Two racing implement() calls: allow_overlap, defaults inherited by a1,
	// overrides applied to a2.
	if n := len(h.fake.directs); n != 2 {
		t.Fatalf("want 2 direct calls, got %d", n)
	}
	by := directByLabel(h.fake.directs)
	c1, ok := by["a1"]
	if !ok {
		t.Fatal("no direct call labeled a1")
	}
	if c1.Route.Model != "opus" || c1.Route.Effort != "high" || !c1.Direct.AllowOverlap() ||
		strings.Join(c1.Direct.Paths(), ",") != "x" || strings.Join(c1.Direct.Checks(), ",") != "make x" ||
		c1.Prompt != "Implement the retry policy." {
		t.Errorf("a1 call %+v, want the inherited defaults racing on x", c1)
	}
	c2, ok := by["a2"]
	if !ok {
		t.Fatal("no direct call labeled a2")
	}
	if c2.Route.Model != "astra" || c2.Route.Effort != "max" ||
		strings.Join(c2.Direct.Paths(), ",") != "y" || strings.Join(c2.Direct.Checks(), ",") != "make y" ||
		len(c2.Direct.IgnoreGlobs()) != 1 || c2.Direct.IgnoreGlobs()[0] != "*.log" ||
		!strings.Contains(c2.Prompt, "Prefer table tests.") {
		t.Errorf("a2 call %+v, want the arm overrides", c2)
	}
	// One blind judge call with the schema pass-through and both worktrees.
	if n := len(h.fake.calls); n != 1 {
		t.Fatalf("want 1 judge call, got %d", n)
	}
	c := h.fake.calls[0]
	if c.Options.Label != "judge" || c.Options.Model != "neon" || c.Options.Effort != "high" ||
		string(c.Options.Schema) != judgeSchemaJSON || c.Options.Artifact != "race-out/judge.md" {
		t.Errorf("judge call options %+v", c.Options)
	}
	for _, part := range []string{"Worktree: /wt/a1", "Worktree: /wt/a2", "Base SHA: " + waveBaseSHA, "x/a.go", "y/b.go", "You are the Frontier judge.", "Be strict."} {
		if !strings.Contains(c.Prompt, part) {
			t.Errorf("judge prompt misses %q:\n%s", part, c.Prompt)
		}
	}
	if strings.Contains(c.Prompt, judgeSchemaJSON) {
		t.Errorf("judge prompt embeds the raw schema (PD3)")
	}
	if got := h.artifact(t, "race-out/judge.md"); got != reports["judge"] {
		t.Errorf("judge artifact holds %q, want the judge's final message", got)
	}
	p := h.progress.String()
	ir, ij := strings.Index(p, "phase: race\n"), strings.Index(p, "phase: judge\n")
	if ir < 0 || ij < 0 || ir > ij {
		t.Errorf("progress %q misses the ordered race and judge phases", p)
	}
}

// TestRaceOneArmFails: the judge sees only the passing arm's worktree.
func TestRaceOneArmFails(t *testing.T) {
	t.Parallel()

	outcomes := map[string]engine.DirectOutcome{
		"a1": raceOkOutcome("run-a1", "/wt/a1", "x/a.go"),
		"a2": engine.DirectVerifyFailed("", "run-a2", "/wt/a2", engine.VerifyReceipt{Verdict: "fail", ScopeOK: true, ChangedFiles: []string{"y/b.go"}}, "check failed"),
	}
	reports := map[string]string{"judge": judgeReport("a1", "a1")}
	h := newDirectRun(t, "race.star", raceArgs(), outcomes, reports, nil)
	res := decodeRace(t, h.run())
	if strings.Join(res.Passed, ",") != "a1" || strings.Join(res.Failed, ",") != "a2" {
		t.Errorf("passed %v failed %v, want [a1] and [a2]", res.Passed, res.Failed)
	}
	if res.Winner == nil || *res.Winner != "a1" {
		t.Errorf("winner %v, want a1", res.Winner)
	}
	if n := len(h.fake.calls); n != 1 {
		t.Fatalf("want 1 judge call, got %d", n)
	}
	prompt := h.fake.calls[0].Prompt
	if !strings.Contains(prompt, "Worktree: /wt/a1") || strings.Contains(prompt, "/wt/a2") {
		t.Errorf("judge prompt must see only the passing arm:\n%s", prompt)
	}
}

// TestRaceAllArmsFail: no passing arm means no judge call at all and a null
// winner, so downstream landing fails closed.
func TestRaceAllArmsFail(t *testing.T) {
	t.Parallel()

	outcomes := map[string]engine.DirectOutcome{
		"a1": engine.DirectVerifyFailed("", "run-a1", "/wt/a1", engine.VerifyReceipt{Verdict: "fail", ScopeOK: true}, "check failed"),
		"a2": engine.DirectFailed("", "run-a2", "/wt/a2", "writer crashed"),
	}
	h := newDirectRun(t, "race.star", raceArgs(), outcomes, nil, nil)
	res := decodeRace(t, h.run())
	if len(res.Passed) != 0 || strings.Join(res.Failed, ",") != "a1,a2" {
		t.Errorf("passed %v failed %v, want none and [a1 a2]", res.Passed, res.Failed)
	}
	if res.Winner != nil || string(res.Judge) != "null" || res.JudgeArtifact != nil {
		t.Errorf("winner %v judge %s artifact %v, want all null", res.Winner, res.Judge, res.JudgeArtifact)
	}
	if n := h.fake.numCalls(); n != 2 {
		t.Errorf("want exactly the 2 implement calls and no judge, got %d calls", n)
	}
}

// TestRaceJudgeFailClosed: a judge that picks an unknown or failed arm, or
// returns no value, yields a null winner so downstream landing fails closed.
func TestRaceJudgeFailClosed(t *testing.T) {
	t.Parallel()

	passing := func() map[string]engine.DirectOutcome {
		return map[string]engine.DirectOutcome{
			"a1": raceOkOutcome("run-a1", "/wt/a1", "x/a.go"),
			"a2": raceOkOutcome("run-a2", "/wt/a2", "y/b.go"),
		}
	}
	t.Run("unknown arm", func(t *testing.T) {
		h := newDirectRun(t, "race.star", raceArgs(), passing(), map[string]string{"judge": judgeReport("ghost", "ghost")}, nil)
		res := decodeRace(t, h.run())
		if res.Winner != nil {
			t.Errorf("winner %q, want null for an unknown arm id", *res.Winner)
		}
		if string(res.Judge) == "null" {
			t.Errorf("judge value null, want the judge's reply recorded")
		}
	})
	t.Run("failed arm", func(t *testing.T) {
		outcomes := passing()
		outcomes["a2"] = engine.DirectVerifyFailed("", "run-a2", "/wt/a2", engine.VerifyReceipt{Verdict: "fail", ScopeOK: true}, "check failed")
		h := newDirectRun(t, "race.star", raceArgs(), outcomes, map[string]string{"judge": judgeReport("a2", "a2", "a1")}, nil)
		res := decodeRace(t, h.run())
		if res.Winner != nil {
			t.Errorf("winner %q, want null when the judge picks a failed arm", *res.Winner)
		}
	})
	t.Run("judge returned nothing", func(t *testing.T) {
		h := newDirectRun(t, "race.star", raceArgs(), passing(), nil, map[string]engine.Status{"judge": engine.StatusFailed})
		res := decodeRace(t, h.run())
		if res.Winner != nil || string(res.Judge) != "null" {
			t.Errorf("winner %v judge %s, want both null", res.Winner, res.Judge)
		}
	})
}

// TestRaceUpfrontValidation: every manifest error fails before any dispatch.
func TestRaceUpfrontValidation(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct{ name, argsJSON, want string }{
		{"no prompt", `{"arms": [{"id": "a1"}], "judge": {"model": "neon"}}`, "non-empty prompt"},
		{"no arms", `{"prompt": "P.", "judge": {"model": "neon"}}`, "non-empty arms list"},
		{"no judge", `{"prompt": "P.", "arms": [{"id": "a1", "model": "opus", "paths": ["x"], "checks": ["c"]}]}`, "needs a judge"},
		{"judge without model", `{"prompt": "P.", "arms": [{"id": "a1", "model": "opus", "paths": ["x"], "checks": ["c"]}], "judge": {}}`, "needs a judge"},
		{"duplicate arm ids", `{"prompt": "P.", "default_model": "opus", "paths": ["x"], "checks": ["c"], "arms": [{"id": "a1"}, {"id": "a1"}], "judge": {"model": "neon"}}`, "duplicate arm id a1"},
		{"arm id with slash", `{"prompt": "P.", "default_model": "opus", "paths": ["x"], "checks": ["c"], "arms": [{"id": "a/1"}], "judge": {"model": "neon"}}`, "forbidden path character"},
		{"arm id with dotdot", `{"prompt": "P.", "default_model": "opus", "paths": ["x"], "checks": ["c"], "arms": [{"id": "x/../a"}], "judge": {"model": "neon"}}`, "forbidden path character"},
		{"arm without id", `{"prompt": "P.", "default_model": "opus", "paths": ["x"], "checks": ["c"], "arms": [{}], "judge": {"model": "neon"}}`, "every arm needs an id"},
		{"arm without model", `{"prompt": "P.", "paths": ["x"], "checks": ["c"], "arms": [{"id": "a1"}], "judge": {"model": "neon"}}`, "has no model and no default_model"},
		{"arm without paths", `{"prompt": "P.", "default_model": "opus", "checks": ["c"], "arms": [{"id": "a1"}], "judge": {"model": "neon"}}`, "non-empty paths list"},
		{"arm without checks", `{"prompt": "P.", "default_model": "opus", "paths": ["x"], "arms": [{"id": "a1"}], "judge": {"model": "neon"}}`, "non-empty checks list"},
		{"absolute path", `{"prompt": "P.", "default_model": "opus", "paths": ["/x"], "checks": ["c"], "arms": [{"id": "a1"}], "judge": {"model": "neon"}}`, "is absolute"},
		{"dotdot path", `{"prompt": "P.", "default_model": "opus", "paths": ["x/../y"], "checks": ["c"], "arms": [{"id": "a1"}], "judge": {"model": "neon"}}`, "has a bad segment"},
		{"glob path", `{"prompt": "P.", "default_model": "opus", "paths": ["x/[ab]"], "checks": ["c"], "arms": [{"id": "a1"}], "judge": {"model": "neon"}}`, "is a glob pattern"},
		{"empty check", `{"prompt": "P.", "default_model": "opus", "paths": ["x"], "checks": [""], "arms": [{"id": "a1"}], "judge": {"model": "neon"}}`, "has an empty check"},
		{"empty ignore_globs entry", `{"prompt": "P.", "default_model": "opus", "paths": ["x"], "checks": ["c"], "ignore_globs": [""], "arms": [{"id": "a1"}], "judge": {"model": "neon"}}`, "has an empty ignore_globs entry"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := newDirectRun(t, "race.star", tc.argsJSON, nil, nil, nil)
			err := h.runErr()
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("err = %v, want it to contain %q", err, tc.want)
			}
			if n := h.fake.numCalls(); n != 0 {
				t.Errorf("invalid manifest dispatched %d calls, want 0", n)
			}
		})
	}
}

// TestRaceReplay: two fresh runs return identical bytes, and a resume of a
// settled race replays the journal with zero executor calls and identical
// bytes.
func TestRaceReplay(t *testing.T) {
	t.Parallel()

	outcomes := map[string]engine.DirectOutcome{
		"a1": raceOkOutcome("run-a1", "/wt/a1", "x/a.go"),
		"a2": raceOkOutcome("run-a2", "/wt/a2", "y/b.go"),
	}
	reports := map[string]string{"judge": judgeReport("a2", "a2", "a1")}
	run := func() (json.RawMessage, *directRun) {
		h := newDirectRun(t, "race.star", raceArgs(), outcomes, reports, nil)
		return h.run(), h
	}
	result1, h1 := run()
	result2, _ := run()
	if !bytes.Equal(result1, result2) {
		t.Errorf("two fresh runs differ:\n run1: %s\n run2: %s", result1, result2)
	}
	result3 := h1.resume()
	if n := h1.fake.numCalls(); n != 0 {
		t.Errorf("resume made %d executor calls, want 0", n)
	}
	if !bytes.Equal(result1, result3) {
		t.Errorf("resume result differs:\n run1: %s\nresume: %s", result1, result3)
	}
}
