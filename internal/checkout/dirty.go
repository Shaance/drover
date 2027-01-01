package checkout

import (
	"bytes"
	"context"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
)

// dirty.go holds the opt-in `drover run --from-dirty` object-database
// snapshot: the working tree (staged, unstaged and untracked alike) is written
// to a tree and a deterministic commit inside the Git object database, packed
// beside the run so `git gc --prune=now` cannot take it, and later applied
// back onto the checkout as a delta that leaves the live index untouched (see
// dirtydelta.go for the application side).
//
// Every git call goes through gitCmd, so hooks (including repo-configured named
// hooks), fsmonitor, ambient repo-selecting GIT_* variables and
// repo-configured clean/process filters are neutralized, and no call ever opens
// <repo>/.git/index for writing: every index-reading command runs against a
// scratch index.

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

// snapshotSpecialModes lists the directory-entry type bits of the special
// files a tree can never record: a FIFO, a socket or a device node.
const snapshotSpecialModes = fs.ModeNamedPipe | fs.ModeSocket | fs.ModeDevice | fs.ModeCharDevice

// SnapshotWorkingTree writes the checkout's whole working tree — tracked
// modifications and deletions, staged content, untracked files, symlinks and
// executable bits — into a tree object in repo's object database and returns
// its OID; the caller compares it with the head tree to tell whether anything
// is dirty.
//
// The repo's index is never opened for writing: read-tree, the staged-path
// sweeps and add all run against a fresh scratch GIT_INDEX_FILE, so
// snapshotting a dirty tree leaves the real index byte-identical. The live
// index is read only as a list of what the user staged: its deletions are
// dropped from the scratch index, and a path it adds or modifies that the
// ignore rules exclude is force-added, so a file the user force-staged past
// .gitignore (`git add -f`) survives in the snapshot instead of being dropped
// by the ignore rules `add -A` honors. A special file (FIFO, socket, device)
// and a dirty tracked submodule (gitlink) refuse instead of hanging the add or
// silently dropping content a tree cannot record.
func SnapshotWorkingTree(ctx context.Context, repo, head string) (string, error) {
	ctx = withHookIsolation(ctx, repo)
	var tree string
	err := withScratchIndex(ctx, repo, "", head, func(s scratchIdx) error {
		fa, _, err := filterArgs(ctx, repo)
		if err != nil {
			return err
		}
		env := s.env()
		if err := dropStagedDeletions(ctx, repo, env, fa); err != nil {
			return err
		}
		if err := checkSnapshotSafe(ctx, repo, env, fa); err != nil {
			return err
		}
		cmd := gitCmd(ctx, repo, env, slices.Concat(fa, []string{"add", "-A", "--", "."})...)
		var errBuf bytes.Buffer
		cmd.Stderr = &errBuf
		if err := cmd.Run(); err != nil {
			return fmt.Errorf("checkout %s: git add: %w: %s", repo, err, strings.TrimSpace(errBuf.String()))
		}
		if err := seedForceStagedIgnored(ctx, repo, env, fa); err != nil {
			return err
		}
		out, err := gitOut(ctx, repo, env, slices.Concat(fa, []string{"write-tree"})...)
		if err != nil {
			return fmt.Errorf("checkout %s: write-tree: %w", repo, err)
		}
		tree = strings.TrimSpace(out)
		return nil
	})
	if err != nil {
		return "", err
	}
	return tree, nil
}

// dropStagedDeletions removes the paths the live index no longer tracks from
// the scratch index, which read-tree has just seeded from head. `git add -A`
// re-adds any head path that exists on disk whatever the ignore rules say, so
// a `git rm --cached` — the user explicitly untracking a file that is still
// there, typically an ignored one — would otherwise be resurrected into the
// snapshot tree and look like content the landing must preserve.
func dropStagedDeletions(ctx context.Context, repo string, env, fa []string) error {
	out, err := gitOut(ctx, repo, nil, slices.Concat(fa, []string{"diff", "--cached", "--diff-filter=D",
		"--name-only", "-z", "--no-renames", "HEAD", "--"})...)
	if err != nil {
		return fmt.Errorf("checkout %s: %w", repo, err)
	}
	if out == "" {
		return nil
	}
	cmd := gitCmd(ctx, repo, env, slices.Concat(fa, []string{"update-index", "-z", "--force-remove", "--stdin"})...)
	cmd.Stdin = strings.NewReader(out)
	var errBuf bytes.Buffer
	cmd.Stderr = &errBuf
	if err := cmd.Run(); err != nil {
		return fmt.Errorf("checkout %s: git update-index: %w: %s", repo, err, strings.TrimSpace(errBuf.String()))
	}
	return nil
}

// seedForceStagedIgnored force-adds the paths the live index adds or modifies
// but `git add -A` skips: a path the user staged past .gitignore with
// `git add -f` is never picked up by add -A, so the snapshot tree would drop
// content the user deliberately staged and a landing would treat the path as
// free to write over. Only a path that is both in the live index and excluded
// by the ignore rules is force-added; the ignore rules are consulted with
// --no-index because check-ignore otherwise hides every path the index tracks.
func seedForceStagedIgnored(ctx context.Context, repo string, env, fa []string) error {
	out, err := gitOut(ctx, repo, nil, slices.Concat(fa, []string{"diff", "--cached", "--diff-filter=AM",
		"--name-only", "-z", "--no-renames", "HEAD", "--"})...)
	if err != nil {
		return fmt.Errorf("checkout %s: %w", repo, err)
	}
	var forced []string
	for _, p := range nulPaths(out) {
		fi, err := os.Lstat(filepath.Join(repo, filepath.FromSlash(p)))
		// Nothing on disk to re-add, or a directory where the staged file used
		// to be: force-adding a path that is now a directory would recurse and
		// capture every ignored child under it.
		if err != nil || fi.IsDir() {
			continue
		}
		ignored, err := gitIgnored(ctx, repo, p, true)
		if err != nil {
			return err
		}
		if ignored {
			forced = append(forced, p)
		}
	}
	if len(forced) == 0 {
		return nil
	}
	cmd := gitCmd(ctx, repo, env, slices.Concat(fa, append([]string{"add", "-f", "--"}, forced...))...)
	var errBuf bytes.Buffer
	cmd.Stderr = &errBuf
	if err := cmd.Run(); err != nil {
		return fmt.Errorf("checkout %s: git add -f: %w: %s", repo, err, strings.TrimSpace(errBuf.String()))
	}
	return nil
}

// checkSnapshotSafe refuses the two working-tree shapes a whole-tree snapshot
// must not silently mangle: a special file (FIFO, socket, device) among the
// non-ignored paths, which `git add` would block on or drop, and a tracked
// submodule (gitlink) with uncommitted changes, which the snapshot tree can
// only record as the old gitlink. The gitlink set is read from the live index,
// so a submodule the user just staged is covered too; nothing is opened for
// writing, since every other call runs against the scratch index.
func checkSnapshotSafe(ctx context.Context, repo string, env, fa []string) error {
	links, err := trackedGitlinks(ctx, repo, nil, fa)
	if err != nil {
		return err
	}
	if err := checkNoSpecialFiles(ctx, repo, links); err != nil {
		return err
	}
	if len(links) == 0 {
		return nil
	}
	// `git status --porcelain=v1 -z` reports a submodule whose checked-out
	// commit differs from the recorded one, and any uncommitted or untracked
	// file inside it, as a modified path — but only with
	// --ignore-submodules=none: a repo setting submodule.<name>.ignore=all (or
	// ignore=dirty) in .gitmodules or .git/config would otherwise hide a dirty
	// submodule, whose content the snapshot tree cannot record. It runs only
	// once a gitlink exists, because status refreshes the index it is given;
	// the scratch index absorbs that refresh and the repo's index is untouched.
	status, err := gitOut(ctx, repo, env, slices.Concat(fa, []string{"status", "--porcelain=v1", "-z", "--no-renames",
		"--ignore-submodules=none", "--", "."})...)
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

// checkNoSpecialFiles fails closed on any special file (FIFO, socket, device)
// among the checkout's non-ignored paths. `git ls-files --others` skips such
// entries silently, so the tree is walked directly and each special file is
// put to `git check-ignore`: an ignored one is the user's business and no
// concern of the snapshot, an unignored one refuses rather than hanging
// `git add` or dropping content a tree cannot hold.
//
// A tracked submodule directory is skipped whole: its worktree is another
// repository, so check-ignore refuses every path inside it with exit 128
// ("Pathspec ... is in submodule ...") and a clean submodule holding an
// ignored socket would fail a snapshot it has nothing to do with.
func checkNoSpecialFiles(ctx context.Context, repo string, submodules map[string]bool) error {
	root, err := filepath.EvalSymlinks(repo)
	if err != nil {
		return fmt.Errorf("checkout %s: %w", repo, err)
	}
	var refusal error
	err = filepath.WalkDir(root, func(p string, d fs.DirEntry, err error) error {
		if err != nil || refusal != nil {
			return err
		}
		rel, err := filepath.Rel(root, p)
		if err != nil {
			return err
		}
		rel = filepath.ToSlash(rel)
		if d.IsDir() {
			if d.Name() == ".git" || submodules[rel] {
				return fs.SkipDir
			}
			return nil
		}
		if d.Type()&snapshotSpecialModes == 0 {
			return nil
		}
		ignored, err := gitIgnored(ctx, repo, rel, false)
		if err != nil {
			return err
		}
		if !ignored {
			refusal = fmt.Errorf("checkout %s: %q is a special file (%s); refusing to snapshot the working tree", repo, rel, d.Type())
		}
		return nil
	})
	if err != nil {
		return fmt.Errorf("checkout %s: %w", repo, err)
	}
	return refusal
}

// PathIgnored reports whether repo's ignore rules exclude rel, the repo-relative
// path a caller is about to write inside the checkout. It is index-aware: a
// tracked file matching a .gitignore entry is NOT ignorable (git check-ignore
// reports it as tracked and exits 1), so a caller can never write through a
// tracked path, while a genuinely untracked ignored path (the documented
// .vibe-council/round-1/result.json remedy) reports true. The git call is the
// same hook-safe one the dirty snapshot uses, and git metadata under .git/ is
// never ignorable regardless of the repo's ignore rules. Callers use it to
// refuse an unignored write inside the checkout: such a file would change the
// pin and stop the run.
func PathIgnored(ctx context.Context, repo, rel string) (bool, error) {
	rel = filepath.ToSlash(rel)
	if rel == ".git" || strings.HasPrefix(rel, ".git/") {
		return false, nil
	}
	return gitIgnored(withHookIsolation(ctx, repo), repo, rel, false)
}

// gitIgnored reports whether repo's ignore rules exclude rel. noIndex asks
// about the ignore rules alone, where the default also hides every path the
// index tracks.
//
// check-ignore is the one command that refuses this package's
// --literal-pathspecs isolation flag ("pathspec magic not supported by this
// command"), so it cancels the flag with --no-literal-pathspecs and passes the
// path with a leading "./" instead, which stops a leading ':' from being read
// as pathspec magic — without it a file named ":foo" is silently reported as
// not ignored. Everything else about the invocation is gitCmd's, and the
// command reads ignore rules only.
func gitIgnored(ctx context.Context, repo, rel string, noIndex bool) (bool, error) {
	args := []string{"--no-literal-pathspecs", "check-ignore", "-q"}
	if noIndex {
		args = append(args, "--no-index")
	}
	args = append(args, "--", "./"+rel)
	cmd := gitCmd(ctx, repo, nil, args...)
	var errBuf bytes.Buffer
	cmd.Stderr = &errBuf
	err := cmd.Run()
	switch {
	case err == nil:
		return true, nil
	case errExitCode(err) == 1:
		return false, nil
	default:
		return false, fmt.Errorf("checkout %s: git check-ignore %s: %w: %s", repo, rel, err, strings.TrimSpace(errBuf.String()))
	}
}

// trackedGitlinks returns the set of tracked gitlink (mode 160000) paths.
func trackedGitlinks(ctx context.Context, repo string, env, fa []string) (map[string]bool, error) {
	out, err := gitOut(ctx, repo, env, slices.Concat(fa, []string{"ls-files", "--stage", "-z", "--", "."})...)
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
// timestamps, signing off and the commit encoding, so the same tree and
// parents always yield the same commit OID. i18n.commitEncoding is pinned to
// UTF-8 because a repo- or globally-configured other encoding makes
// commit-tree write an `encoding` header that deterministicCommitPayload does
// not carry, so the commit OID would no longer reproduce from the payload.
func CommitTreeDeterministic(ctx context.Context, repo, treeOID string, parents []string, msg string) (string, error) {
	ctx = withHookIsolation(ctx, repo)
	args := []string{"-c", "commit.gpgsign=false", "-c", "i18n.commitEncoding=utf-8", "commit-tree", treeOID}
	for _, p := range parents {
		args = append(args, "-p", p)
	}
	args = append(args, "-m", msg)
	out, err := gitOut(ctx, repo, dirtyIdentEnv, args...)
	if err != nil {
		return "", fmt.Errorf("checkout %s: %w", repo, err)
	}
	return strings.TrimSpace(out), nil
}

// deterministicCommitPayload builds the exact commit object body
// CommitTreeDeterministic writes for the same tree, single parent and message:
// the header lines pinned to dirtyIdentEnv's identity (a zero timestamp in
// +0000, whose git ident date format is "0 +0000"), the blank separator and
// the message with its single trailing newline. Hashing the payload with
// `git hash-object -t commit --stdin` reproduces the commit OID, so a reader
// can check that a commit really is the deterministic one a record names
// without writing anything: tree, parent, identity and message are all covered
// by the one SHA.
func deterministicCommitPayload(treeOID, parentOID, msg string) string {
	var b strings.Builder
	b.WriteString("tree " + treeOID + "\n")
	b.WriteString("parent " + parentOID + "\n")
	b.WriteString("author drover <drover@local> 0 +0000\n")
	b.WriteString("committer drover <drover@local> 0 +0000\n\n")
	b.WriteString(msg + "\n")
	return b.String()
}

// hashCommitPayload returns the commit OID git computes over payload, without
// writing the object: `git hash-object -t commit` on stdin hashes only, and
// runs in repo so the repository's hash algorithm decides the answer.
func hashCommitPayload(ctx context.Context, repo, payload string) (string, error) {
	cmd := gitCmd(ctx, repo, nil, "hash-object", "-t", "commit", "--stdin")
	cmd.Stdin = strings.NewReader(payload)
	var out, errBuf bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &errBuf
	if err := cmd.Run(); err != nil {
		return "", fmt.Errorf("checkout %s: git hash-object: %w: %s", repo, err, strings.TrimSpace(errBuf.String()))
	}
	return strings.TrimSpace(out.String()), nil
}

// readPackFile reads the packfile at packPath, which must lie inside rootDir
// (the run directory), through os.OpenRoot: the path may not leave rootDir, no
// component on the way — composed/, say — nor the packfile itself may be a
// symlink, and the packfile must be a regular file. A link planted in the run
// directory can therefore never redirect a pack read outside it, or swap the
// packfile a run trusts for another file. A FIFO named like the pack is
// refused by the same regular-file check instead of blocking ReadFile.
func readPackFile(rootDir, packPath string) ([]byte, error) {
	rel, err := filepath.Rel(rootDir, packPath)
	if err != nil || !filepath.IsLocal(rel) {
		return nil, fmt.Errorf("pack %s is not inside %s; refusing", packPath, rootDir)
	}
	root, err := os.OpenRoot(rootDir)
	if err != nil {
		return nil, fmt.Errorf("pack %s: %w", packPath, err)
	}
	defer root.Close()
	// os.OpenRoot refuses a parent component that escapes rootDir, but it
	// follows one that stays inside, so every parent is inspected here: no
	// component of the path may be a symlink.
	for dir := filepath.Dir(rel); dir != "."; dir = filepath.Dir(dir) {
		fi, err := root.Lstat(dir)
		if err != nil {
			return nil, fmt.Errorf("pack %s: %w", packPath, err)
		}
		if fi.Mode()&os.ModeSymlink != 0 || !fi.IsDir() {
			return nil, fmt.Errorf("pack %s: %s is not a real directory (%s); refusing", packPath, filepath.Join(rootDir, dir), fi.Mode())
		}
	}
	fi, err := root.Lstat(rel)
	if err != nil {
		return nil, fmt.Errorf("pack %s: %w", packPath, err)
	}
	if !fi.Mode().IsRegular() {
		// A symlink's own mode is ModeSymlink, so it is refused here too.
		return nil, fmt.Errorf("pack %s is not a regular file (%s); refusing", packPath, fi.Mode())
	}
	return root.ReadFile(rel)
}

// packContainsCommit reports whether the packfile at packPath (read through
// rootDir's os.OpenRoot, so it is a regular file inside the run directory and
// never a symlink) really holds commitOID. The pack is indexed into a scratch
// directory — under the repository's -C, so git reads the repository's object
// format instead of assuming SHA-1 — and read back with `git show-index`, so
// the check touches no repository's object database: a missing, unreadable or
// corrupt pack, or one that simply does not carry the commit, fails closed.
func packContainsCommit(ctx context.Context, repo, rootDir, packPath, commitOID string) error {
	data, err := readPackFile(rootDir, packPath)
	if err != nil {
		return fmt.Errorf("checkout %s: composition pack: %w", repo, err)
	}
	dir, err := os.MkdirTemp("", "drover-pack-idx-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(dir)
	pack := filepath.Join(dir, "pack.pack")
	if err := os.WriteFile(pack, data, 0o600); err != nil {
		return err
	}
	idx := filepath.Join(dir, "pack.idx")
	if _, err := gitOut(ctx, repo, nil, "index-pack", "-o", idx, pack); err != nil {
		return fmt.Errorf("checkout %s: composition pack %s is unreadable: %w", repo, packPath, err)
	}
	cmd := gitCmd(ctx, repo, nil, "show-index")
	index, err := os.ReadFile(idx)
	if err != nil {
		return fmt.Errorf("checkout %s: reading pack index for %s: %w", repo, packPath, err)
	}
	cmd.Stdin = bytes.NewReader(index)
	var out, errBuf bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &errBuf
	if err := cmd.Run(); err != nil {
		return fmt.Errorf("checkout %s: git show-index %s: %w: %s", repo, packPath, err, strings.TrimSpace(errBuf.String()))
	}
	for _, line := range strings.Split(out.String(), "\n") {
		if f := strings.Fields(line); len(f) >= 2 && f[1] == commitOID {
			return nil
		}
	}
	return fmt.Errorf("checkout %s: composition pack %s does not contain commit %s; refusing", repo, packPath, commitOID)
}

// EnsureComposedCommit makes sure commitOID exists in repo's object database
// AND is exactly the deterministic composed commit a run's compositions.json
// recorded — tree treeOID, the single parent parentOID, the pinned drover
// identity and the message — restoring it from the run's pack when
// `git gc --prune=now` took it.
//
// EnsureCommit alone is not enough here: it returns immediately when the
// commit OID already resolves, so a hand-edited sidecar naming any commit the
// repository happens to hold would be accepted unchecked. The pack must carry
// the commit whatever the object database already holds, and the commit's own
// SHA must reproduce from the recorded tree, parent and message — one
// hash-object call over the exact payload commit-tree writes, covering tree,
// parent, identity, message and OID together. Both checks run BEFORE the
// unpack, so a record that fails them never reaches the object database. The
// pack is read through rootDir's os.OpenRoot (see readPackFile), so no symlink
// in the run directory can redirect it outside rootDir.
func EnsureComposedCommit(ctx context.Context, repo, rootDir, packPath, commitOID, treeOID, parentOID, msg string) error {
	ctx = withHookIsolation(ctx, repo)
	switch {
	case commitOID == "":
		return fmt.Errorf("checkout %s: ensure composed commit: empty commit OID", repo)
	case treeOID == "":
		return fmt.Errorf("checkout %s: composed commit %s: no recorded tree OID", repo, commitOID)
	case parentOID == "":
		return fmt.Errorf("checkout %s: composed commit %s: no recorded base commit", repo, commitOID)
	case msg == "":
		return fmt.Errorf("checkout %s: composed commit %s: no recorded message", repo, commitOID)
	}
	if err := packContainsCommit(ctx, repo, rootDir, packPath, commitOID); err != nil {
		return err
	}
	want, err := hashCommitPayload(ctx, repo, deterministicCommitPayload(treeOID, parentOID, msg))
	if err != nil {
		return err
	}
	if want != commitOID {
		return fmt.Errorf("checkout %s: commit %s is not the deterministic composed commit for tree %s, parent %s and message %q (that commit is %s); refusing the commit",
			repo, commitOID, treeOID, parentOID, msg, want)
	}
	return EnsureCommit(ctx, repo, rootDir, commitOID, packPath)
}

// SnapshotDirty snapshots repo's working tree at head into the object
// database. A checkout with nothing uncommitted — its whole working tree
// matches head's tree and nothing is staged — returns (head, tree, false, nil)
// and writes NO object, so a clean run pays nothing. Otherwise it returns the
// deterministic snapshot commit (head's child), its tree, and true.
//
// An index-only dirty checkout (a path staged with `git rm --cached`, or a
// staged edit reverted in the working tree) has a working tree equal to head's
// yet is still dirty: its snapshot commit is written over that same tree, so
// the run gets a dirty base distinct from head, `drover run --from-dirty`
// works, and the staged-path collision guard still protects every staged path.
func SnapshotDirty(ctx context.Context, repo, head string) (commitOID, treeOID string, dirty bool, err error) {
	ctx = withHookIsolation(ctx, repo)
	treeOID, err = SnapshotWorkingTree(ctx, repo, head)
	if err != nil {
		return "", "", false, err
	}
	headTree, err := TreeOID(ctx, repo, head)
	if err != nil {
		return "", "", false, err
	}
	if treeOID == headTree {
		staged, err := StagedPaths(ctx, repo)
		if err != nil {
			return "", "", false, err
		}
		if len(staged) == 0 {
			return head, treeOID, false, nil
		}
	}
	commitOID, err = CommitTreeDeterministic(ctx, repo, treeOID, []string{head}, dirtySnapshotMsg)
	if err != nil {
		return "", "", false, err
	}
	return commitOID, treeOID, true, nil
}

// TreeOID resolves the tree OID of a commit, read-only.
func TreeOID(ctx context.Context, repo, commit string) (string, error) {
	ctx = withHookIsolation(ctx, repo)
	out, err := gitOut(ctx, repo, nil, "rev-parse", "--verify", commit+"^{tree}")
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
	ctx = withHookIsolation(ctx, repo)
	revs, err := gitOut(ctx, repo, nil, "rev-list", "--objects", baseHead+".."+tipCommit)
	if err != nil {
		return nil, fmt.Errorf("checkout %s: %w", repo, err)
	}
	cmd := gitCmd(ctx, repo, nil, "pack-objects", "--stdout", "--quiet")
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
//
// The packfile is read through rootDir's os.OpenRoot (see readPackFile), so a
// pack outside rootDir — or reached through a symlinked directory or a symlink
// of its own — is refused rather than unpacked.
//
// This writes into <repo>/.git/objects, so it belongs to the commands that
// mutate the run or the checkout. Read-only inspection (logs --diff, the web
// diff view) uses ReadOnlyDiffTracked instead, which unpacks into a temporary
// object directory and leaves the repository's object database untouched.
func EnsureCommit(ctx context.Context, repo, rootDir, commitOID, packPath string) error {
	ctx = withHookIsolation(ctx, repo)
	if commitOID == "" {
		return fmt.Errorf("checkout %s: ensure commit: empty commit OID", repo)
	}
	if CommitPresent(ctx, repo, commitOID) {
		return nil
	}
	data, err := readPackFile(rootDir, packPath)
	if err != nil {
		return fmt.Errorf("checkout %s: snapshot pack: %w", repo, err)
	}
	// The pack is unpacked straight into the repo's object database, which is
	// what makes this the mutating-path helper.
	cmd := gitCmd(ctx, repo, nil, "unpack-objects", "-q")
	cmd.Stdin = bytes.NewReader(data)
	var errBuf bytes.Buffer
	cmd.Stderr = &errBuf
	if err := cmd.Run(); err != nil {
		return fmt.Errorf("checkout %s: git unpack-objects %s: %w: %s", repo, packPath, err, strings.TrimSpace(errBuf.String()))
	}
	if !CommitPresent(ctx, repo, commitOID) {
		return fmt.Errorf("checkout %s: snapshot commit %s absent after unpacking %s", repo, commitOID, packPath)
	}
	return nil
}

// CommitPresent reports whether repo's object database can resolve commitOID
// as a commit.
func CommitPresent(ctx context.Context, repo, commitOID string) bool {
	ctx = withHookIsolation(ctx, repo)
	_, err := gitOut(ctx, repo, nil, "cat-file", "-e", commitOID+"^{commit}")
	return err == nil
}

// unpackInto unpacks the packfile at packPath, read through rootDir's
// os.OpenRoot (see readPackFile), into a fresh temporary bare object directory
// and returns that directory's objects path plus the cleanup removing it.
// Nothing is written to any repository's object database; the caller points
// git at the result with an alternate object directory.
func unpackInto(ctx context.Context, repo, rootDir, packPath string) (objDir string, cleanup func(), err error) {
	data, err := readPackFile(rootDir, packPath)
	if err != nil {
		return "", nil, fmt.Errorf("checkout %s: snapshot pack: %w", repo, err)
	}
	dir, err := os.MkdirTemp("", "drover-ro-odb-")
	if err != nil {
		return "", nil, err
	}
	cleanup = func() { os.RemoveAll(dir) }
	if _, err := gitOut(ctx, dir, nil, "init", "--bare", "-q"); err != nil {
		cleanup()
		return "", nil, fmt.Errorf("checkout %s: %w", repo, err)
	}
	cmd := gitCmd(ctx, dir, nil, "unpack-objects", "-q")
	cmd.Stdin = bytes.NewReader(data)
	var errBuf bytes.Buffer
	cmd.Stderr = &errBuf
	if err := cmd.Run(); err != nil {
		cleanup()
		return "", nil, fmt.Errorf("checkout %s: git unpack-objects %s: %w: %s", repo, packPath, err, strings.TrimSpace(errBuf.String()))
	}
	return filepath.Join(dir, "objects"), cleanup, nil
}

// StagedPaths lists every path where the live index differs from HEAD: the
// paths a dirty-delta landing must never touch, because writing there would
// conflate the user's staged work with the landing.
func StagedPaths(ctx context.Context, repo string) ([]string, error) {
	ctx = withHookIsolation(ctx, repo)
	return listedPaths(ctx, repo, "diff", "--cached", "--name-only", "-z", "--no-renames", "HEAD", "--")
}

// IgnoredPaths lists the worktree's ignored untracked paths: a landing may
// never write over one, even though no pin counts it.
func IgnoredPaths(ctx context.Context, repo string) ([]string, error) {
	ctx = withHookIsolation(ctx, repo)
	return listedPaths(ctx, repo, "ls-files", "--others", "--ignored", "--exclude-standard", "-z")
}

// listedPaths runs one NUL-delimited git listing and returns its paths.
func listedPaths(ctx context.Context, repo string, args ...string) ([]string, error) {
	out, err := gitOut(ctx, repo, nil, args...)
	if err != nil {
		return nil, err
	}
	return nulPaths(out), nil
}

// ReadOnlyDiffTracked returns the tracked diff of worktree against base without
// writing a single byte into the repository's object database. The normal case
// — base resolvable in the worktree's own object database — is a plain
// DiffTracked. When `git gc --prune=now` has taken an unreferenced snapshot
// commit, the run's pack is unpacked into a temporary object directory exposed
// as an alternate, so the diff reads the snapshot without restoring it into
// <repo>/.git/objects. The pack is read through rootDir's os.OpenRoot (see
// readPackFile), and a missing, unreadable or escaping pack fails closed.
func ReadOnlyDiffTracked(ctx context.Context, worktree, base, rootDir, packPath string) ([]byte, error) {
	// A cancelled request (the web diff view's r.Context()) must report
	// context.Canceled, not fall through CommitPresent's false into a pack
	// read that would fail as a pack-boundary refusal instead.
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	ctx = withHookIsolation(ctx, worktree)
	if CommitPresent(ctx, worktree, base) {
		return DiffTracked(ctx, worktree, base)
	}
	objDir, cleanup, err := unpackInto(ctx, worktree, rootDir, packPath)
	if err != nil {
		return nil, err
	}
	defer cleanup()
	return diffTracked(ctx, worktree, base, []string{"GIT_ALTERNATE_OBJECT_DIRECTORIES=" + objDir})
}
