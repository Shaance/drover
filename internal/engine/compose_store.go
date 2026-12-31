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
//
// Stop latching is checked twice: before cfg.Compose starts (so a stopped
// workflow never writes a composed object) and again under r.mu immediately
// before the pack and the sidecar are written (so a stop that latched while
// the git work was running is never persisted).
func (r *runner) composeAndReplay(t *starlark.Thread, path, rootBase string, sources []ComposeSource) (starlark.Value, error) {
	if err := r.composeStop(); err != nil {
		return nil, err
	}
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
		// A replayed record authorizes a commit only when every field still
		// matches the journal-derived call it claims to replay: a tampered
		// sidecar can then never pin a script's base= to a commit this run
		// did not produce.
		if err := validateComposition(rec, path, rootBase, sources); err != nil {
			return nil, r.fail(fmt.Errorf("compose_tree: %w", err))
		}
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
	rec := ComposedTree{Key: key, Path: path, BaseSHA: rootBase, CommitOID: commitOID, TreeOID: treeOID, Sources: sources}
	if err := r.persistComposition(rec, pack); err != nil {
		return nil, r.fail(fmt.Errorf("compose_tree: %w", err))
	}
	return compositionResult(t, commitOID, treeOID, rootBase, runIDs)
}

// composeStop is the stop-latch gate for compose_tree(): a cancelled context
// or a latched stop refuses the composition before any git object is written.
func (r *runner) composeStop() error {
	if err := r.ctx.Err(); err != nil {
		return r.fail(err)
	}
	if r.isStopped() {
		return r.fail(stoppedError{"workflow already stopping"})
	}
	return nil
}

// persistComposition writes one composed packfile and upserts rec into the
// run's sidecar under r.mu, holding the lock across the stop re-check, the
// pack write, the read/upsert/write of compositions.json and the base= gate
// registration, so two concurrent compose_tree() calls cannot drop each
// other's entry and a stop latched during the git work can never persist a
// composition. The stop is re-checked BEFORE either write.
func (r *runner) persistComposition(rec ComposedTree, pack []byte) error {
	packPath := ComposedPackPath(r.cfg.RunDir, rec.Key)
	r.mu.Lock()
	defer r.mu.Unlock()
	if err := r.ctx.Err(); err != nil {
		return err
	}
	if r.stopped {
		return stoppedError{"workflow already stopping"}
	}
	if err := os.MkdirAll(filepath.Dir(packPath), 0o700); err != nil {
		return fmt.Errorf("composed dir: %w", err)
	}
	if err := atomicfile.Write(packPath, pack, 0o600); err != nil {
		return fmt.Errorf("writing pack: %w", err)
	}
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
// the exact same commit without re-reading any worktree. The record's tree is
// passed along so the git layer can verify the restored commit still hashes
// to the tree the sidecar recorded.
func (r *runner) ensureComposed(rec ComposedTree) error {
	if r.cfg.EnsureComposed == nil {
		return fmt.Errorf("no EnsureComposed configured (engine Config.EnsureComposed)")
	}
	if err := r.cfg.EnsureComposed(r.ctx, rec.CommitOID, rec.TreeOID, ComposedPackPath(r.cfg.RunDir, rec.Key)); err != nil {
		return err
	}
	r.mu.Lock()
	r.composed[rec.CommitOID] = true
	r.mu.Unlock()
	return nil
}

// validateComposition checks a replayed sidecar record against the
// journal-derived call it claims to replay: the key match alone is not
// enough, because a sidecar edited by hand can name any commit OID it likes
// and the replay would then report — and authorize as base= — a commit this
// run never produced. Every field is compared; every OID must be a pinned
// 40-char SHA.
func validateComposition(rec ComposedTree, path, rootBase string, sources []ComposeSource) error {
	bad := func(format string, args ...any) error {
		return fmt.Errorf("compositions.json record for %s: "+format, append([]any{path}, args...)...)
	}
	switch {
	case rec.Path != path:
		return bad("path %q, want %q", rec.Path, path)
	case rec.BaseSHA != rootBase:
		return bad("base_sha %q, want %q", rec.BaseSHA, rootBase)
	case !isPinnedSHA(rec.CommitOID):
		return bad("commit_oid %q is not a pinned 40-char commit", rec.CommitOID)
	case !isPinnedSHA(rec.TreeOID):
		return bad("tree_oid %q is not a pinned 40-char tree", rec.TreeOID)
	case len(rec.Sources) != len(sources):
		return bad("sources %d, want %d", len(rec.Sources), len(sources))
	}
	for i, want := range sources {
		got := rec.Sources[i]
		switch {
		case got.CallPath != want.CallPath:
			return bad("sources[%d].call_path %q, want %q", i, got.CallPath, want.CallPath)
		case got.CallKey != want.CallKey:
			return bad("sources[%d].call_key %q, want %q", i, got.CallKey, want.CallKey)
		case got.Attempt != want.Attempt:
			return bad("sources[%d].attempt %d, want %d", i, got.Attempt, want.Attempt)
		case got.HerderRunID != want.HerderRunID:
			return bad("sources[%d].herder_run_id %q, want %q", i, got.HerderRunID, want.HerderRunID)
		case got.BaseSHA != want.BaseSHA:
			return bad("sources[%d].base_sha %q, want %q", i, got.BaseSHA, want.BaseSHA)
		case got.TreeOID != want.TreeOID:
			return bad("sources[%d].tree_oid %q, want %q", i, got.TreeOID, want.TreeOID)
		}
	}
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
