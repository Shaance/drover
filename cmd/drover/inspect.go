package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/Shaance/drover/internal/checkout"
	"github.com/Shaance/drover/internal/engine"
	"github.com/Shaance/drover/internal/proc"
)

// inspectRun resolves the [run] argument shared by result and logs and reads
// its meta; the returned code is -1 on success, else the exit code to return.
func inspectRun(pos []string, stateDir string, stderr io.Writer) (resolvedRun, *meta, int) {
	var runArg string
	if len(pos) == 1 {
		runArg = pos[0]
	}
	res, err := resolveRun(runArg, len(pos) == 1, "", stateDir)
	if err != nil {
		return resolvedRun{}, nil, fail(stderr, 2, "%v", err)
	}
	if res.repo != "" {
		fmt.Fprintf(stderr, "drover: run %s is in repo %s\n", res.id, res.repo)
	}
	m, err := readMeta(res.dir)
	if err != nil {
		return resolvedRun{}, nil, fail(stderr, 1, "%v", err)
	}
	return res, m, -1
}

// cmdResult prints a finished run's persisted result.json: exact stored bytes
// plus a trailing newline, only for meta status "ok" with a free lock.
func cmdResult(args []string, stdout, stderr io.Writer) int {
	var cli resultCLI
	if code := parseCommandArgs("result", args, &cli, stdout, stderr); code >= 0 {
		return code
	}
	var pos []string
	if cli.Run != nil {
		pos = []string{*cli.Run}
	}
	stateDir, err := stateDir()
	if err != nil {
		return fail(stderr, 2, "%v", err)
	}
	res, m, code := inspectRun(pos, stateDir, stderr)
	if code >= 0 {
		return code
	}
	held, _, _ := proc.Probe(lockPath(res.dir))
	if held || m.Status != "ok" {
		if held || m.Status == "running" {
			return fail(stderr, 1, "run %s is still running; drover result shows finished runs only (drover status %s)", res.id, res.id)
		}
		return fail(stderr, 1, "run %s has status %q; drover result shows finished (ok) runs only, never a stale result.json (drover status %s)", res.id, m.Status, res.id)
	}
	data, err := os.ReadFile(filepath.Join(res.dir, "result.json"))
	if err != nil {
		if os.IsNotExist(err) {
			return fail(stderr, 1, "run %s has no result.json (status %s)", res.id, m.Status)
		}
		return fail(stderr, 1, "%v", err)
	}
	writeBytesLine(stdout, data)
	return 0
}

// cmdLogs shows one call's output tail, report or worktree diff, delegating
// to the run's recorded herder binary and store and to read-only git.
func cmdLogs(args []string, stdout, stderr io.Writer) int {
	var cli logsCLI
	if code := parseCommandArgs("logs", args, &cli, stdout, stderr); code >= 0 {
		return code
	}
	var pos []string
	if cli.Run != nil {
		pos = []string{*cli.Run}
	}
	sel := cli.Call
	if sel == "" {
		return fail(stderr, 2, "logs: --call <id-or-label> is required")
	}
	if cli.Tail != "" && (cli.Report || cli.Diff) || cli.Report && cli.Diff {
		return fail(stderr, 2, "logs: --tail, --report and --diff are mutually exclusive")
	}
	stateDir, err := stateDir()
	if err != nil {
		return fail(stderr, 2, "%v", err)
	}
	res, m, code := inspectRun(pos, stateDir, stderr)
	if code >= 0 {
		return code
	}
	s, err := buildSnapshot(res.dir, res.id, time.Now(), false)
	if err != nil {
		return fail(stderr, 1, "%v", err)
	}
	c, err := resolveCall(s, sel)
	if err != nil {
		return fail(stderr, 2, "%v", err)
	}
	if cli.Diff {
		return logsDiff(m, c, res.dir, c.diffBase(m.baseSHA()), stdout, stderr)
	}
	mode := "tail"
	if cli.Report {
		mode = "report"
	}
	tail := 40
	if cli.Tail != "" {
		n, err := strconv.Atoi(cli.Tail)
		if err != nil || n < 1 || n > 1000 {
			return fail(stderr, 2, "bad --tail %q: want 1..1000", cli.Tail)
		}
		tail = n
	}
	return logsCall(res.dir, m, c, mode, tail, stdout, stderr)
}

// resolveCall resolves --call <sel> across the snapshot's non-superseded calls
// in order: exact herder run ID, then exact path, then exact label — refusing
// an ambiguous label with the matching paths, never guessing.
func resolveCall(s *snapshot, sel string) (*callView, error) {
	var heads []*callView
	for _, c := range s.Calls {
		if !c.Superseded {
			heads = append(heads, c)
		}
	}
	var byID, byPath *callView
	for _, c := range heads {
		if byID == nil && c.HerderRunID != "" && c.HerderRunID == sel {
			byID = c
		}
		if byPath == nil && c.Path == sel {
			byPath = c
		}
	}
	if byID != nil {
		return byID, nil
	}
	if byPath != nil {
		return byPath, nil
	}
	var matched []*callView
	for _, c := range heads {
		if c.Label != "" && c.Label == sel {
			matched = append(matched, c)
		}
	}
	if len(matched) == 1 {
		return matched[0], nil
	}
	paths := make([]string, 0, len(matched))
	for _, c := range matched {
		paths = append(paths, c.Path)
	}
	if len(matched) > 1 {
		return nil, fmt.Errorf("label %q is ambiguous, matches %s; pass a path or herder run ID", sel, strings.Join(paths, " "))
	}
	return nil, fmt.Errorf("no call matches %q (by herder run ID, path or label)", sel)
}

// herderData runs a read-only herder command against the run's recorded store
// (HERDER_STATE_DIR set) and returns data; a report rejection's data.report.message returns with nil error.
func herderData(m *meta, op, runID string, extra ...string) (json.RawMessage, string, error) {
	args := append([]string{"--json", op, runID, "--repo", m.Repo}, extra...)
	cmd := exec.Command(m.HerderBin, args...)
	cmd.Env = append(os.Environ(), "HERDER_STATE_DIR="+m.HerderStateDir)
	var out, errBuf bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &errBuf
	runErr := cmd.Run()
	var env struct {
		OK    bool            `json:"ok"`
		Data  json.RawMessage `json:"data"`
		Error string          `json:"error"`
	}
	if err := json.Unmarshal(out.Bytes(), &env); err != nil {
		return nil, "", fmt.Errorf("herder %s %s: unreadable reply: %v", op, runID, err)
	}
	if runErr != nil || !env.OK {
		var d map[string]json.RawMessage
		var rep map[string]string
		if op == "report" && json.Unmarshal(env.Data, &d) == nil && json.Unmarshal(d["report"], &rep) == nil && rep["message"] != "" {
			return nil, rep["message"], nil
		}
		if env.Error == "" {
			env.Error = fmt.Sprintf("%v: %s", runErr, strings.TrimSpace(errBuf.String()))
		}
		return nil, "", fmt.Errorf("herder %s %s: %s", op, runID, env.Error)
	}
	return env.Data, "", nil
}

// settledReport returns the bytes of the report file the settle line of the
// call's headline attempt recorded, nil when none or unreadable. CallState does
// not project the report field, so the journal line is read directly.
func settledReport(runDir string, c *callView) []byte {
	data, err := os.ReadFile(filepath.Join(runDir, "journal.jsonl"))
	if err != nil {
		return nil
	}
	var rel string
	for _, ln := range strings.Split(string(data), "\n") {
		var l struct {
			Type, Key, Report string
			Attempt           int
		}
		if json.Unmarshal([]byte(ln), &l) == nil && l.Type == "settle" && l.Key == c.Key && l.Attempt == c.Attempt && l.Report != "" {
			rel = l.Report
		}
	}
	if rel == "" {
		return nil
	}
	clean := filepath.Clean(filepath.FromSlash(rel))
	if filepath.IsAbs(clean) || clean == ".." || strings.HasPrefix(clean, ".."+string(filepath.Separator)) {
		return nil
	}
	f, err := os.OpenInRoot(runDir, clean)
	if err != nil {
		return nil
	}
	defer f.Close()
	if fi, err := f.Stat(); err != nil || !fi.Mode().IsRegular() {
		return nil
	}
	data, err = io.ReadAll(f)
	if err != nil {
		return nil
	}
	return data
}

// logsCall prints the call's output tail (herder status --tail N, extracting
// data.tail.lines) or report (the settled report file when recorded and
// present, else the herder report). Missing data gets a plain-English message.
func logsCall(runDir string, m *meta, c *callView, mode string, tail int, stdout, stderr io.Writer) int {
	if mode == "report" {
		if data := settledReport(runDir, c); data != nil {
			writeBytesLine(stdout, data)
			return 0
		}
	}
	if c.HerderRunID == "" {
		fmt.Fprintf(stdout, "call %s has no herder run yet (queued or never dispatched); nothing to show\n", c.Path)
		return 0
	}
	op, extra := "status", []string{"--tail", strconv.Itoa(tail)}
	if mode == "report" {
		op, extra = "report", nil
	}
	data, repMsg, err := herderData(m, op, c.HerderRunID, extra...)
	if err != nil {
		return fail(stderr, 1, "%v", err)
	}
	if mode == "report" {
		var d struct {
			Report *struct {
				Content string `json:"content"`
			} `json:"report"`
		}
		if json.Unmarshal(data, &d) != nil || d.Report == nil || d.Report.Content == "" {
			msg := fmt.Sprintf("no report recorded for call %s (herder run %s) yet", c.Path, c.HerderRunID)
			if repMsg != "" {
				msg = fmt.Sprintf("call %s (herder run %s): %s", c.Path, c.HerderRunID, repMsg)
			}
			fmt.Fprintln(stdout, msg)
			return 0
		}
		fmt.Fprintln(stdout, d.Report.Content)
		return 0
	}
	var d struct {
		Tail *struct {
			Lines []string `json:"lines"`
		} `json:"tail"`
	}
	if json.Unmarshal(data, &d) != nil || d.Tail == nil || len(d.Tail.Lines) == 0 {
		fmt.Fprintf(stdout, "no output recorded for call %s (herder run %s): no stream recorded or nothing written yet\n", c.Path, c.HerderRunID)
		return 0
	}
	for _, ln := range d.Tail.Lines {
		fmt.Fprintln(stdout, ln)
	}
	return 0
}

// callBaseSHA is the commit a call's worktree must be compared against: the
// base the call itself was cut from — the direct call's own base commit, or
// the composed commit a base-pinned review (agent(..., base=C)) ran in — or
// the run's pinned HEAD for a legacy journal without one. One rule for the
// diff and land views, so the read-only and landing paths cannot disagree.
func callBaseSHA(cs engine.CallState, fallback string) string {
	if cs.Direct != nil && cs.Direct.BaseSHA != "" {
		return cs.Direct.BaseSHA
	}
	if cs.BaseSHA != "" {
		return cs.BaseSHA
	}
	return fallback
}

// diffBase is the commit this call's worktree must be diffed against: the
// base projected onto the view when the snapshot was built, else the run's
// pinned HEAD for a legacy journal. Reading it from the view keeps the diff
// on the same journal frame as the snapshot, so a live resume's newer attempt
// can never swap the base out from under a resolved call.
func (c *callView) diffBase(fallback string) string {
	if c.baseSHA != "" {
		return c.baseSHA
	}
	return fallback
}

// logsDiff prints the call's worktree diff against base (the call's own base
// commit, or the run's pinned HEAD for a legacy journal): tracked diff plus
// every untracked file. The worktree comes from the settled call's recorded
// path, or — in flight — from run.json when worktree_managed and source_repo
// matches meta.Repo canonically. The diff is read-only: a snapshot commit a
// `git gc --prune=now` has taken is unpacked into a scratch object directory,
// never restored into the repository's own object database.
func logsDiff(m *meta, c *callView, runDir, base string, stdout, stderr io.Writer) int {
	wt, state := c.Worktree, "recorded at settle"
	if wt == "" && c.HerderRunID != "" && m.HerderStateDir != "" {
		if data, err := os.ReadFile(filepath.Join(m.HerderStateDir, "runs", c.HerderRunID, "run.json")); err == nil {
			var rj struct {
				Repo            string `json:"repo"`
				SourceRepo      string `json:"source_repo"`
				WorktreeManaged bool   `json:"worktree_managed"`
			}
			want, werr := canonicalRepo(m.Repo)
			if json.Unmarshal(data, &rj) == nil && rj.WorktreeManaged && rj.Repo != "" && rj.SourceRepo != "" && werr == nil {
				if got, gerr := canonicalRepo(rj.SourceRepo); gerr == nil && got == want {
					wt, state = rj.Repo, "live (herder run.json, worktree_managed)"
				}
			}
		}
	}
	if wt == "" {
		return fail(stderr, 1, "call %s has no worktree (only implement() calls produce one); nothing to diff", c.Path)
	}
	fmt.Fprintf(stdout, "call %s · worktree %s (%s)\n", c.Path, wt, state)
	fmt.Fprintf(stdout, "tracked diff vs %s:\n", base)
	packPath, err := packPathForBase(runDir, m, base)
	if err != nil {
		return fail(stderr, 1, "%v", err)
	}
	diff, err := checkout.ReadOnlyDiffTracked(context.Background(), wt, base, runDir, packPath)
	if err != nil {
		return fail(stderr, 1, "%v", err)
	}
	if len(bytes.TrimSpace(diff)) == 0 {
		fmt.Fprintln(stdout, "(no tracked changes)")
	} else {
		writeBytesLine(stdout, diff)
	}
	out, err := gitReadOnly(wt, untrackedListing...)
	if err != nil {
		return fail(stderr, 1, "%v", err)
	}
	var untracked []string
	for _, p := range strings.Split(string(out), "\x00") {
		if p != "" {
			untracked = append(untracked, p)
		}
	}
	fmt.Fprintf(stdout, "untracked files (%d):\n", len(untracked))
	root, rerr := os.OpenRoot(wt)
	if rerr != nil {
		return fail(stderr, 1, "logs --diff: open worktree: %v", rerr)
	}
	defer root.Close()
	for _, p := range untracked {
		fmt.Fprintf(stdout, "--- %s ---\n", p)
		rel := filepath.FromSlash(p)
		info, err := root.Lstat(rel)
		if err != nil {
			fmt.Fprintf(stdout, "(unreadable: %v)\n", err)
			continue
		}
		if info.Mode()&os.ModeSymlink != 0 {
			if target, lerr := root.Readlink(rel); lerr != nil {
				fmt.Fprintf(stdout, "(unreadable symlink: %v)\n", lerr)
			} else {
				fmt.Fprintf(stdout, "symlink -> %s\n", target)
			}
		} else if !info.Mode().IsRegular() {
			fmt.Fprintf(stdout, "(%s; skipped)\n", info.Mode())
		} else if f, err := root.Open(rel); err != nil {
			fmt.Fprintf(stdout, "(unreadable: %v)\n", err)
		} else {
			fi, serr := f.Stat()
			if serr != nil || !fi.Mode().IsRegular() {
				f.Close()
				fmt.Fprintf(stdout, "(non-regular or changed; skipped)\n")
				continue
			}
			buf, readErr := io.ReadAll(io.LimitReader(f, 64*1024))
			f.Close()
			if readErr != nil {
				fmt.Fprintf(stdout, "(read error: %v)\n", readErr)
				continue
			}
			if bytes.IndexByte(buf, 0) >= 0 {
				fmt.Fprintf(stdout, "<binary file, %d bytes>\n", fi.Size())
			} else {
				writeBytesLine(stdout, buf)
				if fi.Size() > 64*1024 {
					fmt.Fprintf(stdout, "(truncated at 64 KiB of %d bytes)\n", fi.Size())
				}
			}
		}
	}
	return 0
}

// untrackedListing is the one read-only git listing this package needs from
// internal/checkout: a worktree's untracked, non-ignored paths, NUL-delimited.
var untrackedListing = []string{"ls-files", "--others", "--exclude-standard", "-z"}

// gitReadOnly runs the untracked listing in dir under internal/checkout's
// isolation: inherited GIT_* stripped, optional locks off, hooks (including
// repo-configured named hooks) and fsmonitor disabled, literal pathspecs.
// Refusing any other command is load-bearing rather than defensive: the narrow
// export carries no scratch index and no filter overrides, so a `diff` or
// `status` through it would read the repo's real index and run its filter
// drivers.
func gitReadOnly(dir string, args ...string) ([]byte, error) {
	if !slices.Equal(args, untrackedListing) {
		return nil, fmt.Errorf("git %s: refused: only the untracked listing is available here", strings.Join(args, " "))
	}
	return checkout.UntrackedFiles(context.Background(), dir)
}

// writeBytesLine writes data plus a trailing newline when not already
// newline-terminated.
func writeBytesLine(w io.Writer, data []byte) {
	w.Write(data)
	if len(data) == 0 || data[len(data)-1] != '\n' {
		fmt.Fprintln(w)
	}
}
