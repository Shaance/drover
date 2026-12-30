package engine

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
)

// fakeDirect is a fakeExec that also implements DirectExecutor: RunDirect
// answers from canned per-label outcomes (or Go errors) and records the
// direct calls separately from the review calls.
type fakeDirect struct {
	fakeExec
	mu       sync.Mutex
	directs  []DirectCall
	outcomes map[string]DirectOutcome
	errs     map[string]error
}

func (f *fakeDirect) RunDirect(_ context.Context, call DirectCall) (DirectOutcome, error) {
	f.mu.Lock()
	f.directs = append(f.directs, call)
	out, ok := f.outcomes[call.Label]
	err := f.errs[call.Label]
	f.mu.Unlock()
	if err != nil {
		return DirectOutcome{}, err
	}
	if !ok {
		return DirectOK("", "run-"+call.Label, "/wt/"+call.Label,
			VerifyReceipt{Verdict: "pass", ScopeOK: true}), nil
	}
	return out, nil
}

func (f *fakeDirect) numDirects() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.directs)
}

func intPtr(n int) *int { return &n }

// directConfig is a test config with the pinned base SHA implement() needs.
func directConfig(t *testing.T, exec Executor, res Resolver) Config {
	t.Helper()
	cfg := testConfig(t, exec, res)
	cfg.BaseSHA = strings.Repeat("1", 40)
	return cfg
}

const twoImplementScript = `def main():
    rs = parallel([
        lambda: implement("do a", model="m", paths=["a"], checks=["make a"], label="a"),
        lambda: implement("do b", model="m", paths=["b"], checks=["make b"], label="b"),
    ])
    return rs
`

// TestImplementParallelReceipts: two sibling implement() calls in one
// parallel() both succeed and return the full uniform receipt dict,
// including a nullable exit_code; the journal carries the additive
// kind/worktree/verify fields and ReadState projects them.
func TestImplementParallelReceipts(t *testing.T) {
	t.Parallel()

	fake := &fakeDirect{outcomes: map[string]DirectOutcome{
		"a": DirectOK("", "run-a", "/wt/a", VerifyReceipt{
			Verdict: "pass", ScopeOK: true,
			Checks:       []CheckResult{{Cmd: "make a", ExitCode: intPtr(0), Passed: true}},
			ChangedFiles: []string{"a/x.go"},
		}),
		"b": DirectOK("", "run-b", "/wt/b", VerifyReceipt{
			Verdict: "pass", ScopeOK: true,
			Checks:       []CheckResult{{Cmd: "make b", ExitCode: nil, Passed: false}},
			ChangedFiles: []string{"b/y.go"},
		}),
	}}
	cfg := directConfig(t, fake, fakeResolver{})
	result, err := runScript(t, cfg, twoImplementScript, "")
	if err != nil {
		t.Fatalf("run: %v", err)
	}
	base := strings.Repeat("1", 40)
	assertJSONEqual(t, "result", result, `[
		{"status":"ok","run_id":"run-a","worktree":"/wt/a","base_sha":"`+base+`","scope_ok":true,
		 "checks":[{"cmd":"make a","exit_code":0,"passed":true}],"changed_files":["a/x.go"],
		 "report_path":"","error":""},
		{"status":"ok","run_id":"run-b","worktree":"/wt/b","base_sha":"`+base+`","scope_ok":true,
		 "checks":[{"cmd":"make b","exit_code":null,"passed":false}],"changed_files":["b/y.go"],
		 "report_path":"","error":""}
	]`)
	if n := fake.numDirects(); n != 2 {
		t.Fatalf("want 2 direct calls, got %d", n)
	}
	for _, c := range fake.directs {
		if c.Direct.BaseSHA() != base || c.Attempt != 1 || c.Reattached {
			t.Errorf("call %s: base %q attempt %d reattached %v", c.Path, c.Direct.BaseSHA(), c.Attempt, c.Reattached)
		}
	}
	lines := readJournal(t, cfg.RunDir)
	for _, d := range dispatchesOf(lines) {
		if d.Kind != CallKindDirect {
			t.Errorf("dispatch %s: kind %q, want direct", d.Path, d.Kind)
		}
	}
	settles := settlesOf(lines)
	if len(settles) != 2 || settles[0].Worktree == "" || settles[0].Verify == nil {
		t.Errorf("settles %+v, want worktree and verify on each", settles)
	}
	states, err := ReadState(cfg.RunDir)
	if err != nil {
		t.Fatalf("ReadState: %v", err)
	}
	for _, cs := range states {
		if cs.Kind != CallKindDirect || cs.Worktree == "" || cs.Verify == nil || cs.Status != StatusOK {
			t.Errorf("state %+v, want kind direct with worktree, verify and ok", cs)
		}
	}
}

// TestImplementOverlapGuard: sibling implement() calls with pairwise
// overlapping paths inside one parallel() are refused before the conflicting
// sibling launches; allow_overlap=True permits the race; calls outside a
// parallel() frame are not guarded.
func TestImplementOverlapGuard(t *testing.T) {
	t.Parallel()

	t.Run("prefix overlap rejected", func(t *testing.T) {
		script := `def main():
    return parallel([
        lambda: implement("do a", model="m", paths=["x"], checks=["c"], label="a"),
        lambda: implement("do b", model="m", paths=["x/y"], checks=["c"], label="b"),
    ])
`
		fake := &fakeDirect{}
		cfg := directConfig(t, fake, fakeResolver{})
		_, err := runScript(t, cfg, script, "")
		if err == nil || !strings.Contains(err.Error(), "overlap") {
			t.Fatalf("err = %v, want an overlap refusal", err)
		}
		if n := fake.numDirects(); n > 1 {
			t.Errorf("conflicting sibling launched: %d direct calls, want at most 1", n)
		}
	})
	t.Run("equal paths rejected", func(t *testing.T) {
		script := `def main():
    return parallel([
        lambda: implement("do a", model="m", paths=["x"], checks=["c"], label="a"),
        lambda: implement("do b", model="m", paths=["x"], checks=["c"], label="b"),
    ])
`
		fake := &fakeDirect{}
		cfg := directConfig(t, fake, fakeResolver{})
		if _, err := runScript(t, cfg, script, ""); err == nil || !strings.Contains(err.Error(), "overlap") {
			t.Fatalf("err = %v, want an overlap refusal", err)
		}
	})
	t.Run("allow_overlap permits the race", func(t *testing.T) {
		script := `def main():
    return parallel([
        lambda: implement("do a", model="m", paths=["x"], checks=["c"], label="a", allow_overlap=True),
        lambda: implement("do b", model="m", paths=["x"], checks=["c"], label="b", allow_overlap=True),
    ])
`
		fake := &fakeDirect{}
		cfg := directConfig(t, fake, fakeResolver{})
		if _, err := runScript(t, cfg, script, ""); err != nil {
			t.Fatalf("run: %v", err)
		}
		if n := fake.numDirects(); n != 2 {
			t.Errorf("want 2 direct calls racing, got %d", n)
		}
	})
	t.Run("sequential calls outside parallel are unguarded", func(t *testing.T) {
		script := `def main():
    a = implement("do a", model="m", paths=["x"], checks=["c"], label="a")
    b = implement("do b", model="m", paths=["x/y"], checks=["c"], label="b")
    return [a, b]
`
		fake := &fakeDirect{}
		cfg := directConfig(t, fake, fakeResolver{})
		if _, err := runScript(t, cfg, script, ""); err != nil {
			t.Fatalf("run: %v", err)
		}
		if n := fake.numDirects(); n != 2 {
			t.Errorf("want 2 direct calls, got %d", n)
		}
	})
}

// TestPipelineOverlapGuard: sibling implement() calls across pipeline items
// with pairwise overlapping paths are refused before the conflicting item
// launches, exactly like parallel() siblings; allow_overlap=True permits the
// race; disjoint paths across items still pass.
func TestPipelineOverlapGuard(t *testing.T) {
	t.Parallel()

	t.Run("prefix overlap across items rejected", func(t *testing.T) {
		script := `def main():
    return pipeline(["a", "b"], lambda item, idx: implement("do " + item, model="m", paths=["x" if item == "a" else "x/y"], checks=["c"], label=item))
`
		fake := &fakeDirect{}
		cfg := directConfig(t, fake, fakeResolver{})
		_, err := runScript(t, cfg, script, "")
		if err == nil || !strings.Contains(err.Error(), "overlap") {
			t.Fatalf("err = %v, want an overlap refusal", err)
		}
		if n := fake.numDirects(); n > 1 {
			t.Errorf("conflicting sibling launched: %d direct calls, want at most 1", n)
		}
	})
	t.Run("allow_overlap permits the race across items", func(t *testing.T) {
		script := `def main():
    return pipeline(["a", "b"], lambda item, idx: implement("do " + item, model="m", paths=["x"], checks=["c"], label=item, allow_overlap=True))
`
		fake := &fakeDirect{}
		cfg := directConfig(t, fake, fakeResolver{})
		if _, err := runScript(t, cfg, script, ""); err != nil {
			t.Fatalf("run: %v", err)
		}
		if n := fake.numDirects(); n != 2 {
			t.Errorf("want 2 direct calls racing, got %d", n)
		}
	})
	t.Run("disjoint paths across items pass", func(t *testing.T) {
		script := `def main():
    return pipeline(["a", "b"], lambda item, idx: implement("do " + item, model="m", paths=["x/" + item], checks=["c"], label=item))
`
		fake := &fakeDirect{}
		cfg := directConfig(t, fake, fakeResolver{})
		if _, err := runScript(t, cfg, script, ""); err != nil {
			t.Fatalf("run: %v", err)
		}
		if n := fake.numDirects(); n != 2 {
			t.Errorf("want 2 direct calls, got %d", n)
		}
	})
}

// TestPipelineStagePathScope: the path-reservation owner inside a pipeline()
// frame is the ITEM, not the call. Sequential stages of one item may call
// implement() on the same paths (they run one after another), while
// different items — concurrent — still refuse overlapping paths, and
// siblings inside a parallel() nested in a stage still refuse each other
// (parallel() children reserve by call key, not by the item owner).
func TestPipelineStagePathScope(t *testing.T) {
	t.Parallel()

	t.Run("sequential stages of one item share its paths", func(t *testing.T) {
		script := `def main():
    def stage0(item, idx):
        return implement("do " + item, model="m", paths=["x/" + item], checks=["c"], label=item + "-0")
    def stage1(prev, item, idx):
        return implement("redo " + item, model="m", paths=["x/" + item], checks=["c"], label=item + "-1")
    return pipeline(["a", "b"], stage0, stage1)
`
		fake := &fakeDirect{}
		cfg := directConfig(t, fake, fakeResolver{})
		if _, err := runScript(t, cfg, script, ""); err != nil {
			t.Fatalf("run: %v", err)
		}
		if n := fake.numDirects(); n != 4 {
			t.Errorf("direct calls = %d, want 4 (2 items x 2 stages on the item's own paths)", n)
		}
	})

	t.Run("different items still refuse overlapping paths in later stages", func(t *testing.T) {
		script := `def main():
    def stage0(item, idx):
        return implement("do " + item, model="m", paths=["x/" + item], checks=["c"], label=item + "-0")
    def stage1(prev, item, idx):
        return implement("redo " + item, model="m", paths=["x"], checks=["c"], label=item + "-1")
    return pipeline(["a", "b"], stage0, stage1)
`
		fake := &fakeDirect{}
		cfg := directConfig(t, fake, fakeResolver{})
		_, err := runScript(t, cfg, script, "")
		if err == nil || !strings.Contains(err.Error(), "overlap") {
			t.Fatalf("err = %v, want an overlap refusal between items", err)
		}
		// Both stage-0 calls are disjoint and may launch; the two stage-1
		// calls target the same path under different item owners, so at most
		// one of them ever launches.
		stage1 := 0
		for _, c := range fake.directs {
			if strings.HasSuffix(c.Label, "-1") {
				stage1++
			}
		}
		if stage1 > 1 {
			t.Errorf("stage-1 direct calls = %d, want at most 1 (overlapping items never both launch)", stage1)
		}
	})

	t.Run("parallel siblings inside a stage still refuse each other", func(t *testing.T) {
		script := `def main():
    def stage0(item, idx):
        return parallel([
            lambda: implement("do a", model="m", paths=["x"], checks=["c"], label="a"),
            lambda: implement("do b", model="m", paths=["x"], checks=["c"], label="b"),
        ])
    return pipeline(["only"], stage0)
`
		fake := &fakeDirect{}
		cfg := directConfig(t, fake, fakeResolver{})
		_, err := runScript(t, cfg, script, "")
		if err == nil || !strings.Contains(err.Error(), "overlap") {
			t.Fatalf("err = %v, want an overlap refusal between parallel siblings in a stage", err)
		}
		if n := fake.numDirects(); n > 1 {
			t.Errorf("direct calls = %d, want at most 1 (siblings reserve by call key, not the item owner)", n)
		}
	})
}

// TestImplementValidation: bad implement() arguments fail fast with zero
// executor calls.
func TestImplementValidation(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct{ name, script, want string }{
		{"empty prompt", `def main():
    return implement("", model="m", paths=["a"], checks=["c"])
`, "prompt"},
		{"empty model", `def main():
    return implement("p", model="", paths=["a"], checks=["c"])
`, "model"},
		{"missing paths", `def main():
    return implement("p", model="m", checks=["c"])
`, "paths"},
		{"empty paths", `def main():
    return implement("p", model="m", paths=[], checks=["c"])
`, "paths"},
		{"absolute path", `def main():
    return implement("p", model="m", paths=["/a"], checks=["c"])
`, "absolute"},
		{"dotdot path", `def main():
    return implement("p", model="m", paths=["a/../b"], checks=["c"])
`, ".."},
		{"empty segment", `def main():
    return implement("p", model="m", paths=["a//b"], checks=["c"])
`, "empty segment"},
		{"missing checks", `def main():
    return implement("p", model="m", paths=["a"])
`, "checks"},
		{"empty checks", `def main():
    return implement("p", model="m", paths=["a"], checks=[])
`, "checks"},
		{"empty check", `def main():
    return implement("p", model="m", paths=["a"], checks=[""])
`, "checks[0]"},
		{"empty ignore_globs entry", `def main():
    return implement("p", model="m", paths=["a"], checks=["c"], ignore_globs=[""])
`, "ignore_globs[0]"},
		{"schema rejected", `def main():
    return implement("p", model="m", paths=["a"], checks=["c"], schema={"type": "object"})
`, "not supported by implement()"},
		{"artifact rejected", `def main():
    return implement("p", model="m", paths=["a"], checks=["c"], artifact="out.md")
`, "not supported by implement()"},
		{"unknown option", `def main():
    return implement("p", model="m", paths=["a"], checks=["c"], bogus=1)
`, "unknown option"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fake := &fakeDirect{}
			cfg := directConfig(t, fake, fakeResolver{})
			_, err := runScript(t, cfg, tc.script, "")
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("err = %v, want it to contain %q", err, tc.want)
			}
			if n := fake.numDirects(); n != 0 {
				t.Errorf("validation failure dispatched %d direct calls, want 0", n)
			}
		})
	}
}

// TestImplementCleanTracks: the CleanTracks check runs once, lazily on the
// first direct dispatch: it refuses a dirty tracked checkout for implement()
// while agent() ignores it, and a fully replayed resume never runs it.
func TestImplementCleanTracks(t *testing.T) {
	t.Parallel()

	dirty := errors.New("dirty tracked checkout")
	t.Run("implement refused, agent ignored", func(t *testing.T) {
		var cleans int
		fake := &fakeDirect{}
		cfg := directConfig(t, fake, fakeResolver{})
		cfg.CleanTracks = func(context.Context) error { cleans++; return dirty }
		if _, err := runScript(t, cfg, `def main():
    return implement("p", model="m", paths=["a"], checks=["c"], label="a")
`, ""); err == nil || !strings.Contains(err.Error(), "dirty tracked checkout") {
			t.Fatalf("err = %v, want the clean-tracks refusal", err)
		}
		if cleans != 1 {
			t.Errorf("CleanTracks ran %d times, want 1", cleans)
		}
		if n := fake.numDirects(); n != 0 {
			t.Errorf("refused run dispatched %d direct calls, want 0", n)
		}
		// A review-only run never consults CleanTracks.
		cfg2 := directConfig(t, &fakeExec{}, fakeResolver{})
		cfg2.CleanTracks = func(context.Context) error { cleans++; return dirty }
		if _, err := runScript(t, cfg2, `def main():
    return agent("p", model="m", label="r")
`, ""); err != nil {
			t.Fatalf("agent run: %v", err)
		}
		if cleans != 1 {
			t.Errorf("agent() consulted CleanTracks: %d runs, want 1", cleans)
		}
	})
	t.Run("once across sibling calls", func(t *testing.T) {
		var cleans int
		fake := &fakeDirect{}
		cfg := directConfig(t, fake, fakeResolver{})
		cfg.CleanTracks = func(context.Context) error { cleans++; return dirty }
		_, _ = runScript(t, cfg, twoImplementScript, "")
		if cleans != 1 {
			t.Errorf("CleanTracks ran %d times for two calls, want 1", cleans)
		}
	})
	t.Run("terminal replay never checks", func(t *testing.T) {
		fake := &fakeDirect{}
		cfg := directConfig(t, fake, fakeResolver{})
		cfg.CleanTracks = func(context.Context) error { return nil }
		script := `def main():
    return implement("p", model="m", paths=["a"], checks=["c"], label="a")
`
		result1, err := runScript(t, cfg, script, "")
		if err != nil {
			t.Fatalf("run 1: %v", err)
		}
		var cleans int
		cfg.CleanTracks = func(context.Context) error { cleans++; return dirty }
		result2, err := runScript(t, cfg, script, "")
		if err != nil {
			t.Fatalf("resume: %v", err)
		}
		if cleans != 0 {
			t.Errorf("replayed resume ran CleanTracks %d times, want 0", cleans)
		}
		if string(result1) != string(result2) {
			t.Errorf("resume result differs: %s vs %s", result1, result2)
		}
	})
}

// TestImplementVerifyFailedTerminal: verify_failed settles with its worktree
// and verify receipt, and a resume replays the identical receipt dict with
// zero executor calls and no second dispatch line.
func TestImplementVerifyFailedTerminal(t *testing.T) {
	t.Parallel()

	script := `def main():
    return implement("p", model="m", paths=["a"], checks=["make"], label="a")
`
	fake1 := &fakeDirect{outcomes: map[string]DirectOutcome{
		"a": DirectVerifyFailed("", "run-a", "/wt/a", VerifyReceipt{
			Verdict: "fail", ScopeOK: true,
			Checks:       []CheckResult{{Cmd: "make", ExitCode: intPtr(1), Passed: false}},
			ChangedFiles: []string{"a/x.go"}}, "check failed"),
	}}
	cfg := directConfig(t, fake1, fakeResolver{})
	result1, err := runScript(t, cfg, script, "")
	if err != nil {
		t.Fatalf("run 1: %v", err)
	}
	assertJSONEqual(t, "run 1 result", result1, `{
		"status":"verify_failed","run_id":"run-a","worktree":"/wt/a",
		"base_sha":"`+strings.Repeat("1", 40)+`","scope_ok":true,
		"checks":[{"cmd":"make","exit_code":1,"passed":false}],
		"changed_files":["a/x.go"],"report_path":"","error":"check failed"}`)
	settles := settlesOf(readJournal(t, cfg.RunDir))
	if len(settles) != 1 || settles[0].Status != StatusVerifyFailed || settles[0].Worktree != "/wt/a" || settles[0].Verify == nil {
		t.Fatalf("settles %+v, want one verify_failed settle with worktree and verify", settles)
	}
	fake2 := &fakeDirect{}
	cfg.Exec = fake2
	result2, err := runScript(t, cfg, script, "")
	if err != nil {
		t.Fatalf("resume: %v", err)
	}
	if n := fake2.numDirects(); n != 0 {
		t.Errorf("resume made %d direct calls, want 0 (terminal)", n)
	}
	if string(result1) != string(result2) {
		t.Errorf("resume receipt differs:\n run1: %s\nresume: %s", result1, result2)
	}
	if n := len(dispatchesOf(readJournal(t, cfg.RunDir))); n != 1 {
		t.Errorf("journal holds %d dispatch lines, want 1", n)
	}
}

// TestImplementFailedRetried: a failed direct call returns its failed
// receipt dict in the current run (never None) and is retried at attempt+1
// on the next run.
func TestImplementFailedRetried(t *testing.T) {
	t.Parallel()

	script := `def main():
    return implement("p", model="m", paths=["a"], checks=["c"], label="a")
`
	fake1 := &fakeDirect{outcomes: map[string]DirectOutcome{
		"a": DirectFailed("", "run-a", "", "launch failed"),
	}}
	cfg := directConfig(t, fake1, fakeResolver{})
	result1, err := runScript(t, cfg, script, "")
	if err != nil {
		t.Fatalf("run 1: %v", err)
	}
	assertJSONEqual(t, "run 1 result", result1, `{
		"status":"failed","run_id":"run-a","worktree":"",
		"base_sha":"`+strings.Repeat("1", 40)+`","scope_ok":false,
		"checks":[],"changed_files":[],"report_path":"","error":"launch failed"}`)
	fake2 := &fakeDirect{}
	cfg.Exec = fake2
	result2, err := runScript(t, cfg, script, "")
	if err != nil {
		t.Fatalf("run 2: %v", err)
	}
	if n := fake2.numDirects(); n != 1 {
		t.Fatalf("run 2: want 1 direct call, got %d", n)
	}
	if c := fake2.directs[0]; c.Attempt != 2 || c.Reattached {
		t.Errorf("run 2 call: attempt %d reattached %v, want attempt 2 fresh", c.Attempt, c.Reattached)
	}
	var got struct {
		Status string `json:"status"`
	}
	if err := json.Unmarshal(result2, &got); err != nil || got.Status != "ok" {
		t.Errorf("run 2 result %s, want status ok", result2)
	}
}

// TestImplementReattachOpenAttempt: a Go error mid-attempt leaves the
// dispatch line open; the resume re-attaches with Reattached true and the
// same attempt, writing no second dispatch line.
func TestImplementReattachOpenAttempt(t *testing.T) {
	t.Parallel()

	script := `def main():
    return implement("p", model="m", paths=["a"], checks=["c"], label="a")
`
	fake1 := &fakeDirect{errs: map[string]error{"a": errors.New("crash mid-attempt")}}
	cfg := directConfig(t, fake1, fakeResolver{})
	if _, err := runScript(t, cfg, script, ""); err == nil {
		t.Fatal("run 1: want an error")
	}
	lines := readJournal(t, cfg.RunDir)
	if len(dispatchesOf(lines)) != 1 || len(settlesOf(lines)) != 0 {
		t.Fatalf("run 1 journal %+v, want one open dispatch", lines)
	}
	fake2 := &fakeDirect{}
	cfg.Exec = fake2
	if _, err := runScript(t, cfg, script, ""); err != nil {
		t.Fatalf("run 2: %v", err)
	}
	if n := fake2.numDirects(); n != 1 {
		t.Fatalf("run 2: want 1 direct call, got %d", n)
	}
	if c := fake2.directs[0]; !c.Reattached || c.Attempt != 1 {
		t.Errorf("run 2 call: reattached %v attempt %d, want re-attached attempt 1", c.Reattached, c.Attempt)
	}
	if n := len(dispatchesOf(readJournal(t, cfg.RunDir))); n != 1 {
		t.Errorf("journal holds %d dispatch lines, want 1 (no second line on re-attach)", n)
	}
}

// TestImplementV0JournalCompat: review calls keep their v0 journal bytes
// (no kind/worktree/verify fields) and replay identically, while direct
// calls write the additive fields.
func TestImplementV0JournalCompat(t *testing.T) {
	t.Parallel()

	script := `def main():
    return agent("p", model="m", label="r")
`
	fake1 := &fakeExec{}
	cfg := testConfig(t, fake1, fakeResolver{})
	result1, err := runScript(t, cfg, script, "")
	if err != nil {
		t.Fatalf("run 1: %v", err)
	}
	data, err := os.ReadFile(filepath.Join(cfg.RunDir, "journal.jsonl"))
	if err != nil {
		t.Fatalf("reading journal: %v", err)
	}
	for _, absent := range []string{`"kind"`, `"worktree"`, `"verify"`} {
		if strings.Contains(string(data), absent) {
			t.Errorf("v0 review journal contains %s: %s", absent, data)
		}
	}
	fake2 := &fakeExec{}
	cfg.Exec = fake2
	result2, err := runScript(t, cfg, script, "")
	if err != nil {
		t.Fatalf("resume: %v", err)
	}
	if n := fake2.numCalls(); n != 0 {
		t.Errorf("resume made %d calls, want 0", n)
	}
	if string(result1) != string(result2) {
		t.Errorf("resume result differs: %s vs %s", result1, result2)
	}
}

// TestImplementTrailingSlashPath: a single trailing slash on a directory path
// is accepted and normalized away before the call is keyed and dispatched,
// while doubled slashes, dot segments and absolute paths stay refused.
func TestImplementTrailingSlashPath(t *testing.T) {
	t.Parallel()

	fake := &fakeDirect{}
	cfg := directConfig(t, fake, fakeResolver{})
	_, err := runScript(t, cfg, `def main():
    return implement("p", model="m", paths=["pkg/slug/"], checks=["c"], label="a")
`, "")
	if err != nil {
		t.Fatalf("run: %v", err)
	}
	if n := fake.numDirects(); n != 1 {
		t.Fatalf("direct calls = %d, want 1", n)
	}
	if got := fake.directs[0].Direct.Paths(); len(got) != 1 || got[0] != "pkg/slug" {
		t.Errorf("dispatched paths = %v, want [pkg/slug] normalized", got)
	}
	for _, bad := range []string{"/", "pkg//", "pkg//slug", "./pkg", "pkg/./slug", "pkg/../slug"} {
		fake2 := &fakeDirect{}
		cfg2 := directConfig(t, fake2, fakeResolver{})
		script := `def main():
    return implement("p", model="m", paths=["` + bad + `"], checks=["c"])
`
		if _, err := runScript(t, cfg2, script, ""); err == nil {
			t.Errorf("path %q accepted, want refused", bad)
		}
		if n := fake2.numDirects(); n != 0 {
			t.Errorf("path %q dispatched %d calls, want 0", bad, n)
		}
	}
}

// TestPathScopeNestedChain pins the reservation chain directly: a nested
// parallel() frame's scope checks and registers across all enclosing scopes,
// so an overlap is refused in either reservation order.
func TestPathScopeNestedChain(t *testing.T) {
	t.Parallel()

	root := newPathScope(nil)
	child := newPathScope(root)
	grandchild := newPathScope(child)
	// Outer reserves first, nested second: the nested reserve sees the root.
	if err := root.reserve("a", []string{"src"}, false); err != nil {
		t.Fatalf("root reserve: %v", err)
	}
	if err := child.reserve("b", []string{"src/a"}, false); err == nil {
		t.Error("nested reserve after outer: overlap accepted, want refused")
	}
	if err := grandchild.reserve("c", []string{"src"}, false); err == nil {
		t.Error("grandchild reserve after outer: overlap accepted, want refused")
	}
	// Nested reserves first, outer second: the outer reserve sees the chain.
	root2 := newPathScope(nil)
	child2 := newPathScope(root2)
	if err := child2.reserve("b", []string{"src/a"}, false); err != nil {
		t.Fatalf("child reserve: %v", err)
	}
	if err := root2.reserve("a", []string{"src"}, false); err == nil {
		t.Error("outer reserve after nested: overlap accepted, want refused")
	}
	// Disjoint paths across the chain still pass, and allow_overlap opts out.
	root3 := newPathScope(nil)
	child3 := newPathScope(root3)
	if err := root3.reserve("a", []string{"src"}, false); err != nil {
		t.Fatalf("root reserve: %v", err)
	}
	if err := child3.reserve("b", []string{"docs"}, false); err != nil {
		t.Errorf("disjoint nested reserve: %v", err)
	}
	if err := child3.reserve("c", []string{"src"}, true); err != nil {
		t.Errorf("allow_overlap reserve: %v", err)
	}
	// The same key re-reserving keeps its own reservation.
	if err := root3.reserve("a", []string{"src"}, false); err != nil {
		t.Errorf("same-key re-reserve: %v", err)
	}
}

// TestDirectSpecMutationCannotBypassOverlap pins the executor-boundary
// invariant: an executor mutating the slice its own Direct.Paths() call
// returned must not corrupt the reservation a sibling's overlap check reads.
func TestDirectSpecMutationCannotBypassOverlap(t *testing.T) {
	t.Parallel()

	const base = "0123456789abcdef0123456789abcdef01234567"
	spec, err := NewDirectSpec(base, []string{"src"}, []string{"make"}, []string{"*.tmp"}, false)
	if err != nil {
		t.Fatalf("NewDirectSpec: %v", err)
	}
	root := newPathScope(nil)
	// Call A reserves through the accessor, exactly as dispatchDirect does.
	if err := root.reserve("a", spec.Paths(), spec.AllowOverlap()); err != nil {
		t.Fatalf("reserve a: %v", err)
	}
	// The executor mutates the path slice handed to its own call.
	call := DirectCall{Key: "a", Direct: spec}
	call.Direct.Paths()[0] = "other"
	// Sibling B reserving a path overlapping A's original reservation must
	// still be refused.
	if err := root.reserve("b", []string{"src/file.go"}, false); err == nil {
		t.Error("overlap accepted after the executor mutated its Paths() result, want refused")
	}
}

// TestCheckRelPathRejectsGlobs: implement() paths are literal file or
// directory prefixes; a glob metacharacter is rejected upfront with an error
// naming the literal-prefix rule, so no call ever dispatches a pattern herder
// would interpret differently.
func TestCheckRelPathRejectsGlobs(t *testing.T) {
	t.Parallel()

	for _, p := range []string{"src/*.go", "src/**", "a?b", "pkg/[ab]/x.go", "*.tmp"} {
		t.Run(p, func(t *testing.T) {
			err := checkRelPath(p)
			if err == nil {
				t.Fatalf("checkRelPath(%q) = nil, want a glob rejection", p)
			}
			for _, want := range []string{"glob pattern", "literal file or directory prefixes"} {
				if !strings.Contains(err.Error(), want) {
					t.Errorf("error = %q, want it to explain %q", err, want)
				}
			}
		})
	}
	// Ordinary literal prefixes, trailing slash included, still pass.
	for _, p := range []string{"src", "cmd/drover/", "pkg/slug"} {
		if err := checkRelPath(p); err != nil {
			t.Errorf("checkRelPath(%q) = %v, want nil", p, err)
		}
	}
	// NewDirectSpec rejects a glob path too (before any journal write).
	if _, err := NewDirectSpec(strings.Repeat("1", 40), []string{"cmd/*"}, []string{"make"}, nil, false); err == nil ||
		!strings.Contains(err.Error(), "glob pattern") {
		t.Errorf("NewDirectSpec glob path error = %v, want the glob rejection", err)
	}
}

// TestImplementPathGlobRejectedUpfront: the glob rejection lands before any
// dispatch, so an implement() call with a glob path launches nothing.
func TestImplementPathGlobRejectedUpfront(t *testing.T) {
	t.Parallel()

	script := `def main():
    return implement("p", model="m", paths=["cmd/*"], checks=["c"], label="a")
`
	fake := &fakeDirect{}
	cfg := directConfig(t, fake, fakeResolver{})
	_, err := runScript(t, cfg, script, "")
	if err == nil || !strings.Contains(err.Error(), "glob pattern") {
		t.Fatalf("err = %v, want the upfront glob rejection", err)
	}
	if n := fake.numDirects(); n != 0 {
		t.Errorf("direct calls = %d, want 0 (rejected before dispatch)", n)
	}
}

// TestScriptUsesImplement: the static AST check detects implement() in the
// root script and in any resolved module, and reports false for review-only
// scripts and for a local named implement.
func TestScriptUsesImplement(t *testing.T) {
	t.Parallel()

	reviewOnly := []byte("def main():\n    return agent(\"p\", model=\"m\")\n")
	direct := []byte("def main():\n    return implement(\"p\", model=\"m\", paths=[\"a\"], checks=[\"c\"])\n")
	local := []byte("def implement(x):\n    return x\ndef main():\n    return implement(1)\n")
	alias := []byte("def main():\n    fn = implement\n    return fn(\"p\", model=\"m\", paths=[\"a\"], checks=[\"c\"])\n")
	shadowAlias := []byte("def main():\n    implement = 1\n    fn = implement\n    return fn\n")
	helper := []byte("def run(m):\n    return implement(\"p\", model=m, paths=[\"a\"], checks=[\"c\"])\n")
	rootLoading := []byte("load(\"@drover/helper\", \"run\")\ndef main():\n    return run(\"m\")\n")

	for _, tc := range []struct {
		name    string
		script  []byte
		modules map[string][]byte
		want    bool
	}{
		{"review only", reviewOnly, nil, false},
		{"root implement", direct, nil, true},
		{"local named implement", local, nil, false},
		{"aliased implement", alias, nil, true},
		{"aliased local shadow", shadowAlias, nil, false},
		{"module implement", rootLoading, map[string][]byte{"@drover/helper": helper}, true},
		{"module without implement", rootLoading, map[string][]byte{"@drover/helper": reviewOnly}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := ScriptUsesImplement(tc.script, tc.modules); got != tc.want {
				t.Errorf("ScriptUsesImplement = %v, want %v", got, tc.want)
			}
		})
	}
}

// TestImplementNestedParallelOverlap: an implement() inside a nested
// parallel() frame cannot bypass the enclosing frame's path reservations.
func TestImplementNestedParallelOverlap(t *testing.T) {
	t.Parallel()

	script := `def main():
    return parallel([
        lambda: implement("do a", model="m", paths=["src"], checks=["c"], label="a"),
        lambda: parallel([
            lambda: implement("do b", model="m", paths=["src/a"], checks=["c"], label="b"),
        ]),
    ])
`
	fake := &fakeDirect{}
	cfg := directConfig(t, fake, fakeResolver{})
	_, err := runScript(t, cfg, script, "")
	if err == nil || !strings.Contains(err.Error(), "overlap") {
		t.Fatalf("err = %v, want an overlap refusal across the nested frame", err)
	}
	// Whichever sibling reserves second is refused; the stop can also land
	// before the winner's gate, so the invariant is that the two overlapping
	// writers never both launch.
	if n := fake.numDirects(); n > 1 {
		t.Errorf("direct calls = %d, want at most 1 (overlapping siblings never both launch)", n)
	}
}

// TestImplementTerminalReplayReserves: a terminally settled sibling replayed
// on resume still holds its paths, so a previously refused overlapping sibling
// is refused again instead of launching — the resume validates the frame
// exactly like the first invocation.
func TestImplementTerminalReplayReserves(t *testing.T) {
	t.Parallel()

	fake1 := &fakeDirect{}
	cfg := directConfig(t, fake1, fakeResolver{})
	script1 := `def main():
    return parallel([
        lambda: implement("do a", model="m", paths=["x"], checks=["c"], label="a"),
    ])
`
	if _, err := runScript(t, cfg, script1, ""); err != nil {
		t.Fatalf("run 1: %v", err)
	}
	// Resume with a second, overlapping sibling added: the replayed first
	// sibling must still block it.
	fake2 := &fakeDirect{}
	cfg.Exec = fake2
	script2 := `def main():
    return parallel([
        lambda: implement("do a", model="m", paths=["x"], checks=["c"], label="a"),
        lambda: implement("do b", model="m", paths=["x/y"], checks=["c"], label="b"),
    ])
`
	_, err := runScript(t, cfg, script2, "")
	if err == nil || !strings.Contains(err.Error(), "overlap") {
		t.Fatalf("resume err = %v, want the replayed sibling to keep blocking the overlap", err)
	}
}

// TestStoppedHitVerifyFailedMarksResolved (D14): a terminal verify_failed
// replay hit that arrives after a sibling stopped the run on unresolved still
// marks its path resolved, so stateErr does not supplement the run error with
// the path's stale unresolved journal line. The runner is driven directly so
// the ordering is established by the calls, not by timing: an end-to-end
// choreography cannot order the terminal hit after the sibling's stop.
func TestStoppedHitVerifyFailedMarksResolved(t *testing.T) {
	t.Parallel()

	r := &runner{j: &journal{idx: index{latest: map[string]Status{}}}, resolved: map[string]bool{}}
	// Journal history: the path settled verify_failed under its original
	// key, then unresolved under a rerouted key, so its latest line is
	// unresolved.
	r.j.idx.latest["main/implement0"] = StatusUnresolved
	// A sibling stops the run on unresolved first.
	r.addUnresolved("main/implement1")
	// The reroute back reaches the original key's terminal verify_failed
	// replay hit while the run is already stopping.
	r.stoppedHit("main/implement0", StatusVerifyFailed)
	err := r.stateErr()
	if err == nil {
		t.Fatal("stateErr = nil, want the unresolved sibling listed")
	}
	if strings.Contains(err.Error(), "main/implement0") {
		t.Errorf("stateErr %v lists the terminal verify_failed path as unresolved", err)
	}
	if !strings.Contains(err.Error(), "unresolved calls: main/implement1") {
		t.Errorf("stateErr %v, want only the sibling path listed", err)
	}
}

// TestStoppedHitTerminalBeforeUnresolvedOpens (F4): a terminal replay hit
// that arrives after a primary error stopped the run but BEFORE any
// unresolved sibling opened the list must still mark its path resolved, so
// the later unresolved settlement cannot resurrect the path's stale
// unresolved journal line in stateErr. The runner is driven directly so the
// ordering (primary error -> terminal replay -> sibling unresolved) is
// established by the calls, not by timing.
func TestStoppedHitTerminalBeforeUnresolvedOpens(t *testing.T) {
	t.Parallel()

	r := &runner{j: &journal{idx: index{latest: map[string]Status{}}}, resolved: map[string]bool{}}
	// Journal history: the path settled verify_failed under its original
	// key, then unresolved under a rerouted key, so its latest line is
	// unresolved.
	r.j.idx.latest["main/implement0"] = StatusUnresolved
	// A primary error stops the run first; the unresolved list is empty.
	r.stop(errors.New("primary boom"))
	// The reroute back reaches the original key's terminal verify_failed
	// replay hit while no unresolved sibling has opened the list yet.
	r.stoppedHit("main/implement0", StatusVerifyFailed)
	// The already-dispatched sibling settles unresolved afterwards.
	r.addUnresolved("main/implement1")
	err := r.stateErr()
	if err == nil {
		t.Fatal("stateErr = nil, want the unresolved sibling listed")
	}
	if strings.Contains(err.Error(), "main/implement0") {
		t.Errorf("stateErr %v lists the terminal verify_failed path as unresolved", err)
	}
	if !strings.Contains(err.Error(), "unresolved calls: main/implement1") {
		t.Errorf("stateErr %v, want only the sibling path listed", err)
	}
	if !strings.Contains(err.Error(), "primary boom") {
		t.Errorf("stateErr %v, want the primary cause preserved", err)
	}
}
