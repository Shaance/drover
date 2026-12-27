package engine

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime/debug"
	"strings"
	"sync"
	"testing"
	"time"
)

// C1: a torn final journal line (also a first line without a newline) is
// truncated on open; the resume works and a second resume works too.
func TestC1TornJournalTail(t *testing.T) {
	// Run 1 settles call a and leaves call b's attempt open (executor Go
	// error), so the resume must append a settle line after the tear.
	script := `def main():
    a = agent("one", model="m", label="a")
    b = agent("two", model="m", label="b")
    return [a, b]
`
	fake1 := &fakeExec{goErrorFor: map[string]bool{"b": true}}
	cfg := testConfig(t, fake1, fakeResolver{})
	if _, err := runScript(t, cfg, script, ""); err == nil {
		t.Fatal("run 1: want the executor error")
	}
	jpath := filepath.Join(cfg.RunDir, "journal.jsonl")
	f, err := os.OpenFile(jpath, os.O_APPEND|os.O_WRONLY, 0o644)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.WriteString(`{"type":"settle","time":"2026-12-26T00:00:00Z","key":"ab`); err != nil {
		t.Fatal(err)
	}
	f.Close()
	// Resume 1 re-attaches b and appends its settle after the tear; resume 2
	// must still read the journal (regression: the fused line broke parsing).
	for i := 1; i <= 2; i++ {
		fake := &fakeExec{}
		cfg.Exec = fake
		result, err := runScript(t, cfg, script, "")
		if err != nil {
			t.Fatalf("resume %d after torn tail: %v", i, err)
		}
		want := 0
		if i == 1 {
			want = 1 // b re-attaches; a replays
		}
		if n := fake.numCalls(); n != want {
			t.Errorf("resume %d: want %d executor calls, got %d", i, want, n)
		}
		assertJSONEqual(t, fmt.Sprintf("resume %d result", i), result, `["report of a", "report of b"]`)
	}
	t.Run("first line without a newline", func(t *testing.T) {
		script := "def main():\n    return agent(\"one\", model=\"m\", label=\"a\")\n"
		cfg := testConfig(t, &fakeExec{}, fakeResolver{})
		if err := os.MkdirAll(cfg.RunDir, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(cfg.RunDir, "journal.jsonl"), []byte(`{"type":"disp`), 0o644); err != nil {
			t.Fatal(err)
		}
		fake := &fakeExec{}
		cfg.Exec = fake
		if _, err := runScript(t, cfg, script, ""); err != nil {
			t.Fatalf("resume with torn first line: %v", err)
		}
		if n := fake.numCalls(); n != 1 {
			t.Errorf("want 1 executor call (empty journal re-dispatches), got %d", n)
		}
		fake2 := &fakeExec{}
		cfg.Exec = fake2
		if _, err := runScript(t, cfg, script, ""); err != nil {
			t.Fatalf("second resume: %v", err)
		}
		if n := fake2.numCalls(); n != 0 {
			t.Errorf("second resume: want 0 executor calls, got %d", n)
		}
	})
}

// observeKey runs the script once in a scratch dir and returns the dispatch
// key of the call with the given label, so a test can place a fixture at the
// call's report path before the real run.
func observeKey(t *testing.T, script, label string) string {
	t.Helper()
	cfg := testConfig(t, &fakeExec{}, fakeResolver{})
	_, _ = runScript(t, cfg, script, "") // only the journal matters here
	for _, d := range dispatchesOf(readJournal(t, cfg.RunDir)) {
		if d.Label == label {
			return d.Key
		}
	}
	t.Fatalf("no dispatch line for label %q", label)
	return ""
}

// blockReportPath forces the call's report write to fail by placing a
// directory at reports/<key16>-<attempt>.md — a real I/O error that does not
// depend on the user's write permissions.
func blockReportPath(t *testing.T, runDir, key string, attempt int) string {
	t.Helper()
	dir := filepath.Join(runDir, "reports", fmt.Sprintf("%s-%d.md", key[:16], attempt))
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	return dir
}

// rendezvousSibling returns an onRun hook that makes the call labeled
// firstLabel wait until the call labeled secondLabel has entered Run (its
// dispatch line is durable by then), and makes secondLabel wait until a
// settle line beyond the baseline counted when the hook was created is
// durable, so a previous profile's settlements never release the wait and
// the sibling is admitted before the stop lands. Bounded by a deadline.
func rendezvousSibling(t *testing.T, runDir, firstLabel, secondLabel string) func(Call) {
	baseline, _ := pollJournal(runDir)
	secondIn := make(chan struct{})
	return func(call Call) {
		switch call.Options.Label {
		case firstLabel:
			select {
			case <-secondIn:
			case <-time.After(5 * time.Second):
				t.Error("rendezvous: sibling never entered Run")
			}
		case secondLabel:
			close(secondIn)
			deadline := time.Now().Add(5 * time.Second)
			for time.Now().Before(deadline) {
				if settles, _ := pollJournal(runDir); settles > baseline {
					return
				}
				time.Sleep(time.Millisecond)
			}
			t.Error("rendezvous: sibling settle never became visible")
		}
	}
}

// C2: a local report write failure leaves the attempt open. An unresolved
// outcome still settles unresolved (never failed) with an empty report
// reference, and stops siblings; an ok outcome writes no settle line and the
// next Run re-runs attempt 1.
func TestC2ReportWriteFailure(t *testing.T) {
	t.Run("unresolved with report text", func(t *testing.T) {
		script := `
def b():
    agent("b1", model="m", label="b1")
    agent("b2", model="m", label="b2")

def main():
    parallel([lambda: agent("u", model="m", label="u"), b])
    return 0
`
		uKey := observeKey(t, script, "u")
		fake := &fakeExec{
			unresolvedFor:  map[string]bool{"u": true},
			unresolvedText: map[string]string{"u": "partial report"},
			reportText:     map[string]string{"b1": ""}, // b1's own write is not attempted
		}
		cfg := testConfig(t, fake, fakeResolver{})
		fake.onRun = rendezvousSibling(t, cfg.RunDir, "u", "b1")
		blockReportPath(t, cfg.RunDir, uKey, 1)
		_, err := runScript(t, cfg, script, "")
		if err == nil {
			t.Fatal("want error, got nil")
		}
		if !strings.Contains(err.Error(), "unresolved calls: main/parallel0[0]/agent0") {
			t.Errorf("error does not list the unresolved path: %v", err)
		}
		if !strings.Contains(err.Error(), "writing report") {
			t.Errorf("error misses the I/O diagnostic: %v", err)
		}
		got := fake.labels()
		if len(got) != 2 {
			t.Fatalf("want exactly 2 executor calls (u, b1), got %v", got)
		}
		want := map[string]bool{"u": true, "b1": true}
		for _, l := range got {
			if !want[l] {
				t.Errorf("unexpected call %q (no sibling dispatch may start after the unresolved one)", l)
			}
		}
		var uSettle *journalLine
		statuses := map[string]string{}
		settles := settlesOf(readJournal(t, cfg.RunDir))
		for i := range settles {
			s := settles[i]
			statuses[s.Path] = string(s.Status)
			if s.Path == "main/parallel0[0]/agent0" {
				uSettle = &settles[i]
			}
		}
		if statuses["main/parallel0[0]/agent0"] != "unresolved" {
			t.Errorf("want the unresolved call settled unresolved, never failed; got %v", statuses)
		}
		if statuses["main/parallel0[1]/agent0"] != "ok" {
			t.Errorf("want the in-flight sibling settled ok; got %v", statuses)
		}
		if uSettle == nil || uSettle.Report != "" {
			t.Errorf("want an empty report reference on the unresolved settle, got %+v", uSettle)
		}
		// The next Run reports it unresolved without dispatching it.
		fake2 := &fakeExec{}
		cfg.Exec = fake2
		_, err = runScript(t, cfg, script, "")
		if err == nil || !strings.Contains(err.Error(), "main/parallel0[0]/agent0") {
			t.Errorf("resume: want an error naming the unresolved path, got %v", err)
		}
		for _, c := range fake2.calls {
			if c.Options.Label == "u" {
				t.Errorf("resume: the unresolved call was dispatched again (attempt %d)", c.Attempt)
			}
		}
	})
	t.Run("ok outcome", func(t *testing.T) {
		script := "def main():\n    return agent(\"p\", model=\"m\", label=\"o\")\n"
		oKey := observeKey(t, script, "o")
		fake := &fakeExec{}
		cfg := testConfig(t, fake, fakeResolver{})
		dir := blockReportPath(t, cfg.RunDir, oKey, 1)
		_, err := runScript(t, cfg, script, "")
		if err == nil {
			t.Fatal("want error, got nil")
		}
		if !strings.Contains(err.Error(), "writing report") {
			t.Errorf("error misses the I/O diagnostic: %v", err)
		}
		lines := readJournal(t, cfg.RunDir)
		if n := len(dispatchesOf(lines)); n != 1 {
			t.Fatalf("want 1 dispatch line, got %d", n)
		}
		if n := len(settlesOf(lines)); n != 0 {
			t.Fatalf("want no settle line (attempt stays open), got %d", n)
		}
		if err := os.RemoveAll(dir); err != nil {
			t.Fatal(err)
		}
		fake2 := &fakeExec{}
		cfg.Exec = fake2
		result, err := runScript(t, cfg, script, "")
		if err != nil {
			t.Fatalf("resume: %v", err)
		}
		if n := fake2.numCalls(); n != 1 {
			t.Fatalf("resume: want 1 executor call, got %d", n)
		}
		if got := fake2.calls[0].Attempt; got != 1 {
			t.Errorf("resume: want attempt 1 again, got %d", got)
		}
		assertJSONEqual(t, "resumed result", result, `"report of o"`)
	})
}

// C2b (fix 2): on replay the run error lists every latest-unresolved path in
// the journal, not only the first one visited.
func TestC2bUnresolvedReplayListsAllPaths(t *testing.T) {
	script := `
def main():
    return parallel([
        lambda: agent("u1", model="m", label="u1"),
        lambda: agent("u2", model="m", label="u2"),
    ])
`
	// The barrier holds both calls inside Run until both are dispatched, so
	// run 1 settles both as unresolved.
	fake1 := &fakeExec{unresolvedFor: map[string]bool{"u1": true, "u2": true}}
	cfg := testConfig(t, fake1, fakeResolver{})
	var mu sync.Mutex
	arrived := 0
	release := make(chan struct{})
	fake1.onRun = func(Call) {
		mu.Lock()
		arrived++
		if arrived == 2 {
			close(release)
		}
		mu.Unlock()
		select {
		case <-release:
		case <-time.After(10 * time.Second):
			t.Error("rendezvous timed out: both calls never entered Run")
		}
	}
	_, err := runScript(t, cfg, script, "")
	if err == nil {
		t.Fatal("run 1: want error, got nil")
	}
	const p1 = "main/parallel0[0]/agent0"
	const p2 = "main/parallel0[1]/agent0"
	for _, p := range []string{p1, p2} {
		if !strings.Contains(err.Error(), p) {
			t.Errorf("run 1: error does not list %s: %v", p, err)
		}
	}
	// Resume: the first visited unresolved call stops the run, so the second
	// may never be looked up; the journal scan must still list both.
	fake2 := &fakeExec{}
	cfg.Exec = fake2
	_, err = runScript(t, cfg, script, "")
	if err == nil {
		t.Fatal("run 2: want error, got nil")
	}
	for _, p := range []string{p1, p2} {
		if !strings.Contains(err.Error(), p) {
			t.Errorf("run 2: error does not list %s: %v", p, err)
		}
	}
	if n := fake2.numCalls(); n != 0 {
		t.Errorf("run 2: want 0 executor calls, got %d", n)
	}
}

// C3: a cancelled context starts no dispatch after the cancel, leaves the
// in-flight attempt open, and Run returns an error that unwraps to the
// context error; the next Run replays attempt 1. The cancel fires
// synchronously on entry to the executor method.
func TestC3CancelledContext(t *testing.T) {
	script := `
def main():
    return parallel([
        lambda: agent("a", model="m", label="a"),
        lambda: agent("b", model="m", label="b"),
    ])
`
	fake := &fakeExec{honorCtx: true}
	cfg := testConfig(t, fake, fakeResolver{})
	cfg.Cap = 1
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	fake.onRun = func(Call) { cancel() } // whichever call gets the slot cancels on entry
	_, err := Run(ctx, cfg, []byte(script), "test.star", nil)
	if err == nil || !strings.Contains(err.Error(), "context canceled") {
		t.Fatalf("want the context error, got %v", err)
	}
	if !errors.Is(err, context.Canceled) {
		t.Errorf("run error does not unwrap to context.Canceled: %v", err)
	}
	if n := fake.numCalls(); n != 1 {
		t.Errorf("want exactly 1 executor call, got %d", n)
	}
	lines := readJournal(t, cfg.RunDir)
	if n := len(dispatchesOf(lines)); n != 1 {
		t.Fatalf("want exactly 1 dispatch line (none after the cancel), got %d", n)
	}
	if n := len(settlesOf(lines)); n != 0 {
		t.Fatalf("want no settle line (in-flight attempt stays open), got %d", n)
	}
	orphanKey := dispatchesOf(lines)[0].Key
	// The next Run replays attempt 1.
	fake2 := &fakeExec{delay: time.Millisecond}
	cfg.Exec = fake2
	cfg.Cap = 4
	result, err := runScript(t, cfg, script, "")
	if err != nil {
		t.Fatalf("resume: %v", err)
	}
	assertJSONEqual(t, "resumed result", result, `["report of a", "report of b"]`)
	if n := fake2.numCalls(); n != 2 {
		t.Fatalf("resume: want 2 executor calls, got %d", n)
	}
	seenOrphan := false
	for _, c := range fake2.calls {
		if c.Attempt != 1 {
			t.Errorf("resume: want attempt 1, got %d", c.Attempt)
		}
		if c.Key == orphanKey {
			seenOrphan = true
		}
	}
	if !seenOrphan {
		t.Errorf("resume: the open dispatch was not re-attached (key %s)", orphanKey)
	}
	t.Run("no dispatch from an already-cancelled run", func(t *testing.T) {
		// Each Run starts with the context already done, so every dispatch
		// faces the gate with a live-looking semaphore; the gate's ctx check
		// is what refuses it. Independent single-call Runs keep the draws
		// from interfering with each other.
		for i := 0; i < 20; i++ {
			fake := &fakeExec{delay: time.Millisecond} // ignores ctx: returns ok
			cfg := testConfig(t, fake, fakeResolver{})
			ctx, cancel := context.WithCancel(context.Background())
			cancel()
			_, err := Run(ctx, cfg, []byte("def main():\n    return agent(\"p\", model=\"m\", label=\"c\")\n"), "test.star", nil)
			if err == nil || !strings.Contains(err.Error(), "context canceled") {
				t.Fatalf("run %d: want the context error, got %v", i, err)
			}
			if !errors.Is(err, context.Canceled) {
				t.Errorf("run %d: error does not unwrap to context.Canceled: %v", i, err)
			}
			lines := readJournal(t, cfg.RunDir)
			if n := len(dispatchesOf(lines)); n != 0 {
				t.Errorf("run %d: want no dispatch line after the cancel, got %d", i, n)
			}
			if n := len(settlesOf(lines)); n != 0 {
				t.Errorf("run %d: want no settle line after the cancel, got %d", i, n)
			}
			if n := fake.numCalls(); n != 0 {
				t.Errorf("run %d: want 0 executor calls after the cancel, got %d", i, n)
			}
		}
	})
}

// C4: an executor Go error, an Outcome with status "" or "schema_null", an
// unknown status, or a cancellation — whenever it lands, even when the
// executor returns a normal Outcome and a nil error — writes no settle line,
// fails the run, and the next Run replays the same attempt.
func TestC4OpenAttemptOnExecutorError(t *testing.T) {
	const simple = "def main():\n    return agent(\"p\", model=\"m\", label=\"x\")\n"
	const withSchema = `
SCHEMA = {"type": "object", "properties": {"x": {"type": "integer"}}, "required": ["x"]}
def main():
    return agent("p", model="m", label="x", schema=SCHEMA)
`
	cases := []struct {
		name            string
		fake            *fakeExec
		script          string
		cancelAt        string // "run" or "correct": cancel synchronously on method entry
		wantErr         string
		checkCorrectKey bool // the resume re-issues Correct; its Call must match the dispatch
		wantCorrects    int  // Correct calls the first run must make
	}{
		{"Go error from Run", &fakeExec{goErrorFor: map[string]bool{"x": true}}, simple, "", "", false, 0},
		{"empty status", &fakeExec{rawStatusFor: map[string]Status{"x": ""}}, simple, "", "", false, 0},
		{"schema_null status from the executor", &fakeExec{rawStatusFor: map[string]Status{"x": StatusSchemaNull}}, simple, "", "", false, 0},
		{"Go error from Correct", &fakeExec{
			invalidFor:     map[string]bool{"x": true},
			correctGoError: map[string]bool{"x": true},
		}, withSchema, "", "", true, 1},
		{"unknown status from Correct", &fakeExec{
			invalidFor:    map[string]bool{"x": true},
			correctStatus: map[string]Status{"x": "bogus"},
		}, withSchema, "", "unknown status", false, 1},
		{"context cancelled during Correct", &fakeExec{
			invalidFor: map[string]bool{"x": true},
			honorCtx:   true,
		}, withSchema, "correct", "context canceled", false, 1},
		{"cancel then ok outcome", &fakeExec{}, simple, "run", "context canceled", false, 0},
		{"cancel then failed outcome", &fakeExec{failFor: map[string]bool{"x": true}}, simple, "run", "context canceled", false, 0},
		{"cancel then invalid output", &fakeExec{invalidFor: map[string]bool{"x": true}}, withSchema, "run", "context canceled", false, 0},
		{"cancel then valid correction", &fakeExec{
			invalidFor:  map[string]bool{"x": true},
			correctText: map[string]string{"x": "C\n```json\n{\"x\": 2}\n```\n"},
		}, withSchema, "correct", "context canceled", false, 1},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			cfg := testConfig(t, c.fake, fakeResolver{})
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			switch c.cancelAt {
			case "run":
				c.fake.onRun = func(Call) { cancel() }
			case "correct":
				c.fake.onCorrect = func(Call) { cancel() }
			}
			_, err := Run(ctx, cfg, []byte(c.script), "test.star", nil)
			if err == nil {
				t.Fatal("want error, got nil")
			}
			if c.wantErr != "" && !strings.Contains(err.Error(), c.wantErr) {
				t.Errorf("error %q does not contain %q", err.Error(), c.wantErr)
			}
			if c.cancelAt != "" && !errors.Is(err, context.Canceled) {
				t.Errorf("run error does not unwrap to context.Canceled: %v", err)
			}
			if len(c.fake.correctCalls) != c.wantCorrects {
				t.Errorf("want %d Correct calls in the first run, got %d", c.wantCorrects, len(c.fake.correctCalls))
			}
			if len(c.fake.calls) != 1 {
				t.Errorf("want exactly 1 Run call in the first run, got %d", len(c.fake.calls))
			}
			lines := readJournal(t, cfg.RunDir)
			if n := len(settlesOf(lines)); n != 0 {
				t.Fatalf("want no settle line, got %d", n)
			}
			dispatches := dispatchesOf(lines)
			if len(dispatches) != 1 {
				t.Fatalf("want exactly 1 dispatch line, got %d", len(dispatches))
			}
			// Resume: the open attempt re-attaches at the same attempt.
			fake2 := &fakeExec{}
			if c.checkCorrectKey {
				fake2.invalidFor = map[string]bool{"x": true}
				fake2.correctText = map[string]string{"x": "C\n```json\n{\"x\": 2}\n```\n"}
			}
			cfg.Exec = fake2
			if _, err := runScript(t, cfg, c.script, ""); err != nil {
				t.Fatalf("resume: %v", err)
			}
			if n := fake2.numCalls(); n != 1 {
				t.Fatalf("resume: want 1 executor call, got %d", n)
			}
			if got := fake2.calls[0].Attempt; got != 1 {
				t.Errorf("resume: want the same attempt 1, got %d", got)
			}
			if fake2.calls[0].Key != dispatches[0].Key {
				t.Errorf("resume: Run key %s does not match the dispatch key %s", fake2.calls[0].Key, dispatches[0].Key)
			}
			if c.checkCorrectKey {
				if len(fake2.correctCalls) != 1 {
					t.Fatalf("resume: want 1 Correct call, got %d", len(fake2.correctCalls))
				}
				cc := fake2.correctCalls[0]
				if cc.Key != dispatches[0].Key || cc.Attempt != dispatches[0].Attempt {
					t.Errorf("Correct call identity = (key %s, attempt %d), want the dispatch's (key %s, attempt %d)",
						cc.Key, cc.Attempt, dispatches[0].Key, dispatches[0].Attempt)
				}
			}
		})
	}
}

// C5: an orphan at attempt 2 replays as attempt 2 and the file keeps exactly
// one dispatch line for that (key, attempt).
func TestC5OrphanAttempt2(t *testing.T) {
	script := "def main():\n    return agent(\"p\", model=\"m\", label=\"x\")\n"
	fake1 := &fakeExec{failFor: map[string]bool{"x": true}}
	cfg := testConfig(t, fake1, fakeResolver{})
	if _, err := runScript(t, cfg, script, ""); err != nil {
		t.Fatalf("run 1: %v", err)
	}
	d1 := dispatchesOf(readJournal(t, cfg.RunDir))[0]
	// Run 2 retries the failed call as attempt 2 and the executor returns a
	// Go error, so the attempt stays open: a dispatch line with no settle.
	fake2 := &fakeExec{goErrorFor: map[string]bool{"x": true}}
	cfg.Exec = fake2
	if _, err := runScript(t, cfg, script, ""); err == nil {
		t.Fatal("run 2: want the executor error, got nil")
	}
	// Run 3 re-attaches to the open attempt 2.
	fake3 := &fakeExec{}
	cfg.Exec = fake3
	result, err := runScript(t, cfg, script, "")
	if err != nil {
		t.Fatalf("resume: %v", err)
	}
	assertJSONEqual(t, "resumed result", result, `"report of x"`)
	if n := fake3.numCalls(); n != 1 {
		t.Fatalf("resume: want 1 executor call, got %d", n)
	}
	call := fake3.calls[0]
	if call.Attempt != 2 {
		t.Errorf("resume: want the orphan's attempt 2, got %d", call.Attempt)
	}
	if call.Key != d1.Key {
		t.Errorf("resume: key changed across the retry")
	}
	n := 0
	for _, l := range dispatchesOf(readJournal(t, cfg.RunDir)) {
		if l.Key == d1.Key && l.Attempt == 2 {
			n++
		}
	}
	if n != 1 {
		t.Errorf("want exactly 1 dispatch line for (key, attempt 2), got %d", n)
	}
}

// C6: schema inputs stay in-document: a $ref to a file fails, a #/$defs
// reference works, and schema=None behaves like no schema, cold and on replay.
func TestC6SchemaInputs(t *testing.T) {
	t.Run("file ref fails before dispatch", func(t *testing.T) {
		dir := t.TempDir()
		schemaFile := filepath.Join(dir, "s.json")
		if err := os.WriteFile(schemaFile, []byte(`{"type": "integer"}`), 0o644); err != nil {
			t.Fatal(err)
		}
		script := fmt.Sprintf(`
SCHEMA = {"$ref": %q}
def main():
    return agent("p", model="m", label="r", schema=SCHEMA)
`, "file://"+schemaFile)
		fake := &fakeExec{}
		cfg := testConfig(t, fake, fakeResolver{})
		_, err := runScript(t, cfg, script, "")
		if err == nil {
			t.Fatal("want error, got nil")
		}
		if n := fake.numCalls(); n != 0 {
			t.Errorf("want 0 executor calls, got %d", n)
		}
		if n := len(dispatchesOf(readJournal(t, cfg.RunDir))); n != 0 {
			t.Errorf("want no dispatch line, got %d", n)
		}
	})
	t.Run("in-document defs ref works", func(t *testing.T) {
		script := `
SCHEMA = {"$defs": {"pos": {"type": "integer", "minimum": 1}}, "$ref": "#/$defs/pos"}
def main():
    return agent("p", model="m", label="r", schema=SCHEMA)
`
		fake := &fakeExec{reportText: map[string]string{"r": "R\n```json\n7\n```\n"}}
		cfg := testConfig(t, fake, fakeResolver{})
		result, err := runScript(t, cfg, script, "")
		if err != nil {
			t.Fatalf("run: %v", err)
		}
		assertJSONEqual(t, "result", result, `7`)
		if len(fake.correctCalls) != 0 {
			t.Errorf("want 0 corrections, got %d", len(fake.correctCalls))
		}
	})
	t.Run("schema=None is no schema, cold and on replay", func(t *testing.T) {
		script := "def main():\n    return agent(\"p\", model=\"m\", label=\"n\", schema=None)\n"
		fake1 := &fakeExec{}
		cfg := testConfig(t, fake1, fakeResolver{})
		result1, err := runScript(t, cfg, script, "")
		if err != nil {
			t.Fatalf("run 1: %v", err)
		}
		assertJSONEqual(t, "run 1 result", result1, `"report of n"`)
		fake2 := &fakeExec{}
		cfg.Exec = fake2
		result2, err := runScript(t, cfg, script, "")
		if err != nil {
			t.Fatalf("run 2: %v", err)
		}
		if n := fake2.numCalls(); n != 0 {
			t.Errorf("run 2: want 0 executor calls, got %d", n)
		}
		if string(result1) != string(result2) {
			t.Errorf("run 2 result differs: %s vs %s", result1, result2)
		}
	})
}

// C7: the fenced block scanner and the correction's validation: jsonl is not
// json, backticks inside strings stay data, inline mentions are ignored, a
// missing close is incomplete, the last complete block wins, and the
// corrective reply is validated on its own, so two incomplete turns never
// combine into a valid answer. Every row also keeps the literal report bytes
// and replays with zero executor calls.
func TestC7FenceScanning(t *testing.T) {
	script := `
SCHEMA = {"type": "object", "properties": {"x": {"type": "integer"}}, "required": ["x"]}
def main():
    return agent("p", model="m", label="f", schema=SCHEMA)
`
	fence := "```"
	cases := []struct {
		name        string
		text        string
		correctText string
		wantResult  string
		wantCorrect int
		wantStatus  string
	}{
		{
			name:        "jsonl block is not a json fence",
			text:        "R\n" + fence + "jsonl\n{\"x\": 1}\n" + fence + "\n",
			correctText: "C\n" + fence + "json\n{\"x\": 2}\n" + fence + "\n",
			wantResult:  `{"x": 2}`, wantCorrect: 1, wantStatus: "ok",
		},
		{
			name:       "backticks inside a JSON string stay data",
			text:       "R\n" + fence + "json\n{\"x\": 1, \"q\": \"a " + fence + " b\"}\n" + fence + "\n",
			wantResult: "{\"q\": \"a " + fence + " b\", \"x\": 1}", wantCorrect: 0, wantStatus: "ok",
		},
		{
			name:       "inline mention after the block is ignored",
			text:       "R\n" + fence + "json\n{\"x\": 1}\n" + fence + "\ntrailing prose mentioning " + fence + "json inline\n",
			wantResult: `{"x": 1}`, wantCorrect: 0, wantStatus: "ok",
		},
		{
			name:        "missing closing fence is incomplete",
			text:        "R\n" + fence + "json\n{\"x\": 1}\n",
			correctText: "C\n" + fence + "json\n{\"x\": 1}\n", // still unclosed
			wantResult:  `null`, wantCorrect: 1, wantStatus: "schema_null",
		},
		{
			name:       "two blocks, the last wins",
			text:       fence + "json\n{\"x\": 1}\n" + fence + "\nmid\n" + fence + "json\n{\"x\": 2}\n" + fence + "\n",
			wantResult: `{"x": 2}`, wantCorrect: 0, wantStatus: "ok",
		},
		{
			name:        "unclosed final fence after a complete block",
			text:        "example:\n" + fence + "json\n{\"x\": 9}\n" + fence + "\nR\n" + fence + "json\n{\"x\": 1}\n",
			correctText: "C\n" + fence + "json\n{\"x\": 2}\n" + fence + "\n",
			wantResult:  `{"x": 2}`, wantCorrect: 1, wantStatus: "ok",
		},
		{
			// The first turn's block is valid but never closed; a close-only
			// reply must not complete it.
			name:        "unclosed valid body, close-only reply",
			text:        fence + "json\n{\"x\":1}",
			correctText: fence,
			wantResult:  `null`, wantCorrect: 1, wantStatus: "schema_null",
		},
		{
			// The first turn opens an empty fence; a reply holding only the
			// body and the close must not complete it.
			name:        "empty open fence, body-and-close reply",
			text:        fence + "json\n",
			correctText: "{\"x\":2}\n" + fence,
			wantResult:  `null`, wantCorrect: 1, wantStatus: "schema_null",
		},
		{
			// The JSON body is split across the two turns; the halves must
			// not merge into one block.
			name:        "body split across the two turns",
			text:        fence + "json\n{\"x\":",
			correctText: "3}\n" + fence,
			wantResult:  `null`, wantCorrect: 1, wantStatus: "schema_null",
		},
		{
			// A closed example plus an unclosed final block; a close-and-
			// refusal reply must not settle the echoed example.
			name:        "closed example plus unclosed final block, close-and-refusal reply",
			text:        fence + "json\n{\"x\":2}\n" + fence + "\n" + fence + "json\n{\"x\":1}",
			correctText: fence + "\nSorry, I cannot correct this.",
			wantResult:  `null`, wantCorrect: 1, wantStatus: "schema_null",
		},
		{
			// A second opening line inside an open block is data, not a
			// restart: the correction's block stays malformed and settles
			// schema_null instead of being accepted.
			name:        "opener inside an open block is data, not a restart",
			text:        "bad",
			correctText: fence + "json\nbad\n" + fence + "json\n{\"x\":1}\n" + fence + "\n",
			wantResult:  `null`, wantCorrect: 1, wantStatus: "schema_null",
		},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			fake := &fakeExec{reportText: map[string]string{"f": c.text}}
			if c.correctText != "" {
				fake.correctText = map[string]string{"f": c.correctText}
			}
			cfg := testConfig(t, fake, fakeResolver{})
			result, err := runScript(t, cfg, script, "")
			if err != nil {
				t.Fatalf("run: %v", err)
			}
			assertJSONEqual(t, "result", result, c.wantResult)
			if len(fake.correctCalls) != c.wantCorrect {
				t.Errorf("want %d corrections, got %d", c.wantCorrect, len(fake.correctCalls))
			}
			settles := settlesOf(readJournal(t, cfg.RunDir))
			if len(settles) != 1 || string(settles[0].Status) != c.wantStatus {
				t.Errorf("want settle status %q, got %+v", c.wantStatus, settles)
			}
			// The report holds the literal bytes: the first turn's text, plus
			// the appended reply when a correction ran.
			want := c.text
			if c.wantCorrect == 1 {
				want = c.text + "\n\n" + c.correctText
			}
			report, err := os.ReadFile(filepath.Join(cfg.RunDir, filepath.FromSlash(settles[0].Report)))
			if err != nil {
				t.Fatalf("report file: %v", err)
			}
			if string(report) != want {
				t.Errorf("report holds %q, want the literal %q", report, want)
			}
			// Replay: zero executor calls, byte-identical result.
			fake2 := &fakeExec{}
			cfg.Exec = fake2
			result2, err := runScript(t, cfg, script, "")
			if err != nil {
				t.Fatalf("replay: %v", err)
			}
			if n := fake2.numCalls(); n != 0 {
				t.Errorf("replay: want 0 executor calls, got %d", n)
			}
			if len(fake2.correctCalls) != 0 {
				t.Errorf("replay: want 0 corrections, got %d", len(fake2.correctCalls))
			}
			if string(result2) != string(result) {
				t.Errorf("replay result differs: %s vs %s", result2, result)
			}
		})
	}
}

// C8: a value the script cannot read (1e400) is a schema problem: it triggers
// the one correction, and uncorrected it settles schema_null.
func TestC8UnreadableValue(t *testing.T) {
	script := `
SCHEMA = {"type": "object", "properties": {"x": {"type": "number"}}, "required": ["x"]}
def main():
    return agent("p", model="m", label="f", schema=SCHEMA)
`
	bad := "R\n```json\n{\"x\": 1e400}\n```\n"
	t.Run("corrected", func(t *testing.T) {
		fake := &fakeExec{
			reportText:  map[string]string{"f": bad},
			correctText: map[string]string{"f": "C\n```json\n{\"x\": 3}\n```\n"},
		}
		cfg := testConfig(t, fake, fakeResolver{})
		result, err := runScript(t, cfg, script, "")
		if err != nil {
			t.Fatalf("run: %v", err)
		}
		assertJSONEqual(t, "result", result, `{"x": 3}`)
		if len(fake.correctCalls) != 1 {
			t.Errorf("want exactly 1 correction, got %d", len(fake.correctCalls))
		}
	})
	t.Run("uncorrected settles schema_null", func(t *testing.T) {
		fake := &fakeExec{
			reportText:  map[string]string{"f": bad},
			correctText: map[string]string{"f": bad},
		}
		cfg := testConfig(t, fake, fakeResolver{})
		result, err := runScript(t, cfg, script, "")
		if err != nil {
			t.Fatalf("run: %v", err)
		}
		assertJSONEqual(t, "result", result, `null`)
		if len(fake.correctCalls) != 1 {
			t.Errorf("want exactly 1 correction, got %d", len(fake.correctCalls))
		}
		settles := settlesOf(readJournal(t, cfg.RunDir))
		if len(settles) != 1 || string(settles[0].Status) != "schema_null" {
			t.Errorf("want a schema_null settle, got %+v", settles)
		}
	})
}

// C9: recursion through the flow builtins fails naming the function; the
// council panel (E1), siblings and sequential reuse of one helper stay allowed.
func TestC9FlowRecursion(t *testing.T) {
	t.Run("parallel re-entry", func(t *testing.T) {
		fake := &fakeExec{}
		cfg := testConfig(t, fake, fakeResolver{})
		_, err := runScript(t, cfg, `def f(n):
    return parallel([lambda: f(n - 1)]) if n else 1

def main():
    return f(3)
`, "")
		if err == nil || !strings.Contains(err.Error(), "recursion") {
			t.Fatalf("want a recursion error, got %v", err)
		}
		if !strings.Contains(err.Error(), "f") {
			t.Errorf("error does not name the function: %v", err)
		}
	})
	t.Run("pipeline stage re-entry", func(t *testing.T) {
		fake := &fakeExec{}
		cfg := testConfig(t, fake, fakeResolver{})
		_, err := runScript(t, cfg, `def stage(x, i):
    return pipeline([x - 1], stage) if x else 0

def main():
    return pipeline([2], stage)
`, "")
		if err == nil || !strings.Contains(err.Error(), "recursion") {
			t.Fatalf("want a recursion error, got %v", err)
		}
	})
	t.Run("helper calling parallel twice in sequence", func(t *testing.T) {
		fake := &fakeExec{delay: time.Millisecond}
		cfg := testConfig(t, fake, fakeResolver{})
		result, err := runScript(t, cfg, `def helper(i):
    a = parallel([lambda: agent("a%d" % i, model="m", label="a%d" % i)])
    b = parallel([lambda: agent("b%d" % i, model="m", label="b%d" % i)])
    return [a, b]

def main():
    return helper(1) + helper(2)
`, "")
		if err != nil {
			t.Fatalf("run: %v", err)
		}
		if n := fake.numCalls(); n != 4 {
			t.Errorf("want 4 executor calls, got %d", n)
		}
		assertJSONEqual(t, "result", result, `[["report of a1"], ["report of b1"], ["report of a2"], ["report of b2"]]`)
	})
	t.Run("user function named like an engine builtin still counts", func(t *testing.T) {
		// A user function named log must not be skipped as if it were the
		// engine's log builtin: recursing through pipeline with itself as
		// the stage (no intervening lambda frame) is real recursion.
		fake := &fakeExec{}
		cfg := testConfig(t, fake, fakeResolver{})
		_, err := runScript(t, cfg, `def log(x, i):
    return pipeline([x - 1], log) if x else 0

def main():
    return pipeline([3], log)
`, "")
		if err == nil || !strings.Contains(err.Error(), "recursion") {
			t.Fatalf("want a recursion error, got %v", err)
		}
		if !strings.Contains(err.Error(), "log") {
			t.Errorf("error does not name the function: %v", err)
		}
	})
	t.Run("builtin key function around a flow call is not recursion", func(t *testing.T) {
		// sorted frames carry no script position; nesting sorted around flow
		// calls on ancestor and descendant threads must not false-positive.
		fake := &fakeExec{}
		cfg := testConfig(t, fake, fakeResolver{})
		result, err := runScript(t, cfg, `def stage(x, i):
    return x

def inner_key(x):
    return pipeline([x], stage)[0]

def thunk():
    return len(sorted([2, 1], key=inner_key))

def outer_key(x):
    return x + parallel([thunk])[0]

def main():
    return sorted([2, 1], key=outer_key)
`, "")
		if err != nil {
			t.Fatalf("run: %v", err)
		}
		assertJSONEqual(t, "result", result, `[1, 2]`)
	})
	t.Run("second flow site in one function", func(t *testing.T) {
		// Identity comes from the declaration, not the current instruction:
		// two different parallel sites in one recursive function are still
		// recursion, and the re-entry stops before any dispatch.
		fake := &fakeExec{}
		cfg := testConfig(t, fake, fakeResolver{})
		_, err := runScript(t, cfg, `def f(n):
    if n == 2:
        return parallel([lambda: f(1)])
    return parallel([lambda: agent("inner", model="m", label="inner")])

def main():
    return f(2)
`, "")
		if err == nil || !strings.Contains(err.Error(), "recursion") {
			t.Fatalf("want a recursion error, got %v", err)
		}
		if n := fake.numCalls(); n != 0 {
			t.Errorf("want 0 executor calls, got %d", n)
		}
	})
	t.Run("direct agent call in the recursive child", func(t *testing.T) {
		fake := &fakeExec{}
		cfg := testConfig(t, fake, fakeResolver{})
		_, err := runScript(t, cfg, `def f(n):
    if n == 2:
        return parallel([lambda: f(1)])
    return agent("inner", model="m", label="inner")

def main():
    return f(2)
`, "")
		if err == nil || !strings.Contains(err.Error(), "recursion") {
			t.Fatalf("want a recursion error, got %v", err)
		}
		if n := fake.numCalls(); n != 0 {
			t.Errorf("want 0 executor calls, got %d", n)
		}
	})
	t.Run("stage re-entering pipeline once", func(t *testing.T) {
		fake := &fakeExec{}
		cfg := testConfig(t, fake, fakeResolver{})
		_, err := runScript(t, cfg, `def stage(x, i):
    if x == 0:
        return agent("leaf", model="m", label="leaf")
    return pipeline([x-1], stage)

def main():
    return pipeline([1], stage)
`, "")
		if err == nil || !strings.Contains(err.Error(), "recursion") {
			t.Fatalf("want a recursion error, got %v", err)
		}
		if n := fake.numCalls(); n != 0 {
			t.Errorf("want 0 executor calls, got %d", n)
		}
	})
	t.Run("script file named like a builtin", func(t *testing.T) {
		// Frame identity comes from declaration spans, never from the
		// filename, so a script named "<builtin>" disables nothing.
		fake := &fakeExec{}
		cfg := testConfig(t, fake, fakeResolver{})
		_, err := Run(context.Background(), cfg, []byte(`def f(n):
    return parallel([lambda: f(n - 1)]) if n else 1

def main():
    return f(3)
`), "<builtin>", nil)
		if err == nil || !strings.Contains(err.Error(), "recursion") {
			t.Fatalf("want a recursion error, got %v", err)
		}
	})
}

// C10: static checks see through parentheses, check only the predeclared
// agent, require a top-level def main(), and run before anything is created
// in RunDir. Each defect sits behind a valid sentinel call that must not run.
func TestC10StaticChecks(t *testing.T) {
	const sentinel = `    ok = agent("sentinel", model="m", label="ok")
`
	cases := []struct {
		name    string
		script  string
		wantErr string
		resolve fakeResolver
	}{
		{
			name: "parenthesized bad literal model",
			script: `def main():
` + sentinel + `    bad = agent("p", model=("bad"))
    return [ok, bad]
`,
			wantErr: "bad", resolve: fakeResolver{reject: map[string]bool{"bad": true}},
		},
		{
			name: "parenthesized bad literal effort",
			script: `def main():
` + sentinel + `    bad = agent("p", model="m", effort=("bad"))
    return [ok, bad]
`,
			wantErr: "bad", resolve: fakeResolver{rejectEffort: map[string]bool{"bad": true}},
		},
		{
			name: "parenthesized callee with a forbidden option",
			script: `def main():
` + sentinel + `    bad = (agent)("p", model="m", isolation="worktree")
    return [ok, bad]
`,
			wantErr: "isolation", resolve: fakeResolver{},
		},
		{
			name: "double-star kwargs on a parenthesized callee",
			script: `def main():
` + sentinel + `    bad = (agent)("p", **{"model": "m"})
    return [ok, bad]
`,
			wantErr: "*args or **kwargs", resolve: fakeResolver{},
		},
		{
			name: "extra positional argument",
			script: `def main():
` + sentinel + `    bad = agent("p", "q", model="m")
    return [ok, bad]
`,
			wantErr: "positional", resolve: fakeResolver{},
		},
		{
			name:    "main assigned a builtin",
			script:  "main = log\n",
			wantErr: "main", resolve: fakeResolver{},
		},
		{
			name:    "def main with a parameter",
			script:  "def main(x):\n    return x\n",
			wantErr: "main", resolve: fakeResolver{},
		},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			fake := &fakeExec{}
			cfg := testConfig(t, fake, c.resolve)
			_, err := runScript(t, cfg, c.script, "")
			if err == nil {
				t.Fatal("want error, got nil")
			}
			if !strings.Contains(err.Error(), c.wantErr) {
				t.Errorf("error %q does not contain %q", err.Error(), c.wantErr)
			}
			if n := fake.numCalls(); n != 0 {
				t.Errorf("want 0 executor calls (the sentinel must not run), got %d", n)
			}
		})
	}
	t.Run("parameter named agent is accepted", func(t *testing.T) {
		// The parameter shadows the builtin: helper's agent is len, so the
		// call must not be checked as an agent() call at all. Treating every
		// identifier named agent as the builtin would demand a model here.
		fake := &fakeExec{}
		cfg := testConfig(t, fake, fakeResolver{})
		result, err := runScript(t, cfg, `def helper(agent):
    return agent("ok")

def main():
    return helper(len)
`, "")
		if err != nil {
			t.Fatalf("run: %v", err)
		}
		if n := fake.numCalls(); n != 0 {
			t.Errorf("want 0 executor calls, got %d", n)
		}
		assertJSONEqual(t, "result", result, `2`)
	})
	t.Run("nothing is created in RunDir for a rejected script", func(t *testing.T) {
		fake := &fakeExec{}
		cfg := testConfig(t, fake, fakeResolver{})
		cfg.RunDir = filepath.Join(cfg.RunDir, "run")
		cfg.WorkDir = cfg.RunDir
		_, err := runScript(t, cfg, "def main():\n    return agent(\"p\")\n", "")
		if err == nil {
			t.Fatal("want error, got nil")
		}
		if _, statErr := os.Stat(cfg.RunDir); !os.IsNotExist(statErr) {
			t.Errorf("RunDir was created for a statically rejected script")
		}
	})
}

// C11: flow arguments are checked before any fanout: only lists or tuples,
// and every thunk or stage callable.
func TestC11FlowArguments(t *testing.T) {
	cases := []struct {
		name    string
		script  string
		wantErr string
	}{
		{
			name: "pipeline over a string",
			script: `def f(x, i):
    return x

def main():
    return pipeline("abc", f)
`,
			wantErr: "list or tuple",
		},
		{
			name: "parallel with a non-callable thunk",
			script: `def f():
    return agent("s", model="m", label="s")

def main():
    return parallel([f, 1])
`,
			wantErr: "not callable",
		},
		{
			name: "pipeline with a non-callable second stage",
			script: `def f(x, i):
    return agent("s", model="m", label="s")

def main():
    return pipeline([1], f, 2)
`,
			wantErr: "not callable",
		},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			fake := &fakeExec{}
			cfg := testConfig(t, fake, fakeResolver{})
			_, err := runScript(t, cfg, c.script, "")
			if err == nil || !strings.Contains(err.Error(), c.wantErr) {
				t.Fatalf("want an error containing %q, got %v", c.wantErr, err)
			}
			if n := fake.numCalls(); n != 0 {
				t.Errorf("want 0 executor calls, got %d", n)
			}
		})
	}
}

// C12: call-time option and route errors keep the Starlark backtrace with
// file:line.
func TestC12ErrorFrames(t *testing.T) {
	t.Run("call-time option error", func(t *testing.T) {
		fake := &fakeExec{}
		cfg := testConfig(t, fake, fakeResolver{})
		_, err := runScript(t, cfg, `def main():
    a = agent
    return a("p", model="m", disallowedTools="Write")
`, "")
		if err == nil {
			t.Fatal("want error, got nil")
		}
		if !strings.Contains(err.Error(), "disallowedTools") {
			t.Errorf("error does not name the option: %v", err)
		}
		if !strings.Contains(err.Error(), "cannot enforce") {
			t.Errorf("error misses the mandated reason: %v", err)
		}
		if !strings.Contains(err.Error(), "test.star:3") {
			t.Errorf("error misses the file:line backtrace: %v", err)
		}
		if n := fake.numCalls(); n != 0 {
			t.Errorf("want 0 executor calls, got %d", n)
		}
	})
	t.Run("builtin thunk keeps the parent call site", func(t *testing.T) {
		// The thunk is the agent builtin itself: the child stack has no
		// script frame, so the parent's parallel call site is attached.
		fake := &fakeExec{}
		cfg := testConfig(t, fake, fakeResolver{})
		_, err := runScript(t, cfg, `def main():
    return parallel([agent])
`, "")
		if err == nil {
			t.Fatal("want error, got nil")
		}
		if !strings.Contains(err.Error(), "test.star:2") {
			t.Errorf("error misses the parent call site: %v", err)
		}
		if n := fake.numCalls(); n != 0 {
			t.Errorf("want 0 executor calls, got %d", n)
		}
	})
	t.Run("every unframed child error keeps the parent call site", func(t *testing.T) {
		// The first failing child records the primary cause immediately, so
		// every child error must carry the parent flow call's site before it
		// is recorded, not only the first error in input order.
		scripts := map[string]struct {
			script   string
			wantCall int
		}{
			"two builtin thunks": {`def main():
    return parallel([agent, agent])
`, 0},
			"framed sibling then builtin thunk": {`def main():
    return parallel([lambda: agent("a", model="m"), agent])
`, -1},
		}
		for name, tc := range scripts {
			for i := 0; i < 20; i++ {
				fake := &fakeExec{}
				cfg := testConfig(t, fake, fakeResolver{})
				_, err := runScript(t, cfg, tc.script, "")
				if err == nil {
					t.Fatalf("%s run %d: want error, got nil", name, i)
				}
				if !strings.Contains(err.Error(), "test.star:2") {
					t.Fatalf("%s run %d: error misses the parallel call site: %v", name, i, err)
				}
				if tc.wantCall >= 0 && fake.numCalls() != tc.wantCall {
					t.Fatalf("%s run %d: want %d executor calls, got %d", name, i, tc.wantCall, fake.numCalls())
				}
			}
		}
	})
	t.Run("dynamic route rejection", func(t *testing.T) {
		fake := &fakeExec{}
		cfg := testConfig(t, fake, fakeResolver{reject: map[string]bool{"bad": true}})
		_, err := runScript(t, cfg, `def main():
    m = "bad"
    return agent("p", model=m)
`, "")
		if err == nil {
			t.Fatal("want error, got nil")
		}
		if !strings.Contains(err.Error(), "test.star:3") {
			t.Errorf("error misses the file:line backtrace: %v", err)
		}
		if !strings.Contains(err.Error(), "bad") {
			t.Errorf("error does not name the model: %v", err)
		}
		if n := fake.numCalls(); n != 0 {
			t.Errorf("want 0 executor calls, got %d", n)
		}
	})
}

// C13: the key encoding matches an independently computed digest, and the
// journal is read by its literal field names and status strings.
func TestC13KeyOracle(t *testing.T) {
	// Computed independently by a reviewer from the canonical key material
	// {path, prompt, model, effort, schema, route}; it pins the encoding.
	const wantKey = "f310118a7d20721bd673c87ed40a5882994ec54a3f0744c116d812f72bdbc872"
	fake := &fakeExec{}
	cfg := testConfig(t, fake, fakeResolver{})
	_, err := runScript(t, cfg, "def main():\n    return agent(\"p\", model=\"m\")\n", "")
	if err != nil {
		t.Fatalf("run: %v", err)
	}
	data, err := os.ReadFile(filepath.Join(cfg.RunDir, "journal.jsonl"))
	if err != nil {
		t.Fatal(err)
	}
	var dispatch, settle map[string]json.RawMessage
	for _, ln := range strings.Split(string(data), "\n") {
		if strings.TrimSpace(ln) == "" {
			continue
		}
		var m map[string]json.RawMessage
		if err := json.Unmarshal([]byte(ln), &m); err != nil {
			t.Fatalf("parsing journal line: %v", err)
		}
		var typ string
		_ = json.Unmarshal(m["type"], &typ)
		switch typ {
		case "dispatch":
			dispatch = m
		case "settle":
			settle = m
		}
	}
	if dispatch == nil || settle == nil {
		t.Fatalf("want one dispatch and one settle line, got %s", data)
	}
	// Literal field names on both line kinds.
	for _, field := range []string{"type", "time", "key", "path", "attempt", "route", "label"} {
		if _, ok := dispatch[field]; !ok {
			t.Errorf("dispatch line misses literal field %q", field)
		}
	}
	for _, field := range []string{"type", "time", "key", "path", "attempt", "status", "run_ref", "value", "report", "error"} {
		if _, ok := settle[field]; !ok {
			t.Errorf("settle line misses literal field %q", field)
		}
	}
	var key, path, status string
	_ = json.Unmarshal(dispatch["key"], &key)
	_ = json.Unmarshal(dispatch["path"], &path)
	_ = json.Unmarshal(settle["status"], &status)
	if key != wantKey {
		t.Errorf("key = %s, want the independently computed %s", key, wantKey)
	}
	if path != "main/agent0" {
		t.Errorf("path = %q, want main/agent0", path)
	}
	if status != "ok" { // literal status string, not the constant
		t.Errorf("status = %q, want the literal \"ok\"", status)
	}
	var route map[string]string
	_ = json.Unmarshal(dispatch["route"], &route)
	if route["executor"] != "fake" || route["model"] != "m" || route["effort"] != "" || route["profile"] != "" {
		t.Errorf("route fields by literal name: %v", route)
	}
}

// Freeze cycles (cleanup item 2): a nested closure that reaches itself
// through its free variables would recurse without end in go.starlark.net's
// Freeze (functions and cells carry no cycle check) and kill the process,
// on every resume too. The engine detects the cycle before freezing and
// fails the workflow naming the function.
//
// freezeScenario is one freeze case, run in a child process (the test binary
// re-executed with explicit arguments after "--") so a regression kills only
// the child; a container-only cycle is broken by Freeze's own frozen flag and
// ends without an engine error. The child runs the script through Run and
// prints ERROR or RESULT plus the executor call count; the parent asserts on
// that output. smallStack lowers the child's maximum stack so a cycle
// regression crashes fast instead of consuming the default stack.
type freezeScenario struct {
	name       string
	script     string
	want       string // substring wanted in the child output
	wantCalls  int    // executor calls the child must report; -1 skips the check
	smallStack bool
}

// paramScript builds a freeze scenario script whose inner function f takes n
// distinct parameter names (keyword-only when kwonly is set), followed by
// body, so wide signatures are generated programmatically.
func paramScript(n int, kwonly bool, body string) string {
	var b strings.Builder
	b.WriteString("def main():\n    def f(")
	if kwonly {
		b.WriteString("*, ")
	}
	for i := 0; i < n; i++ {
		if i > 0 {
			b.WriteString(", ")
		}
		fmt.Fprintf(&b, "p%d", i)
	}
	b.WriteString("):\n        pass\n")
	b.WriteString(body)
	return b.String()
}

var freezeScenarios = []freezeScenario{
	{
		name: "self",
		script: `def outer():
    def f():
        return f
    return f

def main():
    return parallel([outer()])
`,
		want: "reaches itself", wantCalls: 0, smallStack: true,
	},
	{
		name: "mutual",
		script: `def outer():
    def a():
        return b()
    def b():
        return a()
    return a

def main():
    return pipeline([1], outer())
`,
		want: "reaches itself", wantCalls: 0, smallStack: true,
	},
	{
		name: "container cycle is not fatal",
		script: `def main():
    x = []
    x.append(x)
    parallel([lambda: x])
    return "ok"
`,
		want: `RESULT: "ok"`, wantCalls: 0,
	},
	{
		name: "list dispatch table",
		script: `def main():
    handlers = []
    def h():
        return len(handlers)
    handlers.append(h)
    return parallel([h])
`,
		want: "RESULT: [1]", wantCalls: 0,
	},
	{
		name: "dict dispatch table",
		script: `def main():
    handlers = {}
    def h():
        return len(handlers)
    handlers["h"] = h
    return parallel([h])
`,
		want: "RESULT: [1]", wantCalls: 0,
	},
	{
		name: "tuple cycle broken by a list",
		script: `def main():
    box = []
    def f():
        return len(box) - 1
    t = (f,)
    box.append(t)
    return parallel([f])
`,
		want: "RESULT: [0]", wantCalls: 0,
	},
	{
		name: "tuple DAG is bounded",
		script: `def main():
    t = (1,)
    for i in range(40):
        t = (t, t)
    parallel([lambda: t])
    return 0
`,
		want: "too large", wantCalls: 0,
	},
	{
		name: "tuple root cycle",
		script: `def main():
    def f():
        return len(t)
    t = (f,)
    return parallel(t)
`,
		want: "reaches itself", wantCalls: 0, smallStack: true,
	},
	{
		name: "mixed cycle through a list",
		script: `def main():
    handlers = []
    def f():
        return (len(handlers), g)
    def g():
        return f
    handlers.append(g)
    return parallel([f])
`,
		want: "reaches itself", wantCalls: 0, smallStack: true,
	},
	{
		name: "mixed cycle reordered",
		script: `def main():
    handlers = []
    def f():
        return (g, len(handlers))
    def g():
        return f
    handlers.append(g)
    return parallel([f])
`,
		want: "reaches itself", wantCalls: 0, smallStack: true,
	},
	{
		name: "prefix hides a closure",
		script: `def main():
    x = None
    def f():
        if x != None:
            x.append(1)
            return agent(str(len(x)), model="m")
    pair = (0, [f])
    table = [pair[:1], pair]
    def task():
        return table[1][1][0]()
    parallel([task])
    x = []
    return parallel([task])
`,
		want: "frozen", wantCalls: 0,
	},
	{
		name: "hidden self-reference behind a prefix",
		script: `def main():
    def f():
        return pair
    pair = (0, f)
    table = [pair[:1], pair]
    def task():
        return len(table)
    return parallel([task])
`,
		want: "reaches itself", wantCalls: 0, smallStack: true,
	},
	{
		name: "tuple DAG behind a prefix",
		script: `def main():
    d = (1,)
    for i in range(22):
        d = (d, d)
    t = (0, d)
    table = [t[:1], t]
    def task():
        return len(table)
    return parallel([task])
`,
		want: "too large", wantCalls: 0,
	},
	{
		name: "closure chain",
		script: `def main():
    f = lambda: 0
    for i in range(1 << 16):
        f = lambda prev=f: 0
        f = lambda prev=f: 0
    return parallel([f])
`,
		want: "RESULT: [0]", wantCalls: 0,
	},
	{
		// 4,096 required keyword-only slots behind a shared tuple DAG: the
		// mandatory placeholders are charged in the function's size, so the
		// expansion is rejected as too large instead of reaching native
		// Freeze.
		name: "kwonly DAG with 4096 required slots",
		script: paramScript(4096, true, `    t = f
    for i in range(18):
        t = (t, t)
    return parallel([lambda: len(t)])
`),
		want: "too large", wantCalls: 0,
	},
	{
		// 131,072 aliases of one function with 4,096 required positional
		// parameters: the memoized size is consulted before the parameters
		// are enumerated, so the repeated visits stay cheap.
		name: "wide positional aliases",
		script: paramScript(4096, false, `    xs = [f] * 131072
    return parallel([lambda: len(xs)])
`),
		want: "RESULT: [131072]", wantCalls: 0,
	},
	{
		// A real keyword-only default is walked as a child and must not be
		// charged again as a mandatory placeholder: with *args and **kw
		// trailing slots the depth-18 DAG stays under the cap.
		name: "tuple DAG with a real kwonly default",
		script: `def main():
    def f(*args, k=1, **kw):
        pass
    t = f
    for i in range(18):
        t = (t, t)
    return parallel([lambda: len(t)])
`,
		want: "RESULT: [2]", wantCalls: 0,
	},
}

func TestFreezeCycle(t *testing.T) {
	if scenario, runDir, ok := freezeChildArgs(); ok {
		runFreezeChild(scenario, runDir)
		return
	}
	for _, sc := range freezeScenarios {
		t.Run(sc.name, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
			defer cancel()
			cmd := exec.CommandContext(ctx, os.Args[0], "-test.run", "^TestFreezeCycle$", "--", "freeze-child", sc.name, t.TempDir())
			out, err := cmd.CombinedOutput()
			if ctx.Err() == context.DeadlineExceeded {
				t.Fatalf("child missed the 30s deadline\n%s", out)
			}
			if err != nil {
				t.Fatalf("child crashed instead of reporting: %v\n%s", err, out)
			}
			if !strings.Contains(string(out), sc.want) {
				t.Errorf("child output missing %q:\n%s", sc.want, out)
			}
			if sc.wantCalls >= 0 && !strings.Contains(string(out), fmt.Sprintf("CALLS: %d", sc.wantCalls)) {
				t.Errorf("child output missing CALLS: %d:\n%s", sc.wantCalls, out)
			}
		})
	}
}

// freezeChildArgs reads the explicit re-exec arguments after "--".
func freezeChildArgs() (scenario, runDir string, ok bool) {
	for i, a := range os.Args {
		if a == "--" && i+4 <= len(os.Args) && os.Args[i+1] == "freeze-child" {
			return os.Args[i+2], os.Args[i+3], true
		}
	}
	return "", "", false
}

func runFreezeChild(scenario, runDir string) {
	var sc *freezeScenario
	for i := range freezeScenarios {
		if freezeScenarios[i].name == scenario {
			sc = &freezeScenarios[i]
		}
	}
	if sc == nil {
		fmt.Println("ERROR: unknown scenario", scenario)
		os.Exit(2)
	}
	if sc.smallStack {
		debug.SetMaxStack(8 << 20)
	}
	fake := &fakeExec{}
	cfg := Config{RunDir: runDir, WorkDir: runDir, Cap: 4, Exec: fake, Routes: fakeResolver{}}
	result, err := Run(context.Background(), cfg, []byte(sc.script), "freeze.star", nil)
	if err != nil {
		fmt.Println("ERROR:", err)
	} else {
		fmt.Println("RESULT:", string(result))
	}
	fmt.Println("CALLS:", fake.numCalls())
	os.Exit(0)
}

// Item 1 (round 2): a closure reached through an already-frozen container
// must still have its current captures frozen. Rebinding a captured variable
// between two shares and re-sharing through the frozen container used to
// leave the new value mutable across child threads: a data race and
// timing-dependent call keys.
func TestFreezeReboundCapture(t *testing.T) {
	fake := &fakeExec{}
	cfg := testConfig(t, fake, fakeResolver{})
	_, err := runScript(t, cfg, `def main():
    x = []
    f = lambda: x.append(1)
    box = [f]
    parallel([lambda: box])
    x = []
    return parallel([lambda: box[0](), lambda: box[0]()])
`, "")
	if err == nil || !strings.Contains(err.Error(), "frozen") {
		t.Fatalf("want a frozen-list error, got %v", err)
	}
	if n := fake.numCalls(); n != 0 {
		t.Errorf("want 0 executor calls, got %d", n)
	}
}

// Item 6 (round 2): a path that settled ok under a new key (a route change
// on resume) is not reported as unresolved forever, and journal history is
// consulted only when the run ends on an unresolved call.
func TestStaleUnresolvedPaths(t *testing.T) {
	script := `
def main():
    a = agent("a", model="m1", label="a")
    b = agent("b", model="m2", label="b")
    return [a, b]
`
	resolver := &fakeResolver{profiles: map[string]string{"m1": "p1", "m2": "p1"}}
	fake1 := &fakeExec{unresolvedFor: map[string]bool{"a": true}}
	cfg := testConfig(t, fake1, resolver)
	if _, err := runScript(t, cfg, script, ""); err == nil {
		t.Fatal("run 1: want the unresolved error")
	}
	// Run 2: m1's profile changes, so a re-keys and settles ok; b fails with
	// a Go error. The stale unresolved line under a's old key must not be
	// reported.
	resolver.profiles["m1"] = "p2"
	fake2 := &fakeExec{goErrorFor: map[string]bool{"b": true}}
	cfg.Exec = fake2
	_, err := runScript(t, cfg, script, "")
	if err == nil {
		t.Fatal("run 2: want b's error")
	}
	if strings.Contains(err.Error(), "unresolved calls") {
		t.Errorf("run 2 reports a stale unresolved path: %v", err)
	}
	if n := fake2.numCalls(); n != 2 {
		t.Errorf("run 2: want 2 executor calls (a re-keyed, b), got %d", n)
	}
	// Run 3: a replays ok under its new key; c goes unresolved. The error
	// lists c's path only, not a's stale one.
	script3 := `
def main():
    a = agent("a", model="m1", label="a")
    c = agent("c", model="m2", label="c")
    return [a, c]
`
	fake3 := &fakeExec{unresolvedFor: map[string]bool{"c": true}}
	cfg.Exec = fake3
	_, err = runScript(t, cfg, script3, "")
	if err == nil || !strings.Contains(err.Error(), "main/agent1") {
		t.Fatalf("run 3: want c's unresolved path, got %v", err)
	}
	if strings.Contains(err.Error(), "main/agent0") {
		t.Errorf("run 3 reports a's stale path although a settled ok under its new key: %v", err)
	}
	if n := fake3.numCalls(); n != 1 {
		t.Errorf("run 3: want 1 executor call (a replays), got %d", n)
	}

	t.Run("reverse chronology", func(t *testing.T) {
		// Profile A settles both parallel calls ok; profile B re-keys both
		// and settles both unresolved. Every later resume must list both
		// paths, even though the first visited unresolved call stops the run
		// before the second is looked up.
		script := `
def main():
    return parallel([
        lambda: agent("a", model="m1", label="a"),
        lambda: agent("b", model="m1", label="b"),
    ])
`
		resolver := &fakeResolver{profiles: map[string]string{"m1": "pA"}}
		fakeA := &fakeExec{}
		cfg := testConfig(t, fakeA, resolver)
		if _, err := runScript(t, cfg, script, ""); err != nil {
			t.Fatalf("run A: %v", err)
		}
		resolver.profiles["m1"] = "pB"
		fakeB := &fakeExec{unresolvedFor: map[string]bool{"a": true, "b": true}}
		cfg.Exec = fakeB
		fakeB.onRun = rendezvousSibling(t, cfg.RunDir, "a", "b")
		_, err := runScript(t, cfg, script, "")
		if err == nil {
			t.Fatal("run B: want the unresolved error")
		}
		const p1 = "main/parallel0[0]/agent0"
		const p2 = "main/parallel0[1]/agent0"
		for _, p := range []string{p1, p2} {
			if !strings.Contains(err.Error(), p) {
				t.Errorf("run B: error does not list %s: %v", p, err)
			}
		}
		for i := 0; i < 3; i++ {
			fakeN := &fakeExec{}
			cfg.Exec = fakeN
			_, err = runScript(t, cfg, script, "")
			if err == nil {
				t.Fatalf("resume %d: want error, got nil", i)
			}
			for _, p := range []string{p1, p2} {
				if !strings.Contains(err.Error(), p) {
					t.Errorf("resume %d: error does not list %s: %v", i, p, err)
				}
			}
			if n := fakeN.numCalls(); n != 0 {
				t.Errorf("resume %d: want 0 executor calls, got %d", i, n)
			}
		}
	})

	t.Run("same-run success beside an unresolved sibling", func(t *testing.T) {
		// Run 1 leaves a unresolved under profile pA. Run 2 (profile pB)
		// re-keys both calls: a settles ok this run, b stays unresolved. The
		// error lists b's path only: a's live success overrides its older
		// unresolved line.
		script := `
def main():
    a = agent("a", model="m1", label="a")
    b = agent("b", model="m1", label="b")
    return [a, b]
`
		resolver := &fakeResolver{profiles: map[string]string{"m1": "pA"}}
		fake1 := &fakeExec{unresolvedFor: map[string]bool{"a": true}}
		cfg := testConfig(t, fake1, resolver)
		if _, err := runScript(t, cfg, script, ""); err == nil {
			t.Fatal("run 1: want the unresolved error")
		}
		resolver.profiles["m1"] = "pB"
		fake2 := &fakeExec{unresolvedFor: map[string]bool{"b": true}}
		cfg.Exec = fake2
		_, err := runScript(t, cfg, script, "")
		if err == nil {
			t.Fatal("run 2: want the unresolved error")
		}
		if !strings.Contains(err.Error(), "main/agent1") {
			t.Errorf("run 2: error does not list b's path: %v", err)
		}
		if strings.Contains(err.Error(), "main/agent0") {
			t.Errorf("run 2: error lists a's path although a settled ok this run: %v", err)
		}
	})

	t.Run("replay hit overrides an older unresolved line", func(t *testing.T) {
		// One unchanged sequential script; only the resolver profiles vary
		// between runs. a is unresolved under profile B, then replays ok
		// under profile A while b goes unresolved under profile C: the error
		// must list b's path only, because a's terminal replay hit resolves
		// its path for the run.
		script := `
def main():
    a = agent("a", model="ma", label="a")
    b = agent("b", model="mb", label="b")
    return [a, b]
`
		resolver := &fakeResolver{profiles: map[string]string{"ma": "pA", "mb": "pA"}}
		fake1 := &fakeExec{}
		cfg := testConfig(t, fake1, resolver)
		// Run 1 (A, A): both ok, two calls, no error.
		if _, err := runScript(t, cfg, script, ""); err != nil {
			t.Fatalf("run 1: %v", err)
		}
		if n := fake1.numCalls(); n != 2 {
			t.Errorf("run 1: want 2 executor calls, got %d", n)
		}
		// Run 2 (B, A): a re-keys and settles unresolved; b never runs.
		resolver.profiles["ma"] = "pB"
		fake2 := &fakeExec{unresolvedFor: map[string]bool{"a": true}}
		cfg.Exec = fake2
		_, err := runScript(t, cfg, script, "")
		if err == nil || !strings.Contains(err.Error(), "main/agent0") {
			t.Fatalf("run 2: want a's unresolved path, got %v", err)
		}
		if strings.Contains(err.Error(), "main/agent1") {
			t.Errorf("run 2 lists b's path although b never ran: %v", err)
		}
		if n := fake2.numCalls(); n != 1 {
			t.Errorf("run 2: want 1 executor call, got %d", n)
		}
		// Run 3 (A, C): a replays ok, b re-keys and goes unresolved.
		resolver.profiles["ma"] = "pA"
		resolver.profiles["mb"] = "pC"
		fake3 := &fakeExec{unresolvedFor: map[string]bool{"b": true}}
		cfg.Exec = fake3
		_, err = runScript(t, cfg, script, "")
		if err == nil || !strings.Contains(err.Error(), "main/agent1") {
			t.Fatalf("run 3: want b's unresolved path, got %v", err)
		}
		if strings.Contains(err.Error(), "main/agent0") {
			t.Errorf("run 3 lists a's path although a replayed ok: %v", err)
		}
		if n := fake3.numCalls(); n != 1 {
			t.Errorf("run 3: want 1 executor call (b only), got %d", n)
		}
		// Run 4 (A, C again): both replay, zero calls, same error.
		fake4 := &fakeExec{}
		cfg.Exec = fake4
		_, err = runScript(t, cfg, script, "")
		if err == nil || !strings.Contains(err.Error(), "main/agent1") {
			t.Fatalf("run 4: want b's unresolved path, got %v", err)
		}
		if strings.Contains(err.Error(), "main/agent0") {
			t.Errorf("run 4 lists a's path although a replayed ok: %v", err)
		}
		if n := fake4.numCalls(); n != 0 {
			t.Errorf("run 4: want 0 executor calls, got %d", n)
		}
	})

	t.Run("return to a previously unresolved profile", func(t *testing.T) {
		// BB then AA, then resume BB: both calls replay their unresolved
		// hits from the first run. Whichever sibling stops the run first,
		// the other's stopped lookup must still contribute its path, because
		// the latest persisted status per path is ok from the AA run.
		script := `
def main():
    return parallel([
        lambda: agent("a", model="ma", label="a"),
        lambda: agent("b", model="mb", label="b"),
    ])
`
		resolver := &fakeResolver{profiles: map[string]string{"ma": "pB", "mb": "pB"}}
		fake1 := &fakeExec{unresolvedFor: map[string]bool{"a": true, "b": true}}
		cfg := testConfig(t, fake1, resolver)
		fake1.onRun = rendezvousSibling(t, cfg.RunDir, "a", "b")
		if _, err := runScript(t, cfg, script, ""); err == nil {
			t.Fatal("run BB: want the unresolved error")
		}
		resolver.profiles["ma"] = "pA"
		resolver.profiles["mb"] = "pA"
		fake2 := &fakeExec{}
		cfg.Exec = fake2
		if _, err := runScript(t, cfg, script, ""); err != nil {
			t.Fatalf("run AA: %v", err)
		}
		resolver.profiles["ma"] = "pB"
		resolver.profiles["mb"] = "pB"
		fake3 := &fakeExec{}
		cfg.Exec = fake3
		_, err := runScript(t, cfg, script, "")
		if err == nil {
			t.Fatal("resume BB: want the unresolved error")
		}
		for _, p := range []string{"main/parallel0[0]/agent0", "main/parallel0[1]/agent0"} {
			if !strings.Contains(err.Error(), p) {
				t.Errorf("resume BB: error does not list %s: %v", p, err)
			}
		}
		if n := fake3.numCalls(); n != 0 {
			t.Errorf("resume BB: want 0 executor calls, got %d", n)
		}
	})

	t.Run("mixed profile resume after both histories", func(t *testing.T) {
		// AA then BB, then resume AB: a replays its ok hit from AA and b its
		// unresolved hit from BB. Only b's path is listed, whether a looked
		// up its key before or after b stopped the run.
		script := `
def main():
    return parallel([
        lambda: agent("a", model="ma", label="a"),
        lambda: agent("b", model="mb", label="b"),
    ])
`
		resolver := &fakeResolver{profiles: map[string]string{"ma": "pA", "mb": "pA"}}
		fake1 := &fakeExec{}
		cfg := testConfig(t, fake1, resolver)
		if _, err := runScript(t, cfg, script, ""); err != nil {
			t.Fatalf("run AA: %v", err)
		}
		resolver.profiles["ma"] = "pB"
		resolver.profiles["mb"] = "pB"
		fake2 := &fakeExec{unresolvedFor: map[string]bool{"a": true, "b": true}}
		cfg.Exec = fake2
		fake2.onRun = rendezvousSibling(t, cfg.RunDir, "a", "b")
		if _, err := runScript(t, cfg, script, ""); err == nil {
			t.Fatal("run BB: want the unresolved error")
		}
		resolver.profiles["ma"] = "pA"
		fake3 := &fakeExec{}
		cfg.Exec = fake3
		_, err := runScript(t, cfg, script, "")
		if err == nil || !strings.Contains(err.Error(), "main/parallel0[1]/agent0") {
			t.Fatalf("resume AB: want b's path, got %v", err)
		}
		if strings.Contains(err.Error(), "main/parallel0[0]/agent0") {
			t.Errorf("resume AB lists a's path although a replayed ok: %v", err)
		}
		if n := fake3.numCalls(); n != 0 {
			t.Errorf("resume AB: want 0 executor calls, got %d", n)
		}
	})
}

// Item 11 (round 2): key material includes the route profile. A profile
// change re-keys exactly the affected call on resume.
func TestReplayRouteProfile(t *testing.T) {
	script := `
SCHEMA = {"type": "object", "properties": {"x": {"type": "integer"}}, "required": ["x"]}
def main():
    a = agent("a", model="m1", effort="high", schema=SCHEMA, label="a")
    b = agent("b", model="m2", effort="high", schema=SCHEMA, label="b")
    return [a, b]
`
	resolver := &fakeResolver{profiles: map[string]string{"m1": "p1", "m2": "p1"}}
	fake1 := &fakeExec{}
	cfg := testConfig(t, fake1, resolver)
	result1, err := runScript(t, cfg, script, "")
	if err != nil {
		t.Fatalf("run 1: %v", err)
	}
	if n := fake1.numCalls(); n != 2 {
		t.Fatalf("run 1: want 2 calls, got %d", n)
	}
	// The first call's key is the sha256 of this literal, computed
	// independently with python hashlib, never derived from callKey:
	// {"path":"main/agent0","prompt":"a","model":"m1","effort":"high","schema":{"properties":{"x":{"type":"integer"}},"required":["x"],"type":"object"},"route":{"executor":"fake","model":"m1","effort":"high","profile":"p1"}}
	const wantKey = "34f5e469867fa695ee759ee98580b096239a0543b6582891ab71c46e6bc4bdd2"
	if fake1.calls[0].Key != wantKey {
		t.Errorf("first call key = %s, want the independently computed %s", fake1.calls[0].Key, wantKey)
	}
	resolver.profiles["m1"] = "p2"
	fake2 := &fakeExec{}
	cfg.Exec = fake2
	result2, err := runScript(t, cfg, script, "")
	if err != nil {
		t.Fatalf("run 2: %v", err)
	}
	if got := fake2.labels(); len(got) != 1 || got[0] != "a" {
		t.Errorf("run 2: want only call a to re-run, got %v", got)
	}
	assertJSONEqual(t, "run 2 result", result2, string(result1))
}

// Item 11 (round 2): schema key order, label, phase and artifact are not key
// material. A replay under all of those changes makes zero executor calls and
// rewrites the artifact at its new path from the journaled report.
func TestReplayKeyExclusions(t *testing.T) {
	script1 := `
SCHEMA = {"b": {"type": "integer"}, "a": {"type": "integer"}}
def main():
    return agent("p", model="m", schema=SCHEMA, label="l1", phase="ph1", artifact="art1.md")
`
	script2 := `
SCHEMA = {"a": {"type": "integer"}, "b": {"type": "integer"}}
def main():
    return agent("p", model="m", schema=SCHEMA, label="l2", phase="ph2", artifact="art2.md")
`
	fake1 := &fakeExec{}
	cfg := testConfig(t, fake1, &fakeResolver{})
	cfg.WorkDir = filepath.Join(cfg.RunDir, "work")
	result1, err := runScript(t, cfg, script1, "")
	if err != nil {
		t.Fatalf("run 1: %v", err)
	}
	data1, err := os.ReadFile(filepath.Join(cfg.WorkDir, "art1.md"))
	if err != nil {
		t.Fatalf("run 1 artifact: %v", err)
	}
	fake2 := &fakeExec{}
	cfg.Exec = fake2
	result2, err := runScript(t, cfg, script2, "")
	if err != nil {
		t.Fatalf("run 2: %v", err)
	}
	if n := fake2.numCalls(); n != 0 {
		t.Errorf("run 2: want 0 executor calls, got %d", n)
	}
	if string(result1) != string(result2) {
		t.Errorf("run 2 result differs: %s vs %s", result1, result2)
	}
	data2, err := os.ReadFile(filepath.Join(cfg.WorkDir, "art2.md"))
	if err != nil {
		t.Fatalf("artifact not rewritten at the new path on replay: %v", err)
	}
	if string(data1) != string(data2) {
		t.Errorf("replayed artifact holds %q, want the journaled report %q", data2, data1)
	}
}

// holdResolver resolves like fakeResolver but can hold one model's lookup
// until the test releases it, parking that call before its key is computed.
// The maps are written between runs only, never during one.
type holdResolver struct {
	profiles map[string]string
	hold     map[string]chan struct{}
}

func (r *holdResolver) Resolve(model, effort string) (Route, error) {
	if ch, ok := r.hold[model]; ok {
		<-ch
	}
	return Route{Executor: "fake", Model: model, Effort: effort, Profile: r.profiles[model]}, nil
}

// sentinelExec delegates to the fake but answers one label with the test's
// sentinel error, so a mixed failure has a primary cause the test can
// classify with errors.Is. after runs once the labeled call's own Run has
// returned, when set; returned closes just before the sentinel is returned.
type sentinelExec struct {
	*fakeExec
	label    string
	sentinel error
	after    func()
	returned chan struct{}
}

func (s *sentinelExec) Run(ctx context.Context, call Call) (Outcome, error) {
	if call.Options.Label != s.label {
		return s.fakeExec.Run(ctx, call)
	}
	out, err := s.fakeExec.Run(ctx, call)
	if s.after != nil {
		s.after()
	}
	if s.returned != nil {
		close(s.returned)
	}
	if err != nil {
		return out, err
	}
	return Outcome{}, s.sentinel
}

// H1: a primary error must not drop a known unresolved path from the run
// error, and a primary-only stop must not gain one. In the mixed failure a
// re-keys back to its unresolved key while its path's latest status is ok
// (so the journal supplement cannot recover the path), b's unresolved
// outcome opens the stop, c fails with a Go error, and a's held replay hit
// lands last: stoppedHit must still contribute a's path.
func TestMixedFailureKeepsUnresolvedPath(t *testing.T) {
	sentinel := errors.New("sentinel failure of c")

	t.Run("mixed failure keeps the unresolved path", func(t *testing.T) {
		const (
			pathA = "main/parallel0[0]/agent0"
			pathB = "main/parallel0[1]/agent0"
		)
		script := `
ma = "ma"
mb = "mb"
mc = "mc"
def main():
    return parallel([
        lambda: agent("a", model=ma, label="a"),
        lambda: agent("b", model=mb, label="b"),
        lambda: agent("c", model=mc, label="c"),
    ])
`
		resolver := &holdResolver{profiles: map[string]string{"ma": "U", "mb": "A", "mc": "A"}}
		cfg := testConfig(t, &fakeExec{unresolvedFor: map[string]bool{"a": true}}, resolver)
		// Run 1 (UAA): a settles unresolved under profile U.
		if _, err := runScript(t, cfg, script, ""); err == nil {
			t.Fatal("run 1: want the unresolved error")
		}
		// Run 2 (A for a): a re-keys and settles ok, so its path's latest
		// status is ok while its U key stays unresolved in the journal. A
		// fresh executor answers ok: the fake answers per label, and a's
		// label must not stay unresolved under the new profile.
		resolver.profiles["ma"] = "A"
		cfg.Exec = &fakeExec{}
		if _, err := runScript(t, cfg, script, ""); err != nil {
			t.Fatalf("run 2: %v", err)
		}
		// Run 3 (UUE): a re-keys back to its unresolved key and is held at
		// its model lookup; b re-keys and settles unresolved (the stop); c
		// re-keys and fails with the sentinel (the primary).
		resolver.profiles["ma"] = "U"
		resolver.profiles["mb"] = "U"
		resolver.profiles["mc"] = "E"
		gateA := make(chan struct{})
		resolver.hold = map[string]chan struct{}{"ma": gateA}
		baseline, _ := pollJournal(cfg.RunDir)
		cReturned := make(chan struct{})
		fake := &fakeExec{unresolvedFor: map[string]bool{"b": true}}
		// Admit b and c before either returns: each signals its entry and
		// waits for the other's, so neither stop can refuse the other's
		// dispatch at the gate.
		bIn := make(chan struct{})
		cIn := make(chan struct{})
		fake.onRun = func(call Call) {
			switch call.Options.Label {
			case "b":
				close(bIn)
				select {
				case <-cIn:
				case <-time.After(5 * time.Second):
					t.Error("c never entered Run")
				}
			case "c":
				close(cIn)
				select {
				case <-bIn:
				case <-time.After(5 * time.Second):
					t.Error("b never entered Run")
				}
			}
		}
		cfg.Exec = &sentinelExec{
			fakeExec: fake,
			label:    "c",
			sentinel: sentinel,
			returned: cReturned,
			after: func() {
				// c fails only once b's unresolved settle is durable, so
				// b's stop is registered before c's primary error.
				deadline := time.Now().Add(5 * time.Second)
				for time.Now().Before(deadline) {
					if settles, _ := pollJournal(cfg.RunDir); settles > baseline {
						return
					}
					time.Sleep(time.Millisecond)
				}
				t.Error("b's settle never became visible")
			},
		}
		go func() {
			select {
			case <-cReturned:
			case <-time.After(5 * time.Second):
				t.Error("c never returned")
			}
			// Let c's failure land as the primary error before releasing
			// a, so a's stopped replay hit faces the mixed failure.
			time.Sleep(50 * time.Millisecond)
			close(gateA)
		}()
		_, err := runScript(t, cfg, script, "")
		if err == nil {
			t.Fatal("want the mixed failure error")
		}
		if !errors.Is(err, sentinel) {
			t.Errorf("error does not unwrap to c's sentinel: %v", err)
		}
		// The exact sorted list pins both presences (a and b) and the
		// absence of c, whose path appears only in its own traceback.
		want := "unresolved calls: " + pathA + ", " + pathB
		if !strings.Contains(err.Error(), want) {
			t.Errorf("error does not list exactly %q: %v", want, err)
		}
		got := map[string]bool{}
		for _, l := range fake.labels() {
			got[l] = true
		}
		if len(got) != 2 || !got["b"] || !got["c"] {
			t.Errorf("run 3 executor calls = %v, want exactly b and c (a replays)", fake.labels())
		}
	})

	t.Run("primary-only stop lists no unresolved path", func(t *testing.T) {
		// Control for the guard's other half: when no unresolved stop ever
		// opened the list, a late terminal-unresolved replay hit must not
		// create one.
		const pathA = "main/parallel0[0]/agent0"
		script := `
ma = "ma"
mc = "mc"
def main():
    return parallel([
        lambda: agent("a", model=ma, label="a"),
        lambda: agent("c", model=mc, label="c"),
    ])
`
		resolver := &holdResolver{profiles: map[string]string{"ma": "U", "mc": "A"}}
		cfg := testConfig(t, &fakeExec{unresolvedFor: map[string]bool{"a": true}}, resolver)
		// Run 1: a settles unresolved under profile U.
		if _, err := runScript(t, cfg, script, ""); err == nil {
			t.Fatal("run 1: want the unresolved error")
		}
		// Run 2: c re-keys and fails with the sentinel; a is held and
		// released only after c's failure landed, so its stopped replay hit
		// faces a primary-only stop.
		resolver.profiles["mc"] = "E"
		gateA := make(chan struct{})
		resolver.hold = map[string]chan struct{}{"ma": gateA}
		cReturned := make(chan struct{})
		cfg.Exec = &sentinelExec{fakeExec: &fakeExec{}, label: "c", sentinel: sentinel, returned: cReturned}
		go func() {
			select {
			case <-cReturned:
			case <-time.After(5 * time.Second):
				t.Error("c never returned")
			}
			time.Sleep(50 * time.Millisecond)
			close(gateA)
		}()
		_, err := runScript(t, cfg, script, "")
		if err == nil {
			t.Fatal("want c's error")
		}
		if !errors.Is(err, sentinel) {
			t.Errorf("error does not unwrap to c's sentinel: %v", err)
		}
		if strings.Contains(err.Error(), "unresolved calls") {
			t.Errorf("primary-only stop lists unresolved paths: %v", err)
		}
		if strings.Contains(err.Error(), pathA) {
			t.Errorf("primary-only stop lists a's path: %v", err)
		}
	})
}
