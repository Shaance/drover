package main

import (
	"bytes"
	"encoding/json"
	"io"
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
		c.State = callStateFromStatus(cs.Status)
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

// callStateFromStatus maps a settled engine status to its callState. Open
// attempts (empty status) never reach this function; the caller sets
// stRunning/stCorrecting directly.
func callStateFromStatus(st engine.Status) callState {
	switch st {
	case engine.StatusOK:
		return stOK
	case engine.StatusSchemaNull:
		return stSchemaNull
	case engine.StatusFailed:
		return stFailed
	case engine.StatusVerifyFailed:
		return stVerifyFailed
	case engine.StatusUnresolved:
		return stUnresolved
	}
	return stRunning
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
	// eventTailCap bounds the backward tail scan of one events.jsonl;
	// eventTailChunk is the read granularity.
	eventTailCap   = 256 * 1024
	eventTailChunk = 8 * 1024
)

// scanEventTail reads backwards from EOF in bounded chunks, at most
// eventTailCap bytes total, and returns the kind of the last complete line
// that parses as JSON with a non-empty eventKind. A line that does not fit
// the remaining budget is skipped whole, never cut mid-line; a single line
// larger than the cap yields no kind rather than a truncated parse. io.EOF
// from a concurrent shrink ends the scan with the bytes read so far.
//
// Chunks are kept as read (descending offsets) and a segment's bytes are
// assembled only when that segment is parsed, so the scan is linear in the
// bytes read: newline offsets are tracked absolutely, each complete segment
// is parsed at most once from the EOF side leftward, and nothing is
// re-copied or re-scanned.
func scanEventTail(f *os.File, size int64) string {
	if size <= 0 {
		return ""
	}
	type chunk struct {
		off  int64
		data []byte
	}
	var chunks []chunk // descending offsets, together covering [off, actualEnd)
	var bounds []int64 // absolute offsets of '\n' inside the coverage, descending
	off := size
	tried := 0 // rightmost complete segments already rejected
	total := int64(0)
	var actualEnd int64 // highest byte offset actually read, clamped on shrink
	var scratch []byte
	// assemble copies [L, R) out of the chunks into scratch.
	assemble := func(L, R int64) []byte {
		need := int(R - L)
		if cap(scratch) < need {
			scratch = make([]byte, need)
		}
		scratch = scratch[:need]
		pos := L
		for i := len(chunks) - 1; i >= 0 && pos < R; i-- {
			c := chunks[i]
			cs, ce := c.off, c.off+int64(len(c.data))
			if ce <= pos {
				continue
			}
			if cs >= R {
				break
			}
			from := pos
			if from < cs {
				from = cs
			}
			to := R
			if to > ce {
				to = ce
			}
			copy(scratch[from-L:to-L], c.data[from-cs:to-cs])
			pos = to
		}
		return scratch
	}
	for off > 0 && total < eventTailCap {
		n := int64(eventTailChunk)
		if off < n {
			n = off
		}
		off -= n
		data := make([]byte, n)
		read, err := f.ReadAt(data, off)
		if read > 0 {
			data = data[:read]
			total += int64(read)
			if end := off + int64(read); end > actualEnd {
				actualEnd = end
			}
			// New offsets are smaller than all recorded ones (we read
			// backwards), so they append to keep bounds descending.
			for i := len(data) - 1; i >= 0; i-- {
				if data[i] == '\n' {
					bounds = append(bounds, off+int64(i))
				}
			}
			chunks = append(chunks, chunk{off, data})
		}
		if err != nil && err != io.EOF {
			break // real read error: scan what we have
		}
		if len(chunks) == 0 {
			break // nothing read yet: a concurrent shrink moved EOF past us
		}
		// Try complete segments from the EOF side leftward. Segment j is
		// bounded right by R_j and left by L_j; the leftmost segment
		// (L == off) is cut mid-line unless off == 0 and is skipped.
		for j := tried; ; j++ {
			if j > len(bounds) {
				break
			}
			var L, R int64
			if j == 0 {
				// The rightmost segment ends at the highest byte actually
				// read, never at the stale size: a concurrent shrink must
				// not zero-pad unread bytes past EOF into the parse.
				R = actualEnd
				if len(bounds) == 0 {
					L = off
				} else {
					L = bounds[0] + 1
				}
			} else {
				R = bounds[j-1]
				if j == len(bounds) {
					L = off
				} else {
					L = bounds[j] + 1
				}
			}
			if L == off && off > 0 {
				break // cut mid-line: wait for its start in a later chunk
			}
			if kind := parseEventLine(assemble(L, R)); kind != "" {
				return kind
			}
			tried = j + 1
		}
		if err == io.EOF || int64(read) < n {
			break // concurrent shrink: no reliable bytes behind us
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
