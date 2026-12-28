package main

import (
	"errors"
	"fmt"
	"io"
	"time"

	"github.com/Shaance/drover/internal/engine"
)

// stallAfter is how long a live run may go without a settlement before status
// prints a stall line.
const stallAfter = 20 * time.Minute

// cmdStatus prints one read-only frame of the run: the shared snapshot
// rendered as text or --json, optionally followed live with --watch. Nothing
// here writes to the run directory. [run] may be omitted when exactly one run
// is live; the compact human view renders on a TTY unless --verbose.
func cmdStatus(args []string, stdout, stderr io.Writer) int {
	var cli statusCLI
	if code := parseCommandArgs("status", args, &cli, stdout, stderr); code >= 0 {
		return code
	}
	var runArg string
	hasArg := cli.Run != nil
	if hasArg {
		runArg = *cli.Run
	}
	stateDir, err := stateDir()
	if err != nil {
		fmt.Fprintf(stderr, "drover: %v\n", err)
		return 2
	}
	interval := 2 * time.Second
	if cli.Interval != "" {
		d, err := time.ParseDuration(cli.Interval)
		if err != nil || d <= 0 {
			fmt.Fprintf(stderr, "drover: bad --interval %q\n", cli.Interval)
			return 2
		}
		interval = d
	}
	watch := cli.Watch
	all := cli.All
	jsonOut := cli.JSON
	verbose := cli.Verbose
	res, err := resolveRun(runArg, hasArg, "", stateDir)
	if err != nil {
		if errors.Is(err, errNoLiveRuns) && !watch && !jsonOut {
			return showRecentRuns(stateDir, stdout, stderr)
		}
		fmt.Fprintf(stderr, "drover: %v\n", err)
		return 2
	}
	if res.repo != "" {
		// Picked outside this repo's scope: say so (stderr under --json, so
		// stdout stays one clean snapshot).
		w := stdout
		if jsonOut {
			w = stderr
		}
		fmt.Fprintf(w, "repo: %s\n", res.repo)
	}
	if watch {
		return watchStatusV(res.dir, res.id, interval, all, jsonOut, verbose, stdout, stderr)
	}
	s, err := buildSnapshot(res.dir, res.id, time.Now(), false)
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
	// Pipes, scripts and --verbose keep the full legacy output byte-identical.
	fmt.Fprint(stdout, renderText(s, renderOpts{All: all, Compact: isTTY(stdout) && !verbose}, time.Now()))
	return 0
}

// showRecentRuns renders the recent-runs table for a no-argument status when
// no run is live anywhere (the matrix's zero-live case).
func showRecentRuns(stateDir string, stdout, stderr io.Writer) int {
	rows, err := scanRuns(stateDir)
	if err != nil {
		return fail(stderr, 2, "%v", err)
	}
	if len(rows) == 0 {
		fmt.Fprintln(stdout, "no runs yet; drover run <script> starts one")
		return 0
	}
	fmt.Fprintln(stdout, "no live runs; most recent:")
	printLSRows(stdout, rows[:min(len(rows), 10)], false)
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
