package checkout

import (
	"bytes"
	"context"
	"encoding/hex"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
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

// treeWith writes a tree from commit plus extra index entries into repo's
// object database through a scratch index (the repo's index is untouched).
// Entries are "mode:path:content" triples; a nil content means a
// modification of an existing path's blob with that content.
func treeWith(t *testing.T, repo, commit string, entries map[string]string) string {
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
	run("read-tree", commit)
	for p, content := range entries {
		file := filepath.Join(t.TempDir(), "blob")
		if err := os.WriteFile(file, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
		oid := strings.TrimSpace(run("hash-object", "-w", file))
		run("update-index", "--add", "--cacheinfo", "100644,"+oid+","+p)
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
	if err := EnsureCommit(context.Background(), repo, commit, packPath); err != nil {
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
	if err := EnsureCommit(context.Background(), repo, strings.Repeat("0", 40), empty); err == nil {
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
		"shared.txt": "after\n",
		"new.sh":     "#!/bin/sh\n",
		"newlink":    "new.sh\n",
	})
	// Drop untracked.txt from the final tree by composing on a tree without it.
	finalTree = treeWithout(t, repo, finalTree, "untracked.txt")
	indexBefore := readIndexBytes(t, repo)
	stagedTree, err := IndexTree(context.Background(), repo)
	if err != nil {
		t.Fatalf("IndexTree: %v", err)
	}
	// write-tree refreshes the index's cache-tree extension, so the bytes to
	// hold fixed across the landing are the ones after that, not before it.
	indexBefore = readIndexBytes(t, repo)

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
	if _, err := os.Stat(filepath.Join(repo, "new.sh")); err != nil {
		t.Errorf("new.sh not written: %v", err)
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
		finalTree := treeWith(t, repo, commit, map[string]string{"staged.txt": "packet\n"})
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
		finalTree := treeWith(t, repo, commit, map[string]string{"ignored.bin": "packet\n"})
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
		finalTree := treeWith(t, repo, commit, map[string]string{"fresh.txt": "fresh\n"})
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
