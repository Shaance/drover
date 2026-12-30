// Package herdertest provides the stub herder that backend and CLI tests run
// instead of the real binary, plus helpers to build it and read its log.
//
// The stub models herder's JSON contract: it logs every invocation (argv and
// brief bytes) to $HERDER_STATE_DIR/log.jsonl, keeps receipts per request ID
// like herder (a replay with byte-identical brief answers "replayed" with the
// recorded run ID, different bytes answer herder's conflict error), advances a
// run's current report when a resume finishes, and answers wait, status,
// report and stop from per-run state files the test can rewrite. A scenario
// file ($DROVER_STUB_SCENARIO) scripts envelopes, exit codes, FIFO blocks and
// state changes per invocation.
package herdertest

import (
	"encoding/base64"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"time"
)

// Scenario is the stub's script file: rules matched in order against each
// invocation, first match wins.
type Scenario struct {
	Rules []Rule `json:"rules"`
}

// Rule scripts one invocation match. Match keys: "run", "executor"; all
// present keys must match. Limit caps how many times the rule fires (0:
// unlimited); firings persist across stub processes in the state dir. Actions
// run in order: RequireFileGlob, RequireContains, SpawnGrandchild, the
// receipt claim (dispatch rules with a Fifo claim before blocking and publish
// after), Fifo, CreateRun, ReceiptRunID, SetState, SetReport, WorktreeEdits
// (applied when a direct dispatch publishes its worktree). Envelope (with
// {{run_id}} substituted) and Exit script the answer; Crash exits with that
// code and no output; with neither, the default herder-like behavior answers,
// including direct dispatch worktrees and verify with its scope row.
type Rule struct {
	Cmd             string            `json:"cmd"`
	Match           map[string]string `json:"match,omitempty"`
	Limit           int               `json:"limit,omitempty"`
	RequireFileGlob string            `json:"require_file_glob,omitempty"`
	RequireContains *FileContains     `json:"require_contains,omitempty"`
	Fifo            string            `json:"fifo,omitempty"`
	CreateRun       bool              `json:"create_run,omitempty"`
	SetState        string            `json:"set_state,omitempty"`
	SetReport       string            `json:"set_report,omitempty"`
	ReceiptRunID    string            `json:"receipt_run_id,omitempty"`
	Envelope        json.RawMessage   `json:"envelope,omitempty"`
	Exit            *int              `json:"exit,omitempty"`
	Crash           int               `json:"crash,omitempty"`
	// WorktreeEdits writes files into a direct dispatch's managed worktree
	// after the run publishes (dispatch rules only).
	WorktreeEdits []FileEdit `json:"worktree_edits,omitempty"`
	// SpawnGrandchild starts a background command inside the stub's process
	// group before any FIFO block, writing its PID to GrandchildPIDFile; the
	// verify PGID-kill tests use it to prove -pgid kills grandchildren.
	SpawnGrandchild   string `json:"spawn_grandchild,omitempty"`
	GrandchildPIDFile string `json:"grandchild_pid_file,omitempty"`
	// AttemptUsage (Herder PR B) and Verification / ChangedFiles (Herder PR
	// A) rewrite the resolved run's record when the rule fires, so later
	// replies carry data.run.attempt_usage and the verify reply carries
	// top-level data.verification / data.changed_files. Unset fields leave
	// the record untouched (the Herder 0.14.0 reply shape).
	AttemptUsage []AttemptUsage    `json:"attempt_usage,omitempty"`
	Verification *stubVerification `json:"verification,omitempty"`
	ChangedFiles *[]string         `json:"changed_files,omitempty"`
}

// FileEdit is one file a dispatch rule writes into the managed worktree.
type FileEdit struct {
	Path    string `json:"path"`
	Content string `json:"content"`
}

// FileContains asserts a file holds a substring before the rule answers.
type FileContains struct {
	Path   string `json:"path"`
	Substr string `json:"substr"`
}

// TB is the testing surface the helpers need.
type TB interface {
	Helper()
	Fatalf(format string, args ...any)
}

// LogEntry is one logged stub invocation.
type LogEntry struct {
	Argv     []string `json:"argv"`
	BriefB64 string   `json:"brief_b64"`
	PID      int      `json:"pid"`
}

// Brief returns the logged brief bytes.
func (e LogEntry) Brief() []byte {
	b, _ := base64.StdEncoding.DecodeString(e.BriefB64)
	return b
}

// Command returns the herder subcommand of the invocation: the logged argv
// contract starts --json <op>.
func (e LogEntry) Command() string {
	if len(e.Argv) > 1 && e.Argv[0] == "--json" {
		return e.Argv[1]
	}
	return ""
}

// Flag returns the value of a --flag in the logged argv, "" when absent.
func (e LogEntry) Flag(name string) string {
	for i, a := range e.Argv {
		if a == "--"+name && i+1 < len(e.Argv) {
			return e.Argv[i+1]
		}
	}
	return ""
}

// ReadLog reads the stub's invocation log; a missing log reads empty.
func ReadLog(tb TB, stateDir string) []LogEntry {
	tb.Helper()
	data, err := os.ReadFile(filepath.Join(stateDir, "log.jsonl"))
	if err != nil {
		if os.IsNotExist(err) {
			return nil
		}
		tb.Fatalf("reading stub log: %v", err)
	}
	var out []LogEntry
	for _, ln := range strings.Split(string(data), "\n") {
		if strings.TrimSpace(ln) == "" {
			continue
		}
		var e LogEntry
		if err := json.Unmarshal([]byte(ln), &e); err != nil {
			tb.Fatalf("parsing stub log line %q: %v", ln, err)
		}
		out = append(out, e)
	}
	return out
}

// RunIDs lists the run IDs the stub created in stateDir, sorted.
func RunIDs(tb TB, stateDir string) []string {
	tb.Helper()
	ents, err := os.ReadDir(filepath.Join(stateDir, "runs"))
	if err != nil {
		if os.IsNotExist(err) {
			return nil
		}
		tb.Fatalf("listing stub runs: %v", err)
	}
	var out []string
	for _, e := range ents {
		if e.IsDir() {
			out = append(out, e.Name())
		}
	}
	return out
}

// SetRunState rewrites a stub run's state file, simulating the worker moving.
func SetRunState(tb TB, stateDir, runID, state string) {
	tb.Helper()
	if err := os.WriteFile(filepath.Join(stateDir, "runs", runID, "state"), []byte(state), 0o644); err != nil {
		tb.Fatalf("setting stub run state: %v", err)
	}
}

// SetRunReport rewrites a stub run's current report.
func SetRunReport(tb TB, stateDir, runID, report string) {
	tb.Helper()
	if err := os.WriteFile(filepath.Join(stateDir, "runs", runID, "report.md"), []byte(report), 0o644); err != nil {
		tb.Fatalf("setting stub run report: %v", err)
	}
}

// AttemptUsage is one data.run.attempt_usage entry (Herder PR B), shaped
// like engine.Usage plus the turn number.
type AttemptUsage struct {
	Attempt          int      `json:"attempt"`
	EffectiveModel   string   `json:"effective_model,omitempty"`
	InputTokens      *int64   `json:"input_tokens,omitempty"`
	OutputTokens     *int64   `json:"output_tokens,omitempty"`
	CacheReadTokens  *int64   `json:"cache_read_tokens,omitempty"`
	CacheWriteTokens *int64   `json:"cache_write_tokens,omitempty"`
	CostUSD          *float64 `json:"cost_usd,omitempty"`
	Source           string   `json:"source,omitempty"`
	UnknownReason    string   `json:"unknown_reason,omitempty"`
}

// Verification and Check alias the stub's stored verification row shapes so
// tests can script Herder PR A's top-level data.verification.
type Verification = stubVerification
type Check = stubCheck

// WriteScenario writes the scenario file to dir and returns its path; the
// caller points DROVER_STUB_SCENARIO at it for the stub children it starts.
func WriteScenario(tb TB, dir string, sc Scenario) string {
	tb.Helper()
	data, err := json.Marshal(sc)
	if err != nil {
		tb.Fatalf("marshaling scenario: %v", err)
	}
	path := filepath.Join(dir, "scenario.json")
	if err := os.WriteFile(path, data, 0o644); err != nil {
		tb.Fatalf("writing scenario: %v", err)
	}
	return path
}

var (
	stubOnce sync.Once
	stubPath string
	stubErr  error
)

// buildEnv is the environment captured at package init, before any test can
// call t.Setenv("HOME", t.TempDir()) in a shuffled order. A build inheriting
// that HOME with GOPATH unset downloads the whole read-only module cache into
// the temp dir, then fails t.TempDir() cleanup with "permission denied".
var buildEnv = os.Environ()

// BuildStub builds the stub herder binary once per test process and returns
// its path. The stub's main package lives under testdata so the go tool's
// ./... patterns neither install nor vet it; every build here still compiles
// it, so type errors surface at test time.
func BuildStub(tb TB) string {
	tb.Helper()
	stubOnce.Do(func() {
		dir, err := os.MkdirTemp("", "drover-herder-stub-")
		if err != nil {
			stubErr = err
			return
		}
		stubPath = filepath.Join(dir, "herder")
		cmd := exec.Command("go", "build", "-o", stubPath, "github.com/Shaance/drover/testdata/herder/stub")
		cmd.Env = buildEnv
		if out, err := cmd.CombinedOutput(); err != nil {
			stubErr = fmt.Errorf("building stub herder: %v\n%s", err, out)
		}
	})
	if stubErr != nil {
		tb.Fatalf("%v", stubErr)
	}
	return stubPath
}

// RemoveBuildDirs removes the process-scoped stub build directory and the
// template repositories; call it from TestMain after m.Run() so the suite's
// directories do not leak.
func RemoveBuildDirs() {
	if stubPath != "" {
		os.RemoveAll(filepath.Dir(stubPath))
	}
	templateMu.Lock()
	defer templateMu.Unlock()
	for key, dir := range templateRepos {
		os.RemoveAll(dir)
		delete(templateRepos, key)
	}
}

// Mkfifo creates a FIFO gate for a stub rule to block on.
func Mkfifo(tb TB, dir, name string) string {
	tb.Helper()
	path := filepath.Join(dir, name)
	if err := syscall.Mkfifo(path, 0o622); err != nil {
		tb.Fatalf("mkfifo %s: %v", path, err)
	}
	return path
}

// ReleaseFifo unblocks a stub blocked on the FIFO at path, bounded: it fails
// the test when no reader appears within 5 seconds.
func ReleaseFifo(tb TB, path string) {
	tb.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for {
		w, err := os.OpenFile(path, os.O_WRONLY|syscall.O_NONBLOCK, 0)
		if err == nil {
			if _, err := w.Write([]byte("x")); err != nil {
				tb.Fatalf("writing FIFO %s: %v", path, err)
			}
			w.Close()
			return
		}
		if time.Now().After(deadline) {
			tb.Fatalf("no FIFO reader at %s", path)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// ReceiptCount returns how many request-ID receipts the stub store holds.
func ReceiptCount(tb TB, stateDir string) int {
	tb.Helper()
	ents, err := os.ReadDir(filepath.Join(stateDir, "requests"))
	if err != nil {
		if os.IsNotExist(err) {
			return 0
		}
		tb.Fatalf("listing stub receipts: %v", err)
	}
	return len(ents)
}
