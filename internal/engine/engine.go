// Package engine runs drover workflow scripts (Starlark) against an Executor.
// Every agent call is journaled under Config.RunDir, so an interrupted run
// resumes by replaying settled calls and re-attaching to open attempts.
package engine

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"math"
	"os"
	"path/filepath"
	"slices"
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

// FallbackResolver is the optional upgrade of Resolver for routing tables
// that configure opt-in fallback chains. The engine type-asserts Config.Routes
// to this interface when a call passes allow_fallback=True; a Resolver without
// it simply has no fallbacks to spill to.
type FallbackResolver interface {
	Resolver
	// Fallbacks returns the alias's configured fallback chain (a copy), or
	// nil when the alias defines none.
	Fallbacks(alias string) []string
}

// SlotLimiter is the optional cross-run per-model concurrency pool the engine
// arbitrates against when Config.Limiter is set. alias is the script's
// requested model name and route its resolved executor/model: a limit may be
// keyed by either, so both travel together. TryAcquire must be non-blocking:
// it returns a release func and ok true only when a slot is held. wait and
// reason describe why the attempt cannot launch yet; the engine releases the
// run-level cap slot before sleeping, so a saturated model never starves a
// healthy one in a mixed swarm.
type SlotLimiter interface {
	TryAcquire(alias string, route Route) (release func(), wait time.Duration, reason string, ok bool, err error)
}

// Options are the agent() keyword options. Label, Phase and Artifact are not
// part of the call key. AllowFallback is a scheduling opt-in, not part of the
// call key either: the key hashes the primary resolved route only (K2).
// BaseSHA is the opt-in base= commit (must be a compose_tree() result from
// this run) the review's temporary detached worktree is cut from; empty
// means the ordinary checkout-based review.
type Options struct {
	Model, Effort          string
	Schema                 json.RawMessage
	Label, Phase, Artifact string
	AllowFallback          bool
	BaseSHA                string
	// Deadline is the call's own per-call deadline from the script's
	// deadline= option; zero means the run default (Config.CallDeadline)
	// applies. It is never part of a call key, so resuming a run with a
	// larger deadline reuses the calls already settled.
	Deadline time.Duration
}

// CallKind distinguishes read-only review agent() calls from direct-mode
// implement() calls on the journal's dispatch line and the read-only
// CallState. The zero value ("") is a review call for v0 journal
// compatibility; the executor-facing Call and DirectCall types carry the
// distinction structurally instead.
type CallKind string

const (
	CallKindReview CallKind = ""
	CallKindDirect CallKind = "direct"
)

// DirectSpec carries the frozen direct-mode contract for one implement()
// call. Its fields are unexported: construct one through NewDirectSpec,
// which validates and normalizes everything once, before any journal write.
type DirectSpec struct {
	paths        []string
	checks       []string
	ignoreGlobs  []string
	baseSHA      string
	allowOverlap bool
}

// Paths is the call's normalized relative path list. It returns a copy:
// the spec is frozen after validation, so an executor mutating the returned
// slice can neither race the pathScope reservation nor corrupt the spec.
func (d DirectSpec) Paths() []string { return slices.Clone(d.paths) }

// Checks is the call's verify command list, a copy (see Paths).
func (d DirectSpec) Checks() []string { return slices.Clone(d.checks) }

// IgnoreGlobs is the call's untracked-file ignore list for verify, a copy
// (see Paths).
func (d DirectSpec) IgnoreGlobs() []string { return slices.Clone(d.ignoreGlobs) }

// BaseSHA is the pinned commit the managed worktree bases on.
func (d DirectSpec) BaseSHA() string { return d.baseSHA }

// AllowOverlap reports whether the call may race siblings on the same paths.
func (d DirectSpec) AllowOverlap() bool { return d.allowOverlap }

// NewDirectSpec validates and normalizes one implement() call's direct
// contract: a pinned 40-char lowercase hex base SHA, a non-empty path list
// validated by checkRelPath and normalized by normRelPath, non-empty checks
// and non-empty ignore globs. implement() calls it before any journal write,
// so an invalid spec never reaches a dispatch line or the herder backend.
func NewDirectSpec(baseSHA string, paths, checks, ignoreGlobs []string, allowOverlap bool) (DirectSpec, error) {
	if !isPinnedSHA(baseSHA) {
		return DirectSpec{}, fmt.Errorf("base SHA %q is not a pinned 40-char lowercase hex commit", baseSHA)
	}
	if len(paths) == 0 {
		return DirectSpec{}, fmt.Errorf("paths must be a non-empty list")
	}
	norm := make([]string, len(paths))
	for i, p := range paths {
		if err := checkRelPath(p); err != nil {
			return DirectSpec{}, err
		}
		norm[i] = normRelPath(p)
	}
	if len(checks) == 0 {
		return DirectSpec{}, fmt.Errorf("checks must be a non-empty list")
	}
	for i, c := range checks {
		if c == "" {
			return DirectSpec{}, fmt.Errorf("checks[%d] must be non-empty", i)
		}
	}
	for i, g := range ignoreGlobs {
		if g == "" {
			return DirectSpec{}, fmt.Errorf("ignore_globs[%d] must be non-empty", i)
		}
	}
	// Clone the caller's slices: the spec owns its state, so mutating the
	// constructor inputs afterwards cannot alter the validated contract.
	return DirectSpec{paths: norm, checks: slices.Clone(checks), ignoreGlobs: slices.Clone(ignoreGlobs), baseSHA: baseSHA, allowOverlap: allowOverlap}, nil
}

// isPinnedSHA reports whether s is a full 40-char lowercase hex commit ID.
// herder hashes the literal --worktree spec string, so a short or symbolic
// ref would pin something other than the reviewed HEAD.
func isPinnedSHA(s string) bool {
	if len(s) != 40 {
		return false
	}
	for _, c := range s {
		if (c < '0' || c > '9') && (c < 'a' || c > 'f') {
			return false
		}
	}
	return true
}

// CheckResult is one herder verify check result; ExitCode is nil when a check
// was killed or timed out without an exit status. Output carries the last
// 1 KiB of the check's trimmed output, populated only when the check failed:
// passing checks keep Output empty so their JSON stays byte-identical.
type CheckResult struct {
	Cmd      string `json:"cmd"`
	ExitCode *int   `json:"exit_code"`
	Passed   bool   `json:"passed"`
	Output   string `json:"output,omitempty"`
}

// VerifyReceipt is the structured verification record saved on a direct settle.
type VerifyReceipt struct {
	Verdict      string        `json:"verdict"`
	ScopeOK      bool          `json:"scope_ok"`
	Checks       []CheckResult `json:"checks,omitempty"`
	ChangedFiles []string      `json:"changed_files,omitempty"`
	// TreeOID is the git tree OID of the verified changed files snapshotted
	// against the call's base at settle time. It binds the receipt to the
	// exact verified content and modes, so a later land detects any in-place
	// edit, symlink replacement or +x change that kept the same filename
	// set. Empty on receipts written before this field existed; land treats
	// those as unverified content and requires combined verification.
	TreeOID string `json:"tree_oid,omitempty"`
	// OutOfScope lists the changed files matching none of the call's allowed
	// path prefixes. It is computed only when a fresh authoritative herder
	// data.changed_files proves the scope row failed, so historical or legacy
	// receipts leave it nil.
	OutOfScope []string `json:"out_of_scope,omitempty"`
}

type Call struct {
	Key, Path string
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
	Route      Route
	// Deadline is this call's effective per-call deadline: the script's own
	// deadline= option when it set one, else the run default. Zero means no
	// deadline is configured. A backend counts its waits from DispatchedAt
	// against this value, so one heterogeneous call in a workflow can carry
	// a tighter budget than its siblings.
	Deadline time.Duration
	// OnLaunched, set by the engine before Exec.Run and Exec.Correct, is
	// called by the executor once it learns the live backend run ID of
	// this attempt, so the engine records it in progress.jsonl while the
	// call is still in flight. An executor that never calls it leaves the
	// run ID to the settle line; nil means no notification.
	OnLaunched func(runRef string)
}

// DirectCall is one direct-mode implement() call, the DirectExecutor
// counterpart of Call: it carries the frozen DirectSpec by value and none of
// the review-only options (schema, artifact).
type DirectCall struct {
	Key, Path string
	Attempt   int
	// DispatchedAt and Reattached mean exactly what they mean on Call.
	DispatchedAt time.Time
	Reattached   bool
	Prompt       string
	Label, Phase string
	// Model is the script's requested model name (implement(model=...)), the
	// alias a per-model limit may be keyed by.
	Model           string
	RequestedEffort string
	Route           Route
	// Deadline is Call.Deadline for a direct call.
	Deadline time.Duration
	Direct   DirectSpec
	// AllowFallback opts this call into pre-launch spillover to the model's
	// configured fallback chain when the primary slot pool refuses with
	// "slots" or "cooldown". Not part of the call key (K2).
	AllowFallback bool
	// OnLaunched is Call's hook, wired by the engine before RunDirect.
	OnLaunched func(runRef string)
}

// Executor runs review agent() calls.
//
// Run and Correct must be idempotent per (Key, Attempt) — Correct whatever
// problem text it receives, because M2b persists the corrective delta once
// per attempt — and safe for concurrent use: after a crash the engine
// re-issues both for an open attempt.
//
// Correct returns the corrective turn's own reply; the engine appends it to
// the first turn's report and validates the correction's fenced json block.
//
// The engine settles a call only from an Outcome whose status is ok, failed
// or unresolved (schema_null is the engine's own validation result). A Go
// error from either method leaves the attempt open: no settle line is
// written and the next Run replays the same attempt. The same holds when the
// context is cancelled, even if the method returns a normal Outcome and a
// nil error. An unresolved outcome is the one exception to the open-attempt
// rule for local write failures: its settle is still written (with an empty
// report reference when the partial report could not be persisted) so the
// next Run reports it without re-dispatching.
type Executor interface {
	Run(ctx context.Context, call Call) (Outcome, error)
	Correct(ctx context.Context, call Call, prev Outcome, problem string) (Outcome, error)
}

// DirectExecutor is implemented by backends that support worktree-isolated
// direct implement() calls verified through herder verify.
type DirectExecutor interface {
	Executor
	RunDirect(ctx context.Context, call DirectCall) (DirectOutcome, error)
}

// DirectCorrector is the optional upgrade of DirectExecutor: a backend that
// can run one verify-repair turn on the failed call's existing worktree.
// Keeping it optional leaves simple DirectExecutor stand-ins settling
// verify_failed immediately. CorrectDirect must be idempotent per
// (Key, Attempt) — the engine re-issues it after a crash — and a Go error
// leaves the attempt open.
type DirectCorrector interface {
	CorrectDirect(ctx context.Context, call DirectCall, prev DirectOutcome, problem string) (DirectOutcome, error)
}

// InfraRetrier is the optional upgrade of Executor for backends that can
// resume a retryable-infrastructure-failed turn inside the same native
// session. RetryInfra resumes prev's run under the keyed request ID
// ".../retry<retry>" (retry is the failed turn's number, 1-based) with a
// short continuation brief and returns the retry turn's own outcome. It must
// be idempotent per (Key, Attempt, retry) — the engine re-issues it after a
// crash — and a Go error leaves the attempt open.
type InfraRetrier interface {
	RetryInfra(ctx context.Context, call Call, prev Outcome, retry int) (Outcome, error)
}

// DirectInfraRetrier is the direct-mode counterpart of InfraRetrier for
// implement() calls: it resumes the failed writer turn on the same managed
// worktree and verifies the result like RunDirect does.
type DirectInfraRetrier interface {
	RetryInfraDirect(ctx context.Context, call DirectCall, prev DirectOutcome, retry int) (DirectOutcome, error)
}

// ReviewCleaner is the optional upgrade of Executor for backends that
// create a temporary detached worktree for base-pinned review calls
// (agent(..., base=C)) and remove it once the attempt settles.
type ReviewCleaner interface {
	CleanReview(ctx context.Context, runRef string) error
}

type Config struct {
	RunDir, WorkDir string
	Cap             int
	// MaxCalls caps the run at this many dispatch lines, counted across
	// resumes: the run stops before writing dispatch line MaxCalls+1. A
	// re-attached open attempt writes no line and does not count. 0 means no
	// cap.
	MaxCalls int
	// MaxTokens and MaxUSD bound the run's total spend across resumes,
	// counted from every journaled settle line including superseded attempts.
	// A set budget stops new dispatches before they launch and fails closed
	// when prior spend is unknown. 0 means unlimited.
	MaxTokens int64
	MaxUSD    float64
	// ReserveTokens and ReserveUSD are the fixed reservation charged per
	// active in-flight call against the budgets (0 means the minimum: 1 token
	// / 1 nano-dollar per in-flight call).
	ReserveTokens int64
	ReserveUSD    float64
	BaseSHA       string
	CleanTracks   func(context.Context) error
	Exec          Executor
	Routes        Resolver
	Progress      io.Writer
	// Limiter is the optional cross-run per-model slot pool. Nil disables
	// per-model slots and cooldowns entirely: the engine then only honours
	// the run-level Cap. Re-attached attempts never wait on it.
	Limiter SlotLimiter
	// DisableFallbacks turns fallback spillover off at runtime even when a
	// call passes allow_fallback=True. cmd/drover sets it for pre-v6 runs (a
	// resumed run whose metaVersion predates the fallback lifecycle), so an
	// indirect **kwargs call can never write a v6 chosen_alias dispatch line
	// into a run that an older binary would then read.
	DisableFallbacks bool
	// DirectRepair enables the one-turn verify-repair of a failed direct
	// call: a verify_failed outcome whose scope row passed on a runnable
	// worktree gets one corrective turn through the executor's
	// DirectCorrector. It is set only for runs whose metaVersion is at least
	// 4 (a script calling implement()), so legacy resumes keep their
	// semantics.
	DirectRepair bool
	// MaxInfraRetries bounds the engine-layer in-session infra retry of a
	// failed turn whose outcome carries RetryableInfra on a resumable
	// session: up to this many /retry<k> resumes per attempt, each admitted
	// under the same budget gate as a corrective turn. 0 disables the retry
	// entirely (legacy runs and --no-retry).
	MaxInfraRetries int
	// CallDeadline is the per-call deadline counted from the attempt's
	// journaled dispatch time, the same value the backend counts its waits
	// from. The infra retry launches only when the remaining deadline covers
	// InfraRetryMinDeadline both before and after the proposed backoff, and
	// re-checks the floor after the backoff sleep. 0 means no deadline is
	// configured and the floor check is skipped.
	CallDeadline time.Duration
	// CallDeadlineFloor is a minimum applied to every call's effective
	// deadline for this invocation only: `drover resume --deadline D` sets it
	// to D, so an explicit resume override raises the run default without
	// weakening a call whose script asked for a larger per-call budget
	// (max(script, D)). 0 — every `drover run` and a resume without the flag —
	// leaves each call's own deadline exactly as the script and CallDeadline
	// define it. It is never persisted: it bounds this invocation's waits only.
	CallDeadlineFloor time.Duration
	// InfraRetryMinDeadline is the minimum remaining call deadline required
	// to launch an infra retry, checked before the backoff sleep (remaining
	// minus the proposed backoff must still cover it) and again after the
	// sleep before the retry turn launches; <= 0 defaults to 2 minutes.
	// Tests override it for fast deterministic runs.
	InfraRetryMinDeadline time.Duration
	// InfraRetryBackoff returns the backoff to sleep before retry number
	// retry (1-based) after an outcome whose RetryAfter was retryAfter. Nil
	// uses the default: honor RetryAfter (capped) plus small jitter for rate
	// limits, else a wider jittered backoff growing with the retry index.
	// Tests inject a deterministic func.
	InfraRetryBackoff func(retry int, retryAfter time.Duration) time.Duration
	// Modules is the pre-resolved transitive load graph, keyed by canonical
	// module ID ("@drover/lib" or "./helpers/a.star"), as returned by
	// ResolveModules. Nil means the script has no load() statements; a
	// script that does load() with Modules nil fails closed.
	Modules map[string][]byte
	// ModuleLookup resolves "@drover/<name>" specifiers to embedded sources.
	// When Modules is nil but ModuleLookup is set, Run calls ResolveModules
	// itself using ScriptRootDir (default WorkDir) as the script root.
	ModuleLookup ModuleLookup
	// ScriptRootDir is the filesystem root that "./relative.star" load
	// specifiers resolve against, strictly contained via os.OpenRoot.
	// Defaults to WorkDir when empty.
	ScriptRootDir string
	// Compose performs the git work of one compose_tree() result: it
	// snapshots every source worktree against its base (verifying the
	// recorded TreeOID), composes the trees onto baseSHA, commits
	// deterministically and returns the commit and tree OIDs plus the
	// self-contained packfile for m.Pin.Head..commit (see ComposedCommitMessage
	// for the message, which binds the commit OID to key). cmd/drover wires it
	// to internal/checkout so this package stays decoupled from the git layer.
	Compose func(ctx context.Context, key, path, baseSHA string, sources []ComposeSource) (commitOID, treeOID string, pack []byte, err error)
	// EnsureComposed makes sure rec's composed commit is in the repository
	// object database and is exactly the commit rec records — dropping the run's
	// packfile onto the object database when `git gc --prune=now` took the
	// unreferenced composed commit, so a resumed compose_tree() replays the
	// same commit without re-reading a worktree. It must verify the pack really
	// carries rec.CommitOID and that the commit reproduces from rec's tree,
	// base and message rather than trusting a commit that already resolves, so
	// a hand-edited sidecar can never authorize a commit this run did not
	// produce.
	EnsureComposed func(ctx context.Context, rec ComposedTree, packPath string) error
	// DisableComposition turns compose_tree() and the opt-in base= option off
	// at runtime even when the script uses them. cmd/drover sets it for
	// pre-v8 runs, whose metaVersion predates composition, so an indirect
	// call can never compose or pin into a run an older binary would then
	// read.
	DisableComposition bool
	// DisableDeadline turns the per-call deadline= option off at runtime even
	// when the script passes it. cmd/drover sets it for pre-v9 runs, whose
	// metaVersion predates the option: a pre-v9 binary would reject deadline=
	// as unknown, so a resumed run must never accept one through an indirect
	// **kwargs call the static gate cannot see or through a stored script the
	// run's version predates.
	DisableDeadline bool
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
	// Resolve the module load graph before anything is created in RunDir.
	// Resolution runs whenever ModuleLookup or ScriptRootDir is set (a
	// ./relative.star-only script needs no ModuleLookup); a script with
	// load() statements and neither Modules nor any resolution source fails
	// closed.
	modules := cfg.Modules
	if modules == nil && (cfg.ModuleLookup != nil || cfg.ScriptRootDir != "") {
		rootDir := cfg.ScriptRootDir
		relPath := ""
		if rootDir == "" {
			rootDir = cfg.WorkDir
		} else {
			// The root script lives at <ScriptRootDir>/<filename>; mark its
			// canonical module ID as loading so a relative self-load is
			// refused as a cycle.
			relPath = filepath.Base(filename)
		}
		modules, err = ResolveModules(script, rootDir, relPath, cfg.ModuleLookup)
		if err != nil {
			return nil, err
		}
	}
	// Compile the root and every resolved module, with static checks, all
	// before anything is created in RunDir.
	prog, err := ValidateScript(cfg, filename, script, modules)
	if err != nil {
		return nil, err
	}
	if prog.NumLoads() > 0 && modules == nil {
		return nil, fmt.Errorf("script loads modules but Config.Modules, Config.ModuleLookup and Config.ScriptRootDir are all unset; resolve them with ResolveModules first")
	}
	if err := os.MkdirAll(filepath.Join(cfg.RunDir, "reports"), 0o755); err != nil {
		return nil, fmt.Errorf("run dir: %w", err)
	}
	r, err := openRunner(ctx, cfg, capLimit)
	if err != nil {
		return nil, err
	}
	defer r.close()
	return newHost(r, args).run(prog, modules)
}

// ValidateScript compiles the root script and every resolved module and runs
// the static checks on each, all before any run directory is created. It
// returns the compiled root program for Run to execute. The root compiles
// with isPredeclared and requireMain=true; every module compiles with
// isModulePredeclared and requireMain=false. A parse error, resolve error
// (undefined name), static-check failure, or unresolvable literal model in
// any file fails here, leaving no run artifacts behind.
func ValidateScript(cfg Config, filename string, script []byte, modules map[string][]byte) (*starlark.Program, error) {
	file, prog, err := starlark.SourceProgramOptions(&syntax.FileOptions{}, filename, script, isPredeclared)
	if err != nil {
		return nil, err
	}
	if err := staticChecks(cfg, file, true); err != nil {
		return nil, err
	}
	for canonID, src := range modules {
		mfile, _, err := starlark.SourceProgramOptions(&syntax.FileOptions{}, canonID, src, isModulePredeclared)
		if err != nil {
			return nil, fmt.Errorf("module %s: %w", canonID, err)
		}
		if err := staticChecks(cfg, mfile, false); err != nil {
			return nil, fmt.Errorf("module %s: %w", canonID, err)
		}
	}
	return prog, nil
}

// isPredeclared reports the script surface names to the resolver.
func isPredeclared(name string) bool {
	switch name {
	case "agent", "implement", "compose_tree", "parallel", "pipeline", "phase", "log", "args", "plan":
		return true
	}
	return false
}

func checkConfig(cfg Config) (int, error) {
	capLimit := cfg.Cap
	if capLimit == 0 {
		capLimit = 8
	}
	if capLimit < 1 || capLimit > 32 {
		return 0, fmt.Errorf("cap %d out of range 1..32", cfg.Cap)
	}
	if cfg.MaxCalls < 0 {
		return 0, fmt.Errorf("max calls %d out of range (0 means no cap)", cfg.MaxCalls)
	}
	if cfg.MaxInfraRetries < 0 {
		return 0, fmt.Errorf("max infra retries %d out of range (0 disables the retry)", cfg.MaxInfraRetries)
	}
	if cfg.MaxTokens < 0 {
		return 0, fmt.Errorf("max tokens %d out of range (0 means no budget)", cfg.MaxTokens)
	}
	if cfg.MaxUSD < 0 || math.IsNaN(cfg.MaxUSD) || math.IsInf(cfg.MaxUSD, 0) || cfg.MaxUSD > MaxUSDCeiling {
		return 0, fmt.Errorf("max usd %v out of range (0 means no budget, max %g)", cfg.MaxUSD, MaxUSDCeiling)
	}
	if cfg.ReserveTokens < 0 {
		return 0, fmt.Errorf("reserve tokens %d out of range (0 means the minimal reservation)", cfg.ReserveTokens)
	}
	if cfg.ReserveUSD < 0 || math.IsNaN(cfg.ReserveUSD) || math.IsInf(cfg.ReserveUSD, 0) || cfg.ReserveUSD > MaxUSDCeiling {
		return 0, fmt.Errorf("reserve usd %v out of range (0 means the minimal reservation, max %g)", cfg.ReserveUSD, MaxUSDCeiling)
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
