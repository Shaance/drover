package engine

import (
	"fmt"
	"os"
	"path/filepath"
	"slices"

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
//
// key is passed through to cfg.Compose and, like path, is part of the
// deterministic commit message the composer writes (ComposedCommitMessage), so
// the composed commit OID is bound to the journal-derived source identity the
// key hashes.
func (r *runner) composeAndReplay(t *starlark.Thread, path, rootBase string, sources []ComposeSource) (starlark.Value, error) {
	if err := r.composeStop(); err != nil {
		return nil, err
	}
	key := ComposeKey(path, rootBase, sources)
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
	commitOID, treeOID, pack, err := r.cfg.Compose(r.ctx, key, path, rootBase, sources)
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
//
// The composed directory and the packfile are the only paths compose_tree()
// writes, and the pack holds composed content a git layer later trusts: a
// pre-existing symlink at either is refused, and the resolved directory must
// still be <realRunDir>/composed, so a link planted inside the run directory
// can never redirect the write outside it.
func (r *runner) persistComposition(rec ComposedTree, pack []byte) error {
	packPath, err := ComposedPackPath(r.cfg.RunDir, rec.Key)
	if err != nil {
		return err
	}
	composedDir := filepath.Join(r.cfg.RunDir, "composed")
	r.mu.Lock()
	defer r.mu.Unlock()
	if err := r.ctx.Err(); err != nil {
		return err
	}
	if r.stopped {
		return stoppedError{"workflow already stopping"}
	}
	if err := checkComposedDir(r.cfg.RunDir, composedDir); err != nil {
		return err
	}
	if fi, err := os.Lstat(packPath); err == nil && (fi.Mode()&os.ModeSymlink != 0 || !fi.Mode().IsRegular()) {
		return fmt.Errorf("composed pack %s is not a regular file (%s); refusing to overwrite it", packPath, fi.Mode())
	} else if err != nil && !os.IsNotExist(err) {
		return fmt.Errorf("composed pack %s: %w", packPath, err)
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

// checkComposedDir prepares <runDir>/composed for a pack write: an existing
// entry must be a real directory (never a symlink), a missing one is created,
// and the resolved directory must be <realRunDir>/composed, so the packfile
// this run is about to write and later trust cannot land outside the run
// directory. The run directory is resolved too, so a symlinked state directory
// (a legitimate layout) still validates.
func checkComposedDir(runDir, composedDir string) error {
	if fi, err := os.Lstat(composedDir); err == nil {
		if fi.Mode()&os.ModeSymlink != 0 {
			return fmt.Errorf("composed dir %s is a symlink; refusing to write compositions outside the run directory", composedDir)
		}
		if !fi.IsDir() {
			return fmt.Errorf("composed dir %s is not a directory (%s); refusing", composedDir, fi.Mode())
		}
	} else if !os.IsNotExist(err) {
		return fmt.Errorf("composed dir %s: %w", composedDir, err)
	} else if err := os.Mkdir(composedDir, 0o700); err != nil {
		return fmt.Errorf("composed dir: %w", err)
	}
	realRun, err := filepath.EvalSymlinks(runDir)
	if err != nil {
		return fmt.Errorf("composed dir: resolving run directory %s: %w", runDir, err)
	}
	realComposed, err := filepath.EvalSymlinks(composedDir)
	if err != nil {
		return fmt.Errorf("composed dir: %w", err)
	}
	if want := filepath.Join(realRun, "composed"); realComposed != want {
		return fmt.Errorf("composed dir resolves to %s, want %s; refusing to write compositions outside the run directory", realComposed, want)
	}
	return nil
}

// ensureComposed makes sure the sidecar record's commit exists in the
// repository object database, restoring it from the run's own pack when it
// does not: a `git gc --prune=now` after the packet worktrees were cleaned
// takes the unreferenced composed commit, and the replay must still return
// the exact same commit without re-reading any worktree. The whole record is
// passed along so the git layer can verify the pack really carries the commit
// and that the commit reproduces from the recorded tree, base and message.
func (r *runner) ensureComposed(rec ComposedTree) error {
	if r.cfg.EnsureComposed == nil {
		return fmt.Errorf("no EnsureComposed configured (engine Config.EnsureComposed)")
	}
	packPath, err := ComposedPackPath(r.cfg.RunDir, rec.Key)
	if err != nil {
		return err
	}
	if err := r.cfg.EnsureComposed(r.ctx, rec, packPath); err != nil {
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
		// The worktree and the derived path/check lists are what the git
		// layer and the landing guard act on, so a replayed record must
		// carry exactly today's values: a sidecar naming another worktree
		// would point a tampered record at content this run never composed.
		case got.Worktree != want.Worktree:
			return bad("sources[%d].worktree %q, want %q", i, got.Worktree, want.Worktree)
		case !slices.Equal(got.ChangedFiles, want.ChangedFiles):
			return bad("sources[%d].changed_files %v, want %v", i, got.ChangedFiles, want.ChangedFiles)
		case !slices.Equal(got.Checks, want.Checks):
			return bad("sources[%d].checks %v, want %v", i, got.Checks, want.Checks)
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
// the ordinary behavior, but an explicit base= (even an empty one) is
// composition syntax a pre-v8 run must refuse, so explicit is checked before
// the empty case; a non-empty base must be a commit compose_tree() produced
// in this run, so a script can never pin a call to an arbitrary or unverified
// git ref.
func (r *runner) composeBase(kind, base string, explicit bool) error {
	if explicit && r.cfg.DisableComposition {
		return fmt.Errorf("%s: base= is disabled for this run (pre-v8 run)", kind)
	}
	if base == "" {
		return nil
	}
	if !r.isComposedCommit(base) {
		return fmt.Errorf("%s: base %q was not produced by compose_tree() in this run", kind, base)
	}
	return nil
}

// baseSet reports whether kwargs passes the named keyword at all: an explicit
// base="" is a base= for the pre-v8 gate, distinct from omitting the option.
func baseSet(kwargs []starlark.Tuple, name string) bool {
	for _, kv := range kwargs {
		if s, ok := starlark.AsString(kv[0]); ok && s == name {
			return true
		}
	}
	return false
}
