package main

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/Shaance/drover/internal/checkout"
	"github.com/Shaance/drover/internal/engine"
)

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
