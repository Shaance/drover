package checkout

import (
	"context"
	"errors"
	"os"
	"path/filepath"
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

// TestGitIsolationArgsCoverEveryHookEvent: git's config-driven hook system
// accepts an unknown event name silently (probed), so the isolation argv can
// name every event git documents. A missing event would be a silent gap, and
// this test pins the list against git githooks(5).
func TestGitIsolationArgsCoverEveryHookEvent(t *testing.T) {
	t.Parallel()

	want := []string{
		"applypatch-msg", "commit-msg", "fsmonitor-watchman",
		"p4-changelist", "p4-post-changelist", "p4-pre-submit", "p4-prepare-changelist",
		"post-applypatch", "post-checkout", "post-commit", "post-index-change",
		"post-merge", "post-receive", "post-rewrite", "post-update",
		"pre-applypatch", "pre-auto-gc", "pre-commit", "pre-merge-commit",
		"pre-push", "pre-rebase", "pre-receive", "prepare-commit-msg",
		"proc-receive", "push-to-checkout", "reference-transaction",
		"sendemail-validate", "update",
	}
	argv := strings.Join(gitIsolationArgs, " ")
	for _, ev := range want {
		if !strings.Contains(argv, "-c hook."+ev+".enabled=false") {
			t.Errorf("gitIsolationArgs is missing the %s hook event: %q", ev, argv)
		}
	}
	// The traditional hooks directory is disabled too, and literal pathspecs
	// are on for every command in the package.
	for _, flag := range []string{"-c core.hooksPath=/dev/null", "-c core.fsmonitor=false", "--literal-pathspecs"} {
		if !strings.Contains(argv, flag) {
			t.Errorf("gitIsolationArgs is missing %q: %q", flag, argv)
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
