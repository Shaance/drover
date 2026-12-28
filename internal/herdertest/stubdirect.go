package herdertest

import (
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"time"
)

// stubCheck is one row of a stored verification, shaped like herder's Check
// (domain.rs): exit_code is null when the command died on a signal.
type stubCheck struct {
	Command  string `json:"command"`
	ExitCode *int   `json:"exit_code"`
	Output   string `json:"output"`
}

// stubVerification mirrors herder's Verification (domain.rs): the checks list
// stores the scope row first, then the evidence collector, then the user
// commands, exactly like verify.rs writes them.
type stubVerification struct {
	Verdict   string      `json:"verdict"`
	Checks    []stubCheck `json:"checks"`
	Timestamp string      `json:"timestamp"`
	Attempt   int         `json:"attempt"`
}

// nonEmpty filters the empty values a valueless flag leaves in multi.
func nonEmpty(vs []string) []string {
	var out []string
	for _, v := range vs {
		if v != "" {
			out = append(out, v)
		}
	}
	return out
}

// createWorktree materializes a direct dispatch's managed worktree at wt:
// a real detached git worktree when repo is a git checkout containing spec,
// otherwise a plain directory. Failures are noted on stderr; the run record
// still publishes so the test fails loudly on the missing worktree later.
func (s *stub) createWorktree(repo, wt, spec string) {
	probe := exec.Command("git", "-C", repo, "rev-parse", "--verify", spec+"^{commit}")
	probe.Env = append(os.Environ(), "GIT_OPTIONAL_LOCKS=0")
	if err := probe.Run(); err == nil {
		cmd := exec.Command("git", "-C", repo, "worktree", "add", "--detach", wt, spec)
		cmd.Env = append(os.Environ(), "GIT_OPTIONAL_LOCKS=0")
		if out, err := cmd.CombinedOutput(); err != nil {
			fmt.Fprintf(os.Stderr, "stub herder: git worktree add failed: %v\n%s", err, out)
		}
		return
	}
	if err := os.MkdirAll(wt, 0o755); err != nil {
		fmt.Fprintf(os.Stderr, "stub herder: mkdir worktree: %v\n", err)
	}
}

// spawnGrandchild starts the rule's background command inside the stub's own
// process group (no Setpgid), writes its PID to the rule's pid file, and
// reaps it if it exits before the stub does.
func (s *stub) spawnGrandchild(rule *Rule) {
	cmd := exec.Command("/bin/sh", "-c", rule.SpawnGrandchild)
	if err := cmd.Start(); err != nil {
		fmt.Fprintf(os.Stderr, "stub herder: spawn grandchild: %v\n", err)
		return
	}
	if rule.GrandchildPIDFile != "" {
		_ = os.WriteFile(rule.GrandchildPIDFile, []byte(strconv.Itoa(cmd.Process.Pid)), 0o644)
	}
	go func() { _ = cmd.Wait() }()
}

// readVerifications loads a run's stored verification history; a run without
// one reads as an empty list, like herder's verifications: [].
func (s *stub) readVerifications(runID string) []stubVerification {
	vs := []stubVerification{}
	data, err := os.ReadFile(filepath.Join(s.dir, "runs", runID, "verifications.json"))
	if err == nil {
		_ = json.Unmarshal(data, &vs)
	}
	return vs
}

// appendVerification appends one entry to a run's verification history.
func (s *stub) appendVerification(runID string, v stubVerification) {
	vs := append(s.readVerifications(runID), v)
	s.writeJSON(filepath.Join("runs", runID), "verifications.json", vs)
}

// defaultVerify answers `herder verify` the way herder 0.14.0 does: --repo
// without --accept-with is refused (exit 2), the scope row and evidence
// collector precede the user check rows, the fresh entry is appended to
// run.verifications, and the reply is the Output::Run envelope (data.run
// with verifications, no top-level data.verification), exit 0 on pass else 1.
//
// The --repo refusal is deliberately stricter than the built 0.14.0 binary:
// cli.rs:185 declares `requires = "accept_with"` on verify's --repo, but
// empirically that clap rule does not fire (verified against the installed
// binary and a fresh build of a6322dc) — the binary accepts --repo as a mere
// scope filter. The stub enforces the declared contract as a tripwire so a
// drover regression that passes --repo to verify fails loudly here instead of
// silently scoping the verification.
func (s *stub) defaultVerify(runID string, haveRun bool) int {
	inv := s.inv
	if inv.flags["repo"] != "" && inv.flags["accept-with"] == "" {
		// The declared cli.rs contract (requires = "accept_with"), enforced
		// as a tripwire; see defaultVerify's doc comment.
		printEnvelope(map[string]any{"ok": false, "data": nil,
			"error": "error: the argument '--repo <REPO>' requires '--accept-with <ACCEPT_WITH>' but it was not provided"})
		return 2
	}
	if !haveRun {
		return printNotFound()
	}
	m := s.readMeta(runID)
	paths := nonEmpty(inv.multi["path"])
	if len(paths) == 0 {
		paths = m.AuthorizedPaths
	}
	if len(paths) == 0 && m.Mode != "review" {
		printEnvelope(map[string]any{"ok": false, "data": map[string]any{
			"message": "verify requires --path when none were recorded at dispatch"}, "error": nil})
		return 2
	}
	scopeCode, scopeOut := s.scopeCheck(m, paths, nonEmpty(inv.multi["ignore-glob"]))
	rows := []stubCheck{{Command: "baseline scope", ExitCode: &scopeCode, Output: scopeOut}}
	evidenceCode := 0
	rows = append(rows, stubCheck{Command: "collect_evidence.sh", ExitCode: &evidenceCode, Output: ""})
	ok := scopeCode == 0
	for _, c := range nonEmpty(inv.multi["check"]) {
		code, out := runCheck(m.Repo, c)
		rows = append(rows, stubCheck{Command: c, ExitCode: code, Output: out})
		if code == nil || *code != 0 {
			ok = false
		}
	}
	verdict := "pass"
	code := 0
	if !ok {
		verdict = "fail"
		code = 1
	}
	s.appendVerification(runID, stubVerification{
		Verdict: verdict, Checks: rows, Attempt: m.Attempt,
		Timestamp: time.Now().UTC().Format(time.RFC3339Nano),
	})
	// m was captured before the checks ran, so the envelope's
	// observed_attempt cannot be advanced by a concurrent resume. Herder PR
	// A's top-level data.verification / data.changed_files ride along when
	// the run record carries them (a rule set them); unset, the reply
	// keeps the 0.14.0 shape.
	data := s.runEnvelopeData(runID, s.readState(runID), m.Attempt, nil)
	if m.Verification != nil {
		data["verification"] = m.Verification
	}
	if m.ChangedFiles != nil {
		data["changed_files"] = *m.ChangedFiles
	}
	printEnvelope(map[string]any{"ok": code == 0, "data": data, "error": nil})
	if code == 0 {
		return 0
	}
	return 1
}

// runCheck executes one verify check command in the worktree and returns its
// exit code (nil when killed by a signal) and capped combined output.
func runCheck(dir, command string) (*int, string) {
	cmd := exec.Command("/bin/sh", "-c", command)
	cmd.Dir = dir
	cmd.Env = append(os.Environ(), "PYTHONDONTWRITEBYTECODE=1")
	out, err := cmd.CombinedOutput()
	if len(out) > 64<<10 {
		out = out[:64<<10]
	}
	if err == nil {
		code := 0
		return &code, string(out)
	}
	if cmd.ProcessState != nil {
		if code := cmd.ProcessState.ExitCode(); code >= 0 {
			return &code, string(out)
		}
	}
	return nil, string(out)
}

// scopeCheck is the stub's simplified baseline scope row: the changed paths
// (tracked differences against the baseline plus untracked files, minus
// ignored untracked artifacts) must all sit under an allowed path prefix, and
// a non-empty path list requires at least one change — the two invariants
// herder's scope_check enforces (verify.rs). Both listings are NUL-delimited
// like herder's own dirty_paths (verify.rs uses -z), so filenames with spaces
// or quoting-triggering bytes reach the prefix check verbatim.
func (s *stub) scopeCheck(m runMeta, paths, ignores []string) (int, string) {
	if m.BaselineCommit == "" {
		return 1, "no dispatch baseline; scope cannot be verified"
	}
	tracked, err := stubGit(m.Repo, "diff", "--name-only", "--no-renames", "-z", m.BaselineCommit, "--")
	if err != nil {
		return 1, "scope: " + err.Error()
	}
	untracked, err := stubGit(m.Repo, "ls-files", "--others", "--exclude-standard", "-z")
	if err != nil {
		return 1, "scope: " + err.Error()
	}
	changed := map[string]bool{}
	for _, p := range linesOf(tracked) {
		changed[p] = true
	}
	for _, p := range linesOf(untracked) {
		if changed[p] {
			continue
		}
		if ignoredArtifact(p, ignores) {
			continue
		}
		changed[p] = true
	}
	var violations []string
	for p := range changed {
		ok := false
		for _, prefix := range paths {
			if underPrefix(p, prefix) {
				ok = true
				break
			}
		}
		if !ok {
			violations = append(violations, p)
		}
	}
	if len(violations) > 0 {
		return 1, fmt.Sprintf("changed outside allowed paths (%s) since %.7s: %s",
			strings.Join(paths, ", "), m.BaselineCommit, strings.Join(violations, ", "))
	}
	if len(paths) > 0 && len(changed) == 0 {
		return 1, fmt.Sprintf("no new changes under allowed paths (%s) since %.7s", strings.Join(paths, ", "), m.BaselineCommit)
	}
	return 0, fmt.Sprintf("Allowed paths: %s. Baseline: %.7s.", strings.Join(paths, ", "), m.BaselineCommit)
}

// underPrefix mirrors herder's verify.rs under_prefix: component-wise prefix
// matching with a leading "." stripped from the prefix.
func underPrefix(path, prefix string) bool {
	prefix = strings.TrimPrefix(prefix, "./")
	prefix = strings.TrimSuffix(prefix, "/")
	if prefix == "" || prefix == "." {
		return true
	}
	return path == prefix || strings.HasPrefix(path, prefix+"/")
}

// ignoredArtifact reports whether an untracked path matches an ignore glob or
// one of herder's built-in default ignores. Globs match the full path or the
// base name; the defaults match any path component.
func ignoredArtifact(path string, ignores []string) bool {
	base := filepath.Base(path)
	for _, g := range ignores {
		if ok, _ := filepath.Match(g, path); ok {
			return true
		}
		if ok, _ := filepath.Match(g, base); ok {
			return true
		}
	}
	for _, part := range strings.Split(path, "/") {
		if part == "__pycache__" || part == ".pytest_cache" || part == ".DS_Store" {
			return true
		}
	}
	return false
}

// stubGit runs one read-only git command in dir and returns its stdout.
func stubGit(dir string, args ...string) (string, error) {
	cmd := exec.Command("git", append([]string{"-C", dir, "-c", "core.fsmonitor=false"}, args...)...)
	cmd.Env = append(os.Environ(), "GIT_OPTIONAL_LOCKS=0")
	out, err := cmd.CombinedOutput()
	if err != nil {
		return "", fmt.Errorf("git %s: %v: %s", strings.Join(args, " "), err, strings.TrimSpace(string(out)))
	}
	return string(out), nil
}

// linesOf splits a NUL-delimited git listing into its paths, verbatim: no
// trimming, so leading/trailing whitespace and quoting-triggering bytes in
// filenames survive (herder's verify.rs reads the same -z listings).
func linesOf(s string) []string {
	var out []string
	for _, p := range strings.Split(s, "\x00") {
		if p != "" {
			out = append(out, p)
		}
	}
	return out
}
