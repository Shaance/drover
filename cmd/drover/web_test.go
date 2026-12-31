package main

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/Shaance/drover/internal/checkout"
	"github.com/Shaance/drover/internal/herdertest"
	"github.com/Shaance/drover/internal/proc"
	"github.com/Shaance/drover/internal/routes"
)

// webTestServer starts the dashboard handler on a loopback httptest server.
func webTestServer(t *testing.T, e *cliEnv) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(newWebHandler(e.stateDir))
	t.Cleanup(srv.Close)
	return srv
}

// webGet issues one GET and returns status, headers and body.
func webGet(t *testing.T, srv *httptest.Server, path string) (int, http.Header, []byte) {
	t.Helper()
	resp, err := srv.Client().Get(srv.URL + path)
	if err != nil {
		t.Fatalf("GET %s: %v", path, err)
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatalf("GET %s body: %v", path, err)
	}
	return resp.StatusCode, resp.Header, body
}

// webCraftRun writes a run directory directly under the test state dir.
func webCraftRun(t *testing.T, e *cliEnv, id string, m *meta, journal ...string) string {
	t.Helper()
	return craftRun(t, e, id, m, journal...)
}

// ---- security boundaries ----

// TestWebReadOnlyMethodGuard: anything but GET/HEAD gets 405 with Allow.
func TestWebReadOnlyMethodGuard(t *testing.T) {
	t.Parallel()

	e := newCLIEnv(t, herdertest.Scenario{})
	srv := webTestServer(t, e)
	for _, method := range []string{"POST", "PUT", "DELETE", "PATCH"} {
		req, err := http.NewRequest(method, srv.URL+"/api/runs", nil)
		if err != nil {
			t.Fatal(err)
		}
		resp, err := srv.Client().Do(req)
		if err != nil {
			t.Fatalf("%s: %v", method, err)
		}
		resp.Body.Close()
		if resp.StatusCode != http.StatusMethodNotAllowed {
			t.Errorf("%s /api/runs: status %d, want 405", method, resp.StatusCode)
		}
		if allow := resp.Header.Get("Allow"); allow != "GET, HEAD" {
			t.Errorf("%s /api/runs: Allow %q, want %q", method, allow, "GET, HEAD")
		}
	}
	// GET and HEAD still work.
	if code, _, _ := webGet(t, srv, "/api/runs"); code != 200 {
		t.Errorf("GET /api/runs: status %d, want 200", code)
	}
	req, _ := http.NewRequest(http.MethodHead, srv.URL+"/", nil)
	resp, err := srv.Client().Do(req)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != 200 {
		t.Errorf("HEAD /: status %d, want 200", resp.StatusCode)
	}
}

// TestWebRejectsForeignHost: a non-loopback Host (DNS rebinding) gets 403
// before any route, API or stream, is served.
func TestWebRejectsForeignHost(t *testing.T) {
	t.Parallel()

	e := newCLIEnv(t, herdertest.Scenario{})
	srv := webTestServer(t, e)
	for _, host := range []string{"evil.example.com", "evil.example.com:8080", "192.168.1.10", "127.0.0.1.evil.example.com"} {
		for _, path := range []string{"/", "/api/runs", "/api/events"} {
			req, err := http.NewRequest(http.MethodGet, srv.URL+path, nil)
			if err != nil {
				t.Fatal(err)
			}
			req.Host = host
			resp, err := srv.Client().Do(req)
			if err != nil {
				t.Fatalf("Host %s %s: %v", host, path, err)
			}
			resp.Body.Close()
			if resp.StatusCode != http.StatusForbidden {
				t.Errorf("Host %q %s: status %d, want 403", host, path, resp.StatusCode)
			}
		}
	}
	// Loopback spellings pass.
	for _, host := range []string{"127.0.0.1", "localhost", "localhost:1234", "[::1]", "[::1]:99"} {
		req, _ := http.NewRequest(http.MethodGet, srv.URL+"/api/runs", nil)
		req.Host = host
		resp, err := srv.Client().Do(req)
		if err != nil {
			t.Fatalf("Host %s: %v", host, err)
		}
		resp.Body.Close()
		if resp.StatusCode != 200 {
			t.Errorf("Host %q: status %d, want 200", host, resp.StatusCode)
		}
	}
}

// TestWebSecurityHeaders: every response carries the CSP, nosniff and
// referrer headers, on success and error alike.
func TestWebSecurityHeaders(t *testing.T) {
	t.Parallel()

	e := newCLIEnv(t, herdertest.Scenario{})
	srv := webTestServer(t, e)
	for _, path := range []string{"/", "/style.css", "/app.js", "/api/runs", "/api/runs/nope", "/nope"} {
		code, hdr, _ := webGet(t, srv, path)
		if hdr.Get("Content-Security-Policy") != "default-src 'self'; style-src 'self' 'unsafe-inline'" {
			t.Errorf("%s (status %d): CSP %q", path, code, hdr.Get("Content-Security-Policy"))
		}
		if hdr.Get("X-Content-Type-Options") != "nosniff" {
			t.Errorf("%s (status %d): X-Content-Type-Options %q", path, code, hdr.Get("X-Content-Type-Options"))
		}
		if hdr.Get("Referrer-Policy") != "no-referrer" {
			t.Errorf("%s (status %d): Referrer-Policy %q", path, code, hdr.Get("Referrer-Policy"))
		}
	}
}

// TestWebRejectsTraversalAndSymlink: run IDs that escape or alias the runs
// directory get 400; a missing run gets 404.
func TestWebRejectsTraversalAndSymlink(t *testing.T) {
	t.Parallel()

	e := newCLIEnv(t, herdertest.Scenario{})
	srv := webTestServer(t, e)
	// Encoded traversal reaches the handler as one segment and is refused.
	for _, path := range []string{
		"/api/runs/..%2F..%2Fetc%2Fpasswd",
		"/api/runs/%2E%2E%2Fescape",
		"/api/runs/..%2Fescape/result",
	} {
		if code, _, _ := webGet(t, srv, path); code != http.StatusBadRequest {
			t.Errorf("GET %s: status %d, want 400", path, code)
		}
	}
	// A raw .. in the path is refused by the wrap before ServeMux could
	// redirect it.
	req, _ := http.NewRequest(http.MethodGet, srv.URL+"/api/runs/../escape", nil)
	resp, err := srv.Client().Do(req)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusBadRequest {
		t.Errorf("raw .. path: status %d, want 400", resp.StatusCode)
	}
	// A symlinked run directory is refused even though it resolves inside.
	real := webCraftRun(t, e, "real-run", &meta{Status: "ok", ScriptName: "w.star"})
	link := filepath.Join(e.stateDir, "runs", "link-run")
	if err := os.Symlink(real, link); err != nil {
		t.Skipf("symlink: %v", err)
	}
	if code, _, _ := webGet(t, srv, "/api/runs/link-run"); code != http.StatusBadRequest {
		t.Errorf("symlinked run: status %d, want 400", code)
	}
	// A missing run is 404, not 400.
	if code, _, _ := webGet(t, srv, "/api/runs/20260101-000000-0000"); code != http.StatusNotFound {
		t.Errorf("missing run: status %d, want 404", code)
	}
}

// TestWebResultConflictOnNonOK: result.json is served only for a finished ok
// run — never while running, never for a non-ok status, even when a stale
// result.json sits in the directory.
func TestWebResultConflictOnNonOK(t *testing.T) {
	t.Parallel()

	e := newCLIEnv(t, herdertest.Scenario{})
	srv := webTestServer(t, e)
	stale := []byte(`{"ready":["p1"]}`)
	// Error run with a leftover result.json: 409, never the stale bytes.
	errDir := webCraftRun(t, e, "run-err", &meta{Status: "error", ScriptName: "w.star"})
	mustWrite(t, filepath.Join(errDir, "result.json"), stale)
	if code, _, body := webGet(t, srv, "/api/runs/run-err/result"); code != http.StatusConflict {
		t.Errorf("error run: status %d, want 409 (body %s)", code, body)
	}
	// Running run with the lock held: 409.
	runDir := webCraftRun(t, e, "run-live", &meta{Status: "running", ScriptName: "w.star"})
	mustWrite(t, filepath.Join(runDir, "result.json"), stale)
	lock, err := proc.TryLock(lockPath(runDir))
	if err != nil {
		t.Fatal(err)
	}
	defer lock.Close()
	if code, _, _ := webGet(t, srv, "/api/runs/run-live/result"); code != http.StatusConflict {
		t.Errorf("running run: status %d, want 409", code)
	}
	// Finished ok run: 200 with the exact stored bytes.
	okDir := webCraftRun(t, e, "run-ok", &meta{Status: "ok", ScriptName: "w.star"})
	mustWrite(t, filepath.Join(okDir, "result.json"), stale)
	code, hdr, body := webGet(t, srv, "/api/runs/run-ok/result")
	if code != 200 {
		t.Fatalf("ok run: status %d, want 200", code)
	}
	if string(body) != string(stale) {
		t.Errorf("ok run: body %q, want the exact result.json bytes %q", body, stale)
	}
	if ct := hdr.Get("Content-Type"); ct != "application/json" {
		t.Errorf("ok run: Content-Type %q, want application/json", ct)
	}
	// Finished ok run without result.json: 404.
	webCraftRun(t, e, "run-nores", &meta{Status: "ok", ScriptName: "w.star"})
	if code, _, _ := webGet(t, srv, "/api/runs/run-nores/result"); code != http.StatusNotFound {
		t.Errorf("ok run without result.json: status %d, want 404", code)
	}
}

// ---- static assets and SPA ----

func TestWebStaticAndSPA(t *testing.T) {
	t.Parallel()

	e := newCLIEnv(t, herdertest.Scenario{})
	srv := webTestServer(t, e)
	for _, tc := range []struct{ path, wantCT, wantBody string }{
		{"/", "text/html", "<!DOCTYPE html>"},
		{"/style.css", "text/css", "--bg: #F6F4EF"},
		{"/app.js", "text/javascript", "normalizeRunSummary"},
		{"/runs/20261228-234851-60c0", "text/html", "<!DOCTYPE html>"},
	} {
		code, hdr, body := webGet(t, srv, tc.path)
		if code != 200 {
			t.Errorf("GET %s: status %d, want 200", tc.path, code)
			continue
		}
		if ct := hdr.Get("Content-Type"); !strings.HasPrefix(ct, tc.wantCT) {
			t.Errorf("GET %s: Content-Type %q, want prefix %q", tc.path, ct, tc.wantCT)
		}
		if !strings.Contains(string(body), tc.wantBody) {
			t.Errorf("GET %s: body missing %q", tc.path, tc.wantBody)
		}
	}
	if code, _, _ := webGet(t, srv, "/nope.js"); code != http.StatusNotFound {
		t.Errorf("GET /nope.js: status %d, want 404", code)
	}
}

// cssRuleDecls returns the declarations of the rule whose selector is exactly
// selector (matched at a line start, so compound selectors and pseudo-classes
// do not collide), as a property -> value map. Testing the declared behavior
// this way — not the rule's exact text — keeps the assertion stable across
// cosmetic restyles and declaration reordering.
func cssRuleDecls(t *testing.T, css, selector string) map[string]string {
	t.Helper()
	needle := selector + " {"
	search := 0
	for {
		i := strings.Index(css[search:], needle)
		if i < 0 {
			t.Fatalf("style.css has no rule for selector %q", selector)
		}
		i += search
		if i == 0 || css[i-1] == '\n' {
			body := css[i+len(needle):]
			end := strings.Index(body, "}")
			if end < 0 {
				t.Fatalf("style.css rule for %q is unterminated", selector)
			}
			decls := map[string]string{}
			for _, d := range strings.Split(body[:end], ";") {
				prop, val, ok := strings.Cut(d, ":")
				if !ok {
					continue
				}
				decls[strings.TrimSpace(prop)] = strings.TrimSpace(val)
			}
			return decls
		}
		search = i + 1
	}
}

// TestWebAssetsWaveCUxFixes: the served assets carry the Wave C UX fixes —
// unbroken check commands wrap inside their card instead of bleeding into the
// neighbour, the failed verify card prints the failing command once, a failing
// check's captured output renders as a bounded tail, and Activity timestamps
// format as single-line HH:MM:SS with the full ISO string in the tooltip. The
// JS anchors are the behavioral hooks; the CSS assertions check the declaration
// that produces each fixed behavior, not the rule's exact text, so a cosmetic
// restyle cannot break them.
func TestWebAssetsWaveCUxFixes(t *testing.T) {
	t.Parallel()

	e := newCLIEnv(t, herdertest.Scenario{})
	srv := webTestServer(t, e)
	code, _, appJS := webGet(t, srv, "/app.js")
	if code != 200 {
		t.Fatalf("GET /app.js: status %d", code)
	}
	code, _, styleCSS := webGet(t, srv, "/style.css")
	if code != 200 {
		t.Fatalf("GET /style.css: status %d", code)
	}
	js := string(appJS)
	for _, want := range []string{
		"function fmtActTs",    // ISO-8601 collapses to HH:MM:SS
		"ts.short !== ts.full", // the full ISO string rides in the tooltip only when collapsed
		"function outputTail",  // the output block is bounded
		"ch.output",            // reads the additive CheckResult.output
		"vd-output-line",       // cards get a one-line preview
		"c.error && !diag",     // no duplicate command: the error callout yields to the diag
	} {
		if !strings.Contains(js, want) {
			t.Errorf("/app.js missing %q", want)
		}
	}
	css := string(styleCSS)
	for _, tc := range []struct{ selector, prop, want string }{
		{".act-ts", "white-space", "nowrap"},            // Activity timestamps stay on one line
		{".worker-card", "min-width", "0"},              // a grid card can shrink below its content's width
		{".vd-check .badge", "flex-shrink", "0"},        // the check badge never squeezes
		{".wrap-anywhere", "overflow-wrap", "anywhere"}, // unbroken commands wrap inside their track
		{".vd-output", "white-space", "pre-wrap"},       // the output tail keeps its line breaks
	} {
		decls := cssRuleDecls(t, css, tc.selector)
		if got := decls[tc.prop]; got != tc.want {
			t.Errorf("/style.css %s declares %s: %q, want %q (rule decls %v)", tc.selector, tc.prop, got, tc.want, decls)
		}
	}
}

// ---- runs list and detail ----

// webLiveRun crafts a live run (lock held) with one settled ok call and one
// running call, and returns its id.
func webLiveRun(t *testing.T, e *cliEnv, id string) string {
	t.Helper()
	now := time.Now().UTC()
	at := func(d time.Duration) string { return now.Add(-d).UTC().Format(time.RFC3339Nano) }
	dir := webCraftRun(t, e, id, &meta{
		Status: "running", ScriptName: "ship.star", Repo: e.repo, Cap: 8,
		Pin:     checkout.Pin{Head: "0123456789abcdef0123456789abcdef01234567"},
		Started: at(10 * time.Minute),
	},
		`{"type":"dispatch","time":`+fmt.Sprintf("%q", at(9*time.Minute))+`,"key":"k1","path":"main/implement0","attempt":1,"route":{"executor":"vibe","model":"m1","effort":"high","profile":""},"label":"impl","phase":"implement"}`,
		obsSettle("k1", "main/implement0", at(8*time.Minute), 1, "ok", "h1", `,"worktree":"`+e.repo+`"`),
		`{"type":"dispatch","time":`+fmt.Sprintf("%q", at(7*time.Minute))+`,"key":"k2","path":"main/review0","attempt":1,"route":{"executor":"vibe","model":"m2","effort":"","profile":""},"label":"rev","phase":"review"}`,
	)
	lock, err := proc.TryLock(lockPath(dir))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { lock.Close() })
	return id
}

// TestWebRunsAPI: /api/runs returns populated rows whose field names match
// app.js's normalizeRunSummary verbatim.
func TestWebRunsAPI(t *testing.T) {
	t.Parallel()

	e := newCLIEnv(t, herdertest.Scenario{})
	liveID := webLiveRun(t, e, "run-live1")
	okDir := webCraftRun(t, e, "run-ok1", &meta{
		Status: "ok", ScriptName: "ship.star", Repo: e.repo, Cap: 4,
		Started:  time.Now().UTC().Add(-time.Hour).Format(time.RFC3339Nano),
		Finished: time.Now().UTC().Add(-30 * time.Minute).Format(time.RFC3339Nano),
	})
	mustWrite(t, filepath.Join(okDir, "result.json"), []byte(`{"ready":[]}`))
	mustWrite(t, filepath.Join(okDir, "args.json"), []byte(`{"title":"My run title"}`))
	srv := webTestServer(t, e)

	code, _, body := webGet(t, srv, "/api/runs")
	if code != 200 {
		t.Fatalf("GET /api/runs: status %d", code)
	}
	var payload struct {
		GeneratedAt string           `json:"generated_at"`
		Runs        []map[string]any `json:"runs"`
	}
	if err := json.Unmarshal(body, &payload); err != nil {
		t.Fatalf("decode: %v\n%s", err, body)
	}
	if payload.GeneratedAt == "" {
		t.Errorf("generated_at missing")
	}
	byID := map[string]map[string]any{}
	for _, r := range payload.Runs {
		byID[r["run_id"].(string)] = r
	}
	live, ok := byID[liveID]
	if !ok {
		t.Fatalf("live run missing from /api/runs: %s", body)
	}
	// Every field app.js reads on a summary row, verbatim.
	for _, key := range []string{"run_id", "title", "repo", "repo_name", "script", "workflow",
		"status", "live", "started", "elapsed_s", "slots_used", "slots_cap", "queued",
		"running", "correcting", "done", "failed", "stalled", "phases", "has_result"} {
		if _, present := live[key]; !present {
			t.Errorf("live row missing key %q", key)
		}
	}
	if live["live"] != true || live["status"] != "running" {
		t.Errorf("live row: live=%v status=%v", live["live"], live["status"])
	}
	if live["workflow"] != "ship" || live["script"] != "ship.star" {
		t.Errorf("live row: workflow=%v script=%v", live["workflow"], live["script"])
	}
	if live["repo_name"] != filepath.Base(e.repo) {
		t.Errorf("live row: repo_name=%v", live["repo_name"])
	}
	if live["slots_cap"] != float64(8) {
		t.Errorf("live row: slots_cap=%v, want 8", live["slots_cap"])
	}
	if live["done"] != float64(1) || live["running"] != float64(1) {
		t.Errorf("live row: done=%v running=%v", live["done"], live["running"])
	}
	phases, ok := live["phases"].([]any)
	if !ok || len(phases) != 2 {
		t.Errorf("live row: phases=%v, want 2 entries", live["phases"])
	} else {
		p0 := phases[0].(map[string]any)
		for _, key := range []string{"name", "done", "seen", "failed", "queued", "complete", "wall_s"} {
			if _, present := p0[key]; !present {
				t.Errorf("phase missing key %q", key)
			}
		}
	}
	if live["title"] == "" {
		t.Errorf("live row: empty title")
	}
	// The finished run: title from args.json, has_result, frozen elapsed.
	fin, ok := byID["run-ok1"]
	if !ok {
		t.Fatalf("finished run missing: %s", body)
	}
	if fin["title"] != "My run title" {
		t.Errorf("finished row: title=%v, want args.json title", fin["title"])
	}
	if fin["has_result"] != true {
		t.Errorf("finished row: has_result=%v, want true", fin["has_result"])
	}
	if fin["live"] != false || fin["status"] != "ok" {
		t.Errorf("finished row: live=%v status=%v", fin["live"], fin["status"])
	}
	if fin["elapsed_s"] != float64(1800) {
		t.Errorf("finished row: elapsed_s=%v, want 1800 (finished-started)", fin["elapsed_s"])
	}
}

// TestWebRunDetailAPI: /api/runs/{id} returns the meta/snapshot/plan/landed
// shape app.js's loadRunDetailFromAPI stores directly.
func TestWebRunDetailAPI(t *testing.T) {
	t.Parallel()

	e := newCLIEnv(t, herdertest.Scenario{})
	liveID := webLiveRun(t, e, "run-live2")
	srv := webTestServer(t, e)

	code, _, body := webGet(t, srv, "/api/runs/"+liveID)
	if code != 200 {
		t.Fatalf("GET detail: status %d\n%s", code, body)
	}
	var d struct {
		Meta struct {
			RunID      string `json:"run_id"`
			Title      string `json:"title"`
			Repo       string `json:"repo"`
			RepoName   string `json:"repo_name"`
			ScriptName string `json:"script_name"`
			Workflow   string `json:"workflow"`
			Status     string `json:"status"`
			Live       bool   `json:"live"`
			Started    string `json:"started"`
			Pin        struct {
				Head string
			}
		} `json:"meta"`
		Snapshot struct {
			RunID  string `json:"run_id"`
			Status string `json:"status"`
			Alive  bool   `json:"alive"`
			Calls  []struct {
				Path        string `json:"path"`
				Key         string `json:"key"`
				Label       string `json:"label"`
				Phase       string `json:"phase"`
				State       string `json:"state"`
				StateLabel  string `json:"state_label"`
				HerderRunID string `json:"herder_run_id"`
				Worktree    string `json:"worktree"`
				Route       struct {
					Model string `json:"model"`
				} `json:"route"`
			} `json:"calls"`
			Phases []struct {
				Name string `json:"name"`
				Done int    `json:"done"`
				Seen int    `json:"seen"`
			} `json:"phases"`
			Counts struct {
				OK      int `json:"ok"`
				Running int `json:"running"`
			} `json:"counts"`
		} `json:"snapshot"`
		HasResult bool `json:"has_result"`
	}
	if err := json.Unmarshal(body, &d); err != nil {
		t.Fatalf("decode: %v\n%s", err, body)
	}
	if d.Meta.RunID != liveID || d.Meta.Status != "running" || !d.Meta.Live {
		t.Errorf("meta: run_id=%q status=%q live=%v", d.Meta.RunID, d.Meta.Status, d.Meta.Live)
	}
	if d.Meta.Workflow != "ship" || d.Meta.ScriptName != "ship.star" {
		t.Errorf("meta: workflow=%q script_name=%q", d.Meta.Workflow, d.Meta.ScriptName)
	}
	if d.Meta.Pin.Head != "0123456789abcdef0123456789abcdef01234567" {
		t.Errorf("meta: pin.Head=%q", d.Meta.Pin.Head)
	}
	if d.Meta.Title == "" {
		t.Errorf("meta: empty title")
	}
	if !d.Snapshot.Alive || d.Snapshot.Status != "running" {
		t.Errorf("snapshot: alive=%v status=%q", d.Snapshot.Alive, d.Snapshot.Status)
	}
	if len(d.Snapshot.Calls) != 2 {
		t.Fatalf("snapshot: %d calls, want 2", len(d.Snapshot.Calls))
	}
	c0 := d.Snapshot.Calls[0]
	if c0.Path != "main/implement0" || c0.State != "ok" || c0.HerderRunID != "h1" || c0.Worktree != e.repo {
		t.Errorf("call0: path=%q state=%q herder=%q worktree=%q", c0.Path, c0.State, c0.HerderRunID, c0.Worktree)
	}
	if c0.Route.Model != "m1" || c0.Phase != "implement" || c0.StateLabel == "" {
		t.Errorf("call0: model=%q phase=%q state_label=%q", c0.Route.Model, c0.Phase, c0.StateLabel)
	}
	if d.Snapshot.Counts.OK != 1 || d.Snapshot.Counts.Running != 1 {
		t.Errorf("counts: ok=%d running=%d", d.Snapshot.Counts.OK, d.Snapshot.Counts.Running)
	}
	if len(d.Snapshot.Phases) != 2 {
		t.Errorf("phases: %d, want 2", len(d.Snapshot.Phases))
	}
	if d.HasResult {
		t.Errorf("has_result=true on a running run")
	}
	// Bad id 400, missing run 404.
	if code, _, _ := webGet(t, srv, "/api/runs/..%2Fescape"); code != http.StatusBadRequest {
		t.Errorf("bad id: status %d, want 400", code)
	}
	if code, _, _ := webGet(t, srv, "/api/runs/20260101-000000-0000"); code != http.StatusNotFound {
		t.Errorf("missing: status %d, want 404", code)
	}
}

// ---- per-call endpoints ----

// TestWebCallDiff: tracked diff plus untracked text, binary, big and symlink
// files; the symlink is reported as its target, never followed.
func TestWebCallDiff(t *testing.T) {
	t.Parallel()

	e := newCLIEnv(t, herdertest.Scenario{})
	head := strings.TrimSpace(git(t, e.repo, "rev-parse", "HEAD"))
	// Tracked modification plus untracked files of every kind.
	mustWrite(t, filepath.Join(e.repo, "file.txt"), []byte("hello\nworld\n"))
	mustWrite(t, filepath.Join(e.repo, "note.txt"), []byte("new file\n"))
	mustWrite(t, filepath.Join(e.repo, "blob.bin"), []byte{'a', 0, 'b'})
	mustWrite(t, filepath.Join(e.repo, "big.txt"), []byte(strings.Repeat("x", 70*1024)))
	if err := os.Symlink("/etc/passwd", filepath.Join(e.repo, "link")); err != nil {
		t.Skipf("symlink: %v", err)
	}
	id := webCraftRun(t, e, "run-diff", &meta{
		Status: "ok", ScriptName: "ship.star", Repo: e.repo,
		Pin: checkout.Pin{Head: head},
	},
		`{"type":"dispatch","time":"2026-01-01T00:00:00Z","key":"k1","path":"main/implement0","attempt":1,"route":{"executor":"vibe","model":"m","effort":"","profile":""},"label":"impl","phase":"implement"}`,
		obsSettle("k1", "main/implement0", "2026-01-01T00:01:00Z", 1, "ok", "h1", `,"worktree":"`+e.repo+`"`),
		`{"type":"dispatch","time":"2026-01-01T00:00:00Z","key":"k2","path":"main/review0","attempt":1,"route":{"executor":"vibe","model":"m","effort":"","profile":""},"label":"rev","phase":"review"}`,
		obsSettle("k2", "main/review0", "2026-01-01T00:02:00Z", 1, "ok", "h2", ""),
	)
	srv := webTestServer(t, e)

	// Selector by herder run ID.
	code, _, body := webGet(t, srv, "/api/runs/run-diff/calls/h1/diff")
	if code != 200 {
		t.Fatalf("diff: status %d\n%s", code, body)
	}
	var d diffResponse
	if err := json.Unmarshal(body, &d); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if d.BaseHead != head || d.Worktree != e.repo || d.WorktreeSource != "recorded at settle" {
		t.Errorf("diff meta: base=%q wt=%q src=%q", d.BaseHead, d.Worktree, d.WorktreeSource)
	}
	if !strings.Contains(d.TrackedDiff, "file.txt") || !strings.Contains(d.TrackedDiff, "+world") {
		t.Errorf("tracked_diff missing the modification:\n%s", d.TrackedDiff)
	}
	byPath := map[string]untrackedFile{}
	for _, u := range d.Untracked {
		byPath[u.Path] = u
	}
	if u, ok := byPath["note.txt"]; !ok || u.Kind != "text" || u.Content != "new file\n" {
		t.Errorf("note.txt: %+v", u)
	}
	if u, ok := byPath["blob.bin"]; !ok || u.Kind != "binary" || u.Content != "" {
		t.Errorf("blob.bin: %+v", u)
	}
	if u, ok := byPath["big.txt"]; !ok || u.Kind != "text" || !u.Truncated || len(u.Content) > 64*1024 {
		t.Errorf("big.txt: kind=%q truncated=%v len=%d", u.Kind, u.Truncated, len(u.Content))
	}
	u, ok := byPath["link"]
	if !ok || u.Kind != "symlink" || u.Target != "/etc/passwd" {
		t.Fatalf("link: %+v, want symlink -> /etc/passwd", u)
	}
	if strings.Contains(u.Content, "root:") {
		t.Errorf("symlink was followed: content leaks /etc/passwd")
	}
	// Selector by call path (percent-encoded slashes stay one segment).
	esc := url.PathEscape("main/implement0")
	if code, _, _ := webGet(t, srv, "/api/runs/run-diff/calls/"+esc+"/diff"); code != 200 {
		t.Errorf("path selector: status %d, want 200", code)
	}
	// A call with no worktree: 404.
	if code, _, _ := webGet(t, srv, "/api/runs/run-diff/calls/h2/diff"); code != http.StatusNotFound {
		t.Errorf("no-worktree call: status %d, want 404", code)
	}
	// Unknown call: 404.
	if code, _, _ := webGet(t, srv, "/api/runs/run-diff/calls/nope/diff"); code != http.StatusNotFound {
		t.Errorf("unknown call: status %d, want 404", code)
	}
	_ = id
}

// TestWebCallReport: the settled report file wins, with the settle line's
// value and verify; a call with no herder run yet reports cleanly.
func TestWebCallReport(t *testing.T) {
	t.Parallel()

	e := newCLIEnv(t, herdertest.Scenario{})
	dir := webCraftRun(t, e, "run-rep", &meta{Status: "ok", ScriptName: "council.star", Repo: e.repo},
		`{"type":"dispatch","time":"2026-01-01T00:00:00Z","key":"k1","path":"main/a0","attempt":1,"route":{"executor":"vibe","model":"m","effort":"","profile":""},"label":"r1","phase":"review"}`,
		`{"type":"settle","time":"2026-01-01T00:01:00Z","key":"k1","path":"main/a0","attempt":1,"status":"ok","run_ref":"h1","value":{"verdict":"changes_requested","findings":[{"id":"F1","severity":"P1","blocking":true,"location":"a.go:1","summary":"x"}]},"report":"report.md","error":"","verify":{"verdict":"pass","scope_ok":true,"checks":[{"cmd":"go test ./...","exit_code":0,"passed":true}]}}`,
		`{"type":"dispatch","time":"2026-01-01T00:00:00Z","key":"k2","path":"main/a1","attempt":1,"route":{"executor":"vibe","model":"m","effort":"","profile":""},"label":"r2","phase":"review"}`,
	)
	mustWrite(t, filepath.Join(dir, "report.md"), []byte("## Verdict\n\nChanges requested.\n"))
	srv := webTestServer(t, e)

	code, _, body := webGet(t, srv, "/api/runs/run-rep/calls/h1/report")
	if code != 200 {
		t.Fatalf("report: status %d\n%s", code, body)
	}
	var r reportResponse
	if err := json.Unmarshal(body, &r); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if r.Source != "settled" || r.Markdown != "## Verdict\n\nChanges requested.\n" {
		t.Errorf("report: source=%q markdown=%q", r.Source, r.Markdown)
	}
	var val struct {
		Findings []struct {
			ID       string `json:"id"`
			Blocking bool   `json:"blocking"`
		} `json:"findings"`
	}
	if err := json.Unmarshal(r.Value, &val); err != nil || len(val.Findings) != 1 || val.Findings[0].ID != "F1" || !val.Findings[0].Blocking {
		t.Errorf("value: %s (err %v)", r.Value, err)
	}
	var ver struct {
		Verdict string `json:"verdict"`
		Checks  []struct {
			Cmd    string `json:"cmd"`
			Passed bool   `json:"passed"`
		} `json:"checks"`
	}
	if err := json.Unmarshal(r.Verify, &ver); err != nil || ver.Verdict != "pass" || len(ver.Checks) != 1 || !ver.Checks[0].Passed {
		t.Errorf("verify: %s (err %v)", r.Verify, err)
	}
	// A dispatched call with no herder run yet: clean 200, no report.
	code, _, body = webGet(t, srv, "/api/runs/run-rep/calls/main%2Fa1/report")
	if code != 200 {
		t.Fatalf("queued report: status %d", code)
	}
	if err := json.Unmarshal(body, &r); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if r.Source != "none" || r.Markdown != "" || r.Message == "" {
		t.Errorf("queued report: source=%q markdown=%q message=%q", r.Source, r.Markdown, r.Message)
	}
}

// TestWebCallTail: no_stream for a call with no herder run, for an unknown
// herder run, and real lines when the herder answers a stream; bad lines
// values are 400.
func TestWebCallTail(t *testing.T) {
	e := newCLIEnv(t, herdertest.Scenario{})
	webCraftRun(t, e, "run-tail", &meta{Status: "running", ScriptName: "w.star", Repo: e.repo},
		`{"type":"dispatch","time":"2026-01-01T00:00:00Z","key":"k1","path":"main/a0","attempt":1,"route":{"executor":"vibe","model":"m","effort":"","profile":""},"label":"r1"}`,
		`{"type":"dispatch","time":"2026-01-01T00:00:00Z","key":"k2","path":"main/a1","attempt":1,"route":{"executor":"vibe","model":"m","effort":"","profile":""},"label":"r2"}`,
		obsSettle("k2", "main/a1", "2026-01-01T00:01:00Z", 1, "ok", "h-unknown", ""),
	)
	// The stub answers status with a scripted stream for h-stream.
	sc := herdertest.Scenario{Rules: []herdertest.Rule{{
		Cmd:      "status",
		Match:    map[string]string{"run": "h-stream"},
		Envelope: json.RawMessage(`{"ok":true,"data":{"tail":{"lines":["{\"time\":\"12:00:00\",\"type\":\"tool\",\"summary\":\"bash ls\"}"]}},"error":null}`),
	}}}
	t.Setenv("DROVER_STUB_SCENARIO", herdertest.WriteScenario(t, t.TempDir(), sc))
	webCraftRun(t, e, "run-tail2", &meta{Status: "running", ScriptName: "w.star", Repo: e.repo},
		`{"type":"dispatch","time":"2026-01-01T00:00:00Z","key":"k3","path":"main/a2","attempt":1,"route":{"executor":"vibe","model":"m","effort":"","profile":""},"label":"r3"}`,
		obsSettle("k3", "main/a2", "2026-01-01T00:01:00Z", 1, "ok", "h-stream", ""),
	)
	srv := webTestServer(t, e)

	// No herder run yet (dispatched, never settled): clean no_stream.
	code, _, body := webGet(t, srv, "/api/runs/run-tail/calls/main%2Fa0/tail")
	if code != 200 {
		t.Fatalf("tail: status %d", code)
	}
	var tr tailResponse
	if err := json.Unmarshal(body, &tr); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if !tr.NoStream || tr.Message == "" || len(tr.Lines) != 0 || tr.CallPath != "main/a0" {
		t.Errorf("no-run tail: %+v", tr)
	}
	// Unknown herder run: the stub's not_found becomes a clean no_stream.
	code, _, body = webGet(t, srv, "/api/runs/run-tail/calls/h-unknown/tail")
	if code != 200 {
		t.Fatalf("unknown herder run tail: status %d", code)
	}
	if err := json.Unmarshal(body, &tr); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if !tr.NoStream || tr.Message == "" {
		t.Errorf("unknown-run tail: %+v", tr)
	}
	// Scripted stream: real lines come through.
	code, _, body = webGet(t, srv, "/api/runs/run-tail2/calls/h-stream/tail?lines=120")
	if code != 200 {
		t.Fatalf("stream tail: status %d\n%s", code, body)
	}
	if err := json.Unmarshal(body, &tr); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if tr.NoStream || len(tr.Lines) != 1 || !strings.Contains(tr.Lines[0], "bash ls") {
		t.Errorf("stream tail: %+v", tr)
	}
	if tr.State != "ok" || tr.HerderRunID != "h-stream" {
		t.Errorf("stream tail meta: state=%q herder=%q", tr.State, tr.HerderRunID)
	}
	// Bad lines values.
	for _, q := range []string{"?lines=0", "?lines=abc", "?lines=1001"} {
		if code, _, _ := webGet(t, srv, "/api/runs/run-tail2/calls/h-stream/tail"+q); code != http.StatusBadRequest {
			t.Errorf("tail%s: status %d, want 400", q, code)
		}
	}
	// Unknown call: 404.
	if code, _, _ := webGet(t, srv, "/api/runs/run-tail/calls/nope/tail"); code != http.StatusNotFound {
		t.Errorf("unknown call: status %d, want 404", code)
	}
}

// ---- SSE ----

// TestWebEventsSSE: the stream carries event: runs (plus snapshot and tail
// when scoped) and exits cleanly when the client disconnects.
func TestWebEventsSSE(t *testing.T) {
	t.Parallel()

	e := newCLIEnv(t, herdertest.Scenario{})
	liveID := webLiveRun(t, e, "run-sse")
	srv := webTestServer(t, e)

	readEvents := func(t *testing.T, path string, want []string) {
		t.Helper()
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, srv.URL+path, nil)
		if err != nil {
			t.Fatal(err)
		}
		resp, err := srv.Client().Do(req)
		if err != nil {
			t.Fatalf("GET %s: %v", path, err)
		}
		defer resp.Body.Close()
		if ct := resp.Header.Get("Content-Type"); ct != "text/event-stream" {
			t.Errorf("%s: Content-Type %q", path, ct)
		}
		if cc := resp.Header.Get("Cache-Control"); cc != "no-cache" {
			t.Errorf("%s: Cache-Control %q", path, cc)
		}
		if x := resp.Header.Get("X-Accel-Buffering"); x != "no" {
			t.Errorf("%s: X-Accel-Buffering %q", path, x)
		}
		seen := map[string]bool{}
		var runsData string
		sc := bufio.NewScanner(resp.Body)
		for sc.Scan() {
			ln := sc.Text()
			if strings.HasPrefix(ln, "event: ") {
				seen[strings.TrimPrefix(ln, "event: ")] = true
			}
			if strings.HasPrefix(ln, "data: ") && strings.Contains(ln, liveID) {
				runsData = ln
			}
			all := true
			for _, w := range want {
				if !seen[w] {
					all = false
				}
			}
			if all && runsData != "" {
				break
			}
		}
		for _, w := range want {
			if !seen[w] {
				t.Errorf("%s: never saw event %q (saw %v)", path, w, seen)
			}
		}
		if runsData == "" {
			t.Errorf("%s: no data line naming the live run", path)
		}
		// Cancelling the request context must end the handler cleanly.
		cancel()
		done := make(chan struct{})
		go func() {
			io.Copy(io.Discard, resp.Body)
			close(done)
		}()
		select {
		case <-done:
		case <-time.After(5 * time.Second):
			t.Errorf("%s: stream did not end after cancel", path)
		}
	}

	readEvents(t, "/api/events", []string{"runs"})
	readEvents(t, "/api/events?run="+liveID, []string{"runs", "snapshot"})
	readEvents(t, "/api/events?run="+liveID+"&call=h1", []string{"runs", "snapshot", "tail"})
	// An invalid run scope is refused before streaming.
	if code, _, _ := webGet(t, srv, "/api/events?run=..%2Fescape"); code != http.StatusBadRequest {
		t.Errorf("bad run scope: status %d, want 400", code)
	}
}

// ---- Round-1 regression tests ----

// TestWebResultSymlinkRefused: a symlinked result.json inside a finished ok
// run directory is refused (os.OpenInRoot never follows it), not served.
func TestWebResultSymlinkRefused(t *testing.T) {
	t.Parallel()

	e := newCLIEnv(t, herdertest.Scenario{})
	srv := webTestServer(t, e)
	okDir := webCraftRun(t, e, "run-symlink", &meta{Status: "ok", ScriptName: "w.star"})
	// Plant a real file outside the run dir and symlink result.json to it.
	outside := filepath.Join(t.TempDir(), "secret.json")
	mustWrite(t, outside, []byte(`{"secret":true}`))
	if err := os.Symlink(outside, filepath.Join(okDir, "result.json")); err != nil {
		t.Skipf("symlink: %v", err)
	}
	code, _, body := webGet(t, srv, "/api/runs/run-symlink/result")
	if code == 200 {
		t.Fatalf("symlinked result.json served: status 200, body %s", body)
	}
	if code != http.StatusNotFound && code != http.StatusInternalServerError {
		t.Errorf("symlinked result.json: status %d, want 404 or 500 (refused)", code)
	}
	// hasResultFile must also report false for a symlinked result.json.
	if hasResultFile(okDir) {
		t.Errorf("hasResultFile true for symlinked result.json")
	}
}

// TestWebResultConflictOnHeldLock: an ok-status run whose lock is still held
// (a live process that stamped ok but has not exited) gets 409, never the
// result.json bytes.
func TestWebResultConflictOnHeldLock(t *testing.T) {
	t.Parallel()

	e := newCLIEnv(t, herdertest.Scenario{})
	srv := webTestServer(t, e)
	dir := webCraftRun(t, e, "run-ok-locked", &meta{Status: "ok", ScriptName: "w.star"})
	mustWrite(t, filepath.Join(dir, "result.json"), []byte(`{"ready":[]}`))
	lock, err := proc.TryLock(lockPath(dir))
	if err != nil {
		t.Fatal(err)
	}
	defer lock.Close()
	if code, _, _ := webGet(t, srv, "/api/runs/run-ok-locked/result"); code != http.StatusConflict {
		t.Errorf("ok run with held lock: status %d, want 409", code)
	}
}

// TestWebSPAAbsoluteAssetLinks: the index.html served at /runs/<id> references
// /style.css and /app.js by absolute root path, so a deep link loads assets.
func TestWebSPAAbsoluteAssetLinks(t *testing.T) {
	t.Parallel()

	e := newCLIEnv(t, herdertest.Scenario{})
	srv := webTestServer(t, e)
	for _, path := range []string{"/", "/runs/20261228-234851-60c0"} {
		code, _, body := webGet(t, srv, path)
		if code != 200 {
			t.Fatalf("GET %s: status %d", path, code)
		}
		html := string(body)
		if !strings.Contains(html, `href="/style.css"`) {
			t.Errorf("%s: missing href=\"/style.css\" (absolute)", path)
		}
		if !strings.Contains(html, `src="/app.js"`) {
			t.Errorf("%s: missing src=\"/app.js\" (absolute)", path)
		}
		if strings.Contains(html, `href="style.css"`) || strings.Contains(html, `src="app.js"`) {
			t.Errorf("%s: relative asset path still present", path)
		}
	}
}

// TestWebReportValueVerifyWithoutMarkdown: a settled call with no report file
// still returns the settle line's value and verify payload.
func TestWebReportValueVerifyWithoutMarkdown(t *testing.T) {
	t.Parallel()

	e := newCLIEnv(t, herdertest.Scenario{})
	// Settle line has value and verify but report:"" (no Markdown file).
	dir := webCraftRun(t, e, "run-nomd", &meta{Status: "ok", ScriptName: "council.star", Repo: e.repo},
		`{"type":"dispatch","time":"2026-01-01T00:00:00Z","key":"k1","path":"main/a0","attempt":1,"route":{"executor":"vibe","model":"m","effort":"","profile":""},"label":"r1","phase":"review"}`,
		`{"type":"settle","time":"2026-01-01T00:01:00Z","key":"k1","path":"main/a0","attempt":1,"status":"ok","run_ref":"h1","value":{"verdict":"approve","score":0.95},"report":"","error":"","verify":{"verdict":"pass","scope_ok":true,"checks":[]}}`,
	)
	_ = dir
	srv := webTestServer(t, e)
	code, _, body := webGet(t, srv, "/api/runs/run-nomd/calls/h1/report")
	if code != 200 {
		t.Fatalf("report: status %d\n%s", code, body)
	}
	var r reportResponse
	if err := json.Unmarshal(body, &r); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if len(r.Value) == 0 {
		t.Errorf("value is empty, want the settle line's value payload")
	}
	if len(r.Verify) == 0 {
		t.Errorf("verify is empty, want the settle line's verify payload")
	}
	var val struct {
		Verdict string  `json:"verdict"`
		Score   float64 `json:"score"`
	}
	if err := json.Unmarshal(r.Value, &val); err != nil || val.Verdict != "approve" || val.Score != 0.95 {
		t.Errorf("value: %s (err %v)", r.Value, err)
	}
	var ver struct {
		Verdict string `json:"verdict"`
	}
	if err := json.Unmarshal(r.Verify, &ver); err != nil || ver.Verdict != "pass" {
		t.Errorf("verify: %s (err %v)", r.Verify, err)
	}
}

// TestWebLandedFiltersPendingAndEmptyCommit: readLandedForWeb excludes
// status=="pending" crash intents, and a landed record with commit==""
// (uncommitted mode) serializes without error.
func TestWebLandedFiltersPendingAndEmptyCommit(t *testing.T) {
	t.Parallel()

	e := newCLIEnv(t, herdertest.Scenario{})
	dir := webCraftRun(t, e, "run-landed", &meta{Status: "ok", ScriptName: "ship.star", Repo: e.repo})
	recs := []landedRecord{
		{PacketID: "p1", Commit: "abc123def456", TargetRef: "refs/heads/master", Status: "landed"},
		{PacketID: "p2", TargetRef: "refs/heads/master", Status: "pending"},
		{PacketID: "p3", Commit: "", TargetRef: "refs/heads/master", Status: "landed"},
	}
	if err := writeLanded(dir, recs); err != nil {
		t.Fatal(err)
	}
	got, err := readLandedForWeb(dir)
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 2 {
		t.Fatalf("readLandedForWeb returned %d records, want 2 (pending excluded): %+v", len(got), got)
	}
	for _, r := range got {
		if r.Status == "pending" {
			t.Errorf("pending record leaked: %+v", r)
		}
	}
	// The uncommitted record (commit=="") must serialize cleanly.
	data, err := json.Marshal(got)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	var roundtrip []map[string]any
	if err := json.Unmarshal(data, &roundtrip); err != nil {
		t.Fatal(err)
	}
	// Find the uncommitted record: commit key absent or empty, not a crash.
	foundUncommitted := false
	for _, m := range roundtrip {
		if m["packet_id"] == "p3" {
			foundUncommitted = true
			if c, ok := m["commit"]; ok && c != "" {
				t.Errorf("uncommitted record has non-empty commit: %v", c)
			}
		}
	}
	if !foundUncommitted {
		t.Errorf("uncommitted landed record (p3) missing from serialized output")
	}
}

// TestWebShutdownWithActiveSSE: with an active /api/events SSE connection,
// cancelling the BaseContext triggers a shutdown that completes in <500ms
// (no 5s hang). This proves BaseContext is wired to the signal context.
func TestWebShutdownWithActiveSSE(t *testing.T) {
	t.Parallel()

	e := newCLIEnv(t, herdertest.Scenario{})
	webLiveRun(t, e, "run-shutdown")
	ctx, cancel := context.WithCancel(context.Background())
	srv := &http.Server{
		Handler:     newWebHandler(e.stateDir),
		BaseContext: func(net.Listener) context.Context { return ctx },
	}
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	go srv.Serve(ln)
	defer srv.Close()

	// Connect an SSE client and read the first event to confirm it's active.
	url := fmt.Sprintf("http://%s/api/events", ln.Addr().String())
	req, err := http.NewRequestWithContext(context.Background(), http.MethodGet, url, nil)
	if err != nil {
		t.Fatal(err)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if ct := resp.Header.Get("Content-Type"); ct != "text/event-stream" {
		t.Fatalf("Content-Type %q, want text/event-stream", ct)
	}
	// Read one line to confirm the stream is live.
	sc := bufio.NewScanner(resp.Body)
	if !sc.Scan() {
		t.Fatal("no data on SSE stream")
	}

	// Cancel the base context (simulating SIGINT) and time the shutdown.
	start := time.Now()
	cancel()
	shut, shutCancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer shutCancel()
	srv.Shutdown(shut)
	elapsed := time.Since(start)
	if elapsed > 500*time.Millisecond {
		t.Errorf("shutdown took %v, want <500ms (BaseContext cancel not propagating to SSE handler)", elapsed)
	}
}

// ---- CLI ----

// TestWebCLIArgs: the web subcommand validates --port before binding anything.
// Port 0 (ephemeral) is accepted — proven live, since a valid port blocks.
func TestWebCLIArgs(t *testing.T) {
	t.Parallel()

	for _, args := range [][]string{{"--port", "abc"}, {"--port", "65536"}, {"--port", "-1"}} {
		var stdout, stderr strings.Builder
		if code := cmdWeb(args, &stdout, &stderr); code != 2 {
			t.Errorf("cmdWeb %v: exit %d, want 2 (stderr %q)", args, code, stderr.String())
		}
	}
	var stdout, stderr strings.Builder
	if code := cmdWeb([]string{"--help"}, &stdout, &stderr); code != 0 || !strings.Contains(stdout.String(), "Usage:") {
		t.Errorf("cmdWeb --help: exit %d stdout %q", code, stdout.String())
	}
}

// ---- Slice 2: historical phases, active_call, vendor assets ----

// webRunsByID fetches /api/runs and returns the rows keyed by run_id.
func webRunsByID(t *testing.T, srv *httptest.Server) map[string]map[string]any {
	t.Helper()
	code, _, body := webGet(t, srv, "/api/runs")
	if code != 200 {
		t.Fatalf("GET /api/runs: status %d", code)
	}
	var payload struct {
		Runs []map[string]any `json:"runs"`
	}
	if err := json.Unmarshal(body, &payload); err != nil {
		t.Fatalf("decode /api/runs: %v\n%s", err, body)
	}
	out := map[string]map[string]any{}
	for _, r := range payload.Runs {
		out[r["run_id"].(string)] = r
	}
	return out
}

// TestWebRunsPhasesFromMetaNoJournalRead: a finished run that stamped
// meta.Phases projects those phases with zero journal reads, so a run whose
// journal.jsonl is corrupt/unreadable still shows its phases.
func TestWebRunsPhasesFromMetaNoJournalRead(t *testing.T) {
	t.Parallel()

	e := newCLIEnv(t, herdertest.Scenario{})
	dir := webCraftRun(t, e, "run-meta-phases", &meta{
		Status: "ok", ScriptName: "ship.star", Repo: e.repo, Cap: 4,
		Finished: time.Now().UTC().Format(time.RFC3339Nano),
		Phases: []metaPhase{
			{Name: "implement", Done: 1, Seen: 1, Complete: true},
			{Name: "review", Done: 1, Seen: 2, Failed: 1},
		},
	})
	// A malformed complete journal line makes engine.ReadState fail: proving
	// the meta.Phases path never reads journal.jsonl at all.
	mustWrite(t, filepath.Join(dir, "journal.jsonl"), []byte("{\"type\":\"dispatch\",\"broken\"\nnot json\n"))
	srv := webTestServer(t, e)
	row := webRunsByID(t, srv)["run-meta-phases"]
	phases, ok := row["phases"].([]any)
	if !ok || len(phases) != 2 {
		t.Fatalf("phases=%v, want 2 entries from meta.Phases", row["phases"])
	}
	p1 := phases[1].(map[string]any)
	if p1["name"] != "review" || p1["failed"] != float64(1) || p1["seen"] != float64(2) {
		t.Errorf("phase[1]=%v, want review failed=1 seen=2", p1)
	}
	if _, present := row["active_call"]; present {
		t.Errorf("finished run must not carry active_call: %v", row["active_call"])
	}
}

// TestWebRunsPhasesLegacyCacheAndInvalidation: a legacy finished run lacking
// meta.Phases rolls phases up from engine.ReadState once behind the bounded
// cache, and any journal rewrite invalidates the entry.
func TestWebRunsPhasesLegacyCacheAndInvalidation(t *testing.T) {
	t.Parallel()

	e := newCLIEnv(t, herdertest.Scenario{})
	dir := webCraftRun(t, e, "run-legacy", &meta{
		Status: "ok", ScriptName: "ship.star", Repo: e.repo, Cap: 4,
		Finished: time.Now().UTC().Format(time.RFC3339Nano),
	},
		`{"type":"dispatch","time":"2026-01-01T00:00:00Z","key":"k1","path":"main/implement0","attempt":1,"route":{"executor":"vibe","model":"m","effort":"","profile":""},"label":"impl","phase":"implement"}`,
		obsSettle("k1", "main/implement0", "2026-01-01T00:01:00Z", 1, "ok", "h1", ""),
	)
	srv := webTestServer(t, e)
	phasesOf := func() []any {
		row := webRunsByID(t, srv)["run-legacy"]
		ps, _ := row["phases"].([]any)
		return ps
	}
	first := phasesOf()
	if len(first) != 1 || first[0].(map[string]any)["name"] != "implement" {
		t.Fatalf("legacy phases=%v, want one implement phase", first)
	}
	// Cache warm: rewriting equal-size bytes back to the same mtime leaves the
	// key unchanged, so the corrupt journal is never parsed and the cached
	// rollup still answers.
	jpath := filepath.Join(dir, "journal.jsonl")
	before, err := os.Stat(jpath)
	if err != nil {
		t.Fatal(err)
	}
	corrupt := []byte(strings.Repeat("!", int(before.Size())))
	mustWrite(t, jpath, corrupt)
	if err := os.Chtimes(jpath, before.ModTime(), before.ModTime()); err != nil {
		t.Fatal(err)
	}
	if cached := phasesOf(); len(cached) != 1 || cached[0].(map[string]any)["name"] != "implement" {
		t.Errorf("cached phases=%v, want the cached implement phase", cached)
	}
	// Rewrite the journal with a second phase: the mtime/size key changes, so
	// the entry recomputes instead of serving the stale rollup.
	mustWrite(t, filepath.Join(dir, "journal.jsonl"), []byte(strings.Join([]string{
		`{"type":"dispatch","time":"2026-01-01T00:00:00Z","key":"k1","path":"main/implement0","attempt":1,"route":{"executor":"vibe","model":"m","effort":"","profile":""},"label":"impl","phase":"implement"}`,
		obsSettle("k1", "main/implement0", "2026-01-01T00:01:00Z", 1, "ok", "h1", ""),
		`{"type":"dispatch","time":"2026-01-01T00:02:00Z","key":"k2","path":"main/review0","attempt":1,"route":{"executor":"vibe","model":"m","effort":"","profile":""},"label":"rev","phase":"review"}`,
		obsSettle("k2", "main/review0", "2026-01-01T00:03:00Z", 1, "ok", "h2", ""),
	}, "\n")+"\n"))
	if second := phasesOf(); len(second) != 2 {
		t.Errorf("after journal rewrite phases=%v, want 2 (cache invalidated)", second)
	}
}

// TestWebRunsActiveCallPreference: a live run's summary carries active_call
// with correcting preferred over running, the oldest running call otherwise,
// and no invented activity_target field.
func TestWebRunsActiveCallPreference(t *testing.T) {
	t.Parallel()

	e := newCLIEnv(t, herdertest.Scenario{})
	now := time.Now().UTC()
	at := func(d time.Duration) string { return now.Add(-d).UTC().Format(time.RFC3339Nano) }
	dir := webCraftRun(t, e, "run-active", &meta{
		Status: "running", ScriptName: "ship.star", Repo: e.repo, Cap: 8,
		Pin:     checkout.Pin{Head: "0123456789abcdef0123456789abcdef01234567"},
		Started: at(10 * time.Minute),
	},
		`{"type":"dispatch","time":`+fmt.Sprintf("%q", at(9*time.Minute))+`,"key":"k1","path":"main/a0","attempt":1,"route":{"executor":"vibe","model":"m-old","effort":"","profile":""},"label":"old","phase":"p"}`,
		`{"type":"dispatch","time":`+fmt.Sprintf("%q", at(2*time.Minute))+`,"key":"k2","path":"main/a1","attempt":1,"route":{"executor":"vibe","model":"m-new","effort":"","profile":""},"label":"new","phase":"p"}`,
	)
	// progress.jsonl marks k2 as correcting: correcting must win over running.
	mustWrite(t, filepath.Join(dir, "progress.jsonl"), []byte(
		fmt.Sprintf(`{"type":"correcting","time":%q,"key":"k2","attempt":1,"run_ref":"h2"}`+"\n", at(time.Minute))))
	lock, err := proc.TryLock(lockPath(dir))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { lock.Close() })
	srv := webTestServer(t, e)
	row := webRunsByID(t, srv)["run-active"]
	ac, ok := row["active_call"].(map[string]any)
	if !ok {
		t.Fatalf("active_call missing: %v", row)
	}
	if ac["state"] != "correcting" || ac["label"] != "new" || ac["route"] != "m-new" {
		t.Errorf("active_call=%v, want correcting/new/m-new", ac)
	}
	if _, present := ac["activity_target"]; present {
		t.Errorf("active_call must not invent activity_target: %v", ac)
	}
	// With no correcting call left, the oldest running call leads.
	mustWrite(t, filepath.Join(dir, "progress.jsonl"), []byte(""))
	row = webRunsByID(t, srv)["run-active"]
	if ac2 := row["active_call"].(map[string]any); ac2["label"] != "old" {
		t.Errorf("active_call=%v, want the oldest running call (old)", ac2)
	}
}

// TestWebRunsStallAgeS: a stalled live run's overview row carries stall_age_s
// (the time since the last settle), distinct from elapsed_s, so the overview
// heartbeat can render the stall duration before any detail snapshot loads.
func TestWebRunsStallAgeS(t *testing.T) {
	t.Parallel()

	e := newCLIEnv(t, herdertest.Scenario{})
	now := time.Now().UTC()
	at := func(d time.Duration) string { return now.Add(-d).UTC().Format(time.RFC3339Nano) }
	dir := webCraftRun(t, e, "run-stalled", &meta{
		Status: "running", ScriptName: "ship.star", Repo: e.repo, Cap: 8,
		Pin:     checkout.Pin{Head: "0123456789abcdef0123456789abcdef01234567"},
		Started: at(60 * time.Minute),
	},
		`{"type":"dispatch","time":`+fmt.Sprintf("%q", at(55*time.Minute))+`,"key":"k1","path":"main/implement0","attempt":1,"route":{"executor":"vibe","model":"m1","effort":"high","profile":""},"label":"impl","phase":"implement"}`,
		// Last settle 40 minutes ago: past stallAfter (20m), so the run is stalled.
		obsSettle("k1", "main/implement0", at(40*time.Minute), 1, "ok", "h1", ``),
		`{"type":"dispatch","time":`+fmt.Sprintf("%q", at(5*time.Minute))+`,"key":"k2","path":"main/review0","attempt":1,"route":{"executor":"vibe","model":"m2","effort":"","profile":""},"label":"rev","phase":"review"}`,
	)
	lock, err := proc.TryLock(lockPath(dir))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { lock.Close() })
	srv := webTestServer(t, e)
	row := webRunsByID(t, srv)["run-stalled"]
	if row["stalled"] != true {
		t.Fatalf("stalled = %v, want true", row["stalled"])
	}
	age, ok := row["stall_age_s"].(float64)
	if !ok || age <= 0 {
		t.Fatalf("stall_age_s = %v, want a positive duration", row["stall_age_s"])
	}
	if elapsed, _ := row["elapsed_s"].(float64); elapsed == age {
		t.Errorf("stall_age_s = %v equals elapsed_s; want the time since the last settle", age)
	}
	if age < 1200 || age > 3600 {
		t.Errorf("stall_age_s = %v, want roughly 2400 (40m since the last settle)", age)
	}
}

// TestWebRunsPhasesCacheCapKeepsWarm: past phaseCacheCap distinct legacy runs
// the cache keeps its warmed entries instead of clearing the whole map every
// scan, and a run already cached still has its own entry replaced when its
// meta/journal changes.
func TestWebRunsPhasesCacheCapKeepsWarm(t *testing.T) {
	t.Parallel()

	s := &webServer{}
	first := phaseFingerprint{metaMod: 1}
	s.storePhases("run-0", first, []metaPhase{{Name: "implement", Done: 1, Seen: 1, Complete: true}})
	for i := 1; i < phaseCacheCap; i++ {
		s.storePhases(fmt.Sprintf("run-%d", i), phaseFingerprint{metaMod: 1}, []metaPhase{{Name: "p"}})
	}
	// At the cap: a new run is skipped, the warmed entry stays served.
	s.storePhases("run-overflow", phaseFingerprint{metaMod: 1}, []metaPhase{{Name: "overflow"}})
	if got, ok := s.cachedPhases("run-0", first); !ok || len(got) != 1 || got[0].Name != "implement" {
		t.Errorf("cachedPhases(run-0) = %+v (ok=%v), want the warmed entry to survive the cap", got, ok)
	}
	if _, ok := s.cachedPhases("run-overflow", phaseFingerprint{metaMod: 1}); ok {
		t.Error("run-overflow was admitted past the cap")
	}
	// An already-cached run still replaces its entry when its fingerprint
	// changes, and the old fingerprint never serves again.
	s.storePhases("run-0", phaseFingerprint{metaMod: 2}, []metaPhase{{Name: "review", Done: 2, Seen: 2, Complete: true}})
	if got, ok := s.cachedPhases("run-0", phaseFingerprint{metaMod: 2}); !ok || len(got) != 1 || got[0].Name != "review" {
		t.Errorf("replaced entry = %+v (ok=%v), want the review phase under the new fingerprint", got, ok)
	}
	if _, stale := s.cachedPhases("run-0", first); stale {
		t.Error("stale fingerprint for run-0 survived the in-place replacement")
	}
}

// TestWebVendorAssets: the vendored highlight.js and jsdiff bundle serve 200
// with a JS content type under the same security boundaries as every asset.
func TestWebVendorAssets(t *testing.T) {
	t.Parallel()

	e := newCLIEnv(t, herdertest.Scenario{})
	srv := webTestServer(t, e)
	for _, tc := range []struct{ path, wantBody string }{
		{"/vendor/highlight.min.js", "hljs"},
		{"/vendor/diff.min.js", "diffWordsWithSpace"},
	} {
		code, hdr, body := webGet(t, srv, tc.path)
		if code != 200 {
			t.Fatalf("GET %s: status %d", tc.path, code)
		}
		if ct := hdr.Get("Content-Type"); !strings.HasPrefix(ct, "text/javascript") {
			t.Errorf("GET %s: Content-Type %q, want text/javascript", tc.path, ct)
		}
		if hdr.Get("Content-Security-Policy") != "default-src 'self'; style-src 'self' 'unsafe-inline'" {
			t.Errorf("GET %s: CSP %q", tc.path, hdr.Get("Content-Security-Policy"))
		}
		if hdr.Get("X-Content-Type-Options") != "nosniff" {
			t.Errorf("GET %s: nosniff %q", tc.path, hdr.Get("X-Content-Type-Options"))
		}
		if !strings.Contains(string(body), tc.wantBody) {
			t.Errorf("GET %s: body missing %q", tc.path, tc.wantBody)
		}
		req, _ := http.NewRequest(http.MethodGet, srv.URL+tc.path, nil)
		req.Host = "evil.example.com"
		resp, err := srv.Client().Do(req)
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		if resp.StatusCode != http.StatusForbidden {
			t.Errorf("Host evil GET %s: status %d, want 403", tc.path, resp.StatusCode)
		}
	}
}

// TestWebConcurrentRunsAndEvents: concurrent /api/runs and /api/events hits
// exercise the phase cache under -race with no data race.
func TestWebConcurrentRunsAndEvents(t *testing.T) {
	t.Parallel()

	e := newCLIEnv(t, herdertest.Scenario{})
	webLiveRun(t, e, "run-race")
	webCraftRun(t, e, "run-race-finished", &meta{Status: "ok", ScriptName: "ship.star", Repo: e.repo},
		`{"type":"dispatch","time":"2026-01-01T00:00:00Z","key":"k1","path":"main/a0","attempt":1,"route":{"executor":"vibe","model":"m","effort":"","profile":""},"label":"a","phase":"p"}`,
		obsSettle("k1", "main/a0", "2026-01-01T00:01:00Z", 1, "ok", "h1", ""),
	)
	srv := webTestServer(t, e)
	done := make(chan struct{})
	for i := 0; i < 6; i++ {
		go func() {
			defer func() { done <- struct{}{} }()
			for j := 0; j < 15; j++ {
				webGet(t, srv, "/api/runs")
			}
		}()
	}
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	req, _ := http.NewRequestWithContext(ctx, http.MethodGet, srv.URL+"/api/events", nil)
	resp, err := srv.Client().Do(req)
	if err != nil {
		t.Fatal(err)
	}
	go func() { io.Copy(io.Discard, resp.Body); resp.Body.Close() }()
	for i := 0; i < 6; i++ {
		<-done
	}
	cancel()
}

// TestWebAPILimitsReadOnly: GET /api/limits answers the read-only local
// projection of cached gateway limits and the live slot pool. It creates no
// lock files, never touches the network, and reflects a slot pool that a live
// drover run filled.
func TestWebAPILimitsReadOnly(t *testing.T) {
	e := newCLIEnv(t, herdertest.Scenario{})
	t.Setenv("HOME", e.home)
	// A routes.toml with one [limits] entry gives the store something to show.
	dir := filepath.Join(e.home, ".config", "drover")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "routes.toml"), []byte(`
[models."alpha-model"]
executor = "vibe"
model = "alpha-model"

[limits."alpha-model"]
max_concurrent = 2
rpm_limit = 60
`), 0o644); err != nil {
		t.Fatal(err)
	}
	// Hold one per-model slot from a separate slot pool, so the API reports
	// active_slots > 0.
	pool := proc.NewSlotPool(e.stateDir)
	rel, _, _, ok, err := pool.TryAcquire(routes.SlotKey("vibe:alpha-model"), 2, 0)
	if err != nil || !ok {
		t.Fatalf("seeding a slot: ok=%v err=%v", ok, err)
	}
	defer rel()

	srv := webTestServer(t, e)
	code, hdr, body := webGet(t, srv, "/api/limits")
	if code != 200 {
		t.Fatalf("GET /api/limits: status %d, body %s", code, body)
	}
	if hdr.Get("Content-Security-Policy") == "" {
		t.Error("GET /api/limits: missing CSP header")
	}
	if hdr.Get("X-Content-Type-Options") != "nosniff" {
		t.Errorf("GET /api/limits: X-Content-Type-Options = %q, want nosniff", hdr.Get("X-Content-Type-Options"))
	}
	var env limitsEnvelope
	if err := json.Unmarshal(body, &env); err != nil {
		t.Fatalf("unmarshal /api/limits: %v\n%s", err, body)
	}
	var alpha *limitsRow
	for i := range env.Models {
		if env.Models[i].Model == "alpha-model" {
			alpha = &env.Models[i]
		}
	}
	if alpha == nil {
		t.Fatalf("alpha-model missing from /api/limits: %s", body)
	}
	if alpha.ActiveSlots != 1 || alpha.MaxConcurrent != 2 || alpha.RPM != 60 || alpha.Source != "routes" {
		t.Errorf("alpha-model row = %+v, want active=1 max=2 rpm=60 source=routes", *alpha)
	}
	if alpha.CooldownS != 0 || alpha.Recent429s != 0 {
		t.Errorf("idle cooldown fields = %+v, want zero", *alpha)
	}
	// The endpoint created no new slot files: still exactly the one we seeded.
	entries, err := os.ReadDir(filepath.Join(e.stateDir, "slots", routes.SlotKey("vibe:alpha-model")))
	if err != nil {
		t.Fatal(err)
	}
	for _, ent := range entries {
		if strings.HasPrefix(ent.Name(), "slot-") && ent.Name() != "slot-0.lock" {
			t.Errorf("GET /api/limits created slot file %q", ent.Name())
		}
	}
}

// TestWebAPILimitsCooldown: a recorded 429 shows up as cooldown_s and
// recent_429s on /api/limits without the endpoint mutating any state.
func TestWebAPILimitsCooldown(t *testing.T) {
	e := newCLIEnv(t, herdertest.Scenario{})
	t.Setenv("HOME", e.home)
	dir := filepath.Join(e.home, ".config", "drover")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "routes.toml"), []byte(`
[models."beta-model"]
executor = "claude"
model = "beta-model"

[limits."beta-model"]
max_concurrent = 1
`), 0o644); err != nil {
		t.Fatal(err)
	}
	pool := proc.NewSlotPool(e.stateDir)
	pool.RecordRateLimit(routes.SlotKey("claude:beta-model"), 0)
	srv := webTestServer(t, e)
	_, _, body := webGet(t, srv, "/api/limits")
	var env limitsEnvelope
	if err := json.Unmarshal(body, &env); err != nil {
		t.Fatalf("unmarshal /api/limits: %v\n%s", err, body)
	}
	var beta *limitsRow
	for i := range env.Models {
		if env.Models[i].Model == "beta-model" {
			beta = &env.Models[i]
		}
	}
	if beta == nil {
		t.Fatalf("beta-model missing: %s", body)
	}
	if beta.CooldownS <= 0 || beta.Recent429s != 1 {
		t.Errorf("beta-model cooldown fields = %+v, want cooldown_s > 0 and recent_429s 1", *beta)
	}
}

// TestWebLimitsEndpointNoRoutesFile: a store with no routes.toml still
// answers 200 with an empty models list so the dashboard stays quiet.
func TestWebLimitsEndpointNoRoutesFile(t *testing.T) {
	e := newCLIEnv(t, herdertest.Scenario{})
	t.Setenv("HOME", e.home)
	srv := webTestServer(t, e)
	code, hdr, body := webGet(t, srv, "/api/limits")
	if code != 200 {
		t.Fatalf("GET /api/limits with no routes.toml: status %d, body %s", code, body)
	}
	if hdr.Get("Content-Type") != "application/json" {
		t.Errorf("Content-Type = %q, want application/json", hdr.Get("Content-Type"))
	}
	var env limitsEnvelope
	if err := json.Unmarshal(body, &env); err != nil {
		t.Fatalf("unmarshal: %v\n%s", err, body)
	}
	if env.Models == nil {
		t.Error("models is null; want an empty array")
	}
}

// TestWebTailEventsStructured: herder's additive tail.events (plus
// hooks_hidden) pass straight through into tailResponse.Events and Lines,
// so the Activity drawer renders them without re-parsing JSONL.
func TestWebTailEventsStructured(t *testing.T) {
	e := newCLIEnv(t, herdertest.Scenario{})
	sc := herdertest.Scenario{Rules: []herdertest.Rule{{
		Cmd:   "status",
		Match: map[string]string{"run": "h-events"},
		Envelope: json.RawMessage(`{"ok":true,"data":{"tail":{"lines":["raw-line-1","raw-line-2"],"hooks_hidden":14,"events":[` +
			`{"ts":"12:00:01","kind":"tool","name":"file_system.bash","summary":"go test ./...","status":"ok","duration_ms":3200},` +
			`{"ts":"12:00:05","kind":"hook","name":"checkpoint","summary":"Hook builtin:session_start_context continued"}` +
			`]}},"error":null}`),
	}}}
	t.Setenv("DROVER_STUB_SCENARIO", herdertest.WriteScenario(t, t.TempDir(), sc))
	webCraftRun(t, e, "run-ev", &meta{Status: "running", ScriptName: "w.star", Repo: e.repo},
		`{"type":"dispatch","time":"2026-01-01T00:00:00Z","key":"k1","path":"main/a0","attempt":1,"route":{"executor":"vibe","model":"m","effort":"","profile":""},"label":"r1"}`,
		obsSettle("k1", "main/a0", "2026-01-01T00:01:00Z", 1, "ok", "h-events", ""),
	)
	srv := webTestServer(t, e)
	code, _, body := webGet(t, srv, "/api/runs/run-ev/calls/h-events/tail?lines=120")
	if code != 200 {
		t.Fatalf("tail: status %d\n%s", code, body)
	}
	var tr tailResponse
	if err := json.Unmarshal(body, &tr); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if tr.NoStream {
		t.Fatalf("structured events reported no_stream: %+v", tr)
	}
	if len(tr.Events) != 2 || tr.Events[0].Kind != "tool" || tr.Events[0].Name != "file_system.bash" ||
		tr.Events[0].Summary != "go test ./..." || tr.Events[0].Status != "ok" || tr.Events[0].DurationMs == nil || *tr.Events[0].DurationMs != 3200 {
		t.Errorf("events = %+v, want the structured tool step passed through", tr.Events)
	}
	if tr.Events[1].Kind != "hook" || tr.Events[1].TS != "12:00:05" {
		t.Errorf("hook event = %+v", tr.Events[1])
	}
	if tr.HooksHidden != 14 {
		t.Errorf("hooks_hidden = %d, want the herder-reported 14", tr.HooksHidden)
	}
	// Lines stay for the Raw JSONL escape hatch.
	if len(tr.Lines) != 2 || tr.Lines[0] != "raw-line-1" {
		t.Errorf("lines = %v, want the raw lines preserved", tr.Lines)
	}
}

// TestWebTailLinesFallback: an older herder binary that emits only lines
// gets them parsed on the Go side — full JSON lines, a truncated Codex item
// line, hook plumbing counted in hooks_hidden, and the todo checklist.
func TestWebTailLinesFallback(t *testing.T) {
	t.Parallel()

	lines := []string{
		// A full Vibe bash effect (last 500 chars of a real line shape).
		`{"type":"effect","title":"file_system.bash","createdAt":1796826656327,"generationStatus":"completed","detail":{"display":{"summary":"bash: go test ./...","content":null,"verb":"Running","message":"go test ./..."}},"state":{"status":"completed","outputText":"ok\tgithub.com/x/y\t0.4s","durationMs":41.5}}`,
		// A full Vibe reasoning entry.
		`{"type":"reasoning","createdAt":1796826657000,"text":"Checking the plan against the call tree."}`,
		// A hook checkpoint: plumbing that must be hidden from Activity.
		`{"type":"checkpoint","kind":"hook_run","createdAt":1796826658000,"message":"Hook builtin:session_start_context continued"}`,
		// A hook notice: plumbing that must be hidden from Activity.
		`{"type":"notice","level":"info","createdAt":1796826658100,"message":"Running hooks"}`,
		// A vibe.todo effect carrying the agent plan.
		`{"type":"effect","title":"vibe.todo","createdAt":1796826659000,"detail":{"input":{"action":"write","todos":[{"id":"g","content":"Read the contracts","status":"completed"},{"id":"e","content":"Implement the flat one-liner","status":"in_progress"}]}},"state":{"status":"completed"}}`,
		// A Codex item.completed line, truncated exactly the way herder's
		// 500-character tail cap cuts it.
		`{"type":"item.completed","item":{"id":"item_1","type":"command_execution","command":"/bin/zsh -lc 'go test ./...","aggregated_output":"ok ... ...[+9000 bytes]`,
		// A Codex in-progress item.
		`{"type":"item.started","item":{"id":"item_2","type":"tool_call","tool":"exec"}}`,
		// An already-normalized line (the legacy fixture shape).
		`{"time":"12:00:00","type":"tool","summary":"bash ls"}`,
		// A real Vibe message line herder cut at 500 chars: its content
		// object holds the key name "text" as a *value* before the real text.
		`{"id":"assistant-1","createdAt":1796738451320,"generationStatus":"completed","type":"message","role":"assistant","content":[{"type":"text","text":"I will load the code review protocol ...[+211 bytes]`,
	}
	tr := tailResponse{Events: []tailEvent{}}
	tr.Lines = lines
	tr.Events, tr.HooksHidden = parseTailLines(lines)
	if len(tr.Events) != len(lines) {
		t.Fatalf("got %d events, want one per line", len(tr.Events))
	}
	if tr.HooksHidden != 2 {
		t.Errorf("hooks_hidden = %d, want 2 (checkpoint + notice)", tr.HooksHidden)
	}
	want := []struct{ kind, name, status, summary string }{
		{"tool", "file_system.bash", "ok", "bash: go test ./..."},
		{"think", "think", "", "Checking the plan against the call tree."},
		{"hook", "checkpoint", "", "Hook builtin:session_start_context continued"},
		{"hook", "hook", "", "Running hooks"},
		{"todo", "vibe.todo", "ok", ""},
		{"tool", "item", "", "/bin/zsh -lc 'go test ./..."},
		{"tool", "exec", "running", ""},
		{"tool", "tool", "", "bash ls"},
		{"message", "message", "ok", "I will load the code review protocol ...[+211 bytes]"},
	}
	for i, w := range want {
		ev := tr.Events[i]
		if ev.Kind != w.kind || ev.Name != w.name || ev.Status != w.status || (w.summary != "" && ev.Summary != w.summary) {
			t.Errorf("event %d = %+v, want kind=%q name=%q status=%q summary=%q", i, ev, w.kind, w.name, w.status, w.summary)
		}
		if ev.TS == "" && i < 5 {
			t.Errorf("event %d has no timestamp", i)
		}
	}
	if ev := tr.Events[0]; ev.DurationMs == nil || *ev.DurationMs != 42 {
		t.Errorf("event 0 duration = %v, want 42 ms rounded", ev.DurationMs)
	}
	if ev := tr.Events[0]; ev.Detail != "ok\tgithub.com/x/y\t0.4s" {
		t.Errorf("event 0 detail = %q, want the recorded output text", ev.Detail)
	}
	if got := tr.Events[4].Detail; got != "completed Read the contracts\nin_progress Implement the flat one-liner" {
		t.Errorf("todo checklist = %q", got)
	}
}

// TestWebTailLinesFallbackHTTP: the fallback path is wired into GET .../tail
// end to end for a herder that emits only lines.
func TestWebTailLinesFallbackHTTP(t *testing.T) {
	e := newCLIEnv(t, herdertest.Scenario{})
	sc := herdertest.Scenario{Rules: []herdertest.Rule{{
		Cmd:   "status",
		Match: map[string]string{"run": "h-lines"},
		Envelope: json.RawMessage(`{"ok":true,"data":{"tail":{"lines":[` +
			`"{\"type\":\"effect\",\"title\":\"file_system.bash\",\"createdAt\":1796826656327,\"detail\":{\"display\":{\"summary\":\"bash: go test ./...\"}},\"state\":{\"status\":\"completed\"}}",` +
			`"{\"type\":\"notice\",\"message\":\"Running hooks\"}"` +
			`]}},"error":null}`),
	}}}
	t.Setenv("DROVER_STUB_SCENARIO", herdertest.WriteScenario(t, t.TempDir(), sc))
	webCraftRun(t, e, "run-lines", &meta{Status: "running", ScriptName: "w.star", Repo: e.repo},
		`{"type":"dispatch","time":"2026-01-01T00:00:00Z","key":"k1","path":"main/a0","attempt":1,"route":{"executor":"vibe","model":"m","effort":"","profile":""},"label":"r1"}`,
		obsSettle("k1", "main/a0", "2026-01-01T00:01:00Z", 1, "ok", "h-lines", ""),
	)
	srv := webTestServer(t, e)
	code, _, body := webGet(t, srv, "/api/runs/run-lines/calls/h-lines/tail?lines=120")
	if code != 200 {
		t.Fatalf("tail: status %d\n%s", code, body)
	}
	var tr tailResponse
	if err := json.Unmarshal(body, &tr); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if len(tr.Events) != 2 || tr.Events[0].Kind != "tool" || tr.Events[0].Summary != "bash: go test ./..." {
		t.Errorf("events = %+v, want the parsed tool step", tr.Events)
	}
	if tr.HooksHidden != 1 || tr.Events[1].Kind != "hook" {
		t.Errorf("hook fallback = hooks_hidden %d events %+v, want 1 and a hook event", tr.HooksHidden, tr.Events)
	}
	if len(tr.Lines) != 2 {
		t.Errorf("lines = %v, want the raw lines kept alongside events", tr.Lines)
	}
}

// TestWebTailEmptyEventsAuthoritative: a modern herder that answers an
// explicit "events": [] with hooks_hidden > 0 is authoritative: the raw
// lines are NOT re-parsed into events and hooks_hidden is not overwritten.
func TestWebTailEmptyEventsAuthoritative(t *testing.T) {
	e := newCLIEnv(t, herdertest.Scenario{})
	sc := herdertest.Scenario{Rules: []herdertest.Rule{{
		Cmd:   "status",
		Match: map[string]string{"run": "h-empty-events"},
		Envelope: json.RawMessage(`{"ok":true,"data":{"tail":{"lines":[` +
			`"{\"type\":\"effect\",\"title\":\"file_system.bash\",\"detail\":{\"display\":{\"summary\":\"bash: make\"}}}"` +
			`],"events":[],"hooks_hidden":2}},"error":null}`),
	}}}
	t.Setenv("DROVER_STUB_SCENARIO", herdertest.WriteScenario(t, t.TempDir(), sc))
	webCraftRun(t, e, "run-empty-ev", &meta{Status: "running", ScriptName: "w.star", Repo: e.repo},
		`{"type":"dispatch","time":"2026-01-01T00:00:00Z","key":"k1","path":"main/a0","attempt":1,"route":{"executor":"vibe","model":"m","effort":"","profile":""},"label":"r1"}`,
		obsSettle("k1", "main/a0", "2026-01-01T00:01:00Z", 1, "ok", "h-empty-events", ""),
	)
	srv := webTestServer(t, e)
	code, _, body := webGet(t, srv, "/api/runs/run-empty-ev/calls/h-empty-events/tail?lines=120")
	if code != 200 {
		t.Fatalf("tail: status %d\n%s", code, body)
	}
	var tr tailResponse
	if err := json.Unmarshal(body, &tr); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if tr.NoStream {
		t.Fatalf("authoritative empty events reported no_stream: %+v", tr)
	}
	if len(tr.Events) != 0 {
		t.Errorf("events = %+v, want none: the explicit empty list is authoritative, lines must not be re-parsed", tr.Events)
	}
	if tr.HooksHidden != 2 {
		t.Errorf("hooks_hidden = %d, want the herder-reported 2 (not overwritten by a lines fallback)", tr.HooksHidden)
	}
	if len(tr.Lines) != 1 {
		t.Errorf("lines = %v, want the raw line preserved for the Raw JSONL view", tr.Lines)
	}
}

// TestWebTailMessageContentLines: a full legacy message line carrying its
// text in content parts keeps that text (the kind-word passthrough must not
// drop it), and its truncated twin recovers the same text via quoted-field
// extraction.
func TestWebTailMessageContentLines(t *testing.T) {
	t.Parallel()

	lines := []string{
		// Complete legacy message line: valid JSON, text in content parts.
		`{"id":"assistant-1","createdAt":1796738451320,"generationStatus":"completed","type":"message","role":"assistant","content":[{"type":"text","text":"Full message text."}]}`,
		// The same shape cut mid-value by herder's 500-character tail cap.
		`{"id":"assistant-1","createdAt":1796738451320,"generationStatus":"completed","type":"message","role":"assistant","content":[{"type":"text","text":"Truncated message text`,
	}
	events, hooksHidden := parseTailLines(lines)
	if hooksHidden != 0 {
		t.Errorf("hooks_hidden = %d, want 0", hooksHidden)
	}
	if len(events) != 2 {
		t.Fatalf("got %d events, want one per line", len(events))
	}
	for i, want := range []string{"Full message text.", "Truncated message text"} {
		if ev := events[i]; ev.Kind != "message" || ev.Summary != want {
			t.Errorf("event %d = %+v, want kind=message summary=%q", i, ev, want)
		}
	}
	if ev := events[0]; ev.Status != "ok" {
		t.Errorf("complete message status = %q, want ok from generationStatus completed", ev.Status)
	}
}

// TestWebTailTruncatedNumericExitCode: a truncated item.completed line whose
// exit_code is a bare JSON number (not a quoted string) still marks the step
// failed, while a zero code stays a clean tool step.
func TestWebTailTruncatedNumericExitCode(t *testing.T) {
	t.Parallel()

	lines := []string{
		`{"type":"item.completed","item":{"id":"item_1","type":"command_execution","command":"go test ./...","exit_code":1`,
		`{"type":"item.completed","item":{"id":"item_2","type":"command_execution","command":"go build ./...","exit_code":0`,
		`{"type":"item.completed","item":{"id":"item_3","type":"command_execution","command":"make lint","exit_code":"2"}`,
	}
	events, _ := parseTailLines(lines)
	if len(events) != 3 {
		t.Fatalf("got %d events, want one per line", len(events))
	}
	if ev := events[0]; ev.Kind != "error" || ev.Status != "error" {
		t.Errorf("numeric exit_code 1 = %+v, want kind=error status=error", ev)
	}
	if ev := events[1]; ev.Kind == "error" || ev.Status == "error" {
		t.Errorf("numeric exit_code 0 = %+v, want a clean tool step", ev)
	}
	if ev := events[2]; ev.Kind != "error" || ev.Status != "error" {
		t.Errorf("string exit_code 2 = %+v, want kind=error status=error", ev)
	}
}
