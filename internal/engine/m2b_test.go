package engine

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// dispatchTimes reads the time field of the journal's dispatch lines through
// the shared test journal decoder.
func dispatchTimes(t *testing.T, runDir string) []string {
	t.Helper()
	var out []string
	for _, l := range readJournal(t, runDir) {
		if l.Type == "dispatch" {
			out = append(out, l.Time)
		}
	}
	return out
}

// TestMaxCallsOpenAttemptReattachesAtCap: at the cap, an open attempt
// re-attaches (no new dispatch line, no cap error) and settles.
func TestMaxCallsOpenAttemptReattachesAtCap(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	fx := &fakeExec{goErrorFor: map[string]bool{"a": true}}
	cfg := Config{RunDir: dir, WorkDir: dir, Exec: fx, Routes: fakeResolver{}, MaxCalls: 1}
	script := `def main():
    return agent("p", model="m", label="a")
`
	if _, err := runScript(t, cfg, script, ""); err == nil {
		t.Fatal("first run: want executor error")
	}
	if n := len(dispatchesOf(readJournal(t, dir))); n != 1 {
		t.Fatalf("first run: got %d dispatch lines, want 1", n)
	}
	fx.mu.Lock()
	fx.goErrorFor = map[string]bool{}
	fx.mu.Unlock()
	// Resume at the cap: the open attempt re-attaches under the same attempt.
	v, err := runScript(t, cfg, script, "")
	if err != nil {
		t.Fatalf("resume at cap: %v", err)
	}
	assertJSONEqual(t, "result", v, `"report of a"`)
	if n := len(dispatchesOf(readJournal(t, dir))); n != 1 {
		t.Fatalf("resume wrote a second dispatch line: got %d, want 1", n)
	}
	if len(fx.calls) != 2 || fx.calls[1].Attempt != 1 {
		t.Fatalf("resume calls: got %+v, want attempt 1 re-attach", fx.calls)
	}
}

// TestMaxCallsCountSurvivesResume: dispatch lines from an earlier run count
// against the cap on resume; re-attached and replayed calls add none.
func TestMaxCallsCountSurvivesResume(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	fx := &fakeExec{goErrorFor: map[string]bool{"b": true}}
	cfg := Config{RunDir: dir, WorkDir: dir, Exec: fx, Routes: fakeResolver{}, MaxCalls: 2}
	script := `def main():
    a = agent("p1", model="m", label="a")
    b = agent("p2", model="m", label="b")
    c = agent("p3", model="m", label="c")
    return [a, b, c]
`
	if _, err := runScript(t, cfg, script, ""); err == nil {
		t.Fatal("first run: want executor error on b")
	}
	// The first call settled ok before the cap stopped the run.
	if settles := settlesOf(readJournal(t, dir)); len(settles) == 0 || settles[0].Status != StatusOK {
		t.Fatalf("first settle %+v, want ok", settles)
	}
	fx.mu.Lock()
	fx.goErrorFor = map[string]bool{}
	fx.mu.Unlock()
	_, err := runScript(t, cfg, script, "")
	if err == nil || !strings.Contains(err.Error(), "call cap of 2") {
		t.Fatalf("resume: got error %v, want call-cap error for c", err)
	}
	// a replayed, b re-attached and settled, c refused: still exactly the two
	// dispatch lines the first run wrote.
	if n := len(dispatchesOf(readJournal(t, dir))); n != 2 {
		t.Fatalf("got %d dispatch lines across both runs, want 2", n)
	}
}

// TestDispatchedAtFresh: the executor sees the dispatch line's journaled time.
func TestDispatchedAtFresh(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	fx := &fakeExec{}
	cfg := Config{RunDir: dir, WorkDir: dir, Exec: fx, Routes: fakeResolver{}}
	script := `def main():
    return agent("p", model="m", label="a")
`
	if _, err := runScript(t, cfg, script, ""); err != nil {
		t.Fatal(err)
	}
	times := dispatchTimes(t, dir)
	if len(times) != 1 {
		t.Fatalf("got %d dispatch lines, want 1", len(times))
	}
	want, err := time.Parse(time.RFC3339Nano, times[0])
	if err != nil {
		t.Fatal(err)
	}
	got := fx.calls[0].DispatchedAt
	if !got.Equal(want) {
		t.Fatalf("DispatchedAt = %v, want journaled %v", got, want)
	}
}

// rewriteDispatchTime rewrites every dispatch line's time to the literal, so
// a re-attach oracle is a known journal value, not the test's own clock.
func rewriteDispatchTime(t *testing.T, runDir, literal string) {
	t.Helper()
	path := filepath.Join(runDir, "journal.jsonl")
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("reading journal: %v", err)
	}
	var out []string
	for _, ln := range strings.Split(string(data), "\n") {
		if strings.TrimSpace(ln) == "" {
			continue
		}
		var m map[string]any
		if err := json.Unmarshal([]byte(ln), &m); err != nil {
			t.Fatalf("parsing journal line: %v", err)
		}
		if m["type"] == "dispatch" {
			m["time"] = literal
		}
		b, err := json.Marshal(m)
		if err != nil {
			t.Fatalf("marshaling journal line: %v", err)
		}
		out = append(out, string(b))
	}
	if err := os.WriteFile(path, []byte(strings.Join(out, "\n")+"\n"), 0o644); err != nil {
		t.Fatalf("writing journal: %v", err)
	}
}

// TestDispatchedAtReattach: on a re-attached attempt the executor sees the
// journal's original dispatch time, not the resume's clock. The oracle is a
// literal old timestamp written into the journal, so only a genuine journal
// read produces it.
func TestDispatchedAtReattach(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	fx := &fakeExec{goErrorFor: map[string]bool{"a": true}}
	cfg := Config{RunDir: dir, WorkDir: dir, Exec: fx, Routes: fakeResolver{}}
	script := `def main():
    return agent("p", model="m", label="a")
`
	if _, err := runScript(t, cfg, script, ""); err == nil {
		t.Fatal("first run: want executor error")
	}
	first := fx.calls[0].DispatchedAt
	if first.IsZero() {
		t.Fatal("first run: DispatchedAt is zero")
	}
	const old = "2001-02-03T04:05:06.000000007Z"
	rewriteDispatchTime(t, dir, old)
	fx.mu.Lock()
	fx.goErrorFor = map[string]bool{}
	fx.mu.Unlock()
	if _, err := runScript(t, cfg, script, ""); err != nil {
		t.Fatal(err)
	}
	want, err := time.Parse(time.RFC3339Nano, old)
	if err != nil {
		t.Fatal(err)
	}
	got := fx.calls[1].DispatchedAt
	if !got.Equal(want) {
		t.Fatalf("re-attach DispatchedAt = %v, want the journaled literal %v", got, want)
	}
	if got.Equal(first) {
		t.Fatal("re-attach DispatchedAt equals the first run's clock, not the journal's literal")
	}
	if n := len(dispatchTimes(t, dir)); n != 1 {
		t.Fatalf("re-attach wrote a second dispatch line: %d", n)
	}
}

// TestReattachRestoresLabel: on a re-attached open attempt the executor sees
// the dispatch line's journaled label, not the resume script's, so a
// replayed dispatch sends the same --name under the same request ID. The
// label is not part of the call key, so the script may name it differently.
func TestReattachRestoresLabel(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	fx := &fakeExec{goErrorFor: map[string]bool{"first": true}}
	cfg := Config{RunDir: dir, WorkDir: dir, Exec: fx, Routes: fakeResolver{}}
	first := `def main():
    return agent("p", model="m", label="first")
`
	if _, err := runScript(t, cfg, first, ""); err == nil {
		t.Fatal("first run: want executor error")
	}
	fx.mu.Lock()
	fx.goErrorFor = map[string]bool{}
	fx.mu.Unlock()
	second := `def main():
    return agent("p", model="m", label="second")
`
	if _, err := runScript(t, cfg, second, ""); err != nil {
		t.Fatal(err)
	}
	if len(fx.calls) != 2 {
		t.Fatalf("got %d calls, want 2", len(fx.calls))
	}
	if fx.calls[0].Key != fx.calls[1].Key {
		t.Fatalf("key changed across the label edit: %q vs %q", fx.calls[0].Key, fx.calls[1].Key)
	}
	if got := fx.calls[1].Options.Label; got != "first" {
		t.Fatalf("re-attach label = %q, want the journaled %q", got, "first")
	}
	if fx.calls[0].Reattached {
		t.Fatal("the first dispatch is marked re-attached")
	}
	if !fx.calls[1].Reattached {
		t.Fatal("the re-attached attempt is not marked Reattached")
	}
}

// TestMaxCallsSameKeyRetries: the cap counts dispatch lines, not distinct
// keys. Two failed attempts of one key exhaust a cap of 2; the next resume
// refuses the third dispatch.
func TestMaxCallsSameKeyRetries(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	fx := &fakeExec{failFor: map[string]bool{"a": true}}
	cfg := Config{RunDir: dir, WorkDir: dir, Exec: fx, Routes: fakeResolver{}, MaxCalls: 2}
	script := `def main():
    return agent("p", model="m", label="a")
`
	// Run 1: attempt 1 dispatches and settles failed; the script sees None.
	if _, err := runScript(t, cfg, script, ""); err != nil {
		t.Fatalf("run 1: %v", err)
	}
	// Run 2: the resume retries the failed call (attempt 2), which fails
	// again: two dispatch lines for the one key.
	if _, err := runScript(t, cfg, script, ""); err != nil {
		t.Fatalf("run 2: %v", err)
	}
	if n := len(dispatchesOf(readJournal(t, dir))); n != 2 {
		t.Fatalf("got %d dispatch lines, want 2 (one per failed attempt of the same key)", n)
	}
	// Run 3: the next retry would write dispatch line 3, over the cap.
	_, err := runScript(t, cfg, script, "")
	if err == nil || !strings.Contains(err.Error(), "call cap of 2") {
		t.Fatalf("run 3: got error %v, want call-cap error", err)
	}
	if n := len(dispatchesOf(readJournal(t, dir))); n != 2 {
		t.Fatalf("run 3 wrote a dispatch line: got %d, want 2", n)
	}
	if len(fx.calls) != 2 {
		t.Fatalf("run 3 reached the executor: got %d calls, want 2", len(fx.calls))
	}
	for i, c := range fx.calls {
		if c.Reattached {
			t.Errorf("call %d marked re-attached; a retry after a failed settle is a fresh dispatch", i)
		}
	}
}

// TestReadStateTornTail: on a journal with a torn tail ReadState returns the
// complete prefix and leaves the file's bytes unchanged.
func TestReadStateTornTail(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	fx := &fakeExec{}
	cfg := Config{RunDir: dir, WorkDir: dir, Exec: fx, Routes: fakeResolver{}}
	script := `def main():
    return agent("p", model="m", label="a")
`
	if _, err := runScript(t, cfg, script, ""); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, "journal.jsonl")
	good, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	// Crash debris: a partial line with no trailing newline.
	if err := os.WriteFile(path, append(good, []byte(`{"type":"settle","key":"dead"`)...), 0o644); err != nil {
		t.Fatal(err)
	}
	before, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	states, err := ReadState(dir)
	if err != nil {
		t.Fatalf("ReadState on torn tail: %v", err)
	}
	if len(states) != 1 || states[0].Status != StatusOK {
		t.Fatalf("got states %+v, want the one complete ok call", states)
	}
	after, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if string(before) != string(after) {
		t.Fatal("ReadState changed the journal's bytes")
	}
}

// TestReadStateFields: settled, failed and open calls read back with their
// attempt, times, status and run ref, sorted by path.
func TestReadStateFields(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	fx := &fakeExec{goErrorFor: map[string]bool{"c": true}, failFor: map[string]bool{"b": true}}
	cfg := Config{RunDir: dir, WorkDir: dir, Exec: fx, Routes: fakeResolver{}}
	script := `def main():
    a = agent("p1", model="m", label="a")
    b = agent("p2", model="m", label="b")
    c = agent("p3", model="m", label="c")
    return [a, b, c]
`
	if _, err := runScript(t, cfg, script, ""); err == nil {
		t.Fatal("want executor error on c")
	}
	states, err := ReadState(dir)
	if err != nil {
		t.Fatal(err)
	}
	if len(states) != 3 {
		t.Fatalf("got %d states, want 3: %+v", len(states), states)
	}
	for i, want := range []struct {
		path   string
		status Status
		open   bool
	}{
		{"main/agent0", StatusOK, false},
		{"main/agent1", StatusFailed, false},
		{"main/agent2", "", true},
	} {
		cs := states[i]
		if cs.Path != want.path {
			t.Errorf("state %d path = %q, want %q (sorted by path)", i, cs.Path, want.path)
		}
		if cs.Status != want.status {
			t.Errorf("state %d status = %q, want %q", i, cs.Status, want.status)
		}
		if cs.Attempt != 1 {
			t.Errorf("state %d attempt = %d, want 1", i, cs.Attempt)
		}
		if cs.Dispatched.IsZero() {
			t.Errorf("state %d: Dispatched is zero", i)
		}
		if want.open {
			if !cs.Settled.IsZero() || cs.RunRef != "" {
				t.Errorf("open state %d: Settled %v RunRef %q, want zero and empty", i, cs.Settled, cs.RunRef)
			}
		} else {
			if cs.Settled.IsZero() {
				t.Errorf("settled state %d: Settled is zero", i)
			}
			if want.status == StatusOK && cs.RunRef == "" {
				t.Errorf("settled state %d: RunRef is empty", i)
			}
		}
	}
	// The dispatch times match the journal lines exactly.
	times := dispatchTimes(t, dir)
	for i, cs := range states {
		want, err := time.Parse(time.RFC3339Nano, times[i])
		if err != nil {
			t.Fatal(err)
		}
		if !cs.Dispatched.Equal(want) {
			t.Errorf("state %d Dispatched = %v, want journaled %v", i, cs.Dispatched, want)
		}
	}
}

// TestReadStateMissing: a missing journal reads empty and creates nothing.
func TestReadStateMissing(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	states, err := ReadState(dir)
	if err != nil {
		t.Fatal(err)
	}
	if len(states) != 0 {
		t.Fatalf("got %d states, want 0", len(states))
	}
	if _, err := os.Stat(filepath.Join(dir, "journal.jsonl")); !os.IsNotExist(err) {
		t.Fatal("ReadState created the journal file")
	}
}

// TestReadStateMalformedLine: a malformed complete line is an error, not a
// silently truncated state.
func TestReadStateMalformedLine(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	line := "{\"type\":\"dispatch\",\"key\":\"k\",\"path\":\"p\",\"attempt\":1,\"time\":\"not-a-time\"}\n"
	if err := os.WriteFile(filepath.Join(dir, "journal.jsonl"), []byte(line), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := ReadState(dir); err == nil {
		t.Fatal("want error for bad dispatch time")
	}
}

// TestReadStateRejectsImpossibleJournal: a journal no drover binary writes
// fails at load, not at first use: a settle whose attempt does not match the
// key's latest dispatch, a dispatch attempt that drops below the key's
// latest, and a settle status the engine never writes. A settle without its
// dispatch is pinned through Run (TestRunRejectsSettleWithoutDispatch); as a
// row here it passed for the wrong reason, its attempt tripping the attempt
// check.
func TestReadStateRejectsImpossibleJournal(t *testing.T) {
	t.Parallel()

	disp := func(attempt int) string {
		return fmt.Sprintf("{\"type\":\"dispatch\",\"time\":\"2026-12-27T12:00:00Z\",\"key\":\"k\",\"path\":\"p\",\"attempt\":%d}\n", attempt)
	}
	sett := func(attempt int, status string) string {
		return fmt.Sprintf("{\"type\":\"settle\",\"time\":\"2026-12-27T12:01:00Z\",\"key\":\"k\",\"path\":\"p\",\"attempt\":%d,\"status\":%q}\n", attempt, status)
	}
	rows := []struct {
		name  string
		lines string
	}{
		{"settle attempt above latest dispatch", disp(1) + sett(2, "ok")},
		{"settle attempt below latest dispatch", disp(2) + sett(1, "ok")},
		{"dispatch attempt regression", disp(2) + disp(1)},
		{"unknown settle status", disp(1) + sett(1, "bogus")},
	}
	for _, row := range rows {
		t.Run(row.name, func(t *testing.T) {
			t.Parallel()

			dir := t.TempDir()
			if err := os.WriteFile(filepath.Join(dir, "journal.jsonl"), []byte(row.lines), 0o644); err != nil {
				t.Fatal(err)
			}
			if _, err := ReadState(dir); err == nil {
				t.Fatal("want error, got nil")
			}
		})
	}
}

// TestRunRejectsSettleWithoutDispatch: a settle with no dispatch fails the
// run at load with a clear error. The attempt is 0 on purpose: the
// attempt-match check alone would not catch it (0 equals the zero dispatch's
// attempt), so this row pins the existence check itself.
func TestRunRejectsSettleWithoutDispatch(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	line := "{\"type\":\"settle\",\"time\":\"2026-12-27T12:01:00Z\",\"key\":\"k\",\"path\":\"p\",\"attempt\":0,\"status\":\"ok\"}\n"
	if err := os.WriteFile(filepath.Join(dir, "journal.jsonl"), []byte(line), 0o644); err != nil {
		t.Fatal(err)
	}
	cfg := Config{RunDir: dir, WorkDir: dir, Exec: &fakeExec{}, Routes: fakeResolver{}}
	_, err := runScript(t, cfg, "def main():\n    return agent(\"p\", model=\"m\")\n", "")
	if err == nil || !strings.Contains(err.Error(), "no dispatch") {
		t.Fatalf("got %v, want a settle-without-dispatch load error", err)
	}
}

// TestMaxCallsNegative: a negative cap is a config error before any dispatch.
func TestMaxCallsNegative(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	cfg := Config{RunDir: dir, WorkDir: dir, Exec: &fakeExec{}, Routes: fakeResolver{}, MaxCalls: -1}
	_, err := Run(context.Background(), cfg, []byte(`def main():
    return 1
`), "test.star", nil)
	if err == nil || !strings.Contains(err.Error(), "max calls") {
		t.Fatalf("got %v, want max-calls config error", err)
	}
}
