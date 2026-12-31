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
			p := checkout.LandPacket{ID: src.CallPath, Worktree: src.Worktree, BaseSHA: src.BaseSHA, ChangedFiles: src.ChangedFiles}
			merged, _, err := composeMerge(ctx, m.Repo, p, "source", src.CallPath, src.TreeOID, cur, "the composition")
			if err != nil {
				return "", "", nil, wrapComposeErr(src.CallPath, err)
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

// composeMerge snapshots one packet's worktree against the base the packet was
// cut from, refuses content that moved off the tree its herder verify receipt
// certified (wantTree "" when the caller holds no content binding), merges the
// snapshot onto cur with that base as the merge base, and reports a merge
// conflict as the packet plus the paths it conflicts on. kind and name word the
// refusal ("packet alpha", "source main/implement0") and conflictWith names what
// the merge was onto ("the target", "the composition", "the composed base"). It
// returns the snapshot's own content binding as tree, the value a landing
// records for the landed packet.
//
// It is the one owner of that snapshot → tamper-check → merge → conflict
// sequence, so the composer, the plain landing and a composed-base landing can
// never disagree about a post-verify edit or a conflicting path.
func composeMerge(ctx context.Context, repo string, p checkout.LandPacket, kind, name, wantTree, cur, conflictWith string) (merged, tree string, err error) {
	tree, snap, err := checkout.Snapshot(ctx, p)
	if err != nil {
		return "", "", err
	}
	if wantTree != "" && tree != wantTree {
		return "", "", &composeRefusal{msg: fmt.Sprintf("%s %s: content changed after herder verify (tree %s, verified %s); refusing as tampered",
			kind, name, shortSHA(tree), shortSHA(wantTree))}
	}
	merged, err = checkout.MergeOnto(ctx, repo, p.BaseSHA, cur, snap)
	if err != nil {
		return "", "", conflictRefusal(fmt.Sprintf("%s %s conflicts with %s", kind, name, conflictWith), err)
	}
	return merged, tree, nil
}

// conflictRefusal renders a compose merge's *checkout.LandConflict as prefix
// plus the conflicting paths, and leaves every other failure as it is. The
// composition has one owner of that decode, so every conflicting path a landing
// reports is worded the same.
func conflictRefusal(prefix string, err error) error {
	var lc *checkout.LandConflict
	if errors.As(err, &lc) {
		return &composeRefusal{msg: prefix + ": " + strings.Join(lc.Paths, ", ")}
	}
	return err
}

// composeRefusal is a composition failure that already names what it refused —
// a tampered snapshot or a conflicting merge — so a caller that prefixes the raw
// git failures of the source it is composing leaves this one alone.
type composeRefusal struct{ msg string }

func (e *composeRefusal) Error() string { return e.msg }

// wrapComposeErr prefixes a composition's git failure with the source it came
// from, which is what makes "source main/implement0: git add: ..." name the
// packet.
func wrapComposeErr(name string, err error) error {
	var refusal *composeRefusal
	if errors.As(err, &refusal) {
		return refusal
	}
	return fmt.Errorf("source %s: %w", name, err)
}

// compositionIndex is the run's composition sidecar indexed by the composed
// commit naming it: the one shape every reader of the sidecar shares (the
// landing DAG, the reverify base restore and the read-only diff views), so two
// records claiming one commit fail closed everywhere instead of the first
// match winning in some paths and refusing in others.
type compositionIndex map[string]engine.ComposedTree

// readCompositionIndex reads the run's sidecar and indexes it by composed
// commit. A duplicate record fails closed: two records claiming one commit name
// two different compositions of the same base, and no reader can tell which one
// a landing would then read.
func readCompositionIndex(runDir string) (compositionIndex, error) {
	recs, err := engine.ReadCompositions(runDir)
	if err != nil {
		return nil, err
	}
	idx := make(compositionIndex, len(recs))
	for _, rec := range recs {
		if prev, ok := idx[rec.CommitOID]; ok {
			return nil, fmt.Errorf("compositions.json records composed commit %s twice (%s, %s); refusing",
				shortSHA(rec.CommitOID), prev.Path, rec.Path)
		}
		idx[rec.CommitOID] = rec
	}
	return idx, nil
}

// composed reports whether commitOID is a recorded composed commit.
func (c compositionIndex) composed(commitOID string) bool {
	if commitOID == "" {
		return false
	}
	_, ok := c[commitOID]
	return ok
}

// composedRecord returns the composition sidecar record whose composed commit
// is commitOID, if any: the lookup a composed base reads through when it holds
// no composition DAG of its own, read through the same index every reader
// shares.
func composedRecord(runDir, commitOID string) (engine.ComposedTree, bool, error) {
	if commitOID == "" {
		return engine.ComposedTree{}, false, nil
	}
	idx, err := readCompositionIndex(runDir)
	if err != nil {
		return engine.ComposedTree{}, false, err
	}
	rec, ok := idx[commitOID]
	return rec, ok, nil
}

// unrecordedComposedBase reports whether base is a packet base that only
// compose_tree() could have produced — it differs from the run's own base on a
// v8+ run — and that the run's sidecar does not record. The sidecar is a file
// the operator or a crash can delete, and a composed commit is
// indistinguishable from an ordinary one once the record naming it is gone, so
// the one rule both the landing's composition DAG and the reverify base restore
// fail closed on lives here, each with its own wording.
func unrecordedComposedBase(m *meta, idx compositionIndex, base string) bool {
	return m.Version >= metaVersionComposed && base != "" && base != m.baseSHA() && !idx.composed(base)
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
	idx, err := readCompositionIndex(runDir)
	if err != nil {
		return err
	}
	rec, ok := idx[baseSHA]
	if !ok {
		if unrecordedComposedBase(m, idx, baseSHA) {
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
	if m.isDirtyBase() && baseSHA == m.BaseCommit {
		return snapshotPackPath(runDir), nil
	}
	rec, ok, err := composedRecord(runDir, baseSHA)
	if err != nil || !ok {
		return "", err
	}
	return engine.ComposedPackPath(runDir, rec.Key)
}
