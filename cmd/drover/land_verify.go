package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"time"

	"github.com/Shaance/drover/internal/checkout"
)

const (
	landCheckTail = 400
	landTermGrace = 2 * time.Second
)

// landTimeouts are the outer bounds on the slow monorepo steps: removing the
// ephemeral verification worktree (which can check out a large tree) and the
// per-packet clean (which wraps a `git diff --name-only -z` and `herder
// clean`). Both are package variables so tests can inject short timeouts.
var (
	landRemoveWorktreeTimeout = 2 * time.Minute
	landCleanTimeout          = 2 * time.Minute
)

// combinedVerify re-runs the deduplicated union of the selected packets'
// checks in an ephemeral detached worktree of the composed commit. All checks
// share ONE overall deadline; the worktree is removed under a fresh
// uncancelled context so a cancelled verify still unregisters it.
func combinedVerify(ctx context.Context, m *meta, commit string, sel []landPacket, o landOpts) error {
	deadline, err := positiveDuration(m.VerifyDeadline, "verify_deadline", 10*time.Minute, true)
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(ctx, deadline)
	defer cancel()
	tmp, err := os.MkdirTemp("", "drover-land-verify-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(tmp)
	wt := filepath.Join(tmp, "wt")
	o.progressf("creating verification worktree...")
	if err := checkout.AddDetached(ctx, m.Repo, wt, commit); err != nil {
		return err
	}
	defer func() {
		rctx, rcancel := context.WithTimeout(context.Background(), landRemoveWorktreeTimeout)
		defer rcancel()
		if err := checkout.RemoveWorktree(rctx, m.Repo, wt); err != nil {
			fmt.Fprintf(os.Stderr, "drover: removing verify worktree %s: %v\n", wt, err)
		}
	}()
	checks := dedupChecks(sel)
	o.progressf("running combined checks (%d check(s))...", len(checks))
	for _, c := range checks {
		if err := runLandCheck(ctx, wt, c.cmd); err != nil {
			return fmt.Errorf("packet %s check %q: %w", c.packetID, c.cmd, err)
		}
	}
	return nil
}

// landCheck is one check the landing runs, carrying the id of the packet that
// contributed it so a failing check names that packet.
type landCheck struct{ packetID, cmd string }

// dedupChecks is the deduplicated union of the selection's checks in selection
// order: each packet's own checks plus, for a composed packet, every covered
// source's journaled checks — the sibling packets whose changes its composed
// base carries. It is the one owner of that union, so the count the progress
// line prints is the count the loop runs.
func dedupChecks(sel []landPacket) []landCheck {
	seen := map[string]bool{}
	var out []landCheck
	for _, p := range sel {
		for _, c := range p.effectiveChecks() {
			if seen[c] {
				continue
			}
			seen[c] = true
			out = append(out, landCheck{packetID: p.id, cmd: c})
		}
	}
	return out
}

// runLandCheck runs one check via sh -c in dir, bounded by the caller's
// context. stdout/stderr go to an unlinked temp file — never a pipe — so a
// grandchild inheriting the descriptor cannot hang Wait past the deadline;
// on timeout the process group gets SIGTERM, a grace period, then SIGKILL.
func runLandCheck(ctx context.Context, dir, command string) error {
	out, err := os.CreateTemp("", "land-check-")
	if err != nil {
		return err
	}
	defer os.Remove(out.Name())
	defer out.Close()
	cmd := exec.Command("/bin/sh", "-c", command)
	cmd.Dir = dir
	cmd.Env = append(stripLandCheckEnv(os.Environ()), "PYTHONDONTWRITEBYTECODE=1")
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Stdout, cmd.Stderr = out, out
	if err := cmd.Start(); err != nil {
		return err
	}
	done := make(chan error, 1)
	go func() { done <- cmd.Wait() }()
	select {
	case err := <-done:
		if err == nil {
			return nil
		}
		return fmt.Errorf("%w: %s", err, readTail(out, landCheckTail))
	case <-ctx.Done():
		pgid := cmd.Process.Pid
		syscall.Kill(-pgid, syscall.SIGTERM)
		deadline := time.Now().Add(landTermGrace)
		select {
		case <-done:
			for time.Now().Before(deadline) && syscall.Kill(-pgid, 0) == nil {
				time.Sleep(25 * time.Millisecond)
			}
			if syscall.Kill(-pgid, 0) == nil {
				syscall.Kill(-pgid, syscall.SIGKILL)
			}
		case <-time.After(landTermGrace):
			syscall.Kill(-pgid, syscall.SIGKILL)
			<-done
		}
		if errors.Is(ctx.Err(), context.DeadlineExceeded) {
			return fmt.Errorf("timed out: %s", readTail(out, landCheckTail))
		}
		return fmt.Errorf("cancelled: %s", readTail(out, landCheckTail))
	}
}

// readTail reads up to the last n bytes of the check's output file.
func readTail(f *os.File, n int) string {
	fi, err := f.Stat()
	if err != nil {
		return ""
	}
	off := int64(0)
	if fi.Size() > int64(n) {
		off = fi.Size() - int64(n)
	}
	buf := make([]byte, fi.Size()-off)
	if _, err := f.ReadAt(buf, off); err != nil {
		return ""
	}
	return strings.TrimSpace(string(buf))
}

// stripLandCheckEnv removes repo-selecting GIT_* variables from a check's
// environment so a git-aware check inspects the ephemeral verify worktree.
func stripLandCheckEnv(env []string) []string {
	out := make([]string, 0, len(env))
	for _, kv := range env {
		key, _, _ := strings.Cut(kv, "=")
		switch key {
		case "GIT_DIR", "GIT_WORK_TREE", "GIT_INDEX_FILE", "GIT_COMMON_DIR",
			"GIT_OBJECT_DIRECTORY", "GIT_ALTERNATE_OBJECT_DIRECTORIES",
			"GIT_NAMESPACE", "GIT_PREFIX":
			continue
		}
		out = append(out, kv)
	}
	return out
}

// herderClean asks herder to clean one landed packet's run, bounded by ctx.
func herderClean(ctx context.Context, m *meta, runRef string) error {
	cmd := exec.CommandContext(ctx, m.HerderBin, "--json", "clean", runRef)
	cmd.Env = append(os.Environ(), "HERDER_STATE_DIR="+m.HerderStateDir)
	out, err := cmd.CombinedOutput()
	if err != nil {
		return fmt.Errorf("%w: %s", err, strings.TrimSpace(string(out)))
	}
	return nil
}

// cleanUnit is one worktree a landing may clean: a landed packet, or one of the
// sibling packets a composed base landed with it.
type cleanUnit struct {
	id, runRef, worktree string
	baseSHA              string
	files                []string
	treeOID              string
	// goneIsFine marks a covered source's worktree: a sibling packet whose
	// worktree was already cleaned (or never created) is skipped silently
	// instead of warning, because the landing does not depend on it.
	goneIsFine bool
}

// cleanLanded runs herder clean per landed packet — and per unique covered
// source a composed base landed with it — but only after re-verifying each
// worktree still matches the landed state: HEAD is the packet's own base, the
// changed-file set is exactly the verified set, and the content snapshot hashes
// to the landed tree. Any mismatch skips the clean.
func cleanLanded(ctx context.Context, m *meta, sel []landPacket, o landOpts) []string {
	cleaned := []string{}
	seen := map[string]bool{}
	for _, u := range cleanUnits(sel) {
		if seen[u.runRef] {
			continue
		}
		seen[u.runRef] = true
		if ref := cleanOneUnit(ctx, m, u, o); ref != "" {
			cleaned = append(cleaned, ref)
		}
	}
	return cleaned
}

// cleanUnits expands a selection into the worktrees a landing may clean,
// preserving the selection's order: each packet first, then the covered
// sources its composed base carried.
func cleanUnits(sel []landPacket) []cleanUnit {
	var out []cleanUnit
	for _, p := range sel {
		out = append(out, cleanUnit{id: p.id, runRef: p.runRef, worktree: p.worktree,
			baseSHA: p.baseSHA, files: p.files, treeOID: p.treeOID})
		for _, src := range p.covered {
			out = append(out, cleanUnit{id: src.PacketID, runRef: src.HerderRunID, worktree: src.Worktree,
				baseSHA: src.BaseSHA, files: src.ChangedFiles, treeOID: src.TreeOID, goneIsFine: true})
		}
	}
	return out
}

// cleanOneUnit cleans one worktree after re-proving it still holds exactly the
// landed content. It returns the cleaned run ref, "" when the clean was skipped
// or failed.
func cleanOneUnit(ctx context.Context, m *meta, u cleanUnit, o landOpts) string {
	stderr := o.stderr
	cctx, cancel := context.WithTimeout(ctx, landCleanTimeout)
	defer cancel()
	// A covered source whose worktree was already cleaned (or removed) is
	// skipped silently: unlike the landed packet's own worktree, the landing
	// never read it, so its absence proves nothing.
	if u.goneIsFine {
		if _, err := os.Stat(u.worktree); err != nil {
			return ""
		}
	}
	skip := func(format string, args ...any) string {
		fmt.Fprintf(stderr, "drover: skipping clean for %s: "+format+"\n", append([]any{u.runRef}, args...)...)
		return ""
	}
	head, err := checkout.HeadRev(cctx, u.worktree)
	if err != nil {
		return skip("HEAD check failed: %v", err)
	}
	if head != u.baseSHA {
		return skip("worktree HEAD moved (%s, want %s)", shortSHA(head), shortSHA(u.baseSHA))
	}
	live, err := checkout.LandChangedFiles(cctx, u.worktree, u.baseSHA)
	if err != nil {
		return skip("file listing failed: %v", err)
	}
	if !slices.Equal(live, u.files) {
		return skip("worktree files changed after landing (live %v, landed %v)", live, u.files)
	}
	if u.treeOID != "" {
		tree, _, err := checkout.Snapshot(cctx, checkout.LandPacket{ID: u.id, Worktree: u.worktree, BaseSHA: u.baseSHA, ChangedFiles: u.files})
		if err != nil {
			return skip("re-snapshot failed: %v", err)
		}
		if tree != u.treeOID {
			return skip("worktree changed after landing (tree %s, landed %s)", shortSHA(tree), shortSHA(u.treeOID))
		}
	}
	o.progressf("cleaning worktree %s...", u.runRef)
	if err := herderClean(cctx, m, u.runRef); err != nil {
		fmt.Fprintf(stderr, "drover: landing succeeded but herder clean failed for %s: %v\n", u.runRef, err)
		return ""
	}
	return u.runRef
}

// reconcilePending resolves a crashed previous landing. Commit mode: the
// planned commit at the target ref — or its ancestor — means it published;
// expand one landed record per pending packet (preserving PacketID, CallPath,
// HerderRunID; never an empty-key summary row). Uncommitted mode: the live
// index tree matching TreeOID means MaterializeUncommitted completed. Any
// resolution or drop persists landed.json immediately, before selectPackets.
func reconcilePending(ctx context.Context, m *meta, runDir string, landed []landedRecord, dryRun bool, stderr io.Writer) ([]landedRecord, error) {
	out := make([]landedRecord, 0, len(landed))
	modified := false
	for _, r := range landed {
		if r.Status != "pending" {
			out = append(out, r)
			continue
		}
		modified = true
		published := false
		if r.CommitMode {
			at, err := refOIDOrHead(ctx, m.Repo, r.TargetRef)
			if err != nil {
				return nil, err
			}
			published = at == r.PlannedCommit
			if !published && at != "" && r.PlannedCommit != "" {
				anc, err := checkout.IsAncestor(ctx, m.Repo, r.PlannedCommit, at)
				if err != nil {
					return nil, err
				}
				published = anc
			}
		} else if r.DirtyDelta {
			// A dirty-delta landing applies its delta to the working tree and
			// never touches the index, so the postcondition is the checkout
			// carrying exactly that delta. The snapshot commit it was taken
			// against is the record's own OldOID — the record is what a
			// crashed landing left behind — falling back to the run's base.
			//
			// The composed commit is unreferenced, so the crash's `git gc
			// --prune=now` may have taken its tree: restore it from the run's
			// pending pack before comparing, or a landing that applied its
			// delta would read as unpublished and be dropped.
			if r.PlannedCommit != "" {
				if err := checkout.EnsureCommit(ctx, m.Repo, runDir, r.PlannedCommit, pendingLandPackPath(runDir)); err != nil {
					return nil, err
				}
			}
			snapshot := r.OldOID
			if snapshot == "" {
				snapshot = m.BaseCommit
			}
			var err error
			published, err = checkout.VerifyDirtyDeltaApplied(ctx, m.Repo, snapshot, r.TreeOID)
			if err != nil {
				return nil, err
			}
			// The delta is not fully applied. That is only a crash before any
			// mutation — safe to drop as stale — when the checkout is still
			// exactly the state the landing started from. A checkout that
			// matches neither the original pin nor the composed tree carries a
			// partial dirty landing, which no later step can repair: fail
			// closed instead, leaving landed.json and pending-land.pack as they
			// are so the record and the composed tree stay available to an
			// operator who restores the files.
			if !published && dirtyLandingPartiallyApplied(ctx, m, snapshot) {
				return nil, fmt.Errorf("pending dirty landing onto %s is partially applied (checkout differs from both original snapshot and composed tree); inspect git status and restore before retrying", r.TargetRef)
			}
		} else {
			live, err := checkout.IndexTree(ctx, m.Repo)
			if err != nil {
				return nil, err
			}
			published = live == r.TreeOID
		}
		if !published {
			fmt.Fprintf(stderr, "drover: dropping stale pending landing onto %s\n", r.TargetRef)
			continue
		}
		fmt.Fprintf(stderr, "drover: reconciling pending landing onto %s\n", r.TargetRef)
		commit := ""
		if r.CommitMode {
			commit = r.PlannedCommit
		}
		for _, pp := range r.PendingPackets {
			// Each packet's own tree binding when the record carries one: a
			// composed landing's covered sources are bound to their own
			// snapshots, not to the whole landing's composed tree.
			treeOID := pp.TreeOID
			if treeOID == "" {
				treeOID = r.TreeOID
			}
			out = append(out, landedRecord{PacketID: pp.PacketID, CallPath: pp.CallPath, HerderRunID: pp.HerderRunID,
				Commit: commit, TargetRef: r.TargetRef, LandedAt: r.LandedAt, Status: "landed", TreeOID: treeOID})
		}
	}
	if modified && !dryRun {
		if err := writeLanded(runDir, out); err != nil {
			return nil, fmt.Errorf("writing reconciled landed.json: %w", err)
		}
		// Every pending record the reconciliation resolved or dropped is gone
		// from landed.json, so the composed tree its pack holds is no longer
		// needed to prove anything.
		removePendingLandPack(runDir)
	}
	return out, nil
}

// dirtyLandingPartiallyApplied reports whether the checkout matches neither
// the pin the run was cut from nor the snapshot tree the landing's delta
// starts from. The caller has already established that the delta is not fully
// applied, so a checkout still on its pin is evidence the crash came before
// the first write and the pending record is stale. Anything else is a partial
// landing: the record and the composed tree stay necessary until a human
// restores the files, and a working tree git cannot be read is refused the
// same way.
//
// snapshot is a commit OID (the record's OldOID, or the run's base), while
// SnapshotWorkingTree returns a tree OID: the commit's own tree has to be
// resolved first, or the two can never compare equal.
func dirtyLandingPartiallyApplied(ctx context.Context, m *meta, snapshot string) bool {
	if err := checkout.Verify(ctx, m.Repo, m.Pin); err != nil {
		return true
	}
	wantTree, err := checkout.TreeOID(ctx, m.Repo, snapshot)
	if err != nil {
		return true
	}
	live, err := checkout.SnapshotWorkingTree(ctx, m.Repo, m.Pin.Head)
	if err != nil {
		return true
	}
	return live != wantTree
}

func refOIDOrHead(ctx context.Context, repo, ref string) (string, error) {
	if ref == "HEAD" {
		return checkout.HeadRev(ctx, repo)
	}
	b, ok := strings.CutPrefix(ref, "refs/heads/")
	if !ok {
		return "", fmt.Errorf("unsupported target ref %q", ref)
	}
	oid, found, err := checkout.RefOID(ctx, repo, b)
	if err != nil {
		return "", err
	}
	if !found {
		return "", nil
	}
	return oid, nil
}
