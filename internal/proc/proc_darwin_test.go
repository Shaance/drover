//go:build darwin

package proc

import (
	"os"
	"os/exec"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"
)

// processStart bounds the test binary's own start: package init runs just after exec.
var processStart = time.Now()

func TestBootID(t *testing.T) {
	t.Parallel()

	id, err := BootID()
	if err != nil {
		t.Fatalf("BootID: %v", err)
	}
	if id == "" {
		t.Fatal("BootID is empty")
	}
	again, err := BootID()
	if err != nil || again != id {
		t.Errorf("BootID not stable: %q then %q (err %v)", id, again, err)
	}
	out, err := exec.Command("sysctl", "-n", "kern.bootsessionuuid").Output()
	if err != nil {
		t.Fatalf("sysctl: %v", err)
	}
	if want := strings.TrimSpace(string(out)); id != want {
		t.Errorf("BootID = %q, sysctl says %q", id, want)
	}
}

func TestStartTime(t *testing.T) {
	t.Parallel()

	st, err := StartTime(os.Getpid())
	if err != nil {
		t.Fatalf("StartTime: %v", err)
	}
	if now := time.Now(); !st.Before(now) {
		t.Errorf("start %v is not before now %v", st, now)
	}
	if st.Before(processStart.Add(-2 * time.Second)) {
		t.Errorf("start %v is implausibly old; the test binary initialized at %v", st, processStart)
	}
}

func TestGroup(t *testing.T) {
	t.Parallel()

	start := time.Now()
	cmd := exec.Command("/bin/sleep", "30")
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	c := startChild(t, cmd)
	pid := c.cmd.Process.Pid // Setpgid makes the child a group leader, so pgid == pid.

	var members []Process
	deadline := time.Now().Add(5 * time.Second)
	for {
		var err error
		members, err = Group(pid)
		if err != nil {
			t.Fatalf("Group: %v", err)
		}
		if len(members) > 0 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("child %d never appeared in Group(%d)", pid, pid)
		}
		time.Sleep(20 * time.Millisecond)
	}
	found := false
	for _, p := range members {
		if p.PGID != pid {
			t.Errorf("member %d has PGID %d, want group %d", p.PID, p.PGID, pid)
		}
		if p.PID == os.Getpid() {
			t.Error("own process listed in a foreign process group")
		}
		if p.PID != pid {
			continue
		}
		found = true
		if want := []string{"/bin/sleep", "30"}; !slices.Equal(p.Args, want) {
			t.Errorf("Args = %q, want %q", p.Args, want)
		}
		if p.Start.Before(start.Add(-time.Second)) {
			t.Errorf("start %v is before the test start %v minus one second", p.Start, start)
		}
		if p.Start.After(time.Now()) {
			t.Errorf("start %v is in the future", p.Start)
		}
	}
	if !found {
		t.Errorf("child %d not in Group(%d): %+v", pid, pid, members)
	}
}

func TestGroupSkipsZombies(t *testing.T) {
	t.Parallel()

	cmd := exec.Command("/bin/sleep", "30")
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	c := startChild(t, cmd)
	pid := c.cmd.Process.Pid
	if err := c.cmd.Process.Kill(); err != nil {
		t.Fatal(err)
	}
	// Wait, bounded, until ps confirms the unreaped child is a zombie.
	deadline := time.Now().Add(5 * time.Second)
	for {
		out, err := exec.Command("ps", "-o", "stat=", "-p", strconv.Itoa(pid)).Output()
		if err == nil && strings.HasPrefix(strings.TrimSpace(string(out)), "Z") {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("child %d did not become a zombie", pid)
		}
		time.Sleep(20 * time.Millisecond)
	}
	members, err := Group(pid)
	if err != nil {
		t.Fatalf("Group: %v", err)
	}
	for _, p := range members {
		if p.PID == pid {
			t.Errorf("zombie %d listed in Group(%d)", pid, pid)
		}
	}
}
