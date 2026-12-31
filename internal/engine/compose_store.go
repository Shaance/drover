package engine

import (
	"fmt"
	"os"
	"path/filepath"

	"github.com/Shaance/drover/internal/atomicfile"
	"go.starlark.net/starlark"
)

// compose_store.go holds the persistence half of compose_tree(): the sidecar
// upsert, the pack-backed restore that lets a resume replay a composed commit
// after `git gc --prune=now`, and the base= gate that only accepts a commit
// this run's compose_tree() produced.

// composeAndReplay resolves one compose_tree() result: an existing sidecar
// record with the same key replays its commit (restoring it from the run's
// pack when git no longer holds it, without touching any packet worktree);
// otherwise cfg.Compose builds the commit outside r.mu and the pack and
// sidecar entry are written pack-first so a crash between them can never
// leave a sidecar record whose commit has no pack.
func (r *runner) composeAndReplay(t *starlark.Thread, path, rootBase string, sources []ComposeSource) (starlark.Value, error) {
	key := composeKey(path, rootBase, sources)
	recs, err := ReadCompositions(r.cfg.RunDir)
	if err != nil {
		return nil, r.fail(fmt.Errorf("compose_tree: %w", err))
	}
	runIDs := make([]string, 0, len(sources))
	for _, s := range sources {
		runIDs = append(runIDs, s.HerderRunID)
	}
	if rec, ok := findComposition(recs, key); ok {
		if err := r.ensureComposed(rec); err != nil {
			return nil, r.fail(fmt.Errorf("compose_tree: %w", err))
		}
		return compositionResult(t, rec.CommitOID, rec.TreeOID, rec.BaseSHA, runIDs)
	}
	// Fresh composition: the git work runs outside r.mu so concurrent
	// script threads are not blocked while the object database is written.
	commitOID, treeOID, pack, err := r.cfg.Compose(r.ctx, path, rootBase, sources)
	if err != nil {
		return nil, r.fail(fmt.Errorf("compose_tree: %w", err))
	}
	packPath := composedPackPath(r.cfg.RunDir, key)
	if err := os.MkdirAll(filepath.Dir(packPath), 0o700); err != nil {
		return nil, r.fail(fmt.Errorf("compose_tree: composed dir: %w", err))
	}
	if err := atomicfile.Write(packPath, pack, 0o600); err != nil {
		return nil, r.fail(fmt.Errorf("compose_tree: writing pack: %w", err))
	}
	rec := ComposedTree{Key: key, Path: path, BaseSHA: rootBase, CommitOID: commitOID, TreeOID: treeOID, Sources: sources}
	// Re-read the sidecar under r.mu before upserting: a concurrent sibling
	// thread may have composed and persisted another entry meanwhile, and the
	// sidecar is one document that must keep every entry.
	if err := r.persistComposition(rec); err != nil {
		return nil, r.fail(fmt.Errorf("compose_tree: %w", err))
	}
	return compositionResult(t, commitOID, treeOID, rootBase, runIDs)
}

// persistComposition upserts rec into the run's sidecar under r.mu, holding
// the lock across the read/upsert/write so two concurrent compose_tree() calls
// cannot drop each other's entry, then records rec.CommitOID as a commit
// scripts may pin base= to.
func (r *runner) persistComposition(rec ComposedTree) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	recs, err := ReadCompositions(r.cfg.RunDir)
	if err != nil {
		return err
	}
	if err := writeCompositions(r.cfg.RunDir, upsertComposition(recs, rec)); err != nil {
		return fmt.Errorf("writing compositions.json: %w", err)
	}
	r.composed[rec.CommitOID] = true
	return nil
}

// ensureComposed makes sure the sidecar record's commit exists in the
// repository object database, restoring it from the run's own pack when it
// does not: a `git gc --prune=now` after the packet worktrees were cleaned
// takes the unreferenced composed commit, and the replay must still return
// the exact same commit without re-reading any worktree.
func (r *runner) ensureComposed(rec ComposedTree) error {
	if r.cfg.EnsureComposed == nil {
		return fmt.Errorf("no EnsureComposed configured (engine Config.EnsureComposed)")
	}
	if err := r.cfg.EnsureComposed(r.ctx, rec.CommitOID, composedPackPath(r.cfg.RunDir, rec.Key)); err != nil {
		return err
	}
	r.mu.Lock()
	r.composed[rec.CommitOID] = true
	r.mu.Unlock()
	return nil
}

// findComposition returns the sidecar record for key.
func findComposition(recs []ComposedTree, key string) (ComposedTree, bool) {
	for _, rec := range recs {
		if rec.Key == key {
			return rec, true
		}
	}
	return ComposedTree{}, false
}

// upsertComposition replaces any existing record for rec.Key, keeping every
// other entry, so the sidecar is one append-only document per run.
func upsertComposition(recs []ComposedTree, rec ComposedTree) []ComposedTree {
	out := make([]ComposedTree, 0, len(recs)+1)
	replaced := false
	for _, existing := range recs {
		if existing.Key == rec.Key {
			out = append(out, rec)
			replaced = true
			continue
		}
		out = append(out, existing)
	}
	if !replaced {
		out = append(out, rec)
	}
	return out
}

// compositionResult builds the frozen dict compose_tree() returns.
func compositionResult(t *starlark.Thread, commit, tree, base string, runIDs []string) (starlark.Value, error) {
	srcs := make([]starlark.Value, 0, len(runIDs))
	for _, id := range runIDs {
		srcs = append(srcs, starlark.String(id))
	}
	d := starlark.NewDict(4)
	for _, kv := range []struct {
		k string
		v starlark.Value
	}{
		{"commit", starlark.String(commit)},
		{"tree", starlark.String(tree)},
		{"base", starlark.String(base)},
		{"sources", starlark.NewList(srcs)},
	} {
		if err := d.SetKey(starlark.String(kv.k), kv.v); err != nil {
			return nil, fmt.Errorf("compose_tree: %w", err)
		}
	}
	d.Freeze()
	return d, nil
}

// isComposedCommit reports whether commit was produced by compose_tree() in
// this run, the only SHA a script may pass as base=. A locked read: the map
// is written under r.mu by compose_tree() and its replay.
func (r *runner) isComposedCommit(commit string) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.composed[commit]
}

// composeBase validates a script's opt-in base= argument: an empty base is
// the ordinary behavior; a non-empty one must be a commit compose_tree()
// produced in this run, so a script can never pin a call to an arbitrary or
// unverified git ref.
func (r *runner) composeBase(kind, base string) error {
	if base == "" {
		return nil
	}
	if r.cfg.DisableComposition {
		return fmt.Errorf("%s: base= is disabled for this run (pre-v8 run)", kind)
	}
	if !r.isComposedCommit(base) {
		return fmt.Errorf("%s: base %q was not produced by compose_tree() in this run", kind, base)
	}
	return nil
}
