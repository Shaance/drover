package main

import (
	"fmt"
	"io"
	"os"
	"time"

	"github.com/Shaance/drover/internal/engine"
)

// stallAfter is how long a live run may go without a settlement before status
// prints a stall line.
const stallAfter = 20 * time.Minute

// cmdStatus prints one read-only frame of the run: the shared snapshot
// rendered as text or --json, optionally followed live with --watch. Nothing
// here writes to the run directory.
func cmdStatus(args []string, stdout, stderr io.Writer) int {
	if helpRequested(args, []string{"interval"}) {
		usageStatus(stdout)
		return 0
	}
	// -w is the shorthand for --watch; parseFlags only knows --flags. Copy
	// args: the caller's slice must not be mutated.
	argv := make([]string, len(args))
	for i, a := range args {
		if a == "-w" {
			argv[i] = "--watch"
		} else {
			argv[i] = a
		}
	}
	pos, vals, err := parseFlags(argv, []string{"interval"}, nil, []string{"watch", "all", "json"})
	if err != nil {
		fmt.Fprintf(stderr, "drover: %v\n", err)
		return 2
	}
	if len(pos) != 1 {
		fmt.Fprintln(stderr, "drover status: want exactly one run ID")
		return 2
	}
	runID := pos[0]
	stateDir, err := stateDir()
	if err != nil {
		fmt.Fprintf(stderr, "drover: %v\n", err)
		return 2
	}
	runDir := runDirPath(stateDir, runID)
	if _, err := os.Stat(runDir); err != nil {
		fmt.Fprintf(stderr, "drover: no such run %s\n", runID)
		return 2
	}
	interval := 2 * time.Second
	if v := first(vals, "interval"); v != "" {
		d, err := time.ParseDuration(v)
		if err != nil || d <= 0 {
			fmt.Fprintf(stderr, "drover: bad --interval %q\n", v)
			return 2
		}
		interval = d
	}
	watch := first(vals, "watch") == "true"
	all := first(vals, "all") == "true"
	jsonOut := first(vals, "json") == "true"
	if watch {
		return watchStatus(runDir, runID, interval, all, jsonOut, stdout, stderr)
	}
	s, err := buildSnapshot(runDir, runID, time.Now(), false)
	if err != nil {
		fmt.Fprintf(stderr, "drover: %v\n", err)
		return 1
	}
	if jsonOut {
		if err := writeJSON(stdout, s); err != nil {
			fmt.Fprintf(stderr, "drover: %v\n", err)
			return 1
		}
		return 0
	}
	fmt.Fprint(stdout, renderText(s, renderOpts{All: all}, time.Now()))
	return 0
}

// laterAttempt reports whether a is the more recent attempt than b: by
// activity time (settle for a settled call, dispatch for an open one), then
// attempt number, then key. An open attempt orders by its dispatch even when
// its key settled an earlier attempt: Settled keeps that older settle for the
// stall clock, not for headline order.
func laterAttempt(a, b engine.CallState) bool {
	act := a.Dispatched
	if a.Status != "" {
		act = a.Settled
	}
	bct := b.Dispatched
	if b.Status != "" {
		bct = b.Settled
	}
	if !act.Equal(bct) {
		return act.After(bct)
	}
	if a.Attempt != b.Attempt {
		return a.Attempt > b.Attempt
	}
	return a.Key > b.Key
}

// ageString renders a duration as a compact human age.
func ageString(d time.Duration) string {
	if d < 0 {
		d = 0
	}
	switch {
	case d < time.Minute:
		return fmt.Sprintf("%ds", int(d.Seconds()))
	case d < time.Hour:
		return fmt.Sprintf("%dm%ds", int(d.Minutes()), int(d.Seconds())%60)
	default:
		return fmt.Sprintf("%dh%dm", int(d.Hours()), int(d.Minutes())%60)
	}
}
