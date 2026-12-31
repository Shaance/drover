package main

import (
	"context"
	"embed"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/Shaance/drover/internal/proc"
)

//go:embed web/*
var webFS embed.FS

// Sentinels mapping run-resolution failures to HTTP statuses.
var (
	errBadRunID  = errors.New("invalid run ID")
	errNoSuchRun = errors.New("no such run")
)

// phaseCacheCap bounds the finished-run phase cache. A cache at the cap keeps
// its warm entries: storing either replaces the existing entry for the same
// run ID or skips admitting a new one, so 513+ historical runs never thrash
// the whole cache into misses on every scan. The cache is a warm-up
// optimisation over legacy runs, never a correctness store.
const phaseCacheCap = 512

// phaseFingerprint identifies one legacy finished run's phase projection by the
// stat identity of the two files it derives from, so any rewrite of meta.json
// or journal.jsonl invalidates the entry.
type phaseFingerprint struct {
	metaMod     int64
	metaSize    int64
	journalMod  int64
	journalSize int64
}

// phaseCacheEntry is one cached run: the fingerprint the entry was computed
// from and the rollup itself. Keying the map by run ID, not by fingerprint,
// makes stale-key accumulation unrepresentable: one run has at most one entry.
type phaseCacheEntry struct {
	fingerprint phaseFingerprint
	phases      []metaPhase
}

// webServer is the read-only localhost dashboard over the run store.
type webServer struct {
	stateDir string

	phaseMu    sync.RWMutex
	phaseCache map[string]phaseCacheEntry
}

// cachedPhases returns the cached phase projection for runID when it was
// computed from exactly this fingerprint.
func (s *webServer) cachedPhases(runID string, fp phaseFingerprint) ([]metaPhase, bool) {
	s.phaseMu.RLock()
	defer s.phaseMu.RUnlock()
	e, ok := s.phaseCache[runID]
	if !ok || e.fingerprint != fp {
		return nil, false
	}
	return e.phases, true
}

// storePhases records one run's phase projection under its fingerprint,
// replacing the run's own entry in place. A brand-new run at the cap is
// skipped so the warmed entries stay served instead of every scan thrashing
// into misses.
func (s *webServer) storePhases(runID string, fp phaseFingerprint, phases []metaPhase) {
	s.phaseMu.Lock()
	defer s.phaseMu.Unlock()
	if s.phaseCache == nil {
		s.phaseCache = map[string]phaseCacheEntry{}
	}
	if _, seen := s.phaseCache[runID]; !seen && len(s.phaseCache) >= phaseCacheCap {
		return
	}
	s.phaseCache[runID] = phaseCacheEntry{fingerprint: fp, phases: phases}
}

func newWebHandler(stateDir string) http.Handler {
	s := &webServer{stateDir: stateDir}
	mux := http.NewServeMux()
	mux.HandleFunc("/{$}", s.handleAsset("web/index.html", "text/html; charset=utf-8"))
	mux.HandleFunc("/style.css", s.handleAsset("web/style.css", "text/css; charset=utf-8"))
	mux.HandleFunc("/app.js", s.handleAsset("web/app.js", "text/javascript; charset=utf-8"))
	mux.HandleFunc("/vendor/highlight.min.js", s.handleAsset("web/vendor/highlight.min.js", "text/javascript; charset=utf-8"))
	mux.HandleFunc("/vendor/diff.min.js", s.handleAsset("web/vendor/diff.min.js", "text/javascript; charset=utf-8"))
	mux.HandleFunc("/runs/{id}", s.handleAsset("web/index.html", "text/html; charset=utf-8"))
	mux.HandleFunc("/api/runs", s.handleRuns)
	mux.HandleFunc("/api/runs/{id}", s.handleRunDetail)
	mux.HandleFunc("/api/runs/{id}/result", s.handleResult)
	mux.HandleFunc("/api/runs/{id}/calls/{call}/tail", s.handleTail)
	mux.HandleFunc("/api/runs/{id}/calls/{call}/report", s.handleReport)
	mux.HandleFunc("/api/runs/{id}/calls/{call}/diff", s.handleDiff)
	mux.HandleFunc("/api/limits", s.handleLimits)
	mux.HandleFunc("/api/events", s.handleEvents)
	return s.wrap(mux)
}

// wrap enforces the security boundaries on every route: security headers,
// loopback-only Host (DNS rebinding), GET/HEAD only, no ".." in the path.
func (s *webServer) wrap(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Security-Policy", "default-src 'self'; style-src 'self' 'unsafe-inline'")
		w.Header().Set("X-Content-Type-Options", "nosniff")
		w.Header().Set("Referrer-Policy", "no-referrer")
		if !loopbackHost(r.Host) {
			http.Error(w, "forbidden", http.StatusForbidden)
			return
		}
		if r.Method != http.MethodGet && r.Method != http.MethodHead {
			w.Header().Set("Allow", "GET, HEAD")
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		if strings.Contains(r.URL.Path, "..") {
			http.Error(w, "bad request", http.StatusBadRequest)
			return
		}
		next.ServeHTTP(w, r)
	})
}

// loopbackHost accepts 127.0.0.1, localhost or [::1], with or without a port.
func loopbackHost(hostport string) bool {
	host := hostport
	if h, _, err := net.SplitHostPort(hostport); err == nil {
		host = h
	}
	switch strings.ToLower(host) {
	case "127.0.0.1", "localhost", "::1", "[::1]":
		return true
	}
	return false
}

// handleAsset serves one embedded static file.
func (s *webServer) handleAsset(name, contentType string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		data, err := webFS.ReadFile(name)
		if err != nil {
			http.Error(w, "not found", http.StatusNotFound)
			return
		}
		w.Header().Set("Content-Type", contentType)
		w.Write(data)
	}
}

// cmdWeb serves the dashboard on 127.0.0.1 until SIGINT/SIGTERM.
func cmdWeb(args []string, stdout, stderr io.Writer) int {
	var cli webCLI
	if code := parseCommandArgs("web", args, &cli, stdout, stderr); code >= 0 {
		return code
	}
	port := 0
	if cli.Port != "" {
		n, err := strconv.Atoi(cli.Port)
		if err != nil || n < 0 || n > 65535 {
			return fail(stderr, 2, "bad --port %q: want 0..65535 (0 picks a free port)", cli.Port)
		}
		port = n
	}
	stateDir, err := stateDir()
	if err != nil {
		return fail(stderr, 2, "%v", err)
	}
	ln, err := net.Listen("tcp", fmt.Sprintf("127.0.0.1:%d", port))
	if err != nil {
		return fail(stderr, 1, "drover web: listen 127.0.0.1:%d: %v", port, err)
	}
	url := fmt.Sprintf("http://127.0.0.1:%d", ln.Addr().(*net.TCPAddr).Port)
	fmt.Fprintf(stdout, "drover web: %s\n", url)
	if !cli.NoOpen {
		openBrowser(url, stderr)
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	srv := &http.Server{
		Handler:     newWebHandler(stateDir),
		BaseContext: func(net.Listener) context.Context { return ctx },
	}
	shutdownDone := make(chan struct{})
	go func() {
		defer close(shutdownDone)
		<-ctx.Done()
		shut, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		srv.Shutdown(shut)
	}()
	if err := srv.Serve(ln); err != nil && !errors.Is(err, http.ErrServerClosed) {
		return fail(stderr, 1, "drover web: %v", err)
	}
	<-shutdownDone
	return 0
}

// openBrowser opens the dashboard URL once; the printed URL is the fallback.
func openBrowser(url string, stderr io.Writer) {
	if runtime.GOOS != "darwin" {
		return
	}
	if err := exec.Command("open", url).Start(); err != nil {
		fmt.Fprintf(stderr, "drover web: open browser: %v\n", err)
	}
}

// resultLstat refuses a missing, symlinked or otherwise non-regular
// result.json inside root. It is the one owner of that rule: the metadata-only
// probe and the served read both ask it.
func resultLstat(root *os.Root) error {
	li, err := root.Lstat("result.json")
	if err != nil {
		return err
	}
	if !li.Mode().IsRegular() {
		return errResultNotRegular
	}
	return nil
}

// resultFileOpen is the one owner of the result.json lookup: the file is opened
// inside dir (os.OpenRoot, so no path escapes it) and resultLstat's rule holds
// on both the entry and the opened descriptor. It reads no bytes, so a
// metadata-only caller pays no body read.
func resultFileOpen(dir string) (*os.File, error) {
	root, err := os.OpenRoot(dir)
	if err != nil {
		return nil, err
	}
	defer root.Close()
	if lerr := resultLstat(root); lerr != nil {
		return nil, lerr
	}
	f, err := root.Open("result.json")
	if err != nil {
		return nil, err
	}
	if fi, serr := f.Stat(); serr != nil || !fi.Mode().IsRegular() {
		f.Close()
		return nil, errResultNotRegular
	}
	return f, nil
}

// resultFile is resultFileOpen plus its contents: the bytes a served
// result.json must keep verbatim. A missing file reports os.ErrNotExist so
// each caller can choose its own wording.
func resultFile(dir string) ([]byte, error) {
	f, err := resultFileOpen(dir)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	return io.ReadAll(f)
}

// errResultNotRegular is resultLstat's refusal of a result.json that is not a
// plain file: a directory, a device, a symlink.
var errResultNotRegular = errors.New("result.json is not a regular file")

// handleResult serves a finished ok run's result.json verbatim; a live or
// non-ok run gets 409, a missing or symlinked file 404 (see resultFile).
func (s *webServer) handleResult(w http.ResponseWriter, r *http.Request) {
	m, dir, err := s.loadMeta(r.PathValue("id"))
	if err != nil {
		writeRunErr(w, err)
		return
	}
	held, _, _ := proc.Probe(lockPath(dir))
	if held || m.Status != "ok" {
		respondErr(w, http.StatusConflict, fmt.Sprintf("run %s is %s; result.json is served for finished ok runs only", m.RunID, m.Status))
		return
	}
	data, err := resultFile(dir)
	switch {
	case errors.Is(err, errResultNotRegular), errors.Is(err, os.ErrNotExist):
		respondErr(w, http.StatusNotFound, err.Error())
		return
	case err != nil:
		respondErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.Write(data)
}

// webRunTitle derives the human run title: meta.json's "title" when stamped,
// else deriveTitle from args.json (truncating long target paragraphs cleanly
// at the first clause / 72 runes), else "<workflow> on <repo>".
func webRunTitle(m *meta, runDir string) string {
	if m.Title != "" {
		return m.Title
	}
	if data, err := os.ReadFile(filepath.Join(runDir, "args.json")); err == nil {
		if t := deriveRunTitle("", m.ScriptName, data); t != "" {
			return t
		}
	}
	wf := workflowDisplayName(m.ScriptName)
	if repo := repoBase(m.Repo); repo != "" {
		return wf + " on " + repo
	}
	return wf
}

func repoBase(repo string) string {
	if repo == "" {
		return ""
	}
	return filepath.Base(repo)
}

func (s *webServer) runsPayload(now time.Time) runsPayload {
	rows, _ := scanRuns(s.stateDir) // an unreadable store lists no runs
	runs := make([]runSummary, 0, len(rows))
	for _, row := range rows {
		runs = append(runs, s.summarize(row, now))
	}
	return runsPayload{GeneratedAt: now.UTC().Format(time.RFC3339Nano), Runs: runs}
}

// hasResultFile reports whether dir holds a regular result.json the dashboard
// may serve. It is a metadata probe only — one Lstat under os.OpenRoot, no open
// and no body read — so the overview's 1s SSE tick stays a tier-1 scan.
func hasResultFile(dir string) bool {
	root, err := os.OpenRoot(dir)
	if err != nil {
		return false
	}
	defer root.Close()
	return resultLstat(root) == nil
}

func respondJSON(w http.ResponseWriter, v any) {
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(v)
}

func respondErr(w http.ResponseWriter, code int, msg string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	json.NewEncoder(w).Encode(map[string]string{"error": msg})
}
