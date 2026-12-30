package main

import (
	"fmt"
	"io"
	"os"
	"os/signal"
	"path/filepath"
	"syscall"
	"time"
)

func watchStatus(runDir, runID string, interval time.Duration, all, jsonOut bool, stdout, stderr io.Writer) int {
	return watchStatusV(runDir, runID, interval, all, jsonOut, false, false, stdout, stderr)
}

func watchStatusV(runDir, runID string, interval time.Duration, all, jsonOut, verbose, compact bool, stdout, stderr io.Writer) int {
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
			// Piped stdout keeps the legacy lossless view unless --compact
			// asked for the compact one; --verbose always wins over it.
			out := renderText(s, renderOpts{All: all, Watch: true, Compact: compact && !verbose, Interval: interval}, now)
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

// watchWaitForRun handles "drover status -w" with zero live runs: it prints a
// waiting line and polls every interval until a run starts, then transitions
// into the multi-run watch. Ctrl-C exits cleanly with code 0.
func watchWaitForRun(stateDir, repoFilter string, interval time.Duration, all, verbose, compact bool, stdout, stderr io.Writer) int {
	sig := make(chan os.Signal, 1)
	signal.Notify(sig, syscall.SIGINT)
	defer signal.Stop(sig)
	fmt.Fprintf(stdout, "no live runs — waiting for next run...\n")
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for {
		select {
		case <-sig:
			return 0
		case <-ticker.C:
			live, err := scanLiveRuns(stateDir, repoFilter)
			if err != nil {
				fmt.Fprintf(stderr, "drover: %v\n", err)
				return 2
			}
			if len(live) > 0 {
				return watchMultiRun(stateDir, repoFilter, live, interval, all, verbose, compact, stdout, stderr)
			}
		}
	}
}

// watchMultiRun live-watches every active run stacked together, repainting
// every interval. New live runs are auto-added; runs that finish during the
// watch stay visible with their final status until all settle or Ctrl-C.
// initial seeds the tracked set with the caller's discovered live runs, so
// a run finishing before the first tick still settles on terminal metadata.
func watchMultiRun(stateDir, repoFilter string, initial []runRow, interval time.Duration, all, verbose, compact bool, stdout, stderr io.Writer) int {
	sig := make(chan os.Signal, 1)
	signal.Notify(sig, syscall.SIGINT)
	defer signal.Stop(sig)
	tty := isTTY(stdout)
	var prevLines int
	// settled tracks every run seen during the watch, including finished
	// ones, so they stay visible until the end. A run counts as settled
	// ONLY on terminal metadata (meta.json present, status != "running"):
	// a transient snapshot error or orphaned lock release never settles it.
	settled := map[string]bool{}
	repoOf := map[string]string{}
	var order []string
	seed := func(rows []runRow) {
		for _, r := range rows {
			if _, ok := settled[r.RunID]; !ok {
				settled[r.RunID] = false
				repoOf[r.RunID] = r.Repo
				order = append(order, r.RunID)
			} else if settled[r.RunID] {
				// Resumed while still tracked: mark active again.
				settled[r.RunID] = false
			}
		}
	}
	seed(initial)

	emit := func(now time.Time) int {
		live, err := scanLiveRuns(stateDir, repoFilter)
		if err != nil {
			fmt.Fprintf(stderr, "drover: %v\n", err)
			return 2
		}
		seed(live)
		// Build snapshots for all tracked runs; finished ones keep their
		// final frame visible.
		var b []string
		active := 0
		for _, id := range order {
			s, err := buildSnapshot(runDirPath(stateDir, id), id, now, false)
			if err != nil {
				if !settled[id] {
					active++ // transient read error: still active, not settled
				}
				continue
			}
			if s.hasMeta && s.Status != "running" {
				settled[id] = true
			}
			if !settled[id] {
				active++
			}
			// A TTY defaults to the compact view; --compact forces it on a
			// pipe too, and --verbose always wins.
			block := renderText(s, renderOpts{All: all, Watch: true, Compact: (tty || compact) && !verbose, Interval: interval}, now)
			b = append(b, fmt.Sprintf("── %s (%s) ──\n%s", id, filepath.Base(repoOf[id]), block))
		}
		var out string
		code := -1
		if active == 0 && len(order) > 0 {
			// All tracked runs have settled: print the final frame once and exit.
			out = "all runs settled\n" + joinBlocks(b)
			code = 0
		} else {
			header := fmt.Sprintf("%d live runs", active)
			if active == 1 {
				header = "1 live run"
			}
			out = header + "\n" + joinBlocks(b)
		}
		if tty {
			// Truncate to the terminal width and clamp the frame height so
			// the cursor-up repaint accounting never drifts on wrapped or
			// tall frames, exactly like the single-run watch.
			if f, ok := stdout.(*os.File); ok {
				out = truncateLines(out, termWidth(f))
				out = boundFrame(out, termHeight(f)-1)
			}
			repaint(stdout, &prevLines, out)
		} else {
			fmt.Fprint(stdout, out)
		}
		return code
	}

	if code := emit(time.Now()); code >= 0 {
		return code
	}
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for {
		select {
		case <-sig:
			return 0
		case now := <-ticker.C:
			if code := emit(now); code >= 0 {
				return code
			}
		}
	}
}

// joinBlocks concatenates rendered run blocks with a blank line between them.
func joinBlocks(blocks []string) string {
	out := ""
	for i, b := range blocks {
		if i > 0 {
			out += "\n"
		}
		out += b
	}
	return out
}
