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
// The commit message binds the composition key (engine.ComposedCommitMessage),
// so the composed commit OID is tied to the journal-derived source identity
// the key hashes and a sidecar record naming another composition's commit,
// tree or packfile fails the deterministic-identity check.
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
func composeTree(m *meta) func(ctx context.Context, key, path, baseSHA string, sources []engine.ComposeSource) (commitOID, treeOID string, pack []byte, err error) {
	return func(ctx context.Context, key, path, baseSHA string, sources []engine.ComposeSource) (string, string, []byte, error) {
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
		commit, err := checkout.CommitTreeDeterministic(ctx, m.Repo, cur, []string{baseSHA}, engine.ComposedCommitMessage(path, key))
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
// fails closed even when the object database already holds it. The message is
// engine.ComposedCommitMessage(rec.Path, rec.Key), so a record whose commit,
// tree or packfile came from another composition of the same path fails the
// deterministic-identity check. The pack is read through runDir's
// os.OpenRoot, so no symlink in the run directory can redirect it. This
// writes into <repo>/.git/objects, so only the commands that mutate the run or
// the checkout call it.
func ensureComposedInRepo(ctx context.Context, repo, runDir string, rec engine.ComposedTree, packPath string) error {
	return checkout.EnsureComposedCommit(ctx, repo, runDir, packPath, rec.CommitOID, rec.TreeOID, rec.BaseSHA, engine.ComposedCommitMessage(rec.Path, rec.Key))
}

// ensureComposedCommit restores a composed base commit from the run's own
// pack, for a command that is about to read or verify against a packet base:
// `drover reverify` on an implement(..., base=C) packet after a
// `git gc --prune=now` took the unreferenced composed commit C. A base that
// is not a composed commit is left to the caller's own base handling — unless
// the run is v8+ and the packet's base differs from the run's own base, which
// can only be a composed commit: with the sidecar deleted or never written,
// that base is unverifiable, so the reverify fails closed rather than
// verifying the packet against a commit nothing records.
func ensureComposedCommit(ctx context.Context, repo, runDir string, m *meta, baseSHA string) error {
	rec, ok, err := composedRecord(runDir, baseSHA)
	if err != nil {
		return err
	}
	if !ok {
		if m != nil && m.Version >= metaVersionComposed && baseSHA != "" && baseSHA != m.baseSHA() {
			return fmt.Errorf("reverify: packet base %s is not recorded in compositions.json", shortSHA(baseSHA))
		}
		return nil
	}
	packPath, err := engine.ComposedPackPath(runDir, rec.Key)
	if err != nil {
		return err
	}
	return ensureComposedInRepo(ctx, repo, runDir, rec, packPath)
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
