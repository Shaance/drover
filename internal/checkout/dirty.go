package checkout

import (
	"bytes"
	"context"
	"fmt"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strings"

	"github.com/Shaance/drover/internal/atomicfile"
)

// dirty.go holds the opt-in `drover run --from-dirty` object-database
// snapshot: the working tree (staged, unstaged and untracked alike) is written
// to a tree and a deterministic commit inside the Git object database, packed
// beside the run so `git gc --prune=now` cannot take it, and later applied
// back onto the checkout as a delta that leaves the live index untouched.
//
// Every git call runs through landGitCmd, so hooks, fsmonitor, ambient
// repo-selecting GIT_* variables and repo-configured clean/process filters are
// neutralized, and no call ever opens <repo>/.git/index for writing.

// dirtyIdentEnv pins the identity and the commit timestamps, so the same
// snapshot tree and parents always produce the same commit OID regardless of
// who runs drover or when.
var dirtyIdentEnv = []string{
	"GIT_AUTHOR_NAME=drover",
	"GIT_AUTHOR_EMAIL=drover@local",
	"GIT_AUTHOR_DATE=1970-01-01T00:00:00Z",
	"GIT_COMMITTER_NAME=drover",
	"GIT_COMMITTER_EMAIL=drover@local",
	"GIT_COMMITTER_DATE=1970-01-01T00:00:00Z",
}

// dirtySnapshotMsg is the snapshot commit's fixed message: the commit OID is a
// pure function of the snapshot tree and its parent.
const dirtySnapshotMsg = "drover: dirty snapshot"

// gitlinkMode is the tree entry mode of a submodule (gitlink) entry.
const gitlinkMode = "160000"

// dirtyIndexPrefix names the scratch index directory a dirty snapshot uses.
const dirtyIndexPrefix = "drover-dirty-idx-"

// SnapshotWorkingTree writes the checkout's whole working tree — tracked
// modifications and deletions, staged content, untracked files, symlinks and
// executable bits — into a tree object in repo's object database and returns
// its OID; the caller compares it with the head tree to tell whether anything
// is dirty.
//
// The repo's index is never opened for writing: read-tree and add both run
// against a fresh scratch GIT_INDEX_FILE, so snapshotting a dirty tree leaves
// the real index byte-identical. A special file (FIFO, socket, device) and a
// dirty tracked submodule (gitlink) refuse instead of hanging the add or
// silently dropping content a tree cannot record.
func SnapshotWorkingTree(ctx context.Context, repo, head string) (string, error) {
	fa, _, err := filterArgs(ctx, repo)
	if err != nil {
		return "", err
	}
	dir, err := os.MkdirTemp("", dirtyIndexPrefix)
	if err != nil {
		return "", err
	}
	defer os.RemoveAll(dir)
	env := []string{"GIT_INDEX_FILE=" + filepath.Join(dir, "index")}
	if _, err := landGitOut(ctx, repo, env, slices.Concat(fa, []string{"read-tree", head})...); err != nil {
		return "", fmt.Errorf("checkout %s: read-tree: %w", repo, err)
	}
	if err := checkSnapshotSafe(ctx, repo, env, fa); err != nil {
		return "", err
	}
	cmd := landGitCmd(ctx, repo, env, slices.Concat(fa, []string{"add", "-A", "--", "."})...)
	var errBuf bytes.Buffer
	cmd.Stderr = &errBuf
	if err := cmd.Run(); err != nil {
		return "", fmt.Errorf("checkout %s: git add: %w: %s", repo, err, strings.TrimSpace(errBuf.String()))
	}
	out, err := landGitOut(ctx, repo, env, slices.Concat(fa, []string{"write-tree"})...)
	if err != nil {
		return "", fmt.Errorf("checkout %s: write-tree: %w", repo, err)
	}
	return strings.TrimSpace(out), nil
}

// checkSnapshotSafe refuses the two working-tree shapes a whole-tree snapshot
// must not silently mangle: a special file (FIFO, socket, device) among the
// tracked or non-ignored untracked paths, which `git add` would block on or
// drop, and a tracked submodule (gitlink) with uncommitted changes, which the
// snapshot tree can only record as the old gitlink. Every git call runs against
// the scratch index, so the repo's own index is never opened for writing.
func checkSnapshotSafe(ctx context.Context, repo string, env, fa []string) error {
	tracked, err := landGitOut(ctx, repo, env, slices.Concat(fa, []string{"ls-files", "-z"})...)
	if err != nil {
		return fmt.Errorf("checkout %s: %w", repo, err)
	}
	untracked, err := landGitOut(ctx, repo, env, slices.Concat(fa, []string{"ls-files", "--others", "--exclude-standard", "-z"})...)
	if err != nil {
		return fmt.Errorf("checkout %s: %w", repo, err)
	}
	for _, p := range append(strings.Split(tracked, "\x00"), strings.Split(untracked, "\x00")...) {
		if p == "" {
			continue
		}
		fi, err := os.Lstat(filepath.Join(repo, filepath.FromSlash(p)))
		if err != nil {
			continue // gone since the listing: nothing to stage
		}
		if fi.Mode()&fs.ModeType != 0 && !fi.IsDir() && fi.Mode()&os.ModeSymlink == 0 {
			return fmt.Errorf("checkout %s: %q is a special file (%s); refusing to snapshot it", repo, p, fi.Mode().Type())
		}
	}
	links, err := trackedGitlinks(ctx, repo, env, fa)
	if err != nil || len(links) == 0 {
		return err
	}
	// `git status --porcelain=v1 -z` reports a submodule whose checked-out
	// commit differs from the recorded one as a modified path. It runs only
	// once a gitlink exists, because status refreshes the index it is given;
	// the scratch index absorbs that refresh and the repo's index is untouched.
	status, err := landGitOut(ctx, repo, env, slices.Concat(fa, []string{"status", "--porcelain=v1", "-z", "--no-renames", "--", "."})...)
	if err != nil {
		return fmt.Errorf("checkout %s: %w", repo, err)
	}
	for _, ent := range strings.Split(status, "\x00") {
		if len(ent) < 4 {
			continue
		}
		if p := ent[3:]; links[p] {
			return fmt.Errorf("checkout %s: tracked submodule %q has uncommitted changes; update or commit it before snapshotting a dirty tree", repo, p)
		}
	}
	return nil
}

// trackedGitlinks returns the set of tracked gitlink (mode 160000) paths.
func trackedGitlinks(ctx context.Context, repo string, env, fa []string) (map[string]bool, error) {
	out, err := landGitOut(ctx, repo, env, slices.Concat(fa, []string{"ls-files", "--stage", "-z", "--", "."})...)
	if err != nil {
		return nil, fmt.Errorf("checkout %s: %w", repo, err)
	}
	links := map[string]bool{}
	for _, ent := range strings.Split(out, "\x00") {
		meta, name, ok := strings.Cut(ent, "\t")
		if !ok || !strings.HasPrefix(meta, gitlinkMode+" ") {
			continue
		}
		links[name] = true
	}
	return links, nil
}

// CommitTreeDeterministic writes a commit of treeOID with the given parents
// and message into repo's object database, pinning the identity, the
// timestamps and signing off, so the same tree and parents always yield the
// same commit OID.
func CommitTreeDeterministic(ctx context.Context, repo, treeOID string, parents []string, msg string) (string, error) {
	args := []string{"-c", "commit.gpgsign=false", "commit-tree", treeOID}
	for _, p := range parents {
		args = append(args, "-p", p)
	}
	args = append(args, "-m", msg)
	out, err := landGitOut(ctx, repo, dirtyIdentEnv, args...)
	if err != nil {
		return "", fmt.Errorf("checkout %s: %w", repo, err)
	}
	return strings.TrimSpace(out), nil
}

// SnapshotDirty snapshots repo's working tree at head into the object
// database. A checkout whose working tree already matches head's tree returns
// (head, tree, false, nil) and writes NO object, so a clean run pays nothing.
// Otherwise it returns the deterministic snapshot commit (head's child), its
// tree, and true.
func SnapshotDirty(ctx context.Context, repo, head string) (commitOID, treeOID string, dirty bool, err error) {
	treeOID, err = SnapshotWorkingTree(ctx, repo, head)
	if err != nil {
		return "", "", false, err
	}
	headTree, err := treeOIDOf(ctx, repo, head)
	if err != nil {
		return "", "", false, err
	}
	if treeOID == headTree {
		return head, treeOID, false, nil
	}
	commitOID, err = CommitTreeDeterministic(ctx, repo, treeOID, []string{head}, dirtySnapshotMsg)
	if err != nil {
		return "", "", false, err
	}
	return commitOID, treeOID, true, nil
}

// treeOIDOf resolves the tree OID of a commit.
func treeOIDOf(ctx context.Context, repo, commit string) (string, error) {
	out, err := landGitOut(ctx, repo, nil, "rev-parse", "--verify", commit+"^{tree}")
	if err != nil {
		return "", fmt.Errorf("checkout %s: %w", repo, err)
	}
	return strings.TrimSpace(out), nil
}

// PackCommitRange returns a self-contained packfile holding every object
// reachable from tipCommit but not from baseHead: the snapshot commit with its
// trees and blobs, and nothing else. No ref is created, so `.git/refs/` stays
// as it was and the objects are unreachable local objects until the pack is
// unpacked back into a repository whose object database lost them.
func PackCommitRange(ctx context.Context, repo, baseHead, tipCommit string) ([]byte, error) {
	revs, err := landGitOut(ctx, repo, nil, "rev-list", "--objects", baseHead+".."+tipCommit)
	if err != nil {
		return nil, fmt.Errorf("checkout %s: %w", repo, err)
	}
	cmd := landGitCmd(ctx, repo, nil, "pack-objects", "--stdout", "--quiet")
	cmd.Stdin = strings.NewReader(revs)
	var out, errBuf bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &errBuf
	if err := cmd.Run(); err != nil {
		return nil, fmt.Errorf("checkout %s: git pack-objects: %w: %s", repo, err, strings.TrimSpace(errBuf.String()))
	}
	return out.Bytes(), nil
}

// EnsureCommit makes sure commitOID exists in repo's object database, unpacking
// packPath when it does not: a `git gc --prune=now` between the run and a
// resume, a diff or a landing would otherwise take the unreferenced snapshot
// commit with it. A missing, corrupt or ineffective pack fails closed.
func EnsureCommit(ctx context.Context, repo, commitOID, packPath string) error {
	if commitOID == "" {
		return fmt.Errorf("checkout %s: ensure commit: empty commit OID", repo)
	}
	if _, err := landGitOut(ctx, repo, nil, "cat-file", "-e", commitOID+"^{commit}"); err == nil {
		return nil
	}
	data, err := os.ReadFile(packPath)
	if err != nil {
		return fmt.Errorf("checkout %s: snapshot pack %s: %w", repo, packPath, err)
	}
	cmd := landGitCmd(ctx, repo, nil, "unpack-objects", "-q")
	cmd.Stdin = bytes.NewReader(data)
	var errBuf bytes.Buffer
	cmd.Stderr = &errBuf
	if err := cmd.Run(); err != nil {
		return fmt.Errorf("checkout %s: git unpack-objects %s: %w: %s", repo, packPath, err, strings.TrimSpace(errBuf.String()))
	}
	if _, err := landGitOut(ctx, repo, nil, "cat-file", "-e", commitOID+"^{commit}"); err != nil {
		return fmt.Errorf("checkout %s: snapshot commit %s absent after unpacking %s: %w", repo, commitOID, packPath, err)
	}
	return nil
}

// StagedPaths lists every path where the live index differs from HEAD: the
// paths a dirty-delta landing must never touch, because writing there would
// conflate the user's staged work with the landing.
func StagedPaths(ctx context.Context, repo string) ([]string, error) {
	return nulPaths(landGitOut(ctx, repo, nil, "diff", "--cached", "--name-only", "-z", "--no-renames", "HEAD", "--"))
}

// IgnoredPaths lists the worktree's ignored untracked paths: a landing may
// never write over one, even though no pin counts it.
func IgnoredPaths(ctx context.Context, repo string) ([]string, error) {
	return nulPaths(landGitOut(ctx, repo, nil, "ls-files", "--others", "--ignored", "--exclude-standard", "-z"))
}

// nulPaths splits a git listing on NUL without trimming, so quoted, UTF-8 or
// newline-bearing paths survive verbatim, and sorts it.
func nulPaths(out string, err error) ([]string, error) {
	if err != nil {
		return nil, err
	}
	var paths []string
	for _, p := range strings.Split(out, "\x00") {
		if p != "" {
			paths = append(paths, p)
		}
	}
	slices.Sort(paths)
	return paths, nil
}

// dirtyDelta is one entry of the diff between the snapshot commit and the
// final composed tree.
type dirtyDelta struct {
	status, mode, oid, path string
}

// dirtyDeltaEntries parses `git diff-tree -r -z --no-renames <from> <to>` into
// entries, preserving the raw path bytes. diff-tree reads only the object
// database, so the index and working tree are never consulted; renames are off,
// so a rename arrives as a delete plus an add.
func dirtyDeltaEntries(ctx context.Context, repo, from, to string) ([]dirtyDelta, error) {
	out, err := landGitOut(ctx, repo, nil, "diff-tree", "-r", "-z", "--no-renames", from, to)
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
		// ":<srcmode> <dstmode> <srcoid> <dstoid> <status>"
		parts := strings.Split(strings.TrimPrefix(meta, ":"), " ")
		if len(parts) != 5 {
			return nil, fmt.Errorf("checkout %s: unexpected diff entry %q", repo, meta)
		}
		entries = append(entries, dirtyDelta{status: parts[4], mode: parts[1], oid: parts[3], path: p})
	}
	return entries, nil
}

// deltaPathCollides reports whether p equals any listed path or is a file or
// directory ancestor of one (in either direction): the exact-or-prefix test a
// landing collision must use, so a path can never replace a directory of
// another path or nest inside a file.
func deltaPathCollides(list []string, p string) bool {
	for _, q := range list {
		if q == p || strings.HasPrefix(p, q+"/") || strings.HasPrefix(q, p+"/") {
			return true
		}
	}
	return false
}

// CheckDirtyDeltaCollisions refuses a dirty-delta landing that would write over
// a staged or ignored path. A staged path refuses outright — the landing must
// never conflate the user's staged work with the packet's delta. An ignored
// path refuses when the delta adds or modifies it. A non-ignored untracked
// file the snapshot commit already captured is not in the delta at all, so it
// never false-collides.
func CheckDirtyDeltaCollisions(ctx context.Context, repo, snapshotCommit, finalTree string) error {
	delta, err := dirtyDeltaEntries(ctx, repo, snapshotCommit, finalTree)
	if err != nil {
		return err
	}
	if len(delta) == 0 {
		return nil
	}
	paths := make([]string, 0, len(delta))
	for _, d := range delta {
		paths = append(paths, d.path)
	}
	staged, err := StagedPaths(ctx, repo)
	if err != nil {
		return err
	}
	for _, p := range paths {
		if deltaPathCollides(staged, p) {
			return fmt.Errorf("cannot land onto staged path %q; unstage or commit staged changes first", p)
		}
	}
	ignored, err := IgnoredPaths(ctx, repo)
	if err != nil {
		return err
	}
	var clashes []string
	for _, d := range delta {
		if d.status == "D" {
			continue
		}
		if deltaPathCollides(ignored, d.path) {
			clashes = append(clashes, d.path)
		}
	}
	if len(clashes) > 0 {
		return fmt.Errorf("target has ignored files landing would overwrite: %s", strings.Join(clashes, ", "))
	}
	return nil
}

// dirtyWrite is one validated delta write, held back until every path of the
// landing has been checked.
type dirtyWrite struct {
	mode, oid, path, full string
}

// MaterializeDirtyDelta applies only the delta between the snapshot commit and
// the final composed tree onto the working tree, leaving <repo>/.git/index
// completely untouched so the user's staged work stays staged. Every path is
// validated before the first byte is written: any traversal, absolute path,
// .git segment, symlinked parent component inside repo or unsupported gitlink
// entry refuses the whole landing with the working tree unchanged. Deletions
// run first, then additions and modifications, so a delete that frees a file
// at a directory path lands before the file written in its place.
func MaterializeDirtyDelta(ctx context.Context, repo, snapshotCommit, finalTree string) error {
	delta, err := dirtyDeltaEntries(ctx, repo, snapshotCommit, finalTree)
	if err != nil {
		return err
	}
	var deletes []string
	var writes []dirtyWrite
	for _, d := range delta {
		full, err := safeDeltaPath(repo, d.path)
		if err != nil {
			return err
		}
		switch d.status {
		case "D":
			deletes = append(deletes, full)
		case "A", "M", "T":
			if d.mode == gitlinkMode {
				return fmt.Errorf("checkout %s: gitlink entry %q cannot be materialized into a dirty checkout", repo, d.path)
			}
			writes = append(writes, dirtyWrite{mode: d.mode, oid: d.oid, path: d.path, full: full})
		default:
			return fmt.Errorf("checkout %s: unsupported delta status %q for %q", repo, d.status, d.path)
		}
	}
	for _, full := range deletes {
		if err := os.Remove(full); err != nil && !os.IsNotExist(err) {
			return fmt.Errorf("checkout %s: removing %s: %w", repo, full, err)
		}
		pruneEmptyParents(repo, full)
	}
	for _, w := range writes {
		if err := applyDirtyWrite(ctx, repo, w); err != nil {
			return err
		}
	}
	return nil
}

// applyDirtyWrite writes one validated delta entry: a symlink's link text, or
// a file's exact bytes at the mode its tree entry carries. An entry already at
// the path (a symlink the user had, or a directory whose last entry the
// deletions pass removed) is cleared first, so no write ever follows a symlink.
func applyDirtyWrite(ctx context.Context, repo string, w dirtyWrite) error {
	if err := os.MkdirAll(filepath.Dir(w.full), 0o755); err != nil {
		return fmt.Errorf("checkout %s: creating parent of %s: %w", repo, w.path, err)
	}
	if err := os.Remove(w.full); err != nil && !os.IsNotExist(err) {
		return fmt.Errorf("checkout %s: clearing %s: %w", repo, w.path, err)
	}
	data, err := deltaBlob(ctx, repo, w.oid)
	if err != nil {
		return err
	}
	if w.mode == "120000" {
		if err := os.Symlink(string(data), w.full); err != nil {
			return fmt.Errorf("checkout %s: symlink %s: %w", repo, w.path, err)
		}
		return nil
	}
	perm := fs.FileMode(0o644)
	if w.mode == "100755" {
		perm = 0o755
	}
	if err := atomicfile.Write(w.full, data, perm); err != nil {
		return fmt.Errorf("checkout %s: writing %s: %w", repo, w.path, err)
	}
	return nil
}

// deltaBlob reads one blob's exact bytes from repo's object database.
func deltaBlob(ctx context.Context, repo, oid string) ([]byte, error) {
	cmd := landGitCmd(ctx, repo, nil, "cat-file", "blob", oid)
	var out, errBuf bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &errBuf
	if err := cmd.Run(); err != nil {
		return nil, fmt.Errorf("checkout %s: git cat-file blob %s: %w: %s", repo, oid, err, strings.TrimSpace(errBuf.String()))
	}
	return out.Bytes(), nil
}

// pruneEmptyParents removes the parent directories a deletion left empty,
// walking up to but never removing repo itself.
func pruneEmptyParents(repo, full string) {
	root := filepath.Clean(repo)
	for dir := filepath.Dir(full); dir != root && strings.HasPrefix(dir, root+string(filepath.Separator)); dir = filepath.Dir(dir) {
		if err := os.Remove(dir); err != nil {
			return // not empty, or gone: nothing more to prune
		}
	}
}

// safeDeltaPath validates one delta path and returns its location inside repo:
// relative, clean, no `..`, no `.git` segment, and no symlinked or non-directory
// parent component below repo (the repo path itself may be a symlink).
func safeDeltaPath(repo, p string) (string, error) {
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
		if seg == ".git" {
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
		for _, seg := range strings.Split(dir, "/") {
			cur = filepath.Join(cur, seg)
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
				return bad("parent path is not a directory")
			}
		}
	}
	return full, nil
}
