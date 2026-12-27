// Package engine runs drover workflow scripts (Starlark) against an Executor.
// Every agent call is journaled under Config.RunDir, so an interrupted run
// resumes by replaying settled calls and re-attaching to open attempts.
package engine

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"time"

	"go.starlark.net/starlark"
	"go.starlark.net/syntax"
)

// Route is a resolved model route: the executor that runs the call and the
// executor-side model, effort and profile it uses.
type Route struct{ Executor, Model, Effort, Profile string }

// Resolver maps a requested model and effort to a Route. Resolve must be
// deterministic within a run and safe for concurrent use: every script
// thread calls it and the call key hashes its output.
type Resolver interface {
	Resolve(model, effort string) (Route, error)
}

// Options are the agent() keyword options. Label, Phase and Artifact are not
// part of the call key.
type Options struct {
	Model, Effort          string
	Schema                 json.RawMessage
	Label, Phase, Artifact string
}

// CallKind distinguishes read-only review agent() calls from direct-mode
// implement() calls. The zero value ("") is a review call for v0 journal
// compatibility.
type CallKind string

const (
	CallKindReview CallKind = ""
	CallKindDirect CallKind = "direct"
)

// DirectSpec carries the frozen direct-mode contract for one implement() call.
type DirectSpec struct {
	Paths        []string `json:"paths"`
	Checks       []string `json:"checks"`
	IgnoreGlobs  []string `json:"ignore_globs,omitempty"`
	BaseSHA      string   `json:"base_sha"`
	AllowOverlap bool     `json:"-"`
}

// CheckResult is one herder verify check result; ExitCode is nil when a check
// was killed or timed out without an exit status.
type CheckResult struct {
	Cmd      string `json:"cmd"`
	ExitCode *int   `json:"exit_code"`
	Passed   bool   `json:"passed"`
}

// VerifyReceipt is the structured verification record saved on a direct settle.
type VerifyReceipt struct {
	Verdict      string        `json:"verdict"`
	ScopeOK      bool          `json:"scope_ok"`
	Checks       []CheckResult `json:"checks,omitempty"`
	ChangedFiles []string      `json:"changed_files,omitempty"`
}

type Call struct {
	Key, Path string
	Kind      CallKind
	Attempt   int
	// DispatchedAt is the attempt's journaled dispatch time; on a re-attached
	// attempt, the time already in the journal. Backends count per-call
	// deadlines from it.
	DispatchedAt time.Time
	// Reattached reports that the attempt was open in the journal when this
	// invocation reached it (no new dispatch line). A backend must not treat
	// a pre-receipt refusal on a re-attached attempt as proof the original
	// launch never happened.
	Reattached bool
	Prompt     string
	Options    Options
	Direct     *DirectSpec
	Route      Route
	// OnLaunched, set by the engine before Exec.Run and Exec.Correct, is
	// called by the executor once it learns the live backend run ID of
	// this attempt, so the engine records it in progress.jsonl while the
	// call is still in flight. An executor that never calls it leaves the
	// run ID to the settle line; nil means no notification.
	OnLaunched func(runRef string)
}

// Status is the settle status of a call.
type Status string

const (
	StatusOK           Status = "ok"
	StatusSchemaNull   Status = "schema_null"
	StatusFailed       Status = "failed"
	StatusVerifyFailed Status = "verify_failed"
	StatusUnresolved   Status = "unresolved"
)

// Outcome is what an Executor returns for one attempt. Backends return ok,
// verify_failed, failed or unresolved; the engine decides schema_null.
type Outcome struct {
	Status              Status
	Text, RunRef, Error string
	Worktree            string
	Verify              *VerifyReceipt
}

// Executor runs agent calls.
//
// Run and Correct must be idempotent per (Key, Attempt) — Correct whatever
// problem text it receives, because M2b persists the corrective delta once
// per attempt — and safe for concurrent use: after a crash the engine
// re-issues both for an open attempt.
//
// Correct returns the corrective turn's own reply; the engine appends it to
// the first turn's report and validates the correction's fenced json block.
//
// The engine settles a call only from an Outcome whose status is ok,
// verify_failed, failed or unresolved. A Go error from either method leaves
// the attempt open: no settle line is written and the next Run replays the
// same attempt. The same holds when the context is cancelled, even if the
// method returns a normal Outcome and a nil error. An unresolved outcome is
// the one exception to the open-attempt rule for local write failures: its
// settle is still written (with an empty report reference when the partial
// report could not be persisted) so the next Run reports it without
// re-dispatching.
type Executor interface {
	Run(ctx context.Context, call Call) (Outcome, error)
	Correct(ctx context.Context, call Call, prev Outcome, problem string) (Outcome, error)
}

// DirectExecutor is implemented by backends that support worktree-isolated
// direct implement() calls verified through herder verify.
type DirectExecutor interface {
	Executor
	RunDirect(ctx context.Context, call Call) (Outcome, error)
}

type Config struct {
	RunDir, WorkDir string
	Cap             int
	// MaxCalls caps the run at this many dispatch lines, counted across
	// resumes: the run stops before writing dispatch line MaxCalls+1. A
	// re-attached open attempt writes no line and does not count. 0 means no
	// cap.
	MaxCalls    int
	BaseSHA     string
	CleanTracks func(context.Context) error
	VerifyCap   int
	Exec        Executor
	Routes      Resolver
	Progress    io.Writer
}

// Run executes the workflow script and returns main()'s return value as JSON.
//
// An existing journal in Config.RunDir is replayed per call key, using the
// latest lines for that key:
//
//  1. latest settle ok or schema_null: return its value (None for
//     schema_null) without calling the Executor;
//  2. latest settle failed: dispatch attempt = last attempt + 1; within one
//     Run a failed call returns None and is not retried, and the next Run
//     (resume) retries it once;
//  3. a dispatch line without a settle (crash): call Exec.Run again with the
//     same attempt and write no second dispatch line; the executor's
//     idempotency prevents a second launch;
//  4. latest settle unresolved: do not dispatch; the workflow ends with an
//     error listing the unresolved paths.
//
// A Go error from Run or Correct, a cancelled context, an Outcome with any
// other status, or a local write failure (report file or journal) leaves the
// attempt open: no settle line is written, new dispatches stop, in-flight
// calls settle and are journaled, and Run returns the error. A cancellation
// observed after an executor method returns, whatever its error, also leaves
// the attempt open, even for an ok outcome; a settle already written is never
// reversed. One exception: an unresolved outcome still settles unresolved
// when its partial report cannot be persisted — the settle line carries an
// empty report reference, the run error names both the path and the write
// failure, and the next Run reports it unresolved without re-dispatching it.
func Run(ctx context.Context, cfg Config, script []byte, filename string, args json.RawMessage) (json.RawMessage, error) {
	capLimit, err := checkConfig(cfg)
	if err != nil {
		return nil, err
	}
	// Compile once, before anything is created in RunDir: parse and resolve
	// errors (unknown names) and the static checks all fail here.
	file, prog, err := starlark.SourceProgramOptions(&syntax.FileOptions{}, filename, script, isPredeclared)
	if err != nil {
		return nil, err
	}
	if err := staticChecks(cfg, file); err != nil {
		return nil, err
	}
	if err := os.MkdirAll(filepath.Join(cfg.RunDir, "reports"), 0o755); err != nil {
		return nil, fmt.Errorf("run dir: %w", err)
	}
	r, err := openRunner(ctx, cfg, capLimit)
	if err != nil {
		return nil, err
	}
	defer r.close()
	return newHost(r, args).run(prog)
}

// isPredeclared reports the script surface names to the resolver.
func isPredeclared(name string) bool {
	switch name {
	case "agent", "implement", "parallel", "pipeline", "phase", "log", "args":
		return true
	}
	return false
}

func checkConfig(cfg Config) (int, error) {
	capLimit := cfg.Cap
	if capLimit == 0 {
		capLimit = 4
	}
	if capLimit < 1 || capLimit > 16 {
		return 0, fmt.Errorf("cap %d out of range 1..16", cfg.Cap)
	}
	if cfg.MaxCalls < 0 {
		return 0, fmt.Errorf("max calls %d out of range (0 means no cap)", cfg.MaxCalls)
	}
	if cfg.RunDir == "" || cfg.WorkDir == "" {
		return 0, fmt.Errorf("RunDir and WorkDir are required")
	}
	if cfg.Exec == nil {
		return 0, fmt.Errorf("Exec is required")
	}
	if cfg.Routes == nil {
		return 0, fmt.Errorf("Routes is required")
	}
	return capLimit, nil
}
