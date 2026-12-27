package engine

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// fakeExec is the test Executor. It answers deterministically from the call's
// label and schema, tracks in-flight calls across Run and Correct, and can
// fail, stay unresolved, return schema-invalid or unreadable reports, return
// Go errors or raw statuses, and answer corrections, per label.
type fakeExec struct {
	mu       sync.Mutex
	delay    time.Duration
	delayFor map[string]time.Duration

	reportText     map[string]string // label -> exact report text for ok outcomes
	invalidFor     map[string]bool
	failFor        map[string]bool
	unresolvedFor  map[string]bool
	unresolvedText map[string]string
	goErrorFor     map[string]bool
	rawStatusFor   map[string]Status
	rawErrorFor    map[string]string
	correctText    map[string]string
	correctGoError map[string]bool
	correctStatus  map[string]Status // label -> Correct returns this status with empty text and run ref
	correctDelay   time.Duration
	honorCtx       bool
	onRun          func(call Call)
	onCorrect      func(call Call)
	order          []string // completion order a test pins; each label waits for its predecessor
	orderDone      map[string]chan struct{}
	orderTimeouts  []string // labels whose ordered wait expired

	calls        []Call
	correctCalls []Call
	completed    []string
	problems     []string
	inflight     int32
	maxInflight  int32
}

func (f *fakeExec) trackStart() {
	n := atomic.AddInt32(&f.inflight, 1)
	for {
		m := atomic.LoadInt32(&f.maxInflight)
		if n <= m || atomic.CompareAndSwapInt32(&f.maxInflight, m, n) {
			break
		}
	}
}

func (f *fakeExec) trackEnd() { atomic.AddInt32(&f.inflight, -1) }

// completionOrder returns the labels in the order their Run calls returned.
func (f *fakeExec) completionOrder() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]string(nil), f.completed...)
}

func (f *fakeExec) Run(ctx context.Context, call Call) (Outcome, error) {
	f.mu.Lock()
	f.calls = append(f.calls, call)
	onRun := f.onRun
	f.mu.Unlock()
	f.trackStart()
	defer f.trackEnd()
	if onRun != nil {
		onRun(call)
	}
	label := call.Options.Label
	defer func() {
		// A test that sets order makes each label wait (bounded) for its
		// predecessor's completion signal before entering the log, so the
		// order does not depend on dispatch timing; an expired wait is
		// recorded for the test to fail on.
		var wait <-chan struct{}
		f.mu.Lock()
		if f.orderDone == nil && len(f.order) > 0 {
			f.orderDone = map[string]chan struct{}{}
			for _, l := range f.order {
				f.orderDone[l] = make(chan struct{})
			}
		}
		for i, l := range f.order {
			if l == label && i > 0 {
				wait = f.orderDone[f.order[i-1]]
			}
		}
		f.mu.Unlock()
		if wait != nil {
			select {
			case <-wait:
			case <-time.After(5 * time.Second):
				f.mu.Lock()
				f.orderTimeouts = append(f.orderTimeouts, label)
				f.mu.Unlock()
			}
		}
		f.mu.Lock()
		f.completed = append(f.completed, label)
		if ch, ok := f.orderDone[label]; ok {
			close(ch)
		}
		f.mu.Unlock()
	}()
	d := f.delay
	if x, ok := f.delayFor[label]; ok {
		d = x
	}
	if f.honorCtx {
		if err := ctx.Err(); err != nil {
			return Outcome{}, err
		}
		select {
		case <-time.After(d):
		case <-ctx.Done():
			return Outcome{}, ctx.Err()
		}
	} else {
		time.Sleep(d)
	}
	if f.goErrorFor[label] {
		return Outcome{}, fmt.Errorf("fake Go error of %s", label)
	}
	if st, ok := f.rawStatusFor[label]; ok {
		return Outcome{Status: st, Text: f.reportFor(call), RunRef: "run-" + label, Error: f.rawErrorFor[label]}, nil
	}
	if f.failFor[label] {
		return Outcome{Status: StatusFailed, Error: "fake failure of " + label}, nil
	}
	if f.unresolvedFor[label] {
		return Outcome{Status: StatusUnresolved, Text: f.unresolvedText[label], RunRef: "run-" + label}, nil
	}
	return Outcome{Status: StatusOK, Text: f.reportFor(call), RunRef: "run-" + label}, nil
}

func (f *fakeExec) Correct(ctx context.Context, call Call, prev Outcome, problem string) (Outcome, error) {
	f.mu.Lock()
	f.correctCalls = append(f.correctCalls, call)
	f.problems = append(f.problems, problem)
	text := f.correctText[call.Options.Label]
	goErr := f.correctGoError[call.Options.Label]
	status, hasStatus := f.correctStatus[call.Options.Label]
	delay := f.correctDelay
	onCorrect := f.onCorrect
	f.mu.Unlock()
	f.trackStart() // a correction holds its cap slot: count it as in-flight
	defer f.trackEnd()
	if onCorrect != nil {
		onCorrect(call)
	}
	if delay > 0 {
		if f.honorCtx {
			select {
			case <-time.After(delay):
			case <-ctx.Done():
				return Outcome{}, ctx.Err()
			}
		} else {
			time.Sleep(delay)
		}
	}
	if f.honorCtx {
		if err := ctx.Err(); err != nil {
			return Outcome{}, err
		}
	}
	if goErr {
		return Outcome{}, fmt.Errorf("fake correction Go error of %s", call.Options.Label)
	}
	if hasStatus {
		return Outcome{Status: status}, nil // empty text and run ref
	}
	if text == "" {
		text = prev.Text
	}
	return Outcome{Status: StatusOK, Text: text, RunRef: prev.RunRef}, nil
}

// reportFor builds the fake's report text: the exact override when set, else a
// fenced json block holding the canned value for the call's schema, else plain
// text when no schema is set.
func (f *fakeExec) reportFor(call Call) string {
	label := call.Options.Label
	if text, ok := f.reportText[label]; ok {
		return text
	}
	if call.Options.Schema == nil {
		return "report of " + label
	}
	if f.invalidFor[label] {
		return "report of " + label + "\n```json\n{\"verdict\": \"lgtm\", \"p0\": \"zero\"}\n```\n"
	}
	var schema any
	if err := json.Unmarshal(call.Options.Schema, &schema); err != nil {
		return "bad schema"
	}
	b, _ := json.Marshal(canned(schema, label))
	return fmt.Sprintf("Report of %s.\n\n```json\n%s\n```\n", label, b)
}

func (f *fakeExec) numCalls() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.calls)
}

func (f *fakeExec) labels() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []string
	for _, c := range f.calls {
		out = append(out, c.Options.Label)
	}
	return out
}

// canned builds a deterministic value matching a simple JSON schema, the same
// recipe the drover spike's fake used, so the council panel result matches
// the spike's recorded output.
func canned(schema any, label string) any {
	s, _ := schema.(map[string]any)
	if s == nil {
		return "ok " + label
	}
	if e, ok := s["enum"].([]any); ok && len(e) > 0 {
		return e[0]
	}
	switch s["type"] {
	case "object":
		out := map[string]any{}
		props, _ := s["properties"].(map[string]any)
		for k, ps := range props {
			if p, _ := ps.(map[string]any); p != nil && p["type"] == "string" && p["enum"] == nil {
				out[k] = k + " of " + label
			} else {
				out[k] = canned(ps, label)
			}
		}
		return out
	case "array":
		return []any{canned(s["items"], label+"#1"), canned(s["items"], label+"#2")}
	case "integer":
		return 1
	case "number":
		return 1.5
	case "boolean":
		return true
	}
	return "canned " + label
}

// fakeResolver accepts every model and effort except the rejected ones. The
// profile is part of the route and therefore of the call key.
type fakeResolver struct {
	reject       map[string]bool
	rejectEffort map[string]bool
	profiles     map[string]string
}

func (r fakeResolver) Resolve(model, effort string) (Route, error) {
	if r.reject[model] {
		return Route{}, fmt.Errorf("unknown model %q", model)
	}
	if r.rejectEffort[effort] {
		return Route{}, fmt.Errorf("unknown effort %q", effort)
	}
	return Route{Executor: "fake", Model: model, Effort: effort, Profile: r.profiles[model]}, nil
}

func testConfig(t *testing.T, exec Executor, res Resolver) Config {
	t.Helper()
	dir := t.TempDir()
	return Config{RunDir: dir, WorkDir: dir, Exec: exec, Routes: res}
}

func runScript(t *testing.T, cfg Config, script, args string) (json.RawMessage, error) {
	t.Helper()
	var argsJSON json.RawMessage
	if args != "" {
		argsJSON = json.RawMessage(args)
	}
	return Run(context.Background(), cfg, []byte(script), "test.star", argsJSON)
}

// journalLine is the test view of one journal line, read by literal field
// names.
type journalLine struct {
	Type     string          `json:"type"`
	Time     string          `json:"time"`
	Key      string          `json:"key"`
	Path     string          `json:"path"`
	Attempt  int             `json:"attempt"`
	Label    string          `json:"label"`
	Kind     CallKind        `json:"kind"`
	Status   Status          `json:"status"`
	Value    json.RawMessage `json:"value"`
	Report   string          `json:"report"`
	Error    string          `json:"error"`
	Worktree string          `json:"worktree"`
	Verify   *VerifyReceipt  `json:"verify"`
}

func readJournal(t *testing.T, runDir string) []journalLine {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(runDir, "journal.jsonl"))
	if err != nil {
		t.Fatalf("reading journal: %v", err)
	}
	var lines []journalLine
	for _, ln := range strings.Split(string(data), "\n") {
		if strings.TrimSpace(ln) == "" {
			continue
		}
		var l journalLine
		if err := json.Unmarshal([]byte(ln), &l); err != nil {
			t.Fatalf("parsing journal line %q: %v", ln, err)
		}
		lines = append(lines, l)
	}
	return lines
}

func settlesOf(lines []journalLine) []journalLine {
	var out []journalLine
	for _, l := range lines {
		if l.Type == "settle" {
			out = append(out, l)
		}
	}
	return out
}

func dispatchesOf(lines []journalLine) []journalLine {
	var out []journalLine
	for _, l := range lines {
		if l.Type == "dispatch" {
			out = append(out, l)
		}
	}
	return out
}

// assertJSONEqual compares two JSON documents by value, independently of key
// order and whitespace.
func assertJSONEqual(t *testing.T, what string, got json.RawMessage, want string) {
	t.Helper()
	var g, w any
	if err := json.Unmarshal(got, &g); err != nil {
		t.Fatalf("%s: got invalid JSON %q: %v", what, got, err)
	}
	if err := json.Unmarshal([]byte(want), &w); err != nil {
		t.Fatalf("%s: bad want JSON: %v", what, err)
	}
	gb, _ := json.Marshal(g)
	wb, _ := json.Marshal(w)
	if string(gb) != string(wb) {
		t.Errorf("%s:\n got: %s\nwant: %s", what, gb, wb)
	}
}
