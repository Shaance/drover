package proc

import (
	"errors"
	"os/exec"
	"sync"
	"testing"
	"time"
)

// child owns one started command and its single Wait.
type child struct {
	cmd  *exec.Cmd
	once sync.Once
	err  error
}

// startChild starts cmd and registers a cleanup that kills and joins it, so no
// path leaves the child running or unwaited.
func startChild(t *testing.T, cmd *exec.Cmd) *child {
	t.Helper()
	if err := cmd.Start(); err != nil {
		t.Fatalf("start: %v", err)
	}
	c := &child{cmd: cmd}
	t.Cleanup(func() {
		c.cmd.Process.Kill()
		c.join(t)
	})
	return c
}

// join starts the child's single Wait on first call, waits bounded, and returns
// its outcome; later calls return the same outcome, never a second Wait. The
// Wait starts at the first join, not at Start, so a killed child stays
// observable as a zombie until something joins it.
func (c *child) join(t *testing.T) error {
	t.Helper()
	c.once.Do(func() {
		done := make(chan error, 1)
		go func() { done <- c.cmd.Wait() }()
		select {
		case c.err = <-done:
		case <-time.After(10 * time.Second):
			t.Errorf("process %d did not exit within 10s", c.cmd.Process.Pid)
		}
	})
	return c.err
}

func TestChildJoinOnce(t *testing.T) {
	t.Parallel()

	c := startChild(t, exec.Command("/bin/sleep", "30"))
	c.cmd.Process.Kill()
	first := c.join(t)
	if first == nil {
		t.Fatal("join of a killed child returned nil error")
	}
	if second := c.join(t); !errors.Is(second, first) {
		t.Errorf("second join = %v, want the first Wait's outcome %v", second, first)
	}
}
