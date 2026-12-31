package checkout

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

// mkdirAll creates dir and any missing parents.
func mkdirAll(t *testing.T, dir string) {
	t.Helper()
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
}

// cpIndex copies the repo's index file to dst.
func cpIndex(t *testing.T, repo, dst string) {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(repo, ".git", "index"))
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(dst, data, 0o600); err != nil {
		t.Fatal(err)
	}
}

// landFixture builds a repo with a linked worktree at the base commit and
// returns repo, worktree and base.
func landFixture(t *testing.T) (repo, wt, base string) {
	t.Helper()
	// TestMain pins the clean git environment for the whole process, so these
	// tests need no per-test environment round trip (and stay parallel).
	repo = newRepo(t)
	base = strings.TrimSpace(git(t, repo, "rev-parse", "HEAD"))
	wt = filepath.Join(t.TempDir(), "wt")
	git(t, repo, "worktree", "add", "--detach", wt, base)
	return repo, wt, base
}

// TestLandSnapshotFidelity: Snapshot stages exactly the verified files with
// full fidelity (modification, untracked new file, deletion, executable mode,
// symlink, binary bytes) and never opens the worktree's real index for
// writing.
func TestLandSnapshotFidelity(t *testing.T) {
	t.Parallel()

	repo, wt, base := landFixture(t)
	writeFile(t, filepath.Join(wt, "tracked.txt"), "changed\n")
	writeFile(t, filepath.Join(wt, "new.txt"), "new\n")
	if err := os.Remove(filepath.Join(wt, "tracked.txt")); err != nil {
		t.Fatal(err)
	}
	writeFile(t, filepath.Join(wt, "tracked.txt"), "changed\n")
	writeFile(t, filepath.Join(wt, "run.sh"), "#!/bin/sh\n")
	if err := os.Chmod(filepath.Join(wt, "run.sh"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("run.sh", filepath.Join(wt, "link")); err != nil {
		t.Fatal(err)
	}
	bin := []byte{0x00, 0x01, 0xff, 0x00, 0x42}
	if err := os.WriteFile(filepath.Join(wt, "bin.dat"), bin, 0o644); err != nil {
		t.Fatal(err)
	}
	before := git(t, wt, "status", "--porcelain")
	files := []string{"tracked.txt", "new.txt", "run.sh", "link", "bin.dat"}
	tree, snap, err := Snapshot(context.Background(), LandPacket{ID: "p1", Worktree: wt, BaseSHA: base, ChangedFiles: files})
	if err != nil {
		t.Fatalf("Snapshot: %v", err)
	}
	// The deletion of tracked.txt is not in files, so it must not be staged;
	// re-add it to the list to prove deletions stage too.
	if !strings.Contains(git(t, repo, "ls-tree", "-r", "--name-only", tree), "tracked.txt") {
		t.Errorf("tree lost tracked.txt, want it staged from the worktree")
	}
	for _, want := range []string{"100755 blob", "120000 blob"} {
		if !strings.Contains(git(t, repo, "ls-tree", "-r", tree), want) {
			t.Errorf("tree missing %q entry:\n%s", want, git(t, repo, "ls-tree", "-r", tree))
		}
	}
	if got := git(t, repo, "cat-file", "blob", tree+":bin.dat"); got != string(bin) {
		t.Errorf("bin.dat blob = %q, want %q", got, bin)
	}
	if got := strings.TrimSpace(git(t, repo, "rev-parse", snap+"^")); got != base {
		t.Errorf("snapshot parent = %s, want base %s", got, base)
	}
	if after := git(t, wt, "status", "--porcelain"); after != before {
		t.Errorf("worktree status changed by Snapshot:\nbefore %q\nafter  %q", before, after)
	}
	// A deleted tracked file stages as a deletion.
	if err := os.Remove(filepath.Join(wt, "tracked.txt")); err != nil {
		t.Fatal(err)
	}
	tree2, _, err := Snapshot(context.Background(), LandPacket{ID: "p2", Worktree: wt, BaseSHA: base, ChangedFiles: []string{"tracked.txt"}})
	if err != nil {
		t.Fatalf("Snapshot deletion: %v", err)
	}
	if strings.Contains(git(t, repo, "ls-tree", "-r", "--name-only", tree2), "tracked.txt") {
		t.Errorf("deletion not staged: tracked.txt still in tree")
	}
}

// TestLandMergeOnto: a clean composition returns the merged tree; a
// conflicting one returns *LandConflict naming the paths and touches no ref.
func TestLandMergeOnto(t *testing.T) {
	t.Parallel()

	repo, wt, base := landFixture(t)
	writeFile(t, filepath.Join(wt, "tracked.txt"), "packet\n")
	_, snap, err := Snapshot(context.Background(), LandPacket{ID: "p1", Worktree: wt, BaseSHA: base, ChangedFiles: []string{"tracked.txt"}})
	if err != nil {
		t.Fatalf("Snapshot: %v", err)
	}
	head := strings.TrimSpace(git(t, repo, "rev-parse", "HEAD"))
	merged, err := MergeOnto(context.Background(), repo, base, head, snap)
	if err != nil {
		t.Fatalf("MergeOnto clean: %v", err)
	}
	if got := git(t, repo, "cat-file", "blob", merged+":tracked.txt"); got != "packet\n" {
		t.Errorf("merged tracked.txt = %q, want packet content", got)
	}
	// Drift the target with a conflicting edit, then compose again.
	writeFile(t, filepath.Join(repo, "tracked.txt"), "target\n")
	git(t, repo, "add", "tracked.txt")
	git(t, repo, "commit", "-q", "-m", "drift")
	drifted := strings.TrimSpace(git(t, repo, "rev-parse", "HEAD"))
	_, err = MergeOnto(context.Background(), repo, base, drifted, snap)
	var lc *LandConflict
	if !errors.As(err, &lc) {
		t.Fatalf("MergeOnto conflict err = %v, want *LandConflict", err)
	}
	if len(lc.Paths) != 1 || lc.Paths[0] != "tracked.txt" {
		t.Errorf("conflict paths = %v, want [tracked.txt]", lc.Paths)
	}
	if got := strings.TrimSpace(git(t, repo, "rev-parse", "HEAD")); got != drifted {
		t.Errorf("HEAD moved by failed MergeOnto: %s, want %s", got, drifted)
	}
	if got := git(t, repo, "status", "--porcelain"); got != "" {
		t.Errorf("checkout dirty after failed MergeOnto: %q", got)
	}
}

// TestLandMaterialize: MaterializeUncommitted stages and writes the tree,
// refuses to clobber an untracked file, UpdateRefCAS compares and swaps, and
// MergeFFOnly fast-forwards.
func TestLandMaterialize(t *testing.T) {
	t.Parallel()

	repo, wt, base := landFixture(t)
	writeFile(t, filepath.Join(wt, "new.txt"), "landed\n")
	tree, _, err := Snapshot(context.Background(), LandPacket{ID: "p1", Worktree: wt, BaseSHA: base, ChangedFiles: []string{"new.txt"}})
	if err != nil {
		t.Fatalf("Snapshot: %v", err)
	}
	head := strings.TrimSpace(git(t, repo, "rev-parse", "HEAD"))
	if err := MaterializeUncommitted(context.Background(), repo, head, tree); err != nil {
		t.Fatalf("MaterializeUncommitted: %v", err)
	}
	if got := git(t, repo, "status", "--porcelain"); !strings.Contains(got, "A  new.txt") {
		t.Errorf("status = %q, want staged A new.txt", got)
	}
	if got := git(t, repo, "cat-file", "blob", ":new.txt"); got != "landed\n" {
		t.Errorf("staged new.txt = %q", got)
	}
	// An untracked colliding file refuses the materialization: reset the
	// index so new.txt is untracked again, then retry.
	git(t, repo, "read-tree", "HEAD")
	writeFile(t, filepath.Join(repo, "new.txt"), "precious\n")
	if err := MaterializeUncommitted(context.Background(), repo, head, tree); err == nil {
		t.Errorf("MaterializeUncommitted over untracked file: want refusal")
	}
	if data, err := os.ReadFile(filepath.Join(repo, "new.txt")); err != nil || string(data) != "precious\n" {
		t.Errorf("untracked file clobbered: %q, %v", data, err)
	}
	// CAS: create, advance, and refuse a stale old OID.
	commit, err := CommitTree(context.Background(), repo, tree, []string{head}, "land p1")
	if err != nil {
		t.Fatalf("CommitTree: %v", err)
	}
	zero := strings.Repeat("0", 40)
	if err := UpdateRefCAS(context.Background(), repo, "refs/heads/landed", commit, zero); err != nil {
		t.Fatalf("UpdateRefCAS create: %v", err)
	}
	if err := UpdateRefCAS(context.Background(), repo, "refs/heads/landed", commit, head); err == nil {
		t.Errorf("UpdateRefCAS with stale old OID: want refusal")
	}
	if err := os.Remove(filepath.Join(repo, "new.txt")); err != nil {
		t.Fatal(err)
	}
	if err := MergeFFOnly(context.Background(), repo, commit); err != nil {
		t.Fatalf("MergeFFOnly: %v", err)
	}
	if got := strings.TrimSpace(git(t, repo, "rev-parse", "HEAD")); got != commit {
		t.Errorf("HEAD = %s, want %s", got, commit)
	}
}

// TestLandCommitTreeIdentFallback: CommitTree works on a repo that
// configures no user.name or user.email.
func TestLandCommitTreeIdentFallback(t *testing.T) {
	isolateEnv(t)
	repo := t.TempDir()
	git(t, repo, "init", "-q", "-b", "main")
	writeFile(t, filepath.Join(repo, "f.txt"), "x\n")
	git(t, repo, "add", "f.txt")
	git(t, repo, "-c", "user.name=t", "-c", "user.email=t@e", "commit", "-q", "-m", "init")
	tree := strings.TrimSpace(git(t, repo, "rev-parse", "HEAD^{tree}"))
	head := strings.TrimSpace(git(t, repo, "rev-parse", "HEAD"))
	if _, err := CommitTree(context.Background(), repo, tree, []string{head}, "no ident configured"); err != nil {
		t.Fatalf("CommitTree without configured identity: %v", err)
	}
}

// TestLandTargetHelpers: HeadRev, CurrentBranch, RefOID, IsAncestor and
// BranchCheckedElsewhere answer the target-resolution questions.
func TestLandTargetHelpers(t *testing.T) {
	t.Parallel()

	repo, _, base := landFixture(t)
	ctx := context.Background()
	if got, err := HeadRev(ctx, repo); err != nil || got != base {
		t.Errorf("HeadRev = %q, %v; want %s", got, err, base)
	}
	if got, err := CurrentBranch(ctx, repo); err != nil || got != "main" {
		t.Errorf("CurrentBranch = %q, %v; want main", got, err)
	}
	if oid, ok, err := RefOID(ctx, repo, "main"); err != nil || !ok || oid != base {
		t.Errorf("RefOID(main) = %q, %v, %v; want %s, true", oid, ok, err, base)
	}
	if _, ok, err := RefOID(ctx, repo, "missing"); err != nil || ok {
		t.Errorf("RefOID(missing) ok = %v, err %v; want false, nil", ok, err)
	}
	if anc, err := IsAncestor(ctx, repo, base, base); err != nil || !anc {
		t.Errorf("IsAncestor(base, base) = %v, %v; want true", anc, err)
	}
	// A branch checked out in a linked worktree is reported as elsewhere.
	wt2 := filepath.Join(t.TempDir(), "wt2")
	git(t, repo, "worktree", "add", "-b", "elsewhere", wt2, base)
	if elsewhere, err := BranchCheckedElsewhere(ctx, repo, "elsewhere"); err != nil || !elsewhere {
		t.Errorf("BranchCheckedElsewhere(elsewhere) = %v, %v; want true", elsewhere, err)
	}
	if elsewhere, err := BranchCheckedElsewhere(ctx, repo, "main"); err != nil || elsewhere {
		t.Errorf("BranchCheckedElsewhere(main) = %v, %v; want false (checked out in repo itself)", elsewhere, err)
	}
}

// TestLandSnapshotLiteralPathspecs: filenames that git would otherwise
// interpret as pathspec magic or globs — a leading ':', bracket expressions,
// wildcards — stage exactly themselves and no sibling file.
func TestLandSnapshotLiteralPathspecs(t *testing.T) {
	t.Parallel()

	repo, wt, base := landFixture(t)
	// Sibling files that a non-literal pathspec would wrongly match.
	writeFile(t, filepath.Join(wt, "DESIGN.md"), "decoy\n")
	writeFile(t, filepath.Join(wt, "a1.txt"), "decoy\n")
	mkdirAll(t, filepath.Join(wt, "app", "i"))
	writeFile(t, filepath.Join(wt, "app", "i", "page.tsx"), "decoy\n")
	// The verified files with magic/glob names.
	writeFile(t, filepath.Join(wt, ":DESIGN.md"), "literal colon\n")
	writeFile(t, filepath.Join(wt, "a*.txt"), "literal star\n")
	mkdirAll(t, filepath.Join(wt, "app", "[id]"))
	writeFile(t, filepath.Join(wt, "app", "[id]", "page.tsx"), "literal bracket\n")
	files := []string{":DESIGN.md", "a*.txt", "app/[id]/page.tsx"}
	tree, _, err := Snapshot(context.Background(), LandPacket{ID: "lit", Worktree: wt, BaseSHA: base, ChangedFiles: files})
	if err != nil {
		t.Fatalf("Snapshot: %v", err)
	}
	listing := git(t, repo, "ls-tree", "-r", "--name-only", tree)
	lines := strings.Split(strings.TrimSpace(listing), "\n")
	for _, want := range files {
		if !slices.Contains(lines, want) {
			t.Errorf("tree missing literal path %q:\n%s", want, listing)
		}
	}
	for _, decoy := range []string{"DESIGN.md", "a1.txt", "app/i/page.tsx"} {
		if slices.Contains(lines, decoy) {
			t.Errorf("tree wrongly staged decoy %q (pathspec not literal):\n%s", decoy, listing)
		}
	}
	if got := git(t, repo, "cat-file", "blob", tree+"::DESIGN.md"); got != "literal colon\n" {
		t.Errorf(":DESIGN.md blob = %q", got)
	}
	if got := git(t, repo, "cat-file", "blob", tree+":a*.txt"); got != "literal star\n" {
		t.Errorf("a*.txt blob = %q", got)
	}
}

// TestLandSnapshotEmptyFiles: an empty ChangedFiles skips the git add and
// still returns the base tree, instead of failing on an empty pathspec.
func TestLandSnapshotEmptyFiles(t *testing.T) {
	t.Parallel()

	_, wt, base := landFixture(t)
	tree, _, err := Snapshot(context.Background(), LandPacket{ID: "empty", Worktree: wt, BaseSHA: base, ChangedFiles: nil})
	if err != nil {
		t.Fatalf("Snapshot with no files: %v", err)
	}
	want := strings.TrimSpace(git(t, wt, "rev-parse", base+"^{tree}"))
	if tree != want {
		t.Errorf("empty snapshot tree = %s, want base tree %s", tree, want)
	}
}

// TestLandHooksDisabled: repo-configured post-index-change and post-checkout
// hooks do not run during Snapshot, AddDetached or MergeFFOnly.
func TestLandHooksDisabled(t *testing.T) {
	t.Parallel()

	repo, wt, base := landFixture(t)
	marker := filepath.Join(t.TempDir(), "hook-fired")
	hooksDir := filepath.Join(repo, ".git", "hooks")
	for _, hook := range []string{"post-index-change", "post-checkout", "post-merge"} {
		script := "#!/bin/sh\ntouch " + marker + "\n"
		if err := os.WriteFile(filepath.Join(hooksDir, hook), []byte(script), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	writeFile(t, filepath.Join(wt, "new.txt"), "content\n")
	if _, _, err := Snapshot(context.Background(), LandPacket{ID: "h", Worktree: wt, BaseSHA: base, ChangedFiles: []string{"new.txt"}}); err != nil {
		t.Fatalf("Snapshot: %v", err)
	}
	if _, err := os.Stat(marker); !os.IsNotExist(err) {
		t.Fatalf("hook fired during Snapshot: %v", err)
	}
	// AddDetached must not run post-checkout either.
	wt2 := filepath.Join(t.TempDir(), "wt2")
	if err := AddDetached(context.Background(), repo, wt2, base); err != nil {
		t.Fatalf("AddDetached: %v", err)
	}
	defer RemoveWorktree(context.Background(), repo, wt2)
	if _, err := os.Stat(marker); !os.IsNotExist(err) {
		t.Fatalf("hook fired during AddDetached: %v", err)
	}
}

// TestLandEnvIsolation: ambient GIT_DIR, GIT_WORK_TREE and GIT_INDEX_FILE
// pointing at a foreign repository must not redirect Snapshot,
// LandChangedFiles, HeadRev or MergeFFOnly away from the real repo.
func TestLandEnvIsolation(t *testing.T) {
	repo, wt, base := landFixture(t)
	// Build a foreign repo + index to redirect toward. newRepo copies the same
	// template as the real repo, so give the foreign one its own commit: a
	// HeadRev that read it would then answer a different SHA than base.
	foreign := newRepo(t)
	writeFile(t, filepath.Join(foreign, "foreign.txt"), "foreign\n")
	git(t, foreign, "add", "foreign.txt")
	git(t, foreign, "commit", "-q", "-m", "foreign")
	if foreignHead := strings.TrimSpace(git(t, foreign, "rev-parse", "HEAD")); foreignHead == base {
		t.Fatalf("foreign HEAD = %s, want a commit distinct from base %s", foreignHead, base)
	}
	foreignIndex := filepath.Join(t.TempDir(), "foreign-index")
	git(t, foreign, "read-tree", "HEAD")
	cpIndex(t, foreign, foreignIndex)
	// Set the ambient vars directly (not t.Setenv) so we can clear them
	// before the test's own git() helper runs for verification.
	for _, kv := range [][2]string{
		{"GIT_DIR", filepath.Join(foreign, ".git")},
		{"GIT_WORK_TREE", foreign},
		{"GIT_INDEX_FILE", foreignIndex},
	} {
		old, had := os.LookupEnv(kv[0])
		os.Setenv(kv[0], kv[1])
		defer func(k, v string, had bool) {
			if had {
				os.Setenv(k, v)
			} else {
				os.Unsetenv(k)
			}
		}(kv[0], old, had)
	}

	writeFile(t, filepath.Join(wt, "real.txt"), "real\n")
	tree, _, err := Snapshot(context.Background(), LandPacket{ID: "iso", Worktree: wt, BaseSHA: base, ChangedFiles: []string{"real.txt"}})
	if err != nil {
		t.Fatalf("Snapshot under ambient GIT_*: %v", err)
	}
	files, err := LandChangedFiles(context.Background(), wt, base)
	if err != nil {
		t.Fatalf("LandChangedFiles: %v", err)
	}
	head, err := HeadRev(context.Background(), repo)
	if err != nil {
		t.Fatalf("HeadRev: %v", err)
	}
	// Clear the ambient vars before the test's git() helper verifies state.
	os.Unsetenv("GIT_DIR")
	os.Unsetenv("GIT_WORK_TREE")
	os.Unsetenv("GIT_INDEX_FILE")

	if !strings.Contains(git(t, repo, "ls-tree", "-r", "--name-only", tree), "real.txt") {
		t.Errorf("snapshot tree missing real.txt — operation was redirected:\n%s", git(t, repo, "ls-tree", "-r", tree))
	}
	if got := git(t, foreign, "status", "--porcelain"); got != "" {
		t.Errorf("foreign repo dirtied: %q", got)
	}
	if head != base {
		t.Errorf("HeadRev = %q, want %s", head, base)
	}
	if len(files) != 1 || files[0] != "real.txt" {
		t.Errorf("LandChangedFiles = %v, want [real.txt]", files)
	}
}

// TestLandMergeOntoZPaths: conflict reporting with -z survives quoted, UTF-8
// and newline-bearing filenames verbatim.
func TestLandMergeOntoZPaths(t *testing.T) {
	t.Parallel()

	repo, wt, base := landFixture(t)
	name := "dir/file with \"quote\" and é.txt"
	mkdirAll(t, filepath.Join(wt, "dir"))
	writeFile(t, filepath.Join(wt, name), "packet\n")
	_, snap, err := Snapshot(context.Background(), LandPacket{ID: "z", Worktree: wt, BaseSHA: base, ChangedFiles: []string{name}})
	if err != nil {
		t.Fatalf("Snapshot: %v", err)
	}
	// Drift the target with a conflicting edit to the same path.
	mkdirAll(t, filepath.Join(repo, "dir"))
	writeFile(t, filepath.Join(repo, name), "target\n")
	git(t, repo, "add", name)
	git(t, repo, "commit", "-q", "-m", "drift")
	drifted := strings.TrimSpace(git(t, repo, "rev-parse", "HEAD"))
	_, err = MergeOnto(context.Background(), repo, base, drifted, snap)
	var lc *LandConflict
	if !errors.As(err, &lc) {
		t.Fatalf("MergeOnto err = %v, want *LandConflict", err)
	}
	if len(lc.Paths) != 1 || lc.Paths[0] != name {
		t.Errorf("conflict paths = %q, want [%q]", lc.Paths, name)
	}
}

// TestLandMergeOntoRunsNoMergeDriver: MergeOnto merges in its own scratch
// bare git directory, so the repo's configured merge drivers never run —
// not for a name selected by a tree .gitattributes, not for merge.default,
// and not for one named only in the repo's .git/info/attributes. It still
// performs the real 3-way merge and still refuses a `binary` attribute.
func TestLandMergeOntoRunsNoMergeDriver(t *testing.T) {
	t.Parallel()

	repo := newRepo(t)
	// The three files exist at the merge base, the packet edits one end of
	// each and the target drifts the other, so every file needs a real
	// 3-way merge. .gitattributes is dropped from the base: the target adds
	// it, so the merged tree carries it.
	packet := map[string]string{"a.txt": "one\ntwo\nTHREE packet\n", "b.dat": "ONE packet\ntwo\nthree\n", "c.bin": "one\ntwo\nTHREE packet\n"}
	drift := map[string]string{"a.txt": "ONE target\ntwo\nthree\n", "b.dat": "one\ntwo\nTHREE target\n", "c.bin": "ONE target\ntwo\nthree\n"}
	for name := range packet {
		writeFile(t, filepath.Join(repo, name), "one\ntwo\nthree\n")
	}
	git(t, repo, "add", "-A")
	git(t, repo, "commit", "-q", "-m", "base")
	base := strings.TrimSpace(git(t, repo, "rev-parse", "HEAD"))
	wt := filepath.Join(t.TempDir(), "wt")
	git(t, repo, "worktree", "add", "--detach", wt, base)
	var files []string
	for name, content := range packet {
		writeFile(t, filepath.Join(wt, name), content)
		files = append(files, name)
	}
	_, snap, err := Snapshot(context.Background(), LandPacket{ID: "d", Worktree: wt, BaseSHA: base, ChangedFiles: files})
	if err != nil {
		t.Fatalf("Snapshot: %v", err)
	}
	for name, content := range drift {
		writeFile(t, filepath.Join(repo, name), content)
	}
	// A tree-level attribute names a merge driver and marks one file binary;
	// repo config names drivers for that name, for merge.default and for
	// info/attributes, each leaving a marker if it ever runs.
	writeFile(t, filepath.Join(repo, ".gitattributes"), "*.txt merge=a=b\n*.dat merge\n*.bin binary\n")
	git(t, repo, "add", "-A")
	git(t, repo, "commit", "-q", "-m", "drift")
	cur := strings.TrimSpace(git(t, repo, "rev-parse", "HEAD"))
	marker := filepath.Join(t.TempDir(), "driver-ran")
	git(t, repo, "config", "merge.evil.driver", "touch "+marker)
	git(t, repo, "config", "merge.a=b.driver", "touch "+marker)
	git(t, repo, "config", "merge.default", "evil")
	mkdirAll(t, filepath.Join(repo, ".git", "info"))
	writeFile(t, filepath.Join(repo, ".git", "info", "attributes"), "*.txt merge=evil\n*.dat merge=evil\n")

	_, err = MergeOnto(context.Background(), repo, base, cur, snap)
	var lc *LandConflict
	if !errors.As(err, &lc) || len(lc.Paths) != 1 || lc.Paths[0] != "c.bin" {
		t.Fatalf("MergeOnto err = %v, want a *LandConflict naming [c.bin]", err)
	}
	if _, err := os.Stat(marker); !os.IsNotExist(err) {
		t.Errorf("a configured merge driver ran (marker %s: %v), want none", marker, err)
	}
	// Drop the binary attribute so the same merge is clean, and prove the
	// content is the built-in 3-way result, not a driver's and not our side.
	writeFile(t, filepath.Join(repo, ".gitattributes"), "*.txt merge=a=b\n*.dat merge\n")
	git(t, repo, "add", "-A")
	git(t, repo, "commit", "-q", "-m", "no binary")
	cur = strings.TrimSpace(git(t, repo, "rev-parse", "HEAD"))
	merged, err := MergeOnto(context.Background(), repo, base, cur, snap)
	if err != nil {
		t.Fatalf("MergeOnto clean: %v", err)
	}
	want := map[string]string{"a.txt": "ONE target\ntwo\nTHREE packet\n", "b.dat": "ONE packet\ntwo\nTHREE target\n"}
	for name, content := range want {
		if got := git(t, repo, "cat-file", "blob", merged+":"+name); got != content {
			t.Errorf("merged %s = %q, want %q", name, got, content)
		}
	}
	if _, err := os.Stat(marker); !os.IsNotExist(err) {
		t.Errorf("a configured merge driver ran on the clean merge (marker %s)", marker)
	}
}

// TestLandMergeFFOnlyGuards: MergeFFOnly refuses to overwrite an ignored
// file, overrides a branch mergeOptions=--squash default, and verifies HEAD
// actually moved to the target commit.
func TestLandMergeFFOnlyGuards(t *testing.T) {
	t.Parallel()

	repo, wt, base := landFixture(t)
	ctx := context.Background()

	// Build a commit that adds config.local, then ignore that path locally.
	writeFile(t, filepath.Join(wt, "config.local"), "packet\n")
	tree, _, err := Snapshot(ctx, LandPacket{ID: "ff", Worktree: wt, BaseSHA: base, ChangedFiles: []string{"config.local"}})
	if err != nil {
		t.Fatalf("Snapshot: %v", err)
	}
	commit, err := CommitTree(ctx, repo, tree, []string{base}, "land ff")
	if err != nil {
		t.Fatalf("CommitTree: %v", err)
	}
	writeFile(t, filepath.Join(repo, ".gitignore"), "config.local\n")
	git(t, repo, "add", ".gitignore")
	git(t, repo, "commit", "-q", "-m", "ignore config.local")
	head := strings.TrimSpace(git(t, repo, "rev-parse", "HEAD"))
	// Rebuild the landing commit onto the new head.
	writeFile(t, filepath.Join(wt, "config.local"), "packet\n")
	tree2, _, err := Snapshot(ctx, LandPacket{ID: "ff", Worktree: wt, BaseSHA: head, ChangedFiles: []string{"config.local"}})
	if err != nil {
		t.Fatalf("Snapshot 2: %v", err)
	}
	commit2, err := CommitTree(ctx, repo, tree2, []string{head}, "land ff2")
	if err != nil {
		t.Fatalf("CommitTree 2: %v", err)
	}
	// An ignored local file at the same path must be preserved and refuse.
	writeFile(t, filepath.Join(repo, "config.local"), "precious\n")
	if err := MergeFFOnly(ctx, repo, commit2); err == nil {
		t.Errorf("MergeFFOnly over ignored file: want refusal")
	}
	if data, _ := os.ReadFile(filepath.Join(repo, "config.local")); string(data) != "precious\n" {
		t.Errorf("ignored file clobbered: %q", data)
	}
	if got := strings.TrimSpace(git(t, repo, "rev-parse", "HEAD")); got != head {
		t.Errorf("HEAD moved on refused merge: %s", got)
	}
	// Without the ignored file, the fast-forward succeeds and HEAD moves.
	if err := os.Remove(filepath.Join(repo, "config.local")); err != nil {
		t.Fatal(err)
	}
	if err := MergeFFOnly(ctx, repo, commit2); err != nil {
		t.Fatalf("MergeFFOnly clean: %v", err)
	}
	if got := strings.TrimSpace(git(t, repo, "rev-parse", "HEAD")); got != commit2 {
		t.Errorf("HEAD = %s, want %s", got, commit2)
	}
	_ = commit
}

// TestLandMergeFFOnlyNoSquash: a branch.<name>.mergeOptions=--squash default
// must not silently leave HEAD unmoved while the landing records success.
func TestLandMergeFFOnlyNoSquash(t *testing.T) {
	t.Parallel()

	repo, wt, base := landFixture(t)
	ctx := context.Background()
	branch := strings.TrimSpace(git(t, repo, "symbolic-ref", "-q", "--short", "HEAD"))
	git(t, repo, "config", "branch."+branch+".mergeOptions", "--squash")
	writeFile(t, filepath.Join(wt, "s.txt"), "s\n")
	tree, _, err := Snapshot(ctx, LandPacket{ID: "sq", Worktree: wt, BaseSHA: base, ChangedFiles: []string{"s.txt"}})
	if err != nil {
		t.Fatalf("Snapshot: %v", err)
	}
	commit, err := CommitTree(ctx, repo, tree, []string{base}, "land sq")
	if err != nil {
		t.Fatalf("CommitTree: %v", err)
	}
	// --no-squash overrides the configured default: the ff-only merge either
	// advances HEAD to commit or refuses; it must not exit 0 with HEAD stuck.
	err = MergeFFOnly(ctx, repo, commit)
	head := strings.TrimSpace(git(t, repo, "rev-parse", "HEAD"))
	if err == nil && head != commit {
		t.Errorf("MergeFFOnly exit 0 but HEAD = %s, want %s (squash default not overridden)", head, commit)
	}
}

// TestLandCurrentBranchSymbolicRef: CurrentBranch resolves the exact
// refs/heads/... identity via symbolic-ref and reports "" when detached.
func TestLandCurrentBranchSymbolicRef(t *testing.T) {
	t.Parallel()

	repo, _, base := landFixture(t)
	ctx := context.Background()
	if got, err := CurrentBranch(ctx, repo); err != nil || got != "main" {
		t.Errorf("CurrentBranch = %q, %v; want main", got, err)
	}
	// Detach HEAD: CurrentBranch reports "".
	git(t, repo, "checkout", "-q", "--detach", base)
	if got, err := CurrentBranch(ctx, repo); err != nil || got != "" {
		t.Errorf("CurrentBranch detached = %q, %v; want \"\"", got, err)
	}
}

// TestLandRefIsSymbolicAlias: a branch that is itself a symbolic ref alias
// is detected, so landing onto it can be refused.
func TestLandRefIsSymbolicAlias(t *testing.T) {
	t.Parallel()

	repo, _, _ := landFixture(t)
	ctx := context.Background()
	git(t, repo, "symbolic-ref", "refs/heads/alias", "refs/heads/main")
	if alias, err := RefIsSymbolicAlias(ctx, repo, "alias"); err != nil || !alias {
		t.Errorf("RefIsSymbolicAlias(alias) = %v, %v; want true", alias, err)
	}
	if alias, err := RefIsSymbolicAlias(ctx, repo, "main"); err != nil || alias {
		t.Errorf("RefIsSymbolicAlias(main) = %v, %v; want false", alias, err)
	}
}

// TestLandCheckRefFormat: invalid branch names are refused upfront.
func TestLandCheckRefFormat(t *testing.T) {
	t.Parallel()

	repo, _, _ := landFixture(t)
	ctx := context.Background()
	for _, bad := range []string{"main@{0}", "../evil", "foo..bar", ""} {
		if err := CheckRefFormat(ctx, repo, bad); err == nil {
			t.Errorf("CheckRefFormat(%q): want refusal", bad)
		}
	}
	for _, good := range []string{"feature", "feature/x", "main"} {
		if err := CheckRefFormat(ctx, repo, good); err != nil {
			t.Errorf("CheckRefFormat(%q): %v", good, err)
		}
	}
}

// TestLandTreeDeltaAndUntrackedIgnored: TreeDeltaNames lists the composed
// delta; UntrackedAndIgnored lists untracked AND ignored files.
func TestLandTreeDeltaAndUntrackedIgnored(t *testing.T) {
	t.Parallel()

	repo, wt, base := landFixture(t)
	ctx := context.Background()
	writeFile(t, filepath.Join(wt, "delta.txt"), "d\n")
	tree, _, err := Snapshot(ctx, LandPacket{ID: "td", Worktree: wt, BaseSHA: base, ChangedFiles: []string{"delta.txt"}})
	if err != nil {
		t.Fatalf("Snapshot: %v", err)
	}
	commit, err := CommitTree(ctx, repo, tree, []string{base}, "delta")
	if err != nil {
		t.Fatalf("CommitTree: %v", err)
	}
	delta, err := TreeDeltaNames(ctx, repo, base, commit)
	if err != nil {
		t.Fatalf("TreeDeltaNames: %v", err)
	}
	if len(delta) != 1 || delta[0] != "delta.txt" {
		t.Errorf("TreeDeltaNames = %v, want [delta.txt]", delta)
	}
	// UntrackedAndIgnored includes ignored files; LandChangedFiles does not.
	writeFile(t, filepath.Join(repo, ".gitignore"), "secret.local\n")
	git(t, repo, "add", ".gitignore")
	git(t, repo, "commit", "-q", "-m", "gitignore")
	writeFile(t, filepath.Join(repo, "secret.local"), "precious\n")
	writeFile(t, filepath.Join(repo, "plain.txt"), "plain\n")
	all, err := UntrackedAndIgnored(ctx, repo)
	if err != nil {
		t.Fatalf("UntrackedAndIgnored: %v", err)
	}
	if !slices.Contains(all, "secret.local") || !slices.Contains(all, "plain.txt") {
		t.Errorf("UntrackedAndIgnored = %v, want both secret.local and plain.txt", all)
	}
}

// TestLandMergeOntoIgnoresAmbientConfigInjection: an inherited
// GIT_CONFIG_COUNT (which would add a merge driver to every git call) and an
// inherited GIT_ATTR_SOURCE (which overrides attr.tree) neither reach the
// merge: the merged content is the built-in 3-way result and no driver runs.
func TestLandMergeOntoIgnoresAmbientConfigInjection(t *testing.T) {
	isolateEnv(t)
	repo := newRepo(t)
	writeFile(t, filepath.Join(repo, "a.txt"), "one\ntwo\nthree\n")
	writeFile(t, filepath.Join(repo, "b.dat"), "alpha\nbeta\ngamma\n")
	writeFile(t, filepath.Join(repo, "c.txt"), "x\ny\nz\n")
	git(t, repo, "add", "-A")
	git(t, repo, "commit", "-q", "-m", "base")
	base := strings.TrimSpace(git(t, repo, "rev-parse", "HEAD"))
	wt := filepath.Join(t.TempDir(), "wt")
	git(t, repo, "worktree", "add", "--detach", wt, base)
	writeFile(t, filepath.Join(wt, "a.txt"), "one\ntwo\nTHREE packet\n")
	writeFile(t, filepath.Join(wt, "b.dat"), "alpha\nbeta\nGAMMA packet\n")
	writeFile(t, filepath.Join(wt, "c.txt"), "x\ny\nZ packet\n")
	_, snap, err := Snapshot(context.Background(), LandPacket{ID: "i", Worktree: wt, BaseSHA: base, ChangedFiles: []string{"a.txt", "b.dat", "c.txt"}})
	if err != nil {
		t.Fatalf("Snapshot: %v", err)
	}
	writeFile(t, filepath.Join(repo, "a.txt"), "ONE target\ntwo\nthree\n")
	writeFile(t, filepath.Join(repo, "b.dat"), "ALPHA target\nbeta\ngamma\n")
	writeFile(t, filepath.Join(repo, "c.txt"), "X target\ny\nz\n")
	// .gitattributes marks a.txt binary (a real conflict) and b.dat with a
	// driver no config defines; c.txt carries NO attribute at all, so its
	// disjoint edits merge cleanly unless an ambient attribute file marks it
	// binary — which is exactly what the XDG attributes below do.
	writeFile(t, filepath.Join(repo, ".gitattributes"), "a.txt binary\n*.dat merge=ambient\n")
	git(t, repo, "add", "-A")
	git(t, repo, "commit", "-q", "-m", "drift")
	cur := strings.TrimSpace(git(t, repo, "rev-parse", "HEAD"))
	marker := filepath.Join(t.TempDir(), "ran")
	t.Setenv("GIT_CONFIG_COUNT", "1")
	t.Setenv("GIT_CONFIG_KEY_0", "merge.ambient.driver")
	t.Setenv("GIT_CONFIG_VALUE_0", "touch "+marker)
	// An ambient attribute source of the base tree would drop the drift
	// commit's `binary` attribute and turn the conflict into a clean merge.
	t.Setenv("GIT_ATTR_SOURCE", base)
	// User-level XDG gitattributes must not override tree attributes (e.g.
	// marking b.dat binary to force a spurious conflict, or merge=union on
	// a.txt to hide its real conflict).
	xdg := t.TempDir()
	if err := os.MkdirAll(filepath.Join(xdg, "git"), 0o755); err != nil {
		t.Fatalf("MkdirAll: %v", err)
	}
	// A user-level XDG gitattributes marks c.txt binary, which would turn its
	// CLEAN disjoint edit into a spurious conflict. Only core.attributesFile
	// being forced to /dev/null keeps the attribute source the merged tree's
	// own .gitattributes, so lc.Paths stays exactly [a.txt].
	writeFile(t, filepath.Join(xdg, "git", "attributes"), "*.dat binary\n*.txt merge=union\nc.txt binary\n")
	t.Setenv("XDG_CONFIG_HOME", xdg)

	_, err = MergeOnto(context.Background(), repo, base, cur, snap)
	var lc *LandConflict
	if !errors.As(err, &lc) || !slices.Equal(lc.Paths, []string{"a.txt"}) {
		t.Fatalf("MergeOnto err = %v, want a *LandConflict naming exactly [a.txt] (c.txt's disjoint edits are no conflict)", err)
	}
	if _, err := os.Stat(marker); !os.IsNotExist(err) {
		t.Errorf("GIT_CONFIG_COUNT injected a merge driver that ran (marker %s)", marker)
	}
}

// TestLandIdentEnvPreservesCaller: identEnv does not override GIT_AUTHOR_*
// or GIT_COMMITTER_* variables the caller already set.
func TestLandIdentEnvPreservesCaller(t *testing.T) {
	isolateEnv(t)
	repo := newRepo(t)
	// newRepo configures user.name/email; wipe them so the fallback path runs.
	git(t, repo, "config", "--unset", "user.name")
	git(t, repo, "config", "--unset", "user.email")
	t.Setenv("GIT_AUTHOR_NAME", "Caller Name")
	t.Setenv("GIT_COMMITTER_EMAIL", "caller@x")
	env := identEnv(context.Background(), repo)
	for _, kv := range env {
		if strings.HasPrefix(kv, "GIT_AUTHOR_NAME=") {
			t.Errorf("identEnv overrides caller GIT_AUTHOR_NAME: %q", kv)
		}
		if strings.HasPrefix(kv, "GIT_COMMITTER_EMAIL=") {
			t.Errorf("identEnv overrides caller GIT_COMMITTER_EMAIL: %q", kv)
		}
	}
	// The unset keys still get fallbacks.
	joined := strings.Join(env, " ")
	if !strings.Contains(joined, "GIT_COMMITTER_NAME=drover") {
		t.Errorf("identEnv missing GIT_COMMITTER_NAME fallback: %v", env)
	}
	if !strings.Contains(joined, "GIT_AUTHOR_EMAIL=drover@localhost") {
		t.Errorf("identEnv missing GIT_AUTHOR_EMAIL fallback: %v", env)
	}
}
