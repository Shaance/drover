package checkout

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// landFixture builds a repo with a linked worktree at the base commit and
// returns repo, worktree and base.
func landFixture(t *testing.T) (repo, wt, base string) {
	t.Helper()
	isolateEnv(t)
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
