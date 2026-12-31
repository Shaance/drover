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
	"strconv"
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

// gitHookEvents lists every hook event git's config-driven hook system can
// fire. core.hooksPath=/dev/null only disables the traditional .git/hooks
// scripts: probed on git 2.56.1, a named post-index-change hook fired under it
// while a read-only `git diff` refreshed the stat cache, and only
// hook.<event>.enabled=false stopped it. Every event is listed, not just the
// ones today's commands happen to fire, so a new git command here cannot
// reopen the hole (git accepts unknown event names silently).
var gitHookEvents = strings.Fields(`
	applypatch-msg commit-msg fsmonitor-watchman p4-changelist p4-post-changelist
	p4-pre-submit p4-prepare-changelist post-applypatch post-checkout post-commit
	post-index-change post-merge post-receive post-rewrite post-update pre-applypatch
	pre-auto-gc pre-commit pre-merge-commit pre-push pre-rebase pre-receive
	prepare-commit-msg proc-receive push-to-checkout reference-transaction
	sendemail-validate update`)

var gitIsolationArgs = func() []string {
	args := []string{"-c", "core.fsmonitor=false", "-c", "core.hooksPath=/dev/null", "--literal-pathspecs"}
	for _, ev := range gitHookEvents {
		args = append(args, "-c", "hook."+ev+".enabled=false")
	}
	return args
}()

// hookIsolation is the per-repo half of the hook deny: the hook.<name> keys
// the repo configures, already spelled as environment entries. It rides on the
// context because the names are only knowable per repo (see
// withHookIsolation), while gitCmd is handed the context it was called with.
type hookIsolation struct {
	repo string
	env  []string
}

type hookIsolationKey struct{}

// withHookIsolation returns ctx whose gitCmd also disables every named hook
// the repo configures.
//
// The event-level disable in gitIsolationArgs is not enough on Apple Git 2.54
// (the git the tests and the developer machines run): probed with a configured
// [hook "mine"] post-index-change hook, `git add` under all 28
// hook.<event>.enabled=false keys still ran the hook, and only
// hook.<name>.enabled=false with the hook's own name stopped it. The names are
// arbitrary, so they come from the repo's config; a repo with no hook.* key
// spends one config read and every later call in the session reuses the
// answer, and a session that already carries the disable for this repo is left
// as it is.
//
// The disables go through GIT_CONFIG_COUNT rather than -c because git splits a
// -c argument at its first '=': for a hook named `a=b`, `-c hook.a=b.enabled=false`
// sets key `hook.a` to `b.enabled=false` and the hook still runs (probed).
// GIT_CONFIG_KEY_<i> carries the key whole, so `hook.a=b.enabled` and the
// empty-name `hook..enabled` are both expressible.
func withHookIsolation(ctx context.Context, repo string) context.Context {
	if h, ok := ctx.Value(hookIsolationKey{}).(hookIsolation); ok && h.repo == repo {
		return ctx
	}
	// A session opened on a different repo must not ride on this config read:
	// its config entries would be listed as this repo's, and its names read as
	// ours.
	names := configuredHookNames(context.WithValue(ctx, hookIsolationKey{}, hookIsolation{}), repo)
	env := make([]string, 0, 1+2*len(names))
	if len(names) > 0 {
		env = append(env, "GIT_CONFIG_COUNT="+strconv.Itoa(len(names)))
	}
	for i, name := range names {
		env = append(env, "GIT_CONFIG_KEY_"+strconv.Itoa(i)+"=hook."+name+".enabled",
			"GIT_CONFIG_VALUE_"+strconv.Itoa(i)+"=false")
	}
	return context.WithValue(ctx, hookIsolationKey{}, hookIsolation{repo: repo, env: env})
}

// configuredHookNames lists the friendly-names of the named hooks repo's
// config defines: the hook.<name>.<key> subsections with a key after the name.
//
// The read is `config --name-only -z`, not `--get-regexp`: name-only is the
// only form that never splits a key at a '=' inside it (a name may contain
// one) and never drops a key whose bytes are not UTF-8.
//
// Two kinds of key are not names: the event-level hook.<event>.enabled that
// gitIsolationArgs already carries, and the keyless hook.jobs. The event names
// must be filtered out explicitly because gitIsolationArgs rides on this very
// config read, so its 28 entries are part of what the listing reports; and git
// says a friendly-name may not equal an event name anyway. An empty name is a
// name: git accepts `[hook ""]` (keys `hook..command`, `hook..event`), which is
// why the dot index is `>= 0` and not `> 0`.
func configuredHookNames(ctx context.Context, repo string) []string {
	out, err := gitOut(ctx, repo, nil, "config", "--list", "--name-only", "-z")
	if err != nil {
		return nil
	}
	names := map[string]bool{}
	for _, key := range strings.Split(out, "\x00") {
		rest, ok := strings.CutPrefix(key, "hook.")
		if !ok {
			continue
		}
		i := strings.LastIndex(rest, ".")
		if i < 0 || rest[i+1:] == "enabled" && slices.Contains(gitHookEvents, rest[:i]) {
			continue
		}
		names[rest[:i]] = true
	}
	list := make([]string, 0, len(names))
	for name := range names {
		list = append(list, name)
	}
	slices.Sort(list)
	return list
}

// gitCmd is the one git invocation builder in this package: isolation argv,
// the repo's own named-hook disables when the session carries them, ambient
// repo-selecting and config-injecting GIT_* stripped, no optional locks, then
// env. Pinning, landing and dirty snapshots all go through it, so the
// invariants REVIEW.md gates on have one owner.
func gitCmd(ctx context.Context, repo string, env []string, args ...string) *exec.Cmd {
	cmd := exec.CommandContext(ctx, "git", slices.Concat([]string{"-C", repo}, gitIsolationArgs, args)...)
	out := append(append(stripGitEnv(os.Environ()), "GIT_OPTIONAL_LOCKS=0"), env...)
	// After stripGitEnv, which strips an inherited GIT_CONFIG_COUNT: the
	// session's own hook disables are the only config-count entries a git call
	// carries.
	if h, ok := ctx.Value(hookIsolationKey{}).(hookIsolation); ok {
		out = append(out, h.env...)
	}
	cmd.Env = out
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

// UntrackedFiles lists dir's untracked, non-ignored paths, NUL-delimited, under
// this package's isolation — the alternative to a caller hand-rolling an argv
// that drifts from these rules.
//
// It is deliberately one named command and not a general escape hatch: a
// caller passing `diff` or `status` would read the repo's real index and run
// its filter drivers, since neither the scratch index nor the filter overrides
// exist at this seam. Listing untracked paths needs neither.
func UntrackedFiles(ctx context.Context, dir string) ([]byte, error) {
	ctx = withHookIsolation(ctx, dir)
	out, err := gitOut(ctx, dir, nil, "ls-files", "--others", "--exclude-standard", "-z")
	return []byte(out), err
}

// errExitCode reports the status git exited with, and 0 when err is not an exit
// status at all (git missing, cancelled context, write error), so git's "exit 1
// means no such key / not an ancestor / nothing to report" convention has one
// implementation.
func errExitCode(err error) int {
	var exitErr *exec.ExitError
	if errors.As(err, &exitErr) {
		return exitErr.ExitCode()
	}
	return 0
}

// nulPaths splits NUL-delimited git listings (-z) into distinct non-empty
// sorted paths, untrimmed: quoted, UTF-8 or newline-bearing paths survive.
func nulPaths(listings ...string) []string {
	paths := strings.Split(strings.Join(listings, "\x00"), "\x00")
	paths = slices.DeleteFunc(paths, func(p string) bool { return p == "" })
	slices.Sort(paths)
	return slices.Compact(paths)
}

// scratchIdx is a private index in a scratch directory: the one owner of "no
// command ever opens <repo>/.git/index for writing" (git diff writes the
// refreshed stat cache back even with GIT_OPTIONAL_LOCKS=0).
type scratchIdx struct{ dir string }

// env points git at the scratch index.
func (s scratchIdx) env() []string { return []string{"GIT_INDEX_FILE=" + s.path()} }

func (s scratchIdx) path() string { return filepath.Join(s.dir, "index") }

// withScratchIndex creates a scratch index, calls fn with it, and removes the
// directory when fn returns. seedTree, when set, is the tree OID the index is
// seeded from via read-tree (liveGitDir is then unread); otherwise the index is
// a copy of the live one. The distinction is load-bearing: a landing refusal
// must never depend on a same-second, same-size edit's stat entry, while
// pinning trusts the checkout's own entries.
func withScratchIndex(ctx context.Context, repo, liveGitDir, seedTree string, fn func(scratchIdx) error) error {
	dir, err := os.MkdirTemp("", "checkout-index-")
	if err != nil {
		return fmt.Errorf("checkout %s: %w", repo, err)
	}
	defer os.RemoveAll(dir)
	s := scratchIdx{dir: dir}
	if seedTree != "" {
		// A fresh index seeded with read-tree: no stat cache, so every
		// comparison hashes the worktree files.
		if _, err := gitOut(ctx, repo, s.env(), "read-tree", seedTree); err != nil {
			return fmt.Errorf("checkout %s: %w", repo, err)
		}
		return fn(s)
	}
	// A copy of the live index, stat cache included. A repo with no index
	// keeps a nonexistent path, which git treats as an empty index.
	data, err := os.ReadFile(filepath.Join(liveGitDir, "index"))
	switch {
	case errors.Is(err, os.ErrNotExist):
	case err != nil:
		return fmt.Errorf("checkout %s: %w", repo, err)
	default:
		if err := os.WriteFile(s.path(), data, 0o600); err != nil {
			return fmt.Errorf("checkout %s: %w", repo, err)
		}
	}
	return fn(s)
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
		if errExitCode(err) == 1 {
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
	slices.Sort(names)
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
func checkFilteredPaths(ctx context.Context, repo string, ro *readOnly) error {
	out, err := gitOut(ctx, repo, ro.env, slices.Concat(ro.fa, []string{"ls-files", "-z"})...)
	if err != nil {
		return fmt.Errorf("checkout %s: %w", repo, err)
	}
	ca := ro.git(ctx, repo, "check-attr", "--stdin", "-z", "filter")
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
		if _, ok := ro.drivers[f[i+2]]; ok {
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
		return fmt.Errorf("checkout %s: %w: %w", repo, err, ErrNotWorkTree)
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

// readOnly is an open read-only git session: the filter overrides every later
// git call carries, the configured drivers, the verified HEAD, and the
// scratch-index env git calls run against. withReadOnly hands it to a callback
// rather than returning it, so no caller can outlive the scratch directory.
type readOnly struct {
	fa      []string
	drivers map[string]filterDriver
	head    string
	env     []string
}

// git runs one read-only git command on repo with the session's filter
// overrides in argv, which keeps a repo-configured clean/process program from
// running even if attributes changed since the session opened.
func (ro *readOnly) git(ctx context.Context, repo string, args ...string) *exec.Cmd {
	return gitCmd(ctx, repo, ro.env, slices.Concat(ro.fa, args)...)
}

// withReadOnly opens a read-only git session on repo and calls fn with it: the
// filter overrides go in argv (never the environment), the git directory and
// HEAD are resolved in one batched rev-parse, and the index is cloned to a
// scratch file so no diff writes the repo's index. A non-repo or an unborn HEAD
// fails as ErrNotWorkTree. seedTree chooses the scratch index's seed.
func withReadOnly(ctx context.Context, repo, seedTree string, fn func(ro *readOnly) error) error {
	ctx = withHookIsolation(ctx, repo)
	fa, drivers, err := filterArgs(ctx, repo)
	if err != nil {
		return err
	}
	// One rev-parse for the git dir and HEAD, carrying the filter overrides
	// in argv: an unborn HEAD still fails as ErrNotWorkTree. rev-parse prints
	// immediate flags during its scan and a verified rev after it, so the git
	// dir line comes first.
	rev, err := gitOut(ctx, repo, nil, slices.Concat(fa, []string{"rev-parse", "--absolute-git-dir", "--verify", "HEAD"})...)
	if err != nil {
		return notWorkTree(repo, err)
	}
	gitDir, head, ok := splitRevParse(rev)
	if !ok {
		return fmt.Errorf("checkout %s: unexpected rev-parse output %q", repo, rev)
	}
	return withScratchIndex(ctx, repo, gitDir, seedTree, func(s scratchIdx) error {
		return fn(&readOnly{fa: fa, drivers: drivers, head: head, env: s.env()})
	})
}

// Read pins the checkout at repo: it never writes to the repo, never runs
// configured programs (external diff, textconv, fsmonitor, clean/process
// filters, hooks), and refuses tracked paths using a configured driver.
func Read(ctx context.Context, repo string) (Pin, error) {
	ctx = withHookIsolation(ctx, repo)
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
	var pin Pin
	err = withReadOnly(ctx, repo, "", func(ro *readOnly) error {
		if len(ro.drivers) > 0 {
			if err := checkFilteredPaths(ctx, repo, ro); err != nil {
				return err
			}
		}
		pin.Head = ro.head
		h := sha256.New()
		// The diff streams straight into the hash; it is never buffered whole.
		cmd := ro.git(ctx, repo, "diff", "--binary", "--no-ext-diff", "--no-textconv", "--no-color", "HEAD")
		cmd.Stdout = h
		var errBuf bytes.Buffer
		cmd.Stderr = &errBuf
		if err := cmd.Run(); err != nil {
			return fmt.Errorf("checkout %s: git diff: %w: %s", repo, err, strings.TrimSpace(errBuf.String()))
		}
		out, err := gitOut(ctx, repo, ro.env, slices.Concat(ro.fa, []string{"ls-files", "--others", "--exclude-standard", "-z"})...)
		if err != nil {
			return fmt.Errorf("checkout %s: %w", repo, err)
		}
		for _, p := range nulPaths(out) {
			h.Write([]byte(p))
			h.Write([]byte{0})
			sum, err := entryHash(filepath.Join(repo, filepath.FromSlash(p)))
			if err != nil {
				return fmt.Errorf("checkout %s: %w", repo, err)
			}
			h.Write([]byte(sum))
			h.Write([]byte{0})
		}
		pin.Changes = hex.EncodeToString(h.Sum(nil))
		return nil
	})
	if err != nil {
		return Pin{}, err
	}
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
	ctx = withHookIsolation(ctx, repo)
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
	ctx = withHookIsolation(ctx, repo)
	return withReadOnly(ctx, repo, "", func(ro *readOnly) error {
		// Staged: scratch index vs HEAD. Unstaged: worktree vs scratch index.
		for _, args := range [][]string{
			{"diff", "--cached", "--no-ext-diff", "--no-textconv", "--quiet", "HEAD", "--"},
			{"diff", "--no-ext-diff", "--no-textconv", "--quiet", "--"},
		} {
			cmd := ro.git(ctx, repo, args...)
			var errBuf bytes.Buffer
			cmd.Stderr = &errBuf
			err := cmd.Run()
			switch errExitCode(err) {
			case 0:
				if err == nil {
					continue
				}
				// Not a status: git never ran (missing binary, cancelled ctx).
				return fmt.Errorf("checkout %s: git %s: %w: %s", repo, strings.Join(args, " "), err, strings.TrimSpace(errBuf.String()))
			case 1:
				return fmt.Errorf("checkout %s: tracked files have uncommitted changes; commit or stash them before a run with implement() calls", repo)
			default:
				return fmt.Errorf("checkout %s: git %s: %w: %s", repo, strings.Join(args, " "), err, strings.TrimSpace(errBuf.String()))
			}
		}
		return nil
	})
}

// DiffTracked returns the tracked diff of repo's worktree against base, read-only.
func DiffTracked(ctx context.Context, repo, base string) ([]byte, error) {
	ctx = withHookIsolation(ctx, repo)
	return diffTracked(ctx, repo, base, nil)
}

// diffTracked returns the tracked diff of repo's worktree against base,
// read-only, with extra environment entries appended (an alternate object
// directory for a base the repo's own object database no longer holds).
func diffTracked(ctx context.Context, repo, base string, extra []string) ([]byte, error) {
	var out []byte
	err := withReadOnly(ctx, repo, "", func(ro *readOnly) error {
		cmd := gitCmd(ctx, repo, slices.Concat(ro.env, extra),
			slices.Concat(ro.fa, []string{"diff", "--no-ext-diff", "--no-textconv", "--no-color", base, "--"})...)
		var stdout, errBuf bytes.Buffer
		cmd.Stdout, cmd.Stderr = &stdout, &errBuf
		if err := cmd.Run(); err != nil {
			return fmt.Errorf("checkout %s: git diff: %w: %s", repo, err, strings.TrimSpace(errBuf.String()))
		}
		out = stdout.Bytes()
		return nil
	})
	if err != nil {
		return nil, err
	}
	return out, nil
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
	if dir == "" {
		return nil, nil
	}
	ctx = withHookIsolation(ctx, dir)
	return listChangedFiles(ctx, dir, baseSHA, "")
}

// listChangedFiles is the one listing owner for ChangedFiles and
// LandChangedFiles: tracked differences against baseSHA plus untracked files,
// deduplicated and sorted. The two entrypoints differ only in the scratch
// index seed they pass — a clone of the live index, or a fresh index
// initialized from baseSHA — and that difference is load-bearing:
// LandChangedFiles must not trust a same-second, same-size edit's stat entry,
// because a landing refusal may never depend on that race.
func listChangedFiles(ctx context.Context, dir, baseSHA, seedTree string) ([]string, error) {
	var out []string
	err := withReadOnly(ctx, dir, seedTree, func(ro *readOnly) error {
		diff, err := gitOut(ctx, dir, ro.env, slices.Concat(ro.fa, []string{"diff", "--name-only", "-z", "--no-ext-diff", "--no-textconv", "--no-renames", baseSHA, "--"})...)
		if err != nil {
			return err
		}
		others, err := gitOut(ctx, dir, ro.env, slices.Concat(ro.fa, []string{"ls-files", "--others", "--exclude-standard", "-z"})...)
		if err != nil {
			return err
		}
		out = nulPaths(diff, others)
		return nil
	})
	if err != nil {
		return nil, err
	}
	return out, nil
}
