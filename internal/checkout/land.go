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

// landGitFlags is the option set every landing git call carries: fsmonitor
// off, hooks off, and --literal-pathspecs.
func landGitFlags() []string {
	return []string{"-c", "core.fsmonitor=false", "-c", "core.hooksPath=/dev/null",
		"-c", "hook.post-index-change.enabled=false", "-c", "hook.post-checkout.enabled=false",
		"-c", "hook.post-merge.enabled=false", "-c", "hook.reference-transaction.enabled=false",
		"-c", "hook.pre-commit.enabled=false", "-c", "hook.commit-msg.enabled=false", "--literal-pathspecs"}
}

// landGitCmd builds a git invocation for landing operations: gitCmd's
// isolation plus disabled hooks and --literal-pathspecs.
func landGitCmd(ctx context.Context, repo string, env []string, args ...string) *exec.Cmd {
	argv := append(append([]string{"-C", repo}, landGitFlags()...), args...)
	cmd := exec.CommandContext(ctx, "git", argv...)
	cmd.Env = append(stripGitEnv(os.Environ()), "GIT_OPTIONAL_LOCKS=0")
	cmd.Env = append(cmd.Env, env...)
	return cmd
}

// landGitOut runs a land git command and returns its stdout.
func landGitOut(ctx context.Context, repo string, env []string, args ...string) (string, error) {
	cmd := landGitCmd(ctx, repo, env, args...)
	var out, errBuf bytes.Buffer
	cmd.Stdout = &out
	cmd.Stderr = &errBuf
	if err := cmd.Run(); err != nil {
		return "", fmt.Errorf("git %s: %w: %s", strings.Join(args, " "), err, strings.TrimSpace(errBuf.String()))
	}
	return out.String(), nil
}

// identEnv supplies a fallback author/committer identity through the
// environment for the keys the repo does not configure and the caller has not
// already set, so CommitTree works on a repo without user.name or
// user.email. A configured key or a caller-set GIT_AUTHOR_*/GIT_COMMITTER_*
// variable wins.
func identEnv(ctx context.Context, repo string) []string {
	_, nameErr := landGitOut(ctx, repo, nil, "config", "user.name")
	_, emailErr := landGitOut(ctx, repo, nil, "config", "user.email")
	var env []string
	if nameErr != nil {
		if os.Getenv("GIT_AUTHOR_NAME") == "" {
			env = append(env, "GIT_AUTHOR_NAME=drover")
		}
		if os.Getenv("GIT_COMMITTER_NAME") == "" {
			env = append(env, "GIT_COMMITTER_NAME=drover")
		}
	}
	if emailErr != nil {
		if os.Getenv("GIT_AUTHOR_EMAIL") == "" {
			env = append(env, "GIT_AUTHOR_EMAIL=drover@localhost")
		}
		if os.Getenv("GIT_COMMITTER_EMAIL") == "" {
			env = append(env, "GIT_COMMITTER_EMAIL=drover@localhost")
		}
	}
	return env
}

// Snapshot stages exactly p.ChangedFiles from p.Worktree into a scratch
// index initialized at p.BaseSHA and returns the written tree plus a
// snapshot commit whose single parent is p.BaseSHA. The worktree's real
// index is never opened for writing, and no hook or configured filter runs;
// untracked files, deletions, symlinks, binary blobs and executable modes
// are staged with full fidelity. An empty ChangedFiles skips the git add.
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
	if _, err := landGitOut(ctx, p.Worktree, env, slices.Concat(fa, []string{"read-tree", p.BaseSHA})...); err != nil {
		return "", "", fmt.Errorf("land %s: read-tree: %w", p.ID, err)
	}
	if len(p.ChangedFiles) > 0 {
		cmd := landGitCmd(ctx, p.Worktree, env, slices.Concat(fa, []string{"add", "--pathspec-from-file=-", "--pathspec-file-nul", "--all"})...)
		cmd.Stdin = strings.NewReader(strings.Join(p.ChangedFiles, "\x00") + "\x00")
		var errBuf bytes.Buffer
		cmd.Stderr = &errBuf
		if err := cmd.Run(); err != nil {
			return "", "", fmt.Errorf("land %s: git add: %w: %s", p.ID, err, strings.TrimSpace(errBuf.String()))
		}
	}
	out, err := landGitOut(ctx, p.Worktree, env, slices.Concat(fa, []string{"write-tree"})...)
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
	out, err := landGitOut(ctx, repo, identEnv(ctx, repo), args...)
	if err != nil {
		return "", fmt.Errorf("checkout %s: %w", repo, err)
	}
	return strings.TrimSpace(out), nil
}

// MergeOnto composes snap onto cur inside repo's object database with merge
// base base and returns the merged tree OID. On conflict it returns a
// *LandConflict naming the conflicting paths; no ref or checkout is touched
// either way, so a refusal leaves the target exactly as it was. The -z output
// is NUL-delimited, so quoted, UTF-8 or newline-bearing paths survive
// verbatim in conflict reporting.
//
// The merge runs in a scratch bare GIT_DIR backed by repo's object directory
// rather than against repo itself: git reads attributes, and the merge driver
// names they select, from that directory and the configuration it sees, so
// repo's own config and .git/info/attributes could otherwise point a
// configured merge.<name>.driver program at the composed content. A scratch
// directory with only git's default config runs the built-in 3-way merge and
// no external program at all.
func MergeOnto(ctx context.Context, repo, base, cur, snap string) (string, error) {
	dir, env, cleanup, err := mergeTreeEnv(ctx, repo)
	if err != nil {
		return "", fmt.Errorf("checkout %s: %w", repo, err)
	}
	defer cleanup()
	// attr.tree makes the merged tree's own .gitattributes the attribute
	// source (a scratch bare directory has no work tree to read them from),
	// so a `binary` attribute still forces a conflict. core.attributesFile
	// and GIT_ATTR_NOSYSTEM disable user and system gitattributes so host
	// files cannot inject built-in drivers such as `binary` or `merge=union`.
	// A driver name the tree selects has no configured program in the scratch
	// config and falls back to the built-in 3-way merge.
	args := append(landGitFlags(), "-c", "core.attributesFile=/dev/null", "-c", "attr.tree="+cur, "merge-tree", "--write-tree", "--name-only", "-z", "--merge-base="+base, cur, snap)
	cmd := exec.CommandContext(ctx, "git", args...)
	cmd.Dir = dir
	cmd.Env = append(append(stripGitEnv(os.Environ()), "GIT_OPTIONAL_LOCKS=0"), env...)
	var out, errBuf bytes.Buffer
	cmd.Stdout = &out
	cmd.Stderr = &errBuf
	err = cmd.Run()
	tokens := strings.Split(out.String(), "\x00")
	if err == nil {
		if len(tokens) == 0 || tokens[0] == "" {
			return "", fmt.Errorf("checkout %s: git merge-tree: empty tree OID in output %q", repo, out.String())
		}
		return tokens[0], nil
	}
	var exitErr *exec.ExitError
	if !errors.As(err, &exitErr) || exitErr.ExitCode() != 1 {
		return "", fmt.Errorf("checkout %s: git merge-tree: %w: %s", repo, err, strings.TrimSpace(errBuf.String()))
	}
	// Conflict exit: token 0 is the tree, the tokens up to the first empty
	// one name the conflicting paths (--name-only -z).
	var paths []string
	for _, t := range tokens[1:] {
		if t == "" {
			break
		}
		paths = append(paths, t)
	}
	if len(paths) == 0 {
		return "", fmt.Errorf("checkout %s: git merge-tree: %w: %s", repo, err, strings.TrimSpace(errBuf.String()))
	}
	return "", &LandConflict{Paths: paths}
}

// mergeTreeEnv creates the scratch bare GIT_DIR MergeOnto runs in and returns
// its path, the environment pointing git at it plus repo's object directory,
// and a cleanup func. The directory carries a HEAD (git rejects a directory
// without one), an empty refs/ and the minimal config naming repo's object
// format, so neither repo's config nor its .git/info/attributes is visible;
// the environment drops any inherited config injection and disables global
// and system config. Objects are read from — and the merged tree written to —
// repo's own object directory, which resolves through a linked worktree to
// the shared one and carries repo's alternates.
func mergeTreeEnv(ctx context.Context, repo string) (string, []string, func(), error) {
	objDir, err := landGitOut(ctx, repo, nil, "rev-parse", "--path-format=absolute", "--git-path", "objects")
	if err != nil {
		return "", nil, nil, err
	}
	format, err := landGitOut(ctx, repo, nil, "rev-parse", "--show-object-format")
	if err != nil {
		return "", nil, nil, err
	}
	dir, err := os.MkdirTemp("", "drover-merge-*")
	if err != nil {
		return "", nil, nil, err
	}
	cleanup := func() { os.RemoveAll(dir) }
	fail := func(err error) (string, []string, func(), error) {
		cleanup()
		return "", nil, nil, err
	}
	if err := os.MkdirAll(filepath.Join(dir, "refs"), 0o700); err != nil {
		return fail(err)
	}
	cfg := "[core]\n\trepositoryformatversion = 0\n\tbare = true\n"
	if f := strings.TrimSpace(format); f != "" && f != "sha1" {
		cfg = "[core]\n\trepositoryformatversion = 1\n\tbare = true\n[extensions]\n\tobjectformat = " + f + "\n"
	}
	if err := os.WriteFile(filepath.Join(dir, "HEAD"), []byte("ref: refs/heads/main\n"), 0o600); err != nil {
		return fail(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "config"), []byte(cfg), 0o600); err != nil {
		return fail(err)
	}
	env := []string{
		"GIT_DIR=" + dir,
		"GIT_OBJECT_DIRECTORY=" + strings.TrimSuffix(strings.TrimSuffix(objDir, "\n"), "\r"),
		"GIT_CONFIG_NOSYSTEM=1",
		"GIT_CONFIG_GLOBAL=/dev/null",
		"GIT_ATTR_NOSYSTEM=1",
	}
	return dir, env, cleanup, nil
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
	if _, err := landGitOut(ctx, dir, env, slices.Concat(fa, []string{"read-tree", baseSHA})...); err != nil {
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
	diff, err := landGitOut(ctx, dir, env, slices.Concat(fa, []string{"diff", "--name-only", "-z", "--no-ext-diff", "--no-textconv", "--no-renames", baseSHA, "--"})...)
	if err != nil {
		return nil, err
	}
	add(diff)
	others, err := landGitOut(ctx, dir, env, slices.Concat(fa, []string{"ls-files", "--others", "--exclude-standard", "-z"})...)
	if err != nil {
		return nil, err
	}
	add(others)
	slices.Sort(out)
	return out, nil
}

// HeadRev returns the verified HEAD commit OID of repo.
func HeadRev(ctx context.Context, repo string) (string, error) {
	out, err := landGitOut(ctx, repo, nil, "rev-parse", "--verify", "HEAD")
	if err != nil {
		return "", notWorkTree(repo, err)
	}
	return strings.TrimSpace(out), nil
}

// CurrentBranch returns the short name of the branch repo has checked out,
// or "" when HEAD is detached. It resolves HEAD through symbolic-ref so the
// exact refs/heads/... identity is used, not rev-parse's abbreviation, which
// can collide with other ref names.
func CurrentBranch(ctx context.Context, repo string) (string, error) {
	out, err := landGitOut(ctx, repo, nil, "symbolic-ref", "-q", "HEAD")
	if err != nil {
		var exitErr *exec.ExitError
		if errors.As(err, &exitErr) && exitErr.ExitCode() == 1 {
			return "", nil // detached HEAD
		}
		return "", fmt.Errorf("checkout %s: %w", repo, err)
	}
	ref := strings.TrimSpace(out)
	if b, ok := strings.CutPrefix(ref, "refs/heads/"); ok {
		return b, nil
	}
	return "", fmt.Errorf("checkout %s: HEAD points at non-branch ref %q", repo, ref)
}

// RefOID returns the OID refs/heads/branch points at; ok is false when the
// branch does not exist.
func RefOID(ctx context.Context, repo, branch string) (oid string, ok bool, err error) {
	out, err := landGitOut(ctx, repo, nil, "rev-parse", "--verify", "--quiet", "refs/heads/"+branch)
	if err != nil {
		var exitErr *exec.ExitError
		if errors.As(err, &exitErr) && exitErr.ExitCode() == 1 {
			return "", false, nil
		}
		return "", false, fmt.Errorf("checkout %s: %w", repo, err)
	}
	return strings.TrimSpace(out), true, nil
}

// RefIsSymbolicAlias reports whether refs/heads/branch is itself a symbolic
// ref (an alias pointing at another ref). update-ref dereferences symbolic
// refs by default, so landing onto an alias would advance its target behind
// the occupancy check's back; callers must refuse such branches.
func RefIsSymbolicAlias(ctx context.Context, repo, branch string) (bool, error) {
	err := landGitCmd(ctx, repo, nil, "symbolic-ref", "-q", "refs/heads/"+branch).Run()
	if err == nil {
		return true, nil
	}
	var exitErr *exec.ExitError
	if errors.As(err, &exitErr) && exitErr.ExitCode() == 1 {
		return false, nil
	}
	return false, fmt.Errorf("checkout %s: %w", repo, err)
}

// exactBranchExists reports whether refs/heads/<branch> exists with that exact
// spelling in for-each-ref. Used alongside RefOID to reject case-only variant
// spellings that resolve to an existing ref on case-insensitive filesystems
// regardless of core.ignorecase.
func exactBranchExists(ctx context.Context, repo, branch string) (bool, error) {
	out, err := landGitOut(ctx, repo, nil, "for-each-ref", "--format=%(refname:short)", "refs/heads")
	if err != nil {
		return false, fmt.Errorf("checkout %s: %w", repo, err)
	}
	for _, name := range strings.Split(out, "\n") {
		if strings.TrimSpace(name) == branch && branch != "" {
			return true, nil
		}
	}
	return false, nil
}

// CheckRefFormat validates branch via git check-ref-format --branch. The
// normalized output must equal the input exactly, rejecting @{-1} and
// repo-relative expansions.
func CheckRefFormat(ctx context.Context, repo, branch string) error {
	out, err := landGitOut(ctx, repo, nil, "check-ref-format", "--branch", branch)
	if err != nil {
		return fmt.Errorf("checkout %s: invalid branch name %q: %w", repo, branch, err)
	}
	if strings.TrimSpace(out) != branch {
		return fmt.Errorf("checkout %s: branch name %q expands to %q; refusing", repo, branch, strings.TrimSpace(out))
	}
	return nil
}

// BranchCheckedElsewhere reports whether refs/heads/branch is checked out in
// a worktree other than repo itself.
func BranchCheckedElsewhere(ctx context.Context, repo, branch string) (bool, error) {
	out, err := landGitOut(ctx, repo, nil, "worktree", "list", "--porcelain")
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
	err := landGitCmd(ctx, repo, nil, "merge-base", "--is-ancestor", base, head).Run()
	if err == nil {
		return true, nil
	}
	var exitErr *exec.ExitError
	if errors.As(err, &exitErr) && exitErr.ExitCode() == 1 {
		return false, nil
	}
	return false, fmt.Errorf("checkout %s: git merge-base: %w", repo, err)
}

// TreeDeltaNames lists the paths that differ between the from and to
// commits, NUL-delimited and sorted. This is the actual composed tree delta
// a landing would write, used for untracked/ignored collision checks.
func TreeDeltaNames(ctx context.Context, repo, from, to string) ([]string, error) {
	out, err := landGitOut(ctx, repo, nil, "diff", "--name-only", "-z", "--no-renames", from, to, "--")
	if err != nil {
		return nil, fmt.Errorf("checkout %s: %w", repo, err)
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

// UntrackedAndIgnored lists every untracked path in the worktree, ignored
// files included (no --exclude-standard), NUL-delimited and sorted. A landing
// must not overwrite any of them, ignored or not.
func UntrackedAndIgnored(ctx context.Context, repo string) ([]string, error) {
	out, err := landGitOut(ctx, repo, nil, "ls-files", "--others", "-z")
	if err != nil {
		return nil, fmt.Errorf("checkout %s: %w", repo, err)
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

// MaterializeUncommitted stages finalTree onto the checkout at targetHead
// and writes the changed files, via a two-tree read-tree -m -u. It refuses
// when an untracked file would be clobbered, leaving the checkout untouched.
func MaterializeUncommitted(ctx context.Context, repo, targetHead, finalTree string) error {
	if _, err := landGitOut(ctx, repo, nil, "read-tree", "-m", "-u", targetHead, finalTree); err != nil {
		return fmt.Errorf("checkout %s: %w", repo, err)
	}
	return nil
}

// IndexTree returns the tree OID of the repo's current index, used to detect
// whether a crashed uncommitted landing was materialized before the crash.
//
// The repo's own index is never handed to `git write-tree`: that writes the
// cache-tree extension back into the index file and takes the index lock, so
// even a --dry-run would mutate <repo>/.git/index. The index is copied to a
// scratch file first and write-tree runs with GIT_INDEX_FILE pointing at the
// copy; a repo without an index yields git's empty tree.
func IndexTree(ctx context.Context, repo string) (string, error) {
	gitDir, err := gitDir(ctx, repo)
	if err != nil {
		return "", err
	}
	env, cleanup, err := scratchIndex(gitDir)
	if err != nil {
		return "", fmt.Errorf("checkout %s: %w", repo, err)
	}
	defer cleanup()
	out, err := landGitOut(ctx, repo, env, "write-tree")
	if err != nil {
		return "", fmt.Errorf("checkout %s: %w", repo, err)
	}
	return strings.TrimSpace(out), nil
}

// gitDir resolves repo's absolute git directory, tolerating a trailing CRLF
// terminator.
func gitDir(ctx context.Context, repo string) (string, error) {
	out, err := landGitOut(ctx, repo, nil, "rev-parse", "--absolute-git-dir")
	if err != nil {
		return "", fmt.Errorf("checkout %s: %w", repo, err)
	}
	return strings.TrimSuffix(strings.TrimSuffix(out, "\n"), "\r"), nil
}

// UpdateRefCAS atomically moves ref to newOID, refusing when ref no longer
// points at oldOID; the zero OID means ref must not yet exist. --no-deref
// refuses to follow a symbolic ref.
func UpdateRefCAS(ctx context.Context, repo, ref, newOID, oldOID string) error {
	if _, err := landGitOut(ctx, repo, nil, "update-ref", "--no-deref", ref, newOID, oldOID); err != nil {
		return fmt.Errorf("checkout %s: %w", repo, err)
	}
	return nil
}

// MergeFFOnly fast-forwards the checked-out branch to commit. It passes
// --no-overwrite-ignore so an ignored local file at a path the landing adds
// is preserved and the merge refuses, and --no-squash so a repository
// branch.<name>.mergeOptions=--squash default cannot silently leave HEAD
// unmoved. After the merge it verifies HEAD actually points at commit, so a
// configuration that declines the fast-forward cannot be recorded as a
// successful landing.
func MergeFFOnly(ctx context.Context, repo, commit string) error {
	if _, err := landGitOut(ctx, repo, nil, "merge", "--ff-only", "--no-overwrite-ignore", "--no-squash", commit); err != nil {
		return fmt.Errorf("checkout %s: %w", repo, err)
	}
	head, err := HeadRev(ctx, repo)
	if err != nil {
		return err
	}
	if head != commit {
		return fmt.Errorf("checkout %s: merge --ff-only exited 0 but HEAD is %s, want %s; refusing to record a landing that did not publish", repo, head, commit)
	}
	return nil
}

// AddDetached creates a detached worktree of repo at dir pinned to commit.
func AddDetached(ctx context.Context, repo, dir, commit string) error {
	if _, err := landGitOut(ctx, repo, nil, "worktree", "add", "--detach", dir, commit); err != nil {
		return fmt.Errorf("checkout %s: %w", repo, err)
	}
	return nil
}

// RemoveWorktree force-removes the worktree at dir.
func RemoveWorktree(ctx context.Context, repo, dir string) error {
	if _, err := landGitOut(ctx, repo, nil, "worktree", "remove", "--force", dir); err != nil {
		return fmt.Errorf("checkout %s: %w", repo, err)
	}
	return nil
}

// CheckCollisions refuses when any untracked OR ignored file in the worktree
// collides with the composed tree delta between targetHead and finalTree —
// by exact path or by a file/directory ancestor transition.
func CheckCollisions(ctx context.Context, repo, targetHead, finalTree string) error {
	delta, err := TreeDeltaNames(ctx, repo, targetHead, finalTree)
	if err != nil {
		return err
	}
	if len(delta) == 0 {
		return nil
	}
	others, err := UntrackedAndIgnored(ctx, repo)
	if err != nil {
		return err
	}
	var clashes []string
	for _, u := range others {
		for _, d := range delta {
			if u == d || strings.HasPrefix(d, u+"/") || strings.HasPrefix(u, d+"/") {
				clashes = append(clashes, u)
				break
			}
		}
	}
	if len(clashes) > 0 {
		return fmt.Errorf("target has untracked or ignored files landing would overwrite: %s", strings.Join(clashes, ", "))
	}
	return nil
}

// RevalidateTarget re-checks the target identity immediately before
// materializing, closing the TOCTOU window that combined verification opens.
// Current target: HEAD, branch and cleanliness must be unchanged; uncommitted
// mode also re-runs the collision check against finalTree — CheckCollisions
// for a clean target, CheckDirtyDeltaCollisions for a dirty-base one whose
// HEAD is the snapshot commit rather than the checkout's HEAD. Non-current ref: the
// branch must not have become a symbolic alias, become the checked-out
// branch (exact or case-canonical match), become checked out elsewhere, or
// moved from casOld.
func RevalidateTarget(ctx context.Context, repo, ref, expectedHead, expectedBranch string, current, commitMode, dirtyDelta bool, casOld, finalTree string) error {
	head, err := HeadRev(ctx, repo)
	if err != nil {
		return err
	}
	curBranch, err := CurrentBranch(ctx, repo)
	if err != nil {
		return err
	}
	if current {
		if head != expectedHead {
			return fmt.Errorf("target HEAD moved from %s to %s during verification; refusing", expectedHead, head)
		}
		if curBranch != expectedBranch {
			return fmt.Errorf("checked-out branch changed from %q to %q during verification; refusing", expectedBranch, curBranch)
		}
		if curBranch != "" {
			if alias, err := RefIsSymbolicAlias(ctx, repo, curBranch); err != nil {
				return err
			} else if alias {
				return fmt.Errorf("checked-out branch %s became a symbolic-ref alias during verification; refusing", curBranch)
			}
		}
		if dirtyDelta {
			// A dirty-base target is dirty by construction and its HEAD is the
			// run's pin, not the snapshot commit the delta is composed from, so
			// neither the clean-tracked check nor the untracked collision rule
			// applies: the caller re-verifies its pin and runs
			// CheckDirtyDeltaCollisions against the snapshot base itself.
			return nil
		}
		if err := RequireCleanTracked(ctx, repo); err != nil {
			return fmt.Errorf("target checkout is no longer clean: %w", err)
		}
		if !commitMode {
			if err := CheckCollisions(ctx, repo, expectedHead, finalTree); err != nil {
				return fmt.Errorf("target gained a colliding file during verification: %w", err)
			}
		}
		return nil
	}
	branch := strings.TrimPrefix(ref, "refs/heads/")
	if alias, err := RefIsSymbolicAlias(ctx, repo, branch); err != nil {
		return err
	} else if alias {
		return fmt.Errorf("branch %s became a symbolic-ref alias during verification; refusing", branch)
	}
	if curBranch != "" && curBranch == branch {
		return fmt.Errorf("branch %s is now the checked-out branch %q; refusing", branch, curBranch)
	}
	if oid, ok, err := RefOID(ctx, repo, branch); err != nil {
		return err
	} else if ok {
		exact, err := exactBranchExists(ctx, repo, branch)
		if err != nil {
			return err
		}
		if !exact {
			return fmt.Errorf("branch %q resolves to an existing ref with different case; pass the exact branch spelling", branch)
		}
		if casOld != strings.Repeat("0", 40) && oid != casOld {
			return fmt.Errorf("branch %s moved from %s during verification; refusing", branch, casOld)
		}
	} else if casOld != strings.Repeat("0", 40) {
		return fmt.Errorf("branch %s moved from %s during verification; refusing", branch, casOld)
	}
	if elsewhere, err := BranchCheckedElsewhere(ctx, repo, branch); err != nil {
		return err
	} else if elsewhere {
		return fmt.Errorf("branch %s became checked out elsewhere during verification; refusing", branch)
	}
	return nil
}

// TargetInfo is the resolved landing destination.
type TargetInfo struct {
	Ref        string
	Head       string
	CurBranch  string
	Current    bool
	CommitMode bool
	CasOld     string
	Drift      string
	// DirtyDelta marks an uncommitted landing onto a dirty-base checkout: the
	// composed tree is applied to the working tree as a delta instead of being
	// staged into the index, so the user's staged work survives.
	DirtyDelta bool
}

// ResolveTarget validates the --into contract and resolves the landing
// destination: symbolic-ref aliases are refused on both --into and the
// current branch, case-variant names are canonicalized, into implies commit
// mode unless squash, and drift from the run base is classified.
func ResolveTarget(ctx context.Context, repo, base, into string, commit, squash, createBranch, allowDrift bool) (*TargetInfo, error) {
	curBranch, err := CurrentBranch(ctx, repo)
	if err != nil {
		return nil, err
	}
	t := &TargetInfo{CurBranch: curBranch, Ref: "HEAD", Current: true, Drift: "none"}
	if curBranch != "" {
		if alias, err := RefIsSymbolicAlias(ctx, repo, curBranch); err != nil {
			return nil, err
		} else if alias {
			return nil, fmt.Errorf("checked-out branch %s is a symbolic-ref alias; refusing", curBranch)
		}
		t.Ref = "refs/heads/" + curBranch
	}
	if into != "" {
		if alias, err := RefIsSymbolicAlias(ctx, repo, into); err != nil {
			return nil, err
		} else if alias {
			return nil, fmt.Errorf("branch %s is a symbolic-ref alias; land onto its target directly", into)
		}
		if _, ok, err := RefOID(ctx, repo, into); err != nil {
			return nil, err
		} else if ok {
			exact, err := exactBranchExists(ctx, repo, into)
			if err != nil {
				return nil, err
			}
			if !exact {
				return nil, fmt.Errorf("branch %q resolves to an existing ref with different case; pass the exact branch spelling", into)
			}
		}
		t.Current = into == curBranch
		t.Ref = "refs/heads/" + into
	}
	t.CommitMode = commit || squash || into != ""
	if into != "" && !t.Current {
		oid, ok, err := RefOID(ctx, repo, into)
		if err != nil {
			return nil, err
		}
		if !ok {
			if !createBranch {
				return nil, fmt.Errorf("branch %s does not exist (pass --create-branch)", into)
			}
			t.Head, t.CasOld = base, strings.Repeat("0", 40)
		} else {
			elsewhere, err := BranchCheckedElsewhere(ctx, repo, into)
			if err != nil {
				return nil, err
			}
			if elsewhere {
				return nil, fmt.Errorf("branch %s is checked out in another worktree", into)
			}
			t.Head, t.CasOld = oid, oid
		}
	} else {
		head, err := HeadRev(ctx, repo)
		if err != nil {
			return nil, err
		}
		t.Head = head
	}
	if t.Current {
		if err := RequireCleanTracked(ctx, repo); err != nil {
			return nil, err
		}
	}
	if t.Head != base {
		anc, err := IsAncestor(ctx, repo, base, t.Head)
		if err != nil {
			return nil, err
		}
		switch {
		case anc:
			t.Drift = "fast-forward"
		case allowDrift:
			t.Drift = "diverged-allowed"
		default:
			return nil, fmt.Errorf("target %s diverged from the run base %s (pass --allow-drift to compose anyway)", t.Head, base)
		}
	}
	return t, nil
}

// PreflightWorktree refuses a packet worktree that moved off the run base or
// whose filename set changed after its herder verify receipt was recorded.
func PreflightWorktree(ctx context.Context, id, worktree, base string, files []string) error {
	if _, err := os.Stat(worktree); err != nil {
		return fmt.Errorf("packet %s: worktree %s: %w", id, worktree, err)
	}
	head, err := HeadRev(ctx, worktree)
	if err != nil {
		return fmt.Errorf("packet %s: %w", id, err)
	}
	if head != base {
		return fmt.Errorf("packet %s: worktree HEAD %s moved from the run base %s (stray commits in the worktree)", id, head, base)
	}
	live, err := LandChangedFiles(ctx, worktree, base)
	if err != nil {
		return fmt.Errorf("packet %s: %w", id, err)
	}
	if !slices.Equal(live, files) {
		return fmt.Errorf("packet %s: worktree edited after herder verify (live %v, verified %v)", id, live, files)
	}
	return nil
}
