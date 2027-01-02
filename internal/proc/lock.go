package proc

import (
	"errors"
	"fmt"
	"io"
	"os"
	"strconv"
	"strings"

	"golang.org/x/sys/unix"
)

// Lock is an exclusive flock on a run directory's lock file.
type Lock struct{ f *os.File }

// HeldError means TryLock failed because another holder has the lock.
type HeldError struct{ PID int }

func (e *HeldError) Error() string { return fmt.Sprintf("lock held by pid %d", e.PID) }

// TryLock opens path (creating it if needed) and takes an exclusive
// non-blocking flock, then writes its own pid in place through the same
// descriptor. The file is never renamed, replaced or unlinked, not even on
// Close: flock locks the inode, so a new inode at the path would let a second
// process take the lock while the first still holds it.
func TryLock(path string) (*Lock, error) {
	f, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR, 0600)
	if err != nil {
		return nil, err
	}
	if err := unix.Flock(int(f.Fd()), unix.LOCK_EX|unix.LOCK_NB); err != nil {
		held := err == unix.EWOULDBLOCK
		pid := 0
		if held {
			pid = readPid(f)
		}
		f.Close()
		if held {
			return nil, &HeldError{PID: pid}
		}
		return nil, err
	}
	if err := writePid(f, os.Getpid()); err != nil {
		unix.Flock(int(f.Fd()), unix.LOCK_UN)
		f.Close()
		return nil, err
	}
	return &Lock{f: f}, nil
}

func writePid(f *os.File, pid int) error {
	if err := f.Truncate(0); err != nil {
		return err
	}
	if _, err := f.WriteAt([]byte(strconv.Itoa(pid)), 0); err != nil {
		return err
	}
	return f.Sync()
}

// readPid reads the holder pid from the file, 0 when unreadable.
func readPid(f *os.File) int {
	if _, err := f.Seek(0, io.SeekStart); err != nil {
		return 0
	}
	data, err := io.ReadAll(io.LimitReader(f, 32))
	if err != nil {
		return 0
	}
	n, err := strconv.Atoi(strings.TrimSpace(string(data)))
	if err != nil {
		return 0
	}
	return n
}

// Probe reports whether path is exclusively locked and by which pid. It is
// read-only: a missing file means not held, and it creates nothing.
func Probe(path string) (held bool, pid int, err error) {
	f, err := os.Open(path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return false, 0, nil
		}
		return false, 0, err
	}
	defer f.Close()
	err = unix.Flock(int(f.Fd()), unix.LOCK_SH|unix.LOCK_NB)
	if err == nil {
		unix.Flock(int(f.Fd()), unix.LOCK_UN)
		return false, 0, nil
	}
	if errors.Is(err, unix.EWOULDBLOCK) {
		return true, readPid(f), nil
	}
	return false, 0, err
}

// Close unlocks and closes the descriptor. It never unlinks the file.
func (l *Lock) Close() error {
	err := unix.Flock(int(l.f.Fd()), unix.LOCK_UN)
	if cerr := l.f.Close(); err == nil {
		err = cerr
	}
	return err
}
