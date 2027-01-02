package herder

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"time"

	"github.com/Shaance/drover/internal/atomicfile"
	"github.com/Shaance/drover/internal/proc"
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

// defaultVerifyTermGrace bounds the SIGTERM grace before SIGKILL, both in
// runVerifyProcess and ReapOrphanVerifies, when Config.VerifyTermGrace is
// not set. Tests shrink it through Config.VerifyTermGrace.
const defaultVerifyTermGrace = 2 * time.Second

// verifyGateCommand builds the gated verify wrapper: /bin/sh -c <gate> <bin>
// --json verify <args...> with fd 3 attached to r and its own process group.
func verifyGateCommand(r *os.File, bin string, args ...string) *exec.Cmd {
	argv := append([]string{"-c", verifyGateScript, bin, "--json", "verify"}, args...)
	cmd := exec.Command("/bin/sh", argv...)
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.ExtraFiles = []*os.File{r}
	return cmd
}

// verifyGitSelectors lists the inherited GIT_* variables that select a
// repository, worktree, index or object store. herder verify runs its checks
// in the run's managed worktree, so a git-aware check that received one of
// these would read (or write) a foreign repository instead.
var verifyGitSelectors = []string{
	"GIT_DIR", "GIT_WORK_TREE", "GIT_INDEX_FILE", "GIT_COMMON_DIR",
	"GIT_OBJECT_DIRECTORY", "GIT_ALTERNATE_OBJECT_DIRECTORIES",
	"GIT_NAMESPACE", "GIT_CEILING_DIRECTORIES", "GIT_SUPER_PREFIX", "GIT_PREFIX",
}

// verifyEnv returns env without the repo-selecting GIT_* variables, keeping
// every other inherited variable (internal/checkout's stripGitEnv, plus the
// ceiling/super-prefix selectors herder verify would honour).
func verifyEnv(env []string) []string {
	return slices.DeleteFunc(slices.Clone(env), func(kv string) bool {
		key, _, _ := strings.Cut(kv, "=")
		return slices.Contains(verifyGitSelectors, key)
	})
}

// groupAlive reports whether any process still lives in process group pgid.
func groupAlive(pgid int) bool {
	err := syscall.Kill(-pgid, 0)
	return err == nil || errors.Is(err, syscall.EPERM)
}

// waitGroupDead polls until process group pgid is empty or bound elapses and
// reports whether the group is dead.
func waitGroupDead(pgid int, bound time.Duration) bool {
	return waitGroupDeadWith(pgid, bound, groupAlive)
}

// waitGroupDeadWith returns true on the first observed death without
// re-checking liveness, so a PGID reused right after exit cannot trigger
// a SIGKILL against the replacement group.
func waitGroupDeadWith(pgid int, bound time.Duration, alive func(int) bool) bool {
	deadline := time.Now().Add(bound)
	for {
		if !alive(pgid) {
			return true
		}
		if !time.Now().Before(deadline) {
			return false
		}
		time.Sleep(5 * time.Millisecond)
	}
}

// reapGroupWith signals -pgid (SIGTERM, grace, SIGKILL) and waits out the
// grace for the whole group to die, reporting whether it did. The first
// observed death latches: once the group is observed dead it is never
// re-checked and never SIGKILL'd, because the PGID may already have been
// reused by an unrelated process. reap, when non-nil, collects a started
// child leader's Wait result after the signals so the leader is always
// reaped before return. The caller decides what a surviving group means; the
// record must not come down while it lives.
func reapGroupWith(pgid int, grace time.Duration, reap func()) bool {
	syscall.Kill(-pgid, syscall.SIGTERM)
	dead := waitGroupDead(pgid, grace)
	if !dead {
		syscall.Kill(-pgid, syscall.SIGKILL)
	}
	if reap != nil {
		reap()
	}
	if !dead {
		dead = waitGroupDead(pgid, grace)
	}
	return dead
}

// reapGroup signals -pgid (SIGTERM, grace, SIGKILL) and waits out the bound
// for the group to die, reporting whether it did. The caller decides what a
// surviving group means; the record must not come down while it lives.
func reapGroup(pgid int, grace time.Duration) bool {
	return reapGroupWith(pgid, grace, nil)
}

// looksLikeVerifyArgv reports whether argv is the recorded herder verify
// invocation: the herder binary (any path spelling), the verify op, and (when
// recorded) the exact HerderRunID all appear in argv.
func looksLikeVerifyArgv(args []string, herderRunID string) bool {
	herder, verify, runMatch := false, false, herderRunID == ""
	for _, a := range args {
		if path.Base(a) == "herder" {
			herder = true
		}
		if a == "verify" {
			verify = true
		}
		if herderRunID != "" && a == herderRunID {
			runMatch = true
		}
	}
	return herder && verify && runMatch
}

// groupClass is the ownership verdict for one recorded verify group.
type groupClass int

const (
	// groupMatch: a live member can still be the recorded verify.
	groupMatch groupClass = iota
	// groupUnrelated: the group is provably not the recorded verify (dead,
	// or a reused PGID whose leader's start time excludes the record).
	groupUnrelated
	// groupInconclusive: the listing proves neither; fail closed.
	groupInconclusive
)

// classifyGroup verdicts a recorded group's live members. An empty listing
// of a still-live group is inconclusive (a process-table read can silently
// omit processes), while an empty listing of a dead group is safely
// unrelated. A present group leader decides ownership: it must start within
// [rec.Started-2s, rec.Started+15s], and if it carries a herder verify argv
// for a different run ID it is unrelated. Without a leader, a member carrying
// the exact recorded herder verify argv (started at/after rec.Started-2s)
// matches, members that all predate the window are unrelated, any member
// inside the window matches, and members that only postdate it are
// inconclusive rather than signaled.
func classifyGroup(procs []proc.Process, rec pgidRecord) groupClass {
	if len(procs) == 0 {
		if groupAlive(rec.PGID) {
			return groupInconclusive
		}
		return groupUnrelated
	}
	lo := rec.Started.Add(-2 * time.Second)
	hi := rec.Started.Add(15 * time.Second)
	inWindow := func(t time.Time) bool { return !t.Before(lo) && !t.After(hi) }
	allPredate, anyInWindow, exactVerify := true, false, false
	for _, p := range procs {
		if p.PID == rec.PGID {
			if !inWindow(p.Start) {
				return groupUnrelated
			}
			// A leader running `herder verify` for a different run ID is
			// another verification, even inside a fast PGID reuse window.
			if looksLikeVerifyArgv(p.Args, "") && !looksLikeVerifyArgv(p.Args, rec.HerderRunID) {
				return groupUnrelated
			}
			return groupMatch
		}
		if !p.Start.Before(lo) {
			allPredate = false
			if rec.HerderRunID != "" && looksLikeVerifyArgv(p.Args, rec.HerderRunID) {
				exactVerify = true
			}
		}
		if inWindow(p.Start) {
			anyInWindow = true
		}
	}
	// The leader exited; judge by the remaining members.
	if exactVerify {
		return groupMatch
	}
	if allPredate {
		return groupUnrelated
	}
	if anyInWindow {
		return groupMatch
	}
	return groupInconclusive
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

// verifyGate is one gated herder verify in flight: the started wrapper's
// process group and Wait channel, the temp files capturing its stdout and
// stderr, and the PGID record persisted before the gate was released.
type verifyGate struct {
	pgid       int
	done       chan error
	outFile    *os.File
	errFile    *os.File
	recordPath string
	termGrace  time.Duration
	reaped     bool
}

// cleanup closes and removes the temp output files, tolerating the partial
// setup of a failed start.
func (g *verifyGate) cleanup() {
	for _, f := range []*os.File{g.outFile, g.errFile} {
		if f != nil {
			f.Close()
			os.Remove(f.Name())
		}
	}
}

// reap collects the child leader's Wait result exactly once.
func (g *verifyGate) reap() {
	if !g.reaped {
		<-g.done
		g.reaped = true
	}
}

// failStart undoes a start whose record or magic byte never landed: it
// closes the gate (the wrapper exits 1 on EOF without exec'ing), kills the
// group, reaps the leader, and drops the record and the temp files.
func (g *verifyGate) failStart(w *os.File, cause error) (*verifyGate, error) {
	w.Close()
	syscall.Kill(-g.pgid, syscall.SIGKILL)
	g.reap()
	os.Remove(g.recordPath)
	g.cleanup()
	return nil, cause
}

// startVerifyGate starts one `herder --json verify` under the pre-exec sync
// gate in its own process group, persists the PGID record at recordPath, and
// releases the gate with the magic line. Any failure after the start goes
// through failStart.
func (b *Backend) startVerifyGate(ctx context.Context, recordPath, herderRunID string, args ...string) (*verifyGate, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	r, w, err := os.Pipe()
	if err != nil {
		return nil, fmt.Errorf("verify gate pipe: %w", err)
	}
	cmd := verifyGateCommand(r, b.cfg.Bin, args...)
	cmd.Env = append(verifyEnv(os.Environ()), "HERDER_STATE_DIR="+b.cfg.StateDir)
	cmd.Env = append(cmd.Env, b.cfg.ExtraEnv...)
	g := &verifyGate{done: make(chan error, 1), recordPath: recordPath, termGrace: b.verifyTermGrace()}
	if g.outFile, err = os.CreateTemp(b.cfg.RunDir, ".verify-out-"); err != nil {
		r.Close()
		w.Close()
		return nil, fmt.Errorf("verify stdout file: %w", err)
	}
	if g.errFile, err = os.CreateTemp(b.cfg.RunDir, ".verify-err-"); err != nil {
		r.Close()
		w.Close()
		g.cleanup()
		return nil, fmt.Errorf("verify stderr file: %w", err)
	}
	cmd.Stdout = g.outFile
	cmd.Stderr = g.errFile
	if err := cmd.Start(); err != nil {
		r.Close()
		w.Close()
		g.cleanup()
		return nil, fmt.Errorf("starting herder verify: %w", err)
	}
	// The parent never reads the gate pipe; the wrapper holds the only read end.
	r.Close()
	g.pgid = cmd.Process.Pid
	go func() { g.done <- cmd.Wait() }()
	rec := pgidRecord{PGID: g.pgid, BootID: b.bootID, Started: time.Now().UTC(), RunID: b.cfg.RunID, HerderRunID: herderRunID}
	data, err := json.Marshal(rec)
	if err != nil {
		return g.failStart(w, fmt.Errorf("verify pgid record: %w", err))
	}
	if err := os.MkdirAll(filepath.Dir(recordPath), 0o755); err != nil {
		return g.failStart(w, fmt.Errorf("verify pgid dir: %w", err))
	}
	if err := atomicfile.Write(recordPath, data, 0o644); err != nil {
		return g.failStart(w, fmt.Errorf("persisting verify pgid record: %w", err))
	}
	if _, err := w.Write([]byte("G\n")); err != nil {
		return g.failStart(w, fmt.Errorf("releasing verify gate: %w", err))
	}
	w.Close()
	return g, nil
}

// finishVerify collects a completed verify: lingering background grandchildren
// in the group are reaped and the group's death confirmed before the record
// comes down, then the reply bytes are returned whatever the exit code. A
// group that refuses to die keeps its record and returns an error so no
// concurrent verify can start under a forgotten PGID.
func (g *verifyGate) finishVerify(werr error) ([]byte, error) {
	g.reaped = true // the caller already received the Wait result from done.
	if groupAlive(g.pgid) && !reapGroup(g.pgid, g.termGrace) {
		return nil, fmt.Errorf("herder verify process group %d still alive after cleanup; the PGID record stays for the next resume", g.pgid)
	}
	os.Remove(g.recordPath)
	out, overflow := readCapped(g.outFile, stdoutCap)
	if overflow {
		return out, fmt.Errorf("herder verify: stdout exceeded the %d-byte cap", stdoutCap)
	}
	if werr != nil {
		stderr, _ := readCapped(g.errFile, stderrCap)
		return out, fmt.Errorf("%w: %w: %s", errVerifyExit, werr, strings.TrimSpace(string(stderr)))
	}
	return out, nil
}

// killVerify handles deadline expiry or cancellation: the group is signaled
// (SIGTERM, grace, SIGKILL) and confirmed dead before the record comes down,
// and the child leader is reaped. It returns the parent context's error on
// cancellation and errVerifyTimeout on deadline expiry. A group that refuses
// to die keeps its record and returns an error refusing a concurrent verify.
func (g *verifyGate) killVerify(ctx context.Context) ([]byte, error) {
	if !reapGroupWith(g.pgid, g.termGrace, g.reap) {
		// The group refused to die: keep the record so the next resume
		// reaps it before any new verify, and refuse to settle.
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		return nil, fmt.Errorf("herder verify process group %d still alive after the deadline kill; the PGID record stays and refuses a concurrent verify", g.pgid)
	}
	os.Remove(g.recordPath)
	if ctx.Err() != nil {
		// Ctrl-C: the attempt stays open; the caller returns ctx.Err().
		return nil, ctx.Err()
	}
	return nil, errVerifyTimeout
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
	g, err := b.startVerifyGate(ctx, recordPath, herderRunID, args...)
	if err != nil {
		return nil, err
	}
	defer g.cleanup()
	verifyCtx, cancel := context.WithTimeout(ctx, b.verifyDeadline())
	defer cancel()
	select {
	case werr := <-g.done:
		return g.finishVerify(werr)
	case <-verifyCtx.Done():
		// A process that already exited wins over the deadline.
		select {
		case werr := <-g.done:
			return g.finishVerify(werr)
		default:
		}
		return g.killVerify(ctx)
	}
}

// ReapOrphanVerifies terminates any surviving herder verify process groups
// recorded from a killed drover invocation on the same boot: for each record
// with a matching bootID whose PGID is still alive it classifies group
// ownership (a herder verify argv, or the group leader's start time inside
// the record's window), logs one line, sends SIGTERM, waits out the grace,
// sends SIGKILL, and removes the record only once the group is confirmed
// dead. A live group provably unrelated to the record (a reused PGID) has
// its stale record logged and removed without signaling anything. A group
// whose ownership is inconclusive, one that refuses to die, and a
// process-table read error all keep the record and return an error refusing
// a concurrent verify, because none of them can prove the recorded verify
// is gone. Records from dead PGIDs, older boots or unreadable files are
// deleted without signaling anything.
func ReapOrphanVerifies(runDir, bootID string, stderr io.Writer) error {
	return reapOrphanVerifies(runDir, bootID, stderr, defaultVerifyTermGrace, proc.Group)
}

// reapOrphanVerifies is ReapOrphanVerifies with the process-group lister
// injected, so the fail-closed read-error and inconclusive-listing paths are
// exercisable in a test.
func reapOrphanVerifies(runDir, bootID string, stderr io.Writer, grace time.Duration, groupOf func(int) ([]proc.Process, error)) error {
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
		procs, err := groupOf(rec.PGID)
		if err != nil {
			// Fail closed: an unreadable process table cannot prove the
			// recorded verify is gone, so the record stays and the error
			// refuses a concurrent verify.
			return fmt.Errorf("reap orphan verifies: reading process group %d (run %s, herder run %s): %w; keeping the record and refusing a concurrent verify",
				rec.PGID, rec.RunID, rec.HerderRunID, err)
		}
		switch classifyGroup(procs, rec) {
		case groupInconclusive:
			// Fail closed: the listing can neither prove the recorded
			// verify gone nor identify the live group as unrelated (an
			// empty listing of a still-live group, or leaderless members
			// that only postdate the record). The record stays, nothing
			// is signaled, and the error refuses a concurrent verify.
			return fmt.Errorf("reap orphan verifies: process group %d (run %s, herder run %s) is still alive but its ownership is inconclusive; keeping the record and refusing a concurrent verify",
				rec.PGID, rec.RunID, rec.HerderRunID)
		case groupUnrelated:
			fmt.Fprintf(stderr, "drover: verify PGID %d (run %s, herder run %s, started %s) no longer matches a herder verify process; removing the stale record without signaling\n",
				rec.PGID, rec.RunID, rec.HerderRunID, rec.Started.Format(time.RFC3339))
			os.Remove(path)
			continue
		case groupMatch:
		}
		fmt.Fprintf(stderr, "drover: reaping orphan herder verify process group %d (run %s, herder run %s, started %s)\n",
			rec.PGID, rec.RunID, rec.HerderRunID, rec.Started.Format(time.RFC3339))
		if !reapGroup(rec.PGID, grace) {
			return fmt.Errorf("reap orphan verifies: process group %d (run %s, herder run %s) still alive after SIGKILL; keeping the record and refusing a concurrent verify",
				rec.PGID, rec.RunID, rec.HerderRunID)
		}
		os.Remove(path)
	}
	return nil
}
