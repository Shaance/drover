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
	quiet    bool
	lines    int // block lines currently on screen
	closed   bool
	stop     chan struct{}
	done     chan struct{}
	inFlight func() []string

	seen      map[string]callState // "key#attempt" -> last rendered state (plain mode)
	openSince time.Time            // first moment a call was open (heartbeat)
	lastBeat  time.Time
}

// liveOpts selects the non-default stderr progress modes of drover run.
type liveOpts struct {
	Plain bool // force the non-ANSI line view even on a TTY (--plain)
	Quiet bool // suppress all progress while the run executes (--quiet)
}

// liveTTY reports whether the view draws ANSI frames in place. --plain forces
// the line-oriented mode on a TTY; a dumb terminal (TERM=dumb) already reads
// as non-TTY through isTTY, so both routes never emit cursor-movement codes.
func liveTTY(w io.Writer, plain bool) bool { return !plain && isTTY(w) }

// newLiveView starts the view's ticker goroutine. inFlight is installed
// before the goroutine starts: assigning it afterwards would race with the
// tick's read under v.mu.
func newLiveView(w io.Writer, runDir, runID string, inFlight func() []string, opts liveOpts) *liveView {
	v := &liveView{
		w: w, runDir: runDir, runID: runID, tty: liveTTY(w, opts.Plain), quiet: opts.Quiet, inFlight: inFlight,
		stop: make(chan struct{}), done: make(chan struct{}),
		seen: map[string]callState{},
	}
	go v.loop()
	return v
}

// Write lets script lines and drover's own messages through; on a TTY they
// land above the block instead of tearing it. A quiet view drops progress:
// error and exit lines reach stderr through errWriter, never through Write.
func (v *liveView) Write(p []byte) (int, error) {
	v.mu.Lock()
	defer v.mu.Unlock()
	if v.quiet {
		return len(p), nil
	}
	if v.closed || !v.tty {
		return v.w.Write(p)
	}
	v.liftLocked()
	n, err := v.w.Write(p)
	v.drawLocked(time.Now())
	return n, err
}

// errWriter is the stderr writer for error and exit-summary lines. They must
// always print, so a quiet view hands back the underlying writer directly;
// otherwise they ride the view so a TTY lifts its block before printing.
func (v *liveView) errWriter() io.Writer {
	if v.quiet {
		return v.w
	}
	return v
}

func (v *liveView) loop() {
	defer close(v.done)
	if v.quiet {
		return // nothing is ever drawn or emitted
	}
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
	if v.quiet {
		return
	}
	now := time.Now()
	if v.tty {
		if v.lines > 0 {
			v.liftLocked()
			if s, err := buildSnapshot(v.runDir, v.runID, now, true); err == nil {
				opts := renderOpts{Run: true, Compact: true, InFlight: v.inFlightIDs()}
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
	opts := renderOpts{Run: true, Watch: true, Compact: true, InFlight: v.inFlightIDs()}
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
		if c.State.isOpen() {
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
		// The label gloss is a strictly additive suffix after the legacy
		// "(oldest <path> <age>)" text, which stays an exact prefix.
		fmt.Fprintf(v.w, "%s … %d call(s) still open (oldest %s %s)%s\n",
			now.Format("15:04:05"), open, oldest.Path, ageString(secs(oldest.ElapsedS)), callLabelGloss(oldest))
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
		gloss := true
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
			gloss = false // matches renderCall: the unresolved row carries no label gloss
		case stQueued:
			continue // too noisy to log every wait
		}
		if c.HerderRunID != "" && (c.State == stOK || c.State == stSchemaNull || c.State == stFailed || c.State == stVerifyFailed) {
			line += " (herder run " + c.HerderRunID + ")"
		}
		if gloss {
			// The label gloss is a strictly additive trailing suffix: the
			// legacy line (herder run ref included) stays an exact prefix,
			// matching renderCall in render.go.
			line += callLabelGloss(c)
		}
		fmt.Fprintln(v.w, line)
	}
}
