package checkout

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/Shaance/drover/internal/herdertest"
)

// TestMain strips every ambient GIT_* variable and pins a clean git
// environment (temporary HOME, global and system config disabled) once for
// the whole test process, so parallel tests never mutate process-wide state
// and production gitCmd's os.Environ() reads a clean environment.
func TestMain(m *testing.M) {
	home, err := os.MkdirTemp("", "checkout-test-home-")
	if err != nil {
		fmt.Fprintln(os.Stderr, "checkout TestMain:", err)
		os.Exit(1)
	}
	stripGitVars()
	os.Setenv("HOME", home)
	os.Setenv("XDG_CONFIG_HOME", home)
	os.Setenv("GIT_CONFIG_GLOBAL", "/dev/null")
	os.Setenv("GIT_CONFIG_NOSYSTEM", "1")
	code := m.Run()
	_ = os.RemoveAll(home)
	herdertest.RemoveBuildDirs()
	os.Exit(code)
}

// stripGitVars removes every inherited GIT_* override (GIT_DIR,
// GIT_INDEX_FILE, GIT_CONFIG_COUNT, …) so no git command of the process can
// observe the caller's overrides. TestMain runs it once per test process,
// before it pins the clean git config.
func stripGitVars() {
	for _, kv := range os.Environ() {
		key, _, _ := strings.Cut(kv, "=")
		if strings.HasPrefix(key, "GIT_") {
			os.Unsetenv(key)
		}
	}
}

// isolateEnv drops every inherited GIT_* override so a git command cannot
// observe the caller's GIT_DIR, GIT_INDEX_FILE or GIT_CONFIG_COUNT, and pins
// the clean git config for the test. Everything it touches is restored on
// cleanup: TestMain's process-wide pinning must survive for the tests that run
// after this one. It mutates the process environment, so its callers stay
// serial.
func isolateEnv(t *testing.T) {
	t.Helper()
	t.Setenv("GIT_CONFIG_GLOBAL", "/dev/null")
	t.Setenv("GIT_CONFIG_NOSYSTEM", "1")
	for _, kv := range os.Environ() {
		key, _, _ := strings.Cut(kv, "=")
		if !strings.HasPrefix(key, "GIT_") || key == "GIT_CONFIG_GLOBAL" || key == "GIT_CONFIG_NOSYSTEM" {
			continue
		}
		val := os.Getenv(key)
		os.Unsetenv(key)
		t.Cleanup(func() { os.Setenv(key, val) })
	}
}

func git(t *testing.T, dir string, args ...string) string {
	t.Helper()
	cmd := exec.Command("git", append([]string{"-C", dir}, args...)...)
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %s: %v\n%s", strings.Join(args, " "), err, out)
	}
	return string(out)
}

func writeFile(t *testing.T, path, content string) {
	t.Helper()
	if err := os.WriteFile(path, []byte(content), 0644); err != nil {
		t.Fatal(err)
	}
}

// newRepo returns a copy of the boilerplate repository (one committed
// tracked.txt), the checkout suite's common starting point.
func newRepo(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	herdertest.CopyRepo(t, dir, herdertest.RepoTemplate{
		Branch:    "main",
		UserName:  "Test",
		UserEmail: "test@example.com",
		Files:     map[string]string{"tracked.txt": "hello\n"},
	})
	return dir
}

func mustRead(t *testing.T, dir string) Pin {
	t.Helper()
	p, err := Read(context.Background(), dir)
	if err != nil {
		t.Fatalf("Read: %v", err)
	}
	return p
}

// emptySHA256 is the sha256 of the empty stream: the Changes of a clean tree.
const emptySHA256 = "e3b0c44298fc1c149afbf4c8996fb92427ae41e4649b934ca495991b7852b855"

func TestReadPinTracksChanges(t *testing.T) {
	t.Parallel()

	dir := newRepo(t)
	base := mustRead(t, dir)
	if want := strings.TrimSpace(git(t, dir, "rev-parse", "HEAD")); base.Head != want {
		t.Errorf("Head = %q, want %q", base.Head, want)
	}
	if base.Changes != emptySHA256 {
		t.Errorf("clean Changes = %q, want sha256 of the empty stream", base.Changes)
	}

	writeFile(t, filepath.Join(dir, "tracked.txt"), "edited\n")
	if p := mustRead(t, dir); p.Head != base.Head || p.Changes == base.Changes {
		t.Errorf("tracked edit: pin = %+v, want same Head and different Changes", p)
	}
	git(t, dir, "checkout", "--", "tracked.txt")
	if p := mustRead(t, dir); p != base {
		t.Errorf("after restore: pin = %+v, want %+v", p, base)
	}

	writeFile(t, filepath.Join(dir, "new.txt"), "new\n")
	p1 := mustRead(t, dir)
	if p1.Changes == base.Changes {
		t.Error("new untracked file did not change Changes")
	}
	writeFile(t, filepath.Join(dir, "new.txt"), "newer\n")
	if p2 := mustRead(t, dir); p2.Changes == p1.Changes {
		t.Error("edited untracked file did not change Changes")
	}
	if err := os.Remove(filepath.Join(dir, "new.txt")); err != nil {
		t.Fatal(err)
	}
	if p := mustRead(t, dir); p != base {
		t.Errorf("after removing the untracked file: pin = %+v, want %+v", p, base)
	}

	writeFile(t, filepath.Join(dir, ".gitignore"), "*.log\n")
	git(t, dir, "add", ".gitignore")
	git(t, dir, "commit", "-q", "-m", "gitignore")
	ignored := mustRead(t, dir)
	writeFile(t, filepath.Join(dir, "debug.log"), "noise\n")
	if p := mustRead(t, dir); p != ignored {
		t.Errorf("ignored file changed the pin: %+v, want %+v", p, ignored)
	}

	exclude := filepath.Join(dir, ".git", "info", "exclude")
	f, err := os.OpenFile(exclude, os.O_APPEND|os.O_WRONLY, 0)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.WriteString(".vibe-council/\n"); err != nil {
		t.Fatal(err)
	}
	if err := f.Close(); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(dir, ".vibe-council"), 0755); err != nil {
		t.Fatal(err)
	}
	writeFile(t, filepath.Join(dir, ".vibe-council", "note.md"), "note\n")
	if p := mustRead(t, dir); p != ignored {
		t.Errorf("info/exclude'd file changed the pin: %+v, want %+v", p, ignored)
	}
}

func TestReadLeavesIndexUntouched(t *testing.T) {
	t.Parallel()

	dir := newRepo(t)
	// Dirty the cached stat so an index refresh would want to write.
	old := time.Unix(1500000000, 0)
	if err := os.Chtimes(filepath.Join(dir, "tracked.txt"), old, old); err != nil {
		t.Fatal(err)
	}
	index := filepath.Join(dir, ".git", "index")
	before, err := os.ReadFile(index)
	if err != nil {
		t.Fatal(err)
	}
	stBefore, err := os.Stat(index)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := Read(context.Background(), dir); err != nil {
		t.Fatalf("Read: %v", err)
	}
	after, err := os.ReadFile(index)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(before, after) {
		t.Error("Read changed .git/index bytes")
	}
	stAfter, err := os.Stat(index)
	if err != nil {
		t.Fatal(err)
	}
	if !stBefore.ModTime().Equal(stAfter.ModTime()) {
		t.Errorf("Read changed .git/index mtime: %v -> %v", stBefore.ModTime(), stAfter.ModTime())
	}
	if _, err := os.Stat(filepath.Join(dir, ".git", "index.lock")); !errors.Is(err, os.ErrNotExist) {
		t.Error("Read left .git/index.lock behind")
	}
}

func TestReadRunsNoRepoConfiguredPrograms(t *testing.T) {
	t.Parallel()

	dir := newRepo(t)
	scratch := t.TempDir()
	extMarker := filepath.Join(scratch, "ext_marker")
	convMarker := filepath.Join(scratch, "conv_marker")
	ext := filepath.Join(scratch, "ext.sh")
	writeFile(t, ext, "#!/bin/sh\ntouch '"+extMarker+"'\necho ext-output\n")
	conv := filepath.Join(scratch, "conv.sh")
	writeFile(t, conv, "#!/bin/sh\ntouch '"+convMarker+"'\ncat \"$1\"\n")
	for _, s := range []string{ext, conv} {
		if err := os.Chmod(s, 0755); err != nil {
			t.Fatal(err)
		}
	}
	writeFile(t, filepath.Join(dir, "notes.md"), "md\n")
	git(t, dir, "add", "notes.md")
	git(t, dir, "commit", "-q", "-m", "notes")
	writeFile(t, filepath.Join(dir, ".gitattributes"), "*.txt diff=ext\n*.md diff=conv\n")
	git(t, dir, "config", "diff.ext.command", ext)
	git(t, dir, "config", "diff.conv.textconv", conv)
	// Changes that would trigger both drivers if they were allowed to run.
	writeFile(t, filepath.Join(dir, "tracked.txt"), "changed\n")
	writeFile(t, filepath.Join(dir, "notes.md"), "changed md\n")
	if _, err := Read(context.Background(), dir); err != nil {
		t.Fatalf("Read: %v", err)
	}
	for _, m := range []string{extMarker, convMarker} {
		if _, err := os.Stat(m); !errors.Is(err, os.ErrNotExist) {
			t.Errorf("repo-configured program ran: %s exists", m)
		}
	}
}

func TestVerify(t *testing.T) {
	t.Parallel()

	dir := newRepo(t)
	ctx := context.Background()
	pinA := mustRead(t, dir)
	if err := Verify(ctx, dir, pinA); err != nil {
		t.Errorf("Verify on an unchanged checkout: %v", err)
	}

	writeFile(t, filepath.Join(dir, "tracked.txt"), "edit\n")
	assertChanged(t, dir, Verify(ctx, dir, pinA), pinA, "checkout changed: uncommitted changes")

	git(t, dir, "add", "tracked.txt")
	git(t, dir, "commit", "-q", "-m", "second")
	assertChanged(t, dir, Verify(ctx, dir, pinA), pinA, "checkout changed: HEAD")

	writeFile(t, filepath.Join(dir, "tracked.txt"), "third\n")
	assertChanged(t, dir, Verify(ctx, dir, pinA), pinA, "checkout changed: HEAD and uncommitted changes")
}

func assertChanged(t *testing.T, dir string, err error, want Pin, msg string) {
	t.Helper()
	var ce *ChangedError
	if !errors.As(err, &ce) {
		t.Fatalf("err = %v, want *ChangedError", err)
	}
	if ce.Want != want {
		t.Errorf("ChangedError.Want = %+v, want %+v", ce.Want, want)
	}
	if ce.Error() != msg {
		t.Errorf("ChangedError.Error() = %q, want %q", ce.Error(), msg)
	}
	if got := mustRead(t, dir); ce.Got != got {
		t.Errorf("ChangedError.Got = %+v, fresh Read = %+v", ce.Got, got)
	}
}

func TestErrNotWorkTree(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	if _, err := Read(ctx, t.TempDir()); !errors.Is(err, ErrNotWorkTree) {
		t.Errorf("non-repo: err = %v, want ErrNotWorkTree", err)
	}
	empty := t.TempDir()
	git(t, empty, "init", "-q")
	if _, err := Read(ctx, empty); !errors.Is(err, ErrNotWorkTree) {
		t.Errorf("repo without commits: err = %v, want ErrNotWorkTree", err)
	}
	bare := t.TempDir()
	git(t, bare, "init", "-q", "--bare")
	if _, err := Read(ctx, bare); !errors.Is(err, ErrNotWorkTree) {
		t.Errorf("bare repo: err = %v, want ErrNotWorkTree", err)
	}
	if err := Verify(ctx, empty, Pin{}); !errors.Is(err, ErrNotWorkTree) {
		t.Errorf("Verify without commits: err = %v, want ErrNotWorkTree", err)
	}
}

// TestReadNeverRunsConfiguredFilters is the LFS-global case: a required
// driver with a marker-writing clean command, named by no attribute. Read
// must ignore it, run no configured program, and pin the raw content.
func TestReadNeverRunsConfiguredFilters(t *testing.T) {
	t.Parallel()

	dir := newRepo(t)
	scratch := t.TempDir()
	marker := filepath.Join(scratch, "lfs_marker")
	script := filepath.Join(scratch, "lfs.sh")
	writeFile(t, script, "#!/bin/sh\ntouch '"+marker+"'\ncat\n")
	if err := os.Chmod(script, 0755); err != nil {
		t.Fatal(err)
	}
	git(t, dir, "config", "filter.lfs.required", "true")
	git(t, dir, "config", "filter.lfs.clean", script)
	writeFile(t, filepath.Join(dir, "tracked.txt"), "changed\n")
	writeFile(t, filepath.Join(dir, "note.txt"), "n\n")

	pin := mustRead(t, dir)
	want := oracleChanges(t, dir, []struct{ name, hashed string }{{"note.txt", "n\n"}})
	if pin.Changes != want {
		t.Errorf("Changes = %s, independent oracle = %s", pin.Changes, want)
	}
	if _, err := os.Stat(marker); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("configured filter program ran: %s exists", marker)
	}
}

// TestReadFilteredPath covers an applied driver, required or not: Read fails
// with ErrFilteredPath naming the driver and the first filtered path in
// ls-files order, and no configured program runs.
func TestReadFilteredPath(t *testing.T) {
	t.Parallel()

	for _, row := range []struct {
		name     string
		required bool
	}{{"non-required", false}, {"required", true}} {
		t.Run(row.name, func(t *testing.T) {
			t.Parallel()

			dir := newRepo(t)
			// A second tracked path sorting before tracked.txt, to pin which
			// path the error names.
			writeFile(t, filepath.Join(dir, "aaa.txt"), "a\n")
			git(t, dir, "add", "aaa.txt")
			git(t, dir, "commit", "-q", "-m", "aaa")
			scratch := t.TempDir()
			marker := filepath.Join(scratch, "marker")
			script := filepath.Join(scratch, "clean.sh")
			writeFile(t, script, "#!/bin/sh\ntouch '"+marker+"'\ncat\n")
			if err := os.Chmod(script, 0755); err != nil {
				t.Fatal(err)
			}
			writeFile(t, filepath.Join(dir, ".gitattributes"), "*.txt filter=up\n")
			git(t, dir, "config", "filter.up.clean", script)
			if row.required {
				git(t, dir, "config", "filter.up.required", "true")
			}
			writeFile(t, filepath.Join(dir, "tracked.txt"), "changed\n")
			writeFile(t, filepath.Join(dir, "aaa.txt"), "changed a\n")

			_, err := Read(context.Background(), dir)
			if !errors.Is(err, ErrFilteredPath) {
				t.Fatalf("err = %v, want ErrFilteredPath", err)
			}
			if !strings.Contains(err.Error(), `"up"`) || !strings.Contains(err.Error(), `"aaa.txt"`) {
				t.Errorf("error %q does not name the driver and the first path in ls-files order", err)
			}
			if _, err := os.Stat(marker); !errors.Is(err, os.ErrNotExist) {
				t.Errorf("filter program ran: %s exists", marker)
			}
		})
	}
}

func TestReadRequiresWorkTreeRoot(t *testing.T) {
	t.Parallel()

	dir := newRepo(t)
	root := strings.TrimSpace(git(t, dir, "rev-parse", "--show-toplevel"))
	ctx := context.Background()

	// A subdirectory is refused with ErrNotWorkTree naming the root.
	sub := filepath.Join(dir, "sub")
	if err := os.MkdirAll(sub, 0755); err != nil {
		t.Fatal(err)
	}
	_, err := Read(ctx, sub)
	if !errors.Is(err, ErrNotWorkTree) {
		t.Fatalf("Read on a subdirectory: err = %v, want ErrNotWorkTree", err)
	}
	if !strings.Contains(err.Error(), root) {
		t.Errorf("error %q does not name the root %q", err, root)
	}
	want := "checkout " + sub + ": not the work tree root " + root + " (pass --repo " + root + " or run from the root)"
	if err.Error() != want {
		t.Errorf("error = %q, want %q (no generic not-a-work-tree suffix)", err, want)
	}
	pin := mustRead(t, dir)
	if err := Verify(ctx, sub, pin); !errors.Is(err, ErrNotWorkTree) {
		t.Errorf("Verify on a subdirectory: err = %v, want ErrNotWorkTree", err)
	}

	// The root reached through a symlink still reads, with the same pin.
	link := filepath.Join(t.TempDir(), "link")
	if err := os.Symlink(dir, link); err != nil {
		t.Fatal(err)
	}
	viaLink, err := Read(ctx, link)
	if err != nil {
		t.Fatalf("Read through a symlink to the root: %v", err)
	}
	if viaLink != pin {
		t.Errorf("pin through symlink = %+v, want %+v", viaLink, pin)
	}
	if err := Verify(ctx, link, pin); err != nil {
		t.Errorf("Verify through a symlink: %v", err)
	}
}

func TestReadUntrackedDirectories(t *testing.T) {
	t.Parallel()

	dir := newRepo(t)
	base := mustRead(t, dir)

	// An untracked nested repository, listed by ls-files --others as one
	// "nested/" entry.
	nested := filepath.Join(dir, "nested")
	if err := os.MkdirAll(nested, 0755); err != nil {
		t.Fatal(err)
	}
	git(t, nested, "init", "-q")
	git(t, nested, "config", "user.name", "Test")
	git(t, nested, "config", "user.email", "test@example.com")
	writeFile(t, filepath.Join(nested, "inner.txt"), "inner\n")
	git(t, nested, "add", "inner.txt")
	git(t, nested, "commit", "-q", "-m", "nested")
	p1 := mustRead(t, dir)
	if p1 == base {
		t.Error("adding an untracked nested repository did not move the pin")
	}
	if want := oracleChanges(t, dir, []struct{ name, hashed string }{{"nested/", "directory"}}); p1.Changes != want {
		t.Errorf("Changes = %s, independent oracle = %s", p1.Changes, want)
	}

	// An in-repo linked worktree, listed as one "wt/" entry.
	wt := filepath.Join(dir, "wt")
	git(t, dir, "worktree", "add", "-q", "-b", "wtbranch", wt)
	p2 := mustRead(t, dir)
	if p2 == p1 {
		t.Error("adding a linked worktree did not move the pin")
	}
	if want := oracleChanges(t, dir, []struct{ name, hashed string }{{"nested/", "directory"}, {"wt/", "directory"}}); p2.Changes != want {
		t.Errorf("Changes = %s, independent oracle = %s", p2.Changes, want)
	}

	// Edits inside the nested repository do not move the pin: the directory
	// entry is hashed by name only.
	writeFile(t, filepath.Join(nested, "inner.txt"), "edited\n")
	if p3 := mustRead(t, dir); p3 != p2 {
		t.Errorf("edit inside the nested repository moved the pin: %+v vs %+v", p3, p2)
	}

	// Removing both moves the pin back to the base.
	if err := os.RemoveAll(nested); err != nil {
		t.Fatal(err)
	}
	if err := os.RemoveAll(wt); err != nil {
		t.Fatal(err)
	}
	if p4 := mustRead(t, dir); p4 != base {
		t.Errorf("after removing the nested repository and worktree: pin = %+v, want %+v", p4, base)
	}
}

// hasSubslice reports whether sub appears in argv as a contiguous run.
func hasSubslice(argv, sub []string) bool {
	for i := 0; i+len(sub) <= len(argv); i++ {
		if slices.Equal(argv[i:i+len(sub)], sub) {
			return true
		}
	}
	return false
}

// TestReadPassesFilterOverrides puts a git wrapper first on PATH that records
// argv and delegates to the real git, then asserts through Read that the diff
// and ls-files invocations carry the configured drivers' clean/process
// overrides — the guard for the check-to-diff race.
func TestReadPassesFilterOverrides(t *testing.T) {
	isolateEnv(t)
	dir := newRepo(t)
	git(t, dir, "config", "filter.zeta.clean", "cat")
	git(t, dir, "config", "filter.zeta.process", "cat")
	git(t, dir, "config", "filter.alpha.clean", "cat")
	git(t, dir, "config", "filter.alpha.process", "cat")

	real, err := exec.LookPath("git")
	if err != nil {
		t.Fatal(err)
	}
	log := filepath.Join(t.TempDir(), "argv.log")
	wrapper := filepath.Join(t.TempDir(), "git")
	writeFile(t, wrapper, "#!/bin/sh\n{\necho CMD\nfor a in \"$@\"; do printf '%s\\n' \"$a\"; done\n} >> '"+log+"'\nexec '"+real+"' \"$@\"\n")
	if err := os.Chmod(wrapper, 0755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", filepath.Dir(wrapper)+string(os.PathListSeparator)+os.Getenv("PATH"))

	if _, err := Read(context.Background(), dir); err != nil {
		t.Fatalf("Read: %v", err)
	}

	data, err := os.ReadFile(log)
	if err != nil {
		t.Fatal(err)
	}
	var invs [][]string
	for _, ln := range strings.Split(string(data), "\n") {
		if ln == "CMD" {
			invs = append(invs, nil)
			continue
		}
		if ln == "" {
			continue
		}
		invs[len(invs)-1] = append(invs[len(invs)-1], ln)
	}
	want := []string{
		"-c", "filter.alpha.clean=",
		"-c", "filter.alpha.process=",
		"-c", "filter.zeta.clean=",
		"-c", "filter.zeta.process=",
	}
	var diffs, lsfiles int
	for _, argv := range invs {
		switch {
		case slices.Contains(argv, "diff"):
			diffs++
			if !hasSubslice(argv, want) {
				t.Errorf("diff invocation without filter overrides: %q", argv)
			}
		case slices.Contains(argv, "ls-files"):
			lsfiles++
			if !hasSubslice(argv, want) {
				t.Errorf("ls-files invocation without filter overrides: %q", argv)
			}
		}
	}
	if diffs == 0 {
		t.Error("no diff invocation recorded")
	}
	if lsfiles == 0 {
		t.Error("no ls-files invocation recorded")
	}
}

// gitStream runs the literal diff command the pin spec hashes, as an
// independent oracle outside the code under test.
func gitStream(t *testing.T, dir string) []byte {
	t.Helper()
	cmd := exec.Command("git", "-C", dir, "-c", "core.fsmonitor=false",
		"diff", "--binary", "--no-ext-diff", "--no-textconv", "--no-color", "HEAD")
	out, err := cmd.Output()
	if err != nil {
		t.Fatalf("oracle git diff: %v", err)
	}
	return out
}

// oracleChanges hashes the literal git stream plus each entry as
// path, NUL, hex digest, NUL, in sorted order, per the pin spec.
func oracleChanges(t *testing.T, dir string, entries []struct{ name, hashed string }) string {
	t.Helper()
	h := sha256.New()
	h.Write(gitStream(t, dir))
	for _, e := range entries {
		h.Write([]byte(e.name))
		h.Write([]byte{0})
		sum := sha256.Sum256([]byte(e.hashed))
		h.Write([]byte(hex.EncodeToString(sum[:])))
		h.Write([]byte{0})
	}
	return hex.EncodeToString(h.Sum(nil))
}

func TestReadChangesOracle(t *testing.T) {
	t.Parallel()

	dir := newRepo(t)
	// A tracked binary change.
	if err := os.WriteFile(filepath.Join(dir, "blob.bin"), []byte{0x00, 0x01, 0x02, 0x03}, 0644); err != nil {
		t.Fatal(err)
	}
	git(t, dir, "add", "blob.bin")
	git(t, dir, "commit", "-q", "-m", "blob")
	if err := os.WriteFile(filepath.Join(dir, "blob.bin"), []byte{0x00, 0xff, 0xfe, 0x00, 0x41, 0x00}, 0644); err != nil {
		t.Fatal(err)
	}
	// Two untracked files, created in reverse alphabetical order.
	writeFile(t, filepath.Join(dir, "zeta.txt"), "z content\n")
	writeFile(t, filepath.Join(dir, "alpha.txt"), "a content\n")

	pin := mustRead(t, dir)
	want := oracleChanges(t, dir, []struct{ name, hashed string }{
		{"alpha.txt", "a content\n"},
		{"zeta.txt", "z content\n"},
	})
	if pin.Changes != want {
		t.Errorf("Changes = %s, independent oracle = %s", pin.Changes, want)
	}
}

func TestReadUntrackedSymlinks(t *testing.T) {
	t.Parallel()

	dir := newRepo(t)
	// Two untracked targets with identical content.
	writeFile(t, filepath.Join(dir, "real1.txt"), "same\n")
	writeFile(t, filepath.Join(dir, "real2.txt"), "same\n")
	link := filepath.Join(dir, "link")
	if err := os.Symlink("real1.txt", link); err != nil {
		t.Fatal(err)
	}
	p1 := mustRead(t, dir)
	// Retargeting between equal-content files must change the pin: the link
	// text is hashed, not the target's content.
	if err := os.Remove(link); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("real2.txt", link); err != nil {
		t.Fatal(err)
	}
	if p2 := mustRead(t, dir); p2.Changes == p1.Changes {
		t.Error("retargeting a symlink between equal-content files did not change the pin")
	}
	// A dangling link hashes its link text and must not fail the read.
	if err := os.Remove(link); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("missing-target", link); err != nil {
		t.Fatal(err)
	}
	p3, err := Read(context.Background(), dir)
	if err != nil {
		t.Fatalf("Read with a dangling symlink: %v", err)
	}
	want := oracleChanges(t, dir, []struct{ name, hashed string }{
		{"link", "missing-target"},
		{"real1.txt", "same\n"},
		{"real2.txt", "same\n"},
	})
	if p3.Changes != want {
		t.Errorf("Changes = %s, independent oracle = %s", p3.Changes, want)
	}
}

func TestIsolateEnvDropsInheritedGitOverrides(t *testing.T) {
	t.Setenv("GIT_DIR", "/nonexistent")
	t.Setenv("GIT_INDEX_FILE", "/nonexistent-index")
	t.Setenv("GIT_CONFIG_COUNT", "1")
	t.Setenv("GIT_CONFIG_KEY_0", "core.fsmonitor")
	t.Setenv("GIT_CONFIG_VALUE_0", "/bin/false")
	isolateEnv(t)
	for _, key := range []string{"GIT_DIR", "GIT_INDEX_FILE", "GIT_CONFIG_COUNT", "GIT_CONFIG_KEY_0", "GIT_CONFIG_VALUE_0"} {
		if got := os.Getenv(key); got != "" {
			t.Errorf("%s still set to %q after isolateEnv", key, got)
		}
	}
	// TestMain's clean git config must survive isolation: stripping every
	// GIT_* variable would drop it and expose later tests to the machine's
	// system and global gitconfig.
	if got := os.Getenv("GIT_CONFIG_GLOBAL"); got != "/dev/null" {
		t.Errorf("GIT_CONFIG_GLOBAL = %q after isolateEnv, want /dev/null (TestMain's pinning)", got)
	}
	if got := os.Getenv("GIT_CONFIG_NOSYSTEM"); got != "1" {
		t.Errorf("GIT_CONFIG_NOSYSTEM = %q after isolateEnv, want 1 (TestMain's pinning)", got)
	}
	// Every git command, including Read's own, must work with the overrides gone.
	dir := newRepo(t)
	mustRead(t, dir)
}

// TestRequireCleanTracked: a clean checkout passes, a modified or staged
// tracked file is refused, and an untracked file alone is not (the pin
// already counts untracked files; this check guards tracked content only).
func TestRequireCleanTracked(t *testing.T) {
	t.Parallel()

	dir := newRepo(t)
	ctx := context.Background()
	if err := RequireCleanTracked(ctx, dir); err != nil {
		t.Fatalf("clean checkout: %v", err)
	}
	writeFile(t, filepath.Join(dir, "untracked.txt"), "new\n")
	if err := RequireCleanTracked(ctx, dir); err != nil {
		t.Errorf("untracked file alone: %v, want nil (tracked files only)", err)
	}
	writeFile(t, filepath.Join(dir, "tracked.txt"), "changed\n")
	if err := RequireCleanTracked(ctx, dir); err == nil || !strings.Contains(err.Error(), "uncommitted changes") {
		t.Errorf("modified tracked file: err = %v, want an uncommitted-changes refusal", err)
	}
	git(t, dir, "add", "tracked.txt")
	if err := RequireCleanTracked(ctx, dir); err == nil || !strings.Contains(err.Error(), "uncommitted changes") {
		t.Errorf("staged tracked file: err = %v, want an uncommitted-changes refusal", err)
	}
	// A staged modification reverted in the working tree: the worktree matches
	// HEAD again but the index is still dirty, and the check must catch it.
	writeFile(t, filepath.Join(dir, "tracked.txt"), "hello\n")
	if err := RequireCleanTracked(ctx, dir); err == nil || !strings.Contains(err.Error(), "uncommitted changes") {
		t.Errorf("staged-then-reverted tracked file: err = %v, want an uncommitted-changes refusal", err)
	}
	git(t, dir, "restore", "--staged", "tracked.txt")
	if err := RequireCleanTracked(ctx, dir); err != nil {
		t.Errorf("after unstaging: %v", err)
	}
}

// TestRequireCleanTrackedRunsNoConfiguredFilters: like Read, the clean-tracked
// check carries the filter overrides on every git call, so a repo-configured
// clean program never executes — on a clean checkout and on a dirty one alike.
// The driver is applied to the tracked file via .gitattributes, so an
// unoverridden diff would actually run it.
func TestRequireCleanTrackedRunsNoConfiguredFilters(t *testing.T) {
	t.Parallel()

	dir := newRepo(t)
	scratch := t.TempDir()
	marker := filepath.Join(scratch, "filter_marker")
	script := filepath.Join(scratch, "filter.sh")
	writeFile(t, script, "#!/bin/sh\ntouch '"+marker+"'\ncat\n")
	if err := os.Chmod(script, 0755); err != nil {
		t.Fatal(err)
	}
	git(t, dir, "config", "filter.lfs.clean", script)
	writeFile(t, filepath.Join(dir, ".gitattributes"), "*.txt filter=lfs\n")
	ctx := context.Background()
	if err := RequireCleanTracked(ctx, dir); err != nil {
		t.Fatalf("clean checkout: %v", err)
	}
	writeFile(t, filepath.Join(dir, "tracked.txt"), "changed\n")
	if err := RequireCleanTracked(ctx, dir); err == nil || !strings.Contains(err.Error(), "uncommitted changes") {
		t.Fatalf("dirty checkout: err = %v, want an uncommitted-changes refusal", err)
	}
	if _, err := os.Stat(marker); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("configured filter program ran: %s exists", marker)
	}
}

// TestRequireCleanTrackedFilterArgsInArgvNotEnv is the D10 regression test: the
// filter overrides must ride in argv (-c filter.<name>.clean= ...), never in
// the environment, where a bare "-c" entry is malformed and a "filter.*=" entry
// configures nothing. A git wrapper first on PATH records each invocation's
// argv and environment; the shell drops a bare "-c" env entry at startup, so
// the filter.* entries are the leak canary — the bug appended the whole
// override slice to env, so any one of them proves it.
func TestRequireCleanTrackedFilterArgsInArgvNotEnv(t *testing.T) {
	isolateEnv(t)
	dir := newRepo(t)
	git(t, dir, "config", "filter.lfs.clean", "cat")
	git(t, dir, "config", "filter.lfs.process", "cat")

	real, err := exec.LookPath("git")
	if err != nil {
		t.Fatal(err)
	}
	log := filepath.Join(t.TempDir(), "argv-env.log")
	wrapper := filepath.Join(t.TempDir(), "git")
	writeFile(t, wrapper, "#!/bin/sh\n{\necho CMD\nfor a in \"$@\"; do printf 'A:%s\\n' \"$a\"; done\n/usr/bin/printenv | while IFS= read -r l; do printf 'P:%s\\n' \"$l\"; done\necho END\n} >> '"+log+"'\nexec '"+real+"' \"$@\"\n")
	if err := os.Chmod(wrapper, 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", filepath.Dir(wrapper)+string(os.PathListSeparator)+os.Getenv("PATH"))

	if err := RequireCleanTracked(context.Background(), dir); err != nil {
		t.Fatalf("RequireCleanTracked: %v", err)
	}

	data, err := os.ReadFile(log)
	if err != nil {
		t.Fatal(err)
	}
	type invocation struct {
		argv, env []string
	}
	var invs []invocation
	for _, ln := range strings.Split(string(data), "\n") {
		switch {
		case ln == "CMD":
			invs = append(invs, invocation{})
		case ln == "END" || ln == "":
		case strings.HasPrefix(ln, "A:"):
			invs[len(invs)-1].argv = append(invs[len(invs)-1].argv, ln[2:])
		case strings.HasPrefix(ln, "P:"):
			invs[len(invs)-1].env = append(invs[len(invs)-1].env, ln[2:])
		}
	}
	want := []string{"-c", "filter.lfs.clean=", "-c", "filter.lfs.process="}
	var revParse, diffs int
	for _, inv := range invs {
		for _, e := range inv.env {
			if strings.HasPrefix(e, "filter.") {
				t.Errorf("filter override leaked into the environment of git %v: %q", inv.argv, e)
			}
		}
		switch {
		case slices.Contains(inv.argv, "rev-parse"):
			revParse++
		case slices.Contains(inv.argv, "diff"):
			diffs++
		default:
			continue // the config enumeration call carries no overrides by design
		}
		if !hasSubslice(inv.argv, want) {
			t.Errorf("git %v carries no filter overrides in argv", inv.argv)
		}
	}
	if revParse == 0 || diffs == 0 {
		t.Errorf("saw %d rev-parse and %d diff invocations, want at least one of each", revParse, diffs)
	}
}

// TestReadSeparateGitDirWithNewline is the F3 regression test: a checkout
// whose separate git directory path embeds a newline must still pin. The
// batched rev-parse output is split at the last newline after stripping only
// the single trailing one, so the directory bytes survive intact; splitting
// on every newline rejects the repo as unexpected output.
func TestReadSeparateGitDirWithNewline(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	gitDir := filepath.Join(t.TempDir(), "sep\ngitdir")
	git(t, dir, "init", "-q", "-b", "main", "--separate-git-dir", gitDir)
	git(t, dir, "config", "user.name", "Test")
	git(t, dir, "config", "user.email", "test@example.com")
	writeFile(t, filepath.Join(dir, "tracked.txt"), "hello\n")
	git(t, dir, "add", "tracked.txt")
	git(t, dir, "commit", "-q", "-m", "initial")

	pin := mustRead(t, dir)
	if want := strings.TrimSpace(git(t, dir, "rev-parse", "HEAD")); pin.Head != want {
		t.Errorf("Head = %q, want %q", pin.Head, want)
	}
	if pin.Changes != emptySHA256 {
		t.Errorf("clean Changes = %q, want sha256 of the empty stream", pin.Changes)
	}
	writeFile(t, filepath.Join(dir, "tracked.txt"), "edited\n")
	if p := mustRead(t, dir); p.Head != pin.Head || p.Changes == pin.Changes {
		t.Errorf("tracked edit: pin = %+v, want same Head and different Changes", p)
	}
}

// TestSplitRevParse pins the helper's edge cases: embedded newlines in the
// git directory, a CRLF separator, and output with no separator at all.
func TestSplitRevParse(t *testing.T) {
	t.Parallel()

	cases := []struct {
		out  string
		dir  string
		head string
		ok   bool
	}{
		{"/tmp/repo/.git\n0123456789abcdef\n", "/tmp/repo/.git", "0123456789abcdef", true},
		{"/tmp/sep\ngitdir\n0123456789abcdef\n", "/tmp/sep\ngitdir", "0123456789abcdef", true},
		{"/tmp/repo/.git\r\n0123456789abcdef\r\n", "/tmp/repo/.git", "0123456789abcdef", true},
		{"0123456789abcdef\n", "", "", false},
	}
	for _, c := range cases {
		dir, head, ok := splitRevParse(c.out)
		if dir != c.dir || head != c.head || ok != c.ok {
			t.Errorf("splitRevParse(%q) = %q, %q, %v; want %q, %q, %v", c.out, dir, head, ok, c.dir, c.head, c.ok)
		}
	}
}

// TestChangedFiles lists tracked modifications against the base plus
// untracked files, deduplicated and sorted; an empty dir (no managed
// worktree published) and a clean checkout list nothing.
func TestChangedFiles(t *testing.T) {
	t.Parallel()

	dir := newRepo(t)
	ctx := context.Background()
	base := strings.TrimSpace(git(t, dir, "rev-parse", "HEAD"))

	if got, err := ChangedFiles(ctx, "", base); err != nil || got != nil {
		t.Errorf("empty dir: got %q, %v, want nil, nil", got, err)
	}
	if got, err := ChangedFiles(ctx, dir, base); err != nil || len(got) != 0 {
		t.Errorf("clean checkout: got %q, %v, want no files", got, err)
	}
	writeFile(t, filepath.Join(dir, "tracked.txt"), "changed\n")
	writeFile(t, filepath.Join(dir, "new.txt"), "new\n")
	want := []string{"new.txt", "tracked.txt"}
	if got, err := ChangedFiles(ctx, dir, base); err != nil || !slices.Equal(got, want) {
		t.Errorf("changed checkout: got %q, %v, want %q", got, err, want)
	}
	// A path removed from the index but kept on disk can appear in both
	// listings; it must still come back exactly once, sorted.
	git(t, dir, "rm", "--cached", "-f", "-q", "tracked.txt")
	got, err := ChangedFiles(ctx, dir, base)
	if err != nil {
		t.Fatalf("ChangedFiles: %v", err)
	}
	if !slices.IsSorted(got) {
		t.Errorf("not sorted: %q", got)
	}
	count := 0
	for _, p := range got {
		if p == "tracked.txt" {
			count++
		}
	}
	if count != 1 {
		t.Errorf("tracked.txt listed %d times in %q, want exactly once", count, got)
	}
}

// TestChangedFilesVerbatimNames: the NUL-delimited listings preserve
// filenames byte for byte — interior spaces, quoting-triggering bytes and
// trailing whitespace all survive, where newline-delimited output plus
// trimming corrupted them.
func TestChangedFilesVerbatimNames(t *testing.T) {
	t.Parallel()

	dir := newRepo(t)
	ctx := context.Background()
	base := strings.TrimSpace(git(t, dir, "rev-parse", "HEAD"))
	if err := os.MkdirAll(filepath.Join(dir, "src"), 0755); err != nil {
		t.Fatal(err)
	}
	writeFile(t, filepath.Join(dir, "src", "my file.txt"), "a\n")
	writeFile(t, filepath.Join(dir, "src", "quo\"te.txt"), "b\n")
	writeFile(t, filepath.Join(dir, "src", "trailing "), "c\n")
	writeFile(t, filepath.Join(dir, "tracked.txt"), "changed\n")
	want := []string{"src/my file.txt", "src/quo\"te.txt", "src/trailing ", "tracked.txt"}
	got, err := ChangedFiles(ctx, dir, base)
	if err != nil {
		t.Fatalf("ChangedFiles: %v", err)
	}
	if !slices.Equal(got, want) {
		t.Errorf("changed files = %q, want %q verbatim", got, want)
	}
}

// TestChangedFilesRunsNoConfiguredFilters: like Read, every git call carries
// the filter overrides, so a repo-configured clean program never executes
// even when an attribute applies the driver to a modified tracked file. The
// .gitattributes stays untracked on purpose: git add of an attributes file
// re-hashes the files whose attributes changed, running the driver outside
// the code under test.
func TestChangedFilesRunsNoConfiguredFilters(t *testing.T) {
	t.Parallel()

	dir := newRepo(t)
	scratch := t.TempDir()
	marker := filepath.Join(scratch, "filter_marker")
	script := filepath.Join(scratch, "filter.sh")
	writeFile(t, script, "#!/bin/sh\ntouch '"+marker+"'\ncat\n")
	if err := os.Chmod(script, 0755); err != nil {
		t.Fatal(err)
	}
	git(t, dir, "config", "filter.lfs.clean", script)
	writeFile(t, filepath.Join(dir, ".gitattributes"), "*.txt filter=lfs\n")
	base := strings.TrimSpace(git(t, dir, "rev-parse", "HEAD"))
	writeFile(t, filepath.Join(dir, "tracked.txt"), "changed\n")
	got, err := ChangedFiles(context.Background(), dir, base)
	if err != nil {
		t.Fatalf("ChangedFiles: %v", err)
	}
	want := []string{".gitattributes", "tracked.txt"}
	if !slices.Equal(got, want) {
		t.Errorf("changed files = %q, want %q", got, want)
	}
	if _, err := os.Stat(marker); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("configured filter program ran: %s exists", marker)
	}
}

// TestChangedFilesLeavesIndexUntouched: the listings run against a scratch
// index, so a stat-cache refresh never writes the repo's index.
func TestChangedFilesLeavesIndexUntouched(t *testing.T) {
	t.Parallel()

	dir := newRepo(t)
	// Dirty the cached stat so an index refresh would want to write.
	old := time.Unix(1500000000, 0)
	if err := os.Chtimes(filepath.Join(dir, "tracked.txt"), old, old); err != nil {
		t.Fatal(err)
	}
	index := filepath.Join(dir, ".git", "index")
	before, err := os.ReadFile(index)
	if err != nil {
		t.Fatal(err)
	}
	base := strings.TrimSpace(git(t, dir, "rev-parse", "HEAD"))
	if _, err := ChangedFiles(context.Background(), dir, base); err != nil {
		t.Fatalf("ChangedFiles: %v", err)
	}
	after, err := os.ReadFile(index)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(before, after) {
		t.Error("ChangedFiles changed .git/index bytes")
	}
}
