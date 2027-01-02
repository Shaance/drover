package herdertest

import (
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"
)

type invocation struct {
	argv  []string
	cmd   string
	pos   []string
	flags map[string]string
	multi map[string][]string // every value of a repeated flag, in order
	brief []byte
}

// Main is the stub herder entry point: it answers one herder invocation.
func Main(argv []string) int {
	stateDir := os.Getenv("HERDER_STATE_DIR")
	if stateDir == "" {
		fmt.Fprintln(os.Stderr, "stub herder: HERDER_STATE_DIR is required")
		return 2
	}
	if err := os.MkdirAll(stateDir, 0o755); err != nil {
		fmt.Fprintf(os.Stderr, "stub herder: %v\n", err)
		return 2
	}
	inv, err := parseInv(argv)
	if err != nil {
		// A failed invocation still logs its argv, so "no herder call"
		// assertions see it.
		logInvocation(stateDir, inv)
		printEnvelope(map[string]any{"ok": false, "data": nil, "error": err.Error()})
		return 2
	}
	s := &stub{dir: stateDir, inv: &inv}
	return s.run()
}
func parseInv(argv []string) (invocation, error) {
	inv := invocation{argv: argv, flags: map[string]string{}, multi: map[string][]string{}}
	for i := 0; i < len(argv); i++ {
		a := argv[i]
		if a == "--json" {
			continue
		}
		if strings.HasPrefix(a, "--") {
			name := strings.TrimPrefix(a, "--")
			if i+1 >= len(argv) || strings.HasPrefix(argv[i+1], "--") {
				inv.flags[name] = ""
				inv.multi[name] = append(inv.multi[name], "")
				continue
			}
			i++
			inv.flags[name] = argv[i]
			inv.multi[name] = append(inv.multi[name], argv[i])
			continue
		}
		if inv.cmd == "" {
			inv.cmd = a
		} else {
			inv.pos = append(inv.pos, a)
		}
	}
	if inv.cmd == "" {
		return inv, fmt.Errorf("stub herder: no command")
	}
	if b := inv.flags["brief"]; b != "" {
		data, err := os.ReadFile(b)
		if err != nil {
			return inv, fmt.Errorf("stub herder: reading brief: %w", err)
		}
		inv.brief = data
	}
	return inv, nil
}

func logInvocation(stateDir string, inv invocation) {
	e := LogEntry{Argv: inv.argv, PID: os.Getpid()}
	if inv.brief != nil {
		e.BriefB64 = base64.StdEncoding.EncodeToString(inv.brief)
	}
	line, _ := json.Marshal(e)
	f, err := os.OpenFile(filepath.Join(stateDir, "log.jsonl"), os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o644)
	if err != nil {
		return
	}
	fmt.Fprintf(f, "%s\n", line)
	f.Close()
}

func printEnvelope(v any) {
	b, _ := json.Marshal(v)
	fmt.Println(string(b))
}

// printNotFound prints the scoped not_found reply envelope and returns its
// exit code.
func printNotFound() int {
	printEnvelope(map[string]any{"ok": false, "data": map[string]any{"outcome": "not_found"}, "error": nil})
	return 1
}

type receipt struct {
	RunID    string `json:"run_id"`
	BriefB64 string `json:"brief_b64"`
	Attempt  int    `json:"attempt"`
}

type runMeta struct {
	ID              string         `json:"id"`
	Name            string         `json:"name"`
	Repo            string         `json:"repo"`
	Executor        string         `json:"executor"`
	Model           string         `json:"model"`
	RequestID       string         `json:"request_id"`
	Attempt         int            `json:"attempt"`
	RequestAttempts map[string]int `json:"request_attempts"`
	// Direct-mode fields: the managed worktree replaces Repo, SourceRepo
	// records the dispatch --repo, and Verifications lives in its own file.
	Mode            string   `json:"mode,omitempty"`
	SourceRepo      string   `json:"source_repo,omitempty"`
	WorktreeManaged bool     `json:"worktree_managed,omitempty"`
	BaselineCommit  string   `json:"baseline_commit,omitempty"`
	AuthorizedPaths []string `json:"authorized_paths,omitempty"`
	// AttemptUsage (Herder PR B) is included as data.run.attempt_usage in
	// every later reply for the run once a rule sets it.
	AttemptUsage []AttemptUsage `json:"attempt_usage,omitempty"`
	// Verification and ChangedFiles (Herder PR A) become the top-level
	// data.verification / data.changed_files of verify replies once a rule
	// sets them; unset means the 0.14.0 reply shape.
	Verification *stubVerification `json:"verification,omitempty"`
	ChangedFiles *[]string         `json:"changed_files,omitempty"`
}

type stub struct {
	dir       string
	inv       *invocation
	claimedID string // dispatch receipt claimed before a FIFO block, published after
	rule      *Rule  // the matched scenario rule, for direct-mode actions
}

// run executes the invocation and returns the exit code.
func (s *stub) run() int {
	sc := s.loadScenario()
	runID, haveRun := s.resolveRun()
	rule := s.matchRule(sc, runID)
	s.rule = rule
	// Log after the rule claim: a logged invocation has already spent its
	// rule, so a test that waits for the log line and kills the stub cannot
	// leave a Limit rule unclaimed for the next invocation to match.
	logInvocation(s.dir, *s.inv)
	if rule == nil {
		return s.defaults(runID, haveRun)
	}
	if code := checkRulePreconditions(rule); code != 0 {
		return code
	}
	if rule.SpawnGrandchild != "" {
		// A background child inside the stub's own process group, for the
		// verify PGID-kill tests; it dies with the group or outlives the stub.
		s.spawnGrandchild(rule)
	}
	if rule.Fifo != "" && s.inv.cmd == "dispatch" {
		// Statechart rule 4: a dispatch claims its receipt before blocking
		// and publishes the run after, so a kill in between leaves a visible
		// receipt and an absent run.
		if rule.ReceiptRunID != "" {
			s.claimReceipt(rule.ReceiptRunID)
			runID, haveRun = rule.ReceiptRunID, true
		} else if rule.CreateRun || len(rule.Envelope) == 0 {
			rid := s.inv.flags["request-id"]
			_, exists := s.readReceipt(receiptKey("dispatch", s.inv.flags["repo"], rid))
			if rid == "" || !exists {
				// No receipt yet: claim a fresh run ID now. An existing
				// receipt means a retry; the default path answers the replay
				// after the block instead of claiming again.
				s.claimedID = s.claimDispatchReceipt()
				runID, haveRun = s.claimedID, true
			}
		}
	}
	if rule.Fifo != "" {
		if err := s.blockOnFifo(rule.Fifo); err != nil {
			printEnvelope(map[string]any{"ok": false, "data": nil, "error": "fifo: " + err.Error()})
			return 92
		}
		if s.claimedID != "" && rule.Crash == 0 {
			s.publishDispatchRun(s.claimedID)
		}
	}
	if rule.CreateRun && s.inv.cmd == "dispatch" && s.claimedID == "" {
		if !haveRun {
			runID = s.createDispatchRun()
			haveRun = true
		}
	}
	if rule.ReceiptRunID != "" && s.inv.cmd == "dispatch" && rule.Fifo == "" {
		// Claim the receipt without publishing the run: a herder crash
		// between claim and publish.
		s.claimReceipt(rule.ReceiptRunID)
		haveRun = true
		runID = rule.ReceiptRunID
	}
	if rule.SetState != "" || rule.SetReport != "" {
		if !haveRun {
			printEnvelope(map[string]any{"ok": false, "data": nil, "error": "stub: rule needs a run but none resolves"})
			return 91
		}
		if rule.SetState != "" {
			s.writeFile(filepath.Join("runs", runID), "state", []byte(rule.SetState))
		}
		if rule.SetReport != "" {
			s.writeFile(filepath.Join("runs", runID), "report.md", []byte(rule.SetReport))
		}
	}
	if len(rule.AttemptUsage) > 0 || rule.Verification != nil || rule.ChangedFiles != nil {
		if !haveRun {
			printEnvelope(map[string]any{"ok": false, "data": nil, "error": "stub: rule needs a run but none resolves"})
			return 91
		}
		s.mutateRunMeta(runID, func(m *runMeta) {
			if len(rule.AttemptUsage) > 0 {
				m.AttemptUsage = rule.AttemptUsage
			}
			if rule.Verification != nil {
				m.Verification = rule.Verification
			}
			if rule.ChangedFiles != nil {
				m.ChangedFiles = rule.ChangedFiles
			}
		})
	}
	if rule.Crash != 0 {
		return rule.Crash
	}
	if code, rendered := renderRuleEnvelope(rule, runID, haveRun); rendered {
		return code
	}
	return s.defaults(runID, haveRun)
}

// checkRulePreconditions enforces the rule's require_file_glob and
// require_contains gates, printing the failure envelope. It returns 0 when
// both pass, else the exit code 90.
func checkRulePreconditions(rule *Rule) int {
	if rule.RequireFileGlob != "" {
		matches, err := filepath.Glob(rule.RequireFileGlob)
		if err != nil || len(matches) == 0 {
			printEnvelope(map[string]any{"ok": false, "data": nil, "error": "require_file_glob " + rule.RequireFileGlob + " matched nothing"})
			return 90
		}
	}
	if rc := rule.RequireContains; rc != nil {
		data, err := os.ReadFile(rc.Path)
		if err != nil || !strings.Contains(string(data), rc.Substr) {
			printEnvelope(map[string]any{"ok": false, "data": nil, "error": "require_contains " + rc.Path + " missing " + rc.Substr})
			return 90
		}
	}
	return 0
}

// renderRuleEnvelope answers with the rule's scripted envelope when one is
// set, substituting {{run_id}}. It reports whether an envelope was rendered
// and the exit code to return.
func renderRuleEnvelope(rule *Rule, runID string, haveRun bool) (int, bool) {
	if len(rule.Envelope) == 0 || string(rule.Envelope) == "null" {
		return 0, false
	}
	out := rule.Envelope
	if haveRun {
		out = json.RawMessage(strings.ReplaceAll(string(out), "{{run_id}}", runID))
	} else if strings.Contains(string(out), "{{run_id}}") {
		printEnvelope(map[string]any{"ok": false, "data": nil, "error": "stub: {{run_id}} in envelope but no run resolves"})
		return 93, true
	}
	var v any
	if err := json.Unmarshal(out, &v); err != nil {
		printEnvelope(map[string]any{"ok": false, "data": nil, "error": "stub: bad rule envelope: " + err.Error()})
		return 94, true
	}
	printEnvelope(v)
	if rule.Exit != nil {
		return *rule.Exit, true
	}
	if ok, _ := v.(map[string]any)["ok"].(bool); ok {
		return 0, true
	}
	return 1, true
}

// defaults answers with the herder-like default behavior.
func (s *stub) defaults(runID string, haveRun bool) int {
	inv := s.inv
	switch inv.cmd {
	case "dispatch":
		return s.defaultDispatch()
	case "wait":
		return s.defaultWait(runID, haveRun)
	case "status":
		return s.defaultStatus(runID, haveRun)
	case "report":
		return s.defaultReport(runID, haveRun)
	case "stop":
		return s.defaultStop(runID, haveRun)
	case "resume":
		return s.defaultResume(runID, haveRun)
	case "verify":
		return s.defaultVerify(runID, haveRun)
	case "clean":
		printEnvelope(map[string]any{"ok": true, "data": map[string]any{"cleaned": runID}, "error": nil})
		return 0
	}
	printEnvelope(map[string]any{"ok": false, "data": nil, "error": "stub herder: unknown command " + inv.cmd})
	return 2
}

// runJSON renders a run the way herder renders it in reply data: id, name,
// the run's own attempt and the request-ID reservations. A direct-mode run
// additionally carries its managed-worktree metadata and verification
// history, matching herder's flattened source_repo / worktree_managed keys.
func (s *stub) runJSON(runID string) map[string]any {
	m := s.readMeta(runID)
	ra := m.RequestAttempts
	if ra == nil {
		ra = map[string]int{}
	}
	out := map[string]any{"id": runID, "name": m.Name, "attempt": m.Attempt, "request_attempts": ra}
	if len(m.AttemptUsage) > 0 {
		out["attempt_usage"] = m.AttemptUsage
	}
	if m.Mode == "direct" {
		out["mode"] = m.Mode
		out["repo"] = m.Repo
		out["source_repo"] = m.SourceRepo
		out["worktree_managed"] = m.WorktreeManaged
		out["baseline_commit"] = m.BaselineCommit
		out["authorized_paths"] = m.AuthorizedPaths
		out["verifications"] = s.readVerifications(runID)
	}
	return out
}

// runEnvelopeData builds the Output::Run reply data (data.run with the
// observation, observed_attempt and report fields) that status, report, stop
// and verify share. observedAttempt is the attempt the caller captured BEFORE
// reading the report or running checks, so a concurrent resume between those
// operations cannot attribute old evidence to a newer attempt.
func (s *stub) runEnvelopeData(runID, state string, observedAttempt int, report any) map[string]any {
	return map[string]any{
		"run":              s.runJSON(runID),
		"observation":      map[string]any{"state": state, "evidence": "stub"},
		"observed_attempt": observedAttempt,
		"report":           report,
	}
}

// printRunEnvelope prints the Output::Run reply envelope and returns the exit
// code: 0 when ok, else 1.
func (s *stub) printRunEnvelope(ok bool, runID, state string, observedAttempt int, report any) int {
	printEnvelope(map[string]any{"ok": ok, "data": s.runEnvelopeData(runID, state, observedAttempt, report), "error": nil})
	if ok {
		return 0
	}
	return 1
}

func (s *stub) defaultDispatch() int {
	inv := s.inv
	repo, rid := inv.flags["repo"], inv.flags["request-id"]
	if s.claimedID == "" && rid != "" {
		if rec, ok := s.readReceipt(receiptKey("dispatch", repo, rid)); ok {
			if rec.BriefB64 == base64.StdEncoding.EncodeToString(inv.brief) {
				printEnvelope(map[string]any{"ok": true, "data": map[string]any{"outcome": "replayed", "run_id": rec.RunID}, "error": nil})
				return 0
			}
			printEnvelope(map[string]any{"ok": false, "data": map[string]any{"outcome": "request_conflict"}, "error": nil})
			return 1
		}
	}
	id := s.claimedID
	if id == "" {
		id = s.createDispatchRun()
	}
	printEnvelope(map[string]any{"ok": true, "data": map[string]any{
		"run_id": id, "run": s.runJSON(id),
		"launch_error": nil, "pane_error": nil,
	}, "error": nil})
	return 0
}

// claimReceipt records the receipt for the invocation's request ID, naming
// runID; it publishes no run.
func (s *stub) claimReceipt(runID string) {
	rid := s.inv.flags["request-id"]
	if rid == "" {
		return
	}
	s.writeJSON("requests", receiptKey("dispatch", s.inv.flags["repo"], rid)+".json", receipt{
		RunID: runID, BriefB64: base64.StdEncoding.EncodeToString(s.inv.brief), Attempt: 1,
	})
}

// claimDispatchReceipt reserves a fresh run ID and claims the invocation's
// request-ID receipt for it. The run is not yet published.
func (s *stub) claimDispatchReceipt() string {
	id := s.nextRunID()
	s.claimReceipt(id)
	return id
}

// publishDispatchRun writes the run record for a claimed run ID. A direct
// dispatch additionally creates the managed worktree (a real detached git
// worktree when the source repo is a git repo, a plain directory otherwise)
// and applies the matched rule's worktree edits into it.
func (s *stub) publishDispatchRun(id string) {
	inv := s.inv
	m := runMeta{ID: id, Name: inv.flags["name"], Repo: inv.flags["repo"],
		Executor: inv.flags["executor"], Model: inv.flags["model"],
		RequestID: inv.flags["request-id"], Attempt: 1, RequestAttempts: map[string]int{}}
	if inv.flags["mode"] == "direct" {
		wt := filepath.Join(s.dir, "worktrees", id)
		s.createWorktree(inv.flags["repo"], wt, inv.flags["worktree"])
		m.Mode = "direct"
		m.SourceRepo = inv.flags["repo"]
		m.WorktreeManaged = true
		m.Repo = wt
		m.BaselineCommit = inv.flags["worktree"]
		m.AuthorizedPaths = nonEmpty(inv.multi["path"])
	}
	s.writeJSON(filepath.Join("runs", id), "meta.json", m)
	s.writeFile(filepath.Join("runs", id), "state", []byte("running"))
	if m.Mode == "direct" && s.rule != nil {
		s.applyEdits(m.Repo, s.rule.WorktreeEdits)
	}
}

// applyEdits writes the rule's worktree edits into dir. A direct dispatch
// applies them at publish; a resume applies them to the repair turn's
// worktree so turn 2 sees the mutation.
func (s *stub) applyEdits(dir string, edits []FileEdit) {
	for _, e := range edits {
		path := filepath.Join(dir, e.Path)
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err == nil {
			_ = os.WriteFile(path, []byte(e.Content), 0o644)
		}
	}
}

// createDispatchRun claims and publishes a fresh dispatch run and returns its
// ID.
func (s *stub) createDispatchRun() string {
	id := s.claimDispatchReceipt()
	s.publishDispatchRun(id)
	return id
}

// fifoSelfTimeout bounds a stub's FIFO block so a stub whose parent died
// never blocks forever. Tests shrink it through DROVER_STUB_FIFO_SELF_TIMEOUT.
const fifoSelfTimeout = 30 * time.Second

// fifoTimeout returns the FIFO block bound, honoring the test override.
func fifoTimeout() time.Duration {
	if v := os.Getenv("DROVER_STUB_FIFO_SELF_TIMEOUT"); v != "" {
		if d, err := time.ParseDuration(v); err == nil && d > 0 {
			return d
		}
	}
	return fifoSelfTimeout
}

// blockOnFifo reads one byte from the FIFO gate, giving up after the
// self-timeout. The blocking open and read run in a goroutine — a blocking
// open waits for a writer and a non-blocking read returns EOF on macOS when no
// writer is attached — so the timeout select covers the whole wait; the stub
// exits right after a timeout, taking the goroutine with it.
func (s *stub) blockOnFifo(path string) error {
	done := make(chan error, 1)
	go func() {
		f, err := os.Open(path)
		if err != nil {
			done <- err
			return
		}
		defer f.Close()
		buf := make([]byte, 1)
		_, err = f.Read(buf)
		done <- err
	}()
	select {
	case err := <-done:
		return err
	case <-time.After(fifoTimeout()):
		return fmt.Errorf("self-timeout after %s waiting on %s", fifoTimeout(), path)
	}
}

// defaultWait answers `herder wait` the way real herder 0.14.0 does: the
// attempt and timed_out fields are derived from the --repo scope
// (wait.rs:400-405, output.rs:86-87, render.rs:47-50) and omitted when
// unscoped, and a missing run answers the structured not_found only when
// scoped — unscoped, Store::resolve fails with data null and its error text.
// A drover regression that drops --repo from a direct wait therefore fails
// the turn check (attempt decodes as 0) instead of settling silently.
func (s *stub) defaultWait(runID string, haveRun bool) int {
	scoped := s.inv.flags["repo"] != ""
	if !haveRun {
		if scoped {
			return printNotFound()
		}
		printEnvelope(map[string]any{"ok": false, "data": nil, "error": "run " + runID + ": 0 matches"})
		return 1
	}
	st := s.readState(runID)
	entry := map[string]any{"id": runID, "name": s.readMeta(runID).Name, "state": st,
		"report_path": filepath.Join(s.dir, "runs", runID, "report.md")}
	if scoped {
		entry["attempt"] = s.readMeta(runID).Attempt
	}
	settled := st == "finished" || st == "failed" || st == "stopped" || st == "blocked"
	if !settled {
		data := map[string]any{"runs": []any{entry}, "message": "wait timed out"}
		if scoped {
			data["timed_out"] = true
		}
		printEnvelope(map[string]any{"ok": false, "data": data, "error": nil})
		return 1
	}
	data := map[string]any{"runs": []any{entry}}
	if scoped {
		data["timed_out"] = false
	}
	printEnvelope(map[string]any{"ok": st == "finished", "data": data, "error": nil})
	if st == "finished" {
		return 0
	}
	return 1
}

func (s *stub) defaultStatus(runID string, haveRun bool) int {
	if !haveRun {
		return printNotFound()
	}
	m := s.readMeta(runID)
	return s.printRunEnvelope(true, runID, s.readState(runID), m.Attempt, nil)
}

func (s *stub) defaultReport(runID string, haveRun bool) int {
	if !haveRun {
		return printNotFound()
	}
	// The observed attempt is captured before the report is read, so a
	// concurrent resume cannot pair old report bytes with a newer attempt.
	m := s.readMeta(runID)
	path := filepath.Join(s.dir, "runs", runID, "report.md")
	data, err := os.ReadFile(path)
	report := map[string]any{"path": path, "message": "no report yet"}
	code := 1
	if err == nil {
		report = map[string]any{"path": path, "content": string(data)}
		code = 0
	}
	return s.printRunEnvelope(code == 0, runID, s.readState(runID), m.Attempt, report)
}

func (s *stub) defaultStop(runID string, haveRun bool) int {
	if !haveRun {
		printEnvelope(map[string]any{"ok": false, "data": nil, "error": "stub herder: unknown run " + runID})
		return 1
	}
	st := s.readState(runID)
	if st != "running" && st != "blocked" {
		printEnvelope(map[string]any{"ok": false, "data": nil, "error": fmt.Sprintf("cannot stop: state %s is not running or blocked", st)})
		return 1
	}
	s.writeFile(filepath.Join("runs", runID), "state", []byte("stopped"))
	m := s.readMeta(runID)
	return s.printRunEnvelope(true, runID, "stopped", m.Attempt, nil)
}

func (s *stub) defaultResume(runID string, haveRun bool) int {
	inv := s.inv
	if !haveRun {
		printEnvelope(map[string]any{"ok": false, "data": nil, "error": "stub herder: unknown run " + runID})
		return 1
	}
	if len(inv.brief) == 0 {
		printEnvelope(map[string]any{"ok": false, "data": nil, "error": "stub herder: empty delta brief"})
		return 2
	}
	rid := inv.flags["request-id"]
	if rid != "" {
		if rec, ok := s.readReceipt(receiptKey("resume", runID, rid)); ok {
			if rec.BriefB64 != base64.StdEncoding.EncodeToString(inv.brief) {
				// Herder fails an ensure! here: data null with its error
				// text, not dispatch's request_conflict outcome.
				printEnvelope(map[string]any{"ok": false, "data": nil,
					"error": fmt.Sprintf("request id %q already owns attempt %d with different brief bytes", rid, rec.Attempt)})
				return 1
			}
			// Replay: answer the recorded run without another launch.
			return s.defaultStatus(runID, true)
		}
	}
	// A new resume finishes atomically in the stub: next attempt, finished,
	// current report advanced by a rule's SetReport when one fired. A direct
	// run's resume carries the repair turn's worktree edits when the rule
	// sets them, so turn 2 verifies the mutated worktree.
	m := s.readMeta(runID)
	if m.Mode == "direct" && s.rule != nil && m.Repo != "" {
		s.applyEdits(m.Repo, s.rule.WorktreeEdits)
	}
	m.Attempt++
	if rid != "" {
		if m.RequestAttempts == nil {
			m.RequestAttempts = map[string]int{}
		}
		m.RequestAttempts[rid] = m.Attempt
	}
	s.writeJSON(filepath.Join("runs", runID), "meta.json", m)
	s.writeFile(filepath.Join("runs", runID), "state", []byte("finished"))
	if rid != "" {
		s.writeJSON("requests", receiptKey("resume", runID, rid)+".json", receipt{
			RunID: runID, BriefB64: base64.StdEncoding.EncodeToString(inv.brief), Attempt: m.Attempt,
		})
	}
	return s.defaultStatus(runID, true)
}

// ---- state helpers ----

func receiptKey(scope, a, b string) string {
	sum := sha256.Sum256([]byte(scope + "\x00" + a + "\x00" + b))
	return hex.EncodeToString(sum[:])
}

func (s *stub) resolveRun() (string, bool) {
	if len(s.inv.pos) > 0 {
		id := s.inv.pos[0]
		return id, s.runExists(id)
	}
	if rid := s.inv.flags["request-id"]; rid != "" && s.inv.cmd == "dispatch" {
		if rec, ok := s.readReceipt(receiptKey("dispatch", s.inv.flags["repo"], rid)); ok {
			return rec.RunID, true
		}
	}
	return "", false
}

func (s *stub) runExists(id string) bool {
	_, err := os.Stat(filepath.Join(s.dir, "runs", id, "meta.json"))
	return err == nil
}

func (s *stub) readReceipt(key string) (receipt, bool) {
	var r receipt
	data, err := os.ReadFile(filepath.Join(s.dir, "requests", key+".json"))
	if err != nil {
		return r, false
	}
	if err := json.Unmarshal(data, &r); err != nil {
		return r, false
	}
	return r, true
}

func (s *stub) readMeta(runID string) runMeta {
	var m runMeta
	data, err := os.ReadFile(filepath.Join(s.dir, "runs", runID, "meta.json"))
	if err == nil {
		_ = json.Unmarshal(data, &m)
	}
	return m
}

// mutateRunMeta reads, mutates and rewrites a run's meta.json; failures are
// silent like the stub's other state writes, so a test fails loudly on the
// missing field later.
func (s *stub) mutateRunMeta(runID string, fn func(*runMeta)) {
	path := filepath.Join(s.dir, "runs", runID, "meta.json")
	data, err := os.ReadFile(path)
	if err != nil {
		return
	}
	var m runMeta
	if json.Unmarshal(data, &m) != nil {
		return
	}
	fn(&m)
	if out, err := json.Marshal(m); err == nil {
		_ = os.WriteFile(path, out, 0o644)
	}
}

func (s *stub) readState(runID string) string {
	data, err := os.ReadFile(filepath.Join(s.dir, "runs", runID, "state"))
	if err != nil {
		return "unknown"
	}
	return strings.TrimSpace(string(data))
}

// writeFile writes data to <stateDir>/<rel>/<name>, creating the directory.
func (s *stub) writeFile(rel, name string, data []byte) {
	dir := filepath.Join(s.dir, rel)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return
	}
	_ = os.WriteFile(filepath.Join(dir, name), data, 0o644)
}

// writeJSON writes v as JSON to <stateDir>/<rel>/<name>, creating the directory.
func (s *stub) writeJSON(rel, name string, v any) {
	data, _ := json.Marshal(v)
	s.writeFile(rel, name, data)
}

// withFlock runs fn while holding an exclusive flock on the named state file
// (created when missing), so parallel stub processes never collide on it.
// When the file cannot be opened fn never runs.
func (s *stub) withFlock(name string, fn func(path string)) {
	path := filepath.Join(s.dir, name)
	f, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR, 0o644)
	if err != nil {
		return
	}
	defer f.Close()
	_ = syscall.Flock(int(f.Fd()), syscall.LOCK_EX)
	defer syscall.Flock(int(f.Fd()), syscall.LOCK_UN)
	fn(path)
}

// nextRunID allocates the next run ID under an flock, so parallel stub
// processes never collide.
func (s *stub) nextRunID() string {
	id := fmt.Sprintf("stub-%d", os.Getpid())
	s.withFlock("seq", func(path string) {
		data, _ := os.ReadFile(path)
		n, _ := strconv.Atoi(strings.TrimSpace(string(data)))
		n++
		_ = os.WriteFile(path, []byte(strconv.Itoa(n)), 0o644)
		id = fmt.Sprintf("stub-%04d", n)
	})
	return id
}

// ---- scenario ----

func (s *stub) loadScenario() *Scenario {
	path := os.Getenv("DROVER_STUB_SCENARIO")
	if path == "" {
		return &Scenario{}
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return &Scenario{}
	}
	var sc Scenario
	if err := json.Unmarshal(data, &sc); err != nil {
		return &Scenario{}
	}
	return &sc
}

// matchRule returns the first rule matching the invocation and records its
// firing under an flock so limits hold across stub processes.
func (s *stub) matchRule(sc *Scenario, runID string) *Rule {
	if len(sc.Rules) == 0 {
		return nil
	}
	var matched *Rule
	s.withFlock("rulecounts.json", func(path string) {
		counts := map[string]int{}
		if data, err := os.ReadFile(path); err == nil {
			_ = json.Unmarshal(data, &counts)
		}
		for i := range sc.Rules {
			r := &sc.Rules[i]
			if r.Cmd != s.inv.cmd || !s.matchAll(r.Match, runID) {
				continue
			}
			key := strconv.Itoa(i)
			if r.Limit > 0 && counts[key] >= r.Limit {
				continue
			}
			counts[key]++
			data, _ := json.Marshal(counts)
			_ = os.WriteFile(path, data, 0o644)
			matched = r
			return
		}
	})
	return matched
}

func (s *stub) matchAll(match map[string]string, runID string) bool {
	for k, want := range match {
		var got string
		switch k {
		case "run":
			got = runID
		case "executor":
			got = s.inv.flags["executor"]
		default:
			return false
		}
		if got != want {
			return false
		}
	}
	return true
}
