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

// waveFake is the wave tests' executor: Run answers review agent() calls from
// canned report texts, RunDirect answers implement() calls from canned
// outcomes, and both record their calls.
type waveFake struct {
	mu       sync.Mutex
	calls    []engine.Call
	directs  []engine.Call
	reports  map[string]string
	outcomes map[string]engine.Outcome
}

func (f *waveFake) Run(_ context.Context, call engine.Call) (engine.Outcome, error) {
	f.mu.Lock()
	f.calls = append(f.calls, call)
	text, ok := f.reports[call.Options.Label]
	f.mu.Unlock()
	if !ok {
		return engine.Outcome{}, fmt.Errorf("no canned report for label %q", call.Options.Label)
	}
	return engine.Outcome{Status: engine.StatusOK, Text: text, RunRef: "run-" + call.Options.Label}, nil
}

func (f *waveFake) Correct(_ context.Context, _ engine.Call, _ engine.Outcome, _ string) (engine.Outcome, error) {
	return engine.Outcome{}, fmt.Errorf("no corrections in wave tests")
}

func (f *waveFake) RunDirect(_ context.Context, call engine.Call) (engine.Outcome, error) {
	f.mu.Lock()
	f.directs = append(f.directs, call)
	out, ok := f.outcomes[call.Options.Label]
	f.mu.Unlock()
	if !ok {
		return engine.Outcome{}, fmt.Errorf("no canned outcome for label %q", call.Options.Label)
	}
	return out, nil
}

func (f *waveFake) numCalls() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.calls) + len(f.directs)
}

// waveRun runs wave.star in a temp run dir against a waveFake.
type waveRun struct {
	t        *testing.T
	code     []byte
	args     json.RawMessage
	cfg      engine.Config
	fake     *waveFake
	progress *bytes.Buffer
}

const waveBaseSHA = "0000000000000000000000000000000000000000"

func newWaveRun(t *testing.T, argsJSON string, outcomes map[string]engine.Outcome, reports map[string]string) *waveRun {
	t.Helper()
	code, err := os.ReadFile("wave.star")
	if err != nil {
		t.Fatalf("reading wave.star: %v", err)
	}
	dir := t.TempDir()
	h := &waveRun{t: t, code: code, args: json.RawMessage(argsJSON), progress: &bytes.Buffer{}}
	h.fake = &waveFake{outcomes: outcomes, reports: reports}
	h.cfg = engine.Config{
		RunDir:   filepath.Join(dir, "run"),
		WorkDir:  filepath.Join(dir, "work"),
		BaseSHA:  waveBaseSHA,
		Exec:     h.fake,
		Routes:   fakeResolver{},
		Progress: h.progress,
	}
	return h
}

func (h *waveRun) run() json.RawMessage {
	h.t.Helper()
	result, err := engine.Run(context.Background(), h.cfg, h.code, "wave.star", h.args)
	if err != nil {
		h.t.Fatalf("run wave.star: %v", err)
	}
	return result
}

func (h *waveRun) runErr() error {
	h.t.Helper()
	_, err := engine.Run(context.Background(), h.cfg, h.code, "wave.star", h.args)
	return err
}

// resume reruns the same run directory with a fresh executor.
func (h *waveRun) resume() json.RawMessage {
	h.t.Helper()
	h.fake = &waveFake{outcomes: h.fake.outcomes, reports: h.fake.reports}
	h.cfg.Exec = h.fake
	return h.run()
}

func intp(n int) *int { return &n }

type waveReceipt struct {
	Status   string `json:"status"`
	RunID    string `json:"run_id"`
	Worktree string `json:"worktree"`
	BaseSHA  string `json:"base_sha"`
	ScopeOK  bool   `json:"scope_ok"`
	Checks   []struct {
		Cmd      string `json:"cmd"`
		ExitCode *int   `json:"exit_code"`
		Passed   bool   `json:"passed"`
	} `json:"checks"`
	ChangedFiles []string `json:"changed_files"`
	ReportPath   string   `json:"report_path"`
	Error        string   `json:"error"`
}

type waveResult struct {
	Packets []struct {
		ID      string      `json:"id"`
		Receipt waveReceipt `json:"receipt"`
	} `json:"packets"`
	Passed   []string `json:"passed"`
	Failed   []string `json:"failed"`
	Overlaps []struct {
		Packets []string `json:"packets"`
		Files   []string `json:"files"`
	} `json:"overlaps"`
	Reviews []struct {
		ID       string `json:"id"`
		Worktree string `json:"worktree"`
		Reviews  []struct {
			Model string `json:"model"`
			Role  string `json:"role"`
			Value string `json:"value"`
		} `json:"reviews"`
	} `json:"reviews"`
}

func decodeWave(t *testing.T, result json.RawMessage) waveResult {
	t.Helper()
	var out waveResult
	if err := json.Unmarshal(result, &out); err != nil {
		t.Fatalf("result %s: %v", result, err)
	}
	return out
}

func directByLabel(calls []engine.Call) map[string]engine.Call {
	by := map[string]engine.Call{}
	for _, c := range calls {
		by[c.Options.Label] = c
	}
	return by
}

// TestWaveUpfrontValidation: every manifest error fails before any dispatch.
func TestWaveUpfrontValidation(t *testing.T) {
	for _, tc := range []struct{ name, argsJSON, want string }{
		{"no packets", `{}`, "non-empty packets list"},
		{"duplicate ids", `{"default_model": "opus", "packets": [
			{"id": "p1", "prompt": "A.", "paths": ["a"], "checks": ["c"]},
			{"id": "p1", "prompt": "B.", "paths": ["b"], "checks": ["c"]}
		]}`, "duplicate packet id p1"},
		{"missing prompt", `{"default_model": "opus", "packets": [
			{"id": "p1", "paths": ["a"], "checks": ["c"]}
		]}`, "needs a prompt"},
		{"empty paths", `{"default_model": "opus", "packets": [
			{"id": "p1", "prompt": "A.", "paths": [], "checks": ["c"]}
		]}`, "non-empty paths list"},
		{"empty checks", `{"default_model": "opus", "packets": [
			{"id": "p1", "prompt": "A.", "paths": ["a"], "checks": []}
		]}`, "non-empty checks list"},
		{"empty check entry", `{"default_model": "opus", "packets": [
			{"id": "p1", "prompt": "A.", "paths": ["a"], "checks": [""]}
		]}`, "has an empty check"},
		{"absolute path", `{"default_model": "opus", "packets": [
			{"id": "p1", "prompt": "A.", "paths": ["/a"], "checks": ["c"]}
		]}`, "is absolute"},
		{"dotdot path", `{"default_model": "opus", "packets": [
			{"id": "p1", "prompt": "A.", "paths": ["a/../b"], "checks": ["c"]}
		]}`, "has a bad segment"},
		{"empty segment path", `{"default_model": "opus", "packets": [
			{"id": "p1", "prompt": "A.", "paths": ["a//b"], "checks": ["c"]}
		]}`, "has a bad segment"},
		{"doubled trailing slash", `{"default_model": "opus", "packets": [
			{"id": "p1", "prompt": "A.", "paths": ["a//"], "checks": ["c"]}
		]}`, "has a bad segment"},
		{"empty ignore_globs entry", `{"default_model": "opus", "packets": [
			{"id": "p1", "prompt": "A.", "paths": ["a"], "checks": ["c"], "ignore_globs": [""]}
		]}`, "has an empty ignore_globs entry"},
		{"prefix overlap", `{"default_model": "opus", "packets": [
			{"id": "p1", "prompt": "A.", "paths": ["x"], "checks": ["c"]},
			{"id": "p2", "prompt": "B.", "paths": ["x/y"], "checks": ["c"]}
		]}`, "overlaps packet p1"},
		{"equal paths overlap", `{"default_model": "opus", "packets": [
			{"id": "p1", "prompt": "A.", "paths": ["x"], "checks": ["c"]},
			{"id": "p2", "prompt": "B.", "paths": ["x"], "checks": ["c"]}
		]}`, "overlaps packet p1"},
		{"missing model", `{"packets": [
			{"id": "p1", "prompt": "A.", "paths": ["a"], "checks": ["c"]}
		]}`, "has no model and no default_model"},
		{"review without members", `{"default_model": "opus", "packets": [
			{"id": "p1", "prompt": "A.", "paths": ["a"], "checks": ["c"]}
		], "review": {}}`, "review needs a non-empty members list"},
		{"review member without model", `{"default_model": "opus", "packets": [
			{"id": "p1", "prompt": "A.", "paths": ["a"], "checks": ["c"]}
		], "review": {"members": [{"role": "Skeptic"}]}}`, "every review member needs a model"},
		{"duplicate review models", `{"default_model": "opus", "packets": [
			{"id": "p1", "prompt": "A.", "paths": ["a"], "checks": ["c"]}
		], "review": {"members": [{"model": "astra"}, {"model": "astra"}]}}`, "duplicate review member model astra"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := newWaveRun(t, tc.argsJSON, nil, nil)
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

// TestWaveParallelReceipts: a two-packet wave returns the full uniform
// receipts (one ok, one verify_failed with a nullable exit_code), maps the
// packet fields onto the direct calls, and reports passed/failed.
func TestWaveParallelReceipts(t *testing.T) {
	argsJSON := `{
		"default_model": "opus",
		"default_effort": "high",
		"packets": [
			{"id": "p1", "prompt": "Implement A.", "paths": ["a"], "checks": ["make a"]},
			{"id": "p2", "prompt": "Implement B.", "paths": ["b"], "checks": ["make b"],
			 "model": "astra", "effort": "max", "ignore_globs": ["*.log"]}
		]
	}`
	outcomes := map[string]engine.Outcome{
		"p1": {Status: engine.StatusOK, RunRef: "run-p1", Worktree: "/wt/p1", Verify: &engine.VerifyReceipt{
			Verdict: "pass", ScopeOK: true,
			Checks:       []engine.CheckResult{{Cmd: "make a", ExitCode: intp(0), Passed: true}},
			ChangedFiles: []string{"a/x.go"},
		}},
		"p2": {Status: engine.StatusVerifyFailed, RunRef: "run-p2", Worktree: "/wt/p2", Error: "check failed",
			Verify: &engine.VerifyReceipt{
				Verdict: "fail", ScopeOK: true,
				Checks:       []engine.CheckResult{{Cmd: "make b", ExitCode: nil, Passed: false}},
				ChangedFiles: []string{"b/y.go"},
			}},
	}
	h := newWaveRun(t, argsJSON, outcomes, nil)
	res := decodeWave(t, h.run())
	if len(res.Passed) != 1 || res.Passed[0] != "p1" || len(res.Failed) != 1 || res.Failed[0] != "p2" {
		t.Errorf("passed %v failed %v, want [p1] and [p2]", res.Passed, res.Failed)
	}
	if len(res.Overlaps) != 0 || len(res.Reviews) != 0 {
		t.Errorf("overlaps %v reviews %v, want both empty", res.Overlaps, res.Reviews)
	}
	if len(res.Packets) != 2 {
		t.Fatalf("packets %+v, want 2 entries", res.Packets)
	}
	r1 := res.Packets[0].Receipt
	if res.Packets[0].ID != "p1" || r1.Status != "ok" || r1.RunID != "run-p1" || r1.Worktree != "/wt/p1" ||
		r1.BaseSHA != waveBaseSHA || !r1.ScopeOK || r1.Error != "" {
		t.Errorf("p1 receipt %+v, want the full ok receipt", r1)
	}
	if len(r1.Checks) != 1 || r1.Checks[0].Cmd != "make a" || r1.Checks[0].ExitCode == nil || *r1.Checks[0].ExitCode != 0 || !r1.Checks[0].Passed {
		t.Errorf("p1 checks %+v, want make a exit 0 passed", r1.Checks)
	}
	if len(r1.ChangedFiles) != 1 || r1.ChangedFiles[0] != "a/x.go" {
		t.Errorf("p1 changed_files %v", r1.ChangedFiles)
	}
	r2 := res.Packets[1].Receipt
	if r2.Status != "verify_failed" || r2.Error != "check failed" || r2.Worktree != "/wt/p2" {
		t.Errorf("p2 receipt %+v, want the verify_failed receipt", r2)
	}
	if len(r2.Checks) != 1 || r2.Checks[0].ExitCode != nil || r2.Checks[0].Passed {
		t.Errorf("p2 checks %+v, want a null exit_code and passed false", r2.Checks)
	}
	if n := len(h.fake.directs); n != 2 {
		t.Fatalf("want 2 direct calls, got %d", n)
	}
	by := directByLabel(h.fake.directs)
	c1, ok := by["p1"]
	if !ok {
		t.Fatal("no direct call labeled p1")
	}
	if c1.Kind != engine.CallKindDirect || c1.Direct == nil {
		t.Fatalf("p1 call kind %q, want a direct call", c1.Kind)
	}
	if strings.Join(c1.Direct.Paths, ",") != "a" || strings.Join(c1.Direct.Checks, ",") != "make a" ||
		c1.Direct.BaseSHA != waveBaseSHA || c1.Direct.AllowOverlap || len(c1.Direct.IgnoreGlobs) != 0 {
		t.Errorf("p1 direct spec %+v", c1.Direct)
	}
	if c1.Options.Model != "opus" || c1.Options.Effort != "high" {
		t.Errorf("p1 model %q effort %q, want the inherited defaults", c1.Options.Model, c1.Options.Effort)
	}
	c2 := by["p2"]
	if c2.Options.Model != "astra" || c2.Options.Effort != "max" {
		t.Errorf("p2 model %q effort %q, want the packet overrides", c2.Options.Model, c2.Options.Effort)
	}
	if len(c2.Direct.IgnoreGlobs) != 1 || c2.Direct.IgnoreGlobs[0] != "*.log" {
		t.Errorf("p2 ignore_globs %v, want [*.log]", c2.Direct.IgnoreGlobs)
	}
	if !strings.Contains(h.progress.String(), "phase: implement\n") {
		t.Errorf("progress %q misses the implement phase", h.progress.String())
	}
}

// TestWaveOverlapsAndReview: two passing packets with intersecting
// changed_files produce the pure-Starlark overlap report, and the optional
// review stage runs one read-only agent() per member on each passing
// packet's worktree.
func TestWaveOverlapsAndReview(t *testing.T) {
	argsJSON := `{
		"default_model": "opus",
		"packets": [
			{"id": "p1", "prompt": "A.", "paths": ["a"], "checks": ["ca"]},
			{"id": "p2", "prompt": "B.", "paths": ["b"], "checks": ["cb"]}
		],
		"review": {
			"members": [
				{"model": "astra", "effort": "high", "role": "Skeptic"},
				{"model": "neon", "role": "Advisor"}
			],
			"contract": "Focus on correctness.",
			"artifact_dir": "review-out"
		}
	}`
	okOutcome := func(run, wt string, files ...string) engine.Outcome {
		return engine.Outcome{Status: engine.StatusOK, RunRef: run, Worktree: wt, Verify: &engine.VerifyReceipt{
			Verdict: "pass", ScopeOK: true, ChangedFiles: files,
		}}
	}
	outcomes := map[string]engine.Outcome{
		"p1": okOutcome("run-p1", "/wt/p1", "a/x.go", "shared.go"),
		"p2": okOutcome("run-p2", "/wt/p2", "b/y.go", "shared.go"),
	}
	reports := map[string]string{
		"review-p1-astra": "P1 skeptic report.",
		"review-p1-neon":  "P1 advisor report.",
		"review-p2-astra": "P2 skeptic report.",
		"review-p2-neon":  "P2 advisor report.",
	}
	h := newWaveRun(t, argsJSON, outcomes, reports)
	res := decodeWave(t, h.run())
	if len(res.Passed) != 2 || len(res.Failed) != 0 {
		t.Errorf("passed %v failed %v, want both passing", res.Passed, res.Failed)
	}
	if len(res.Overlaps) != 1 || strings.Join(res.Overlaps[0].Packets, ",") != "p1,p2" ||
		len(res.Overlaps[0].Files) != 1 || res.Overlaps[0].Files[0] != "shared.go" {
		t.Errorf("overlaps %+v, want one p1/p2 overlap on shared.go", res.Overlaps)
	}
	if len(res.Reviews) != 2 {
		t.Fatalf("reviews %+v, want one entry per passing packet", res.Reviews)
	}
	if res.Reviews[0].ID != "p1" || res.Reviews[0].Worktree != "/wt/p1" || len(res.Reviews[0].Reviews) != 2 {
		t.Errorf("reviews[0] %+v", res.Reviews[0])
	}
	if res.Reviews[0].Reviews[0].Model != "astra" || res.Reviews[0].Reviews[0].Role != "Skeptic" ||
		res.Reviews[0].Reviews[0].Value != "P1 skeptic report." {
		t.Errorf("reviews[0].reviews[0] %+v", res.Reviews[0].Reviews[0])
	}
	if res.Reviews[1].Reviews[1].Model != "neon" || res.Reviews[1].Reviews[1].Role != "Advisor" ||
		res.Reviews[1].Reviews[1].Value != "P2 advisor report." {
		t.Errorf("reviews[1].reviews[1] %+v", res.Reviews[1].Reviews[1])
	}
	if n := len(h.fake.calls); n != 4 {
		t.Fatalf("want 4 review agent calls, got %d", n)
	}
	by := directByLabel(h.fake.calls)
	c := by["review-p1-astra"]
	if c.Options.Model != "astra" || c.Options.Effort != "high" {
		t.Errorf("review call model %q effort %q", c.Options.Model, c.Options.Effort)
	}
	if c.Options.Artifact != "review-out/p1-astra.md" {
		t.Errorf("review artifact %q, want review-out/p1-astra.md", c.Options.Artifact)
	}
	for _, part := range []string{
		"Worktree: /wt/p1", "a/x.go, shared.go", "Focus on correctness.", "You are the Skeptic.", "edit no files",
	} {
		if !strings.Contains(c.Prompt, part) {
			t.Errorf("review prompt misses %q:\n%s", part, c.Prompt)
		}
	}
	p := h.progress.String()
	ii, ir := strings.Index(p, "phase: implement\n"), strings.Index(p, "phase: review\n")
	if ii < 0 || ir < 0 || ii > ir {
		t.Errorf("progress %q misses the ordered implement and review phases", p)
	}
}

// TestWaveAllowOverlap: packets that pass allow_overlap=True race on the
// same paths; the upfront disjointness check exempts them.
func TestWaveAllowOverlap(t *testing.T) {
	argsJSON := `{
		"default_model": "opus",
		"packets": [
			{"id": "p1", "prompt": "A.", "paths": ["x"], "checks": ["c"], "allow_overlap": true},
			{"id": "p2", "prompt": "B.", "paths": ["x"], "checks": ["c"], "allow_overlap": true}
		]
	}`
	outcomes := map[string]engine.Outcome{
		"p1": {Status: engine.StatusOK, RunRef: "run-p1", Worktree: "/wt/p1", Verify: &engine.VerifyReceipt{Verdict: "pass", ScopeOK: true}},
		"p2": {Status: engine.StatusOK, RunRef: "run-p2", Worktree: "/wt/p2", Verify: &engine.VerifyReceipt{Verdict: "pass", ScopeOK: true}},
	}
	h := newWaveRun(t, argsJSON, outcomes, nil)
	res := decodeWave(t, h.run())
	if len(res.Passed) != 2 {
		t.Errorf("passed %v, want both racing packets to pass", res.Passed)
	}
	if n := len(h.fake.directs); n != 2 {
		t.Errorf("want 2 racing direct calls, got %d", n)
	}
	for _, c := range h.fake.directs {
		if !c.Direct.AllowOverlap {
			t.Errorf("call %s: allow_overlap not propagated", c.Options.Label)
		}
	}
}

// TestWaveReplay: two fresh runs return identical bytes, and a resume of a
// wave whose packets all settled terminally (ok or verify_failed) replays
// with zero executor calls and identical bytes.
func TestWaveReplay(t *testing.T) {
	argsJSON := `{
		"default_model": "opus",
		"packets": [
			{"id": "p1", "prompt": "A.", "paths": ["a"], "checks": ["ca"]},
			{"id": "p2", "prompt": "B.", "paths": ["b"], "checks": ["cb"]}
		]
	}`
	outcomes := map[string]engine.Outcome{
		"p1": {Status: engine.StatusOK, RunRef: "run-p1", Worktree: "/wt/p1", Verify: &engine.VerifyReceipt{
			Verdict: "pass", ScopeOK: true, ChangedFiles: []string{"a/x.go"},
		}},
		"p2": {Status: engine.StatusVerifyFailed, RunRef: "run-p2", Worktree: "/wt/p2", Error: "check failed",
			Verify: &engine.VerifyReceipt{Verdict: "fail", ScopeOK: true, ChangedFiles: []string{"b/y.go"}}},
	}
	run := func() (json.RawMessage, *waveRun) {
		h := newWaveRun(t, argsJSON, outcomes, nil)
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

// TestWaveTrailingSlashPaths: directory paths with a single trailing slash
// pass the upfront preflight and reach implement(), which normalizes them
// before keying and dispatch.
func TestWaveTrailingSlashPaths(t *testing.T) {
	argsJSON := `{
		"default_model": "opus",
		"packets": [
			{"id": "p1", "prompt": "A.", "paths": ["pkg/slug/"], "checks": ["ca"]},
			{"id": "p2", "prompt": "B.", "paths": ["other/"], "checks": ["cb"]}
		]
	}`
	outcomes := map[string]engine.Outcome{
		"p1": {Status: engine.StatusOK, RunRef: "run-p1", Worktree: "/wt/p1", Verify: &engine.VerifyReceipt{
			Verdict: "pass", ScopeOK: true, ChangedFiles: []string{"pkg/slug/x.go"},
		}},
		"p2": {Status: engine.StatusOK, RunRef: "run-p2", Worktree: "/wt/p2", Verify: &engine.VerifyReceipt{
			Verdict: "pass", ScopeOK: true, ChangedFiles: []string{"other/y.go"},
		}},
	}
	h := newWaveRun(t, argsJSON, outcomes, nil)
	res := decodeWave(t, h.run())
	if len(res.Passed) != 2 || len(res.Failed) != 0 {
		t.Errorf("passed %v failed %v, want both packets passing", res.Passed, res.Failed)
	}
	by := directByLabel(h.fake.directs)
	if got := by["p1"].Direct.Paths; len(got) != 1 || got[0] != "pkg/slug" {
		t.Errorf("p1 dispatched paths = %v, want [pkg/slug] normalized", got)
	}
	if got := by["p2"].Direct.Paths; len(got) != 1 || got[0] != "other" {
		t.Errorf("p2 dispatched paths = %v, want [other] normalized", got)
	}
}
