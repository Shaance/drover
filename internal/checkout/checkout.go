// Package checkout pins a work tree's reviewed state: HEAD plus a hash of the uncommitted changes, read without writing to the repo.
package checkout

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"sort"
	"strings"
)

// Pin identifies the reviewed state of a checkout.
type Pin struct {
	Head    string // full commit SHA
	Changes string // hex sha256 over the diff against HEAD and the untracked files
}

// ErrNotWorkTree means repo is not a git work tree or has no commit yet.
var ErrNotWorkTree = errors.New("not a git work tree or has no commit")

// notRootError refuses a subdirectory of the work tree: the message names the
// root and the remedy instead of ending with ErrNotWorkTree's generic text,
// and Unwrap keeps errors.Is(err, ErrNotWorkTree) true so the exit code
// stays 2.
type notRootError struct {
	repo string
	root string
}

func (e *notRootError) Error() string {
	return fmt.Sprintf("checkout %s: not the work tree root %s (pass --repo %s or run from the root)", e.repo, e.root, e.root)
}

func (e *notRootError) Unwrap() error { return ErrNotWorkTree }

// ErrFilteredPath means a tracked path's filter attribute names a configured
// driver. Read refuses to pin it: with the driver's clean overridden empty,
// the raw content git compares depends on the stat cache, not only on
// content, so the pin would move when a reviewer merely touches the file.
var ErrFilteredPath = errors.New("tracked path uses a configured git filter")

// ChangedError means the checkout no longer matches the pinned state.
type ChangedError struct{ Want, Got Pin }

func (e *ChangedError) Error() string {
	var what []string
	if e.Want.Head != e.Got.Head {
		what = append(what, "HEAD")
	}
	if e.Want.Changes != e.Got.Changes {
		what = append(what, "uncommitted changes")
	}
	return "checkout changed: " + strings.Join(what, " and ")
}

// gitEnvVars lists repo-selecting and config-injecting GIT_* variables that
// must not leak from the caller's environment into any git subprocess.
// GIT_CONFIG_COUNT is what makes git read the GIT_CONFIG_KEY_*/VALUE_* pairs,
// so stripping it disables that whole injection. GIT_ATTR_SOURCE overrides
// attr.tree, so an inherited value would pick a merge's attribute source.
var gitEnvVars = []string{
	"GIT_DIR", "GIT_WORK_TREE", "GIT_INDEX_FILE", "GIT_COMMON_DIR",
	"GIT_OBJECT_DIRECTORY", "GIT_ALTERNATE_OBJECT_DIRECTORIES",
	"GIT_NAMESPACE", "GIT_PREFIX",
	"GIT_CONFIG", "GIT_CONFIG_PARAMETERS", "GIT_CONFIG_COUNT", "GIT_ATTR_SOURCE",
}

// stripGitEnv returns env without the repo-selecting and config-injecting
// GIT_* variables.
func stripGitEnv(env []string) []string {
	return slices.DeleteFunc(slices.Clone(env), func(kv string) bool {
		key, _, _ := strings.Cut(kv, "=")
		return slices.Contains(gitEnvVars, key)
	})
}

// gitCmd builds a read-only git invocation: no optional locks, no fsmonitor
// hook, no repo-configured programs, no ambient repo-selecting GIT_* vars.
func gitCmd(ctx context.Context, repo string, env []string, args ...string) *exec.Cmd {
	argv := append([]string{"-C", repo, "-c", "core.fsmonitor=false"}, args...)
	cmd := exec.CommandContext(ctx, "git", argv...)
	cmd.Env = append(stripGitEnv(os.Environ()), "GIT_OPTIONAL_LOCKS=0")
	cmd.Env = append(cmd.Env, env...)
	return cmd
}

func gitOut(ctx context.Context, repo string, env []string, args ...string) (string, error) {
	cmd := gitCmd(ctx, repo, env, args...)
	var out, errBuf bytes.Buffer
	cmd.Stdout = &out
	cmd.Stderr = &errBuf
	if err := cmd.Run(); err != nil {
		return "", fmt.Errorf("git %s: %w: %s", strings.Join(args, " "), err, strings.TrimSpace(errBuf.String()))
	}
	return out.String(), nil
}

// scratchIndex copies the repo's index into a scratch directory and returns
// the GIT_INDEX_FILE entry for the copy plus a cleanup func: git diff writes
// the refreshed stat cache back even with GIT_OPTIONAL_LOCKS=0, so commands
// run against the copy and the repo's index is never opened for writing. A
// repo without an index gets a nonexistent path, which git treats as empty.
func scratchIndex(gitDir string) ([]string, func(), error) {
	dir, err := os.MkdirTemp("", "checkout-index-")
	if err != nil {
		return nil, nil, err
	}
	cleanup := func() { os.RemoveAll(dir) }
	tmp := filepath.Join(dir, "index")
	data, err := os.ReadFile(filepath.Join(gitDir, "index"))
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return []string{"GIT_INDEX_FILE=" + tmp}, cleanup, nil
		}
		cleanup()
		return nil, nil, err
	}
	if err := os.WriteFile(tmp, data, 0600); err != nil {
		cleanup()
		return nil, nil, err
	}
	return []string{"GIT_INDEX_FILE=" + tmp}, cleanup, nil
}

// filterDriver is a configured git filter driver: any filter.<name>.* key
// configures the name; clean and process record the overrides Read must pass.
type filterDriver struct{ clean, process bool }

// filterArgs enumerates the configured filter drivers and returns -c options
// overriding each driver's clean and process to empty, plus the drivers
// themselves. The overrides stay on every later git call so no configured
// program runs even if attributes change before the diff. Exit 1 means no
// driver is configured.
func filterArgs(ctx context.Context, repo string) ([]string, map[string]filterDriver, error) {
	out, err := gitOut(ctx, repo, nil, "config", "-z", "--get-regexp", `^filter\.`)
	if err != nil {
		var exitErr *exec.ExitError
		if errors.As(err, &exitErr) && exitErr.ExitCode() == 1 {
			return nil, nil, nil // no driver configured
		}
		return nil, nil, fmt.Errorf("checkout %s: %w", repo, err)
	}
	drivers := map[string]filterDriver{}
	for _, entry := range strings.Split(out, "\x00") {
		key, _, _ := strings.Cut(entry, "\n")
		rest := strings.TrimPrefix(key, "filter.")
		i := strings.LastIndex(rest, ".")
		if i < 0 {
			continue
		}
		d := drivers[rest[:i]]
		switch rest[i+1:] {
		case "clean":
			d.clean = true
		case "process":
			d.process = true
		}
		drivers[rest[:i]] = d
	}
	names := make([]string, 0, len(drivers))
	for name := range drivers {
		names = append(names, name)
	}
	sort.Strings(names)
	var args []string
	for _, name := range names {
		if drivers[name].clean {
			args = append(args, "-c", "filter."+name+".clean=")
		}
		if drivers[name].process {
			args = append(args, "-c", "filter."+name+".process=")
		}
	}
	return args, drivers, nil
}

// checkFilteredPaths fails with ErrFilteredPath when a tracked path's filter
// attribute names a configured driver, naming the driver and the first such
// path in ls-files order; unused drivers are ignored, required or not.
// check-attr reads attribute files only and runs no programs.
func checkFilteredPaths(ctx context.Context, repo string, env, fa []string, drivers map[string]filterDriver) error {
	out, err := gitOut(ctx, repo, env, slices.Concat(fa, []string{"ls-files", "-z"})...)
	if err != nil {
		return fmt.Errorf("checkout %s: %w", repo, err)
	}
	ca := gitCmd(ctx, repo, env, slices.Concat(fa, []string{"check-attr", "--stdin", "-z", "filter"})...)
	ca.Stdin = strings.NewReader(out)
	var attr, errBuf bytes.Buffer
	ca.Stdout = &attr
	ca.Stderr = &errBuf
	if err := ca.Run(); err != nil {
		return fmt.Errorf("checkout %s: git check-attr: %w: %s", repo, err, strings.TrimSpace(errBuf.String()))
	}
	// Triples of path, attribute, value, NUL-separated, in ls-files order.
	f := strings.Split(attr.String(), "\x00")
	for i := 0; i+2 < len(f); i += 3 {
		if _, ok := drivers[f[i+2]]; ok {
			return fmt.Errorf("checkout %s: tracked path %q uses configured filter driver %q: %w", repo, f[i], f[i+2], ErrFilteredPath)
		}
	}
	return nil
}

// notWorkTree wraps err as ErrNotWorkTree when git ran and rejected the repo;
// other errors (git missing, cancelled context) pass through unchanged.
func notWorkTree(repo string, err error) error {
	var exitErr *exec.ExitError
	if errors.As(err, &exitErr) {
		return fmt.Errorf("checkout %s: %v: %w", repo, err, ErrNotWorkTree)
	}
	return err
}

// splitRevParse splits the batched output of
// `git rev-parse --absolute-git-dir --verify HEAD` into the git directory and
// the verified rev. Only the single trailing newline is stripped and the
// split happens at the LAST remaining newline, so a separate git directory
// whose path embeds a newline keeps its exact bytes. A CRLF separator is
// tolerated. ok is false when no separator newline remains.
func splitRevParse(out string) (dir, head string, ok bool) {
	out = strings.TrimSuffix(out, "\n")
	out = strings.TrimSuffix(out, "\r")
	i := strings.LastIndexByte(out, '\n')
	if i < 0 {
		return "", "", false
	}
	return strings.TrimSuffix(out[:i], "\r"), out[i+1:], true
}

// readOnly is an open read-only git session on a repo: the filter overrides
// every later git call carries so no repo-configured clean/process program
// runs, the configured drivers, the verified HEAD, and the scratch-index
// environment, plus the cleanup that drops the scratch directory.
type readOnly struct {
	fa      []string
	drivers map[string]filterDriver
	head    string
	env     []string
	cleanup func()
}

// openReadOnly sets up a read-only git session on repo: it enumerates the
// configured filter drivers and their argv overrides, resolves the git
// directory and verifies HEAD in one batched rev-parse carrying the
// overrides in argv (never the environment), and copies the index to a
// scratch file so no diff ever writes the repo's index. A non-repo or an
// unborn HEAD fails as ErrNotWorkTree. The caller must call cleanup.
func openReadOnly(ctx context.Context, repo string) (*readOnly, error) {
	fa, drivers, err := filterArgs(ctx, repo)
	if err != nil {
		return nil, err
	}
	// One rev-parse for the git dir and HEAD, carrying the filter overrides
	// in argv: an unborn HEAD still fails as ErrNotWorkTree. rev-parse prints
	// immediate flags during its scan and a verified rev after it, so the git
	// dir line comes first.
	rev, err := gitOut(ctx, repo, nil, slices.Concat(fa, []string{"rev-parse", "--absolute-git-dir", "--verify", "HEAD"})...)
	if err != nil {
		return nil, notWorkTree(repo, err)
	}
	gitDir, head, ok := splitRevParse(rev)
	if !ok {
		return nil, fmt.Errorf("checkout %s: unexpected rev-parse output %q", repo, rev)
	}
	env, cleanup, err := scratchIndex(gitDir)
	if err != nil {
		return nil, fmt.Errorf("checkout %s: %w", repo, err)
	}
	return &readOnly{fa: fa, drivers: drivers, head: head, env: env, cleanup: cleanup}, nil
}

// Read pins the checkout at repo: it never writes to the repo, never runs
// configured programs (external diff, textconv, fsmonitor, clean/process
// filters), and refuses tracked paths using a configured driver.
func Read(ctx context.Context, repo string) (Pin, error) {
	if err := ctx.Err(); err != nil {
		return Pin{}, err
	}
	out, err := gitOut(ctx, repo, nil, "rev-parse", "--is-inside-work-tree", "--show-toplevel")
	if err != nil {
		return Pin{}, notWorkTree(repo, err)
	}
	// Refuse non-root paths: herder requires the root and a subdirectory pin
	// misses outside untracked files; SameFile lets symlinks to the root pass.
	lines := strings.Split(strings.TrimSpace(out), "\n")
	if len(lines) != 2 || lines[0] != "true" {
		return Pin{}, fmt.Errorf("checkout %s: %w", repo, ErrNotWorkTree)
	}
	root := lines[1]
	rootInfo, rerr := os.Stat(root)
	argInfo, aerr := os.Stat(repo)
	if err := errors.Join(rerr, aerr); err != nil {
		return Pin{}, fmt.Errorf("checkout %s: %w", repo, err)
	}
	if !os.SameFile(rootInfo, argInfo) {
		return Pin{}, &notRootError{repo: repo, root: root}
	}
	ro, err := openReadOnly(ctx, repo)
	if err != nil {
		return Pin{}, err
	}
	defer ro.cleanup()
	if len(ro.drivers) > 0 {
		if err := checkFilteredPaths(ctx, repo, ro.env, ro.fa, ro.drivers); err != nil {
			return Pin{}, err
		}
	}
	pin := Pin{Head: ro.head}

	h := sha256.New()
	// The diff streams straight into the hash; it is never buffered whole.
	cmd := gitCmd(ctx, repo, ro.env, slices.Concat(ro.fa, []string{"diff", "--binary", "--no-ext-diff", "--no-textconv", "--no-color", "HEAD"})...)
	cmd.Stdout = h
	var errBuf bytes.Buffer
	cmd.Stderr = &errBuf
	if err := cmd.Run(); err != nil {
		return Pin{}, fmt.Errorf("checkout %s: git diff: %w: %s", repo, err, strings.TrimSpace(errBuf.String()))
	}

	out, err = gitOut(ctx, repo, ro.env, slices.Concat(ro.fa, []string{"ls-files", "--others", "--exclude-standard", "-z"})...)
	if err != nil {
		return Pin{}, fmt.Errorf("checkout %s: %w", repo, err)
	}
	var paths []string
	for _, p := range strings.Split(out, "\x00") {
		if p != "" {
			paths = append(paths, p)
		}
	}
	sort.Strings(paths)
	for _, p := range paths {
		h.Write([]byte(p))
		h.Write([]byte{0})
		sum, err := entryHash(filepath.Join(repo, filepath.FromSlash(p)))
		if err != nil {
			return Pin{}, fmt.Errorf("checkout %s: %w", repo, err)
		}
		h.Write([]byte(sum))
		h.Write([]byte{0})
	}
	pin.Changes = hex.EncodeToString(h.Sum(nil))
	return pin, nil
}

// dirEntryHash is the fixed digest for an untracked directory entry (nested repo or worktree): sha256 of "directory".
var dirEntryHash = fmt.Sprintf("%x", sha256.Sum256([]byte("directory")))

// entryHash hashes an untracked entry the way git stores it: a symlink's link
// text, a directory's fixed marker, else content streamed into a fresh sha256.
// Directory entries are hashed by name only — edits inside do not move the pin.
func entryHash(path string) (string, error) {
	fi, err := os.Lstat(path)
	if err != nil {
		return "", err
	}
	if fi.IsDir() {
		return dirEntryHash, nil
	}
	h := sha256.New()
	if fi.Mode()&os.ModeSymlink != 0 {
		target, err := os.Readlink(path)
		if err != nil {
			return "", err
		}
		h.Write([]byte(target))
	} else {
		f, err := os.Open(path)
		if err != nil {
			return "", err
		}
		defer f.Close()
		if _, err := io.Copy(h, f); err != nil {
			return "", err
		}
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

// Verify returns nil when the checkout still matches want, else *ChangedError.
func Verify(ctx context.Context, repo string, want Pin) error {
	got, err := Read(ctx, repo)
	if err != nil {
		return err
	}
	if got != want {
		return &ChangedError{Want: want, Got: got}
	}
	return nil
}

// RequireCleanTracked refuses a checkout with uncommitted changes to tracked
// files: direct worktrees are cut from the pinned HEAD, so dirty tracked
// files would be silently omitted from a writer's worktree. Untracked files
// are not checked here; the checkout pin already counts them. Both the staged
// (index vs HEAD) and unstaged (worktree vs index) differences are checked, so
// a staged modification reverted in the working tree is still caught. Read-
// only: like Read, every git call carries the filter overrides so no
// repo-configured clean/process program ever runs, and the diffs run against
// a scratch index, so the repo's index is never written.
func RequireCleanTracked(ctx context.Context, repo string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	ro, err := openReadOnly(ctx, repo)
	if err != nil {
		return err
	}
	defer ro.cleanup()
	// Staged: scratch index vs HEAD. Unstaged: worktree vs scratch index.
	for _, args := range [][]string{
		{"diff", "--cached", "--no-ext-diff", "--no-textconv", "--quiet", "HEAD", "--"},
		{"diff", "--no-ext-diff", "--no-textconv", "--quiet", "--"},
	} {
		cmd := gitCmd(ctx, repo, ro.env, slices.Concat(ro.fa, args)...)
		var errBuf bytes.Buffer
		cmd.Stderr = &errBuf
		err = cmd.Run()
		var exitErr *exec.ExitError
		switch {
		case err == nil:
			continue
		case errors.As(err, &exitErr) && exitErr.ExitCode() == 1:
			return fmt.Errorf("checkout %s: tracked files have uncommitted changes; commit or stash them before a run with implement() calls", repo)
		default:
			return fmt.Errorf("checkout %s: git %s: %w: %s", repo, strings.Join(args, " "), err, strings.TrimSpace(errBuf.String()))
		}
	}
	return nil
}

// DiffTracked returns the tracked diff of repo's worktree against base, read-only.
func DiffTracked(ctx context.Context, repo, base string) ([]byte, error) {
	return diffTracked(ctx, repo, base, nil)
}

// diffTracked returns the tracked diff of repo's worktree against base,
// read-only, with extra environment entries appended (an alternate object
// directory for a base the repo's own object database no longer holds).
func diffTracked(ctx context.Context, repo, base string, extra []string) ([]byte, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	ro, err := openReadOnly(ctx, repo)
	if err != nil {
		return nil, err
	}
	defer ro.cleanup()
	args := slices.Concat([]string{"-c", "core.hooksPath=/dev/null", "--literal-pathspecs"}, ro.fa,
		[]string{"diff", "--no-ext-diff", "--no-textconv", "--no-color", base, "--"})
	cmd := gitCmd(ctx, repo, slices.Concat(ro.env, extra), args...)
	var out, errBuf bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &errBuf
	if err := cmd.Run(); err != nil {
		return nil, fmt.Errorf("checkout %s: git diff: %w: %s", repo, err, strings.TrimSpace(errBuf.String()))
	}
	return out.Bytes(), nil
}

// ChangedFiles lists the worktree's changes against baseSHA, read-only:
// tracked differences plus untracked files, deduplicated and sorted. Both
// git listings are NUL-delimited (-z) and split on NUL without trimming, so
// filenames with spaces, quoting-triggering bytes or leading/trailing
// whitespace survive verbatim. Like Read, every git call carries the filter
// overrides and runs against a scratch index, so no repo-configured
// clean/process program runs and the repo's index is never written. An
// empty dir (no managed worktree was published) lists nothing.
func ChangedFiles(ctx context.Context, dir, baseSHA string) ([]string, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if dir == "" {
		return nil, nil
	}
	ro, err := openReadOnly(ctx, dir)
	if err != nil {
		return nil, err
	}
	defer ro.cleanup()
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
	diff, err := gitOut(ctx, dir, ro.env, slices.Concat(ro.fa, []string{"diff", "--name-only", "-z", "--no-ext-diff", "--no-textconv", "--no-renames", baseSHA, "--"})...)
	if err != nil {
		return nil, err
	}
	add(diff)
	others, err := gitOut(ctx, dir, ro.env, slices.Concat(ro.fa, []string{"ls-files", "--others", "--exclude-standard", "-z"})...)
	if err != nil {
		return nil, err
	}
	add(others)
	slices.Sort(out)
	return out, nil
}
