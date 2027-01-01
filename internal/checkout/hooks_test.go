package checkout

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"
)

// TestGitCmdRunsNoConfiguredHooks is the D-1 regression test: a repo-configured
// named hook (`hook.<name>.command` plus `hook.<name>.event`, git 2.42+) for
// post-index-change must never run, whatever git command reads the checkout.
//
// The two ways to suppress it are NOT interchangeable, and only one of them
// was in place before D-1 was fixed: core.hooksPath=/dev/null disables the
// traditional .git/hooks scripts and does not touch a named hook, so a
// `git diff` that refreshes the stat cache fired the hook and ran an
// untrusted repo's program during a read-only pin. hook.<event>.enabled=false
// is what stops it.
func TestGitCmdRunsNoConfiguredHooks(t *testing.T) {
	t.Parallel()

	repo := newRepo(t)
	marker := filepath.Join(t.TempDir(), "hook-fired")
	hook := filepath.Join(t.TempDir(), "hook.sh")
	writeFile(t, hook, "#!/bin/sh\ntouch '"+marker+"'\n")
	if err := os.Chmod(hook, 0o755); err != nil {
		t.Fatal(err)
	}
	// A named hook on the event a read-only pin's `git diff` fires when it
	// refreshes the stat cache.
	git(t, repo, "config", "hook.drover-probe.command", hook)
	git(t, repo, "config", "--add", "hook.drover-probe.event", "post-index-change")
	// A traditional script for the same event, so both hook systems are
	// covered by the one marker.
	script := "#!/bin/sh\ntouch '" + marker + "'\n"
	if err := os.WriteFile(filepath.Join(repo, ".git", "hooks", "post-index-change"), []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}

	// Dirty the stat cache the way read-only inspection must still notice:
	// the tracked file's content is unchanged, only its stat is stale.
	stale := filepath.Join(repo, "tracked.txt")
	writeFile(t, stale, "hello\n")
	if err := os.Chtimes(stale, testStatTime, testStatTime); err != nil {
		t.Fatal(err)
	}
	// The hook fires on this very shape if the isolation is wrong: probed on
	// git 2.56.1, `git -c core.fsmonitor=false diff --binary HEAD` on a
	// stat-dirty file runs a repo-configured post-index-change hook.
	for _, run := range []struct {
		name string
		call func() error
	}{
		{"Read", func() error { _, err := Read(context.Background(), repo); return err }},
		{"RequireCleanTracked", func() error { return RequireCleanTracked(context.Background(), repo) }},
		{"ChangedFiles", func() error {
			_, err := ChangedFiles(context.Background(), repo, "HEAD")
			return err
		}},
		{"DiffTracked", func() error {
			_, err := DiffTracked(context.Background(), repo, "HEAD")
			return err
		}},
		{"SnapshotWorkingTree", func() error {
			head, err := HeadRev(context.Background(), repo)
			if err != nil {
				return err
			}
			_, err = SnapshotWorkingTree(context.Background(), repo, head)
			return err
		}},
	} {
		switch err := run.call(); {
		case err == nil:
		case errors.Is(err, ErrNotWorkTree):
			t.Fatalf("%s: unexpected ErrNotWorkTree: %v", run.name, err)
		default:
			t.Fatalf("%s: %v", run.name, err)
		}
		if _, err := os.Stat(marker); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("repo-configured post-index-change hook ran during %s (%s exists)", run.name, marker)
		}
	}
}

// TestGitCmdCarriesIsolationArgs: git's config-driven hook system accepts an
// unknown event name silently (probed), so the isolation argv names every event
// git documents and names the traditional hooks directory and the pathspec mode
// too. It asserts the argv of the command gitCmd actually builds, not the
// constant it builds it from, so removing a flag from the builder cannot leave
// this test passing.
func TestGitCmdCarriesIsolationArgs(t *testing.T) {
	t.Parallel()

	want := []string{
		"-c", "core.fsmonitor=false",
		"-c", "core.hooksPath=/dev/null",
		"--literal-pathspecs",
	}
	for _, ev := range []string{
		"applypatch-msg", "commit-msg", "fsmonitor-watchman",
		"p4-changelist", "p4-post-changelist", "p4-pre-submit", "p4-prepare-changelist",
		"post-applypatch", "post-checkout", "post-commit", "post-index-change",
		"post-merge", "post-receive", "post-rewrite", "post-update",
		"pre-applypatch", "pre-auto-gc", "pre-commit", "pre-merge-commit",
		"pre-push", "pre-rebase", "pre-receive", "prepare-commit-msg",
		"proc-receive", "push-to-checkout", "reference-transaction",
		"sendemail-validate", "update",
	} {
		want = append(want, "-c", "hook."+ev+".enabled=false")
	}
	argv := gitCmd(context.Background(), "/repo", nil, "status").Args
	if !hasSubslice(argv, want) {
		t.Errorf("gitCmd argv is missing the isolation flags\n got %q\nwant %q", argv, want)
	}
	if last := argv[len(argv)-1]; last != "status" {
		t.Errorf("gitCmd argv = %q, want the caller's own args last", argv)
	}
}

// TestGitCmdCarriesNamedHookDisables: Apple Git 2.54 (the git the tests and the
// developer machines run) does not honor hook.<event>.enabled=false. Probed
// with a configured [hook "mine"] post-index-change hook: `git add` under all
// 28 event-level disables still ran the hook, and only
// hook.<name>.enabled=false with the hook's own name stopped it. The disable
// travels as GIT_CONFIG_COUNT, not -c, because -c splits its argument at the
// first '=' and so cannot name a hook called `a=b` (probed: that hook kept
// running under `-c hook.a=b.enabled=false`).
func TestGitCmdCarriesNamedHookDisables(t *testing.T) {
	t.Parallel()

	repo := newRepo(t)
	// A plain name, a name containing '=', and the empty name: all three are
	// legal and none may be dropped.
	for _, cfg := range [][2]string{
		{"hook.alpha.command", "/bin/false"},
		{"hook.a=b.command", "/bin/false"},
		{"hook..command", "/bin/false"},
	} {
		git(t, repo, "config", cfg[0], cfg[1])
	}
	git(t, repo, "config", "--add", "hook.alpha.event", "post-index-change")
	git(t, repo, "config", "--add", "hook.a=b.event", "post-index-change")
	git(t, repo, "config", "--add", "hook..event", "post-index-change")
	// A key that is not a friendly-name: git's keyless hook.jobs.
	git(t, repo, "config", "hook.jobs", "1")

	env := gitCmd(withHookIsolation(context.Background(), repo), repo, nil, "status").Env
	count := envValue(env, "GIT_CONFIG_COUNT")
	if count == "" {
		t.Fatalf("withHookIsolation set no GIT_CONFIG_COUNT; config entries: %v", configEntries(env))
	}
	keys := map[string]string{}
	for i := range 20 {
		k, v := envValue(env, "GIT_CONFIG_KEY_"+strconv.Itoa(i)), envValue(env, "GIT_CONFIG_VALUE_"+strconv.Itoa(i))
		if k == "" {
			break
		}
		keys[k] = v
	}
	for _, want := range []string{"hook.alpha.enabled", "hook.a=b.enabled", "hook..enabled"} {
		if v, ok := keys[want]; !ok || v != "false" {
			t.Errorf("withHookIsolation env is missing %s=false (got %q); config entries: %v", want, v, configEntries(env))
		}
	}
	if _, ok := keys["hook.jobs.enabled"]; ok {
		t.Errorf("withHookIsolation treated hook.jobs as a named hook: %v", configEntries(env))
	}
	if strconv.Itoa(len(keys)) != count {
		t.Errorf("GIT_CONFIG_COUNT = %q but %d key/value pairs were set", count, len(keys))
	}
	// A repo configuring no named hook counts nothing: gitIsolationArgs's 28
	// event disables are on the argv, not in the env.
	plain := newRepo(t)
	if env := gitCmd(withHookIsolation(context.Background(), plain), plain, nil, "status").Env; envValue(env, "GIT_CONFIG_COUNT") != "" {
		t.Errorf("withHookIsolation set GIT_CONFIG_COUNT for a repo configuring no hook: %v", configEntries(env))
	}
}

// configEntries returns the git config entries of an environment, for a
// readable failure instead of dumping the whole inherited environment.
func configEntries(env []string) []string {
	var out []string
	for _, kv := range env {
		if strings.HasPrefix(kv, "GIT_CONFIG_") {
			out = append(out, kv)
		}
	}
	return out
}

// envValue returns the value of key in an environment slice, or "".
func envValue(env []string, key string) string {
	for _, kv := range env {
		if k, v, ok := strings.Cut(kv, "="); ok && k == key {
			return v
		}
	}
	return ""
}

// TestWithHookIsolationReReadsPerRepo: the named-hook disables belong to the
// repo that configured them, so a context already carrying one repo's disables
// must give a different repo a fresh read rather than that repo's names — and
// the names already in the session's argv must not read as new hook names.
func TestWithHookIsolationReReadsPerRepo(t *testing.T) {
	t.Parallel()

	alpha := newRepo(t)
	git(t, alpha, "config", "hook.onlyalpha.command", "/bin/false")
	git(t, alpha, "config", "--add", "hook.onlyalpha.event", "post-index-change")
	beta := newRepo(t)
	git(t, beta, "config", "hook.onlybeta.command", "/bin/false")
	git(t, beta, "config", "--add", "hook.onlybeta.event", "post-index-change")

	fromAlpha := withHookIsolation(context.Background(), alpha)
	env := gitCmd(withHookIsolation(fromAlpha, beta), beta, nil, "status").Env
	if envValue(env, "GIT_CONFIG_KEY_0") != "hook.onlybeta.enabled" {
		t.Errorf("beta's config entries = %v, want its own hook.onlybeta.enabled", configEntries(env))
	}
	if slices.ContainsFunc(env, func(kv string) bool { return strings.Contains(kv, "onlyalpha") }) {
		t.Errorf("beta's config entries carry alpha's named-hook disable: %v", configEntries(env))
	}
	// The same repo reuses the session instead of reading its config again.
	if again := withHookIsolation(fromAlpha, alpha); again != fromAlpha {
		t.Error("withHookIsolation re-opened a session on the same repo")
	}
}

// TestNamedHookIsNeutralizedOnThisGit: the same claim end to end on the git
// binary the tests run, which on macOS is Apple Git 2.54 — the version that
// ignores hook.<event>.enabled=false. Each subcase configures one named
// post-index-change hook and asserts the marker it writes is never created
// during a read-only pin. The names include `a=b` and the empty name, which
// `-c hook.<name>.enabled=false` cannot express (git splits -c at '='), and
// `hook.`-prefixed config keys must survive that.
func TestNamedHookIsNeutralizedOnThisGit(t *testing.T) {
	t.Parallel()

	for _, name := range []string{"drover-probe", "a=b", ""} {
		t.Run(fmt.Sprintf("name=%q", name), func(t *testing.T) {
			t.Parallel()

			repo := newRepo(t)
			marker := filepath.Join(t.TempDir(), "named-hook-fired")
			hook := filepath.Join(t.TempDir(), "hook.sh")
			writeFile(t, hook, "#!/bin/sh\ntouch '"+marker+"'\n")
			if err := os.Chmod(hook, 0o755); err != nil {
				t.Fatal(err)
			}
			git(t, repo, "config", "hook."+name+".command", hook)
			git(t, repo, "config", "--add", "hook."+name+".event", "post-index-change")
			// Stat-dirty the tracked file: `git diff` then refreshes the
			// index, which is what fires post-index-change.
			stale := filepath.Join(repo, "tracked.txt")
			writeFile(t, stale, "hello\n")
			if err := os.Chtimes(stale, testStatTime, testStatTime); err != nil {
				t.Fatal(err)
			}
			if _, err := Read(context.Background(), repo); err != nil {
				t.Fatalf("Read: %v", err)
			}
			if _, err := os.Stat(marker); !errors.Is(err, os.ErrNotExist) {
				t.Fatal("named post-index-change hook ran during Read")
			}
			checkHookListAnswersNo(t, repo)
		})
	}
}

// checkHookListAnswersNo asks git — /usr/bin/git when present, since it is the
// older git on macOS — which hooks it would still run for post-index-change
// under the command gitCmd builds, env included. It is supplementary: the
// marker assertion above is the real one, so a git without `git hook list`
// skips this rather than failing.
func checkHookListAnswersNo(t *testing.T, repo string) {
	t.Helper()
	gitBin := "git"
	if _, err := os.Stat("/usr/bin/git"); err == nil {
		gitBin = "/usr/bin/git"
	}
	built := gitCmd(withHookIsolation(context.Background(), repo), repo, nil, "hook", "list", "post-index-change")
	probe := exec.Command(gitBin, built.Args[1:]...)
	probe.Env = built.Env
	out, err := probe.CombinedOutput()
	if err != nil {
		if strings.Contains(string(out), "is not a git command") || strings.Contains(string(out), "unknown subcommand") {
			t.Skipf("%s has no `git hook list`: %v", gitBin, err)
		}
		t.Fatalf("%s hook list: %v\n%s", gitBin, err, out)
	}
	// hook list prints a status column for a hook it will not run: probed,
	// "disabled\t<name>" when the name is disabled and "event-disabled\t<name>"
	// when the event is, and a bare "<name>" for one it would run. A row's
	// name may be empty (`[hook ""]`), so only the trailing newline is
	// stripped: TrimSpace would eat the tab that ends a disabled empty name.
	//
	// On Apple Git 2.54 the event-level disable alone leaves a bare name,
	// which is exactly the gap the named disables close.
	for _, line := range strings.Split(strings.TrimSuffix(string(out), "\n"), "\n") {
		if line != "" && !strings.Contains(line, "\t") {
			t.Errorf("%s would still run hook %q for post-index-change: %q", gitBin, line, out)
		}
	}
}

// testStatTime is an old, unambiguous modification time: a stat cache holding
// it no longer matches the file's real stat, so an index-reading git command
// has to refresh the index — which is exactly when post-index-change fires.
var testStatTime = mustTime("2001-02-03T04:05:06Z")

// mustTime parses an RFC 3339 timestamp or fails the test binary.
func mustTime(s string) time.Time {
	t, err := time.Parse(time.RFC3339, s)
	if err != nil {
		panic(err)
	}
	return t
}
