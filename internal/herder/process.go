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

// shieldScript is the signal-shielding wrapper every herder process starts
// through: an ignored signal survives exec, so Ctrl-C, a terminal hangup and
// Ctrl-\ reach only drover. The resume's orphan matching recognizes this
// exact prefix.
const shieldScript = `trap "" INT HUP QUIT; exec "$0" "$@"`

// mutatorBound bounds how long a cancelled context waits for a mutator.
const mutatorBound = 2 * time.Minute

// Class is a herder process class: mutators are never killed by drover, observers are killed
// on cancel, and the resume orphan gate waits for mutators. The op list owns the op-to-class rule.
type Class int

const (
	NoClass Class = iota
	Observer
	Mutator
)

// op is a herder operation with its process class; run builds the argv from
// it, so each op is spelled once and cannot drift from its class.
type op struct {
	name string
	cls  Class
}

var (
	opDispatch = op{"dispatch", Mutator}
	opResume   = op{"resume", Mutator}
	opStop     = op{"stop", Mutator}
	opWait     = op{"wait", Observer}
	opStatus   = op{"status", Observer}
	opReport   = op{"report", Observer}
)

// ops lists every op drover starts; ProcessClass scans it for foreign argv.
var ops = []op{opDispatch, opResume, opStop, opWait, opStatus, opReport}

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

// classOf returns the class of a spelled op name, NoClass for a word drover
// never starts.
func classOf(name string) Class {
	for _, o := range ops {
		if o.name == name {
			return o.cls
		}
	}
	return NoClass
}

// ProcessClass classifies a process argv as a herder mutator or observer, only for the exact
// forms `<herder> --json <op>` and `/bin/sh -c <shield> <herder> --json <op>`; otherwise NoClass.
func ProcessClass(args []string, bin string) Class {
	if len(args) >= 3 && args[0] == bin && args[1] == "--json" {
		return classOf(args[2])
	}
	if len(args) >= 6 && args[0] == "/bin/sh" && args[1] == "-c" && args[2] == shieldScript &&
		args[3] == bin && args[4] == "--json" {
		return classOf(args[5])
	}
	return NoClass
}

// withStateDir sets HERDER_STATE_DIR to the run's recorded state root,
// replacing any ambient value; the resume boundary refuses a run without one,
// so dir is never empty.
func withStateDir(env []string, dir string) []string {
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
// and waits for it in the op's class (see Class). The wait is bounded at bound
// (production passes mutatorBound); on expiry the process is left running for
// orphan handling and the context error returns without reading the captured
// stdout, which returns only on a joined path. The exit code is never read.
func (b *Backend) run(ctx context.Context, bound time.Duration, o op, args ...string) ([]byte, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	argv := append([]string{"-c", shieldScript, b.cfg.Bin, "--json", o.name}, args...)
	cmd := exec.Command("/bin/sh", argv...)
	cmd.Env = withStateDir(os.Environ(), b.cfg.StateDir)
	out := &limitWriter{cap: stdoutCap}
	errBuf := &limitWriter{cap: stderrCap}
	cmd.Stdout = out
	cmd.Stderr = errBuf
	if err := cmd.Start(); err != nil {
		return nil, fmt.Errorf("starting herder %s: %w", o.name, err)
	}
	done := make(chan error, 1)
	go func() { done <- cmd.Wait() }()
	waitErr := func(err error) error {
		if out.overflow {
			return fmt.Errorf("herder %s: stdout exceeded the %d-byte cap", o.name, stdoutCap)
		}
		if err != nil {
			return fmt.Errorf("herder %s: %w: %s", o.name, err, strings.TrimSpace(errBuf.buf.String()))
		}
		return nil
	}
	select {
	case err := <-done:
		return out.buf.Bytes(), waitErr(err)
	case <-ctx.Done():
		if o.cls == Observer {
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
