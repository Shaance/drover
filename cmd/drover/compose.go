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
// m.Pin.Head..commit so the unreferenced composed commit survives `git gc
// --prune=now`. No ref and no checkout is touched.
//
// The pack range starts at the pinned repo HEAD, never at baseSHA: a
// compose_tree() base is frequently not reachable from any ref — an
// unreferenced `--from-dirty` snapshot commit (m.BaseCommit), or a prior
// composed commit C1 in a chained composition (compose_tree -> implement(...,
// base=C1) -> compose_tree). `git rev-list --objects base..commit` would then
// omit every object the two bases share, so the pack alone could not restore
// the composed commit after `git gc --prune=now` took the base: the pack must
// carry every object the composed commit needs that the pinned HEAD does not
// already have. Packing m.Pin.Head..commit makes each composed commit
// self-contained relative to HEAD, so ReadOnlyDiffTracked, reverify and resume
// all work from that single pack.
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
		pack, err := checkout.PackCommitRange(ctx, m.Repo, m.Pin.Head, commit)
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

// ensureComposedInRepo makes sure rec's composed commit exists in repo's
// object database and is exactly the deterministic commit rec records: the
// pack is unpacked when `git gc --prune=now` took the unreferenced composed
// commit, and a commit whose tree, base or message disagree with the record
// fails closed even when the object database already holds it. This writes
// into <repo>/.git/objects, so only the commands that mutate the run or the
// checkout call it.
func ensureComposedInRepo(ctx context.Context, repo string, rec engine.ComposedTree, packPath string) error {
	return checkout.EnsureComposedCommit(ctx, repo, packPath, rec.CommitOID, rec.TreeOID, rec.BaseSHA, "drover: compose "+rec.Path)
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
	packPath, err := engine.ComposedPackPath(runDir, rec.Key)
	if err != nil {
		return err
	}
	return ensureComposedInRepo(ctx, repo, rec, packPath)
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
	return engine.ComposedPackPath(runDir, rec.Key)
}
