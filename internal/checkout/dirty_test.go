package checkout

import (
	"bytes"
	"context"
	"encoding/hex"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"testing"
)

// dirtyHead returns repo's HEAD commit OID.
func dirtyHead(t *testing.T, repo string) string {
	t.Helper()
	return strings.TrimSpace(git(t, repo, "rev-parse", "HEAD"))
}

// gitTries runs git and returns its combined output plus the raw error, for
// the assertions that expect a git command to fail.
func gitTries(t *testing.T, dir string, args ...string) (string, error) {
	t.Helper()
	cmd := exec.Command("git", append([]string{"-C", dir}, args...)...)
	out, err := cmd.CombinedOutput()
	return string(out), err
}

// freshExecMode returns the permissions this process's umask leaves on a
// 0777 request, by measuring one, so an assertion can stay true under a
// restrictive umask (0077, say) instead of hardcoding 0755.
func freshExecMode(t *testing.T) os.FileMode {
	t.Helper()
	file := filepath.Join(t.TempDir(), "probe")
	if err := os.WriteFile(file, nil, 0o777); err != nil {
		t.Fatal(err)
	}
	fi, err := os.Lstat(file)
	if err != nil {
		t.Fatal(err)
	}
	return fi.Mode().Perm()
}

// treeWith writes a tree from commit plus extra index entries into repo's
// object database through a scratch index (the repo's index is untouched).
// Entries map a path to "<mode>:<content>", where the mode is the tree entry
// mode the fixture must carry (100644, 100755 or 120000, the last with the
// link text as content).
func treeWith(t *testing.T, repo, commit string, entries map[string]string) string {
	t.Helper()
	return deltaTree(t, repo, commit, nil, entries)
}

// deltaTree builds a tree from base by dropping every path in drop and then
// adding entries, all through a scratch index. Dropping happens first, so a
// fixture can express the file-to-directory and directory-to-file replacements
// git itself refuses to stage in one pass.
func deltaTree(t *testing.T, repo, base string, drop []string, entries map[string]string) string {
	t.Helper()
	scratch := filepath.Join(t.TempDir(), "index")
	env := append(os.Environ(), "GIT_INDEX_FILE="+scratch)
	run := func(args ...string) string {
		cmd := exec.Command("git", append([]string{"-C", repo}, args...)...)
		cmd.Env = env
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
		return string(out)
	}
	run("read-tree", base)
	for _, p := range drop {
		run("update-index", "--force-remove", p)
	}
	for p, spec := range entries {
		mode, content, ok := strings.Cut(spec, ":")
		if !ok {
			t.Fatalf("deltaTree entry %q: want \"<mode>:<content>\"", p)
		}
		file := filepath.Join(t.TempDir(), "blob")
		if err := os.WriteFile(file, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
		oid := strings.TrimSpace(run("hash-object", "-w", file))
		run("update-index", "--add", "--cacheinfo", mode+","+oid+","+p)
	}
	return strings.TrimSpace(run("write-tree"))
}

// TestSnapshotDirtyCleanWritesNoCommit: a checkout whose worktree matches
// HEAD's tree returns dirty=false with head as the base and writes no commit
// object, so a clean run pays nothing.
func TestSnapshotDirtyCleanWritesNoCommit(t *testing.T) {
	t.Parallel()

	repo := newRepo(t)
	head := dirtyHead(t, repo)
	commit, tree, dirty, err := SnapshotDirty(context.Background(), repo, head)
	if err != nil {
		t.Fatalf("SnapshotDirty: %v", err)
	}
	if dirty {
		t.Errorf("clean checkout reported dirty (commit %s)", commit)
	}
	if commit != head {
		t.Errorf("commit = %s, want head %s", commit, head)
	}
	if want := strings.TrimSpace(git(t, repo, "rev-parse", head+"^{tree}")); tree != want {
		t.Errorf("tree = %s, want head's tree %s", tree, want)
	}
}

// TestSnapshotDirtyContent: a dirty checkout (modified tracked, deleted
// tracked, untracked file, symlink, executable bit) snapshots deterministically
// into the object database, leaves the real index byte-identical, and survives
// `git gc --prune=now` through the pack written beside the run.
func TestSnapshotDirtyContent(t *testing.T) {
	t.Parallel()

	repo := newRepo(t)
	writeFile(t, filepath.Join(repo, "gone.txt"), "gone\n")
	git(t, repo, "add", "gone.txt")
	git(t, repo, "-c", "user.email=t@e", "-c", "user.name=t", "commit", "-q", "-m", "add gone")
	head := dirtyHead(t, repo)

	writeFile(t, filepath.Join(repo, "tracked.txt"), "changed\n")
	writeFile(t, filepath.Join(repo, "extra.txt"), "extra\n")
	writeFile(t, filepath.Join(repo, "run.sh"), "#!/bin/sh\n")
	if err := os.Chmod(filepath.Join(repo, "run.sh"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("run.sh", filepath.Join(repo, "link")); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(filepath.Join(repo, "gone.txt")); err != nil {
		t.Fatal(err)
	}
	indexBefore := readIndexBytes(t, repo)

	commit, tree, dirty, err := SnapshotDirty(context.Background(), repo, head)
	if err != nil {
		t.Fatalf("SnapshotDirty: %v", err)
	}
	if !dirty {
		t.Fatal("dirty checkout reported clean")
	}
	if got := readIndexBytes(t, repo); got != indexBefore {
		t.Error("SnapshotDirty rewrote the repo index")
	}
	if got := strings.TrimSpace(git(t, repo, "rev-parse", commit+"^")); got != head {
		t.Errorf("snapshot parent = %s, want head %s", got, head)
	}
	// Snapshotting the same dirty tree twice yields the same commit: identity,
	// timestamps and message are fixed.
	again, _, dirty2, err := SnapshotDirty(context.Background(), repo, head)
	if err != nil || !dirty2 {
		t.Fatalf("second SnapshotDirty: dirty=%v err=%v", dirty2, err)
	}
	if again != commit {
		t.Errorf("snapshot commit not deterministic: %s then %s", commit, again)
	}
	// Full fidelity in the snapshot tree.
	entries := git(t, repo, "ls-tree", "-r", tree)
	for _, want := range []string{"100755 blob", "120000 blob", "extra.txt", "tracked.txt"} {
		if !strings.Contains(entries, want) {
			t.Errorf("snapshot tree missing %q:\n%s", want, entries)
		}
	}
	if got := git(t, repo, "cat-file", "blob", tree+":tracked.txt"); got != "changed\n" {
		t.Errorf("snapshot tracked.txt = %q", got)
	}
	if strings.Contains(entries, "gone.txt") {
		t.Errorf("deletion missing from snapshot tree:\n%s", entries)
	}

	// The pack keeps the snapshot alive across `git gc --prune=now`.
	pack, err := PackCommitRange(context.Background(), repo, head, commit)
	if err != nil {
		t.Fatalf("PackCommitRange: %v", err)
	}
	if len(pack) == 0 {
		t.Fatal("PackCommitRange returned an empty pack")
	}
	if refs := git(t, repo, "for-each-ref", "refs/drover"); refs != "" {
		t.Errorf("packing created refs %q", refs)
	}
	packPath := filepath.Join(t.TempDir(), "snapshot.pack")
	if err := os.WriteFile(packPath, pack, 0o644); err != nil {
		t.Fatal(err)
	}
	git(t, repo, "gc", "--prune=now", "--quiet")
	if err := EnsureCommit(context.Background(), repo, filepath.Dir(packPath), commit, packPath); err != nil {
		t.Fatalf("EnsureCommit after gc: %v", err)
	}
	if got, err := gitTries(t, repo, "rev-parse", "--verify", commit+"^{commit}"); err != nil {
		t.Errorf("commit absent after EnsureCommit: %v\n%s", err, got)
	}
	// A pack that lacks the commit fails closed.
	empty := filepath.Join(t.TempDir(), "empty.pack")
	if err := os.WriteFile(empty, nil, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := EnsureCommit(context.Background(), repo, filepath.Dir(empty), strings.Repeat("0", 40), empty); err == nil {
		t.Error("EnsureCommit accepted a commit absent from an empty pack")
	}
}

// TestMaterializeDirtyDelta: the delta is applied onto the worktree while the
// repo's index, unrelated staged content, unrelated unstaged edits and
// unrelated untracked files all survive untouched.
func TestMaterializeDirtyDelta(t *testing.T) {
	t.Parallel()

	repo := newRepo(t)
	head := dirtyHead(t, repo)
	// Unrelated staged change: staged.txt added to the index.
	writeFile(t, filepath.Join(repo, "staged.txt"), "staged\n")
	git(t, repo, "add", "staged.txt")
	// Unrelated unstaged edit and untracked file, plus a file the packet
	// rewrites and one it deletes.
	writeFile(t, filepath.Join(repo, "tracked.txt"), "user edit\n")
	writeFile(t, filepath.Join(repo, "untracked.txt"), "untracked\n")
	writeFile(t, filepath.Join(repo, "shared.txt"), "before\n")

	commit, _, dirty, err := SnapshotDirty(context.Background(), repo, head)
	if err != nil || !dirty {
		t.Fatalf("SnapshotDirty: dirty=%v err=%v", dirty, err)
	}
	// The packet delta: rewrite shared.txt, delete untracked.txt, add an
	// executable and a symlink. Built in the object database so the repo's
	// index is never involved.
	finalTree := treeWith(t, repo, commit, map[string]string{
		"shared.txt": "100644:after\n",
		"new.sh":     "100755:#!/bin/sh\n",
		"newlink":    "120000:new.sh",
	})
	// Drop untracked.txt from the final tree by composing on a tree without it.
	finalTree = treeWithout(t, repo, finalTree, "untracked.txt")
	indexBefore := readIndexBytes(t, repo)
	stagedTree, err := IndexTree(context.Background(), repo)
	if err != nil {
		t.Fatalf("IndexTree: %v", err)
	}
	// IndexTree copies the index to a scratch file before running write-tree,
	// so it leaves the repo's own index byte-identical.
	if got := readIndexBytes(t, repo); got != indexBefore {
		t.Error("IndexTree rewrote the repo index")
	}

	if err := CheckDirtyDeltaCollisions(context.Background(), repo, commit, finalTree); err != nil {
		t.Fatalf("CheckDirtyDeltaCollisions: %v", err)
	}
	if err := MaterializeDirtyDelta(context.Background(), repo, commit, finalTree); err != nil {
		t.Fatalf("MaterializeDirtyDelta: %v", err)
	}
	if got := readIndexBytes(t, repo); got != indexBefore {
		t.Error("MaterializeDirtyDelta rewrote the repo index")
	}
	if got, err := IndexTree(context.Background(), repo); err != nil || got != stagedTree {
		t.Errorf("IndexTree after materialize = %s (want %s), err %v", got, stagedTree, err)
	}
	if got := git(t, repo, "cat-file", "blob", ":staged.txt"); got != "staged\n" {
		t.Errorf("staged.txt no longer staged: %q", got)
	}
	if got := mustReadFile(t, filepath.Join(repo, "tracked.txt")); got != "user edit\n" {
		t.Errorf("unrelated unstaged edit lost: %q", got)
	}
	if got := mustReadFile(t, filepath.Join(repo, "shared.txt")); got != "after\n" {
		t.Errorf("packet change not applied: %q", got)
	}
	if _, err := os.Stat(filepath.Join(repo, "untracked.txt")); !os.IsNotExist(err) {
		t.Errorf("deletion not applied: %v", err)
	}
	fi, err := os.Lstat(filepath.Join(repo, "new.sh"))
	if err != nil {
		t.Fatalf("new.sh not written: %v", err)
	}
	// checkout-index creates the tree entry's 100755 as 0777 &^ umask, so the
	// owner exec bit the entry asked for is set and nothing is wider than a
	// fresh file would be under this process umask.
	if fresh := freshExecMode(t); fi.Mode().Perm()&0o100 == 0 || fi.Mode().Perm()&^fresh != 0 {
		t.Errorf("new.sh mode = %o, want an owner-exec mode no wider than %o (0777 &^ umask)", fi.Mode().Perm(), fresh)
	}
	link, err := os.Lstat(filepath.Join(repo, "newlink"))
	if err != nil {
		t.Fatalf("newlink not written: %v", err)
	}
	if link.Mode()&os.ModeSymlink == 0 {
		t.Errorf("newlink mode = %s, want a symlink", link.Mode())
	}
	if target, err := os.Readlink(filepath.Join(repo, "newlink")); err != nil || target != "new.sh" {
		t.Errorf("newlink -> %q (err %v), want new.sh", target, err)
	}
	if got := mustReadFile(t, filepath.Join(repo, "staged.txt")); got != "staged\n" {
		t.Errorf("staged worktree content changed: %q", got)
	}
}

// treeWithout returns tree minus one entry, built through a scratch index.
func treeWithout(t *testing.T, repo, tree, path string) string {
	t.Helper()
	scratch := filepath.Join(t.TempDir(), "index")
	env := append(os.Environ(), "GIT_INDEX_FILE="+scratch)
	run := func(args ...string) string {
		cmd := exec.Command("git", append([]string{"-C", repo}, args...)...)
		cmd.Env = env
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
		return string(out)
	}
	run("read-tree", tree)
	run("update-index", "--force-remove", path)
	return strings.TrimSpace(run("write-tree"))
}

// rawTree writes a tree object from raw entries with no path validation, so a
// test can present a path git itself refuses to stage. It returns the tree OID.
func rawTree(t *testing.T, repo string, entries []rawEntry) string {
	t.Helper()
	var body bytes.Buffer
	for _, e := range entries {
		oid, err := hex.DecodeString(e.oid)
		if err != nil {
			t.Fatal(err)
		}
		fmt.Fprintf(&body, "%s %s\x00", e.mode, e.name)
		body.Write(oid)
	}
	// --literally lets the test build the malformed trees (a .git or .. entry)
	// that git's own fsck refuses to write, so the guard can be exercised.
	cmd := exec.Command("git", "-C", repo, "hash-object", "-t", "tree", "-w", "--literally", "--stdin")
	cmd.Stdin = &body
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("hash-object tree: %v\n%s", err, out)
	}
	return strings.TrimSpace(string(out))
}

// rawEntry is one raw tree entry: a mode, an entry name and an OID in hex.
type rawEntry struct {
	mode, name, oid string
}

// rawBlob writes content as a blob and returns its OID.
func rawBlob(t *testing.T, repo, content string) string {
	t.Helper()
	cmd := exec.Command("git", "-C", repo, "hash-object", "-w", "--stdin")
	cmd.Stdin = strings.NewReader(content)
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("hash-object blob: %v\n%s", err, out)
	}
	return strings.TrimSpace(string(out))
}

// TestMaterializeDirtyDeltaRefusesUnsafePaths: a delta path that escapes
// through a symlinked parent directory, names .git, or traverses with `..` is
// refused before anything is written, leaving the worktree untouched.
func TestMaterializeDirtyDeltaRefusesUnsafePaths(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		name string
		dir  string
	}{
		{"parent symlink", "escape"},
		{"dot git", ".git"},
		{"traversal", ".."},
	} {
		t.Run(tc.name, func(t *testing.T) {
			repo := newRepo(t)
			head := dirtyHead(t, repo)
			outside := t.TempDir()
			if tc.name == "parent symlink" {
				if err := os.Symlink(outside, filepath.Join(repo, tc.dir)); err != nil {
					t.Fatal(err)
				}
			}
			commit, _, _, err := SnapshotDirty(context.Background(), repo, head)
			if err != nil {
				t.Fatalf("SnapshotDirty: %v", err)
			}
			inner := rawTree(t, repo, []rawEntry{{"100644", "poison.txt", rawBlob(t, repo, "poison\n")}})
			finalTree := rawTree(t, repo, []rawEntry{{"40000", tc.dir, inner}})
			if err := MaterializeDirtyDelta(context.Background(), repo, commit, finalTree); err == nil {
				t.Fatalf("MaterializeDirtyDelta accepted unsafe path %q", tc.dir+"/poison.txt")
			}
			if _, err := os.Stat(filepath.Join(outside, "poison.txt")); !os.IsNotExist(err) {
				t.Errorf("write escaped through %q: %v", tc.dir, err)
			}
			// The refusal happened before any write, so the checkout is intact.
			if _, err := os.Stat(filepath.Join(repo, "tracked.txt")); err != nil {
				t.Errorf("refusal already deleted tracked.txt: %v", err)
			}
		})
	}
}

// TestCheckDirtyDeltaCollisions: a packet delta that writes onto a staged path
// or an ignored file refuses, while a non-ignored untracked file the snapshot
// commit already captured is accepted (it is not in the delta at all).
func TestCheckDirtyDeltaCollisions(t *testing.T) {
	t.Parallel()

	t.Run("staged", func(t *testing.T) {
		repo := newRepo(t)
		head := dirtyHead(t, repo)
		writeFile(t, filepath.Join(repo, "staged.txt"), "staged\n")
		git(t, repo, "add", "staged.txt")
		commit, _, _, err := SnapshotDirty(context.Background(), repo, head)
		if err != nil {
			t.Fatalf("SnapshotDirty: %v", err)
		}
		finalTree := treeWith(t, repo, commit, map[string]string{"staged.txt": "100644:packet\n"})
		err = CheckDirtyDeltaCollisions(context.Background(), repo, commit, finalTree)
		if err == nil || !strings.Contains(err.Error(), "cannot land onto staged path") {
			t.Errorf("staged collision: err = %v, want a staged-path refusal", err)
		}
	})
	t.Run("ignored", func(t *testing.T) {
		repo := newRepo(t)
		mustWriteTest(t, filepath.Join(repo, ".gitignore"), "ignored.bin\n")
		git(t, repo, "add", ".gitignore")
		git(t, repo, "-c", "user.email=t@e", "-c", "user.name=t", "commit", "-q", "-m", "ignore")
		head := dirtyHead(t, repo)
		writeFile(t, filepath.Join(repo, "ignored.bin"), "ignored\n")
		commit, _, _, err := SnapshotDirty(context.Background(), repo, head)
		if err != nil {
			t.Fatalf("SnapshotDirty: %v", err)
		}
		finalTree := treeWith(t, repo, commit, map[string]string{"ignored.bin": "100644:packet\n"})
		err = CheckDirtyDeltaCollisions(context.Background(), repo, commit, finalTree)
		if err == nil || !strings.Contains(err.Error(), "ignored") {
			t.Errorf("ignored collision: err = %v, want an ignored-file refusal", err)
		}
	})
	t.Run("untracked captured", func(t *testing.T) {
		repo := newRepo(t)
		head := dirtyHead(t, repo)
		writeFile(t, filepath.Join(repo, "untracked.txt"), "untracked\n")
		commit, _, dirty, err := SnapshotDirty(context.Background(), repo, head)
		if err != nil || !dirty {
			t.Fatalf("SnapshotDirty: dirty=%v err=%v", dirty, err)
		}
		// The snapshot commit already carries untracked.txt; a delta that
		// leaves it alone must not be refused.
		finalTree := treeWith(t, repo, commit, map[string]string{"fresh.txt": "100644:fresh\n"})
		if err := CheckDirtyDeltaCollisions(context.Background(), repo, commit, finalTree); err != nil {
			t.Errorf("clean delta refused: %v", err)
		}
	})
}

// readIndexBytes returns the repo index file's exact bytes.
func readIndexBytes(t *testing.T, repo string) string {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(repo, ".git", "index"))
	if err != nil {
		t.Fatal(err)
	}
	return string(data)
}

// mustReadFile reads path as a string.
func mustReadFile(t *testing.T, path string) string {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return string(data)
}

// mustWriteTest writes content to path.
func mustWriteTest(t *testing.T, path, content string) {
	t.Helper()
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
}

// TestMaterializeDirtyDeltaFileDirectorySwap: `D foo` + `A foo/bar.txt` is a
// valid file-to-directory replacement: the deletions pass frees the file before
// the write needs a directory there. The mirror case, `D foo/bar.txt` +
// `A foo`, is a directory-to-file replacement; both land, and a parent path
// that is a regular file the delta does not delete still refuses.
func TestMaterializeDirtyDeltaFileDirectorySwap(t *testing.T) {
	t.Parallel()

	t.Run("file to directory", func(t *testing.T) {
		t.Parallel()

		repo := newRepo(t)
		writeFile(t, filepath.Join(repo, "foo"), "a file\n")
		head, err := HeadRev(context.Background(), repo)
		if err != nil {
			t.Fatal(err)
		}
		commit, _, dirty, err := SnapshotDirty(context.Background(), repo, head)
		if err != nil || !dirty {
			t.Fatalf("SnapshotDirty: dirty=%v err=%v", dirty, err)
		}
		finalTree := deltaTree(t, repo, commit, []string{"foo"},
			map[string]string{"foo/bar.txt": "100644:inside\n"})
		if err := MaterializeDirtyDelta(context.Background(), repo, commit, finalTree); err != nil {
			t.Fatalf("MaterializeDirtyDelta: %v", err)
		}
		if got := mustReadFile(t, filepath.Join(repo, "foo", "bar.txt")); got != "inside\n" {
			t.Errorf("foo/bar.txt = %q, want the added content", got)
		}
	})
	t.Run("directory to file", func(t *testing.T) {
		t.Parallel()

		repo := newRepo(t)
		if err := os.MkdirAll(filepath.Join(repo, "foo"), 0o755); err != nil {
			t.Fatal(err)
		}
		writeFile(t, filepath.Join(repo, "foo", "bar.txt"), "inside\n")
		head, err := HeadRev(context.Background(), repo)
		if err != nil {
			t.Fatal(err)
		}
		commit, _, dirty, err := SnapshotDirty(context.Background(), repo, head)
		if err != nil || !dirty {
			t.Fatalf("SnapshotDirty: dirty=%v err=%v", dirty, err)
		}
		finalTree := deltaTree(t, repo, commit, []string{"foo/bar.txt"},
			map[string]string{"foo": "100644:now a file\n"})
		if err := MaterializeDirtyDelta(context.Background(), repo, commit, finalTree); err != nil {
			t.Fatalf("MaterializeDirtyDelta: %v", err)
		}
		fi, err := os.Lstat(filepath.Join(repo, "foo"))
		if err != nil {
			t.Fatal(err)
		}
		if !fi.Mode().IsRegular() {
			t.Errorf("foo mode = %s, want a regular file replacing the directory", fi.Mode())
		}
		if got := mustReadFile(t, filepath.Join(repo, "foo")); got != "now a file\n" {
			t.Errorf("foo = %q, want the added file", got)
		}
	})
	t.Run("untracked subdir blocks directory replacement", func(t *testing.T) {
		t.Parallel()

		repo := newRepo(t)
		if err := os.MkdirAll(filepath.Join(repo, "foo"), 0o755); err != nil {
			t.Fatal(err)
		}
		writeFile(t, filepath.Join(repo, "foo", "bar.txt"), "inside\n")
		head, err := HeadRev(context.Background(), repo)
		if err != nil {
			t.Fatal(err)
		}
		commit, _, dirty, err := SnapshotDirty(context.Background(), repo, head)
		if err != nil || !dirty {
			t.Fatalf("SnapshotDirty: dirty=%v err=%v", dirty, err)
		}
		// The delta deletes foo/bar.txt and writes foo as a file, but an
		// empty untracked subdirectory sits under foo: the deletions pass
		// would empty foo and then fail on the install with EISDIR, after
		// foo/bar.txt was already gone.
		if err := os.MkdirAll(filepath.Join(repo, "foo", "empty"), 0o755); err != nil {
			t.Fatal(err)
		}
		finalTree := deltaTree(t, repo, commit, []string{"foo/bar.txt"},
			map[string]string{"foo": "100644:now a file\n"})
		err = MaterializeDirtyDelta(context.Background(), repo, commit, finalTree)
		if err == nil || !strings.Contains(err.Error(), "foo/empty") {
			t.Fatalf("err = %v, want a refusal naming the untracked subdirectory", err)
		}
		if got := mustReadFile(t, filepath.Join(repo, "foo", "bar.txt")); got != "inside\n" {
			t.Errorf("refused landing deleted foo/bar.txt: %q", got)
		}
		if fi, err := os.Lstat(filepath.Join(repo, "foo")); err != nil || !fi.IsDir() {
			t.Errorf("refused landing disturbed foo: %v %v", fi, err)
		}
	})
	t.Run("undeleted file parent refuses", func(t *testing.T) {
		t.Parallel()

		repo := newRepo(t)
		head := dirtyHead(t, repo)
		// The snapshot tree has no `deep`; the worktree later gains a regular
		// file of that name, and the delta writes `deep/bar.txt` without
		// deleting it. The parent is not a directory and nothing frees it, so
		// the write refuses.
		commit := mustCommitTree(t, repo, treeOIDOfHead(t, repo, head), head)
		finalTree := deltaTree(t, repo, commit, nil, map[string]string{"deep/bar.txt": "100644:x\n"})
		writeFile(t, filepath.Join(repo, "deep"), "a file\n")
		err := MaterializeDirtyDelta(context.Background(), repo, commit, finalTree)
		if err == nil || !strings.Contains(err.Error(), "not a directory") {
			t.Errorf("err = %v, want a not-a-directory refusal", err)
		}
		if _, err := os.Stat(filepath.Join(repo, "deep")); err != nil {
			t.Errorf("refusal disturbed the blocking file: %v", err)
		}
	})
}

// TestVerifyDirtyDeltaAppliedFileDirectorySwap: the postcondition of a
// file-to-directory delta holds once it materialized — `D foo` + `A
// foo/bar.txt` leaves a directory at foo, which is the deletion applied, not a
// failure — while a path the delta adds or modifies that is a directory on
// disk must fail, so `git add -f` never pulls a directory's subtree into the
// compared tree.
func TestVerifyDirtyDeltaAppliedFileDirectorySwap(t *testing.T) {
	t.Parallel()

	t.Run("file replaced by directory", func(t *testing.T) {
		t.Parallel()

		repo := newRepo(t)
		writeFile(t, filepath.Join(repo, "foo"), "a file\n")
		head := dirtyHead(t, repo)
		commit, _, dirty, err := SnapshotDirty(context.Background(), repo, head)
		if err != nil || !dirty {
			t.Fatalf("SnapshotDirty: dirty=%v err=%v", dirty, err)
		}
		finalTree := deltaTree(t, repo, commit, []string{"foo"},
			map[string]string{"foo/bar.txt": "100644:inside\n"})
		if err := MaterializeDirtyDelta(context.Background(), repo, commit, finalTree); err != nil {
			t.Fatalf("MaterializeDirtyDelta: %v", err)
		}
		ok, err := VerifyDirtyDeltaApplied(context.Background(), repo, commit, finalTree)
		if err != nil {
			t.Fatalf("VerifyDirtyDeltaApplied: %v", err)
		}
		if !ok {
			t.Error("VerifyDirtyDeltaApplied = false, want true for an applied file-to-directory delta")
		}
	})
	t.Run("added path is a directory", func(t *testing.T) {
		t.Parallel()

		repo := newRepo(t)
		head := dirtyHead(t, repo)
		commit := mustCommitTree(t, repo, treeOIDOfHead(t, repo, head), head)
		finalTree := deltaTree(t, repo, commit, nil, map[string]string{"added.txt": "100644:x\n"})
		// A directory sits where the delta adds a file, holding an ignored
		// child so a recursive `git add -f` would pull content into the
		// compared tree instead of refusing.
		writeFile(t, filepath.Join(repo, ".gitignore"), "added.txt/child.txt\n")
		if err := os.MkdirAll(filepath.Join(repo, "added.txt"), 0o755); err != nil {
			t.Fatal(err)
		}
		writeFile(t, filepath.Join(repo, "added.txt", "child.txt"), "child\n")
		before := objectCount(t, repo)
		ok, err := VerifyDirtyDeltaApplied(context.Background(), repo, commit, finalTree)
		if err != nil {
			t.Fatalf("VerifyDirtyDeltaApplied: %v", err)
		}
		if ok {
			t.Error("VerifyDirtyDeltaApplied = true for a delta path that is a directory on disk")
		}
		if after := objectCount(t, repo); after != before {
			t.Errorf("VerifyDirtyDeltaApplied wrote %d object(s) while comparing a directory", after-before)
		}
	})
}

// TestSnapshotWorkingTreeSkipsStagedIgnoredDirectory: a staged ignored file
// replaced on disk by a directory is not force-added — recursing into it would
// capture every ignored child under it, content the landing never staged.
func TestSnapshotWorkingTreeSkipsStagedIgnoredDirectory(t *testing.T) {
	t.Parallel()

	repo := newRepo(t)
	mustWriteTest(t, filepath.Join(repo, ".gitignore"), "ign/\nsecret.txt\n")
	head := dirtyHead(t, repo)
	writeFile(t, filepath.Join(repo, "ign"), "staged content\n")
	git(t, repo, "add", "-f", "ign")
	if err := os.Remove(filepath.Join(repo, "ign")); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(repo, "ign"), 0o755); err != nil {
		t.Fatal(err)
	}
	mustWriteTest(t, filepath.Join(repo, "ign", "secret.txt"), "unrelated ignored child\n")
	_, tree, dirty, err := SnapshotDirty(context.Background(), repo, head)
	if err != nil || !dirty {
		t.Fatalf("SnapshotDirty: dirty=%v err=%v", dirty, err)
	}
	if out, err := gitTries(t, repo, "cat-file", "-e", tree+":ign/secret.txt"); err == nil {
		t.Errorf("snapshot captured ign/secret.txt under a staged ignored directory: %q", out)
	}
}

// TestCheckDirtyDeltaCollisionsCaseAlias: on a case-insensitive filesystem an
// ignored `README.md` and a delta writing `readme.md` are one file, so the
// delta must be refused; the case-folding helper is also checked directly so
// the rule is exercised on either kind of filesystem.
func TestCheckDirtyDeltaCollisionsCaseAlias(t *testing.T) {
	t.Parallel()

	if !deltaPathCollides([]string{"README.md"}, "readme.md", true) {
		t.Error("deltaPathCollides(fold) = false, want true for a case alias")
	}
	if deltaPathCollides([]string{"README.md"}, "readme.md", false) {
		t.Error("deltaPathCollides(exact) = true, want false for a case alias on a case-sensitive filesystem")
	}
	t.Run("ignored case alias", func(t *testing.T) {
		t.Parallel()

		repo := newRepo(t)
		if !isCaseInsensitiveRepo(context.Background(), repo) {
			t.Skip("repo is on a case-sensitive filesystem")
		}
		mustWriteTest(t, filepath.Join(repo, ".gitignore"), "readme.md\n")
		git(t, repo, "add", ".gitignore")
		git(t, repo, "-c", "user.email=t@e", "-c", "user.name=t", "commit", "-q", "-m", "ignore")
		head := dirtyHead(t, repo)
		writeFile(t, filepath.Join(repo, "README.md"), "user content\n")
		commit, _, _, err := SnapshotDirty(context.Background(), repo, head)
		if err != nil {
			t.Fatalf("SnapshotDirty: %v", err)
		}
		// The delta adds the lowercase alias of the ignored, on-disk name.
		finalTree := treeWith(t, repo, commit, map[string]string{"readme.md": "100644:packet\n"})
		err = CheckDirtyDeltaCollisions(context.Background(), repo, commit, finalTree)
		if err == nil || !strings.Contains(err.Error(), "ignored") {
			t.Errorf("case-alias collision: err = %v, want an ignored-file refusal", err)
		}
	})
}

// TestMaterializeDirtyDeltaRefusesGitlink: a delta that adds, deletes or
// typechanges a gitlink (mode 160000) refuses upfront, naming the path,
// before anything touches the working tree.
func TestMaterializeDirtyDeltaRefusesGitlink(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct{ name, status, mode string }{
		{"add", "A", gitlinkMode},
		{"delete", "D", gitlinkMode},
		{"modify", "M", gitlinkMode},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			repo := newRepo(t)
			head, err := HeadRev(context.Background(), repo)
			if err != nil {
				t.Fatal(err)
			}
			writeFile(t, filepath.Join(repo, "tracked.txt"), "user edit\n")
			commit, _, dirty, err := SnapshotDirty(context.Background(), repo, head)
			if err != nil || !dirty {
				t.Fatalf("SnapshotDirty: dirty=%v err=%v", dirty, err)
			}
			sub := rawBlob(t, repo, "submodule commit placeholder\n")
			switch tc.status {
			case "A", "M":
				// A gitlink at a path the snapshot does not have: an add.
				finalTree := rawTree(t, repo, []rawEntry{{gitlinkMode, "sub", sub}})
				err := MaterializeDirtyDelta(context.Background(), repo, commit, finalTree)
				if err == nil || !strings.Contains(err.Error(), "sub") {
					t.Fatalf("err = %v, want a gitlink refusal naming the path", err)
				}
			case "D":
				srcTree := rawTree(t, repo, []rawEntry{{gitlinkMode, "sub", sub}})
				commit = mustCommitTree(t, repo, srcTree, head)
				finalTree := rawTree(t, repo, nil)
				err := MaterializeDirtyDelta(context.Background(), repo, commit, finalTree)
				if err == nil || !strings.Contains(err.Error(), "sub") {
					t.Fatalf("err = %v, want a gitlink refusal naming the path", err)
				}
			}
			if got := mustReadFile(t, filepath.Join(repo, "tracked.txt")); got != "user edit\n" {
				t.Errorf("refused landing changed the working tree: %q", got)
			}
		})
	}
}

// mustCommitTree writes a commit over treeOID with parent into repo's object
// database and returns its OID.
func mustCommitTree(t *testing.T, repo, treeOID, parent string) string {
	t.Helper()
	oid, err := CommitTreeDeterministic(context.Background(), repo, treeOID, []string{parent}, "test fixture")
	if err != nil {
		t.Fatalf("CommitTreeDeterministic: %v", err)
	}
	return oid
}

// TestPackReadsRefuseSymlinks (C7/C5): every packfile read goes through
// os.OpenRoot(runDir), so a symlinked composed/ directory, a symlinked
// <prefix>.pack, a symlinked snapshot.pack and a packfile that simply lives
// outside the run directory are all refused by EnsureComposedCommit,
// EnsureCommit and ReadOnlyDiffTracked — a link planted in the run directory
// can never redirect a read outside it, or swap the packfile a run trusts for
// another file.
func TestPackReadsRefuseSymlinks(t *testing.T) {
	t.Parallel()

	repo := newRepo(t)
	head := dirtyHead(t, repo)
	tree := treeWith(t, repo, head, map[string]string{"a.txt": "100644:composed\n"})
	const msg = "drover: compose main/compose0 key"
	commit, err := CommitTreeDeterministic(context.Background(), repo, tree, []string{head}, msg)
	if err != nil {
		t.Fatalf("CommitTreeDeterministic: %v", err)
	}
	pack, err := PackCommitRange(context.Background(), repo, head, commit)
	if err != nil {
		t.Fatalf("PackCommitRange: %v", err)
	}
	// A real pack in an outside directory: neither a symlink to it nor a
	// symlinked composed/ pointing at it may be followed.
	outside := t.TempDir()
	realPack := filepath.Join(outside, "real.pack")
	if err := os.WriteFile(realPack, pack, 0o600); err != nil {
		t.Fatal(err)
	}
	// gc takes the unreferenced commit so every reader has to reach the pack;
	// a commit that already resolves short-circuits before reading anything.
	git(t, repo, "gc", "--prune=now", "--quiet")
	if CommitPresent(context.Background(), repo, commit) {
		t.Fatal("gc kept the composed commit; the pack reads would short-circuit")
	}
	// Each shape plants one link in a fresh run directory and returns the
	// packfile path the reader should be refused.
	cases := []struct {
		name  string
		plant func(t *testing.T, runDir string) string
	}{
		{"symlinked composed dir", func(t *testing.T, runDir string) string {
			if err := os.Symlink(outside, filepath.Join(runDir, "composed")); err != nil {
				t.Skipf("symlink: %v", err)
			}
			return filepath.Join(runDir, "composed", "real.pack")
		}},
		{"symlinked pack file", func(t *testing.T, runDir string) string {
			return symlinkedPack(t, runDir, filepath.Join("composed", "abc.pack"), realPack)
		}},
		{"symlinked snapshot.pack", func(t *testing.T, runDir string) string {
			return symlinkedPack(t, runDir, "snapshot.pack", realPack)
		}},
		{"pack outside run dir", func(t *testing.T, runDir string) string {
			return realPack
		}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			runDir := t.TempDir()
			packPath := tc.plant(t, runDir)
			if err := EnsureComposedCommit(context.Background(), repo, runDir, packPath, commit, tree, head, msg); err == nil {
				t.Errorf("EnsureComposedCommit accepted %s", tc.name)
			}
			if err := EnsureCommit(context.Background(), repo, runDir, commit, packPath); err == nil {
				t.Errorf("EnsureCommit accepted %s", tc.name)
			}
			if _, err := ReadOnlyDiffTracked(context.Background(), repo, commit, runDir, packPath); err == nil {
				t.Errorf("ReadOnlyDiffTracked accepted %s", tc.name)
			}
		})
	}
	// A symlink that stays INSIDE the run directory is refused too: os.OpenRoot
	// would follow it, so only the explicit root.Lstat guard refuses it. The
	// target lives in the same run directory, reached by a relative link.
	runDir := t.TempDir()
	if err := os.WriteFile(filepath.Join(runDir, "real-target"), pack, 0o600); err != nil {
		t.Fatal(err)
	}
	packPath := symlinkedPack(t, runDir, "snapshot.pack", "real-target")
	if err := EnsureCommit(context.Background(), repo, runDir, commit, packPath); err == nil {
		t.Error("EnsureCommit followed an intra-run symlink to another packfile")
	}
}

// symlinkedPack plants a symlink at <runDir>/<rel> pointing at target and
// returns the symlink's path.
func symlinkedPack(t *testing.T, runDir, rel, target string) string {
	t.Helper()
	packPath := filepath.Join(runDir, rel)
	if err := os.MkdirAll(filepath.Dir(packPath), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(target, packPath); err != nil {
		t.Skipf("symlink: %v", err)
	}
	return packPath
}

// TestDeterministicCommitPinsUTF8Encoding (C1): a repo (or global) config of
// i18n.commitEncoding=latin1 makes `git commit-tree` write an `encoding`
// header that deterministicCommitPayload does not carry, so the commit OID
// would stop reproducing from the recorded tree, parent and message and every
// composed commit would fail EnsureComposedCommit. Pinning the encoding keeps
// the payload exact, so the commit hashes to the recorded OID and both
// CommitTreeDeterministic and EnsureComposedCommit succeed.
func TestDeterministicCommitPinsUTF8Encoding(t *testing.T) {
	t.Parallel()

	repo := newRepo(t)
	head := dirtyHead(t, repo)
	git(t, repo, "config", "i18n.commitEncoding", "latin1")
	tree := treeWith(t, repo, head, map[string]string{"a.txt": "100644:composed\n"})
	commit, err := CommitTreeDeterministic(context.Background(), repo, tree, []string{head}, "drover: compose main/compose0 key")
	if err != nil {
		t.Fatalf("CommitTreeDeterministic under i18n.commitEncoding=latin1: %v", err)
	}
	if raw := git(t, repo, "cat-file", "commit", commit); strings.Contains(raw, "encoding ") {
		t.Errorf("composed commit carries an encoding header:\n%s", raw)
	}
	want, err := hashCommitPayload(context.Background(), repo,
		deterministicCommitPayload(tree, head, "drover: compose main/compose0 key"))
	if err != nil {
		t.Fatalf("hashCommitPayload: %v", err)
	}
	if commit != want {
		t.Fatalf("commit %s != deterministic payload commit %s", commit, want)
	}
	pack, err := PackCommitRange(context.Background(), repo, head, commit)
	if err != nil {
		t.Fatalf("PackCommitRange: %v", err)
	}
	runDir := t.TempDir()
	packPath := filepath.Join(runDir, "composed", "pack.pack")
	if err := os.MkdirAll(filepath.Dir(packPath), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(packPath, pack, 0o600); err != nil {
		t.Fatal(err)
	}
	git(t, repo, "gc", "--prune=now", "--quiet")
	if err := EnsureComposedCommit(context.Background(), repo, runDir, packPath, commit, tree, head,
		"drover: compose main/compose0 key"); err != nil {
		t.Errorf("EnsureComposedCommit under i18n.commitEncoding=latin1: %v", err)
	}
	if got, err := gitTries(t, repo, "rev-parse", "--verify", commit+"^{commit}"); err != nil {
		t.Errorf("commit absent after EnsureComposedCommit: %v\n%s", err, got)
	}
}

// TestMaterializeDirtyDeltaAppliesGitEOL: the delta's bytes are materialized
// through git's own checkout-index, so an eol=crlf attribute yields the CRLF
// working-tree bytes git would write, not the blob's LF bytes.
func TestMaterializeDirtyDeltaAppliesGitEOL(t *testing.T) {
	t.Parallel()

	repo := newRepo(t)
	mustWriteTest(t, filepath.Join(repo, ".gitattributes"), "*.txt text eol=crlf\n")
	git(t, repo, "add", ".gitattributes")
	git(t, repo, "-c", "user.email=t@e", "-c", "user.name=t", "commit", "-q", "-m", "attrs")
	head := dirtyHead(t, repo)
	writeFile(t, filepath.Join(repo, "tracked.txt"), "user edit\n")
	commit, _, dirty, err := SnapshotDirty(context.Background(), repo, head)
	if err != nil || !dirty {
		t.Fatalf("SnapshotDirty: dirty=%v err=%v", dirty, err)
	}
	finalTree := treeWith(t, repo, commit, map[string]string{"crlf.txt": "100644:one\ntwo\n"})
	if err := MaterializeDirtyDelta(context.Background(), repo, commit, finalTree); err != nil {
		t.Fatalf("MaterializeDirtyDelta: %v", err)
	}
	if got := mustReadFile(t, filepath.Join(repo, "crlf.txt")); got != "one\r\ntwo\r\n" {
		t.Errorf("crlf.txt = %q, want the CRLF bytes git's checkout writes", got)
	}
}

// TestMaterializeDirtyDeltaReplacesAtomically: an existing file at a
// modification target is replaced by rename, so the inode changes and the
// target is never missing; a symlink replaced by a file and a file replaced by
// a symlink both land.
func TestMaterializeDirtyDeltaReplacesAtomically(t *testing.T) {
	t.Parallel()

	repo := newRepo(t)
	writeFile(t, filepath.Join(repo, "tracked.txt"), "user edit\n")
	if err := os.Symlink("nowhere", filepath.Join(repo, "was_link")); err != nil {
		t.Fatal(err)
	}
	writeFile(t, filepath.Join(repo, "now_link"), "a file\n")
	head := dirtyHead(t, repo)
	commit, _, dirty, err := SnapshotDirty(context.Background(), repo, head)
	if err != nil || !dirty {
		t.Fatalf("SnapshotDirty: dirty=%v err=%v", dirty, err)
	}
	before, err := os.Lstat(filepath.Join(repo, "tracked.txt"))
	if err != nil {
		t.Fatal(err)
	}
	finalTree := treeWith(t, repo, commit, map[string]string{
		"tracked.txt": "100644:replaced\n",
		"was_link":    "100644:was a symlink\n",
		"now_link":    "120000:tracked.txt",
	})
	if err := MaterializeDirtyDelta(context.Background(), repo, commit, finalTree); err != nil {
		t.Fatalf("MaterializeDirtyDelta: %v", err)
	}
	after, err := os.Lstat(filepath.Join(repo, "tracked.txt"))
	if err != nil {
		t.Fatal(err)
	}
	if os.SameFile(before, after) {
		t.Error("tracked.txt was rewritten in place; want a rename over a fresh inode")
	}
	if got := mustReadFile(t, filepath.Join(repo, "tracked.txt")); got != "replaced\n" {
		t.Errorf("tracked.txt = %q", got)
	}
	if got := mustReadFile(t, filepath.Join(repo, "was_link")); got != "was a symlink\n" {
		t.Errorf("was_link = %q, want a regular file replacing the symlink", got)
	}
	fi, err := os.Lstat(filepath.Join(repo, "now_link"))
	if err != nil {
		t.Fatal(err)
	}
	if fi.Mode()&os.ModeSymlink == 0 {
		t.Errorf("now_link mode = %s, want a symlink", fi.Mode())
	}
	if target, err := os.Readlink(filepath.Join(repo, "now_link")); err != nil || target != "tracked.txt" {
		t.Errorf("now_link -> %q (err %v), want tracked.txt", target, err)
	}
}

// TestMaterializeDirtyDeltaPreservesPermissions: a landing rewrites content and
// the exec bit, never the user's own permissions — an existing narrow file
// stays narrow, and a directory an incoming write still needs keeps the mode it
// already had instead of being pruned and recreated at the default.
func TestMaterializeDirtyDeltaPreservesPermissions(t *testing.T) {
	t.Parallel()

	t.Run("existing file keeps its mode, exec bit follows the tree", func(t *testing.T) {
		t.Parallel()

		repo := newRepo(t)
		for _, name := range []string{"tight.txt", "script.txt"} {
			writeFile(t, filepath.Join(repo, name), "before\n")
			if err := os.Chmod(filepath.Join(repo, name), 0o600); err != nil {
				t.Fatal(err)
			}
		}
		head := dirtyHead(t, repo)
		commit, _, dirty, err := SnapshotDirty(context.Background(), repo, head)
		if err != nil || !dirty {
			t.Fatalf("SnapshotDirty: dirty=%v err=%v", dirty, err)
		}
		finalTree := treeWith(t, repo, commit, map[string]string{
			"tight.txt":  "100644:after\n",
			"script.txt": "100755:after\n",
		})
		if err := MaterializeDirtyDelta(context.Background(), repo, commit, finalTree); err != nil {
			t.Fatalf("MaterializeDirtyDelta: %v", err)
		}
		for name, want := range map[string]os.FileMode{"tight.txt": 0o600, "script.txt": 0o700} {
			fi, err := os.Lstat(filepath.Join(repo, name))
			if err != nil {
				t.Fatal(err)
			}
			if fi.Mode().Perm() != want {
				t.Errorf("%s mode = %o, want %o: a landing must not widen group or other bits", name, fi.Mode().Perm(), want)
			}
			if got := mustReadFile(t, filepath.Join(repo, name)); got != "after\n" {
				t.Errorf("%s = %q, want the new content", name, got)
			}
		}
	})
	t.Run("content-only edit keeps the physical mode", func(t *testing.T) {
		t.Parallel()

		// core.fileMode=false: git records 100644 for a file the user chmod'ed
		// 0744, so the delta is 100644 -> 100644 for a content-only edit.
		// Reading only the destination mode would classify the file as
		// non-executable and strip the exec bit the user set.
		repo := newRepo(t)
		git(t, repo, "config", "core.fileMode", "false")
		if err := os.WriteFile(filepath.Join(repo, "tool.txt"), []byte("before\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.Chmod(filepath.Join(repo, "tool.txt"), 0o744); err != nil {
			t.Fatal(err)
		}
		head := dirtyHead(t, repo)
		commit, _, dirty, err := SnapshotDirty(context.Background(), repo, head)
		if err != nil || !dirty {
			t.Fatalf("SnapshotDirty: dirty=%v err=%v", dirty, err)
		}
		finalTree := treeWith(t, repo, commit, map[string]string{"tool.txt": "100644:after\n"})
		if err := MaterializeDirtyDelta(context.Background(), repo, commit, finalTree); err != nil {
			t.Fatalf("MaterializeDirtyDelta: %v", err)
		}
		fi, err := os.Lstat(filepath.Join(repo, "tool.txt"))
		if err != nil {
			t.Fatal(err)
		}
		if fi.Mode().Perm() != 0o744 {
			t.Errorf("tool.txt mode = %o, want 744: a content-only edit must not move physical permissions", fi.Mode().Perm())
		}
		if got := mustReadFile(t, filepath.Join(repo, "tool.txt")); got != "after\n" {
			t.Errorf("tool.txt = %q, want the new content", got)
		}
	})
	t.Run("private directory survives a delete and add inside it", func(t *testing.T) {
		t.Parallel()

		repo := newRepo(t)
		dir := filepath.Join(repo, "private")
		if err := os.MkdirAll(dir, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.Chmod(dir, 0o700); err != nil {
			t.Fatal(err)
		}
		writeFile(t, filepath.Join(dir, "old.txt"), "old\n")
		head := dirtyHead(t, repo)
		commit, _, dirty, err := SnapshotDirty(context.Background(), repo, head)
		if err != nil || !dirty {
			t.Fatalf("SnapshotDirty: dirty=%v err=%v", dirty, err)
		}
		// The delta removes private's only file and adds another inside it: the
		// deletions pass empties private, and pruning it would make the install
		// recreate it at the default mode.
		finalTree := deltaTree(t, repo, commit, []string{"private/old.txt"},
			map[string]string{"private/new.txt": "100644:new\n"})
		if err := MaterializeDirtyDelta(context.Background(), repo, commit, finalTree); err != nil {
			t.Fatalf("MaterializeDirtyDelta: %v", err)
		}
		if got := mustReadFile(t, filepath.Join(dir, "new.txt")); got != "new\n" {
			t.Errorf("private/new.txt = %q, want the added content", got)
		}
		fi, err := os.Lstat(dir)
		if err != nil {
			t.Fatal(err)
		}
		if fi.Mode().Perm() != 0o700 {
			t.Errorf("private mode = %o, want 700: the landing recreated the user's directory", fi.Mode().Perm())
		}
	})
}

// TestSnapshotWorkingTreeRefusesSpecialFile: `git ls-files --others` skips
// FIFOs silently, so the snapshot walks the tree itself. An unignored FIFO
// refuses naming the file; an ignored one is the user's business and snapshots
// fine.
func TestSnapshotWorkingTreeRefusesSpecialFile(t *testing.T) {
	t.Parallel()

	t.Run("unignored fifo refuses", func(t *testing.T) {
		t.Parallel()

		repo := newRepo(t)
		head := dirtyHead(t, repo)
		writeFile(t, filepath.Join(repo, "tracked.txt"), "user edit\n")
		if err := syscall.Mkfifo(filepath.Join(repo, "pipe"), 0o644); err != nil {
			t.Fatal(err)
		}
		_, _, _, err := SnapshotDirty(context.Background(), repo, head)
		if err == nil || !strings.Contains(err.Error(), "pipe") || !strings.Contains(err.Error(), "special file") {
			t.Fatalf("err = %v, want a special-file refusal naming the FIFO", err)
		}
	})
	t.Run("ignored fifo snapshots", func(t *testing.T) {
		t.Parallel()

		repo := newRepo(t)
		mustWriteTest(t, filepath.Join(repo, ".gitignore"), "pipe\n")
		git(t, repo, "add", ".gitignore")
		git(t, repo, "-c", "user.email=t@e", "-c", "user.name=t", "commit", "-q", "-m", "ignore")
		head := dirtyHead(t, repo)
		writeFile(t, filepath.Join(repo, "tracked.txt"), "user edit\n")
		if err := syscall.Mkfifo(filepath.Join(repo, "pipe"), 0o644); err != nil {
			t.Fatal(err)
		}
		if _, _, dirty, err := SnapshotDirty(context.Background(), repo, head); err != nil || !dirty {
			t.Fatalf("SnapshotDirty: dirty=%v err=%v", dirty, err)
		}
	})
}

// TestSnapshotWorkingTreeRefusesDirtySubmodule: a tracked submodule with
// uncommitted or untracked content refuses even when the repository or
// .gitmodules configures submodule.<name>.ignore = all, which would otherwise
// hide the dirt from `git status`.
func TestSnapshotWorkingTreeRefusesDirtySubmodule(t *testing.T) {
	t.Parallel()

	repo := newRepo(t)
	sub := filepath.Join(t.TempDir(), "sub")
	mustGitInit(t, sub)
	writeFile(t, filepath.Join(sub, "s.txt"), "sub content\n")
	git(t, sub, "add", "s.txt")
	git(t, sub, "-c", "user.email=t@e", "-c", "user.name=t", "commit", "-q", "-m", "sub")
	git(t, repo, "-c", "protocol.file.allow=always", "submodule", "add", "-q", sub, "mod")
	git(t, repo, "-c", "user.email=t@e", "-c", "user.name=t", "commit", "-q", "-m", "add sub")
	git(t, repo, "config", "submodule.mod.ignore", "all")
	mustWriteTest(t, filepath.Join(repo, ".gitmodules"),
		"[submodule \"mod\"]\n\tpath = mod\n\turl = "+sub+"\n\tignore = all\n")
	git(t, repo, "add", ".gitmodules")
	git(t, repo, "-c", "user.email=t@e", "-c", "user.name=t", "commit", "-q", "-m", "ignore all")
	head := dirtyHead(t, repo)

	// Untracked content inside the submodule is dirt the snapshot tree cannot
	// record, and ignore=all hides it from plain `git status`.
	writeFile(t, filepath.Join(repo, "mod", "untracked.txt"), "stray\n")
	_, _, _, err := SnapshotDirty(context.Background(), repo, head)
	if err == nil || !strings.Contains(err.Error(), "submodule") || !strings.Contains(err.Error(), "mod") {
		t.Fatalf("err = %v, want a dirty-submodule refusal naming the submodule", err)
	}
}

// treeOIDOfHead returns the tree OID of commit, read-only.
func treeOIDOfHead(t *testing.T, repo, commit string) string {
	t.Helper()
	out, err := TreeOID(context.Background(), repo, commit)
	if err != nil {
		t.Fatalf("TreeOID: %v", err)
	}
	return out
}

// mustGitInit creates an empty git repository at dir.
func mustGitInit(t *testing.T, dir string) {
	t.Helper()
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	git(t, dir, "init", "-q")
}

// objectCount returns how many loose objects plus packed objects exist in
// repo's object database: the oracle for "this read wrote no object".
func objectCount(t *testing.T, repo string) int {
	t.Helper()
	loose, err := os.ReadDir(filepath.Join(repo, ".git", "objects"))
	if err != nil {
		t.Fatal(err)
	}
	n := 0
	for _, ent := range loose {
		if !ent.IsDir() || len(ent.Name()) != 2 {
			continue
		}
		objs, err := os.ReadDir(filepath.Join(repo, ".git", "objects", ent.Name()))
		if err != nil {
			t.Fatal(err)
		}
		n += len(objs)
	}
	packs, err := os.ReadDir(filepath.Join(repo, ".git", "objects", "pack"))
	if err != nil && !os.IsNotExist(err) {
		t.Fatal(err)
	}
	for _, ent := range packs {
		if strings.HasSuffix(ent.Name(), ".pack") {
			n++
		}
	}
	return n
}

// TestSnapshotDirtyCleanWritesNoObject: a clean checkout's snapshot writes no
// object at all — neither a commit, a tree nor a blob — so a `--from-dirty`
// run on clean work stays free.
func TestSnapshotDirtyCleanWritesNoObject(t *testing.T) {
	t.Parallel()

	repo := newRepo(t)
	head := dirtyHead(t, repo)
	before := objectCount(t, repo)
	if _, _, dirty, err := SnapshotDirty(context.Background(), repo, head); err != nil || dirty {
		t.Fatalf("SnapshotDirty: dirty=%v err=%v", dirty, err)
	}
	if after := objectCount(t, repo); after != before {
		t.Errorf("clean snapshot wrote objects: %d -> %d", before, after)
	}
}

// TestSnapshotDirtyIndexOnly: a checkout with a staged change the working tree
// reverted (or a `git rm --cached`) has a working tree equal to head's tree but
// is still dirty. It gets a snapshot commit over head's tree, so the run has a
// dirty base distinct from head and the staged-path collision guard still
// protects the staged path.
func TestSnapshotDirtyIndexOnly(t *testing.T) {
	t.Parallel()

	repo := newRepo(t)
	head := dirtyHead(t, repo)
	writeFile(t, filepath.Join(repo, "tracked.txt"), "staged then reverted\n")
	git(t, repo, "add", "tracked.txt")
	writeFile(t, filepath.Join(repo, "tracked.txt"), "hello\n")

	commit, tree, dirty, err := SnapshotDirty(context.Background(), repo, head)
	if err != nil {
		t.Fatalf("SnapshotDirty: %v", err)
	}
	if !dirty {
		t.Fatal("index-only dirty checkout reported clean")
	}
	if commit == head {
		t.Errorf("commit = head %s, want a snapshot commit distinct from head", head)
	}
	if want := strings.TrimSpace(git(t, repo, "rev-parse", head+"^{tree}")); tree != want {
		t.Errorf("tree = %s, want head's tree %s", tree, want)
	}
	staged, err := StagedPaths(context.Background(), repo)
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Contains(staged, "tracked.txt") {
		t.Fatalf("staged = %v, want tracked.txt", staged)
	}
}

// TestSnapshotDirtyKeepsForceStagedIgnoredPath: a path force-staged past
// .gitignore (`git add -f`) survives the snapshot, while a tracked path the
// user untracked with `git rm --cached` — still on disk, now ignored — does
// not: the snapshot records what the checkout tracks plus what it carries as
// untracked content, never content the user took out of tracking.
func TestSnapshotDirtyKeepsForceStagedIgnoredPath(t *testing.T) {
	t.Parallel()

	repo := newRepo(t)
	mustWriteTest(t, filepath.Join(repo, ".gitignore"), "ignored.bin\nuntracked.bin\n")
	mustWriteTest(t, filepath.Join(repo, "untracked.bin"), "legacy\n")
	git(t, repo, "add", ".gitignore")
	git(t, repo, "add", "-f", "untracked.bin")
	git(t, repo, "-c", "user.email=t@e", "-c", "user.name=t", "commit", "-q", "-m", "ignore")
	head := dirtyHead(t, repo)
	// The user force-stages one ignored path and untracks another, both still
	// on disk and both excluded by .gitignore.
	writeFile(t, filepath.Join(repo, "ignored.bin"), "secret\n")
	git(t, repo, "add", "-f", "ignored.bin")
	git(t, repo, "rm", "-q", "--cached", "untracked.bin")

	_, tree, dirty, err := SnapshotDirty(context.Background(), repo, head)
	if err != nil {
		t.Fatalf("SnapshotDirty: %v", err)
	}
	if !dirty {
		t.Fatal("force-staged ignored path reported clean")
	}
	if got := git(t, repo, "cat-file", "blob", tree+":ignored.bin"); got != "secret\n" {
		t.Errorf("snapshot ignored.bin = %q, want the force-staged content", got)
	}
	if out, err := gitTries(t, repo, "cat-file", "blob", tree+":untracked.bin"); err == nil {
		t.Errorf("snapshot kept untracked.bin the user ran `git rm --cached` on: %q", out)
	}
}

// TestReadOnlyDiffTrackedAfterGC: a snapshot commit taken by `git gc
// --prune=now` is read from the run's pack into a scratch object directory, so
// the diff works while <repo>/.git/objects gains nothing.
func TestReadOnlyDiffTrackedAfterGC(t *testing.T) {
	t.Parallel()

	repo := newRepo(t)
	head := dirtyHead(t, repo)
	writeFile(t, filepath.Join(repo, "tracked.txt"), "snapshot edit\n")
	commit, _, dirty, err := SnapshotDirty(context.Background(), repo, head)
	if err != nil || !dirty {
		t.Fatalf("SnapshotDirty: dirty=%v err=%v", dirty, err)
	}
	pack, err := PackCommitRange(context.Background(), repo, head, commit)
	if err != nil {
		t.Fatalf("PackCommitRange: %v", err)
	}
	packPath := filepath.Join(t.TempDir(), "snapshot.pack")
	if err := os.WriteFile(packPath, pack, 0o644); err != nil {
		t.Fatal(err)
	}
	git(t, repo, "gc", "--prune=now", "--quiet")
	if CommitPresent(context.Background(), repo, commit) {
		t.Fatal("gc kept the snapshot commit; the read-only path is not exercised")
	}
	writeFile(t, filepath.Join(repo, "tracked.txt"), "worktree edit\n")
	before := objectCount(t, repo)
	diff, err := ReadOnlyDiffTracked(context.Background(), repo, commit, filepath.Dir(packPath), packPath)
	if err != nil {
		t.Fatalf("ReadOnlyDiffTracked: %v", err)
	}
	if !strings.Contains(string(diff), "worktree edit") {
		t.Errorf("diff = %q, want the worktree edit against the snapshot", diff)
	}
	if after := objectCount(t, repo); after != before {
		t.Errorf("read-only diff wrote %d object(s) into the repo", after-before)
	}
	if CommitPresent(context.Background(), repo, commit) {
		t.Error("read-only diff restored the snapshot commit into the repo's object database")
	}
	// A missing pack fails closed rather than diffing against nothing.
	absent := filepath.Join(t.TempDir(), "absent.pack")
	if _, err := ReadOnlyDiffTracked(context.Background(), repo, commit, filepath.Dir(absent), absent); err == nil {
		t.Error("ReadOnlyDiffTracked accepted a missing pack")
	}
}
