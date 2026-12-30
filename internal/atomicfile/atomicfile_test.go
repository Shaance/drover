package atomicfile

import (
	"bytes"
	"errors"
	"os"
	"path/filepath"
	"testing"
)

func TestWrite(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	path := filepath.Join(dir, "out.txt")
	data := []byte("hello world\n")
	if err := Write(path, data, 0640); err != nil {
		t.Fatalf("Write: %v", err)
	}
	got, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(got, data) {
		t.Errorf("content = %q, want %q", got, data)
	}
	st, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if st.Mode().Perm() != 0640 {
		t.Errorf("mode = %o, want 640", st.Mode().Perm())
	}
	assertOnly(t, dir, "out.txt")
}

func TestWriteReplacesExisting(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	path := filepath.Join(dir, "out.txt")
	if err := os.WriteFile(path, []byte("old content, longer than the new"), 0600); err != nil {
		t.Fatal(err)
	}
	before, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if err := Write(path, []byte("new"), 0644); err != nil {
		t.Fatalf("Write: %v", err)
	}
	got, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if string(got) != "new" {
		t.Errorf("content = %q, want %q", got, "new")
	}
	st, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if os.SameFile(before, st) {
		t.Errorf("Write replaced the file in place; want a rename over a fresh inode")
	}
	if st.Mode().Perm() != 0644 {
		t.Errorf("mode = %o, want 644", st.Mode().Perm())
	}
	assertOnly(t, dir, "out.txt")
}

func TestWriteFailureLeavesNoTemp(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	target := filepath.Join(dir, "target")
	if err := os.Mkdir(target, 0755); err != nil {
		t.Fatal(err)
	}
	if err := Write(target, []byte("x"), 0644); err == nil {
		t.Fatal("Write over an existing directory: want an error, got nil")
	}
	assertOnly(t, dir, "target")
}

// TestWriteSymlinkParent: a symlink followed by .. resolves physically for
// the kernel but lexically for filepath.Dir. The temp file and the directory
// fsync must follow the kernel: with the lexical parent read-only and the
// physical one writable, only the physical resolution lets the write succeed.
func TestWriteSymlinkParent(t *testing.T) {
	t.Parallel()

	root := t.TempDir()
	t.Cleanup(func() { os.Chmod(root, 0o755) })
	phys := filepath.Join(root, "phys")
	inner := filepath.Join(phys, "inner")
	if err := os.MkdirAll(inner, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(inner, filepath.Join(root, "link")); err != nil {
		t.Fatal(err)
	}
	// The lexical parent of the path below is root (Clean drops link/..);
	// the kernel resolves it to phys. root goes read-only so a lexical temp
	// file cannot be created there.
	if err := os.Chmod(root, 0o555); err != nil {
		t.Fatal(err)
	}
	path := root + "/link/../out.txt"
	data := []byte("via symlink\n")
	if err := Write(path, data, 0o640); err != nil {
		t.Fatalf("Write through a symlinked parent: %v", err)
	}
	got, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(got, data) {
		t.Errorf("content = %q, want %q", got, data)
	}
	st, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if st.Mode().Perm() != 0o640 {
		t.Errorf("mode = %o, want 640", st.Mode().Perm())
	}
	assertOnly(t, phys, "inner", "out.txt")
	assertOnly(t, root, "link", "phys")
}

// TestSyncWriteChmodBeforeSync verifies that syncWrite sets the mode before
// syncing: on macOS fchmod on a pipe fails with EINVAL before sync runs; on
// Linux fchmod on a pipe succeeds (changing the pipe's default 0600 mode to
// 0644) and then sync fails with EINVAL, so checking the updated mode proves
// chmod ran before sync on both OSes.
func TestSyncWriteChmodBeforeSync(t *testing.T) {
	t.Parallel()

	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	defer w.Close()
	err = syncWrite(w, []byte("x"), 0o644)
	var pe *os.PathError
	if !errors.As(err, &pe) {
		t.Fatalf("syncWrite on a pipe: err = %v, want *os.PathError", err)
	}
	switch pe.Op {
	case "chmod":
		// macOS: chmod failed before sync was reached.
	case "sync":
		st, serr := w.Stat()
		if serr != nil {
			t.Fatalf("stat pipe: %v", serr)
		}
		if got := st.Mode().Perm(); got != 0o644 {
			t.Errorf("pipe mode after sync error = %o, want 0644 (mode set before sync)", got)
		}
	default:
		t.Errorf("syncWrite on a pipe: op = %q (%v), want chmod or sync", pe.Op, err)
	}
}

// assertOnly fails when dir holds anything but the named entries.
func assertOnly(t *testing.T, dir string, names ...string) {
	t.Helper()
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	want := make(map[string]bool, len(names))
	for _, n := range names {
		want[n] = true
	}
	for _, e := range entries {
		if !want[e.Name()] {
			t.Errorf("unexpected leftover %q in %s", e.Name(), dir)
		}
	}
	if len(entries) != len(names) {
		t.Errorf("%s holds %d entries, want %d", dir, len(entries), len(names))
	}
}
