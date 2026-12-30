package main

import (
	"fmt"
	"io"
	"os"
	"path/filepath"
	"time"

	"github.com/Shaance/drover/internal/engine"
)

// stallAfter is how long a live run may go without a settlement before status
// prints a stall line.
const stallAfter = 20 * time.Minute

// cmdStatus prints one read-only frame of the run: the shared snapshot
// rendered as text or --json, optionally followed live with --watch. Nothing
// here writes to the run directory. [run] may be omitted: with no argument the
// command renders every live run stacked (the multi-run matrix), and --repo
// filters that view to one repository.
func cmdStatus(args []string, stdout, stderr io.Writer) int {
	var cli statusCLI
	if code := parseCommandArgs("status", args, &cli, stdout, stderr); code >= 0 {
		return code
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
	compact := cli.Compact

	// --compact refuses to combine with --verbose or --json: the compact view
	// is a human format, and combining it with a machine format would
	// silently drop information the caller asked for.
	if compact && (verbose || jsonOut) {
		return fail(stderr, 2, "--compact cannot be combined with --verbose or --json")
	}

	// Explicit run ID: zoom into that single run, exactly as before.
	if cli.Run != nil {
		res, err := resolveRun(*cli.Run, true, "", stateDir)
		if err != nil {
			fmt.Fprintf(stderr, "drover: %v\n", err)
			return 2
		}
		// An explicit <run> combined with --repo must belong to that repo.
		if cli.Repo != "" {
			if m, merr := readMeta(res.dir); merr == nil && m.Repo != "" {
				if canon, cerr := canonicalRepo(cli.Repo); cerr == nil && m.Repo != canon {
					return fail(stderr, 2, "run %s belongs to repo %s, not %s", res.id, m.Repo, cli.Repo)
				}
			}
		}
		if watch {
			return watchStatusV(res.dir, res.id, interval, all, jsonOut, verbose, compact, stdout, stderr)
		}
		return renderOneRun(res.dir, res.id, res.repo, all, jsonOut, verbose, compact, stdout, stderr)
	}

	// No run argument with --json: resolve one run with the caller's repo
	// precedence (--repo, else cwd) exactly like resolveRun always has; -w
	// streams NDJSON frames until the run settles, never a one-shot exit.
	if jsonOut {
		res, err := resolveRun("", false, cli.Repo, stateDir)
		if err != nil {
			fmt.Fprintf(stderr, "drover: %v\n", err)
			return 2
		}
		if watch {
			if res.repo != "" {
				fmt.Fprintf(stderr, "repo: %s\n", res.repo)
			}
			return watchStatusV(res.dir, res.id, interval, all, true, verbose, compact, stdout, stderr)
		}
		return renderOneRun(res.dir, res.id, res.repo, all, true, verbose, compact, stdout, stderr)
	}

	// No run argument, human output: the multi-run matrix.
	live, err := scanLiveRuns(stateDir, cli.Repo)
	if err != nil {
		fmt.Fprintf(stderr, "drover: %v\n", err)
		return 2
	}
	switch len(live) {
	case 0:
		if watch {
			return watchWaitForRun(stateDir, cli.Repo, interval, all, verbose, compact, stdout, stderr)
		}
		return showRecentRuns(stateDir, cli.Repo, verbose, compact, stdout, stderr)
	case 1:
		row := live[0]
		dir := runDirPath(stateDir, row.RunID)
		// Auto-discover the repo when the run is outside the caller's scope.
		repo := ""
		scope := cli.Repo
		if scope == "" {
			scope, _ = os.Getwd()
		}
		if canon, cerr := canonicalRepo(scope); cerr == nil && row.Repo != canon {
			repo = row.Repo
		}
		if watch {
			return watchMultiRun(stateDir, cli.Repo, live, interval, all, verbose, compact, stdout, stderr)
		}
		return renderOneRun(dir, row.RunID, repo, all, false, verbose, compact, stdout, stderr)
	default:
		if watch {
			return watchMultiRun(stateDir, cli.Repo, live, interval, all, verbose, compact, stdout, stderr)
		}
		return renderMultiRun(stateDir, live, all, verbose, compact, stdout, stderr)
	}
}

// renderOneRun builds and renders a single run's snapshot, the shared path
// for the explicit-run and one-live-run cases. forceCompact renders through
// the compact path even when stdout is not a TTY (--compact).
func renderOneRun(dir, id, repo string, all, jsonOut, verbose, forceCompact bool, stdout, stderr io.Writer) int {
	if repo != "" {
		w := stdout
		if jsonOut {
			w = stderr
		}
		fmt.Fprintf(w, "repo: %s\n", repo)
	}
	s, err := buildSnapshot(dir, id, time.Now(), false)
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
	compact := forceCompact || (isTTY(stdout) && !verbose)
	fmt.Fprint(stdout, renderText(s, renderOpts{All: all, Compact: compact}, time.Now()))
	return 0
}

// renderMultiRun renders every live run stacked under an "<N> live runs"
// header, newest first, each block tagged with its repo basename.
func renderMultiRun(stateDir string, live []runRow, all, verbose, forceCompact bool, stdout, stderr io.Writer) int {
	now := time.Now()
	compact := forceCompact || (isTTY(stdout) && !verbose)
	fmt.Fprintf(stdout, "%d live runs\n", len(live))
	for _, row := range live {
		s, err := buildSnapshot(runDirPath(stateDir, row.RunID), row.RunID, now, false)
		if err != nil {
			fmt.Fprintf(stderr, "drover: %s: %v\n", row.RunID, err)
			continue
		}
		fmt.Fprintf(stdout, "── %s (%s) ──\n", row.RunID, filepath.Base(row.Repo))
		fmt.Fprint(stdout, renderText(s, renderOpts{All: all, Compact: compact}, now))
	}
	return 0
}

// showRecentRuns renders the recent-runs table for a no-argument status when
// no run is live anywhere (the matrix's zero-live case). A non-empty
// repoFilter restricts the history to that one canonical repo BEFORE the
// table is capped at 10 rows, so --repo never shows another repo's runs.
// compact forces the human TITLE-column table even on a non-TTY pipe
// (--compact); otherwise the human view is the TTY default.
func showRecentRuns(stateDir, repoFilter string, verbose, compact bool, stdout, stderr io.Writer) int {
	rows, err := scanRuns(stateDir)
	if err != nil {
		return fail(stderr, 2, "%v", err)
	}
	if repoFilter != "" {
		canon, cerr := canonicalRepo(repoFilter)
		if cerr != nil {
			return fail(stderr, 2, "%v", cerr)
		}
		var scoped []runRow
		for _, r := range rows {
			if r.Repo == canon {
				scoped = append(scoped, r)
			}
		}
		rows = scoped
	}
	if len(rows) == 0 {
		fmt.Fprintln(stdout, "no runs yet; drover run <script> starts one")
		return 0
	}
	fmt.Fprintln(stdout, "no live runs; most recent:")
	printLSRowsView(stdout, rows[:min(len(rows), 10)], false, compact || (isTTY(stdout) && !verbose))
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
