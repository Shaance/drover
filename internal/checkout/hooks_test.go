package checkout

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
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
// -c hook.mine.enabled=false stopped it. withHookIsolation therefore spells out
// a disable per named hook the repo configures.
func TestGitCmdCarriesNamedHookDisables(t *testing.T) {
	t.Parallel()

	repo := newRepo(t)
	git(t, repo, "config", "hook.alpha.command", "/bin/false")
	git(t, repo, "config", "--add", "hook.alpha.event", "post-index-change")
	git(t, repo, "config", "hook.zeta.command", "/bin/false")
	git(t, repo, "config", "--add", "hook.zeta.event", "post-checkout")
	// Keys that are not friendly-names: the keyless hook.jobs and an
	// event-level enable are covered by gitIsolationArgs, not by name.
	git(t, repo, "config", "hook.jobs", "1")

	argv := gitCmd(withHookIsolation(context.Background(), repo), repo, nil, "status").Args
	for _, name := range []string{"alpha", "zeta"} {
		if !hasSubslice(argv, []string{"-c", "hook." + name + ".enabled=false"}) {
			t.Errorf("withHookIsolation argv is missing the %s disable: %q", name, argv)
		}
	}
	if hasSubslice(argv, []string{"-c", "hook.jobs.enabled=false"}) {
		t.Errorf("withHookIsolation treated hook.jobs as a named hook: %q", argv)
	}
	// A repo configuring no named hook carries no name disable: the event
	// disables gitIsolationArgs always adds are the only hook.* args left.
	plain := newRepo(t)
	argv = gitCmd(withHookIsolation(context.Background(), plain), plain, nil, "status").Args
	for _, a := range argv {
		name, ok := strings.CutPrefix(a, "hook.")
		if !ok {
			continue
		}
		if name = strings.TrimSuffix(name, ".enabled=false"); name != a && !slices.Contains(gitHookEvents, name) {
			t.Errorf("withHookIsolation invented hook name %q for a repo configuring none: %q", name, argv)
		}
	}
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
	argv := gitCmd(withHookIsolation(fromAlpha, beta), beta, nil, "status").Args
	if hasSubslice(argv, []string{"-c", "hook.onlyalpha.enabled=false"}) {
		t.Errorf("beta's argv carries alpha's named-hook disable: %q", argv)
	}
	if !hasSubslice(argv, []string{"-c", "hook.onlybeta.enabled=false"}) {
		t.Errorf("beta's argv is missing its own named-hook disable: %q", argv)
	}
	// The same repo reuses the session instead of reading its config again.
	if again := withHookIsolation(fromAlpha, alpha); again != fromAlpha {
		t.Error("withHookIsolation re-opened a session on the same repo")
	}
}

// TestNamedHookIsNeutralizedOnThisGit: the same claim end to end on the git
// binary the tests run, which on macOS is Apple Git 2.54 — the version that
// ignores hook.<event>.enabled=false. A configured [hook "mine"]
// post-index-change hook must not fire during a read-only pin, and /usr/bin/git
// (when present) is asked what it would still run.
func TestNamedHookIsNeutralizedOnThisGit(t *testing.T) {
	t.Parallel()

	repo := newRepo(t)
	marker := filepath.Join(t.TempDir(), "named-hook-fired")
	hook := filepath.Join(t.TempDir(), "hook.sh")
	writeFile(t, hook, "#!/bin/sh\ntouch '"+marker+"'\n")
	if err := os.Chmod(hook, 0o755); err != nil {
		t.Fatal(err)
	}
	git(t, repo, "config", "hook.drover-probe.command", hook)
	git(t, repo, "config", "--add", "hook.drover-probe.event", "post-index-change")
	// Stat-dirty the tracked file: `git diff` then refreshes the index, which
	// is what fires post-index-change.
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

	// /usr/bin/git is a second, older git on macOS: ask it which hooks it
	// would still run under the argv gitCmd builds. An empty list is the
	// postcondition the event-level disable cannot give on 2.54.
	apple := "/usr/bin/git"
	if _, err := os.Stat(apple); err != nil {
		t.Skipf("no %s on this host: %v", apple, err)
	}
	argv := gitCmd(withHookIsolation(context.Background(), repo), repo, nil, "hook", "list", "post-index-change").Args
	argv[0] = apple
	cmd := exec.Command(argv[0], argv[1:]...)
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("%s hook list: %v\n%s", apple, err, out)
	}
	// hook list prints a status column for a hook it will not run: probed,
	// "disabled\t<name>" when the name is disabled and "event-disabled\t<name>"
	// when the event is, and a bare "<name>" for one it would run. On Apple
	// Git 2.54 the event-level disable alone leaves a bare "mine", which is
	// exactly the gap the named disables close.
	for _, line := range strings.Split(strings.TrimSpace(string(out)), "\n") {
		if line != "" && !strings.Contains(line, "\t") {
			t.Errorf("%s would still run hook %q for post-index-change: %q", apple, line, out)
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
