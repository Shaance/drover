// Package atomicfile writes files so a reader never sees a partial file.
package atomicfile

import (
	"fmt"
	"os"
	"path/filepath"
)

// Write replaces path with data atomically: a temp file in the destination's
// real parent directory is written, chmodded, fsynced, closed, renamed over
// path, and the directory fsynced. The mode is set before the file sync so
// the permission bits survive a crash, not only the data. Once the rename
// commits, the temp-file cleanup is disarmed: a later directory open or sync
// error is returned saying the rename already committed, so a caller never
// reads an error as "the old file is intact" and no cleanup is reported for
// a name the rename already consumed. On any failure before the rename the
// temp file is removed.
func Write(path string, data []byte, perm os.FileMode) (err error) {
	dir := realParent(path)
	f, err := os.CreateTemp(dir, ".atomicfile-")
	if err != nil {
		return err
	}
	name := f.Name()
	renamed := false
	defer func() {
		f.Close()
		if err != nil && !renamed {
			os.Remove(name)
		}
	}()
	if err = syncWrite(f, data, perm); err != nil {
		return err
	}
	if err = f.Close(); err != nil {
		return err
	}
	if err = os.Rename(name, path); err != nil {
		return err
	}
	renamed = true
	if err = syncDir(dir); err != nil {
		return fmt.Errorf("atomicfile: the rename committed but syncing the parent directory failed: %w", err)
	}
	return nil
}

// realParent returns the directory that physically holds path's parent: the
// parent prefix with symlinks evaluated, so a symlink followed by .. cannot
// place the temp file or the directory fsync somewhere other than where the
// kernel resolves the rename. When the prefix does not resolve — the parent
// does not exist — the lexical parent is returned and CreateTemp keeps
// reporting the same error as before.
func realParent(path string) string {
	dir, _ := filepath.Split(path)
	if dir != "" {
		if resolved, err := filepath.EvalSymlinks(dir); err == nil {
			return resolved
		}
	}
	return filepath.Dir(path)
}

// syncWrite writes data to f, sets the mode, then syncs: the chmod precedes
// the sync so a crash cannot leave the data durable under the temp file's
// default mode.
func syncWrite(f *os.File, data []byte, perm os.FileMode) error {
	if _, err := f.Write(data); err != nil {
		return err
	}
	if err := f.Chmod(perm); err != nil {
		return err
	}
	return f.Sync()
}

// syncDir fsyncs dir so the rename is durable. An error is post-commit: the
// rename has already replaced the destination.
func syncDir(dir string) error {
	d, err := os.Open(dir)
	if err != nil {
		return err
	}
	defer d.Close()
	return d.Sync()
}
