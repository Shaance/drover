package checkout

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
)

// LandPacket is one verified direct-call packet to land: the managed
// worktree holding its uncommitted changes, the base commit the worktree was
// cut from, and the verified changed-file list.
type LandPacket struct {
	ID           string
	Worktree     string
	BaseSHA      string
	ChangedFiles []string
}

// LandConflict means composing a packet's snapshot onto the target hit merge
// conflicts; Paths names the conflicting files.
type LandConflict struct{ Paths []string }

func (e *LandConflict) Error() string {
	return "merge conflict in " + strings.Join(e.Paths, ", ")
}

// identEnv supplies a fallback author/committer identity through the
// environment for the keys the repo does not configure, so CommitTree works
// on a repo without user.name or user.email. A configured key wins.
func identEnv(ctx context.Context, repo string) []string {
	var env []string
	if _, err := gitOut(ctx, repo, nil, "config", "user.name"); err != nil {
		env = append(env, "GIT_AUTHOR_NAME=drover", "GIT_COMMITTER_NAME=drover")
	}
	if _, err := gitOut(ctx, repo, nil, "config", "user.email"); err != nil {
		env = append(env, "GIT_AUTHOR_EMAIL=drover@localhost", "GIT_COMMITTER_EMAIL=drover@localhost")
	}
	return env
}

// Snapshot stages exactly p.ChangedFiles from p.Worktree into a scratch
// index initialized at p.BaseSHA and returns the written tree plus a
// snapshot commit whose single parent is p.BaseSHA. The worktree's real
// index is never opened for writing, and no hook or configured filter runs;
// untracked files, deletions, symlinks, binary blobs and executable modes
// are staged with full fidelity.
func Snapshot(ctx context.Context, p LandPacket) (tree, snap string, err error) {
	fa, _, err := filterArgs(ctx, p.Worktree)
	if err != nil {
		return "", "", err
	}
	dir, err := os.MkdirTemp("", "land-index-")
	if err != nil {
		return "", "", err
	}
	defer os.RemoveAll(dir)
	env := []string{"GIT_INDEX_FILE=" + filepath.Join(dir, "index")}
	if _, err := gitOut(ctx, p.Worktree, env, slices.Concat(fa, []string{"read-tree", p.BaseSHA})...); err != nil {
		return "", "", fmt.Errorf("land %s: read-tree: %w", p.ID, err)
	}
	cmd := gitCmd(ctx, p.Worktree, env, slices.Concat(fa, []string{"add", "--pathspec-from-file=-", "--pathspec-file-nul", "--all"})...)
	cmd.Stdin = strings.NewReader(strings.Join(p.ChangedFiles, "\x00") + "\x00")
	var errBuf bytes.Buffer
	cmd.Stderr = &errBuf
	if err := cmd.Run(); err != nil {
		return "", "", fmt.Errorf("land %s: git add: %w: %s", p.ID, err, strings.TrimSpace(errBuf.String()))
	}
	out, err := gitOut(ctx, p.Worktree, env, slices.Concat(fa, []string{"write-tree"})...)
	if err != nil {
		return "", "", fmt.Errorf("land %s: write-tree: %w", p.ID, err)
	}
	tree = strings.TrimSpace(out)
	snap, err = CommitTree(ctx, p.Worktree, tree, []string{p.BaseSHA}, "drover: snapshot "+p.ID)
	if err != nil {
		return "", "", err
	}
	return tree, snap, nil
}

// CommitTree writes a commit of tree with the given parents in repo's object
// database and returns its OID. It runs no hooks and signs nothing.
func CommitTree(ctx context.Context, repo, tree string, parents []string, msg string) (string, error) {
	args := []string{"commit-tree", tree}
	for _, p := range parents {
		args = append(args, "-p", p)
	}
	args = append(args, "-m", msg)
	out, err := gitOut(ctx, repo, identEnv(ctx, repo), args...)
	if err != nil {
		return "", fmt.Errorf("checkout %s: %w", repo, err)
	}
	return strings.TrimSpace(out), nil
}

// MergeOnto composes snap onto cur inside repo's object database with merge
// base base and returns the merged tree OID. On conflict it returns a
// *LandConflict naming the conflicting paths; no ref or checkout is touched
// either way, so a refusal leaves the target exactly as it was.
func MergeOnto(ctx context.Context, repo, base, cur, snap string) (string, error) {
	cmd := gitCmd(ctx, repo, nil, "merge-tree", "--write-tree", "--name-only", "--merge-base="+base, cur, snap)
	var out, errBuf bytes.Buffer
	cmd.Stdout = &out
	cmd.Stderr = &errBuf
	err := cmd.Run()
	lines := strings.Split(out.String(), "\n")
	if err == nil {
		return strings.TrimSpace(lines[0]), nil
	}
	var exitErr *exec.ExitError
	if !errors.As(err, &exitErr) || exitErr.ExitCode() != 1 {
		return "", fmt.Errorf("checkout %s: git merge-tree: %w: %s", repo, err, strings.TrimSpace(errBuf.String()))
	}
	// Conflict exit: line 0 is the tree, the lines up to the first blank
	// line name the conflicting paths (--name-only).
	var paths []string
	for _, l := range lines[1:] {
		if l == "" {
			break
		}
		paths = append(paths, l)
	}
	if len(paths) == 0 {
		return "", fmt.Errorf("checkout %s: git merge-tree: %w: %s", repo, err, strings.TrimSpace(errBuf.String()))
	}
	return "", &LandConflict{Paths: paths}
}

// LandChangedFiles lists a worktree's changes against baseSHA deterministically:
// tracked differences plus untracked files, deduplicated and sorted. Unlike
// ChangedFiles it initializes the scratch index from baseSHA with read-tree,
// so entries carry no stat cache and every comparison hashes the worktree
// files. A copied index can trust a same-second, same-size edit's stat and
// miss it; a landing refusal must never depend on that race. Read-only: the
// repo's index is never opened for writing.
func LandChangedFiles(ctx context.Context, dir, baseSHA string) ([]string, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if dir == "" {
		return nil, nil
	}
	fa, _, err := filterArgs(ctx, dir)
	if err != nil {
		return nil, err
	}
	tmp, err := os.MkdirTemp("", "land-list-")
	if err != nil {
		return nil, err
	}
	defer os.RemoveAll(tmp)
	env := []string{"GIT_INDEX_FILE=" + filepath.Join(tmp, "index")}
	if _, err := gitOut(ctx, dir, env, slices.Concat(fa, []string{"read-tree", baseSHA})...); err != nil {
		return nil, err
	}
	seen := map[string]bool{}
	var out []string
	add := func(listing string) {
		for _, p := range strings.Split(listing, "\x00") {
			if p != "" && !seen[p] {
				seen[p] = true
				out = append(out, p)
			}
		}
	}
	diff, err := gitOut(ctx, dir, env, slices.Concat(fa, []string{"diff", "--name-only", "-z", "--no-ext-diff", "--no-textconv", "--no-renames", baseSHA, "--"})...)
	if err != nil {
		return nil, err
	}
	add(diff)
	others, err := gitOut(ctx, dir, env, slices.Concat(fa, []string{"ls-files", "--others", "--exclude-standard", "-z"})...)
	if err != nil {
		return nil, err
	}
	add(others)
	slices.Sort(out)
	return out, nil
}

// HeadRev returns the verified HEAD commit OID of repo.
func HeadRev(ctx context.Context, repo string) (string, error) {
	out, err := gitOut(ctx, repo, nil, "rev-parse", "--verify", "HEAD")
	if err != nil {
		return "", notWorkTree(repo, err)
	}
	return strings.TrimSpace(out), nil
}

// CurrentBranch returns the short name of the branch repo has checked out,
// or "" when HEAD is detached.
func CurrentBranch(ctx context.Context, repo string) (string, error) {
	out, err := gitOut(ctx, repo, nil, "rev-parse", "--abbrev-ref", "HEAD")
	if err != nil {
		return "", fmt.Errorf("checkout %s: %w", repo, err)
	}
	if b := strings.TrimSpace(out); b != "HEAD" {
		return b, nil
	}
	return "", nil
}

// RefOID returns the OID refs/heads/branch points at; ok is false when the
// branch does not exist.
func RefOID(ctx context.Context, repo, branch string) (oid string, ok bool, err error) {
	out, err := gitOut(ctx, repo, nil, "rev-parse", "--verify", "--quiet", "refs/heads/"+branch)
	if err != nil {
		var exitErr *exec.ExitError
		if errors.As(err, &exitErr) && exitErr.ExitCode() == 1 {
			return "", false, nil
		}
		return "", false, fmt.Errorf("checkout %s: %w", repo, err)
	}
	return strings.TrimSpace(out), true, nil
}

// BranchCheckedElsewhere reports whether refs/heads/branch is checked out in
// a worktree other than repo itself.
func BranchCheckedElsewhere(ctx context.Context, repo, branch string) (bool, error) {
	out, err := gitOut(ctx, repo, nil, "worktree", "list", "--porcelain")
	if err != nil {
		return false, fmt.Errorf("checkout %s: %w", repo, err)
	}
	want, dir := "branch refs/heads/"+branch, ""
	for _, l := range strings.Split(out, "\n") {
		if d, ok := strings.CutPrefix(l, "worktree "); ok {
			dir = d
			continue
		}
		if l == want && dir != "" && !sameDir(dir, repo) {
			return true, nil
		}
	}
	return false, nil
}

// sameDir reports whether a and b name the same directory, resolving
// symlinks so a /var vs /private/var spelling cannot fool the comparison.
func sameDir(a, b string) bool {
	ra, errA := filepath.EvalSymlinks(a)
	rb, errB := filepath.EvalSymlinks(b)
	if errA == nil && errB == nil {
		return ra == rb
	}
	return filepath.Clean(a) == filepath.Clean(b)
}

// IsAncestor reports whether base is an ancestor of head.
func IsAncestor(ctx context.Context, repo, base, head string) (bool, error) {
	err := gitCmd(ctx, repo, nil, "merge-base", "--is-ancestor", base, head).Run()
	if err == nil {
		return true, nil
	}
	var exitErr *exec.ExitError
	if errors.As(err, &exitErr) && exitErr.ExitCode() == 1 {
		return false, nil
	}
	return false, fmt.Errorf("checkout %s: git merge-base: %w", repo, err)
}

// MaterializeUncommitted stages finalTree onto the checkout at targetHead
// and writes the changed files, via a two-tree read-tree -m -u. It refuses
// when an untracked file would be clobbered, leaving the checkout untouched.
func MaterializeUncommitted(ctx context.Context, repo, targetHead, finalTree string) error {
	if _, err := gitOut(ctx, repo, nil, "read-tree", "-m", "-u", targetHead, finalTree); err != nil {
		return fmt.Errorf("checkout %s: %w", repo, err)
	}
	return nil
}

// UpdateRefCAS atomically moves ref to newOID, refusing when ref no longer
// points at oldOID; the zero OID means ref must not yet exist.
func UpdateRefCAS(ctx context.Context, repo, ref, newOID, oldOID string) error {
	if _, err := gitOut(ctx, repo, nil, "update-ref", ref, newOID, oldOID); err != nil {
		return fmt.Errorf("checkout %s: %w", repo, err)
	}
	return nil
}

// MergeFFOnly fast-forwards the checked-out branch to commit.
func MergeFFOnly(ctx context.Context, repo, commit string) error {
	if _, err := gitOut(ctx, repo, nil, "merge", "--ff-only", commit); err != nil {
		return fmt.Errorf("checkout %s: %w", repo, err)
	}
	return nil
}

// AddDetached creates a detached worktree of repo at dir pinned to commit.
func AddDetached(ctx context.Context, repo, dir, commit string) error {
	if _, err := gitOut(ctx, repo, nil, "worktree", "add", "--detach", dir, commit); err != nil {
		return fmt.Errorf("checkout %s: %w", repo, err)
	}
	return nil
}

// RemoveWorktree force-removes the worktree at dir.
func RemoveWorktree(ctx context.Context, repo, dir string) error {
	if _, err := gitOut(ctx, repo, nil, "worktree", "remove", "--force", dir); err != nil {
		return fmt.Errorf("checkout %s: %w", repo, err)
	}
	return nil
}
