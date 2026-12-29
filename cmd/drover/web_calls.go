package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"

	"github.com/Shaance/drover/internal/checkout"
)

// tailResponse is GET .../tail and the SSE "tail" event payload.
type tailResponse struct {
	CallPath    string   `json:"call_path"`
	HerderRunID string   `json:"herder_run_id"`
	State       string   `json:"state"`
	NoStream    bool     `json:"no_stream"`
	Lines       []string `json:"lines"`
	Message     string   `json:"message,omitempty"`
}

// reportResponse is GET .../report.
type reportResponse struct {
	CallPath string          `json:"call_path"`
	Source   string          `json:"source"`
	Markdown string          `json:"markdown"`
	Value    json.RawMessage `json:"value,omitempty"`
	Verify   json.RawMessage `json:"verify,omitempty"`
	Message  string          `json:"message,omitempty"`
}

// diffResponse is GET .../diff.
type diffResponse struct {
	CallPath       string          `json:"call_path"`
	Worktree       string          `json:"worktree"`
	WorktreeSource string          `json:"worktree_source"`
	BaseHead       string          `json:"base_head"`
	TrackedDiff    string          `json:"tracked_diff"`
	Untracked      []untrackedFile `json:"untracked"`
}

// untrackedFile is one untracked worktree file in a diff response.
type untrackedFile struct {
	Path      string `json:"path"`
	Kind      string `json:"kind"`
	Size      int64  `json:"size"`
	Truncated bool   `json:"truncated,omitempty"`
	Content   string `json:"content,omitempty"`
	Target    string `json:"target,omitempty"`
}

func (s *webServer) handleTail(w http.ResponseWriter, r *http.Request) {
	wr, c, ok := s.resolveCallHTTP(w, r)
	if !ok {
		return
	}
	n := 120
	if q := r.URL.Query().Get("lines"); q != "" {
		var err error
		if n, err = strconv.Atoi(q); err != nil || n < 1 || n > 1000 {
			respondErr(w, http.StatusBadRequest, "bad lines: want 1..1000")
			return
		}
	}
	respondJSON(w, s.buildTail(wr, c, n))
}

// buildTail answers one call's bounded live tail through the run's recorded
// herder; a queued call or empty stream is a clean no_stream.
func (s *webServer) buildTail(wr *webRun, c *callView, lines int) tailResponse {
	resp := tailResponse{CallPath: c.Path, HerderRunID: c.HerderRunID, State: string(c.State), Lines: []string{}}
	if c.HerderRunID == "" {
		resp.NoStream, resp.Message = true, "no worker stream yet"
		return resp
	}
	data, _, err := herderData(wr.m, "status", c.HerderRunID, "--tail", strconv.Itoa(lines))
	if err != nil {
		resp.NoStream, resp.Message = true, err.Error()
		return resp
	}
	var d struct {
		Tail *struct{ Lines []string }
	}
	if json.Unmarshal(data, &d) != nil || d.Tail == nil || len(d.Tail.Lines) == 0 {
		resp.NoStream, resp.Message = true, "no output recorded yet"
		return resp
	}
	resp.Lines = d.Tail.Lines
	return resp
}

func (s *webServer) handleReport(w http.ResponseWriter, r *http.Request) {
	wr, c, ok := s.resolveCallHTTP(w, r)
	if !ok {
		return
	}
	respondJSON(w, s.buildReport(wr, c))
}

// buildReport answers the settled report first (the journal's recorded file,
// read contained inside the run dir), else the live herder report; value and
// verify ALWAYS come from the headline settle line when one exists.
func (s *webServer) buildReport(wr *webRun, c *callView) reportResponse {
	resp := reportResponse{CallPath: c.Path, Source: "none"}
	value, verify := settlePayload(wr.dir, c)
	resp.Value, resp.Verify = value, verify
	if data := settledReport(wr.dir, c); data != nil {
		resp.Source, resp.Markdown = "settled", string(data)
		return resp
	}
	if c.HerderRunID == "" {
		resp.Message = "no report yet"
		return resp
	}
	data, repMsg, err := herderData(wr.m, "report", c.HerderRunID)
	switch {
	case err != nil:
		resp.Message = err.Error()
	case repMsg != "":
		resp.Message = repMsg
	default:
		var d struct {
			Report *struct{ Content string }
		}
		if json.Unmarshal(data, &d) == nil && d.Report != nil && d.Report.Content != "" {
			resp.Source, resp.Markdown = "herder", d.Report.Content
		} else {
			resp.Message = "no report recorded yet"
		}
	}
	return resp
}

// settlePayload returns the value and verify of the call's headline settle
// line, raw as journaled (nil when absent).
func settlePayload(runDir string, c *callView) (value, verify json.RawMessage) {
	data, err := os.ReadFile(filepath.Join(runDir, "journal.jsonl"))
	if err != nil {
		return nil, nil
	}
	for _, ln := range strings.Split(string(data), "\n") {
		var l struct {
			Type, Key string
			Attempt   int
			Value     json.RawMessage `json:"value"`
			Verify    json.RawMessage `json:"verify"`
		}
		if json.Unmarshal([]byte(ln), &l) == nil && l.Type == "settle" && l.Key == c.Key && l.Attempt == c.Attempt {
			value, verify = l.Value, l.Verify
		}
	}
	if len(value) == 0 {
		value = nil
	}
	if len(verify) == 0 {
		verify = nil
	}
	return value, verify
}

// handleDiff answers the call's worktree diff against the run's pinned HEAD:
// tracked diff plus untracked files, read through os.OpenRoot so symlinks are
// never followed and reads stay inside the worktree (64 KiB cap).
func (s *webServer) handleDiff(w http.ResponseWriter, r *http.Request) {
	wr, c, ok := s.resolveCallHTTP(w, r)
	if !ok {
		return
	}
	m := wr.m
	wt, source := c.Worktree, "recorded at settle"
	if wt == "" && c.HerderRunID != "" && m.HerderStateDir != "" {
		// In flight: the herder run's own record, accepted only when it is
		// worktree-managed and its source_repo is this run's repo.
		if data, err := os.ReadFile(filepath.Join(m.HerderStateDir, "runs", c.HerderRunID, "run.json")); err == nil {
			var rj struct {
				Repo            string `json:"repo"`
				SourceRepo      string `json:"source_repo"`
				WorktreeManaged bool   `json:"worktree_managed"`
			}
			want, werr := canonicalRepo(m.Repo)
			if json.Unmarshal(data, &rj) == nil && rj.WorktreeManaged && rj.Repo != "" && rj.SourceRepo != "" && werr == nil {
				if got, gerr := canonicalRepo(rj.SourceRepo); gerr == nil && got == want {
					wt, source = rj.Repo, "live (herder run.json, worktree_managed)"
				}
			}
		}
	}
	if wt == "" {
		respondErr(w, http.StatusNotFound, fmt.Sprintf("call %s has no worktree; nothing to diff", c.Path))
		return
	}
	diff, err := checkout.DiffTracked(r.Context(), wt, m.Pin.Head)
	if err != nil {
		respondErr(w, http.StatusBadGateway, err.Error())
		return
	}
	resp := diffResponse{CallPath: c.Path, Worktree: wt, WorktreeSource: source, BaseHead: m.Pin.Head, TrackedDiff: string(diff), Untracked: []untrackedFile{}}
	out, err := gitReadOnly(wt, "ls-files", "--others", "--exclude-standard", "-z")
	if err != nil {
		respondErr(w, http.StatusBadGateway, err.Error())
		return
	}
	root, err := os.OpenRoot(wt)
	if err != nil {
		respondErr(w, http.StatusBadGateway, err.Error())
		return
	}
	defer root.Close()
	for _, p := range strings.Split(string(out), "\x00") {
		if p == "" {
			continue
		}
		if uf, uok := readUntracked(root, p); uok {
			resp.Untracked = append(resp.Untracked, uf)
		}
	}
	respondJSON(w, resp)
}

// readUntracked reads one untracked file inside root: symlink reported as its
// target (never followed), binary flagged, text capped at 64 KiB. Non-regular
// files skipped; Stat and truncation come from the fd, not a stale Lstat.
func readUntracked(root *os.Root, path string) (untrackedFile, bool) {
	rel := filepath.FromSlash(path)
	info, err := root.Lstat(rel)
	if err != nil {
		return untrackedFile{}, false
	}
	uf := untrackedFile{Path: path, Size: info.Size()}
	switch {
	case info.Mode()&os.ModeSymlink != 0:
		uf.Kind = "symlink"
		if target, lerr := root.Readlink(rel); lerr == nil {
			uf.Target = target
		}
	case !info.Mode().IsRegular():
		return untrackedFile{}, false
	default:
		f, err := root.Open(rel)
		if err != nil {
			return untrackedFile{}, false
		}
		defer f.Close()
		fi, serr := f.Stat()
		if serr != nil || !fi.Mode().IsRegular() {
			return untrackedFile{}, false
		}
		uf.Size = fi.Size()
		buf, rerr := io.ReadAll(io.LimitReader(f, 64*1024+1))
		if rerr != nil {
			return untrackedFile{}, false
		}
		if bytes.IndexByte(buf, 0) >= 0 {
			uf.Kind = "binary"
		} else {
			uf.Kind, uf.Truncated = "text", len(buf) > 64*1024
			if uf.Truncated {
				buf = buf[:64*1024]
			}
			uf.Content = string(buf)
		}
	}
	return uf, true
}
