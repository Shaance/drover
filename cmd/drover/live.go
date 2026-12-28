package main

import (
	"fmt"
	"io"
	"os"
	"sync"
	"time"
)

// liveView wraps stderr for drover run/resume. On a TTY it maintains an
// in-place progress block below the script's own lines (phase:, log:, print:
// and drover's own messages lift the block, print, and redraw it). Off a TTY
// it passes every line through verbatim and adds timestamped transition lines
// plus a 30s heartbeat while calls stay open, so a background pane sees
// liveness without ANSI garbage. All rendering goes through the same
// snapshot and renderer as drover status.
type liveView struct {
	mu       sync.Mutex
	w        io.Writer
	runDir   string
	runID    string
	tty      bool
	lines    int // block lines currently on screen
	closed   bool
	stop     chan struct{}
	done     chan struct{}
	inFlight func() []string

	seen      map[string]string // "key#attempt" -> last rendered state (plain mode)
	openSince time.Time         // first moment a call was open (heartbeat)
	lastBeat  time.Time
}

// newLiveView starts the view's ticker goroutine. inFlight is installed
// before the goroutine starts: assigning it afterwards would race with the
// tick's read under v.mu.
func newLiveView(w io.Writer, runDir, runID string, inFlight func() []string) *liveView {
	v := &liveView{
		w: w, runDir: runDir, runID: runID, tty: isTTY(w), inFlight: inFlight,
		stop: make(chan struct{}), done: make(chan struct{}),
		seen: map[string]string{},
	}
	go v.loop()
	return v
}

// Write lets script lines and drover's own messages through; on a TTY they
// land above the block instead of tearing it.
func (v *liveView) Write(p []byte) (int, error) {
	v.mu.Lock()
	defer v.mu.Unlock()
	if v.closed || !v.tty {
		return v.w.Write(p)
	}
	v.liftLocked()
	n, err := v.w.Write(p)
	v.drawLocked(time.Now())
	return n, err
}

func (v *liveView) loop() {
	defer close(v.done)
	tick := time.NewTicker(time.Second)
	defer tick.Stop()
	for {
		select {
		case <-v.stop:
			return
		case now := <-tick.C:
			v.mu.Lock()
			if v.closed {
				v.mu.Unlock()
				return
			}
			if v.tty {
				v.drawLocked(now)
			} else {
				v.plainTickLocked(now)
			}
			v.mu.Unlock()
		}
	}
}

// Close leaves one final, accurate frame on a TTY, flushes any unreported
// transitions in plain mode, and stops the ticker.
func (v *liveView) Close() {
	v.mu.Lock()
	if v.closed {
		v.mu.Unlock()
		return
	}
	v.closed = true
	close(v.stop)
	v.mu.Unlock()
	<-v.done
	v.mu.Lock()
	defer v.mu.Unlock()
	now := time.Now()
	if v.tty {
		if v.lines > 0 {
			v.liftLocked()
			if s, err := buildSnapshot(v.runDir, v.runID, now, true); err == nil {
				opts := renderOpts{Run: true, InFlight: v.inFlightIDs()}
				if f, ok := v.w.(*os.File); ok {
					opts.Width = termWidth(f)
				}
				fmt.Fprint(v.w, renderText(s, opts, now))
			}
			v.lines = 0
		}
		return
	}
	// Plain mode: report every transition the ticks did not observe, so a
	// call that dispatched and settled between two ticks still gets its
	// settled line.
	if s, err := buildSnapshot(v.runDir, v.runID, now, true); err == nil {
		v.emitTransitionsLocked(s, now)
	}
}

func (v *liveView) inFlightIDs() []string {
	if v.inFlight == nil {
		return nil
	}
	return v.inFlight()
}

// liftLocked moves the cursor above the block and clears it.
func (v *liveView) liftLocked() {
	if v.lines > 0 {
		fmt.Fprintf(v.w, "\x1b[%dA\x1b[J", v.lines)
		v.lines = 0
	}
}

// drawLocked repaints the block in place, bounded to the terminal height and
// width so no line wraps and breaks the cursor-up accounting.
func (v *liveView) drawLocked(now time.Time) {
	s, err := buildSnapshot(v.runDir, v.runID, now, true)
	if err != nil {
		return // keep the last good frame; the next tick retries
	}
	opts := renderOpts{Run: true, Watch: true, InFlight: v.inFlightIDs()}
	if f, ok := v.w.(*os.File); ok {
		opts.Width = termWidth(f)
	}
	out := renderText(s, opts, now)
	if f, ok := v.w.(*os.File); ok {
		out = boundFrame(out, termHeight(f)-1)
	}
	repaint(v.w, &v.lines, out)
}

// plainTickLocked emits timestamped transition lines for state changes and a
// heartbeat every 30s while calls stay open. Fast runs never reach the first
// tick, so tests and pipes see no extra noise.
func (v *liveView) plainTickLocked(now time.Time) {
	s, err := buildSnapshot(v.runDir, v.runID, now, true)
	if err != nil {
		return
	}
	v.emitTransitionsLocked(s, now)
	open := 0
	var oldest *callView
	for _, c := range s.Calls {
		if c.Superseded {
			continue
		}
		if c.State == stRunning || c.State == stCorrecting || c.State == stQueued {
			open++
			if oldest == nil || c.ElapsedS > oldest.ElapsedS {
				oldest = c
			}
		}
	}
	if open == 0 {
		v.openSince = time.Time{}
		return
	}
	if v.openSince.IsZero() {
		v.openSince = now
		return
	}
	if now.Sub(v.openSince) >= 30*time.Second && now.Sub(v.lastBeat) >= 30*time.Second {
		v.lastBeat = now
		fmt.Fprintf(v.w, "%s … %d call(s) still open (oldest %s %s)\n",
			now.Format("15:04:05"), open, oldest.Path, ageString(secs(oldest.ElapsedS)))
	}
}

// seenKey keys the plain-mode seen map on (key, attempt): a resumed retry of
// the same key is a new attempt and must emit its own dispatched/settled
// transitions instead of being suppressed as an unchanged state.
func seenKey(c *callView) string { return fmt.Sprintf("%s#%d", c.Key, c.Attempt) }

// emitTransitionsLocked prints one timestamped line per call whose state
// changed since the last report.
func (v *liveView) emitTransitionsLocked(s *snapshot, now time.Time) {
	ts := now.Format("15:04:05")
	for _, c := range s.Calls {
		if c.Superseded {
			continue
		}
		prev, ok := v.seen[seenKey(c)]
		if ok && prev == c.State {
			continue
		}
		v.seen[seenKey(c)] = c.State
		var line string
		switch c.State {
		case stRunning:
			line = fmt.Sprintf("%s ● %s dispatched (attempt %d)", ts, c.Path, c.Attempt)
		case stCorrecting:
			line = fmt.Sprintf("%s ◐ %s correcting (attempt %d)", ts, c.Path, c.Attempt)
		case stOK:
			line = fmt.Sprintf("%s ✓ %s ok %s", ts, c.Path, ageString(secs(c.ElapsedS)))
		case stSchemaNull:
			line = fmt.Sprintf("%s ◌ %s null after retry %s", ts, c.Path, ageString(secs(c.ElapsedS)))
		case stFailed:
			line = fmt.Sprintf("%s ✗ %s failed %s", ts, c.Path, ageString(secs(c.ElapsedS)))
		case stVerifyFailed:
			line = fmt.Sprintf("%s ✗ %s verify failed (terminal) %s", ts, c.Path, ageString(secs(c.ElapsedS)))
		case stUnresolved:
			line = fmt.Sprintf("%s ! %s needs check (interrupted launch); not auto-retried on resume", ts, c.Path)
		default:
			continue // queued: too noisy to log every wait
		}
		if c.HerderRunID != "" && (c.State == stOK || c.State == stSchemaNull || c.State == stFailed || c.State == stVerifyFailed) {
			line += " (herder run " + c.HerderRunID + ")"
		}
		fmt.Fprintln(v.w, line)
	}
}
