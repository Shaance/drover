package main

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/Shaance/drover/internal/checkout"
)

// land_dag_compose.go holds the composition half of a composed-base landing:
// grouping packets that share one composed base, composing their changes onto
// that base, and merging the whole group onto the target from the real
// repository commit at the bottom of the composition chain.

// hasComposedBase reports whether the packet's worktree was cut from a composed
// commit (a synthetic commit the target does not hold).
func (p landPacket) hasComposedBase() bool { return p.rootBase != "" && p.baseSHA != p.rootBase }

// composedGroup returns every still-unhandled packet index sharing ONE composed
// base with index i, whether or not they are contiguous: an explicit
// --packet fix-p1 --packet plain --packet fix-p2 selection interleaves a plain
// packet between two fixes cut from the same composed commit, and packing the
// two fixes into one composed tree is what keeps their common base a single
// landing commit. Splitting them into two groups would merge each fix onto the
// target separately, applying the shared composed base's sibling changes twice.
func composedGroup(todo []landPacket, handled []bool, i int) []int {
	base, root := todo[i].baseSHA, todo[i].rootBase
	group := []int{i}
	for j := i + 1; j < len(todo); j++ {
		if handled[j] || todo[j].baseSHA != base || todo[j].rootBase != root {
			continue
		}
		group = append(group, j)
	}
	return group
}

// composedGroupTempMsg is the intermediate "land tmp" commit message a composed
// group carries when the landing mode commits nothing of its own: one packet
// names itself, a group names its size.
func composedGroupTempMsg(id string, size int) string {
	if size == 1 {
		return "drover: land tmp " + id
	}
	return fmt.Sprintf("drover: land tmp composed %d packets", size)
}

// composedGroupCommitMsg names the landing commit of one composed group: a
// single packet keeps its own message (its args.json commit_message, its
// superseded packet's, or the default), while a group of packets landing
// together gets one "composed N packets" commit because there is no single
// packet to name.
func composedGroupCommitMsg(o landOpts, p landPacket, size int, runID string) string {
	if size == 1 {
		return o.packetCommitMsg(p, runID)
	}
	return landCommitMsg(fmt.Sprintf("composed %d packets", size), runID)
}

// composeComposedGroup composes a group of packets cut from ONE composed base C
// into a single tree and merges the whole group onto cur, using the real
// repository commit at the bottom of C's chain as the merge base (never C
// itself, which no target holds). Each packet is snapshotted against C and
// tamper-checked against its verified TreeOID first, so a post-verify edit
// refuses the landing exactly as it does for a plain packet.
func composeComposedGroup(ctx context.Context, m *meta, todo []landPacket, group []int, cur string) (string, error) {
	base, root := todo[group[0]].baseSHA, todo[group[0]].rootBase
	groupCur := base
	for _, idx := range group {
		p := &todo[idx]
		tree, snap, err := checkout.Snapshot(ctx, checkout.LandPacket{ID: p.id, Worktree: p.worktree, BaseSHA: base, ChangedFiles: p.files})
		if err != nil {
			return "", err
		}
		p.treeOID = tree
		if p.verify != nil && p.verify.TreeOID != "" && tree != p.verify.TreeOID {
			return "", fmt.Errorf("packet %s: content changed after herder verify (tree %s, verified %s); refusing as tampered",
				p.id, shortSHA(tree), shortSHA(p.verify.TreeOID))
		}
		merged, err := checkout.MergeOnto(ctx, m.Repo, base, groupCur, snap)
		if err != nil {
			var lc *checkout.LandConflict
			if errors.As(err, &lc) {
				return "", fmt.Errorf("packet %s conflicts with the composed base: %s", p.id, strings.Join(lc.Paths, ", "))
			}
			return "", err
		}
		if groupCur, err = checkout.CommitTree(ctx, m.Repo, merged, []string{groupCur}, "drover: land tmp "+p.id); err != nil {
			return "", err
		}
	}
	merged, err := checkout.MergeOnto(ctx, m.Repo, root, cur, groupCur)
	if err != nil {
		var lc *checkout.LandConflict
		if errors.As(err, &lc) {
			return "", fmt.Errorf("composed base %s conflicts with the target: %s", shortSHA(base), strings.Join(lc.Paths, ", "))
		}
		return "", err
	}
	return merged, nil
}

// hasCoveredChanges reports whether the packet's composed base carries sibling
// changes, which make a packet with no changed files of its own landable.
func (p landPacket) hasCoveredChanges() bool { return len(p.covered) > 0 }

// effectiveFiles is the file set a landing compares for overlap: the packet's
// own changed files, plus — for a composed packet — every sibling change its
// composed base already carries, because landing the packet lands those too.
func (p landPacket) effectiveFiles() []string {
	if !p.hasCoveredChanges() {
		return p.files
	}
	return append(slices.Clone(p.files), coveredFiles(p.covered)...)
}

// effectiveChecks is the check set a landing must verify for the packet: its
// own checks plus every covered source's journaled checks.
func (p landPacket) effectiveChecks() []string {
	if !p.hasCoveredChanges() {
		return p.checks
	}
	return append(slices.Clone(p.checks), coveredChecks(p.covered)...)
}

// coveredChecks is the union of every covered source's journaled checks: the
// checks a composed landing's combined verification has to re-run.
func coveredChecks(covered []coveredSource) []string {
	var out []string
	for _, c := range covered {
		out = append(out, c.Checks...)
	}
	return out
}

// coveredFiles is the union of every covered source's journaled changed files:
// the files a composed packet effectively lands, its own plus every sibling's
// its composed base carries.
func coveredFiles(covered []coveredSource) []string {
	var out []string
	for _, c := range covered {
		out = append(out, c.ChangedFiles...)
	}
	return out
}
