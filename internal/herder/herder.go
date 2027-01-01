// Package herder is drover's herder backend: engine.Executor over the herder
// JSON CLI with the design's process classes, SIGINT shield and checkout pin.
package herder

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os/exec"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/Shaance/drover/internal/engine"
	"github.com/Shaance/drover/internal/proc"
)

type Config struct {
	Bin             string        // absolute herder path, symlinks not resolved
	Repo            string        // canonical checkout under review
	StateDir        string        // recorded absolute herder state root; every command runs with HERDER_STATE_DIR set to it
	RunID           string        // drover run ID
	RunDir          string        // drover run directory; briefs/ lives under it
	ExpectedHead    string        // pinned HEAD for --expected-head
	Deadline        time.Duration // per call, counted from Call.DispatchedAt
	VerifyDeadline  time.Duration // per herder verify run (default 10m when <= 0)
	VerifyCap       int           // max concurrent herder verify runs (default 1 when <= 0)
	VerifyTermGrace time.Duration // SIGTERM grace before SIGKILL in verify reaping (default 2s when <= 0)
	BootID          string        // current boot ID for verify PGID persistence
	ExtraEnv        []string      // extra KEY=VALUE entries merged onto every child process env (tests)
	// OnRateLimit is called when a settled failed or stopped call carries
	// Herder's structured rate-limit signal (or the strict observation
	// evidence fallback). alias is the script's requested model name and
	// route its resolved executor/model: drover keys the per-model slot pool's
	// cooldown by either, so both travel together. nil means no side effect.
	OnRateLimit func(alias string, route engine.Route, retryAfter time.Duration)
}

type Backend struct {
	cfg Config

	// checkPin returns nil while the checkout matches the pin. New takes it
	// separately from the config so a caller cannot leave it out.
	checkPin func(context.Context) error

	// verifySem serializes herder verify runs; bootID tags the PGID records.
	verifySem chan struct{}
	bootID    string

	mu       sync.Mutex
	inflight map[string]bool // herder run IDs dispatched and not yet settled
}

var _ engine.Executor = (*Backend)(nil)
var _ engine.DirectExecutor = (*Backend)(nil)
var _ engine.DirectCorrector = (*Backend)(nil)
var _ engine.InfraRetrier = (*Backend)(nil)
var _ engine.DirectInfraRetrier = (*Backend)(nil)
var _ engine.ReviewCleaner = (*Backend)(nil)

func New(cfg Config, checkPin func(context.Context) error) *Backend {
	verifyCap := cfg.VerifyCap
	if verifyCap < 1 {
		verifyCap = 1
	}
	bootID := cfg.BootID
	if bootID == "" {
		if id, err := proc.BootID(); err == nil {
			bootID = id
		}
	}
	return &Backend{cfg: cfg, checkPin: checkPin, verifySem: make(chan struct{}, verifyCap), bootID: bootID, inflight: map[string]bool{}}
}

// verifyDeadline returns the per-verify deadline, defaulting to 10 minutes.
func (b *Backend) verifyDeadline() time.Duration {
	if b.cfg.VerifyDeadline > 0 {
		return b.cfg.VerifyDeadline
	}
	return 10 * time.Minute
}

// verifyTermGrace returns the SIGTERM grace before SIGKILL when reaping a
// verify process group, defaulting to 2 seconds.
func (b *Backend) verifyTermGrace() time.Duration {
	if b.cfg.VerifyTermGrace > 0 {
		return b.cfg.VerifyTermGrace
	}
	return defaultVerifyTermGrace
}

// RequestID is "drover:<run id>:<key>:<attempt>"; the corrective resume
// appends "/fix" and an infra retry resume appends "/retry<k>".
func RequestID(runID, key string, attempt int) string {
	return fmt.Sprintf("drover:%s:%s:%d", runID, key, attempt)
}

// requestID builds the call's request ID with the suffix, enforcing herder's byte limit.
func (b *Backend) requestID(key string, attempt int, suffix string) (string, error) {
	id := RequestID(b.cfg.RunID, key, attempt) + suffix
	if len(id) > maxRequestID {
		return "", fmt.Errorf("request ID is %d bytes, over herder's %d-byte limit", len(id), maxRequestID)
	}
	return id, nil
}

// InFlight returns the herder run IDs dispatched and not yet settled, sorted.
func (b *Backend) InFlight() []string {
	b.mu.Lock()
	defer b.mu.Unlock()
	out := make([]string, 0, len(b.inflight))
	for id := range b.inflight {
		out = append(out, id)
	}
	slices.Sort(out)
	return out
}

func (b *Backend) register(id string) {
	if id == "" {
		return
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	b.inflight[id] = true
}

func (b *Backend) unregister(id string) {
	b.mu.Lock()
	defer b.mu.Unlock()
	delete(b.inflight, id)
}

// registerFromEnvelope registers a finished-after-cancel mutator's run ID.
func (b *Backend) registerFromEnvelope(out []byte) {
	env, err := parseEnvelope(out)
	if err != nil {
		return
	}
	var d launchData
	_ = json.Unmarshal(env.Data, &d)
	b.register(d.runIDOf())
}

// maxRetries bounds retries under the same request ID.
const maxRetries = 3

func (b *Backend) Run(ctx context.Context, call engine.Call) (engine.Outcome, error) {
	// A turn-1 record means the corrective resume may already have been sent
	// (it is written before the send): saved bytes win. But the record alone
	// does not prove the send happened — on a re-attached attempt herder must
	// confirm the corrective request already owns a turn before the outcome
	// is marked AlreadyCorrecting and bypasses budget admission.
	rec, ok, err := b.readTurn1(call)
	if err != nil {
		return engine.Outcome{}, err
	}
	if ok {
		already := true
		// The record names the last finished turn before the corrective
		// resume — an infra retry may have advanced it past turn 1. A legacy
		// record without a turn falls back to the /fix reservation's turn
		// minus one, else turn 1.
		turn := rec.Turn
		if turn <= 0 {
			turn = 1
		}
		if call.Reattached {
			id, err := b.requestID(call.Key, call.Attempt, "/fix")
			if err != nil {
				return engine.Outcome{}, err
			}
			var st directStatusData
			if err := b.observe(ctx, opStatus, rec.RunRef, &st); err != nil {
				return engine.Outcome{}, err
			}
			// The corrective request owns a turn only when herder reserved
			// one for its request ID. An independent advance (a manual
			// resume under another request ID) must not mark the outcome
			// AlreadyCorrecting and bypass budget admission.
			fixTurn, reserved := st.Run.RequestAttempts[id]
			already = reserved
			if reserved && rec.Turn == 0 && fixTurn > 1 {
				// Legacy record without a turn: the last finished turn
				// before /fix is the one whose cumulative spend it carries.
				turn = fixTurn - 1
			}
		}
		out := engine.OK(rec.Text, rec.RunRef).WithUsage(rec.Usage)
		out.AlreadyCorrecting = already
		out.Turn = turn
		return out, nil
	}
	briefPath, err := b.writeBrief(call)
	if err != nil {
		return engine.Outcome{}, err
	}
	id, err := b.requestID(call.Key, call.Attempt, "")
	if err != nil {
		return engine.Outcome{}, err
	}
	before := []string{"--expected-head", b.cfg.ExpectedHead}
	if call.Options.BaseSHA != "" {
		// A base-pinned review (agent(..., base=C)) runs in a temporary
		// detached worktree of the composed commit C, exactly like a direct
		// call's managed worktree: --expected-head still pins the source
		// checkout. Fail closed rather than pass an empty --expected-head.
		if b.cfg.ExpectedHead == "" {
			return engine.Outcome{}, fmt.Errorf("review call %s: no expected head configured (herder Config.ExpectedHead)", call.Path)
		}
		before = append(before, "--worktree", call.Options.BaseSHA)
	}
	args := dispatchArgs(call.Route, call.Options.Label, id,
		[]string{"--mode", "review", "--repo", b.cfg.Repo, "--brief", briefPath},
		before, nil)
	if call.Reattached {
		return b.runReattached(ctx, call, id, args)
	}
	launch, out, err := b.launchAndWaitRoute(ctx, call.OnLaunched, call.Deadline, call.DispatchedAt, dispatchLaunch(id, true), args, call.Options.Schema != nil, call.Options.Model, call.Route)
	if err != nil {
		// The attempt stays open.
		return engine.Outcome{}, err
	}
	if launch.failed != nil {
		return out, nil
	}
	b.unregister(launch.runID)
	return out, nil
}

// cleanBound bounds one `herder clean` invocation so a stuck clean never
// hangs a settled call.
const cleanBound = 15 * time.Second

// CleanReview implements engine.ReviewCleaner: it removes the temporary
// detached worktree a base-pinned review (agent(..., base=C)) ran in. The
// engine calls it strictly after the attempt's settle line landed, so a
// resumed Correct or RetryInfra never finds its worktree gone. A herder
// refusal is returned as an error; the engine logs it as a best-effort
// warning and never turns a settled call into a failure.
func (b *Backend) CleanReview(ctx context.Context, runRef string) error {
	if runRef == "" {
		return fmt.Errorf("herder clean: empty run ref")
	}
	ctx, cancel := context.WithTimeout(ctx, cleanBound)
	defer cancel()
	// The outer ctx bounds the whole call; bound only the post-cancel
	// mutator grace so a stuck clean never lingers far past its deadline.
	out, runErr := b.run(ctx, cleanBound/3, opClean, runRef)
	env, perr := parseEnvelope(out)
	if perr != nil {
		return fmt.Errorf("herder clean %s: %w", runRef, firstErr(runErr, perr))
	}
	if env.Error != "" {
		return fmt.Errorf("herder clean %s: %s", runRef, env.Error)
	}
	var raw struct {
		OK bool `json:"ok"`
	}
	if err := json.Unmarshal(out, &raw); err != nil {
		return fmt.Errorf("herder clean %s: unreadable envelope: %w", runRef, err)
	}
	if runErr != nil {
		return fmt.Errorf("herder clean %s: %w", runRef, runErr)
	}
	if !raw.OK {
		return fmt.Errorf("herder clean %s: refused", runRef)
	}
	return nil
}

// runReattached collects a re-attached review attempt whose earlier turns
// this invocation did not witness: the keyed dispatch replays to the original
// herder run, the run's request attempts are inspected for the latest turn
// this call's request family reserved (/retry<k>, descending), and that turn
// is awaited with the authoritative per-turn usage summed over all turns so
// far. A replay that reserved nothing beyond turn 1 collects turn 1 exactly
// like the fresh path.
func (b *Backend) runReattached(ctx context.Context, call engine.Call, id string, args []string) (engine.Outcome, error) {
	launch, err := b.sendLaunch(ctx, dispatchLaunch(id, false), args)
	if err != nil {
		return engine.Outcome{}, err
	}
	if launch.failed != nil {
		return *launch.failed, nil
	}
	b.register(launch.runID)
	if call.OnLaunched != nil {
		call.OnLaunched(launch.runID)
	}
	turn, sumUsage := launch.turn, false
	if launch.replayed {
		var st directStatusData
		if err := b.observe(ctx, opStatus, launch.runID, &st); err != nil {
			return engine.Outcome{}, err
		}
		if t, phase := latestCallTurn(st.Run.RequestAttempts, RequestID(b.cfg.RunID, call.Key, call.Attempt)); t > turn && isRetryPhase(strings.TrimPrefix(phase, "/")) {
			turn, sumUsage = t, true
		}
	}
	out, err := b.waitSettledRoute(ctx, launch.runID, b.remaining(call.Deadline, call.DispatchedAt), launch.replayed, turn, call.Options.Schema != nil, call.Options.Model, call.Route, sumUsage)
	if err != nil {
		// The attempt stays open and the live run stays registered so the
		// Ctrl-C pause message lists it.
		return engine.Outcome{}, err
	}
	b.unregister(launch.runID)
	return out, nil
}

// latestCallTurn returns the highest turn reserved in requestAttempts for one
// call's request ID family — the base request ID plus its /retry<k> and /fix
// phases — and the phase suffix that reserved it ("" for the base dispatch).
// Request IDs outside the family (other calls, manual resumes) never match.
func latestCallTurn(requestAttempts map[string]int, base string) (turn int, phase string) {
	best := 0
	for id, t := range requestAttempts {
		var suffix string
		switch {
		case id == base:
			suffix = ""
		case strings.HasPrefix(id, base+"/"):
			suffix = id[len(base)+1:]
			if suffix != "fix" && !isRetryPhase(suffix) {
				continue
			}
		default:
			continue
		}
		if t > best {
			best, phase = t, suffix
		}
	}
	if best > 0 && phase != "" {
		phase = "/" + phase
	}
	return best, phase
}

// isRetryPhase reports whether suffix is a "retry<k>" phase with a positive
// decimal k.
func isRetryPhase(suffix string) bool {
	if !strings.HasPrefix(suffix, "retry") {
		return false
	}
	digits := suffix[len("retry"):]
	if digits == "" {
		return false
	}
	for _, c := range digits {
		if c < '0' || c > '9' {
			return false
		}
	}
	n, err := strconv.Atoi(digits)
	return err == nil && n > 0
}

// RetryInfra implements engine.InfraRetrier: it resumes the failed turn's
// herder run under the keyed request ID ".../retry<retry>" with a short
// continuation brief telling the worker the previous provider call hit a
// transient infrastructure error, and waits for the retry turn. The resume is
// idempotent per (key, attempt, retry): a crash re-sends the same request ID
// and brief bytes, and herder replays the reservation. A Go error leaves the
// attempt open.
func (b *Backend) RetryInfra(ctx context.Context, call engine.Call, prev engine.Outcome, retry int) (engine.Outcome, error) {
	if prev.RunRef == "" {
		return engine.Outcome{}, fmt.Errorf("infra retry %d for %s: no run ref to resume", retry, call.Path)
	}
	briefPath, err := b.writeRetryBrief(call, retry)
	if err != nil {
		return engine.Outcome{}, err
	}
	id, err := b.requestID(call.Key, call.Attempt, fmt.Sprintf("/retry%d", retry))
	if err != nil {
		return engine.Outcome{}, err
	}
	// Register the known run before the send so an interrupt during the
	// resume still lists it.
	b.register(prev.RunRef)
	args := []string{prev.RunRef, "--brief", briefPath, "--request-id", id}
	launch, err := b.sendLaunch(ctx, resumeLaunch(id), args)
	if err != nil {
		return engine.Outcome{}, err
	}
	if launch.failed != nil {
		b.unregister(prev.RunRef)
		return *launch.failed, nil
	}
	if call.OnLaunched != nil {
		call.OnLaunched(launch.runID)
	}
	out, err := b.waitSettledRoute(ctx, launch.runID, b.remaining(call.Deadline, call.DispatchedAt), false, launch.turn, call.Options.Schema != nil, call.Options.Model, call.Route, false)
	if err != nil {
		return engine.Outcome{}, err
	}
	b.unregister(launch.runID)
	return out, nil
}

// dispatchArgs assembles one dispatch's argv: the mode-specific core flags,
// then the flags both modes share, then the optional --name last. Flags
// herder expects before the optional route flags (review's --expected-head)
// ride in before; flags that follow them (direct's --path list) ride in
// after. The order is an external contract: stub-log tests and herder's
// receipt hashes read the argv byte for byte.
func dispatchArgs(route engine.Route, label, id string, core, before, after []string) []string {
	args := make([]string, 0, len(core)+len(before)+len(after)+10)
	args = append(args, core...)
	args = append(args, "--executor", route.Executor, "--model", route.Model, "--request-id", id)
	args = append(args, before...)
	if route.Effort != "" {
		args = append(args, "--effort", route.Effort)
	}
	if route.Profile != "" {
		args = append(args, "--profile", route.Profile)
	}
	args = append(args, after...)
	if label != "" {
		args = append(args, "--name", label)
	}
	return args
}

// launchAndWaitRoute sends one keyed dispatch, registers the run, fires
// onLaunched and waits for settlement. A refused launch returns its failed
// outcome with launch.failed set and nothing registered; a wait error
// returns with the possibly-live run still registered so the resume lists it.
// callDeadline is the call's own per-call deadline (0 means the run default);
// alias and route ride through only so a rate-limited settlement can record
// its cooldown against the right model.
func (b *Backend) launchAndWaitRoute(ctx context.Context, onLaunched func(runRef string), callDeadline time.Duration, dispatchedAt time.Time, kind launchKind, args []string, allowEmptyReport bool, alias string, route engine.Route) (launchReply, engine.Outcome, error) {
	launch, err := b.sendLaunch(ctx, kind, args)
	if err != nil {
		return launchReply{}, engine.Outcome{}, err
	}
	if launch.failed != nil {
		return launch, *launch.failed, nil
	}
	b.register(launch.runID)
	if onLaunched != nil {
		onLaunched(launch.runID)
	}
	out, err := b.waitSettledRoute(ctx, launch.runID, b.remaining(callDeadline, dispatchedAt), launch.replayed, launch.turn, allowEmptyReport, alias, route, false)
	if err != nil {
		return launch, engine.Outcome{}, err
	}
	return launch, out, nil
}

func (b *Backend) Correct(ctx context.Context, call engine.Call, prev engine.Outcome, problem string) (engine.Outcome, error) {
	if err := b.writeTurn1(call, prev); err != nil {
		return engine.Outcome{}, err
	}
	fixPath, err := b.writeDelta(call, problem)
	if err != nil {
		return engine.Outcome{}, err
	}
	id, err := b.requestID(call.Key, call.Attempt, "/fix")
	if err != nil {
		return engine.Outcome{}, err
	}
	// Register the known run before the send so an interrupt during the
	// resume still lists it.
	b.register(prev.RunRef)
	args := []string{prev.RunRef, "--brief", fixPath, "--request-id", id}
	launch, err := b.sendLaunch(ctx, resumeLaunch(id), args)
	if err != nil {
		return engine.Outcome{}, err
	}
	if launch.failed != nil {
		b.unregister(prev.RunRef)
		return *launch.failed, nil
	}
	if call.OnLaunched != nil {
		call.OnLaunched(launch.runID)
	}
	out, err := b.waitSettledRoute(ctx, launch.runID, b.remaining(call.Deadline, call.DispatchedAt), false, launch.turn, call.Options.Schema != nil, call.Options.Model, call.Route, false)
	if err != nil {
		return engine.Outcome{}, err
	}
	b.unregister(launch.runID)
	return out, nil
}

// launchKind is one keyed launch: the op and its request ID.
type launchKind struct {
	op        op
	requestID string
	fresh     bool // a dispatch that is not a re-attach
	direct    bool // a direct-mode dispatch: permanent rejections never retry
}

func dispatchLaunch(id string, fresh bool) launchKind {
	return launchKind{op: opDispatch, requestID: id, fresh: fresh}
}

func directDispatchLaunch(id string, fresh bool) launchKind {
	return launchKind{op: opDispatch, requestID: id, fresh: fresh, direct: true}
}

// directResumeLaunch is a direct call's verify-repair resume: a permanent
// rejection (exit 2, data null) fast-fails like a direct dispatch instead of
// retrying three times under the same request ID.
func directResumeLaunch(id string) launchKind {
	return launchKind{op: opResume, requestID: id, direct: true}
}

func resumeLaunch(id string) launchKind {
	return launchKind{op: opResume, requestID: id}
}

// refusalProvesNoLaunch reports whether an isolated_repo refusal on this try
// proves no launch happened: a keyed resume's on every try (the reservation is
// looked up before admission), a dispatch's only on a fresh first try
// (admission is checked before the receipt), never a re-attach's or a retry's,
// so a resume refusal settles failed whenever it happens.
func (k launchKind) refusalProvesNoLaunch(try int) bool {
	if k.op == opResume {
		return true
	}
	return k.fresh && try == 0
}

type launchReply struct {
	runID    string
	replayed bool
	turn     int
	// sumUsage marks a launch recovering a /retry<k> turn this invocation
	// did not witness: every later usage read (the wait, the report read and
	// the verify) sums the authoritative per-turn spend over all turns so far
	// instead of reading only the recovered turn's delta, so prior turns'
	// spend is never overwritten. A retry or correction newly launched after
	// reattachment returns its own turn's delta and leaves this false.
	sumUsage bool
	failed   *engine.Outcome
}

// sendLaunch sends one keyed launch, retrying transient refusals and unknown
// outcomes under the same request ID; the pin and context are checked before
// every invocation. Refusals are classified before the run ID (checkout_busy
// can carry one). A resume's turn is its request ID's reservation in
// data.run.request_attempts; a missing reservation is a Go error before any
// wait or stop.
func (b *Backend) sendLaunch(ctx context.Context, kind launchKind, args []string) (launchReply, error) {
	what := kind.op.name
	id := kind.requestID
	var lastErr error
	for try := 0; try <= maxRetries; try++ {
		if err := b.checkPin(ctx); err != nil {
			return launchReply{}, fmt.Errorf("checkout pin: %w", err)
		}
		out, runErr := b.run(ctx, mutatorBound, kind.op, args...)
		if ctx.Err() != nil {
			b.registerFromEnvelope(out)
			return launchReply{}, ctx.Err()
		}
		env, perr := parseEnvelope(out)
		if perr != nil {
			lastErr = firstErr(runErr, perr)
			continue
		}
		if kind.direct {
			// A direct dispatch never retries a permanent rejection: herder
			// exits 2 on usage errors and answers data null with its error
			// text on operational rejections (brief lint, pin refusal), both
			// of which a retry under the same request ID would just repeat.
			if code, ok := exitCodeOf(runErr); ok && code == 2 {
				return launchReply{}, fmt.Errorf("herder %s: usage rejection (exit 2): %s; the attempt stays open", what, rejectionText(env, out))
			}
			if len(env.Data) == 0 || string(env.Data) == "null" {
				return launchReply{}, fmt.Errorf("herder %s: permanent rejection: %s; the attempt stays open", what, rejectionText(env, out))
			}
		}
		var d launchData
		if derr := json.Unmarshal(env.Data, &d); derr != nil {
			lastErr = firstErr(runErr, fmt.Errorf("herder %s: unreadable data: %w", what, derr))
			continue
		}
		switch d.Outcome {
		case "isolated_repo":
			if kind.refusalProvesNoLaunch(try) {
				return launchReply{failed: refusedOutcome(d.Executor, d.Matched)}, nil
			}
			return launchReply{}, fmt.Errorf("herder %s: isolated checkout refusal (executor %s, matched %s); restore the gateway configuration or reroute the call — the attempt stays open", what, d.Executor, d.Matched)
		case "checkout_mismatch":
			return launchReply{}, fmt.Errorf("herder %s: checkout mismatch (%s); the attempt stays open and resume refuses on the pin", what, d.Reason)
		case "request_conflict":
			// The payload herder hashed for this request ID no longer matches:
			// the script, prompt or options changed, or the ambient environment
			// drifted (a different CLAUDE_CONFIG_DIR when routes.toml pins no
			// claude profile). Non-retryable; the attempt stays open.
			return launchReply{}, fmt.Errorf("herder %s: request_conflict for %s: the replay payload changed (script, prompt, options, or ambient drift such as a different CLAUDE_CONFIG_DIR when no claude profile is pinned in routes.toml); the attempt stays open", what, id)
		case "checkout_busy":
			lastErr = fmt.Errorf("herder %s: checkout busy", what)
			continue
		}
		if kind.op == opDispatch {
			if d.RunID != "" {
				// A fresh launch names its run's attempt; a replay owns the
				// receipt run's first turn (turn 1) — any independent advance
				// is caught by the turn checks on wait, status and report.
				turn := d.Run.Attempt
				if d.Outcome == "replayed" {
					turn = 1
				}
				return launchReply{runID: d.RunID, replayed: d.Outcome == "replayed", turn: turn}, nil
			}
		} else if d.Run.ID != "" {
			turn, ok := d.Run.RequestAttempts[id]
			if !ok {
				return launchReply{}, fmt.Errorf("herder %s: the reply reserves no turn for request %s; the attempt stays open", what, id)
			}
			return launchReply{runID: d.Run.ID, turn: turn}, nil
		}
		lastErr = fmt.Errorf("herder %s: no run ID and no known outcome (error: %s)", what, env.Error)
		continue
	}
	return launchReply{}, fmt.Errorf("herder %s failed after %d retries: %w", what, maxRetries, lastErr)
}

func refusedOutcome(executor, matched string) *engine.Outcome {
	out := engine.Failed("", "", fmt.Sprintf("herder refused the launch on an isolated checkout (executor %s, matched %s)", executor, matched))
	out.NoLaunch = true
	return &out
}

func firstErr(a, b error) error {
	if a != nil {
		return a
	}
	return b
}

// exitCodeOf extracts a process exit code from a run error.
func exitCodeOf(err error) (int, bool) {
	var exitErr *exec.ExitError
	if errors.As(err, &exitErr) {
		return exitErr.ExitCode(), true
	}
	return 0, false
}

// rejectionText renders a refused reply's message: the envelope error, a
// data-carried message, or the raw output.
func rejectionText(env envelope, out []byte) string {
	if env.Error != "" {
		return env.Error
	}
	var m struct {
		Message string `json:"message"`
	}
	if json.Unmarshal(env.Data, &m) == nil && m.Message != "" {
		return m.Message
	}
	if s := strings.TrimSpace(string(out)); s != "" {
		return s
	}
	return "no error text"
}
