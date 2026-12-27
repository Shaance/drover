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
	sig := make(chan os.Signal, 1)
	signal.Notify(sig, syscall.SIGINT)
	defer signal.Stop(sig)
	tty := isTTY(stdout) && !jsonOut
	var prevLines int
	first := true
	var s *snapshot
	lastPoll := time.Time{}
	tick := time.NewTicker(time.Second)
	defer tick.Stop()
	for {
		select {
		case <-sig:
			return 0
		case now := <-tick.C:
			if s == nil || now.Sub(lastPoll) >= interval {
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
				out := renderText(s, renderOpts{All: all, Watch: true, Interval: interval}, now)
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
		}
	}
}

// watchFinished reports that nothing more will change: the run recorded a
// final status, or the directory is crash debris without meta.json.
func watchFinished(s *snapshot) bool {
	return !s.hasMeta || s.Status != "running"
}
