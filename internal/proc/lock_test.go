package proc

import (
	"bufio"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"golang.org/x/sys/unix"
)

func TestTryLockExclusive(t *testing.T) {
	t.Parallel()

	path := filepath.Join(t.TempDir(), "run.lock")
	l1, err := TryLock(path)
	if err != nil {
		t.Fatalf("first TryLock: %v", err)
	}
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if got := strings.TrimSpace(string(data)); got != strconv.Itoa(os.Getpid()) {
		t.Errorf("lock file contains %q, want own pid %d", got, os.Getpid())
	}

	l2, err := TryLock(path)
	var held *HeldError
	if !errors.As(err, &held) {
		t.Fatalf("second TryLock: err = %v, want *HeldError", err)
	}
	if l2 != nil {
		t.Error("second TryLock returned a lock")
	}
	if held.PID != os.Getpid() {
		t.Errorf("HeldError.PID = %d, want %d", held.PID, os.Getpid())
	}

	if err := l1.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	l3, err := TryLock(path)
	if err != nil {
		t.Fatalf("TryLock after Close: %v", err)
	}
	if err := l3.Close(); err != nil {
		t.Fatal(err)
	}
}

func TestTryLockWritesPidInPlace(t *testing.T) {
	t.Parallel()

	path := filepath.Join(t.TempDir(), "run.lock")
	if err := os.WriteFile(path, []byte("999999"), 0644); err != nil {
		t.Fatal(err)
	}
	before, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	l, err := TryLock(path)
	if err != nil {
		t.Fatalf("TryLock: %v", err)
	}
	defer l.Close()
	after, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if !os.SameFile(before, after) {
		t.Error("lock file inode changed: the pid was written by replacing the file")
	}
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if got := strings.TrimSpace(string(data)); got != strconv.Itoa(os.Getpid()) {
		t.Errorf("lock file contains %q, want own pid %d", got, os.Getpid())
	}
}

func TestProbe(t *testing.T) {
	t.Parallel()

	path := filepath.Join(t.TempDir(), "run.lock")
	held, pid, err := Probe(path)
	if err != nil || held || pid != 0 {
		t.Errorf("Probe on a missing file = (%v, %d, %v), want (false, 0, nil)", held, pid, err)
	}
	if _, err := os.Stat(path); !errors.Is(err, os.ErrNotExist) {
		t.Error("Probe created the lock file")
	}

	if err := os.WriteFile(path, []byte("4242"), 0644); err != nil {
		t.Fatal(err)
	}
	held, _, err = Probe(path)
	if err != nil || held {
		t.Errorf("Probe on an unlocked file = (%v, %v), want (false, nil)", held, err)
	}

	// A shared lock alone is not an exclusive holder: Probe takes LOCK_SH, so
	// it must succeed and report not held.
	f, err := os.OpenFile(path, os.O_RDWR, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	if err := unix.Flock(int(f.Fd()), unix.LOCK_SH|unix.LOCK_NB); err != nil {
		t.Fatal(err)
	}
	held, _, err = Probe(path)
	if err != nil || held {
		t.Errorf("Probe with only a shared lock = (%v, %v), want (false, nil)", held, err)
	}
	if err := unix.Flock(int(f.Fd()), unix.LOCK_UN); err != nil {
		t.Fatal(err)
	}

	l, err := TryLock(path)
	if err != nil {
		t.Fatal(err)
	}
	held, pid, err = Probe(path)
	if err != nil || !held || pid != os.Getpid() {
		t.Errorf("Probe on a held lock = (%v, %d, %v), want (true, %d, nil)", held, pid, err, os.Getpid())
	}
	if err := l.Close(); err != nil {
		t.Fatal(err)
	}
	held, _, err = Probe(path)
	if err != nil || held {
		t.Errorf("Probe after Close = (%v, %v), want (false, nil)", held, err)
	}
}

func TestTryLockHeldByOtherProcess(t *testing.T) {
	if os.Getenv("GO_PROC_LOCK_HELPER") == "1" {
		lockHelper()
		return
	}
	path := filepath.Join(t.TempDir(), "run.lock")
	cmd := exec.Command(os.Args[0], "-test.run=^TestTryLockHeldByOtherProcess$", "--", "lock", path)
	cmd.Env = append(os.Environ(), "GO_PROC_LOCK_HELPER=1")
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	cmd.Stderr = os.Stderr
	c := startChild(t, cmd)

	line := make(chan string, 1)
	go func() {
		s, _ := bufio.NewReader(stdout).ReadString('\n')
		line <- s
	}()
	select {
	case s := <-line:
		if strings.TrimSpace(s) != "locked" {
			t.Fatalf("helper reported %q, want %q", strings.TrimSpace(s), "locked")
		}
	case <-time.After(15 * time.Second):
		t.Fatal("helper did not take the lock within 15s")
	}

	if _, err := TryLock(path); err == nil {
		t.Fatal("TryLock succeeded while the helper holds the lock")
	} else {
		var held *HeldError
		if !errors.As(err, &held) {
			t.Fatalf("err = %v, want *HeldError", err)
		}
		if held.PID != cmd.Process.Pid {
			t.Errorf("HeldError.PID = %d, want helper pid %d", held.PID, cmd.Process.Pid)
		}
	}
	held, pid, err := Probe(path)
	if err != nil || !held || pid != cmd.Process.Pid {
		t.Errorf("Probe = (%v, %d, %v), want (true, %d, nil)", held, pid, err, cmd.Process.Pid)
	}

	// The holder exits: the kernel releases the lock.
	c.cmd.Process.Kill()
	c.join(t)
	held, _, err = Probe(path)
	if err != nil || held {
		t.Errorf("Probe after the holder exited = (%v, %v), want (false, nil)", held, err)
	}
	l, err := TryLock(path)
	if err != nil {
		t.Fatalf("TryLock after the holder exited: %v", err)
	}
	if err := l.Close(); err != nil {
		t.Fatal(err)
	}
}

// lockHelper runs in the re-execed test binary: take the lock, report, hold.
func lockHelper() {
	args := os.Args
	for i, a := range args {
		if a == "--" && i+2 < len(args) {
			l, err := TryLock(args[i+2])
			if err != nil {
				fmt.Fprintln(os.Stderr, "helper TryLock:", err)
				os.Exit(2)
			}
			fmt.Println("locked")
			time.Sleep(60 * time.Second) // bounded: a lost parent cannot leak us
			l.Close()
			os.Exit(0)
		}
	}
	fmt.Fprintln(os.Stderr, "helper: missing -- lock <path> args")
	os.Exit(2)
}
