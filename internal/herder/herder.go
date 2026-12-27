// Package herder is drover's herder backend: engine.Executor over the herder
// JSON CLI with the design's process classes, SIGINT shield and checkout pin.
package herder

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"sync"
	"time"

	"github.com/Shaance/drover/internal/engine"
)

type Config struct {
	Bin          string                      // absolute herder path, symlinks not resolved
	Repo         string                      // canonical checkout under review
	StateDir     string                      // recorded absolute herder state root; every command runs with HERDER_STATE_DIR set to it
	RunID        string                      // drover run ID
	RunDir       string                      // drover run directory; briefs/ lives under it
	ExpectedHead string                      // pinned HEAD for --expected-head
	Deadline     time.Duration               // per call, counted from Call.DispatchedAt
	CheckPin     func(context.Context) error // returns nil while the checkout matches the pin
}

type Backend struct {
	cfg Config

	mu       sync.Mutex
	inflight map[string]bool // herder run IDs dispatched and not yet settled
}

var _ engine.Executor = (*Backend)(nil)

func New(cfg Config) *Backend {
	return &Backend{cfg: cfg, inflight: map[string]bool{}}
}

// RequestID is "drover:<run id>:<key>:<attempt>"; the corrective resume
// appends "/fix".
func RequestID(runID, key string, attempt int) string {
	return fmt.Sprintf("drover:%s:%s:%d", runID, key, attempt)
}

// requestID builds the call's request ID with the suffix, enforcing herder's byte limit.
func (b *Backend) requestID(call engine.Call, suffix string) (string, error) {
	id := RequestID(b.cfg.RunID, call.Key, call.Attempt) + suffix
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

func (b *Backend) checkPin(ctx context.Context) error {
	if b.cfg.CheckPin == nil {
		return nil
	}
	if err := b.cfg.CheckPin(ctx); err != nil {
		return fmt.Errorf("checkout pin: %w", err)
	}
	return nil
}

// maxRetries bounds retries under the same request ID.
const maxRetries = 3

func (b *Backend) Run(ctx context.Context, call engine.Call) (engine.Outcome, error) {
	// A turn-1 record means the corrective resume may already have been sent
	// (it is written before the send): saved bytes win, and herder's report
	// returns only the latest turn.
	rec, ok, err := b.readTurn1(call)
	if err != nil {
		return engine.Outcome{}, err
	}
	if ok {
		return engine.Outcome{Status: engine.StatusOK, Text: rec.Text, RunRef: rec.RunRef}, nil
	}
	briefPath, err := b.writeBrief(call)
	if err != nil {
		return engine.Outcome{}, err
	}
	id, err := b.requestID(call, "")
	if err != nil {
		return engine.Outcome{}, err
	}
	args := []string{"--json", "dispatch", "--mode", "review",
		"--repo", b.cfg.Repo, "--brief", briefPath,
		"--executor", call.Route.Executor, "--model", call.Route.Model,
		"--request-id", id, "--expected-head", b.cfg.ExpectedHead}
	if call.Route.Effort != "" {
		args = append(args, "--effort", call.Route.Effort)
	}
	if call.Route.Profile != "" {
		args = append(args, "--profile", call.Route.Profile)
	}
	if call.Options.Label != "" {
		args = append(args, "--name", call.Options.Label)
	}
	launch, err := b.sendLaunch(ctx, launchKind{op: "dispatch", requestID: id, refusalProvesNoLaunch: !call.Reattached}, args)
	if err != nil {
		return engine.Outcome{}, err
	}
	if launch.failed != nil {
		return *launch.failed, nil
	}
	b.register(launch.runID)
	out, err := b.waitSettled(ctx, launch.runID, b.remaining(call), launch.replayed, launch.turn, call.Options.Schema != nil)
	if err != nil {
		// The attempt stays open; the possibly-live run stays registered.
		return engine.Outcome{}, err
	}
	b.unregister(launch.runID)
	return out, nil
}

func (b *Backend) Correct(ctx context.Context, call engine.Call, prev engine.Outcome, problem string) (engine.Outcome, error) {
	if err := b.writeTurn1(call, prev); err != nil {
		return engine.Outcome{}, err
	}
	fixPath, err := b.writeDelta(call, problem)
	if err != nil {
		return engine.Outcome{}, err
	}
	id, err := b.requestID(call, "/fix")
	if err != nil {
		return engine.Outcome{}, err
	}
	// Register the known run before the send so an interrupt during the
	// resume still lists it.
	b.register(prev.RunRef)
	args := []string{"--json", "resume", prev.RunRef, "--brief", fixPath, "--request-id", id}
	launch, err := b.sendLaunch(ctx, launchKind{op: "resume", requestID: id, refusalProvesNoLaunch: true}, args)
	if err != nil {
		return engine.Outcome{}, err
	}
	if launch.failed != nil {
		b.unregister(prev.RunRef)
		return *launch.failed, nil
	}
	out, err := b.waitSettled(ctx, launch.runID, 10*time.Minute, false, launch.turn, call.Options.Schema != nil)
	if err != nil {
		return engine.Outcome{}, err
	}
	b.unregister(launch.runID)
	return out, nil
}

// launchKind is one keyed launch: the op, its request ID, and whether an
// isolated_repo refusal proves no launch happened. A fresh dispatch's proves
// it on the first try only (admission is checked before the receipt), a
// re-attached dispatch's or a dispatch retry's proves nothing; a keyed
// resume's proves no turn was reserved on every try (the reservation is
// looked up before admission), so Correct passes true and a resume refusal
// settles failed whenever it happens.
type launchKind struct {
	op                    string
	requestID             string
	refusalProvesNoLaunch bool
}

type launchReply struct {
	runID    string
	replayed bool
	turn     int
	failed   *engine.Outcome
}

// sendLaunch sends one keyed launch, retrying transient refusals and unknown
// outcomes under the same request ID; the pin and context are checked before
// every invocation. Refusals are classified before the run ID (checkout_busy
// can carry one). A resume's turn is its request ID's reservation in
// data.run.request_attempts; a missing reservation is a Go error before any
// wait or stop.
func (b *Backend) sendLaunch(ctx context.Context, kind launchKind, args []string) (launchReply, error) {
	what := kind.op
	id := kind.requestID
	var lastErr error
	for try := 0; try <= maxRetries; try++ {
		if err := b.checkPin(ctx); err != nil {
			return launchReply{}, err
		}
		out, runErr := b.run(ctx, mutatorBound, args...)
		if ctx.Err() != nil {
			b.registerFromEnvelope(out)
			return launchReply{}, ctx.Err()
		}
		env, perr := parseEnvelope(out)
		if perr != nil {
			lastErr = firstErr(runErr, perr)
			continue
		}
		var d launchData
		if derr := json.Unmarshal(env.Data, &d); derr != nil {
			lastErr = firstErr(runErr, fmt.Errorf("herder %s: unreadable data: %w", what, derr))
			continue
		}
		switch d.Outcome {
		case "isolated_repo":
			// A resume refusal proves no turn was reserved on every try; a
			// dispatch refusal proves no launch only on a fresh first try.
			if kind.refusalProvesNoLaunch && (try == 0 || kind.op == "resume") {
				return launchReply{failed: refusedOutcome(d.Executor, d.Matched)}, nil
			}
			return launchReply{}, fmt.Errorf("herder %s: isolated checkout refusal (executor %s, matched %s); restore the gateway configuration or reroute the call — the attempt stays open", what, d.Executor, d.Matched)
		case "checkout_mismatch":
			return launchReply{}, fmt.Errorf("herder %s: checkout mismatch (%s); the attempt stays open and resume refuses on the pin", what, d.Reason)
		case "request_conflict":
			return launchReply{}, fmt.Errorf("herder %s: request_conflict for %s: replay bytes differ, a determinism bug", what, id)
		case "checkout_busy":
			lastErr = fmt.Errorf("herder %s: checkout busy", what)
			continue
		}
		if what == "dispatch" {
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
		lastErr = fmt.Errorf("herder %s: no run ID and no known outcome (error: %s)", what, env.errText())
		continue
	}
	return launchReply{}, fmt.Errorf("herder %s failed after %d retries: %w", what, maxRetries, lastErr)
}

func refusedOutcome(executor, matched string) *engine.Outcome {
	return &engine.Outcome{
		Status: engine.StatusFailed,
		Error:  fmt.Sprintf("herder refused the launch on an isolated checkout (executor %s, matched %s)", executor, matched),
	}
}

func firstErr(a, b error) error {
	if a != nil {
		return a
	}
	return b
}
