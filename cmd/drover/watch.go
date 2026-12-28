package main

import (
	"fmt"
	"io"
	"os"
	"os/signal"
	"syscall"
	"time"
)

func watchStatus(runDir, runID string, interval time.Duration, all, jsonOut bool, stdout, stderr io.Writer) int {
	return watchStatusV(runDir, runID, interval, all, jsonOut, false, stdout, stderr)
}

func watchStatusV(runDir, runID string, interval time.Duration, all, jsonOut, verbose bool, stdout, stderr io.Writer) int {
	sig := make(chan os.Signal, 1)
	signal.Notify(sig, syscall.SIGINT)
	defer signal.Stop(sig)
	tty := isTTY(stdout) && !jsonOut
	var prevLines int
	first := true
	var s *snapshot
	lastPoll := time.Time{}

	// emit renders one frame; poll forces a fresh disk read, otherwise the
	// stored snapshot's time-derived fields are refreshed. It returns -1 to
	// keep watching, or the exit code to return.
	emit := func(now time.Time, poll bool) int {
		if poll || s == nil {
			var err error
			s, err = buildSnapshot(runDir, runID, now, false)
			if err != nil {
				fmt.Fprintf(stderr, "drover: %v\n", err)
				return 1
			}
			lastPoll = now
		} else {
			s.refresh(now)
		}
		if jsonOut {
			if err := writeJSON(stdout, s); err != nil {
				fmt.Fprintf(stderr, "drover: %v\n", err)
				return 1
			}
		} else if tty {
			opts := renderOpts{All: all, Watch: true, Compact: !verbose, Interval: interval}
			if f, ok := stdout.(*os.File); ok {
				opts.Width = termWidth(f)
			}
			out := renderText(s, opts, now)
			if f, ok := stdout.(*os.File); ok {
				out = boundFrame(out, termHeight(f)-1)
			}
			repaint(stdout, &prevLines, out)
		} else {
			out := renderText(s, renderOpts{All: all, Watch: true, Interval: interval}, now)
			if !first {
				fmt.Fprintf(stdout, "--- %s ---\n", now.Format("15:04:05"))
			}
			fmt.Fprint(stdout, out)
		}
		first = false
		if watchFinished(s) {
			return 0
		}
		return -1
	}

	// The first frame renders immediately: a finished run or a sub-second
	// --interval never waits for the first tick.
	if code := emit(time.Now(), true); code >= 0 {
		return code
	}

	// A TTY repaints every second so the elapsed clock moves, but disk is
	// re-polled only every interval; pipes and --json emit one fresh
	// snapshot per interval, never stale repeats on a faster clock.
	tick := interval
	if tty && tick > time.Second {
		tick = time.Second
	}
	ticker := time.NewTicker(tick)
	defer ticker.Stop()
	for {
		select {
		case <-sig:
			return 0
		case now := <-ticker.C:
			poll := !tty || now.Sub(lastPoll) >= interval
			if code := emit(now, poll); code >= 0 {
				return code
			}
		}
	}
}

// watchFinished reports that nothing more will change: the run recorded a
// final status, or the directory is crash debris without meta.json.
func watchFinished(s *snapshot) bool {
	return !s.hasMeta || s.Status != "running"
}
