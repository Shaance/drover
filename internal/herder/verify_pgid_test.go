package herder

import (
	"bytes"
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/Shaance/drover/internal/proc"
)

// TestVerifyGateBlocksExecWithoutMagic proves the pre-exec sync gate: the
// wrapper never execs the verify binary until the parent writes the magic
// line, so a drover killed before releasing the gate leaves no verify behind.
func TestVerifyGateBlocksExecWithoutMagic(t *testing.T) {
	dir := t.TempDir()
	marker := filepath.Join(dir, "executed")
	bin := filepath.Join(dir, "herder")
	mustWrite(t, bin, []byte("#!/bin/sh\ntouch \""+marker+"\"\n"), 0o755)
	start := func() (*exec.Cmd, *os.File) {
		r, w, err := os.Pipe()
		if err != nil {
			t.Fatal(err)
		}
		cmd := verifyGateCommand(r, bin)
		if err := cmd.Start(); err != nil {
			t.Fatal(err)
		}
		r.Close()
		return cmd, w
	}
	// EOF on the gate: exit 1, no exec.
	cmd, w := start()
	w.Close()
	var exitErr *exec.ExitError
	if err := cmd.Wait(); !errors.As(err, &exitErr) || exitErr.ExitCode() != 1 {
		t.Errorf("wait = %v, want exit 1", err)
	}
	if _, err := os.Stat(marker); !os.IsNotExist(err) {
		t.Error("the gate exec'd the binary without the magic byte")
	}
	// A wrong magic line: exit 1, no exec.
	cmd, w = start()
	if _, err := w.Write([]byte("X\n")); err != nil {
		t.Fatal(err)
	}
	w.Close()
	if err := cmd.Wait(); !errors.As(err, &exitErr) || exitErr.ExitCode() != 1 {
		t.Errorf("wait = %v, want exit 1 on a wrong magic line", err)
	}
	if _, err := os.Stat(marker); !os.IsNotExist(err) {
		t.Error("the gate exec'd the binary on a wrong magic line")
	}
	// The magic line: the wrapper execs the binary.
	cmd, w = start()
	if _, err := w.Write([]byte("G\n")); err != nil {
		t.Fatal(err)
	}
	w.Close()
	if err := cmd.Wait(); err != nil {
		t.Errorf("wait = %v, want exit 0 after the magic line", err)
	}
	if _, err := os.Stat(marker); err != nil {
		t.Errorf("the gate did not exec the binary after the magic line: %v", err)
	}
}

// waitReady polls until the shell group under test has written its readiness
// file (the pid of the background sleep it just forked) and returns that pid.
// Signaling a group whose leader has not finished forking yet can let the
// in-flight child escape the group signal entirely — a kernel race no
// userspace retry closes — so every group here is synchronized on its fork
// having completed before any signal is sent.
func waitReady(t *testing.T, path string) int {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if data, err := os.ReadFile(path); err == nil {
			if pid, err := strconv.Atoi(strings.TrimSpace(string(data))); err == nil && pid > 0 {
				return pid
			}
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatalf("no readiness file at %s", path)
	return 0
}

// readyGroup starts `sleep 300 & echo $! > ready; wait` as its own process
// group and waits until the background sleep exists, returning the group's
// pgid, the sleep's pid and the Wait join channel.
func readyGroup(t *testing.T, ready string) (int, int, chan error) {
	t.Helper()
	cmd := exec.Command("/bin/sh", "-c", "sleep 300 & echo $! > '"+ready+"'; wait")
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() { done <- cmd.Wait() }()
	return cmd.Process.Pid, waitReady(t, ready), done
}

// TestReapOrphanVerifies proves resume-time orphan reaping: a live verify
// group on this boot is SIGTERM'd, SIGKILL'd and its record removed; dead
// PGIDs, older boots and corrupt records are cleaned without signaling
// anything, and another boot's live group is never touched.
func TestReapOrphanVerifies(t *testing.T) {
	old := verifyTermGrace
	verifyTermGrace = 100 * time.Millisecond
	defer func() { verifyTermGrace = old }()
	runDir := t.TempDir()
	dir := VerifyPGIDDir(runDir)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	write := func(name string, rec pgidRecord) {
		data, err := json.Marshal(rec)
		if err != nil {
			t.Fatal(err)
		}
		mustWrite(t, filepath.Join(dir, name), data, 0o644)
	}
	// A live orphan group on this boot, with a grandchild in the group.
	livePGID, liveSleep, liveDone := readyGroup(t, filepath.Join(runDir, "live.ready"))
	defer func() {
		syscall.Kill(-livePGID, syscall.SIGKILL)
		<-liveDone
	}()
	write("live-1.json", pgidRecord{PGID: livePGID, BootID: "boot1", Started: time.Now(), RunID: "run1", HerderRunID: "stub-0001"})
	// A dead PGID: record removed, nothing signaled.
	write("dead-1.json", pgidRecord{PGID: 999999, BootID: "boot1", Started: time.Now(), RunID: "run1", HerderRunID: "stub-0002"})
	// Another boot's live group: record removed, group left alone.
	otherPGID, otherSleep, otherDone := readyGroup(t, filepath.Join(runDir, "other.ready"))
	defer func() {
		// Backstop only: the body performs the join and asserts the death.
		syscall.Kill(-otherPGID, syscall.SIGKILL)
	}()
	write("oldboot-1.json", pgidRecord{PGID: otherPGID, BootID: "oldboot", Started: time.Now(), RunID: "run1", HerderRunID: "stub-0003"})
	// A corrupt record: removed.
	mustWrite(t, filepath.Join(dir, "corrupt-1.json"), []byte("{not json"), 0o644)

	var stderr bytes.Buffer
	if err := ReapOrphanVerifies(runDir, "boot1", &stderr); err != nil {
		t.Fatalf("ReapOrphanVerifies: %v", err)
	}
	if !waitDead(livePGID) {
		t.Errorf("orphan verify group %d still alive after reaping", livePGID)
	}
	if !waitDead(liveSleep) {
		t.Errorf("orphan verify grandchild %d still alive after reaping", liveSleep)
	}
	if !groupAlive(otherPGID) {
		t.Errorf("another boot's group %d was killed; reaping must never signal other boots", otherPGID)
	}
	if err := syscall.Kill(otherSleep, 0); err != nil {
		t.Errorf("another boot's grandchild %d was signaled: %v", otherSleep, err)
	}
	if !strings.Contains(stderr.String(), strconv.Itoa(livePGID)) {
		t.Errorf("stderr = %q, want one line naming the reaped pgid %d", stderr.String(), livePGID)
	}
	if strings.Contains(stderr.String(), strconv.Itoa(otherPGID)) || strings.Contains(stderr.String(), "999999") {
		t.Errorf("stderr = %q, want no line for untouched records", stderr.String())
	}
	if ents, err := os.ReadDir(dir); err != nil || len(ents) != 0 {
		t.Errorf("verify-pgids still holds records: %v, %v", ents, err)
	}
	// The other boot's group is cleaned up explicitly here (the defer is only
	// a backstop) so its grandchild's death is asserted too.
	syscall.Kill(-otherPGID, syscall.SIGKILL)
	<-otherDone
	if !waitDead(otherPGID) || !waitDead(otherSleep) {
		t.Errorf("other boot's group %d (sleep %d) survived its own cleanup", otherPGID, otherSleep)
	}
	// A missing directory is not an error.
	if err := ReapOrphanVerifies(t.TempDir(), "boot1", &bytes.Buffer{}); err != nil {
		t.Errorf("missing dir: %v", err)
	}
}

// TestReapOrphanVerifiesIdentityMismatch proves the resume-time identity
// check: a live group on this boot whose members predate the record's start
// and carry no herder verify argv is an unrelated reused process group — its
// stale record is logged and removed without signaling anything.
func TestReapOrphanVerifiesIdentityMismatch(t *testing.T) {
	old := verifyTermGrace
	verifyTermGrace = 100 * time.Millisecond
	defer func() { verifyTermGrace = old }()
	runDir := t.TempDir()
	dir := VerifyPGIDDir(runDir)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	pgid, sleepPID, done := readyGroup(t, filepath.Join(runDir, "stranger.ready"))
	defer func() {
		syscall.Kill(-pgid, syscall.SIGKILL)
		<-done
	}()
	// The record's start time matches no member: every process in the group
	// began over an hour before the recorded verify supposedly started.
	rec := pgidRecord{PGID: pgid, BootID: "boot1", Started: time.Now().Add(time.Hour), RunID: "run1", HerderRunID: "stub-0001"}
	data, err := json.Marshal(rec)
	if err != nil {
		t.Fatal(err)
	}
	mustWrite(t, filepath.Join(dir, "stranger-1.json"), data, 0o644)

	var stderr bytes.Buffer
	if err := ReapOrphanVerifies(runDir, "boot1", &stderr); err != nil {
		t.Fatalf("ReapOrphanVerifies: %v", err)
	}
	if !groupAlive(pgid) {
		t.Errorf("unrelated group %d was signaled; the identity check failed", pgid)
	}
	if err := syscall.Kill(sleepPID, 0); err != nil {
		t.Errorf("unrelated group member %d was signaled: %v", sleepPID, err)
	}
	if !strings.Contains(stderr.String(), "without signaling") {
		t.Errorf("stderr = %q, want the stale-record line", stderr.String())
	}
	if ents, err := os.ReadDir(dir); err != nil || len(ents) != 0 {
		t.Errorf("stale record not removed: %v, %v", ents, err)
	}
}

// TestReapOrphanVerifiesGroupReadErrorFailsClosed is the D11 regression test: a
// process-table read error must not be treated as an identity mismatch. The
// record stays, the group is never signaled, and the returned error refuses a
// concurrent verify.
func TestReapOrphanVerifiesGroupReadErrorFailsClosed(t *testing.T) {
	runDir := t.TempDir()
	dir := VerifyPGIDDir(runDir)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	// A live group on this boot, so the record reaches the group read.
	pgid, sleepPID, done := readyGroup(t, filepath.Join(runDir, "live.ready"))
	defer func() {
		syscall.Kill(-pgid, syscall.SIGKILL)
		<-done
	}()
	rec := pgidRecord{PGID: pgid, BootID: "boot1", Started: time.Now(), RunID: "run1", HerderRunID: "stub-0001"}
	data, err := json.Marshal(rec)
	if err != nil {
		t.Fatal(err)
	}
	recordPath := filepath.Join(dir, "live-1.json")
	mustWrite(t, recordPath, data, 0o644)

	readErr := errors.New("process table unreadable")
	var stderr bytes.Buffer
	err = reapOrphanVerifies(runDir, "boot1", &stderr, func(int) ([]proc.Process, error) {
		return nil, readErr
	})
	if !errors.Is(err, readErr) {
		t.Fatalf("err = %v, want the group read error wrapped", err)
	}
	if _, serr := os.Stat(recordPath); serr != nil {
		t.Errorf("record removed on a read error: %v", serr)
	}
	if !groupAlive(pgid) {
		t.Errorf("group %d was signaled on a read error", pgid)
	}
	if err := syscall.Kill(sleepPID, 0); err != nil {
		t.Errorf("group member %d was signaled: %v", sleepPID, err)
	}
	if strings.Contains(stderr.String(), "without signaling") {
		t.Errorf("stderr = %q, want no stale-record line on a read error", stderr.String())
	}
}
