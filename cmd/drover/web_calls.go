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
	"time"

	"github.com/Shaance/drover/internal/checkout"
)

// tailResponse is GET .../tail and the SSE "tail" event payload. Events is the
// drawer's parsed Activity timeline (herder's additive tail.events, or lines
// parsed here for an older herder binary); Lines stays for the Raw JSONL
// escape hatch, and HooksHidden counts the hook lines/events left out of the
// default Activity filter.
type tailResponse struct {
	CallPath    string      `json:"call_path"`
	HerderRunID string      `json:"herder_run_id"`
	State       string      `json:"state"`
	NoStream    bool        `json:"no_stream"`
	Lines       []string    `json:"lines"`
	Events      []tailEvent `json:"events"`
	HooksHidden int         `json:"hooks_hidden,omitempty"`
	Message     string      `json:"message,omitempty"`
}

// tailEvent is one parsed step in the drawer's Activity timeline. Kind is one
// of tool, think, message, todo, error, hook or lifecycle; Status is running,
// ok or error when the producer reported one.
type tailEvent struct {
	TS         string `json:"ts,omitempty"`
	Kind       string `json:"kind"` // tool|think|message|todo|error|hook|lifecycle
	Name       string `json:"name"`
	Summary    string `json:"summary"`
	Detail     string `json:"detail,omitempty"`
	Status     string `json:"status,omitempty"` // running|ok|error
	DurationMs *int64 `json:"duration_ms,omitempty"`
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

// herderTail is one herder `status --tail` data.tail payload. Events is a
// pointer so an explicitly empty array (every row was hook plumbing) is
// distinguishable from an older herder that emitted no events key at all.
type herderTail struct {
	Lines       []string
	Events      *[]tailEvent
	HooksHidden int `json:"hooks_hidden"`
}

// decodeHerderTail reads the data.tail block of one herder status reply, nil
// when the reply does not decode or carries no tail.
func decodeHerderTail(data json.RawMessage) *herderTail {
	var env struct{ Tail *herderTail }
	if json.Unmarshal(data, &env) != nil {
		return nil
	}
	return env.Tail
}

// decodeHerderReport reads the report markdown out of one herder report reply,
// "" when the reply carries no report.
func decodeHerderReport(data json.RawMessage) string {
	var env struct {
		Report *struct {
			Content string `json:"content"`
		} `json:"report"`
	}
	if json.Unmarshal(data, &env) != nil || env.Report == nil {
		return ""
	}
	return env.Report.Content
}

// buildTail answers one call's bounded live tail through the run's recorded
// herder; a queued call or empty stream is a clean no_stream. Herder's
// structured tail.events pass straight through; an older herder that emits
// only lines gets them parsed here, so the Activity drawer always works.
func (s *webServer) buildTail(wr *webRun, c *callView, lines int) tailResponse {
	resp := tailResponse{
		CallPath: c.Path, HerderRunID: c.HerderRunID, State: string(c.State),
		Lines: []string{}, Events: []tailEvent{},
	}
	if c.HerderRunID == "" {
		resp.NoStream, resp.Message = true, "no worker stream yet"
		return resp
	}
	data, _, err := herderData(wr.m, "status", c.HerderRunID, "--tail", strconv.Itoa(lines))
	if err != nil {
		resp.NoStream, resp.Message = true, err.Error()
		return resp
	}
	tail := decodeHerderTail(data)
	if tail == nil {
		resp.NoStream, resp.Message = true, "no output recorded yet"
		return resp
	}
	resp.Lines = append(resp.Lines, tail.Lines...)
	resp.HooksHidden = tail.HooksHidden
	if tail.Events != nil {
		// Modern herder: tail.events is authoritative, even when explicitly
		// empty (every row was hook plumbing counted in hooks_hidden), so the
		// raw lines are never re-parsed over it and hooks_hidden stands.
		resp.Events = append(resp.Events, (*tail.Events)...)
	} else if len(tail.Lines) > 0 {
		// Legacy herder emitted no events key: parse the raw lines here.
		resp.Events, resp.HooksHidden = parseTailLines(tail.Lines)
	}
	if len(resp.Events) == 0 && len(resp.Lines) == 0 && resp.HooksHidden == 0 {
		resp.NoStream, resp.Message = true, "no output recorded yet"
	}
	return resp
}

// parseTailLines is the backward-compatible Activity fallback for an older
// herder binary: it turns raw event-stream lines into timeline steps. Lines
// are herder-capped (at 500 characters, cut mid-JSON), so a full line is
// decoded as JSON and a truncated one falls back to safe quoted-field
// extraction. Hook plumbing (checkpoint:hook_run, notice) becomes kind "hook"
// and is counted in hooks_hidden so the default Activity filter hides it.
func parseTailLines(lines []string) (events []tailEvent, hooksHidden int) {
	events = make([]tailEvent, 0, len(lines))
	for _, ln := range lines {
		ev := parseTailLine(ln)
		if ev.Kind == "hook" {
			hooksHidden++
		}
		events = append(events, ev)
	}
	return events, hooksHidden
}

// rawTailEvent is the union of the event-stream shapes herder records (Vibe's
// message/reasoning/effect/checkpoint/notice and Codex's item.*), kept local
// to the tail fallback. Unknown fields are ignored on purpose.
type rawTailEvent struct {
	Type      string  `json:"type"`
	Title     string  `json:"title"`
	Text      string  `json:"text"`
	Kind      string  `json:"kind"`
	Message   string  `json:"message"`
	Summary   string  `json:"summary"`
	Status    string  `json:"status"`
	Time      string  `json:"time"`
	GenStatus string  `json:"generationStatus"`
	CreatedAt float64 `json:"createdAt"`
	Content   []struct {
		Text string `json:"text"`
	} `json:"content"`
	Detail *struct {
		Input *struct {
			Command string `json:"command"`
			Todos   []struct {
				Content string `json:"content"`
				Status  string `json:"status"`
			} `json:"todos"`
		} `json:"input"`
		Display *struct {
			Summary string  `json:"summary"`
			Message string  `json:"message"`
			Content *string `json:"content"`
		} `json:"display"`
	} `json:"detail"`
	Item *struct {
		Type     string `json:"type"`
		Tool     string `json:"tool"`
		Command  string `json:"command"`
		Text     string `json:"text"`
		ExitCode *int   `json:"exit_code"`
	} `json:"item"`
	State *struct {
		Status     string  `json:"status"`
		OutputText string  `json:"outputText"`
		DurationMs float64 `json:"durationMs"`
	} `json:"state"`
}

// parseTailLine decodes one raw event-stream line: full JSON decoding first,
// then (for a line herder truncated mid-object) quoted-field extraction.
func parseTailLine(ln string) tailEvent {
	var raw rawTailEvent
	if json.Unmarshal([]byte(ln), &raw) == nil && (raw.Type != "" || raw.Title != "" || raw.Summary != "") {
		return raw.event()
	}
	return parseTruncatedTailLine(ln)
}

// tailKindWord reports whether a type word is already a timeline kind, so an
// already-normalized line passes through untouched.
func tailKindWord(typ string) (string, bool) {
	switch typ {
	case "tool", "think", "message", "todo", "error", "hook", "lifecycle":
		return typ, true
	}
	return "", false
}

// event maps a decoded event-stream record onto a timeline step. A record
// whose type is already a timeline kind word (an already-normalized producer
// or a test fixture) keeps that kind and its summary.
func (raw *rawTailEvent) event() tailEvent {
	ev := tailEvent{TS: raw.timestamp(), Name: raw.Title, Status: raw.status(), DurationMs: raw.durationMs()}
	summary, detail := first(raw.displayText(), raw.Summary), ""
	// A full legacy message line carries its text in content parts, which the
	// kind-word passthrough (summary fields only) would drop, so it falls
	// through to the switch's message case instead.
	if kind, known := tailKindWord(raw.Type); known && !(raw.Type == "message" && raw.contentText() != "") {
		ev.Kind, ev.Summary = kind, summary
		if ev.Name == "" {
			ev.Name = first(raw.Title, kind)
		}
		return ev
	}
	switch raw.Type {
	case "effect":
		ev.Kind, summary, detail = "tool", raw.displayText(), raw.outputText()
		if raw.Title == "vibe.todo" {
			ev.Kind, detail = "todo", raw.todoChecklist()
		}
		if ev.Status == "error" {
			ev.Kind = "error"
		}
	case "reasoning":
		ev.Kind, summary, detail = "think", raw.Text, raw.Text
	case "message":
		ev.Kind, summary, detail = "message", raw.contentText(), raw.contentText()
	case "checkpoint":
		if raw.Kind == "hook_run" {
			ev.Kind, ev.Name, summary, ev.Status = "hook", "checkpoint", raw.Message, ""
		}
	case "notice":
		ev.Kind, summary, ev.Status = "hook", raw.Message, ""
	case "item.started", "item.completed":
		if it := raw.Item; it != nil {
			ev.Kind, ev.Name = "tool", first(it.Tool, it.Type)
			summary = first(it.Command, it.Text)
			if it.Type == "agent_message" {
				ev.Kind = "message"
			}
			if raw.Type == "item.started" {
				ev.Status = "running"
			} else if it.ExitCode != nil && *it.ExitCode != 0 {
				ev.Status, ev.Kind = "error", "error"
			}
		}
	}
	if ev.Kind == "" {
		ev.Kind, summary = "lifecycle", first(summary, raw.Type)
	}
	if ev.Name == "" {
		ev.Name = ev.Kind
	}
	ev.Summary, ev.Detail = summary, detail
	return ev
}

// first returns the first non-empty string.
func first(vals ...string) string {
	for _, v := range vals {
		if v != "" {
			return v
		}
	}
	return ""
}

// timestamp renders the recorded event time (an epoch-ms createdAt, else a
// clock or RFC3339 string) as HH:MM:SS.
func (raw *rawTailEvent) timestamp() string {
	if raw.CreatedAt > 0 {
		return time.UnixMilli(int64(raw.CreatedAt)).Format("15:04:05")
	}
	if raw.Time == "" {
		return ""
	}
	for _, layout := range []string{time.RFC3339Nano, "15:04:05"} {
		if t, err := time.Parse(layout, raw.Time); err == nil {
			return t.Format("15:04:05")
		}
	}
	return raw.Time
}

// displayText is the event's one-line summary from the producer's display
// block, else the record's own text or notice message.
func (raw *rawTailEvent) displayText() string {
	if d := raw.Detail; d != nil && d.Display != nil {
		if s := first(d.Display.Summary, d.Display.Message); s != "" {
			return s
		}
	}
	return first(raw.Message, raw.Text)
}

// outputText is the expandable panel text: an effect's recorded output, else
// the content block, the command it ran, or the record's text.
func (raw *rawTailEvent) outputText() string {
	out := ""
	if raw.State != nil {
		out = raw.State.OutputText
	}
	if out == "" && raw.Detail != nil && raw.Detail.Display != nil && raw.Detail.Display.Content != nil {
		out = *raw.Detail.Display.Content
	}
	if out == "" && raw.Detail != nil && raw.Detail.Input != nil {
		out = raw.Detail.Input.Command
	}
	return first(out, raw.Text)
}

// todoChecklist renders vibe.todo's checklist as one "status content" line per
// item, which the drawer's Agent plan card parses back.
func (raw *rawTailEvent) todoChecklist() string {
	var lines []string
	if raw.Detail != nil && raw.Detail.Input != nil {
		for _, t := range raw.Detail.Input.Todos {
			lines = append(lines, t.Status+" "+t.Content)
		}
	}
	return strings.Join(lines, "\n")
}

// contentText extracts a message event's text: Vibe's content parts, else the
// record's plain text.
func (raw *rawTailEvent) contentText() string {
	for _, p := range raw.Content {
		if p.Text != "" {
			return p.Text
		}
	}
	return raw.Text
}

// status normalizes the producer's in-flight/completed/failed markers onto the
// drawer's running|ok|error vocabulary.
func (raw *rawTailEvent) status() string {
	if raw.State != nil {
		if s := normalizeTailStatus(raw.State.Status); s != "" {
			return s
		}
	}
	return normalizeTailStatus(first(raw.Status, raw.GenStatus))
}

// normalizeTailStatus maps one producer status word onto running|ok|error.
func normalizeTailStatus(s string) string {
	switch s {
	case "in_progress", "running", "pending":
		return "running"
	case "completed", "complete", "ok", "success":
		return "ok"
	case "failed", "error", "errored", "cancelled":
		return "error"
	}
	return ""
}

// durationMs reads the producer's duration in milliseconds, rounded.
func (raw *rawTailEvent) durationMs() *int64 {
	if raw.State == nil || raw.State.DurationMs <= 0 {
		return nil
	}
	n := int64(raw.State.DurationMs + 0.5)
	return &n
}

// parseTruncatedTailLine recovers a timeline step from a line herder cut
// mid-JSON (its 500-character tail cap), using only quoted-field extraction so
// a broken object still yields its type, title, summary and status.
func parseTruncatedTailLine(ln string) tailEvent {
	ev := tailEvent{Kind: "lifecycle", Name: quotedField(ln, "title"), Status: truncatedStatus(ln)}
	switch typ := quotedField(ln, "type"); typ {
	case "effect":
		ev.Kind, ev.Summary = "tool", quotedField(ln, "summary")
		if ev.Name == "vibe.todo" {
			ev.Kind = "todo"
		}
	case "reasoning":
		ev.Kind, ev.Summary = "think", quotedField(ln, "text")
	case "message":
		ev.Kind, ev.Summary = "message", quotedField(ln, "text")
	case "checkpoint":
		if quotedField(ln, "kind") == "hook_run" {
			ev.Kind, ev.Summary = "hook", quotedField(ln, "message")
		}
	case "notice":
		ev.Kind, ev.Summary = "hook", quotedField(ln, "message")
	case "item.started", "item.completed":
		ev.Kind, ev.Name = "tool", first(quotedField(ln, "tool"), "item")
		ev.Summary = quotedField(ln, "command")
		if typ == "item.started" {
			ev.Status = "running"
		} else if truncatedExitCode(ln) != 0 {
			ev.Status, ev.Kind = "error", "error"
		}
	}
	ev.Summary = first(ev.Summary, quotedField(ln, "summary"))
	ev.Name = first(ev.Name, ev.Kind)
	return ev
}

// truncatedExitCode reads a command's exit code from a line herder cut
// mid-JSON, whether the producer encoded "exit_code" as a JSON string or a
// bare number. It reports 0 when the key is absent, not an integer, or cut
// off before the value ended.
func truncatedExitCode(ln string) int64 {
	if s := quotedField(ln, "exit_code"); s != "" {
		n, _ := strconv.ParseInt(s, 10, 64)
		return n
	}
	needle := `"exit_code"`
	for from := 0; ; {
		i := strings.Index(ln[from:], needle)
		if i < 0 {
			return 0
		}
		i += from
		from = i + len(needle)
		rest := strings.TrimLeft(ln[from:], " \t")
		if !strings.HasPrefix(rest, ":") {
			continue
		}
		rest = strings.TrimLeft(rest[1:], " \t")
		end := 0
		if end < len(rest) && rest[end] == '-' {
			end++
		}
		digits := end
		for end < len(rest) && rest[end] >= '0' && rest[end] <= '9' {
			end++
		}
		if end == digits {
			continue
		}
		n, err := strconv.ParseInt(rest[:end], 10, 64)
		if err != nil {
			continue
		}
		return n
	}
}

// truncatedStatus reads a status marker out of a truncated line.
func truncatedStatus(ln string) string {
	return normalizeTailStatus(first(quotedField(ln, "status"), quotedField(ln, "generationStatus")))
}

// quotedField extracts the string value of "key" in raw JSON text, reporting
// "" when the key is absent, its value is not a string, or the line was cut
// before the closing quote. It stays lenient on purpose: it is the fallback
// for lines whose JSON is truncated mid-object, so it never errors and never
// panics on malformed input.
//
// A truncated line can hold the key name as a *value* earlier in the object
// (`"type":"text"` before `"text":"..."`), so every occurrence is tried until
// one is followed by a colon and a string literal.
func quotedField(ln, key string) string {
	needle := `"` + key + `"`
	for from := 0; ; {
		i := strings.Index(ln[from:], needle)
		if i < 0 {
			return ""
		}
		i += from
		from = i + len(needle)
		rest := strings.TrimLeft(ln[from:], " \t")
		if !strings.HasPrefix(rest, ":") {
			continue
		}
		rest = strings.TrimLeft(rest[1:], " \t")
		if !strings.HasPrefix(rest, `"`) {
			continue
		}
		if v, ok := quotedValue(rest[1:]); ok {
			return v
		}
	}
}

// quotedValue decodes a JSON string body (after the opening quote) from a
// possibly truncated line. ok is false when the value's closing quote was cut
// off before any text, so the caller keeps looking for a later field.
func quotedValue(rest string) (string, bool) {
	var b strings.Builder
	for j := 0; j < len(rest); j++ {
		switch c := rest[j]; c {
		case '\\':
			if j+1 >= len(rest) {
				return "", false
			}
			j++
			switch rest[j] {
			case 'n':
				b.WriteByte('\n')
			case 't':
				b.WriteByte('\t')
			case 'r':
				b.WriteByte('\r')
			case 'u':
				// \uXXXX needs four hex digits the tail cap may have cut, so a
				// short escape ends the value rather than yielding garbage.
				if j+4 >= len(rest) {
					return b.String(), true
				}
				var r rune
				if _, err := fmt.Sscanf(rest[j+1:j+5], "%04x", &r); err != nil {
					return b.String(), true
				}
				b.WriteRune(r)
				j += 4
			default:
				b.WriteByte(rest[j])
			}
		case '"':
			return b.String(), true
		default:
			b.WriteByte(c)
		}
	}
	return b.String(), b.Len() > 0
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
		if content := decodeHerderReport(data); content != "" {
			resp.Source, resp.Markdown = "herder", content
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

// handleDiff answers the call's worktree diff against the call's own base
// commit (the run's pinned HEAD for a legacy journal): tracked diff plus
// untracked files, read through os.OpenRoot so symlinks are never followed
// and reads stay inside the worktree (64 KiB cap).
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
	// A dirty-base run's snapshot commit and a composed base a base-pinned
	// packet was cut from are both unreferenced, so a `git gc --prune=now`
	// may have taken them: the diff unpacks the run's own pack into a scratch
	// object directory, leaving the repository's object database untouched.
	base := c.diffBase(m.baseSHA())
	packPath, err := packPathForBase(wr.dir, m, base)
	if err != nil {
		respondErr(w, http.StatusBadGateway, err.Error())
		return
	}
	diff, err := checkout.ReadOnlyDiffTracked(r.Context(), wt, base, wr.dir, packPath)
	if err != nil {
		respondErr(w, http.StatusBadGateway, err.Error())
		return
	}
	resp := diffResponse{CallPath: c.Path, Worktree: wt, WorktreeSource: source, BaseHead: base, TrackedDiff: string(diff), Untracked: []untrackedFile{}}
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
