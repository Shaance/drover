package checkout

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strings"
	"syscall"

	"github.com/Shaance/drover/internal/atomicfile"
)

// dirtydelta.go applies the delta between a dirty checkpoint's snapshot commit
// and the composed final tree onto the working tree. The live index is never
// opened for writing, and every path of the delta is validated before the
// first byte touches a user file: content is materialized into a scratch
// directory first, so any refusal or cancellation leaves the checkout exactly
// as it was.

// deltaStatus is the letter git diff-tree --no-renames reports for a delta
// entry: typed so no consumer compares against a literal no producer emits, and
// validated once at parse time so consumers switch with no fallback arm.
type deltaStatus byte

const (
	deltaAdded    deltaStatus = 'A'
	deltaDeleted  deltaStatus = 'D'
	deltaModified deltaStatus = 'M'
	deltaTypeChg  deltaStatus = 'T'
)

// parseDeltaStatus reads diff-tree's status letter, refusing anything outside
// the set: a future git status this package does not handle must fail the
// landing rather than fall into a consumer's wrong branch.
func parseDeltaStatus(repo, letter string) (deltaStatus, error) {
	if len(letter) == 1 {
		switch s := deltaStatus(letter[0]); s {
		case deltaAdded, deltaDeleted, deltaModified, deltaTypeChg:
			return s, nil
		}
	}
	return 0, fmt.Errorf("checkout %s: unsupported diff-tree status %q", repo, letter)
}

// dirtyDelta is one entry of the diff between the snapshot commit and the
// final composed tree. mode and oid describe the destination (the composed)
// side, srcMode the source (the snapshot) side.
type dirtyDelta struct {
	status                   deltaStatus
	srcMode, mode, oid, path string
}

// dirtyDeltaEntries parses `git diff-tree -r -z --no-renames <from> <to>` into
// entries, preserving the raw path bytes. diff-tree reads only the object
// database, so the index and working tree are never consulted; renames are off,
// so a rename arrives as a delete plus an add. Both the source and the
// destination mode are kept: a gitlink on either side (a submodule deleted,
// added, moved or swapped for a file) is refused before anything is written.
func dirtyDeltaEntries(ctx context.Context, repo, from, to string) ([]dirtyDelta, error) {
	out, err := gitOut(ctx, repo, nil, "diff-tree", "-r", "-z", "--no-renames", from, to)
	if err != nil {
		return nil, fmt.Errorf("checkout %s: %w", repo, err)
	}
	fields := strings.Split(out, "\x00")
	var entries []dirtyDelta
	for i := 0; i+1 < len(fields); i += 2 {
		meta, p := fields[i], fields[i+1]
		if p == "" {
			continue
		}
		// ":[srcmode] <dstmode> <srcoid> <dstoid> <status>"
		parts := strings.Split(strings.TrimPrefix(meta, ":"), " ")
		if len(parts) != 5 {
			return nil, fmt.Errorf("checkout %s: unexpected diff entry %q", repo, meta)
		}
		status, err := parseDeltaStatus(repo, parts[4])
		if err != nil {
			return nil, err
		}
		entries = append(entries, dirtyDelta{status: status, srcMode: parts[0], mode: parts[1], oid: parts[3], path: p})
	}
	return entries, nil
}

// isCaseInsensitiveRepo reports whether repo's git directory sits on a
// case-insensitive filesystem, where `README.md` and `readme.md` are one file:
// `.git/head` then stats the very same file as `.git/HEAD`, while a
// case-sensitive filesystem refuses the lowercase name. The git directory is
// resolved through rev-parse because a linked worktree's `.git` is a file.
func isCaseInsensitiveRepo(ctx context.Context, repo string) bool {
	gd, err := gitDir(ctx, repo)
	if err != nil {
		return false
	}
	fi1, err1 := os.Stat(filepath.Join(gd, "HEAD"))
	fi2, err2 := os.Stat(filepath.Join(gd, "head"))
	return err1 == nil && err2 == nil && os.SameFile(fi1, fi2)
}

// clashPath reports the listed path p collides with, if any: p equals a listed
// path or is a file or directory ancestor of one (either direction), the
// exact-or-prefix test a landing collision must use, so a path can never
// replace a directory of another path or nest inside a file. With fold set,
// both sides are case-folded, so `readme.md` collides with an ignored
// `README.md` on a case-insensitive filesystem. It returns the listed path so a
// refusal can name the file that is actually on disk.
func clashPath(list []string, p string, fold bool) (string, bool) {
	for _, q := range list {
		a, b := p, q
		if fold {
			a, b = strings.ToLower(a), strings.ToLower(b)
		}
		if b == a || strings.HasPrefix(a, b+"/") || strings.HasPrefix(b, a+"/") {
			return q, true
		}
	}
	return "", false
}

// landWrite is one path a landing would write: its path, and whether the landing
// deletes it (a deletion leaves nothing on disk to overwrite).
type landWrite struct {
	path   string
	delete bool
}

// refuseClashes refuses a landing whose writes collide with a staged path or
// with may (which the refusal names what): the one owner of the collision rule
// — exact path or an ancestor transition either way, case-folded on a
// case-insensitive filesystem — for both landing shapes. may and staged are the
// paths already on disk, so the refusal names the file the user has to move,
// not the incoming path the composition would write there.
func refuseClashes(ctx context.Context, repo string, writes []landWrite, staged, may []string, what string) error {
	if len(writes) == 0 {
		return nil
	}
	fold := isCaseInsensitiveRepo(ctx, repo)
	seen := map[string]bool{}
	var clashes []string
	for _, w := range writes {
		if existing, ok := clashPath(staged, w.path, fold); ok {
			return fmt.Errorf("cannot land onto staged path %q; unstage or commit staged changes first", existing)
		}
		if w.delete {
			continue
		}
		if existing, ok := clashPath(may, w.path, fold); ok && !seen[existing] {
			seen[existing] = true
			clashes = append(clashes, existing)
		}
	}
	if len(clashes) > 0 {
		return fmt.Errorf("target has %s files landing would overwrite: %s", what, strings.Join(clashes, ", "))
	}
	return nil
}

// CheckDirtyDeltaCollisions refuses a dirty-delta landing that would write over
// a staged or ignored path. A staged path refuses outright — the landing must
// never conflate the user's staged work with the packet's delta. An ignored
// path refuses when the delta adds or modifies it. A non-ignored untracked file
// the snapshot commit already captured is not in the delta at all, so it never
// false-collides.
func CheckDirtyDeltaCollisions(ctx context.Context, repo, snapshotCommit, finalTree string) error {
	ctx = withHookIsolation(ctx, repo)
	delta, err := dirtyDeltaEntries(ctx, repo, snapshotCommit, finalTree)
	if err != nil {
		return err
	}
	if len(delta) == 0 {
		return nil
	}
	staged, err := StagedPaths(ctx, repo)
	if err != nil {
		return err
	}
	ignored, err := IgnoredPaths(ctx, repo)
	if err != nil {
		return err
	}
	writes := make([]landWrite, 0, len(delta))
	for _, d := range delta {
		writes = append(writes, landWrite{path: d.path, delete: d.status == deltaDeleted})
	}
	return refuseClashes(ctx, repo, writes, staged, ignored, "ignored")
}

// VerifyDirtyDeltaApplied reports whether the working tree already carries the
// delta between snapshotCommit and finalTree, the postcondition a dirty
// landing has to prove. It never re-snapshots the whole checkout: `git add -A`
// under a .gitignore the landing itself introduced reclassifies files the
// landing never touched, so a whole-tree comparison would fail a landing that
// applied exactly its delta. Instead each delta path is checked against the
// filesystem, and the delta's effect on the snapshot tree is recomputed in a
// scratch index: the deletions dropped, the adds and modifications force-added
// as literal paths, and the resulting tree compared with finalTree.
func VerifyDirtyDeltaApplied(ctx context.Context, repo, snapshotCommit, finalTree string) (bool, error) {
	ctx = withHookIsolation(ctx, repo)
	delta, err := dirtyDeltaEntries(ctx, repo, snapshotCommit, finalTree)
	if err != nil {
		return false, err
	}
	if len(delta) == 0 {
		return true, nil
	}
	// writeParents holds every ancestor directory of an added, modified or
	// type-changed path. A `D foo` whose path now holds a directory is the
	// file-to-directory half of the very same delta (`A foo/bar.txt`), so the
	// directory at foo proves the deletion applied, not that it failed.
	writeParents := map[string]bool{}
	for _, d := range delta {
		if d.status == deltaDeleted {
			continue
		}
		for dir := path.Dir(d.path); dir != "." && dir != "/"; dir = path.Dir(dir) {
			writeParents[dir] = true
		}
	}
	var deleted, present []string
	for _, d := range delta {
		fi, gone, err := deltaPathAt(repo, d.path)
		if err != nil {
			return false, err
		}
		if d.status == deltaDeleted {
			// A `D foo` whose path now holds a directory is the
			// file-to-directory half of the same delta (`A foo/bar.txt`), so
			// that directory proves the deletion applied.
			if !gone && !(fi.IsDir() && writeParents[d.path]) {
				return false, nil // the path the delta deletes is still there
			}
			deleted = append(deleted, d.path)
			continue
		}
		// An added, modified or type-changed path must be a file on disk: a
		// directory there is not something the delta wrote, and `git add -f`
		// would pull its whole subtree into the compared tree.
		if gone || fi.IsDir() {
			return false, nil
		}
		present = append(present, d.path)
	}
	got, err := deltaTreeOf(ctx, repo, snapshotCommit, finalTree, deleted, present)
	if err != nil {
		return false, err
	}
	return got == finalTree, nil
}

// deltaTreeOf builds the tree snapshotCommit would have once the listed paths
// were deleted and the listed paths added or modified on disk. Every git call
// runs against a scratch index and names its paths literally, so the checkout's
// own index is untouched and no ignore rule can pull an unrelated file into the
// result.
func deltaTreeOf(ctx context.Context, repo, snapshotCommit, finalTree string, deleted, present []string) (string, error) {
	fa, _, err := filterArgs(ctx, repo)
	if err != nil {
		return "", err
	}
	var tree string
	err = withScratchIndex(ctx, repo, "", snapshotCommit, func(s scratchIdx) error {
		return buildDeltaTree(ctx, repo, s.env(), fa, finalTree, deleted, present, &tree)
	})
	if err != nil {
		return "", err
	}
	return tree, nil
}

// buildDeltaTree writes the compared tree of the delta into *tree: the deleted
// paths dropped from the scratch index, the present ones added on disk.
func buildDeltaTree(ctx context.Context, repo string, env, fa []string, finalTree string, deleted, present []string, tree *string) error {
	if len(deleted) > 0 {
		cmd := gitCmd(ctx, repo, env, slices.Concat(fa, []string{"update-index", "-z", "--force-remove", "--stdin"})...)
		cmd.Stdin = strings.NewReader(strings.Join(deleted, "\x00") + "\x00")
		var errBuf bytes.Buffer
		cmd.Stderr = &errBuf
		if err := cmd.Run(); err != nil {
			return fmt.Errorf("checkout %s: git update-index: %w: %s", repo, err, strings.TrimSpace(errBuf.String()))
		}
	}
	if len(present) > 0 {
		// The attributes come from finalTree, exactly as stageDirtyWrites
		// reads them for checkout-index: `git add` must eol-normalize each
		// path with the rules the composed tree carries, not the rules of the
		// checkout being compared, or a landing that moves .gitattributes
		// would compare its own result against a differently-normalized tree.
		cmd := gitCmd(ctx, repo, env, slices.Concat(fa,
			[]string{"--attr-source=" + finalTree, "-c", "core.symlinks=true", "add", "-f", "--pathspec-from-file=-", "--pathspec-file-nul"})...)
		cmd.Stdin = strings.NewReader(strings.Join(present, "\x00") + "\x00")
		var errBuf bytes.Buffer
		cmd.Stderr = &errBuf
		if err := cmd.Run(); err != nil {
			return fmt.Errorf("checkout %s: git add: %w: %s", repo, err, strings.TrimSpace(errBuf.String()))
		}
	}
	out, err := gitOut(ctx, repo, env, slices.Concat(fa, []string{"write-tree"})...)
	if err != nil {
		return fmt.Errorf("checkout %s: write-tree: %w", repo, err)
	}
	*tree = strings.TrimSpace(out)
	return nil
}

// dirtyWrite is one validated delta write, held back until every path of the
// landing has been checked. mode and oid describe the destination (composed)
// side, srcMode the source (snapshot) side: a modification that leaves the
// mode alone is a content-only edit, which must not move physical permissions
// in a checkout whose core.fileMode is false.
type dirtyWrite struct {
	mode, srcMode, oid, path, full string
}

// PreparedDirtyDelta is a validated dirty landing whose writes are already
// materialized into a scratch staging directory: nothing in the checkout has
// been touched yet. Splitting preparation from application lets a caller run
// its last TOCTOU re-checks between the two — proving the checkout is still
// the snapshot the delta was composed from — after the expensive staging has
// already succeeded, instead of re-checking and then redoing work that could
// itself change the outcome. Callers MUST call Close to release the scratch
// directory.
type PreparedDirtyDelta struct {
	repo      string
	deletes   []string
	writes    []dirtyWrite
	stagedDir string
	cleanup   func()
}

// Close drops the scratch staging directory a prepared delta holds.
func (p *PreparedDirtyDelta) Close() {
	if p.cleanup != nil {
		p.cleanup()
	}
}

// PrepareDirtyDelta computes the delta between the snapshot commit and the
// final composed tree, validates every path, and materializes the writes into
// a scratch directory, leaving the checkout untouched. The returned value
// carries the work to be applied by Apply.
//
// Every path is validated before the first byte is written: any traversal,
// absolute path, .git segment, symlinked parent component inside repo or
// gitlink entry on either side refuses the whole landing with the working tree
// unchanged.
//
// The writes are materialized into a scratch directory through
// `git update-index` + `git checkout-index`, so git itself applies the
// checkout rules (crlf/eol, working-tree-encoding, file modes, symlinks) and
// any error or cancellation aborts before a single user file is replaced.
func PrepareDirtyDelta(ctx context.Context, repo, snapshotCommit, finalTree string) (*PreparedDirtyDelta, error) {
	ctx = withHookIsolation(ctx, repo)
	delta, err := dirtyDeltaEntries(ctx, repo, snapshotCommit, finalTree)
	if err != nil {
		return nil, err
	}
	// A gitlink on either side refuses upfront: the delta would otherwise
	// delete a submodule's worktree or write a fake file where one sits.
	for _, d := range delta {
		if d.srcMode == gitlinkMode || d.mode == gitlinkMode {
			return nil, fmt.Errorf("checkout %s: gitlink entry %q cannot be materialized into a dirty checkout", repo, d.path)
		}
	}
	deleted := map[string]bool{}
	var deletes []string
	var writes []dirtyWrite
	for _, d := range delta {
		switch d.status {
		case deltaDeleted:
			deleted[d.path] = true
			deletes = append(deletes, d.path)
		case deltaAdded, deltaModified, deltaTypeChg:
			writes = append(writes, dirtyWrite{mode: d.mode, srcMode: d.srcMode, oid: d.oid, path: d.path})
		}
	}
	// Validate every path before touching anything. A file the delta deletes
	// may sit where a later entry needs a directory (a valid file-to-directory
	// replacement), so such a parent is allowed: the deletions pass runs first
	// and frees the path.
	for i := range writes {
		full, err := safeDeltaPath(repo, writes[i].path, deleted)
		if err != nil {
			return nil, err
		}
		if err := checkDirReplaceable(repo, full, writes[i].path, deleted); err != nil {
			return nil, err
		}
		writes[i].full = full
	}
	for i, p := range deletes {
		full, err := safeDeltaPath(repo, p, deleted)
		if err != nil {
			return nil, err
		}
		deletes[i] = full
	}
	p := &PreparedDirtyDelta{repo: repo, deletes: deletes, writes: writes}
	if len(writes) > 0 {
		out, cleanup, err := stageDirtyWrites(ctx, repo, finalTree, writes)
		if err != nil {
			return nil, err
		}
		p.stagedDir, p.cleanup = out, cleanup
	}
	return p, nil
}

// Apply writes the prepared delta onto the working tree: the deletions first,
// then each materialized entry installed atomically. Deletions run before the
// installs so a deleted file frees the path a directory (or another file)
// takes over; the content itself was materialized in PrepareDirtyDelta, so a
// failure there left every user file exactly as it was.
func (p *PreparedDirtyDelta) Apply() error {
	return applyDirtyDelta(p.repo, p.stagedDir, p.deletes, p.writes)
}

// MaterializeDirtyDelta applies only the delta between the snapshot commit and
// the final composed tree onto the working tree, leaving <repo>/.git/index
// completely untouched so the user's staged work stays staged. Every path is
// validated before the first byte is written: any traversal, absolute path,
// .git segment, symlinked parent component inside repo or gitlink entry on
// either side refuses the whole landing with the working tree unchanged.
//
// The writes themselves happen in two passes. Additions, modifications and
// type changes are materialized first into a scratch directory through
// `git update-index` + `git checkout-index`, so git itself applies the
// checkout rules (crlf/eol, working-tree-encoding, file modes, symlinks) and
// any error or cancellation aborts before a single user file is replaced. Only
// then are deletions applied, followed by atomic replacements: each target is
// swapped in by rename, so there is never a missing-file window and no write
// ever follows a symlink.
func MaterializeDirtyDelta(ctx context.Context, repo, snapshotCommit, finalTree string) error {
	ctx = withHookIsolation(ctx, repo)
	p, err := PrepareDirtyDelta(ctx, repo, snapshotCommit, finalTree)
	if err != nil {
		return err
	}
	defer p.Close()
	return p.Apply()
}

// checkDirReplaceable refuses a landing that would write a file where a
// directory sits and cannot first empty it. The deletions pass removes the
// deleted entries and prunes the directories they leave empty, so a write may
// take over a directory only when every entry under it is itself deleted and
// every subdirectory holds at least one deleted entry. Anything else — a file
// the delta does not delete, an untracked empty subdirectory nothing prunes —
// leaves the directory in place and fails the install with EISDIR after the
// deletions already happened, so it refuses here instead, with the working
// tree still untouched.
func checkDirReplaceable(repo, full, rel string, deleted map[string]bool) error {
	fi, err := os.Lstat(full)
	if err != nil {
		if deltaPathAbsent(err) {
			return nil // nothing there yet: the install creates it
		}
		return fmt.Errorf("checkout %s: inspecting %s: %w", repo, rel, err)
	}
	if !fi.IsDir() {
		if !fi.Mode().IsRegular() && fi.Mode()&os.ModeSymlink == 0 {
			return fmt.Errorf("checkout %s: refusing to overwrite special file %q (%s)", repo, rel, fi.Mode().Type())
		}
		return nil
	}
	var subdirs []string
	untracked := ""
	err = filepath.WalkDir(full, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		sub, err := filepath.Rel(repo, p)
		if err != nil {
			return err
		}
		sub = filepath.ToSlash(sub)
		switch {
		case d.IsDir() && p != full:
			subdirs = append(subdirs, sub)
		case !d.IsDir() && !deleted[sub] && untracked == "":
			untracked = sub
		}
		return nil
	})
	if err != nil {
		return fmt.Errorf("checkout %s: inspecting %s: %w", repo, rel, err)
	}
	if untracked != "" {
		return fmt.Errorf("checkout %s: cannot replace directory %q with file: contains untracked entry %q", repo, rel, untracked)
	}
	// A subdirectory holding no deleted entry survives the deletions pass —
	// pruneEmptyParents only walks up from a deleted path — so it would leave
	// the directory above it in place.
	for _, d := range subdirs {
		if !hasDeletedUnder(deleted, d) {
			return fmt.Errorf("checkout %s: cannot replace directory %q with file: contains untracked entry %q", repo, rel, d)
		}
	}
	return nil
}

// deltaPathAt lstats one delta path inside repo: its FileInfo, whether nothing
// is there (a parent replaced by a file turns paths under it ENOTDIR, as absent
// as ENOENT), and an error for any other failure.
func deltaPathAt(repo, rel string) (fs.FileInfo, bool, error) {
	fi, err := os.Lstat(filepath.Join(repo, filepath.FromSlash(rel)))
	switch {
	case err == nil:
		return fi, false, nil
	case deltaPathAbsent(err):
		return nil, true, nil
	default:
		return nil, false, fmt.Errorf("checkout %s: inspecting %s: %w", repo, rel, err)
	}
}

// deltaPathAbsent reports whether an Lstat error means nothing is at the path.
// A parent that has itself been replaced by a file turns every path under it
// into ENOTDIR, which is as absent as ENOENT for the delta's purposes: the
// landing deleted those entries by replacing their parent.
func deltaPathAbsent(err error) bool {
	return errors.Is(err, fs.ErrNotExist) || errors.Is(err, syscall.ENOTDIR)
}

// hasDeletedUnder reports whether the delta deletes any entry below dir.
func hasDeletedUnder(deleted map[string]bool, dir string) bool {
	prefix := dir + "/"
	for p := range deleted {
		if strings.HasPrefix(p, prefix) {
			return true
		}
	}
	return false
}

// applyDirtyDelta runs the two mutating passes of a landing in order: apply
// the deletions, then install each write atomically from the already staged
// scratch directory. Deletions run before the installs so a deleted file frees
// the path a directory (or another file) takes over.
func applyDirtyDelta(repo, out string, deletes []string, writes []dirtyWrite) error {
	// A directory an incoming write still needs must survive the deletions
	// pass: pruning it here would make the install recreate it with the
	// default mode, widening (or narrowing) the user's own directory. Only
	// strict ancestors are kept, so a directory a write replaces with a file
	// is still pruned away.
	keepDirs := map[string]bool{}
	root := filepath.Clean(repo)
	for _, w := range writes {
		for dir := filepath.Dir(w.full); dir != root && strings.HasPrefix(dir, root+string(filepath.Separator)); dir = filepath.Dir(dir) {
			keepDirs[dir] = true
		}
	}
	for _, full := range deletes {
		if err := os.Remove(full); err != nil && !os.IsNotExist(err) {
			return fmt.Errorf("checkout %s: removing %s: %w", repo, full, err)
		}
		pruneEmptyParents(repo, full, keepDirs)
	}
	// The deletions have emptied every directory a write replaces, but
	// pruneEmptyParents stops at the first directory it cannot remove, so the
	// emptied directory itself is cleared here before the install needs its
	// name.
	for _, w := range writes {
		if fi, err := os.Lstat(w.full); err == nil && fi.IsDir() {
			if err := os.Remove(w.full); err != nil {
				return fmt.Errorf("checkout %s: removing directory %s for replacement: %w", repo, w.path, err)
			}
		}
	}
	for _, w := range writes {
		if err := applyDirtyWrite(repo, w, filepath.Join(out, filepath.FromSlash(w.path))); err != nil {
			return err
		}
	}
	return nil
}

// stageDirtyWrites materializes every addition, modification and typechange by
// git itself, into a scratch directory beside no user file: `update-index`
// feeds the entries into a fresh index and `checkout-index` writes them out,
// so the checkout rules (crlf/eol, working-tree-encoding, exact file modes,
// symlinks) apply exactly as a real checkout would. Nothing in repo is touched
// until every entry has materialized successfully.
func stageDirtyWrites(ctx context.Context, repo, finalTree string, writes []dirtyWrite) (out string, cleanup func(), err error) {
	fa, drivers, err := filterArgs(ctx, repo)
	if err != nil {
		return "", nil, err
	}
	// checkout-index applies filter.<name>.smudge to attributed paths, so the
	// configured drivers are overridden too: no repo-configured program runs
	// during a landing.
	smudge := smudgeOverrides(drivers)
	dir, err := os.MkdirTemp("", "drover-dirty-out-")
	if err != nil {
		return "", nil, err
	}
	defer func() {
		if err != nil {
			os.RemoveAll(dir)
		}
	}()
	env := scratchIdx{dir: dir}.env()
	var info bytes.Buffer
	for _, w := range writes {
		fmt.Fprintf(&info, "%s %s\t%s\x00", w.mode, w.oid, w.path)
	}
	upd := gitCmd(ctx, repo, env, slices.Concat(fa, []string{"update-index", "-z", "--index-info"})...)
	upd.Stdin = &info
	var errBuf bytes.Buffer
	upd.Stderr = &errBuf
	if err := upd.Run(); err != nil {
		return "", nil, fmt.Errorf("checkout %s: git update-index: %w: %s", repo, err, strings.TrimSpace(errBuf.String()))
	}
	out = filepath.Join(dir, "out")
	if err := os.MkdirAll(out, 0o755); err != nil {
		return "", nil, err
	}
	co := gitCmd(ctx, repo, env, slices.Concat(fa, smudge, []string{"--attr-source=" + finalTree, "-c", "core.symlinks=true", "checkout-index", "-a", "-f", "--prefix=" + out + string(filepath.Separator)})...)
	errBuf.Reset()
	co.Stderr = &errBuf
	if err := co.Run(); err != nil {
		return "", nil, fmt.Errorf("checkout %s: git checkout-index: %w: %s", repo, err, strings.TrimSpace(errBuf.String()))
	}
	// Verify every staged entry's type (and symlink target readability) before
	// returning so any mismatch aborts before the deletion pass touches repo.
	for _, w := range writes {
		staged := filepath.Join(out, filepath.FromSlash(w.path))
		fi, err := os.Lstat(staged)
		if err != nil {
			return "", nil, fmt.Errorf("checkout %s: verifying materialized %s: %w", repo, w.path, err)
		}
		if w.mode == "120000" {
			if fi.Mode()&os.ModeSymlink == 0 {
				return "", nil, fmt.Errorf("checkout %s: materialized symlink %s is %s, want symlink", repo, w.path, fi.Mode().Type())
			}
			if _, err := os.Readlink(staged); err != nil {
				return "", nil, fmt.Errorf("checkout %s: reading materialized symlink %s: %w", repo, w.path, err)
			}
		} else if !fi.Mode().IsRegular() {
			return "", nil, fmt.Errorf("checkout %s: materialized %s is %s, want a regular file", repo, w.path, fi.Mode().Type())
		}
	}
	return out, func() { os.RemoveAll(dir) }, nil
}

// smudgeOverrides returns -c options blanking the smudge program of every
// configured filter driver, so `git checkout-index` never executes a
// repo-configured program.
func smudgeOverrides(drivers map[string]filterDriver) []string {
	names := make([]string, 0, len(drivers))
	for name := range drivers {
		names = append(names, name)
	}
	slices.Sort(names)
	var args []string
	for _, name := range names {
		args = append(args, "-c", "filter."+name+".smudge=")
	}
	return args
}

// applyDirtyWrite installs one materialized entry at its destination path: a
// symlink's link text, or a file's exact bytes and mode. The destination is
// created by rename, so an existing file or symlink there is replaced
// atomically with no missing-file window, and no write ever follows a symlink.
func applyDirtyWrite(repo string, w dirtyWrite, staged string) error {
	if err := os.MkdirAll(filepath.Dir(w.full), 0o755); err != nil {
		return fmt.Errorf("checkout %s: creating parent of %s: %w", repo, w.path, err)
	}
	fi, err := os.Lstat(staged)
	if err != nil {
		return fmt.Errorf("checkout %s: reading materialized %s: %w", repo, w.path, err)
	}
	if w.mode == "120000" {
		target, err := os.Readlink(staged)
		if err != nil {
			return fmt.Errorf("checkout %s: reading materialized symlink %s: %w", repo, w.path, err)
		}
		return installSymlink(repo, w, target)
	}
	if !fi.Mode().IsRegular() {
		return fmt.Errorf("checkout %s: materialized %s is %s, want a regular file", repo, w.path, fi.Mode().Type())
	}
	data, err := os.ReadFile(staged)
	if err != nil {
		return fmt.Errorf("checkout %s: reading materialized %s: %w", repo, w.path, err)
	}
	// git checkout-index already applied the process umask to staged. When
	// replacing an existing regular file, keep its exact permissions verbatim
	// (so 0744 stays 0744 and 0600 stays 0600) unless the Git executable class
	// actually moves the file. The class is the delta's, not only w.mode:
	// under core.fileMode=false a content-only modification arrives as
	// 100644 -> 100644 whatever the physical mode, so reading w.mode alone
	// would strip the exec bit of a 0744 file the user chmod'ed. A delta that
	// does change the class clears or grants exec bits for the classes that
	// already have read access.
	perm := fi.Mode().Perm()
	if cur, cerr := os.Lstat(w.full); cerr == nil && cur.Mode().IsRegular() {
		curPerm := cur.Mode().Perm()
		wantExec := w.mode == "100755"
		if w.srcMode == w.mode || (curPerm&0o100 != 0) == wantExec {
			perm = curPerm
		} else {
			perm = curPerm &^ 0o111
			if wantExec {
				perm |= (perm & 0o444) >> 2
			}
		}
	}
	if err := atomicfile.Write(w.full, data, perm); err != nil {
		return fmt.Errorf("checkout %s: writing %s: %w", repo, w.path, err)
	}
	return nil
}

// installSymlink atomically replaces w.full with a symlink to target: a fresh
// symlink is created beside it and renamed over the destination, so an
// existing file or symlink is swapped with no missing-file window.
func installSymlink(repo string, w dirtyWrite, target string) error {
	dir := filepath.Dir(w.full)
	tmp, err := os.CreateTemp(dir, ".drover-link-")
	if err != nil {
		return fmt.Errorf("checkout %s: symlink %s: %w", repo, w.path, err)
	}
	name := tmp.Name()
	tmp.Close()
	if err := os.Remove(name); err != nil {
		return fmt.Errorf("checkout %s: symlink %s: %w", repo, w.path, err)
	}
	if err := os.Symlink(target, name); err != nil {
		return fmt.Errorf("checkout %s: symlink %s: %w", repo, w.path, err)
	}
	if err := os.Rename(name, w.full); err != nil {
		os.Remove(name)
		return fmt.Errorf("checkout %s: symlink %s: %w", repo, w.path, err)
	}
	return nil
}

// pruneEmptyParents removes the parent directories a deletion left empty,
// walking up to but never removing repo itself. A directory in keep holds a
// path a later write needs, so pruning stops there: the directory survives
// with the permissions the user gave it.
func pruneEmptyParents(repo, full string, keep map[string]bool) {
	root := filepath.Clean(repo)
	for dir := filepath.Dir(full); dir != root && strings.HasPrefix(dir, root+string(filepath.Separator)); dir = filepath.Dir(dir) {
		if keep[dir] {
			return
		}
		if err := os.Remove(dir); err != nil {
			return // not empty, or gone: nothing more to prune
		}
	}
}

// safeDeltaPath validates one delta path and returns its location inside repo:
// relative, clean, no `..`, no `.git` segment, and no symlinked or
// non-directory parent component below repo (the repo path itself may be a
// symlink). A non-directory parent is tolerated only when the delta itself
// deletes that path first (a file-to-directory replacement), and a parent
// component that is ever a symlink refuses outright.
func safeDeltaPath(repo, p string, deleted map[string]bool) (string, error) {
	bad := func(why string) (string, error) {
		return "", fmt.Errorf("checkout %s: refusing delta path %q: %s", repo, p, why)
	}
	if p == "" {
		return bad("empty path")
	}
	if p != filepath.ToSlash(p) || strings.HasPrefix(p, "/") {
		return bad("not a relative slash path")
	}
	if path.Clean(p) != p {
		return bad("not a clean path")
	}
	for _, seg := range strings.Split(p, "/") {
		if seg == ".." || seg == "." || seg == "" {
			return bad("path traversal")
		}
		if strings.EqualFold(seg, ".git") {
			return bad("names .git")
		}
	}
	root := filepath.Clean(repo)
	full := filepath.Join(root, filepath.FromSlash(p))
	if dir := filepath.Dir(p); dir != "." {
		// Lstat every parent component from repo down: a symlinked parent
		// would let the write escape the checkout. A component that does not
		// exist yet is fine: it is created below, inside a validated parent.
		cur := root
		rel := ""
		for _, seg := range strings.Split(dir, "/") {
			cur = filepath.Join(cur, seg)
			rel = path.Join(rel, seg)
			fi, err := os.Lstat(cur)
			if err != nil {
				if os.IsNotExist(err) {
					break
				}
				return bad(fmt.Sprintf("inspecting parent %s: %v", seg, err))
			}
			if fi.Mode()&os.ModeSymlink != 0 {
				return bad("parent directory is a symlink")
			}
			if !fi.IsDir() {
				// A file the delta's own deletions pass removes first is a
				// valid file-to-directory replacement, not a collision, and
				// nothing below it can exist yet.
				if fi.Mode().IsRegular() && deleted[rel] {
					break
				}
				return bad("parent path is not a directory")
			}
		}
	}
	return full, nil
}
