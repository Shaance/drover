package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"math"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/Shaance/drover/internal/proc"
)

type rmCLI struct {
	Runs  []string `arg:"" help:"Run ID(s) to remove."`
	Force bool     `name:"force" help:"Remove even if orphaned or pending landing (still refuses live locked runs)."`
	JSON  bool     `name:"json" help:"JSON output."`
}

type gcCLI struct {
	OlderThan string `name:"older-than" help:"Prune runs older than this duration (e.g. 14d, 24h; default 14d)."`
	Keep      string `name:"keep" help:"Keep at least the newest N runs (default 20; 0 disables)."`
	DryRun    bool   `name:"dry-run" help:"Report what would be removed without deleting."`
	Force     bool   `name:"force" help:"Include orphaned/interrupted/corrupt runs (still refuses live locked runs)."`
	JSON      bool   `name:"json" help:"JSON output."`
}

// Skip reasons, reported verbatim in the JSON skipped list and in the text view.
const (
	skipLive      = "live"         // the run's exclusive lock is held by another process
	skipCorrupt   = "corrupt"      // meta.json is missing or unreadable
	skipUnsafe    = "unsafe"       // orphaned (running) or interrupted, or the tree is not what it claims
	skipPending   = "pending_land" // landed.json is unreadable or holds an unfinished landing
	skipSymlink   = "symlink"      // the run directory or its lock file is a symlink
	skipInvalidID = "invalid_id"   // the directory name is not a single clean path segment
	skipMissing   = "missing"      // no such run directory
)

// gcRemoved is one reclaimed run: its ID and the bytes its files occupied.
type gcRemoved struct {
	RunID string `json:"run_id"`
	Bytes int64  `json:"bytes"`
}

// gcSkipped is one run kept out of the way of deletion, with its reason.
type gcSkipped struct {
	RunID  string `json:"run_id"`
	Reason string `json:"reason"`
}

// gcResult is the structured output of rm and gc: dry_run is false for rm,
// removed and skipped are always lists, never null.
type gcResult struct {
	DryRun         bool        `json:"dry_run"`
	Removed        []gcRemoved `json:"removed"`
	Skipped        []gcSkipped `json:"skipped"`
	BytesReclaimed int64       `json:"bytes_reclaimed"`
}

// removeResult is one run's remove-or-skip outcome. A non-empty reason means
// nothing was deleted; bytes is set only when the run is removable.
type removeResult struct {
	bytes  int64
	reason string
	detail string
}

// parseAgeDuration parses the explicit age syntax gc accepts: a non-negative
// integer with an optional unit s, m, h, d (24h) or w (7d), plus a bare "0"
// (or "0s") for none. Negative and malformed strings are refused.
func parseAgeDuration(s string) (time.Duration, error) {
	raw := strings.TrimSpace(s)
	if raw == "" {
		return 0, fmt.Errorf("empty duration")
	}
	if raw[0] == '-' || raw[0] == '+' {
		return 0, fmt.Errorf("bad duration %q: must not be signed", s)
	}
	unit, num, hasUnit := time.Second, raw, false
	switch last := raw[len(raw)-1]; last {
	case 's':
		unit, num, hasUnit = time.Second, raw[:len(raw)-1], true
	case 'm':
		unit, num, hasUnit = time.Minute, raw[:len(raw)-1], true
	case 'h':
		unit, num, hasUnit = time.Hour, raw[:len(raw)-1], true
	case 'd':
		unit, num, hasUnit = 24*time.Hour, raw[:len(raw)-1], true
	case 'w':
		unit, num, hasUnit = 7*24*time.Hour, raw[:len(raw)-1], true
	}
	n, err := strconv.ParseInt(num, 10, 64)
	if err != nil || n < 0 {
		return 0, fmt.Errorf("bad duration %q: want a non-negative integer with an optional s, m, h, d or w suffix", s)
	}
	if n != 0 && !hasUnit {
		return 0, fmt.Errorf("bad duration %q: add a unit (s, m, h, d or w)", s)
	}
	if n > math.MaxInt64/int64(unit) {
		return 0, fmt.Errorf("duration %q is too large", s)
	}
	return time.Duration(n) * unit, nil
}

// runStamp is a run's age: meta.Finished, then meta.Started, then meta.json's
// own mtime. Only when meta.json does not exist at all does it fall back to
// the run directory's own mtime, so a brand-new run directory with no
// meta.json yet still respects --older-than (an existing meta.json is never
// dated by the directory, which any write inside the run refreshes). A zero
// time means nothing was available (the run directory is gone).
func runStamp(runDir string) time.Time {
	if m, err := readMeta(runDir); err == nil {
		for _, s := range []string{m.Finished, m.Started} {
			if t, terr := time.Parse(time.RFC3339Nano, s); terr == nil {
				return t
			}
		}
	}
	if fi, err := os.Lstat(metaPath(runDir)); err == nil {
		return fi.ModTime().UTC()
	} else if !os.IsNotExist(err) {
		return time.Time{}
	}
	if fi, err := os.Lstat(runDir); err == nil {
		return fi.ModTime().UTC()
	}
	return time.Time{}
}

// lockForRemoval makes the run's liveness check race-free: a real removal
// holds the exclusive lock for the whole validation and deletion, so a
// concurrent resume or land can never interleave with it. A dry run only
// probes, staying read-only and creating nothing.
func lockForRemoval(runDir string, dryRun bool) (*proc.Lock, string, string) {
	if dryRun {
		held, pid, err := proc.Probe(lockPath(runDir))
		if err != nil {
			return nil, skipUnsafe, err.Error()
		}
		if held {
			return nil, skipLive, fmt.Sprintf("lock held by pid %d", pid)
		}
		return nil, "", ""
	}
	lock, err := proc.TryLock(lockPath(runDir))
	if err != nil {
		var held *proc.HeldError
		if errors.As(err, &held) {
			return nil, skipLive, held.Error()
		}
		return nil, skipUnsafe, err.Error()
	}
	return lock, "", ""
}

// runDirBytes sums the regular files under runDir without following symlinks.
// The lock file is drover's own artifact — TryLock creates it purely to prove
// liveness — so it is excluded, keeping a dry-run probe's count identical to
// the bytes a real removal reclaims.
func runDirBytes(runDir string) (int64, error) {
	lock := lockPath(runDir)
	var total int64
	err := filepath.WalkDir(runDir, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() || d.Type()&os.ModeSymlink != 0 || path == lock {
			return nil
		}
		info, ierr := d.Info()
		if ierr != nil {
			return ierr
		}
		if info.Mode().IsRegular() {
			total += info.Size()
		}
		return nil
	})
	return total, err
}

// removeRun decides one run directory's fate and, unless dryRun is set, deletes
// it strictly inside os.OpenRoot(runsDir), so no symlink swap can escape the
// runs directory. Every refusal names its reason.
func removeRun(runsDir, id string, force, dryRun bool) removeResult {
	if !validRunID(id) {
		return removeResult{reason: skipInvalidID, detail: "not a single clean path segment"}
	}
	runDir := filepath.Join(runsDir, id)
	fi, err := os.Lstat(runDir)
	if err != nil {
		if os.IsNotExist(err) {
			return removeResult{reason: skipMissing, detail: "no such run"}
		}
		return removeResult{reason: skipUnsafe, detail: err.Error()}
	}
	if fi.Mode()&os.ModeSymlink != 0 {
		return removeResult{reason: skipSymlink, detail: "run directory is a symlink"}
	}
	if !fi.IsDir() {
		return removeResult{reason: skipUnsafe, detail: "not a directory"}
	}
	if lfi, lerr := os.Lstat(lockPath(runDir)); lerr == nil {
		if lfi.Mode()&os.ModeSymlink != 0 {
			return removeResult{reason: skipSymlink, detail: "lock file is a symlink"}
		}
	} else if !os.IsNotExist(lerr) {
		return removeResult{reason: skipUnsafe, detail: lerr.Error()}
	}
	lock, reason, detail := lockForRemoval(runDir, dryRun)
	if reason != "" {
		return removeResult{reason: reason, detail: detail}
	}
	if lock != nil {
		defer lock.Close()
	}
	if m, merr := readMeta(runDir); merr != nil {
		if !force {
			return removeResult{reason: skipCorrupt, detail: merr.Error()}
		}
	} else if (m.Status == "running" || m.Status == "interrupted") && !force {
		return removeResult{reason: skipUnsafe, detail: "status " + m.Status + " (pass --force to remove)"}
	}
	if landed, lerr := readLanded(runDir); lerr != nil {
		if !force {
			return removeResult{reason: skipPending, detail: lerr.Error()}
		}
	} else if !force {
		for _, r := range landed {
			if r.Status == "pending" {
				return removeResult{reason: skipPending, detail: "pending landing record (pass --force to remove)"}
			}
		}
	}
	n, berr := runDirBytes(runDir)
	if berr != nil {
		return removeResult{reason: skipUnsafe, detail: berr.Error()}
	}
	if dryRun {
		return removeResult{bytes: n}
	}
	root, rerr := os.OpenRoot(runsDir)
	if rerr != nil {
		return removeResult{reason: skipUnsafe, detail: rerr.Error()}
	}
	defer root.Close()
	if rerr := root.RemoveAll(id); rerr != nil {
		return removeResult{reason: skipUnsafe, detail: rerr.Error()}
	}
	return removeResult{bytes: n}
}

// reportRemoval records one removeResult into the structured result and, in
// text mode, prints the matching line (removals to stdout, skips to stderr).
func reportRemoval(res *gcResult, id string, out removeResult, dryRun, jsonOut bool, stdout, stderr io.Writer) {
	if out.reason != "" {
		res.Skipped = append(res.Skipped, gcSkipped{RunID: id, Reason: out.reason})
		if !jsonOut {
			fmt.Fprintf(stderr, "drover: skipped %s: %s (%s)\n", id, out.reason, out.detail)
		}
		return
	}
	res.Removed = append(res.Removed, gcRemoved{RunID: id, Bytes: out.bytes})
	res.BytesReclaimed += out.bytes
	if !jsonOut {
		verb := "removed"
		if dryRun {
			verb = "would remove"
		}
		fmt.Fprintf(stdout, "drover: %s %s (%d bytes)\n", verb, id, out.bytes)
	}
}

func writeGCResult(stdout, stderr io.Writer, res gcResult) int {
	if err := json.NewEncoder(stdout).Encode(res); err != nil {
		return fail(stderr, 1, "%v", err)
	}
	return 0
}

// cmdRm removes named runs. It refuses live locked runs, and — without --force —
// orphaned, interrupted, corrupt and pending-landing runs. Exit 1 when any
// requested run was skipped, 2 for a bad run ID.
func cmdRm(args []string, stdout, stderr io.Writer) int {
	var cli rmCLI
	if code := parseCommandArgs("rm", args, &cli, stdout, stderr); code >= 0 {
		return code
	}
	seen := map[string]bool{}
	for _, id := range cli.Runs {
		if !validRunID(id) {
			return fail(stderr, 2, "rm: invalid run ID %q: want a single clean path segment", id)
		}
		if seen[id] {
			return fail(stderr, 2, "rm: duplicate run ID %s", id)
		}
		seen[id] = true
	}
	stateDir, err := stateDir()
	if err != nil {
		return fail(stderr, 2, "%v", err)
	}
	dir := runsDir(stateDir)
	res := gcResult{Removed: []gcRemoved{}, Skipped: []gcSkipped{}}
	for _, id := range cli.Runs {
		reportRemoval(&res, id, removeRun(dir, id, cli.Force, false), false, cli.JSON, stdout, stderr)
	}
	if cli.JSON {
		if code := writeGCResult(stdout, stderr, res); code != 0 {
			return code
		}
	}
	if len(res.Skipped) > 0 {
		return 1
	}
	return 0
}

// gcCandidates lists run directories eligible for pruning: older than
// olderThan AND outside the newest keep runs (stamp descending, run ID
// descending as tiebreak). A zero olderThan or keep disables that gate; a zero
// stamp is only reachable for a corrupt run, which --force gates anyway.
func gcCandidates(dir string, keep int, olderThan time.Duration, now time.Time) ([]string, error) {
	ents, err := os.ReadDir(dir)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, nil
		}
		return nil, err
	}
	type cand struct {
		id    string
		stamp time.Time
	}
	var all []cand
	for _, ent := range ents {
		if !ent.IsDir() || !validRunID(ent.Name()) {
			continue
		}
		runDir := filepath.Join(dir, ent.Name())
		all = append(all, cand{id: ent.Name(), stamp: runStamp(runDir)})
	}
	slices.SortFunc(all, func(a, b cand) int {
		if c := b.stamp.Compare(a.stamp); c != 0 {
			return c
		}
		return strings.Compare(b.id, a.id)
	})
	var out []string
	for i, c := range all {
		if keep > 0 && i < keep {
			continue
		}
		if olderThan > 0 && !c.stamp.IsZero() && now.Sub(c.stamp) < olderThan {
			continue
		}
		out = append(out, c.id)
	}
	return out, nil
}

// cmdGC prunes finished runs that are both older than --older-than and outside
// the newest --keep runs. Removing a run's directory never races a resume or
// land, and a live locked run is always kept.
func cmdGC(args []string, stdout, stderr io.Writer) int {
	var cli gcCLI
	if code := parseCommandArgs("gc", args, &cli, stdout, stderr); code >= 0 {
		return code
	}
	olderThan := 14 * 24 * time.Hour
	if cli.OlderThan != "" {
		d, err := parseAgeDuration(cli.OlderThan)
		if err != nil {
			return fail(stderr, 2, "gc: --older-than: %v", err)
		}
		olderThan = d
	}
	keep := 20
	if cli.Keep != "" {
		n, err := strconv.Atoi(cli.Keep)
		if err != nil || n < 0 {
			return fail(stderr, 2, "gc: bad --keep %q: want a non-negative integer", cli.Keep)
		}
		keep = n
	}
	stateDir, err := stateDir()
	if err != nil {
		return fail(stderr, 2, "%v", err)
	}
	dir := runsDir(stateDir)
	cands, err := gcCandidates(dir, keep, olderThan, time.Now())
	if err != nil {
		return fail(stderr, 2, "%v", err)
	}
	res := gcResult{DryRun: cli.DryRun, Removed: []gcRemoved{}, Skipped: []gcSkipped{}}
	for _, id := range cands {
		reportRemoval(&res, id, removeRun(dir, id, cli.Force, cli.DryRun), cli.DryRun, cli.JSON, stdout, stderr)
	}
	if cli.JSON {
		return writeGCResult(stdout, stderr, res)
	}
	if cli.DryRun {
		fmt.Fprintf(stdout, "drover: gc dry-run: %d run(s) eligible, %d bytes, %d skipped\n",
			len(res.Removed), res.BytesReclaimed, len(res.Skipped))
	} else {
		fmt.Fprintf(stdout, "drover: gc pruned %d run(s), %d bytes reclaimed, %d skipped\n",
			len(res.Removed), res.BytesReclaimed, len(res.Skipped))
	}
	return 0
}
