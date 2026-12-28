package engine

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// E5/C14: kill -9 mid-run and resume. The run happens in a child process (the
// test binary re-executed with explicit arguments after "--"); the parent
// watches the journal and the child's stdout, kills at a precise point, then
// resumes in-process and counts executor calls.
//
// case1: sequential calls; the child pauses at a log line before the third
// dispatch, so the kill leaves zero orphans and the resume dispatches the
// third call fresh (exactly 1 executor call).
// case2: parallel calls; the kill lands while the third call is inside
// Exec.Run (dispatch line durable, settle missing), leaving exactly one
// orphan; the resume re-attaches with the same attempt and writes no second
// dispatch line.
func TestE5KillResume(t *testing.T) {
	t.Parallel()

	if mode, runDir, ok := e5ChildArgs(); ok {
		runE5Child(mode, runDir)
		return
	}
	t.Run("kill before the third dispatch", func(t *testing.T) { e5Case(t, "case1") })
	t.Run("kill after dispatch before settle", func(t *testing.T) { e5Case(t, "case2") })
}

// e5ChildArgs reads the explicit re-exec arguments after "--".
func e5ChildArgs() (mode, runDir string, ok bool) {
	for i, a := range os.Args {
		if a == "--" && i+4 <= len(os.Args) && os.Args[i+1] == "child" {
			return os.Args[i+2], os.Args[i+3], true
		}
	}
	return "", "", false
}

func e5Script(mode string) string {
	if mode == "case1" {
		return `def main():
    a = agent("one", model="m", label="a")
    b = agent("two", model="m", label="b")
    log("before-c")
    c = agent("three", model="m", label="c")
    return [a, b, c]
`
	}
	return `def make(label, prompt):
    return lambda: agent(prompt, model="m", label=label)

def main():
    return parallel([make("a", "one"), make("b", "two"), make("c", "three")])
`
}

// e5Progress pauses the child at a script log line: it signals the parent on
// stdout and then blocks, so the kill lands deterministically before the next
// dispatch.
type e5Progress struct{ pauseOn string }

func (w e5Progress) Write(p []byte) (int, error) {
	if strings.Contains(string(p), w.pauseOn) {
		fmt.Println("PAUSED")
		time.Sleep(30 * time.Second)
	}
	return len(p), nil
}

func runE5Child(mode, runDir string) {
	fake := &fakeExec{delayFor: map[string]time.Duration{
		"a": 50 * time.Millisecond,
		"b": 50 * time.Millisecond,
		"c": 30 * time.Second, // stays in flight until the parent kills us
	}}
	cfg := Config{RunDir: runDir, WorkDir: runDir, Cap: 4, Exec: fake, Routes: fakeResolver{}}
	if mode == "case1" {
		cfg.Progress = e5Progress{pauseOn: "before-c"}
	} else {
		fake.onRun = func(call Call) {
			if call.Options.Label == "c" {
				fmt.Println("IN-RUN-C") // parent: call c is inside Exec.Run
			}
		}
	}
	_, err := Run(context.Background(), cfg, []byte(e5Script(mode)), "e5.star", nil)
	if err != nil {
		fmt.Fprintln(os.Stderr, "child run error:", err)
		os.Exit(1)
	}
	os.Exit(0)
}

// pollJournal tolerantly parses the journal while the child may be writing.
func pollJournal(runDir string) (settles int, orphans map[string]int) {
	data, err := os.ReadFile(filepath.Join(runDir, "journal.jsonl"))
	if err != nil {
		return 0, nil
	}
	type ks struct {
		disp    bool
		attempt int
		settled bool
	}
	state := map[string]*ks{}
	for _, ln := range strings.Split(string(data), "\n") {
		if strings.TrimSpace(ln) == "" {
			continue
		}
		var l journalLine
		if err := json.Unmarshal([]byte(ln), &l); err != nil {
			continue // partial line mid-write
		}
		k := state[l.Key]
		if k == nil {
			k = &ks{}
			state[l.Key] = k
		}
		switch l.Type {
		case "dispatch":
			k.disp, k.attempt, k.settled = true, l.Attempt, false
		case "settle":
			settles++
			k.settled = true
		}
	}
	orphans = map[string]int{}
	for key, k := range state {
		if k.disp && !k.settled {
			orphans[key] = k.attempt
		}
	}
	return settles, orphans
}

func e5Case(t *testing.T, mode string) {
	runDir := t.TempDir()
	cmd := exec.Command(os.Args[0], "-test.run", "^TestE5KillResume$", "--", "child", mode, runDir)
	cmd.Env = os.Environ()
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	var signaled atomic.Bool
	scanDone := make(chan struct{})
	go func() {
		defer close(scanDone)
		sc := bufio.NewScanner(stdout)
		for sc.Scan() {
			line := sc.Text()
			if line == "IN-RUN-C" || line == "PAUSED" {
				signaled.Store(true)
			}
		}
	}()
	// Kill, drain and reap on every path, including timeout and fatal exits.
	var once sync.Once
	cleanup := func() {
		once.Do(func() {
			_ = cmd.Process.Kill()
			<-scanDone
			_ = cmd.Wait()
		})
	}
	defer cleanup()

	deadline := time.Now().Add(60 * time.Second)
	killed := false
	for time.Now().Before(deadline) {
		settles, _ := pollJournal(runDir)
		if settles >= 2 && signaled.Load() {
			_ = cmd.Process.Kill() // kill -9
			killed = true
			break
		}
		time.Sleep(5 * time.Millisecond)
	}
	if !killed {
		t.Fatal("timed out waiting for the kill point; journal:\n" + dumpJournal(runDir))
	}
	<-scanDone
	waitErr := cmd.Wait()
	once.Do(func() {}) // mark cleanup done; the child is reaped
	if waitErr == nil || !strings.Contains(waitErr.Error(), "killed") {
		t.Errorf("want the child killed by signal, got wait error %v", waitErr)
	}

	// Capture the post-kill journal state before resuming settles anything.
	_, orphans := pollJournal(runDir)
	countOrphanDispatches := func() int {
		n := 0
		for key, attempt := range orphans {
			for _, l := range dispatchesOf(readJournal(t, runDir)) {
				if l.Key == key && l.Attempt == attempt {
					n++
				}
			}
		}
		return n
	}
	orphanLinesBefore := countOrphanDispatches()

	// Resume in-process against the same RunDir.
	fake := &fakeExec{delay: time.Millisecond}
	cfg := Config{RunDir: runDir, WorkDir: runDir, Cap: 4, Exec: fake, Routes: fakeResolver{}}
	result, err := Run(context.Background(), cfg, []byte(e5Script(mode)), "e5.star", nil)
	if err != nil {
		t.Fatalf("resume run: %v\njournal:\n%s", err, dumpJournal(runDir))
	}
	assertJSONEqual(t, "resumed result", result, `["report of a", "report of b", "report of c"]`)

	switch mode {
	case "case1":
		if len(orphans) != 0 {
			t.Errorf("case1: want zero orphans after the kill, got %v", orphans)
		}
		if n := fake.numCalls(); n != 1 {
			t.Fatalf("resume: want exactly 1 executor call, got %d\njournal:\n%s", n, dumpJournal(runDir))
		}
		if got := fake.calls[0].Attempt; got != 1 {
			t.Errorf("resume: want attempt 1, got %d", got)
		}
	case "case2":
		if len(orphans) != 1 {
			t.Fatalf("case2: want exactly 1 orphan dispatch after the kill, got %v\njournal:\n%s", orphans, dumpJournal(runDir))
		}
		var orphanKey string
		var orphanAttempt int
		for k, a := range orphans {
			orphanKey, orphanAttempt = k, a
		}
		// C5: exactly one dispatch line for that (key, attempt) in the file,
		// before and after the resume re-attaches.
		if orphanLinesBefore != 1 {
			t.Errorf("case2: want exactly 1 dispatch line for the orphan before resume, got %d", orphanLinesBefore)
		}
		if n := fake.numCalls(); n != 1 {
			t.Fatalf("resume: want exactly 1 executor call, got %d\njournal:\n%s", n, dumpJournal(runDir))
		}
		call := fake.calls[0]
		if call.Key != orphanKey {
			t.Errorf("resume: re-ran key %s, want the orphaned %s", call.Key, orphanKey)
		}
		if call.Attempt != orphanAttempt {
			t.Errorf("resume: attempt %d, want the orphan dispatch's attempt %d", call.Attempt, orphanAttempt)
		}
		if n := countOrphanDispatches(); n != 1 {
			t.Errorf("case2: resume wrote a second dispatch line for the orphan (now %d)", n)
		}
	}
}

func dumpJournal(runDir string) string {
	data, err := os.ReadFile(filepath.Join(runDir, "journal.jsonl"))
	if err != nil {
		return "<unreadable: " + err.Error() + ">"
	}
	return string(data)
}
