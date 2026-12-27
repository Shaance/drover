package herder

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"github.com/Shaance/drover/internal/atomicfile"
)

// VerifyPGIDDir returns the directory holding active verify process-group
// records under a drover run directory.
func VerifyPGIDDir(runDir string) string {
	return filepath.Join(runDir, "verify-pgids")
}

// verifyGateScript is the pre-exec sync gate every herder verify starts
// through. The wrapper blocks reading fd 3 until the parent writes the magic
// line "G", then execs herder; on EOF or any other line it exits 1 without
// ever exec'ing, so a drover killed before releasing the gate leaves no
// verify process behind. Setpgid makes the wrapper the process-group leader,
// so the PGID equals the child PID the parent learns from cmd.Start().
const verifyGateScript = `IFS= read -r g <&3 && [ "$g" = G ] || exit 1; exec "$0" "$@"`

// pgidRecord is the persisted liveness record of one active herder verify
// process group, written and fsynced before the gate is released.
type pgidRecord struct {
	PGID        int       `json:"pgid"`
	BootID      string    `json:"boot_id"`
	Started     time.Time `json:"started"`
	RunID       string    `json:"run_id"`
	HerderRunID string    `json:"herder_run_id"`
}

// errVerifyTimeout marks a verify killed at its deadline while the parent
// context is still alive; RunDirect settles verify_failed on it.
var errVerifyTimeout = errors.New("herder verify deadline exceeded")

// errVerifyExit marks a completed herder verify with a non-zero exit code;
// the reply bytes are still returned and decoded (exit 1 is a fail verdict).
var errVerifyExit = errors.New("herder verify exited non-zero")

// verifyTermGrace bounds the SIGTERM grace before SIGKILL, both in
// runVerifyProcess and ReapOrphanVerifies. Tests shrink it.
var verifyTermGrace = 2 * time.Second

// verifyGateCommand builds the gated verify wrapper: /bin/sh -c <gate> <bin>
// --json verify <args...> with fd 3 attached to r and its own process group.
func verifyGateCommand(r *os.File, bin string, args ...string) *exec.Cmd {
	argv := append([]string{"-c", verifyGateScript, bin, "--json", "verify"}, args...)
	cmd := exec.Command("/bin/sh", argv...)
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.ExtraFiles = []*os.File{r}
	return cmd
}

// groupAlive reports whether any process still lives in process group pgid.
func groupAlive(pgid int) bool {
	err := syscall.Kill(-pgid, 0)
	return err == nil || errors.Is(err, syscall.EPERM)
}

// waitGroupDead polls until process group pgid is empty or bound elapses.
func waitGroupDead(pgid int, bound time.Duration) {
	deadline := time.Now().Add(bound)
	for groupAlive(pgid) && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
}

// readCapped reads up to cap bytes from f's current offset; overflow reports
// that more than cap bytes were available.
func readCapped(f *os.File, cap int64) (data []byte, overflow bool) {
	if _, err := f.Seek(0, io.SeekStart); err != nil {
		return nil, false
	}
	buf := make([]byte, cap+1)
	n, _ := io.ReadFull(f, buf)
	return buf[:n], n > int(cap)
}

// runVerifyProcess runs one `herder --json verify` under the pre-exec sync
// gate in its own process group, persisting the PGID record at recordPath
// before releasing the gate. It returns the reply bytes; the error is nil on
// exit 0, wraps errVerifyExit on a completed non-zero exit (reply still
// decoded by the caller), errVerifyTimeout on deadline expiry with the parent
// context alive, or the parent context's error on cancellation. stdout and
// stderr go to temp files rather than pipes, so a grandchild inheriting them
// can neither hold a pipe open past Wait nor race a buffer.
func (b *Backend) runVerifyProcess(ctx context.Context, recordPath, herderRunID string, args ...string) ([]byte, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	r, w, err := os.Pipe()
	if err != nil {
		return nil, fmt.Errorf("verify gate pipe: %w", err)
	}
	cmd := verifyGateCommand(r, b.cfg.Bin, args...)
	cmd.Env = append(os.Environ(), "HERDER_STATE_DIR="+b.cfg.StateDir)
	outFile, err := os.CreateTemp(b.cfg.RunDir, ".verify-out-")
	if err != nil {
		r.Close()
		w.Close()
		return nil, fmt.Errorf("verify stdout file: %w", err)
	}
	defer outFile.Close()
	errFile, err := os.CreateTemp(b.cfg.RunDir, ".verify-err-")
	if err != nil {
		r.Close()
		w.Close()
		os.Remove(outFile.Name())
		return nil, fmt.Errorf("verify stderr file: %w", err)
	}
	defer errFile.Close()
	defer os.Remove(outFile.Name())
	defer os.Remove(errFile.Name())
	cmd.Stdout = outFile
	cmd.Stderr = errFile
	if err := cmd.Start(); err != nil {
		r.Close()
		w.Close()
		return nil, fmt.Errorf("starting herder verify: %w", err)
	}
	// The parent never reads the gate pipe; the wrapper holds the only read end.
	r.Close()
	pgid := cmd.Process.Pid
	done := make(chan error, 1)
	go func() { done <- cmd.Wait() }()
	reaped := false
	reap := func() {
		if !reaped {
			<-done
			reaped = true
		}
	}
	// failGate undoes a start whose record or magic byte never landed: close
	// the gate (the wrapper exits 1 on EOF without exec'ing), kill the group,
	// reap, and drop the record.
	failGate := func(cause error) ([]byte, error) {
		w.Close()
		syscall.Kill(-pgid, syscall.SIGKILL)
		reap()
		os.Remove(recordPath)
		return nil, cause
	}
	rec := pgidRecord{PGID: pgid, BootID: b.bootID, Started: time.Now().UTC(), RunID: b.cfg.RunID, HerderRunID: herderRunID}
	data, err := json.Marshal(rec)
	if err != nil {
		return failGate(fmt.Errorf("verify pgid record: %w", err))
	}
	if err := os.MkdirAll(filepath.Dir(recordPath), 0o755); err != nil {
		return failGate(fmt.Errorf("verify pgid dir: %w", err))
	}
	if err := atomicfile.Write(recordPath, data, 0o644); err != nil {
		return failGate(fmt.Errorf("persisting verify pgid record: %w", err))
	}
	if _, err := w.Write([]byte("G\n")); err != nil {
		return failGate(fmt.Errorf("releasing verify gate: %w", err))
	}
	w.Close()

	verifyCtx, cancel := context.WithTimeout(ctx, b.verifyDeadline())
	defer cancel()
	// finished collects a completed verify: the record comes down and the
	// reply bytes are returned whatever the exit code.
	finished := func(werr error) ([]byte, error) {
		reaped = true
		os.Remove(recordPath)
		out, overflow := readCapped(outFile, stdoutCap)
		if overflow {
			return out, fmt.Errorf("herder verify: stdout exceeded the %d-byte cap", stdoutCap)
		}
		if werr != nil {
			stderr, _ := readCapped(errFile, stderrCap)
			return out, fmt.Errorf("%w: %v: %s", errVerifyExit, werr, strings.TrimSpace(string(stderr)))
		}
		return out, nil
	}
	select {
	case werr := <-done:
		return finished(werr)
	case <-verifyCtx.Done():
		// A process that already exited wins over the deadline.
		select {
		case werr := <-done:
			return finished(werr)
		default:
		}
		syscall.Kill(-pgid, syscall.SIGTERM)
		// Grace: wait for the whole group (grandchildren included) to exit.
		grace := time.Now().Add(verifyTermGrace)
		for groupAlive(pgid) && time.Now().Before(grace) {
			if !reaped {
				select {
				case <-done:
					reaped = true
				default:
				}
			}
			time.Sleep(5 * time.Millisecond)
		}
		syscall.Kill(-pgid, syscall.SIGKILL)
		reap()
		waitGroupDead(pgid, verifyTermGrace)
		os.Remove(recordPath)
		if ctx.Err() != nil {
			// Ctrl-C: the attempt stays open; the caller returns ctx.Err().
			return nil, ctx.Err()
		}
		return nil, errVerifyTimeout
	}
}

// ReapOrphanVerifies terminates any surviving herder verify process groups
// recorded from a killed drover invocation on the same boot: for each record
// with a matching bootID whose PGID is still alive it logs one line, sends
// SIGTERM, waits out the grace, sends SIGKILL, waits for the group to exit,
// and removes the record. Records from dead PGIDs, older boots or unreadable
// files are deleted without signaling anything.
func ReapOrphanVerifies(runDir, bootID string, stderr io.Writer) error {
	dir := VerifyPGIDDir(runDir)
	ents, err := os.ReadDir(dir)
	if err != nil {
		if os.IsNotExist(err) {
			return nil
		}
		return fmt.Errorf("reap orphan verifies: %w", err)
	}
	for _, e := range ents {
		if e.IsDir() || !strings.HasSuffix(e.Name(), ".json") {
			continue
		}
		path := filepath.Join(dir, e.Name())
		data, err := os.ReadFile(path)
		if err != nil {
			continue
		}
		var rec pgidRecord
		if err := json.Unmarshal(data, &rec); err != nil || rec.PGID <= 0 {
			os.Remove(path)
			continue
		}
		if rec.BootID != bootID || !groupAlive(rec.PGID) {
			os.Remove(path)
			continue
		}
		fmt.Fprintf(stderr, "drover: reaping orphan herder verify process group %d (run %s, herder run %s, started %s)\n",
			rec.PGID, rec.RunID, rec.HerderRunID, rec.Started.Format(time.RFC3339))
		syscall.Kill(-rec.PGID, syscall.SIGTERM)
		waitGroupDead(rec.PGID, verifyTermGrace)
		syscall.Kill(-rec.PGID, syscall.SIGKILL)
		waitGroupDead(rec.PGID, verifyTermGrace)
		os.Remove(path)
	}
	return nil
}
