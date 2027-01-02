package herdertest_test

import (
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Shaance/drover/internal/herdertest"
)

// TestStubFifoSelfTimeout: a stub blocked on a FIFO whose parent died exits on
// its own after the self-timeout instead of blocking forever. This is the one
// test that shrinks the FIFO self-timeout; every other fixture pins it.
func TestStubFifoSelfTimeout(t *testing.T) {
	t.Parallel()

	stateDir := t.TempDir()
	fifo := herdertest.Mkfifo(t, t.TempDir(), "gate")
	scenario := herdertest.WriteScenario(t, t.TempDir(), herdertest.Scenario{Rules: []herdertest.Rule{
		{Cmd: "dispatch", Fifo: fifo},
	}})
	brief := writeBrief(t, t.TempDir(), "b.md", "brief")
	cmd := exec.Command(herdertest.BuildStub(t), "--json", "dispatch", "--repo", "/repo", "--brief", brief,
		"--executor", "vibe", "--model", "m", "--request-id", "r:1")
	cmd.Env = append(os.Environ(),
		"HERDER_STATE_DIR="+stateDir,
		"DROVER_STUB_SCENARIO="+scenario,
		"DROVER_STUB_FIFO_SELF_TIMEOUT=300ms",
	)
	join := startChild(t, cmd)
	// Nobody ever releases the FIFO: the stub must exit on its own.
	err := join()
	var exitErr *exec.ExitError
	if !errors.As(err, &exitErr) || exitErr.ExitCode() != 92 {
		t.Fatalf("stub exit %v, want exit code 92 (self-timeout)", err)
	}
	// The receipt was claimed before the block; the run was never published.
	if n := herdertest.ReceiptCount(t, stateDir); n != 1 {
		t.Errorf("receipts = %d, want the claimed receipt", n)
	}
	if ids := herdertest.RunIDs(t, stateDir); len(ids) != 0 {
		t.Errorf("runs = %v, want none published", ids)
	}
	data, err := os.ReadFile(filepath.Join(stateDir, "log.jsonl"))
	if err != nil || !strings.Contains(string(data), "dispatch") {
		t.Errorf("log %q err %v", data, err)
	}
}
