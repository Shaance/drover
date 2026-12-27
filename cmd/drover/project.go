package main

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/Shaance/drover/internal/engine"
	"github.com/Shaance/drover/internal/herder"
)

func (s *snapshot) projectCall(cs engine.CallState, events []engine.ProgressEvent, now time.Time, runID string, superseded bool, supersededBy int) *callView {
	c := &callView{
		Path: cs.Path, Key: cs.Key, Label: cs.Label, Phase: cs.Phase,
		Route:   routeView{cs.Route.Executor, cs.Route.Model, cs.Route.Effort},
		Attempt: cs.Attempt, Error: cs.Error, Superseded: superseded, supersededBy: supersededBy,
		Worktree:   cs.Worktree,
		dispatched: cs.Dispatched, settled: cs.Settled,
	}
	if !cs.Dispatched.IsZero() {
		c.DispatchedAt = cs.Dispatched.UTC().Format(time.RFC3339Nano)
	}
	if !cs.Settled.IsZero() {
		c.SettledAt = cs.Settled.UTC().Format(time.RFC3339Nano)
	}
	switch {
	case cs.Status != "":
		c.State = string(cs.Status)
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
			case "correcting":
				c.State = stCorrecting
				if e.RunRef != "" {
					c.HerderRunID = e.RunRef
				}
			case "launched":
				if e.RunRef != "" {
					c.HerderRunID = e.RunRef
				}
			}
		}
	}
	if c.State == stRunning || c.State == stCorrecting || c.State == stUnresolved {
		c.reqID = herder.RequestID(runID, cs.Key, cs.Attempt)
	}
	c.StateLabel = stateLabel(c.State)
	c.ElapsedS = callElapsed(c, now)
	if c.State == stRunning || c.State == stCorrecting {
		s.readActivity(c, now)
	}
	return c
}

// projectQueued builds the view of a call that only progress.jsonl knows.
func (s *snapshot) projectQueued(e engine.ProgressEvent, now time.Time) *callView {
	c := &callView{
		Path: e.Path, Key: e.Key, Label: e.Label, Phase: e.Phase,
		Attempt: e.Attempt, State: stQueued, StateLabel: stateLabel(stQueued),
	}
	if e.Route != nil {
		c.Route = routeView{e.Route.Executor, e.Route.Model, e.Route.Effort}
	}
	if t, err := time.Parse(time.RFC3339Nano, e.Time); err == nil {
		c.queuedAt = t
	}
	c.ElapsedS = callElapsed(c, now)
	return c
}

// callElapsed is the call's duration: frozen at settle, counting up while
// open, from the queue time while queued.
func callElapsed(c *callView, now time.Time) float64 {
	start := c.dispatched
	if c.State == stQueued {
		start = c.queuedAt
	}
	if start.IsZero() {
		return 0
	}
	end := now
	if !c.settled.IsZero() && c.State != stQueued && c.State != stRunning && c.State != stCorrecting {
		end = c.settled
	}
	return round1(end.Sub(start).Seconds())
}

func round1(f float64) float64 { return float64(int(f*10+0.5)) / 10 }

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
		c.noActivity = true
		return
	}
	defer f.Close()
	st, err := f.Stat()
	if err != nil {
		c.noActivity = true
		return
	}
	c.activityAt = st.ModTime()
	const tail = 16 * 1024
	off := st.Size() - tail
	if off < 0 {
		off = 0
	}
	buf := make([]byte, st.Size()-off)
	if _, err := f.ReadAt(buf, off); err != nil {
		return
	}
	for _, ln := range strings.Split(string(buf), "\n") {
		ln = strings.TrimSpace(ln)
		if ln == "" {
			continue
		}
		var m map[string]any
		if json.Unmarshal([]byte(ln), &m) != nil {
			continue
		}
		if kind := eventKind(m); kind != "" {
			c.LastActivity = kind
		}
	}
	if !c.activityAt.IsZero() {
		q := round1(now.Sub(c.activityAt).Seconds())
		c.QuietS = &q
	}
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
