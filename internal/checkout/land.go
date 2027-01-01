package checkout

import (
	"bytes"
	"context"
	"fmt"
	"os"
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
// environment for the keys the repo does not configure and the caller has not
// already set, so CommitTree works on a repo without user.name or user.email.
// A configured key or a caller-set GIT_AUTHOR_*/GIT_COMMITTER_* variable wins.
// One config read covers both keys: --get-regexp exits 1 when neither is set,
// and -z keeps a value containing a newline from reading as another key.
func identEnv(ctx context.Context, repo string) []string {
	configured := map[string]bool{}
	if out, err := gitOut(ctx, repo, nil, "config", "-z", "--get-regexp", `^user\.(name|email)$`); err == nil {
		for _, entry := range strings.Split(out, "\x00") {
			if key, _, ok := strings.Cut(entry, "\n"); ok {
				configured[key] = true
			}
		}
	}
	var env []string
	for _, kv := range []struct{ env, key, val string }{
		{"GIT_AUTHOR_NAME", "user.name", "drover"},
		{"GIT_COMMITTER_NAME", "user.name", "drover"},
		{"GIT_AUTHOR_EMAIL", "user.email", "drover@localhost"},
		{"GIT_COMMITTER_EMAIL", "user.email", "drover@localhost"},
	} {
		if !configured[kv.key] && os.Getenv(kv.env) == "" {
			env = append(env, kv.env+"="+kv.val)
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
	ctx = withHookIsolation(ctx, p.Worktree)
	err = withScratchIndex(ctx, p.Worktree, "", p.BaseSHA, func(s scratchIdx) error {
		fa, _, err := filterArgs(ctx, p.Worktree)
		if err != nil {
			return err
		}
		if len(p.ChangedFiles) > 0 {
			cmd := gitCmd(ctx, p.Worktree, s.env(), slices.Concat(fa, []string{"add", "--pathspec-from-file=-", "--pathspec-file-nul", "--all"})...)
			cmd.Stdin = strings.NewReader(strings.Join(p.ChangedFiles, "\x00") + "\x00")
			var errBuf bytes.Buffer
			cmd.Stderr = &errBuf
			if err := cmd.Run(); err != nil {
				return fmt.Errorf("land %s: git add: %w: %s", p.ID, err, strings.TrimSpace(errBuf.String()))
			}
		}
		out, err := gitOut(ctx, p.Worktree, s.env(), slices.Concat(fa, []string{"write-tree"})...)
		if err != nil {
			return fmt.Errorf("land %s: write-tree: %w", p.ID, err)
		}
		tree = strings.TrimSpace(out)
		return nil
	})
	if err != nil {
		return "", "", err
	}
	snap, err = CommitTree(ctx, p.Worktree, tree, []string{p.BaseSHA}, "drover: snapshot "+p.ID)
	if err != nil {
		return "", "", err
	}
	return tree, snap, nil
}

// CommitTree writes a commit of tree with the given parents in repo's object
// database and returns its OID. It runs no hooks and signs nothing.
func CommitTree(ctx context.Context, repo, tree string, parents []string, msg string) (string, error) {
	ctx = withHookIsolation(ctx, repo)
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
	ctx = withHookIsolation(ctx, repo)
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
	cmd := gitCmd(ctx, dir, env, "-c", "core.attributesFile=/dev/null", "-c", "attr.tree="+cur,
		"merge-tree", "--write-tree", "--name-only", "-z", "--merge-base="+base, cur, snap)
	var out, errBuf bytes.Buffer
	cmd.Stdout = &out
	cmd.Stderr = &errBuf
	err = cmd.Run()
	fail := func() error {
		return fmt.Errorf("checkout %s: git merge-tree: %w: %s", repo, err, strings.TrimSpace(errBuf.String()))
	}
	tokens := strings.Split(out.String(), "\x00")
	if err == nil {
		if tokens[0] == "" {
			return "", fmt.Errorf("checkout %s: git merge-tree: empty tree OID in output %q", repo, out.String())
		}
		return tokens[0], nil
	}
	// Conflict exit: token 0 is the tree, then the tokens up to the first
	// empty one name the conflicting paths (--name-only -z). git always names
	// at least one path for a conflict, so an empty block is a git merge-tree
	// failure rather than a conflict.
	paths, _, found := strings.Cut(out.String(), "\x00\x00")
	conflicts := strings.Split(paths, "\x00")
	if len(conflicts) >= 2 && errExitCode(err) == 1 {
		if !found {
			// No empty token ended the name block, so the output is not the
			// "--name-only -z" shape a conflict always has: fail closed
			// rather than report a conflict naming a truncated path.
			return "", fail()
		}
		return "", &LandConflict{Paths: conflicts[1:]}
	}
	return "", fail()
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
	objDir, err := gitOut(ctx, repo, nil, "rev-parse", "--path-format=absolute", "--git-path", "objects")
	if err != nil {
		return "", nil, nil, err
	}
	format, err := gitOut(ctx, repo, nil, "rev-parse", "--show-object-format")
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
	if dir == "" {
		return nil, nil
	}
	ctx = withHookIsolation(ctx, dir)
	return listChangedFiles(ctx, dir, baseSHA, baseSHA)
}

// HeadRev returns the verified HEAD commit OID of repo.
func HeadRev(ctx context.Context, repo string) (string, error) {
	ctx = withHookIsolation(ctx, repo)
	out, err := gitOut(ctx, repo, nil, "rev-parse", "--verify", "HEAD")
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
	ctx = withHookIsolation(ctx, repo)
	out, err := gitOut(ctx, repo, nil, "symbolic-ref", "-q", "HEAD")
	if err != nil {
		if errExitCode(err) == 1 {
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
	ctx = withHookIsolation(ctx, repo)
	out, err := gitOut(ctx, repo, nil, "rev-parse", "--verify", "--quiet", "refs/heads/"+branch)
	if err != nil {
		if errExitCode(err) == 1 {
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
	ctx = withHookIsolation(ctx, repo)
	err := gitCmd(ctx, repo, nil, "symbolic-ref", "-q", "refs/heads/"+branch).Run()
	if err == nil {
		return true, nil
	}
	if errExitCode(err) == 1 {
		return false, nil
	}
	return false, fmt.Errorf("checkout %s: %w", repo, err)
}

// exactBranchExists reports whether refs/heads/<branch> exists with that exact
// spelling in for-each-ref. Used alongside RefOID to reject case-only variant
// spellings that resolve to an existing ref on case-insensitive filesystems
// regardless of core.ignorecase.
func exactBranchExists(ctx context.Context, repo, branch string) (bool, error) {
	out, err := gitOut(ctx, repo, nil, "for-each-ref", "--format=%(refname:short)", "refs/heads")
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
	ctx = withHookIsolation(ctx, repo)
	out, err := gitOut(ctx, repo, nil, "check-ref-format", "--branch", branch)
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
	ctx = withHookIsolation(ctx, repo)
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
	ctx = withHookIsolation(ctx, repo)
	err := gitCmd(ctx, repo, nil, "merge-base", "--is-ancestor", base, head).Run()
	if err == nil {
		return true, nil
	}
	if errExitCode(err) == 1 {
		return false, nil
	}
	return false, fmt.Errorf("checkout %s: git merge-base: %w", repo, err)
}

// TreeDeltaNames lists the paths that differ between the from and to
// commits, NUL-delimited and sorted. This is the actual composed tree delta
// a landing would write, used for untracked/ignored collision checks.
func TreeDeltaNames(ctx context.Context, repo, from, to string) ([]string, error) {
	ctx = withHookIsolation(ctx, repo)
	paths, err := listedPaths(ctx, repo, "diff", "--name-only", "-z", "--no-renames", from, to, "--")
	if err != nil {
		return nil, fmt.Errorf("checkout %s: %w", repo, err)
	}
	return paths, nil
}

// UntrackedAndIgnored lists every untracked path in the worktree, ignored
// files included (no --exclude-standard), NUL-delimited and sorted. A landing
// must not overwrite any of them, ignored or not.
func UntrackedAndIgnored(ctx context.Context, repo string) ([]string, error) {
	ctx = withHookIsolation(ctx, repo)
	paths, err := listedPaths(ctx, repo, "ls-files", "--others", "-z")
	if err != nil {
		return nil, fmt.Errorf("checkout %s: %w", repo, err)
	}
	return paths, nil
}

// MaterializeUncommitted stages finalTree onto the checkout at targetHead
// and writes the changed files, via a two-tree read-tree -m -u. It refuses
// when an untracked file would be clobbered, leaving the checkout untouched.
func MaterializeUncommitted(ctx context.Context, repo, targetHead, finalTree string) error {
	ctx = withHookIsolation(ctx, repo)
	if _, err := gitOut(ctx, repo, nil, "read-tree", "-m", "-u", targetHead, finalTree); err != nil {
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
	ctx = withHookIsolation(ctx, repo)
	gitDir, err := gitDir(ctx, repo)
	if err != nil {
		return "", err
	}
	var tree string
	err = withScratchIndex(ctx, repo, gitDir, "", func(s scratchIdx) error {
		out, err := gitOut(ctx, repo, s.env(), "write-tree")
		if err != nil {
			return fmt.Errorf("checkout %s: %w", repo, err)
		}
		tree = strings.TrimSpace(out)
		return nil
	})
	if err != nil {
		return "", err
	}
	return tree, nil
}

// gitDir resolves repo's absolute git directory, tolerating a trailing CRLF
// terminator.
func gitDir(ctx context.Context, repo string) (string, error) {
	out, err := gitOut(ctx, repo, nil, "rev-parse", "--absolute-git-dir")
	if err != nil {
		return "", fmt.Errorf("checkout %s: %w", repo, err)
	}
	return strings.TrimSuffix(strings.TrimSuffix(out, "\n"), "\r"), nil
}

// UpdateRefCAS atomically moves ref to newOID, refusing when ref no longer
// points at oldOID; the zero OID means ref must not yet exist. --no-deref
// refuses to follow a symbolic ref.
func UpdateRefCAS(ctx context.Context, repo, ref, newOID, oldOID string) error {
	ctx = withHookIsolation(ctx, repo)
	if _, err := gitOut(ctx, repo, nil, "update-ref", "--no-deref", ref, newOID, oldOID); err != nil {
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
	ctx = withHookIsolation(ctx, repo)
	if _, err := gitOut(ctx, repo, nil, "merge", "--ff-only", "--no-overwrite-ignore", "--no-squash", commit); err != nil {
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
	ctx = withHookIsolation(ctx, repo)
	if _, err := gitOut(ctx, repo, nil, "worktree", "add", "--detach", dir, commit); err != nil {
		return fmt.Errorf("checkout %s: %w", repo, err)
	}
	return nil
}

// RemoveWorktree force-removes the worktree at dir.
func RemoveWorktree(ctx context.Context, repo, dir string) error {
	ctx = withHookIsolation(ctx, repo)
	if _, err := gitOut(ctx, repo, nil, "worktree", "remove", "--force", dir); err != nil {
		return fmt.Errorf("checkout %s: %w", repo, err)
	}
	return nil
}

// CheckCollisions refuses when any untracked OR ignored file in the worktree
// collides with the composed tree delta between targetHead and finalTree —
// by exact path or by a file/directory ancestor transition.
func CheckCollisions(ctx context.Context, repo, targetHead, finalTree string) error {
	ctx = withHookIsolation(ctx, repo)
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
	writes := make([]landWrite, 0, len(delta))
	for _, d := range delta {
		writes = append(writes, landWrite{path: d})
	}
	return refuseClashes(ctx, repo, writes, nil, others, "untracked or ignored")
}

// RevalidateTarget re-checks the target identity immediately before
// materializing, closing the TOCTOU window that combined verification opens.
// expectedHead is the checkout HEAD the target must still stand at: the
// target's own Head, except for a dirty-delta target, whose Head is the
// snapshot commit its delta is taken from while the checkout itself stays on
// the run's pin. A target that is the checkout must still hold the HEAD, branch
// and cleanliness it was resolved with, and an uncommitted landing re-runs the
// collision check against finalTree — a dirty-delta target is dirty by
// construction, so only its identity is re-checked here (the caller re-verifies
// its pin and runs CheckDirtyDeltaCollisions against the snapshot base). A
// branch target must not have become a symbolic alias, become the checked-out
// branch, become checked out elsewhere, or moved from its CasOld.
func RevalidateTarget(ctx context.Context, repo string, t *TargetInfo, expectedHead, finalTree string) error {
	ctx = withHookIsolation(ctx, repo)
	head, err := HeadRev(ctx, repo)
	if err != nil {
		return err
	}
	curBranch, err := CurrentBranch(ctx, repo)
	if err != nil {
		return err
	}
	if t.Mode == ModeCommitBranch {
		return revalidateBranchTarget(ctx, repo, t, curBranch)
	}
	return revalidateCurrentTarget(ctx, repo, t, head, expectedHead, curBranch, finalTree)
}

// revalidateCurrentTarget re-checks a target that IS the checkout: the HEAD and
// branch it was resolved at are unchanged and the branch is still a real
// branch. A dirty-delta target is dirty by construction and its HEAD is the
// run's pin, not the snapshot commit its delta is composed from, so neither the
// clean-tracked check nor the untracked collision rule applies; an uncommitted
// landing must still find both.
func revalidateCurrentTarget(ctx context.Context, repo string, t *TargetInfo, head, expectedHead, curBranch, finalTree string) error {
	if head != expectedHead {
		return fmt.Errorf("target HEAD moved from %s to %s during verification; refusing", expectedHead, head)
	}
	if curBranch != t.CurBranch {
		return fmt.Errorf("checked-out branch changed from %q to %q during verification; refusing", t.CurBranch, curBranch)
	}
	if curBranch != "" {
		if alias, err := RefIsSymbolicAlias(ctx, repo, curBranch); err != nil {
			return err
		} else if alias {
			return fmt.Errorf("checked-out branch %s became a symbolic-ref alias during verification; refusing", curBranch)
		}
	}
	if t.Mode == ModeDirtyDelta {
		return nil
	}
	if err := RequireCleanTracked(ctx, repo); err != nil {
		return fmt.Errorf("target checkout is no longer clean: %w", err)
	}
	if t.Mode == ModeUncommitted {
		if err := CheckCollisions(ctx, repo, expectedHead, finalTree); err != nil {
			return fmt.Errorf("target gained a colliding file during verification: %w", err)
		}
	}
	return nil
}

// revalidateBranchTarget re-checks a --into branch that is not the checked-out
// one: it must still be a real branch spelled exactly, still not be checked out
// here or elsewhere, and still point at the OID the landing resolved it at.
func revalidateBranchTarget(ctx context.Context, repo string, t *TargetInfo, curBranch string) error {
	branch := strings.TrimPrefix(t.Ref, "refs/heads/")
	if alias, err := RefIsSymbolicAlias(ctx, repo, branch); err != nil {
		return err
	} else if alias {
		return fmt.Errorf("branch %s became a symbolic-ref alias during verification; refusing", branch)
	}
	if curBranch != "" && curBranch == branch {
		return fmt.Errorf("branch %s is now the checked-out branch %q; refusing", branch, curBranch)
	}
	oid, ok, err := RefOID(ctx, repo, branch)
	if err != nil {
		return err
	}
	if ok {
		exact, err := exactBranchExists(ctx, repo, branch)
		if err != nil {
			return err
		}
		if !exact {
			return fmt.Errorf("branch %q resolves to an existing ref with different case; pass the exact branch spelling", branch)
		}
	}
	// The zero OID in CasOld records a branch this landing creates, so it must
	// not exist yet; any other CasOld is the OID the branch still has to hold.
	if t.CasOld != zeroOID && (!ok || oid != t.CasOld) {
		return fmt.Errorf("branch %s moved from %s during verification; refusing", branch, t.CasOld)
	}
	if elsewhere, err := BranchCheckedElsewhere(ctx, repo, branch); err != nil {
		return err
	} else if elsewhere {
		return fmt.Errorf("branch %s became checked out elsewhere during verification; refusing", branch)
	}
	return nil
}

// zeroOID is git's all-zero object name: the old value a compare-and-swap
// update-ref to a ref that does not exist yet.
const zeroOID = "0000000000000000000000000000000000000000"

// TargetMode is how a landing publishes its composed tree onto the target: the
// four ways a target's ref, index and working tree can differ. One enum
// replaces the three correlated booleans that used to encode it, whose other
// four combinations — a commit-mode-less --into branch, a dirty-delta landing
// onto another branch — named nothing.
type TargetMode uint8

const (
	// ModeUncommitted stages the composed tree into the checked-out index and
	// returns it to the working tree, leaving the changes uncommitted.
	ModeUncommitted TargetMode = iota
	// ModeDirtyDelta applies the composed tree's delta to a dirty-base
	// checkout's working tree: the user's staged work survives, so the index
	// is never touched.
	ModeDirtyDelta
	// ModeCommitCurrent commits onto the checked-out branch, fast-forwarding it
	// to the landing commit.
	ModeCommitCurrent
	// ModeCommitBranch commits onto a named --into branch that is not the
	// checked-out one, moving its ref with a compare-and-swap.
	ModeCommitBranch
)

// Commits reports whether the mode publishes the composed tree as commits: the
// two commit modes do, the uncommitted and dirty-delta ones leave the changes
// for the operator to commit.
func (m TargetMode) Commits() bool {
	switch m {
	case ModeCommitCurrent, ModeCommitBranch:
		return true
	case ModeUncommitted, ModeDirtyDelta:
		return false
	}
	return false
}

// DriftKind is how far the target had moved from the base the landing composes
// from: not at all, a fast-forward the 3-way merge composes onto, or a
// divergence the operator allowed explicitly. It is a closed set: only these
// three guarantees exist, and the landing reports the weakest of them as it
// widens.
type DriftKind uint8

const (
	// DriftNone: the target is the base itself.
	DriftNone DriftKind = iota
	// DriftFastForward: the base is a strict ancestor of the target, so the
	// landing composes a 3-way merge onto it.
	DriftFastForward
	// DriftDivergedAllowed: the target diverged from the base and the operator
	// passed --allow-drift to compose anyway.
	DriftDivergedAllowed
)

// String is the drift name the landing prints and its --json "drift" field
// carries.
func (d DriftKind) String() string {
	switch d {
	case DriftNone:
		return "none"
	case DriftFastForward:
		return "fast-forward"
	case DriftDivergedAllowed:
		return "diverged-allowed"
	}
	return "unknown"
}

// DriftOf reports how far head has moved from base: DriftNone when the two are
// the same commit, DriftFastForward when base is an ancestor of head, and
// DriftDivergedAllowed when it is not. It is the one drift classifier, so a
// target's refusal under ResolveTarget and the drift a landing reports for its
// packets can never disagree.
func DriftOf(ctx context.Context, repo, base, head string) (DriftKind, error) {
	if head == base {
		return DriftNone, nil
	}
	anc, err := IsAncestor(ctx, repo, base, head)
	if err != nil {
		return DriftNone, err
	}
	if anc {
		return DriftFastForward, nil
	}
	return DriftDivergedAllowed, nil
}

// TargetInfo is the resolved landing destination: the ref the landing writes,
// the commit it lands on, the one mode it lands in, and how far the target had
// drifted from the run base.
type TargetInfo struct {
	Ref       string
	Head      string
	CurBranch string
	Mode      TargetMode
	CasOld    string
	Drift     DriftKind
}

// ResolveTarget validates the --into contract and resolves the landing
// destination: symbolic-ref aliases are refused on both --into and the
// current branch, case-variant names are canonicalized, into implies commit
// mode unless squash, and drift from the run base is classified.
func ResolveTarget(ctx context.Context, repo, base, into string, commit, squash, createBranch, allowDrift bool) (*TargetInfo, error) {
	ctx = withHookIsolation(ctx, repo)
	curBranch, err := CurrentBranch(ctx, repo)
	if err != nil {
		return nil, err
	}
	t, err := resolveTargetRef(ctx, repo, curBranch, into, commit || squash)
	if err != nil {
		return nil, err
	}
	if err := resolveTargetHead(ctx, repo, base, t, createBranch); err != nil {
		return nil, err
	}
	if t.Mode != ModeCommitBranch {
		if err := RequireCleanTracked(ctx, repo); err != nil {
			return nil, err
		}
	}
	drift, err := DriftOf(ctx, repo, base, t.Head)
	if err != nil {
		return nil, err
	}
	if drift == DriftDivergedAllowed && !allowDrift {
		return nil, fmt.Errorf("target %s diverged from the run base %s (pass --allow-drift to compose anyway)", t.Head, base)
	}
	t.Drift = drift
	return t, nil
}

// resolveTargetRef resolves the ref a landing writes and the mode it lands in:
// the checked-out branch (HEAD when it is detached) unless --into names another
// branch, which must be a real branch spelled exactly rather than a case
// variant of another. A commit style or --into makes the landing commit, and
// --into a branch that is not the checked-out one lands by compare-and-swap.
func resolveTargetRef(ctx context.Context, repo, curBranch, into string, commits bool) (*TargetInfo, error) {
	t := &TargetInfo{CurBranch: curBranch, Ref: "HEAD", Mode: ModeUncommitted}
	if curBranch != "" {
		if alias, err := RefIsSymbolicAlias(ctx, repo, curBranch); err != nil {
			return nil, err
		} else if alias {
			return nil, fmt.Errorf("checked-out branch %s is a symbolic-ref alias; refusing", curBranch)
		}
		t.Ref = "refs/heads/" + curBranch
	}
	if into == "" {
		if commits {
			t.Mode = ModeCommitCurrent
		}
		return t, nil
	}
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
	t.Ref, t.Mode = "refs/heads/"+into, ModeCommitBranch
	if into == curBranch {
		t.Mode = ModeCommitCurrent
	}
	return t, nil
}

// resolveTargetHead resolves the commit the landing lands on and, for a branch
// target, the OID its ref must still point at: a --into branch that does not
// exist yet is seeded at base and refused unless --create-branch asked for it,
// an existing one must not be checked out in another worktree, and a target
// that is the checkout lands on the checked-out HEAD.
func resolveTargetHead(ctx context.Context, repo, base string, t *TargetInfo, createBranch bool) error {
	if t.Mode != ModeCommitBranch {
		head, err := HeadRev(ctx, repo)
		if err != nil {
			return err
		}
		t.Head = head
		return nil
	}
	into := strings.TrimPrefix(t.Ref, "refs/heads/")
	oid, ok, err := RefOID(ctx, repo, into)
	if err != nil {
		return err
	}
	if !ok {
		if !createBranch {
			return fmt.Errorf("branch %s does not exist (pass --create-branch)", into)
		}
		t.Head, t.CasOld = base, zeroOID
		return nil
	}
	elsewhere, err := BranchCheckedElsewhere(ctx, repo, into)
	if err != nil {
		return err
	}
	if elsewhere {
		return fmt.Errorf("branch %s is checked out in another worktree", into)
	}
	t.Head, t.CasOld = oid, oid
	return nil
}

// PreflightWorktree refuses a packet worktree that moved off the run base or
// whose filename set changed after its herder verify receipt was recorded.
func PreflightWorktree(ctx context.Context, id, worktree, base string, files []string) error {
	ctx = withHookIsolation(ctx, worktree)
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
