package engine

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

// E1: the spike's council panel port runs against a 100 ms fake: 3 reviews
// plus their 6 checks, the spike's result shape, wall time well under serial.
func TestE1CouncilPanel(t *testing.T) {
	t.Parallel()

	script, err := os.ReadFile("../../testdata/council-panel.star")
	if err != nil {
		t.Fatal(err)
	}
	args, err := os.ReadFile("../../testdata/council-panel-args.json")
	if err != nil {
		t.Fatal(err)
	}
	want, err := os.ReadFile("../../testdata/council-panel-result.json")
	if err != nil {
		t.Fatal(err)
	}
	// The three reviews must run concurrently. Each review has two parallel
	// checks under it, so an in-flight count could reach 2 with the reviews
	// themselves running one after another; instead the three review calls
	// meet at a rendezvous that opens only once all three are inside the
	// executor at the same time. The bounded wait keeps a serial regression
	// from hanging the suite, and the assertions below report it.
	reviews := map[string]bool{"review:r1": true, "review:r2": true, "review:r3": true}
	var (
		mu          sync.Mutex
		arrived     = map[string]bool{}
		open        = make(chan struct{})
		expiredOnce bool
	)
	fake := &fakeExec{delay: 100 * time.Millisecond, onRun: func(call Call) {
		if !reviews[call.Options.Label] {
			return
		}
		mu.Lock()
		if arrived[call.Options.Label] {
			mu.Unlock()
			return
		}
		arrived[call.Options.Label] = true
		all := len(arrived) == len(reviews)
		mu.Unlock()
		if all {
			close(open)
		}
		select {
		case <-open:
		case <-time.After(5 * time.Second):
			mu.Lock()
			expiredOnce = true
			mu.Unlock()
		}
	}}
	cfg := testConfig(t, fake, fakeResolver{})
	result, err := Run(context.Background(), cfg, script, "council-panel.star", args)
	if err != nil {
		t.Fatalf("run: %v", err)
	}
	if n := fake.numCalls(); n != 9 {
		t.Errorf("want 9 executor calls (3 reviews + 6 checks), got %d", n)
	}
	assertJSONEqual(t, "council panel result", result, string(want))
	mu.Lock()
	concurrent, expired := len(arrived), expiredOnce
	mu.Unlock()
	if expired || concurrent != len(reviews) {
		t.Errorf("%d of %d review calls met at the rendezvous (bounded wait expired: %v), want all three in flight together", concurrent, len(reviews), expired)
	}
}

// E2: with Cap 2 and 6 parallel calls the fake never sees more than 2 in flight.
func TestE2ConcurrencyCap(t *testing.T) {
	t.Parallel()

	script := `
def make(i):
    return lambda: agent("p%d" % i, model="m", label="c%d" % i)

def main():
    return parallel([make(i) for i in range(6)])
`
	fake := &fakeExec{delay: 50 * time.Millisecond}
	cfg := testConfig(t, fake, fakeResolver{})
	cfg.Cap = 2
	if _, err := runScript(t, cfg, script, ""); err != nil {
		t.Fatalf("run: %v", err)
	}
	if n := fake.numCalls(); n != 6 {
		t.Errorf("want 6 calls, got %d", n)
	}
	if m := fake.maxInflight; m > 2 {
		t.Errorf("fake saw %d calls in flight with cap 2", m)
	}
}

// E3: a second Run on the same RunDir makes zero executor calls and returns
// byte-identical JSON.
func TestE3ReplayZeroCalls(t *testing.T) {
	t.Parallel()

	script := `
def main():
    a = agent("one", model="m", label="a")
    b = agent("two", model="m", label="b")
    return [a, b]
`
	fake1 := &fakeExec{delay: 10 * time.Millisecond}
	cfg := testConfig(t, fake1, fakeResolver{})
	result1, err := runScript(t, cfg, script, "")
	if err != nil {
		t.Fatalf("run 1: %v", err)
	}
	if n := fake1.numCalls(); n != 2 {
		t.Fatalf("run 1: want 2 calls, got %d", n)
	}
	fake2 := &fakeExec{delay: 10 * time.Millisecond}
	cfg.Exec = fake2
	result2, err := runScript(t, cfg, script, "")
	if err != nil {
		t.Fatalf("run 2: %v", err)
	}
	if n := fake2.numCalls(); n != 0 {
		t.Errorf("run 2: want 0 executor calls, got %d", n)
	}
	if !bytes.Equal(result1, result2) {
		t.Errorf("run 2 result not byte-identical:\n run1: %s\n run2: %s", result1, result2)
	}
}

// E4: keys are timing-independent: two fresh runs with opposite completion
// orders produce byte-identical results and equal keys per path, and
// resuming the first run under the opposite order makes zero executor calls.
func TestE4TimingIndependentKeys(t *testing.T) {
	t.Parallel()

	script := `
def make(label, prompt):
    return lambda: agent(prompt, model="m", label=label)

def main():
    rs = parallel([make("a", "one"), make("b", "two"), make("c", "three")])
    return agent("got " + "|".join(rs), model="m", label="sum")
`
	// Two fresh runs with opposite completion orders; the fake's ordered
	// completion chain pins the whole order, so no sleeps are needed.
	run := func(order ...string) (json.RawMessage, map[string]string, []string, *fakeExec, Config) {
		fake := &fakeExec{order: order}
		cfg := testConfig(t, fake, fakeResolver{})
		result, err := runScript(t, cfg, script, "")
		if err != nil {
			t.Fatalf("run: %v", err)
		}
		if n := fake.numCalls(); n != 4 {
			t.Fatalf("want 4 calls, got %d", n)
		}
		if len(fake.orderTimeouts) != 0 {
			t.Errorf("ordered waits expired for %v", fake.orderTimeouts)
		}
		keys := map[string]string{}
		for _, d := range dispatchesOf(readJournal(t, cfg.RunDir)) {
			keys[d.Path] = d.Key
		}
		return result, keys, fake.completionOrder(), fake, cfg
	}
	result1, keys1, order1, fake1, cfg1 := run("c", "b", "a")
	result2, keys2, order2, _, _ := run("a", "b", "c")
	// The runs really completed in opposite orders, so the key comparison is
	// not vacuous: the whole orders are exact reverses of each other.
	if got := strings.Join(order1, ","); got != "c,b,a,sum" {
		t.Fatalf("run 1 completion order = %v, want [c b a sum]", order1)
	}
	if got := strings.Join(order2, ","); got != "a,b,c,sum" {
		t.Fatalf("run 2 completion order = %v, want [a b c sum]", order2)
	}
	if got := fake1.calls[3].Prompt; got != "got report of a|report of b|report of c" {
		t.Errorf("dependent prompt = %q, want the ordered values joined", got)
	}
	if !bytes.Equal(result1, result2) {
		t.Errorf("fresh runs with opposite completion order differ:\n run1: %s\n run2: %s", result1, result2)
	}
	if len(keys1) != 4 || len(keys2) != 4 {
		t.Fatalf("want 4 distinct paths per run, got %d and %d", len(keys1), len(keys2))
	}
	for p, k := range keys1 {
		if keys2[p] != k {
			t.Errorf("path %s key differs across opposite completion orders: %s vs %s", p, k, keys2[p])
		}
	}
	// Resume the first run under the opposite order: zero calls, same result.
	fake3 := &fakeExec{}
	cfg1.Exec = fake3
	result3, err := runScript(t, cfg1, script, "")
	if err != nil {
		t.Fatalf("resume: %v", err)
	}
	if n := fake3.numCalls(); n != 0 {
		t.Errorf("resume: want 0 executor calls, got %d", n)
	}
	if !bytes.Equal(result1, result3) {
		t.Errorf("resume result differs: %s vs %s", result1, result3)
	}
}

// E6: schema handling: valid block, one correction, schema_null after two
// invalid attempts, and report text when no schema is set.
func TestE6Schema(t *testing.T) {
	t.Parallel()

	script := `
SCHEMA = {"type": "object", "properties": {"x": {"type": "integer"}}, "required": ["x"]}

def main():
    return agent("p", model="m", label="s", schema=SCHEMA)
`
	t.Run("valid block returns the value", func(t *testing.T) {
		fake := &fakeExec{}
		cfg := testConfig(t, fake, fakeResolver{})
		result, err := runScript(t, cfg, script, "")
		if err != nil {
			t.Fatalf("run: %v", err)
		}
		assertJSONEqual(t, "result", result, `{"x": 1}`)
		if len(fake.correctCalls) != 0 {
			t.Errorf("want 0 corrections, got %d", len(fake.correctCalls))
		}
	})
	t.Run("changed artifact is republished on replay", func(t *testing.T) {
		// A corrected-ok and a schema_null settle are both results: report
		// and artifact hold the first turn plus the appended reply (literal
		// expected bytes), and a replay rewrites an altered artifact from
		// the journaled report with no executor call.
		artScript := `
SCHEMA = {"type": "object", "properties": {"x": {"type": "integer"}}, "required": ["x"]}
def main():
    return agent("p", model="m", label="s", schema=SCHEMA, artifact="out/r.md")
`
		firstText := "First turn.\n```json\n{\"verdict\": \"lgtm\"}\n```\n"
		cases := []struct {
			name       string
			corrText   string
			wantResult string
			wantStatus Status
		}{
			{"corrected ok", "Corrected.\n```json\n{\"x\": 2}\n```\n", `{"x": 2}`, StatusOK},
			{"schema null", "Correction.\n```json\n{\"x\": \"no\"}\n```\n", `null`, StatusSchemaNull},
		}
		for _, c := range cases {
			t.Run(c.name, func(t *testing.T) {
				wantBytes := firstText + "\n\n" + c.corrText
				fake := &fakeExec{
					reportText:  map[string]string{"s": firstText},
					correctText: map[string]string{"s": c.corrText},
				}
				cfg := testConfig(t, fake, fakeResolver{})
				cfg.WorkDir = filepath.Join(cfg.RunDir, "work")
				result, err := runScript(t, cfg, artScript, "")
				if err != nil {
					t.Fatalf("run 1: %v", err)
				}
				assertJSONEqual(t, "run 1 result", result, c.wantResult)
				if len(fake.correctCalls) != 1 {
					t.Fatalf("run 1: want exactly 1 Correct call, got %d", len(fake.correctCalls))
				}
				if len(fake.problems) != 1 || fake.problems[0] == "" {
					t.Errorf("run 1: want a problem description, got %v", fake.problems)
				}
				lines := readJournal(t, cfg.RunDir)
				d := dispatchesOf(lines)[0]
				if fake.correctCalls[0].Key != d.Key || fake.correctCalls[0].Attempt != d.Attempt {
					t.Errorf("run 1: Correct identity does not match the dispatch: %+v vs key %s attempt %d", fake.correctCalls[0], d.Key, d.Attempt)
				}
				settles := settlesOf(lines)
				if len(settles) != 1 || settles[0].Status != c.wantStatus {
					t.Fatalf("run 1: want one %s settle, got %+v", c.wantStatus, settles)
				}
				report, err := os.ReadFile(filepath.Join(cfg.RunDir, filepath.FromSlash(settles[0].Report)))
				if err != nil {
					t.Fatalf("run 1 report file: %v", err)
				}
				if string(report) != wantBytes {
					t.Errorf("run 1 report holds %q, want the literal %q", report, wantBytes)
				}
				artPath := filepath.Join(cfg.WorkDir, "out", "r.md")
				good, err := os.ReadFile(artPath)
				if err != nil {
					t.Fatalf("run 1 artifact: %v", err)
				}
				if string(good) != wantBytes {
					t.Errorf("run 1 artifact holds %q, want the literal %q", good, wantBytes)
				}
				if err := os.WriteFile(artPath, []byte("tampered"), 0o644); err != nil {
					t.Fatal(err)
				}
				fake2 := &fakeExec{}
				cfg.Exec = fake2
				result, err = runScript(t, cfg, artScript, "")
				if err != nil {
					t.Fatalf("run 2: %v", err)
				}
				assertJSONEqual(t, "run 2 result", result, c.wantResult)
				if n := fake2.numCalls(); n != 0 {
					t.Errorf("run 2: want 0 Run calls, got %d", n)
				}
				if len(fake2.correctCalls) != 0 {
					t.Errorf("run 2: want 0 Correct calls, got %d", len(fake2.correctCalls))
				}
				back, err := os.ReadFile(artPath)
				if err != nil {
					t.Fatalf("run 2 artifact: %v", err)
				}
				if string(back) != wantBytes {
					t.Errorf("run 2 artifact not restored to the literal bytes: got %q, want %q", back, wantBytes)
				}
			})
		}
	})
	t.Run("no schema returns the report text", func(t *testing.T) {
		fake := &fakeExec{}
		cfg := testConfig(t, fake, fakeResolver{})
		result, err := runScript(t, cfg, `def main():
    return agent("p", model="m", label="s")
`, "")
		if err != nil {
			t.Fatalf("run: %v", err)
		}
		assertJSONEqual(t, "result", result, `"report of s"`)
	})
	t.Run("failed correction keeps the first turn's text and run ref", func(t *testing.T) {
		// Fix 12: a Correct that returns a failed Outcome with empty text and
		// run ref leaves the first turn's report and reference in the settle.
		fake := &fakeExec{
			reportText:        map[string]string{"s": "first report without a block"},
			correctOutcomeFor: map[string]Outcome{"s": Failed("", "", "")},
		}
		cfg := testConfig(t, fake, fakeResolver{})
		result, err := runScript(t, cfg, script, "")
		if err != nil {
			t.Fatalf("run: %v", err)
		}
		assertJSONEqual(t, "result", result, `null`)
		settles := settlesOf(readJournal(t, cfg.RunDir))
		if len(settles) != 1 || string(settles[0].Status) != "failed" {
			t.Fatalf("want one failed settle, got %+v", settles)
		}
		if settles[0].Report == "" {
			t.Fatal("want the first turn's report file referenced")
		}
		data, err := os.ReadFile(filepath.Join(cfg.RunDir, filepath.FromSlash(settles[0].Report)))
		if err != nil {
			t.Fatalf("reading report: %v", err)
		}
		if string(data) != "first report without a block" {
			t.Errorf("report file holds %q, want the first turn's text", data)
		}
		raw, err := os.ReadFile(filepath.Join(cfg.RunDir, "journal.jsonl"))
		if err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(string(raw), `"run_ref":"run-s"`) {
			t.Errorf("settle line lost the first turn's run ref: %s", raw)
		}
	})
}

// E7: a failed call returns None; the next Run dispatches it again with
// attempt 2.
func TestE7FailedRetriedOnResume(t *testing.T) {
	t.Parallel()

	script := `def main():
    return agent("p", model="m", label="f")
`
	fake1 := &fakeExec{failFor: map[string]bool{"f": true}}
	cfg := testConfig(t, fake1, fakeResolver{})
	result, err := runScript(t, cfg, script, "")
	if err != nil {
		t.Fatalf("run 1: %v", err)
	}
	assertJSONEqual(t, "run 1 result", result, `null`)
	settles := settlesOf(readJournal(t, cfg.RunDir))
	if len(settles) != 1 || settles[0].Status != StatusFailed || settles[0].Attempt != 1 {
		t.Fatalf("run 1: want one failed settle at attempt 1, got %+v", settles)
	}
	fake2 := &fakeExec{}
	cfg.Exec = fake2
	result, err = runScript(t, cfg, script, "")
	if err != nil {
		t.Fatalf("run 2: %v", err)
	}
	if n := fake2.numCalls(); n != 1 {
		t.Fatalf("run 2: want 1 executor call, got %d", n)
	}
	if got := fake2.calls[0].Attempt; got != 2 {
		t.Errorf("run 2: want attempt 2, got %d", got)
	}
	assertJSONEqual(t, "run 2 result", result, `"report of f"`)
}

// E8: static and call-time failures make zero executor calls.
func TestE8StaticFailures(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name    string
		script  string
		wantErr string
		resolve fakeResolver
	}{
		{"unknown global", "def main():\n    return nope\n", "nope", fakeResolver{}},
		{"disallowedTools", `def main():
    return agent("p", model="m", disallowedTools=["Write"])
`, "disallowedTools", fakeResolver{}},
		{"missing model", `def main():
    return agent("p")
`, "model", fakeResolver{}},
		{"agent at load time", `x = agent("p", model="m")

def main():
    return x
`, "loading", fakeResolver{}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			fake := &fakeExec{}
			cfg := testConfig(t, fake, c.resolve)
			_, err := runScript(t, cfg, c.script, "")
			if err == nil {
				t.Fatalf("want error, got nil")
			}
			if !strings.Contains(err.Error(), c.wantErr) {
				t.Errorf("error %q does not name %q", err.Error(), c.wantErr)
			}
			if n := fake.numCalls(); n != 0 {
				t.Errorf("want 0 executor calls, got %d", n)
			}
		})
	}
}

// E9: a runaway loop ends with an error naming the step limit.
func TestE9StepLimit(t *testing.T) {
	t.Parallel()

	fake := &fakeExec{}
	cfg := testConfig(t, fake, fakeResolver{})
	_, err := runScript(t, cfg, `def main():
    for i in range(1 << 40):
        pass
    return 0
`, "")
	if err == nil {
		t.Fatal("want error, got nil")
	}
	if !strings.Contains(err.Error(), "1048576") {
		t.Errorf("error does not name the step limit: %v", err)
	}
	if !strings.Contains(err.Error(), "test.star:") {
		t.Errorf("error missing the Starlark backtrace with file:line: %v", err)
	}
}

// E10: an unresolved outcome ends the workflow with an error listing the
// unresolved path, after in-flight calls settle; no call starts after it.
func TestE10Unresolved(t *testing.T) {
	t.Parallel()

	script := `
def b():
    agent("b1", model="m", label="b1")
    agent("b2", model="m", label="b2")

def main():
    parallel([lambda: agent("a", model="m", label="a"), b])
    return agent("c", model="m", label="c")
`
	fake := &fakeExec{unresolvedFor: map[string]bool{"a": true}}
	cfg := testConfig(t, fake, fakeResolver{})
	// Deterministic interleaving: a waits until b1 has entered Run, and b1
	// waits until a's settle line is durable, so the stop is observed with
	// b1 in flight and no timing assumptions remain.
	fake.onRun = rendezvousSibling(t, cfg.RunDir, "a", "b1")
	_, err := runScript(t, cfg, script, "")
	if err == nil {
		t.Fatal("want error, got nil")
	}
	if !strings.Contains(err.Error(), "unresolved calls: main/parallel0[0]/agent0") {
		t.Errorf("error does not list the unresolved path: %v", err)
	}
	got := fake.labels()
	if len(got) != 2 {
		t.Fatalf("want exactly 2 executor calls (a, b1), got %v", got)
	}
	want := map[string]bool{"a": true, "b1": true}
	for _, l := range got {
		if !want[l] {
			t.Errorf("unexpected call %q (no call may start after the unresolved one)", l)
		}
	}
	statuses := map[string]Status{}
	for _, s := range settlesOf(readJournal(t, cfg.RunDir)) {
		statuses[s.Path] = s.Status
	}
	if statuses["main/parallel0[0]/agent0"] != StatusUnresolved {
		t.Errorf("want unresolved settle for a, got %v", statuses)
	}
	if statuses["main/parallel0[1]/agent0"] != StatusOK {
		t.Errorf("want in-flight b1 settled ok, got %v", statuses)
	}
}

// E11: the artifact file holds the report; deleting it and running again
// rewrites it without an executor call.
func TestE11Artifact(t *testing.T) {
	t.Parallel()

	script := `def main():
    return agent("p", model="m", label="art", artifact="out/report.md")
`
	fake1 := &fakeExec{}
	cfg := testConfig(t, fake1, fakeResolver{})
	cfg.WorkDir = filepath.Join(cfg.RunDir, "work")
	result, err := runScript(t, cfg, script, "")
	if err != nil {
		t.Fatalf("run 1: %v", err)
	}
	assertJSONEqual(t, "run 1 result", result, `"report of art"`)
	artifact := filepath.Join(cfg.WorkDir, "out", "report.md")
	data, err := os.ReadFile(artifact)
	if err != nil {
		t.Fatalf("reading artifact: %v", err)
	}
	if string(data) != "report of art" {
		t.Errorf("artifact holds %q, want the report text", data)
	}
	info, err := os.Stat(artifact)
	if err != nil {
		t.Fatalf("stat artifact: %v", err)
	}
	if info.Mode().Perm() != 0o600 {
		t.Errorf("artifact mode = %o, want 600", info.Mode().Perm())
	}
	if err := os.Remove(artifact); err != nil {
		t.Fatal(err)
	}
	fake2 := &fakeExec{}
	cfg.Exec = fake2
	if _, err := runScript(t, cfg, script, ""); err != nil {
		t.Fatalf("run 2: %v", err)
	}
	if n := fake2.numCalls(); n != 0 {
		t.Errorf("run 2: want 0 executor calls, got %d", n)
	}
	data, err = os.ReadFile(artifact)
	if err != nil {
		t.Fatalf("artifact not rewritten on replay: %v", err)
	}
	if string(data) != "report of art" {
		t.Errorf("rewritten artifact holds %q", data)
	}
}

// E11b: an absolute artifact path is used as is.
func TestE11AbsoluteArtifact(t *testing.T) {
	t.Parallel()

	fake := &fakeExec{}
	cfg := testConfig(t, fake, fakeResolver{})
	abs := filepath.Join(t.TempDir(), "abs.md")
	script := `def main():
    return agent("p", model="m", label="art", artifact="` + abs + `")
`
	if _, err := runScript(t, cfg, script, ""); err != nil {
		t.Fatalf("run: %v", err)
	}
	data, err := os.ReadFile(abs)
	if err != nil {
		t.Fatalf("reading artifact: %v", err)
	}
	if string(data) != "report of art" {
		t.Errorf("artifact holds %q", data)
	}
}

// Only a result (ok or schema_null) becomes an artifact: a failed or
// unresolved call's partial text stays under reports/ and never reaches the
// artifact path.
func TestArtifactOnlyForResults(t *testing.T) {
	t.Parallel()

	script := `def main():
    return agent("p", model="m", label="x", artifact="out/report.md")
`
	for _, tc := range []struct {
		name       string
		out        Outcome
		wantErr    string
		wantRunErr bool
	}{
		{"failed", Failed("partial report", "run-x", "boom"), "boom", false},
		{"unresolved", Unresolved("partial report", "run-x"), "", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fake := &fakeExec{outcomeFor: map[string]Outcome{"x": tc.out}}
			cfg := testConfig(t, fake, fakeResolver{})
			cfg.WorkDir = filepath.Join(cfg.RunDir, "work")
			_, err := runScript(t, cfg, script, "")
			if tc.wantRunErr && err == nil {
				t.Fatal("want the unresolved error")
			}
			settles := settlesOf(readJournal(t, cfg.RunDir))
			if len(settles) != 1 || settles[0].Status != tc.out.Status() || settles[0].Report == "" {
				t.Fatalf("want one %s settle with a report file, got %+v", tc.out.Status(), settles)
			}
			if settles[0].Path != "main/agent0" {
				t.Errorf("settle path = %q, want main/agent0", settles[0].Path)
			}
			if settles[0].Error != tc.wantErr {
				t.Errorf("settle error = %q, want %q", settles[0].Error, tc.wantErr)
			}
			data, err := os.ReadFile(filepath.Join(cfg.RunDir, filepath.FromSlash(settles[0].Report)))
			if err != nil {
				t.Fatalf("report file missing under reports/: %v", err)
			}
			if string(data) != "partial report" {
				t.Errorf("report file holds %q, want the partial text", data)
			}
			if _, err := os.Stat(filepath.Join(cfg.WorkDir, "out", "report.md")); !os.IsNotExist(err) {
				t.Errorf("artifact written for a %s call", tc.out.Status())
			}
		})
	}
}

func TestProgressAndArgs(t *testing.T) {
	t.Parallel()

	t.Run("phase log and print write progress lines", func(t *testing.T) {
		var buf bytes.Buffer
		fake := &fakeExec{}
		cfg := testConfig(t, fake, fakeResolver{})
		cfg.Progress = &buf
		_, err := runScript(t, cfg, `def main():
    phase("Review")
    log("hello", 42)
    print("printed")
    return agent("p", model="m", label="x")
`, "")
		if err != nil {
			t.Fatalf("run: %v", err)
		}
		for _, want := range []string{"phase: Review", "log: hello 42", "print: printed"} {
			if !strings.Contains(buf.String(), want) {
				t.Errorf("progress %q missing %q", buf.String(), want)
			}
		}
	})
	t.Run("args nil decodes to empty dict", func(t *testing.T) {
		fake := &fakeExec{}
		cfg := testConfig(t, fake, fakeResolver{})
		result, err := runScript(t, cfg, "def main():\n    return args\n", "")
		if err != nil {
			t.Fatalf("run: %v", err)
		}
		assertJSONEqual(t, "args", result, `{}`)
	})
	t.Run("empty non-nil args bytes decode to empty dict", func(t *testing.T) {
		fake := &fakeExec{}
		cfg := testConfig(t, fake, fakeResolver{})
		result, err := Run(context.Background(), cfg, []byte("def main():\n    return args\n"), "test.star", json.RawMessage{})
		if err != nil {
			t.Fatalf("run: %v", err)
		}
		assertJSONEqual(t, "args", result, `{}`)
	})
	t.Run("args resist mutation inside main", func(t *testing.T) {
		// The args value is frozen before main runs; a nested mutation is a
		// workflow error, not a silent change of the input.
		fake := &fakeExec{}
		cfg := testConfig(t, fake, fakeResolver{})
		_, err := runScript(t, cfg, "def main():\n    args[\"b\"].append(1)\n    return 0\n", `{"b": []}`)
		if err == nil || !strings.Contains(err.Error(), "frozen") {
			t.Fatalf("want a frozen-list error, got %v", err)
		}
		if n := fake.numCalls(); n != 0 {
			t.Errorf("want 0 executor calls, got %d", n)
		}
	})
	t.Run("args JSON is visible", func(t *testing.T) {
		fake := &fakeExec{}
		cfg := testConfig(t, fake, fakeResolver{})
		result, err := runScript(t, cfg, "def main():\n    return args\n", `{"a": 1, "b": [true, null]}`)
		if err != nil {
			t.Fatalf("run: %v", err)
		}
		assertJSONEqual(t, "args", result, `{"a": 1, "b": [true, null]}`)
	})
}

// Cap out of range fails before the script runs; the sentinel is a real
// agent call, so zero executor calls proves the error fired before dispatch.
func TestCapRange(t *testing.T) {
	t.Parallel()

	fake := &fakeExec{}
	cfg := testConfig(t, fake, fakeResolver{})
	script := "def main():\n    return agent(\"p\", model=\"m\")\n"
	cfg.Cap = 33
	if _, err := runScript(t, cfg, script, ""); err == nil {
		t.Error("want error for cap 33")
	}
	cfg.Cap = -1
	if _, err := runScript(t, cfg, script, ""); err == nil {
		t.Error("want error for cap -1")
	}
	if n := fake.numCalls(); n != 0 {
		t.Errorf("want 0 executor calls, got %d", n)
	}
}

// C15: captured state is frozen before it crosses to flow threads; mutating
// it from a thunk fails the workflow.
func TestFreezeMutation(t *testing.T) {
	t.Parallel()

	fake := &fakeExec{}
	cfg := testConfig(t, fake, fakeResolver{})
	_, err := runScript(t, cfg, `def main():
    acc = []
    parallel([lambda: acc.append(1)])
    return acc
`, "")
	if err == nil {
		t.Fatal("want error, got nil")
	}
	if !strings.Contains(err.Error(), "frozen") {
		t.Errorf("error does not mention freezing: %v", err)
	}
}

// C15: a correction holds its cap slot; the fake counts Correct as in-flight,
// so releasing the slot early would show 2 in flight with cap 1.
func TestCorrectionHoldsSlot(t *testing.T) {
	t.Parallel()

	script := `
SCHEMA = {"type": "object", "properties": {"x": {"type": "integer"}}, "required": ["x"]}

def main():
    return parallel([
        lambda: agent("p", model="m", label="s", schema=SCHEMA),
        lambda: agent("q", model="m", label="o", schema=SCHEMA),
    ])
`
	// Both calls need their one correction; with cap 1 the corrections
	// serialize behind the slot, so the fake never sees two in flight.
	fake := &fakeExec{
		invalidFor:   map[string]bool{"s": true, "o": true},
		correctText:  map[string]string{"s": "C\n```json\n{\"x\": 2}\n```\n", "o": "C\n```json\n{\"x\": 3}\n```\n"},
		correctDelay: 150 * time.Millisecond,
		delay:        50 * time.Millisecond,
	}
	cfg := testConfig(t, fake, fakeResolver{})
	cfg.Cap = 1
	result, err := runScript(t, cfg, script, "")
	if err != nil {
		t.Fatalf("run: %v", err)
	}
	assertJSONEqual(t, "result", result, `[{"x": 2}, {"x": 3}]`)
	if m := fake.maxInflight; m > 1 {
		t.Errorf("fake saw %d calls in flight with cap 1 (correction must hold the slot)", m)
	}
	if len(fake.correctCalls) != 2 {
		t.Errorf("want 2 corrections, got %d", len(fake.correctCalls))
	}
}

// C15: a pipeline stage still runs when the previous stage returned None.
func TestPipelineNoneContinues(t *testing.T) {
	t.Parallel()

	script := `
def first(item, i):
    return agent("p", model="m", label="f%d" % i)

def second(r, item, i):
    if r == None:
        return "got-none"
    return r

def main():
    return pipeline([0, 1], first, second)
`
	fake := &fakeExec{failFor: map[string]bool{"f0": true}}
	cfg := testConfig(t, fake, fakeResolver{})
	result, err := runScript(t, cfg, script, "")
	if err != nil {
		t.Fatalf("run: %v", err)
	}
	assertJSONEqual(t, "result", result, `["got-none", "report of f1"]`)
}
