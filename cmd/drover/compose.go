package main

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/Shaance/drover/internal/checkout"
	"github.com/Shaance/drover/internal/engine"
)

// compose.go wires the composition surface to internal/checkout: the
// compose_tree() composer, the closed set of git helpers that restore a
// composed base after `git gc --prune=now`, and the sidecar lookups the
// landing, reverify and diff commands share.

// composeTree wires engine.Config.Compose to internal/checkout: it snapshots
// every source packet's worktree against the base the packet was cut from,
// verifies the snapshot tree against the resolved receipt's TreeOID (so an
// in-place edit after herder verify fails closed as tampered), composes the
// trees onto the shared base inside the object database, commits once,
// deterministically, with the base as its only parent, and packs
// base..commit so the unreferenced composed commit survives `git gc
// --prune=now`. No ref and no checkout is touched.
func composeTree(m *meta) func(ctx context.Context, path, baseSHA string, sources []engine.ComposeSource) (commitOID, treeOID string, pack []byte, err error) {
	return func(ctx context.Context, path, baseSHA string, sources []engine.ComposeSource) (string, string, []byte, error) {
		cur := baseSHA
		for _, src := range sources {
			tree, snap, err := checkout.Snapshot(ctx, checkout.LandPacket{
				ID: src.CallPath, Worktree: src.Worktree, BaseSHA: src.BaseSHA, ChangedFiles: src.ChangedFiles,
			})
			if err != nil {
				return "", "", nil, fmt.Errorf("source %s: %w", src.CallPath, err)
			}
			if tree != src.TreeOID {
				return "", "", nil, fmt.Errorf("source %s: content changed after herder verify (tree %s, verified %s); refusing as tampered",
					src.CallPath, shortSHA(tree), shortSHA(src.TreeOID))
			}
			merged, err := checkout.MergeOnto(ctx, m.Repo, src.BaseSHA, cur, snap)
			if err != nil {
				var lc *checkout.LandConflict
				if errors.As(err, &lc) {
					return "", "", nil, fmt.Errorf("source %s conflicts with the composition: %s", src.CallPath, strings.Join(lc.Paths, ", "))
				}
				return "", "", nil, fmt.Errorf("source %s: %w", src.CallPath, err)
			}
			cur = merged
		}
		commit, err := checkout.CommitTreeDeterministic(ctx, m.Repo, cur, []string{baseSHA}, "drover: compose "+path)
		if err != nil {
			return "", "", nil, err
		}
		pack, err := checkout.PackCommitRange(ctx, m.Repo, baseSHA, commit)
		if err != nil {
			return "", "", nil, err
		}
		return commit, cur, pack, nil
	}
}

// composedRecord returns the composition sidecar record whose composed commit
// is commitOID, if any: the one lookup a composed base reads through so the
// landing guard, the reverify base restore and the read-only diff views can
// never disagree about which commit is a composed one.
func composedRecord(runDir, commitOID string) (engine.ComposedTree, bool, error) {
	if commitOID == "" {
		return engine.ComposedTree{}, false, nil
	}
	recs, err := engine.ReadCompositions(runDir)
	if err != nil {
		return engine.ComposedTree{}, false, err
	}
	for _, rec := range recs {
		if rec.CommitOID == commitOID {
			return rec, true, nil
		}
	}
	return engine.ComposedTree{}, false, nil
}

// ensureComposedInRepo makes sure commitOID exists in repo's object database
// and still hashes to the tree the composition sidecar recorded: the pack is
// unpacked when `git gc --prune=now` took the unreferenced composed commit,
// and a commit whose tree disagrees with treeOID fails closed. This writes
// into <repo>/.git/objects, so only the commands that mutate the run or the
// checkout call it.
func ensureComposedInRepo(ctx context.Context, repo, commitOID, treeOID, packPath string) error {
	if err := checkout.EnsureCommit(ctx, repo, commitOID, packPath); err != nil {
		return err
	}
	if treeOID == "" {
		return fmt.Errorf("checkout %s: composed commit %s: no recorded tree OID", repo, commitOID)
	}
	got, err := checkout.TreeOID(ctx, repo, commitOID)
	if err != nil {
		return err
	}
	if got != treeOID {
		return fmt.Errorf("checkout %s: composed commit %s has tree %s, but compositions.json records %s; refusing the commit", repo, commitOID, shortSHA(got), shortSHA(treeOID))
	}
	return nil
}

// ensureComposedCommit restores a composed base commit from the run's own
// pack, for a command that is about to read or verify against a packet base:
// `drover reverify` on an implement(..., base=C) packet after a
// `git gc --prune=now` took the unreferenced composed commit C. A base that
// is not a composed commit is left to the caller's own base handling.
func ensureComposedCommit(ctx context.Context, repo, runDir, baseSHA string) error {
	rec, ok, err := composedRecord(runDir, baseSHA)
	if err != nil || !ok {
		return err
	}
	return ensureComposedInRepo(ctx, repo, rec.CommitOID, rec.TreeOID, engine.ComposedPackPath(runDir, rec.Key))
}

// packPathForBase returns the packfile holding baseSHA for a read-only diff:
// the run's snapshot pack for a dirty-base run's own snapshot commit, a
// composition's pack for a composed base a base-pinned packet was cut from,
// and "" when the base needs no pack. The diff views unpack it into a scratch
// object directory and never write into <repo>/.git/objects.
func packPathForBase(runDir string, m *meta, baseSHA string) (string, error) {
	if m != nil && m.isDirtyBase() && baseSHA == m.BaseCommit {
		return snapshotPackPath(runDir), nil
	}
	rec, ok, err := composedRecord(runDir, baseSHA)
	if err != nil || !ok {
		return "", err
	}
	return engine.ComposedPackPath(runDir, rec.Key), nil
}
