package main

import (
	"bytes"
	"encoding/json"
	"math"
	"os"
	"path/filepath"
	"time"

	"github.com/Shaance/drover/internal/engine"
	"github.com/Shaance/drover/internal/herder"
)

func (s *snapshot) projectCall(cs engine.CallState, events []engine.ProgressEvent, now time.Time, runID string, superseded bool, supersededBy int) *callView {
	c := &callView{
		Path: cs.Path, Key: cs.Key, Label: cs.Label, Phase: cs.Phase,
		Route:   routeView{cs.Route.Executor, cs.Route.Model, cs.Route.Effort},
		Attempt: cs.Attempt, Error: cs.Error, Superseded: superseded, supersededBy: supersededBy,
		Worktree: cs.Worktree,
		Kind:     cs.Kind, Verify: cs.Verify,
		baseSHA:   callBaseSHA(cs, ""),
		startedAt: cs.Dispatched, settled: cs.Settled,
	}
	if !cs.Dispatched.IsZero() {
		c.DispatchedAt = cs.Dispatched.UTC().Format(time.RFC3339Nano)
	}
	if !cs.Settled.IsZero() {
		c.SettledAt = cs.Settled.UTC().Format(time.RFC3339Nano)
	}
	switch {
	case cs.Status != "":
		// The wire strings of engine.Status and callState are identical, so an
		// unrecognized status keeps its own spelling and stays unclassified —
		// never silently rendered as an in-flight attempt.
		c.State = callState(cs.Status)
		c.HerderRunID = cs.RunRef
	case superseded:
		// An open superseded attempt reads as interrupted work; the
		// diagnostic line carries its request ID.
		c.State = stRunning
	default:
		c.State = stRunning
		for _, e := range events {
			if e.Key != cs.Key || e.Attempt != cs.Attempt {
				continue
			}
			switch e.Type {
			case engine.ProgressCorrecting:
				c.State = stCorrecting
				if e.RunRef != "" {
					c.HerderRunID = e.RunRef
				}
			case engine.ProgressLaunched:
				if e.RunRef != "" {
					c.HerderRunID = e.RunRef
				}
			case engine.ProgressStart, engine.ProgressPhase, engine.ProgressQueued, engine.ProgressPlan:
			}
		}
	}
	if c.State.isInFlight() || c.State == stUnresolved {
		c.reqID = herder.RequestID(runID, cs.Key, cs.Attempt)
	}
	c.StateLabel = c.State.label()
	c.ElapsedS = callElapsed(c, now)
	if c.State.isInFlight() {
		s.readActivity(c, now)
	}
	// Project the settle's reported spend; no usage leaves every field zero.
	if u := cs.Usage; u != nil {
		c.EffectiveModel = u.EffectiveModel
		if n, ok := u.TotalTokens(); ok {
			c.Tokens = &n
		}
		if f, ok := u.KnownCostUSD(); ok {
			c.CostUSD = &f
		}
		if c.Tokens == nil || c.CostUSD == nil {
			c.UsageUnknown = usageUnknownText(u)
		}
	}
	return c
}

// usageUnknownText names what a settle's usage does not report: the
// reporter's own reason when it gave one, else which spend kind is missing.
func usageUnknownText(u *engine.Usage) string {
	if u.UnknownReason != "" {
		return u.UnknownReason
	}
	_, tokOK := u.TotalTokens()
	_, usdOK := u.KnownCostUSD()
	switch {
	case !tokOK && !usdOK:
		return "tokens and cost not reported"
	case !tokOK:
		return "tokens not reported"
	default:
		return "cost not reported"
	}
}

// projectQueued builds the view of a call that only progress.jsonl knows.
func (s *snapshot) projectQueued(e engine.ProgressEvent, now time.Time) *callView {
	c := &callView{
		Path: e.Path, Key: e.Key, Label: e.Label, Phase: e.Phase,
		Route:      routeView{e.Route.Executor, e.Route.Model, e.Route.Effort},
		Attempt:    e.Attempt,
		State:      stQueued,
		StateLabel: stQueued.label(),
		WaitReason: e.Reason,
		startedAt:  e.Time,
	}
	c.ElapsedS = callElapsed(c, now)
	return c
}

// callElapsed is the call's duration: frozen at settle, counting up while
// open, from the queue time while queued.
func callElapsed(c *callView, now time.Time) float64 {
	start := c.startedAt
	if start.IsZero() {
		return 0
	}
	end := now
	if !c.settled.IsZero() && c.State.isSettled() {
		end = c.settled
	}
	return round1(end.Sub(start).Seconds())
}

// round1 rounds half away from zero to 0.1s and clamps negatives to 0, so
// clock skew never produces a negative duration.
func round1(f float64) float64 {
	if f <= 0 {
		return 0
	}
	return math.Round(f*10) / 10
}

// readActivity samples the herder event stream of an in-flight call: the
// last event kind and the stream's mtime, zero subprocesses. Claude runs
// record no stream; a codex/vibe run that has not written yet reads as no
// activity rather than as silence.
func (s *snapshot) readActivity(c *callView, now time.Time) {
	if s.herderDir == "" || c.HerderRunID == "" {
		return
	}
	if c.Route.Executor == "claude" {
		c.noStream = true
		return
	}
	path := filepath.Join(s.herderDir, "runs", c.HerderRunID, "events.jsonl")
	f, err := os.Open(path)
	if err != nil {
		return
	}
	defer f.Close()
	st, err := f.Stat()
	if err != nil || st.IsDir() {
		return
	}
	c.activityAt = st.ModTime()
	c.LastActivity = scanEventTail(f, st.Size())
	// QuietS is set whenever the mtime was read, even when a concurrent
	// shrink cut the tail scan short (io.EOF is not an early exit).
	q := round1(now.Sub(c.activityAt).Seconds())
	c.QuietS = &q
}

const (
	// eventTailCap bounds the backward tail scan of one events.jsonl.
	eventTailCap = 256 * 1024
)

// scanEventTail reads at most eventTailCap bytes from the end of f and returns
// the kind of the last line that parses as JSON with a non-empty eventKind. A
// line cut by the cap yields no kind rather than a truncated parse, and a
// shrunk file (size past EOF) reads only the bytes actually present.
func scanEventTail(f *os.File, size int64) string {
	if size <= 0 {
		return ""
	}
	off := max(int64(0), size-eventTailCap)
	buf := make([]byte, size-off)
	read, _ := f.ReadAt(buf, off)
	buf = buf[:read]
	lines := bytes.Split(buf, []byte{'\n'})
	if off > 0 {
		// The chunk starts mid-line, so its leading fragment is not a line.
		lines = lines[1:]
	}
	for i := len(lines) - 1; i >= 0; i-- {
		if kind := parseEventLine(lines[i]); kind != "" {
			return kind
		}
	}
	return ""
}

// parseEventLine returns the event kind of one line, "" when the line is
// empty, unparseable (torn or mid-line cut) or carries no kind.
func parseEventLine(ln []byte) string {
	ln = bytes.TrimSpace(ln)
	if len(ln) == 0 {
		return ""
	}
	var m map[string]any
	if json.Unmarshal(ln, &m) != nil {
		return ""
	}
	return eventKind(m)
}

// eventKind extracts a human-meaningful kind from one herder event line:
// codex nests the item, vibe puts the tool name in title.
func eventKind(m map[string]any) string {
	if item, ok := m["item"].(map[string]any); ok {
		for _, k := range []string{"name", "type"} {
			if s, ok := item[k].(string); ok && s != "" {
				return s
			}
		}
	}
	for _, k := range []string{"title", "type", "kind"} {
		if s, ok := m[k].(string); ok && s != "" {
			return s
		}
	}
	return ""
}

// countAndGroup fills counts, slots and the phase rollup from the headline
// calls (superseded attempts never count twice).
