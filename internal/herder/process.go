package herder

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"os/exec"
	"strings"
	"time"
)

// stdoutCap and stderrCap bound what one herder process can make drover buffer.
const (
	stdoutCap = 64 << 20
	stderrCap = 1 << 20
)

// ShieldScript is the signal-shielding wrapper every herder process starts
// through: an ignored signal survives exec, so Ctrl-C, a terminal hangup and
// Ctrl-\ reach only drover. The resume's orphan matching recognizes this
// exact prefix.
const ShieldScript = `trap "" INT HUP QUIT; exec "$0" "$@"`

// mutatorBound bounds how long a cancelled context waits for a mutator.
const mutatorBound = 2 * time.Minute

// class is a herder process class: observers (wait, report, status) are
// cancellable at any time; mutators (dispatch, resume, stop) are never
// killed by drover.
type class int

const (
	observer class = iota
	mutator
)

// limitWriter caps what it stores and reports whether more was written.
type limitWriter struct {
	buf      bytes.Buffer
	cap      int
	overflow bool
}

func (w *limitWriter) Write(p []byte) (int, error) {
	if w.buf.Len()+len(p) > w.cap {
		w.overflow = true
		if room := w.cap - w.buf.Len(); room > 0 {
			w.buf.Write(p[:room])
		}
		return len(p), nil
	}
	return w.buf.Write(p)
}

// subcommand names the herder operation: every argv starts "--json <op>".
func subcommand(args []string) string {
	return args[1]
}

// withStateDir sets HERDER_STATE_DIR to the run's recorded state root.
func withStateDir(env []string, dir string) []string {
	if dir == "" {
		return env
	}
	out := make([]string, 0, len(env)+1)
	for _, kv := range env {
		if strings.HasPrefix(kv, "HERDER_STATE_DIR=") {
			continue
		}
		out = append(out, kv)
	}
	return append(out, "HERDER_STATE_DIR="+dir)
}

// run starts one herder process through the SIGINT-shielding shell wrapper
// and waits for it. On cancellation an observer is killed at once; a mutator
// is never killed: the wait is bounded at bound (production passes
// mutatorBound), then the process is left running for orphan handling. Captured
// stdout returns only on a joined path, so the pipe copy can no longer write
// the buffer; on the bound's expiry the context error returns without reading
// it. The exit code is never read.
func (b *Backend) run(ctx context.Context, cls class, bound time.Duration, args ...string) ([]byte, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	what := subcommand(args)
	argv := append([]string{"-c", ShieldScript, b.cfg.Bin}, args...)
	cmd := exec.Command("/bin/sh", argv...)
	cmd.Env = withStateDir(os.Environ(), b.cfg.StateDir)
	out := &limitWriter{cap: stdoutCap}
	errBuf := &limitWriter{cap: stderrCap}
	cmd.Stdout = out
	cmd.Stderr = errBuf
	if err := cmd.Start(); err != nil {
		return nil, fmt.Errorf("starting herder %s: %w", what, err)
	}
	done := make(chan error, 1)
	go func() { done <- cmd.Wait() }()
	waitErr := func(err error) error {
		if out.overflow {
			return fmt.Errorf("herder %s: stdout exceeded the %d-byte cap", what, stdoutCap)
		}
		if err != nil {
			return fmt.Errorf("herder %s: %w: %s", what, err, strings.TrimSpace(errBuf.buf.String()))
		}
		return nil
	}
	select {
	case err := <-done:
		return out.buf.Bytes(), waitErr(err)
	case <-ctx.Done():
		if cls == observer {
			_ = cmd.Process.Kill()
			<-done
			return out.buf.Bytes(), ctx.Err()
		}
		select {
		case <-done:
			return out.buf.Bytes(), ctx.Err()
		case <-time.After(bound):
			// The mutator outlives the bound: leave it running for the next
			// resume's orphan handling and do not read the buffer the pipe
			// copy may still be writing.
			return nil, ctx.Err()
		}
	}
}
