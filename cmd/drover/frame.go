package main

import (
	"encoding/json"
	"fmt"
	"io"
	"os"
	"strings"

	"golang.org/x/sys/unix"
)

func summarizeOverflow(rows []*callView) string {
	var queued, ok, nulls, other int
	var slowest *callView
	for _, c := range rows {
		switch c.State {
		case stQueued:
			queued++
		case stOK:
			ok++
			if slowest == nil || c.ElapsedS > slowest.ElapsedS {
				slowest = c
			}
		case stSchemaNull:
			nulls++
			if slowest == nil || c.ElapsedS > slowest.ElapsedS {
				slowest = c
			}
		case stRunning, stCorrecting, stFailed, stVerifyFailed, stUnresolved:
			other++
			if slowest == nil || c.ElapsedS > slowest.ElapsedS {
				slowest = c
			}
		default:
			other++
			if slowest == nil || c.ElapsedS > slowest.ElapsedS {
				slowest = c
			}
		}
	}
	var parts []string
	if queued > 0 {
		parts = append(parts, fmt.Sprintf("%d queued", queued))
	}
	if ok > 0 {
		parts = append(parts, fmt.Sprintf("%d ok", ok))
	}
	if nulls > 0 {
		parts = append(parts, fmt.Sprintf("%d null after retry", nulls))
	}
	if other > 0 {
		parts = append(parts, fmt.Sprintf("%d other", other))
	}
	line := "… " + strings.Join(parts, " · ")
	if slowest != nil {
		name := sanitizeCallLabel(slowest.Label)
		if name == "" {
			name = slowest.Path
		}
		line += fmt.Sprintf(" (slowest %s %s)", name, ageString(secs(slowest.ElapsedS)))
	}
	return line
}

func footerLines(s *snapshot, o renderOpts) []string {
	if o.Run {
		var out []string
		if s.Alive && s.Status == "running" {
			out = append(out, fmt.Sprintf("ctrl-c pauses the run (workers keep running) · drover status %s --watch in another terminal", s.RunID))
		}
		if len(o.InFlight) > 0 {
			out = append(out, "herder runs in flight: "+strings.Join(o.InFlight, " "))
		}
		return out
	}
	if o.Watch {
		return []string{fmt.Sprintf("watching every %s · ctrl-c exits the watcher · herder stop <id> stops a worker", o.Interval)}
	}
	switch s.action() {
	case actCheckUnresolved:
		return []string{fmt.Sprintf("check interrupted launch: herder status %s · unresolved calls are not auto-retried on resume (inspect and start a new run or reroute)", s.firstUnresolvedRef())}
	case actResumeOrphaned:
		return []string{fmt.Sprintf("run: drover resume %s (drover exited)", s.RunID)}
	case actInspectDebris:
		return []string{fmt.Sprintf("inspect crash debris: no meta.json, %d call(s) open or failed in the journal; drover resume needs meta.json", s.debrisCount())}
	case actResumeInterrupted:
		line := fmt.Sprintf("run: drover resume %s collects the open calls", s.RunID)
		if s.Counts.Failed > 0 {
			line += fmt.Sprintf(" · %d failed", s.Counts.Failed)
		}
		if s.Counts.VerifyFailed > 0 {
			line += fmt.Sprintf(" · %d verify failed (terminal)", s.Counts.VerifyFailed)
		}
		return []string{line}
	case actInspectVerify:
		return []string{fmt.Sprintf("inspect the failed verification worktree(s) (terminal; not retried on resume): drover status %s", s.RunID)}
	case actInspectVerifyAndResume:
		return []string{fmt.Sprintf("inspect the failed verification worktree(s) (terminal; not retried on resume): drover status %s · run: drover resume %s retries the failed calls", s.RunID, s.RunID)}
	case actResumeFailed:
		return []string{fmt.Sprintf("run: drover resume %s retries the failed calls", s.RunID)}
	case actCheckError:
		return []string{fmt.Sprintf("check the run error; drover resume %s retries open calls", s.RunID)}
	case actNone, actWaitIdle, actWait, actCompletedOK:
	}
	// actWaitIdle, actWait and any other live run keep the watch hint, except
	// on compact TTY where the routine watch:/json: line is noise; actionable
	// recovery hints above are always kept.
	if s.Alive && !o.Compact {
		return []string{fmt.Sprintf("watch: drover status %s --watch · json: drover status %s --json", s.RunID, s.RunID)}
	}
	return nil
}

// oneLine flattens error text to a single capped line for row glosses.
func oneLine(s string, max int) string {
	s = strings.Join(strings.Fields(s), " ")
	r := []rune(s)
	if len(r) > max {
		s = string(r[:max-1]) + "…"
	}
	return s
}

func truncateLines(out string, width int) string {
	var b strings.Builder
	for _, ln := range strings.Split(strings.TrimSuffix(out, "\n"), "\n") {
		r := []rune(ln)
		if len(r) > width {
			ln = string(r[:width-1]) + "…"
		}
		b.WriteString(ln + "\n")
	}
	return b.String()
}

// boundFrame caps a frame to maxLines, keeping the header and replacing the
// tail with an ellipsis, so a repaint never overflows the terminal.
func boundFrame(out string, maxLines int) string {
	lines := strings.Split(strings.TrimSuffix(out, "\n"), "\n")
	if len(lines) <= maxLines || maxLines < 2 {
		return out
	}
	lines = append(lines[:maxLines-1], fmt.Sprintf("… %d more lines", len(lines)-maxLines+1))
	return strings.Join(lines, "\n") + "\n"
}

// isTTY reports whether w is a terminal that understands ANSI cursor
// movement. TERM=dumb gets the plain line mode instead.
func isTTY(w io.Writer) bool {
	f, ok := w.(*os.File)
	if !ok {
		return false
	}
	st, err := f.Stat()
	if err != nil {
		return false
	}
	return st.Mode()&os.ModeCharDevice != 0 && os.Getenv("TERM") != "dumb"
}

// termHeight returns the terminal's line count, 24 when unknown.
func termHeight(f *os.File) int {
	if ws, err := unix.IoctlGetWinsize(int(f.Fd()), unix.TIOCGWINSZ); err == nil && ws.Row > 0 {
		return int(ws.Row)
	}
	return 24
}

// termWidth returns the terminal's column count, 80 when unknown. Rendered
// TTY lines are truncated to it so a line never wraps and breaks the
// cursor-up repaint accounting, which counts newlines, not physical rows.
func termWidth(f *os.File) int {
	if ws, err := unix.IoctlGetWinsize(int(f.Fd()), unix.TIOCGWINSZ); err == nil && ws.Col > 0 {
		return int(ws.Col)
	}
	return 80
}

// repaint replaces the previous frame (prev lines) with out in place: cursor
// up, clear to end of screen, draw. No color codes are ever emitted, so
// NO_COLOR needs no special case.
func repaint(w io.Writer, prev *int, out string) {
	if *prev > 0 {
		fmt.Fprintf(w, "\x1b[%dA\x1b[J", *prev)
	}
	fmt.Fprint(w, out)
	*prev = strings.Count(out, "\n")
}

// writeJSON writes one compact snapshot object; --watch --json writes one per
// tick as NDJSON.
func writeJSON(w io.Writer, s *snapshot) error {
	b, err := json.Marshal(s)
	if err != nil {
		return err
	}
	_, err = fmt.Fprintln(w, string(b))
	return err
}
