package main

import (
	"encoding/json"
	"fmt"
	"io"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/Shaance/drover/internal/engine"
	"github.com/Shaance/drover/internal/herder"
	"github.com/Shaance/drover/internal/proc"
)

// stallAfter is how long a live run may go without a settlement before status
// prints a stall line.
const stallAfter = 20 * time.Minute

// cmdStatus prints the run's per-call state, read-only: the journal is read
// only through engine.ReadState and nothing is written.
func cmdStatus(args []string, stdout, stderr io.Writer) int {
	pos, _, err := parseFlags(args, nil, nil)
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
	runDir := filepath.Join(stateDir, "runs", runID)
	if _, err := os.Stat(runDir); err != nil {
		fmt.Fprintf(stderr, "drover: no such run %s\n", runID)
		return 2
	}
	states, err := engine.ReadState(runDir)
	if err != nil {
		fmt.Fprintf(stderr, "drover: %v\n", err)
		return 1
	}
	// The routes line is the latest invocation's recorded snapshot, never
	// the current files: status resolves nothing itself. A run directory
	// without meta.json (crash debris) simply has no routes line.
	m, err := readMeta(runDir)
	if err != nil && !os.IsNotExist(err) {
		fmt.Fprintf(stderr, "drover: %v\n", err)
		return 1
	}
	if err == nil {
		if err := printRoutes(stdout, m); err != nil {
			fmt.Fprintf(stderr, "drover: %v\n", err)
			return 1
		}
	}
	if len(states) == 0 {
		fmt.Fprintf(stdout, "%s: no calls journaled\n", runID)
		return 0
	}
	now := time.Now()
	// One headline per call path, from its latest attempt; a path whose route
	// changed between invocations has several keys, and only the most recent
	// activity is current. Superseded attempts that are not the headline stay
	// visible as separate diagnostics with their request IDs.
	byPath := map[string][]engine.CallState{}
	for _, cs := range states {
		byPath[cs.Path] = append(byPath[cs.Path], cs)
	}
	var lastSettle time.Time
	var earliestOpen time.Time
	for _, path := range slices.Sorted(maps.Keys(byPath)) {
		group := byPath[path]
		latest := group[0]
		for _, cs := range group[1:] {
			if laterAttempt(cs, latest) {
				latest = cs
			}
		}
		printCallState(stdout, runID, latest)
		for _, cs := range group {
			if cs.Key != latest.Key {
				switch cs.Status {
				case engine.StatusUnresolved:
					fmt.Fprintf(stdout, "%s: unresolved (attempt %d, request ID %s, superseded by attempt %d)\n",
						cs.Path, cs.Attempt, herder.RequestID(runID, cs.Key, cs.Attempt), latest.Attempt)
				case "":
					fmt.Fprintf(stdout, "%s: open attempt %d (request ID %s, superseded by attempt %d)\n",
						cs.Path, cs.Attempt, herder.RequestID(runID, cs.Key, cs.Attempt), latest.Attempt)
				}
			}
			if !cs.Settled.IsZero() && cs.Settled.After(lastSettle) {
				lastSettle = cs.Settled
			}
			if cs.Status == "" && (earliestOpen.IsZero() || cs.Dispatched.Before(earliestOpen)) {
				earliestOpen = cs.Dispatched
			}
		}
	}
	// The stall clock counts from the latest settle of any key — including a
	// key whose newer attempt is open, whose Settled keeps the older settle —
	// and from the earliest open dispatch when nothing ever settled. A fresh
	// dispatch does not reset it.
	stallFrom := lastSettle
	if stallFrom.IsZero() {
		stallFrom = earliestOpen
	}
	held, pid, err := proc.Probe(filepath.Join(runDir, "lock"))
	if err == nil && held && !stallFrom.IsZero() && now.Sub(stallFrom) > stallAfter {
		fmt.Fprintf(stdout, "stalled: run is live (lock held by pid %d) but no call has settled for %s\n",
			pid, ageString(now.Sub(stallFrom)))
	}
	return 0
}

// printRoutes prints the recorded routes snapshot, one pair per model.
func printRoutes(stdout io.Writer, m *meta) error {
	if len(m.Routes) == 0 {
		return nil
	}
	var snap struct {
		Models map[string]struct {
			Executor string `json:"executor"`
			Model    string `json:"model"`
		} `json:"models"`
	}
	if err := json.Unmarshal(m.Routes, &snap); err != nil {
		return fmt.Errorf("meta.json routes: %w", err)
	}
	var pairs []string
	for name, e := range snap.Models {
		pairs = append(pairs, name+"="+e.Executor+":"+e.Model)
	}
	slices.Sort(pairs)
	if len(pairs) > 0 {
		fmt.Fprintf(stdout, "routes: %s\n", strings.Join(pairs, " "))
	}
	return nil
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

func printCallState(stdout io.Writer, runID string, cs engine.CallState) {
	switch cs.Status {
	case "":
		fmt.Fprintf(stdout, "%s: open attempt %d (dispatched %s ago, request ID %s)\n",
			cs.Path, cs.Attempt, ageString(time.Since(cs.Dispatched)), herder.RequestID(runID, cs.Key, cs.Attempt))
	case engine.StatusUnresolved:
		fmt.Fprintf(stdout, "%s: unresolved (attempt %d, request ID %s)\n",
			cs.Path, cs.Attempt, herder.RequestID(runID, cs.Key, cs.Attempt))
	default:
		fmt.Fprintf(stdout, "%s: %s (attempt %d, herder run %s)\n", cs.Path, cs.Status, cs.Attempt, cs.RunRef)
	}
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
