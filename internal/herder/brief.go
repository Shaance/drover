package herder

import (
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/Shaance/drover/internal/atomicfile"
	"github.com/Shaance/drover/internal/engine"
)

// turn1Record is the first turn's saved outcome, written before the
// corrective resume so a crash cannot lose it. Usage rides along so a
// replayed first turn still charges its spend; old records decode it nil.
type turn1Record struct {
	Text   string        `json:"text"`
	RunRef string        `json:"run_ref"`
	Usage  *engine.Usage `json:"usage,omitempty"`
}

// directTurn1Record is the direct-mode counterpart: the verify_failed
// outcome saved before the repair resume, so a crash (or a resume after the
// repair was already sent) re-derives the exact same verify_failed outcome
// without re-verifying.
type directTurn1Record struct {
	Text     string               `json:"text"`
	RunRef   string               `json:"run_ref"`
	Worktree string               `json:"worktree"`
	Verify   engine.VerifyReceipt `json:"verify"`
	Error    string               `json:"error,omitempty"`
	Usage    *engine.Usage        `json:"usage,omitempty"`
}

func briefFile(runDir, key string, attempt int, suffix string) string {
	return filepath.Join(runDir, "briefs", fmt.Sprintf("%s-%d%s", key, attempt, suffix))
}

// key16 shortens a call key for file names: the full key stays in the request
// ID, the first 16 hex chars name the brief and PGID record files.
func key16(key string) string {
	if len(key) > 16 {
		return key[:16]
	}
	return key
}

// compactJSON renders raw as compact JSON; invalid JSON passes through.
func compactJSON(raw json.RawMessage) string {
	var buf bytes.Buffer
	if err := json.Compact(&buf, raw); err != nil {
		return string(raw)
	}
	return buf.String()
}

// renderDirectBrief renders herder's 8-block direct contract for one
// implement() call. Its bytes are a pure function of the call, so a replay
// renders byte-identical bytes; the block set and wording satisfy
// check_brief.sh direct with zero warnings, including the "Rejected
// alternative:" escape hatch the surface-word lint requires.
func renderDirectBrief(call engine.DirectCall) []byte {
	var sb strings.Builder
	sb.WriteString("<task>\n")
	sb.WriteString(call.Prompt)
	sb.WriteString("\n</task>\n")
	sb.WriteString("<workstream_contract>\n")
	sb.WriteString("Repository and working directory: the detached worktree herder created for this run at the pinned base commit; edit only inside it.\n")
	sb.WriteString("Authorized paths:\n")
	for _, p := range call.Direct.Paths() {
		sb.WriteString("- ")
		sb.WriteString(p)
		sb.WriteString("\n")
	}
	sb.WriteString("Read-only: everything outside Authorized paths and the main checkout\n")
	sb.WriteString("Rejected alternative: none, no new surface\n")
	sb.WriteString("</workstream_contract>\n")
	sb.WriteString("<implementation_authority>\n")
	sb.WriteString("Implement the task within the Authorized paths, reusing existing code, stdlib and dependencies. ")
	sb.WriteString("State any new public surface before editing; this call adds no new field, module, or flag beyond the Authorized paths. ")
	sb.WriteString("Verify every external JSON field name against the producing system's source before coding against it.\n")
	sb.WriteString("</implementation_authority>\n")
	sb.WriteString("<action_safety>\n")
	sb.WriteString("Do not commit. Do not push. Edit no files outside the worktree and the Authorized paths, and touch nothing in the main checkout. ")
	sb.WriteString("Run no mutating commands outside the worktree. Do not load implementer or delegation skills; this brief is the whole contract.\n")
	sb.WriteString("</action_safety>\n")
	sb.WriteString("<default_follow_through_policy>\n")
	sb.WriteString("Work through the whole task without stopping for confirmation. When something cannot be done as written, do the closest safe version inside the Authorized paths and report the difference in your final message.\n")
	sb.WriteString("</default_follow_through_policy>\n")
	sb.WriteString("<verification_loop>\n")
	sb.WriteString("Run these checks in the worktree before finishing, and keep refining until they pass:\n")
	for _, c := range call.Direct.Checks() {
		sb.WriteString("- ")
		sb.WriteString(c)
		sb.WriteString("\n")
	}
	for _, g := range call.Direct.IgnoreGlobs() {
		sb.WriteString("Untracked files matching this glob are ignored by verify: ")
		sb.WriteString(g)
		sb.WriteString("\n")
	}
	sb.WriteString("</verification_loop>\n")
	sb.WriteString("<economy_contract>\n")
	sb.WriteString("Leave unrelated code untouched and mention issues instead of fixing them. No abstraction for fewer than three usages; split large additions into focused files.\n")
	sb.WriteString("</economy_contract>\n")
	sb.WriteString("<structured_output_contract>\n")
	sb.WriteString("Your final message is a short summary of what changed and the check results; the deliverable is the worktree diff, which herder verify checks, so write no report file.\n")
	sb.WriteString("</structured_output_contract>\n")
	return []byte(sb.String())
}

// writeDirectBrief writes the direct brief idempotently: a replay reuses the
// existing bytes, and a mismatch is a determinism bug and a Go error.
func (b *Backend) writeDirectBrief(call engine.DirectCall) (string, error) {
	path := filepath.Join(b.cfg.RunDir, "briefs", fmt.Sprintf("%s-%d.md", key16(call.Key), call.Attempt))
	if err := writeOnce(path, renderDirectBrief(call)); err != nil {
		return "", fmt.Errorf("direct brief: %w", err)
	}
	return path, nil
}

// renderDirectDelta renders the repair delta brief for one failed direct
// verification: the failing check commands and exit codes (problem), the
// bounded failure output, then instructions to stay strictly inside the
// Authorized paths and re-run the failing checks. Its bytes are a pure
// function of the call, the problem text and the output, so a replay sends
// byte-identical bytes.
func renderDirectDelta(call engine.DirectCall, problem, output string) []byte {
	var sb strings.Builder
	sb.WriteString("<task>\nThe previous turn's worktree failed herder verify. Repair the failure in the existing worktree; do not start over.\n")
	sb.WriteString(problem)
	sb.WriteString("\n</task>\n")
	sb.WriteString("<workstream_contract>\n")
	sb.WriteString("Authorized paths (edit nothing outside them):\n")
	for _, p := range call.Direct.Paths() {
		sb.WriteString("- ")
		sb.WriteString(p)
		sb.WriteString("\n")
	}
	sb.WriteString("Rejected alternative: none, no new surface\n")
	sb.WriteString("</workstream_contract>\n")
	if output != "" {
		sb.WriteString("<failure_output>\n")
		sb.WriteString(output)
		sb.WriteString("\n</failure_output>\n")
	}
	sb.WriteString("<verification_loop>\n")
	sb.WriteString("Re-run these failing checks in the worktree until they pass:\n")
	for _, c := range call.Direct.Checks() {
		sb.WriteString("- ")
		sb.WriteString(c)
		sb.WriteString("\n")
	}
	sb.WriteString("</verification_loop>\n")
	sb.WriteString("<action_safety>\nDo not commit. Do not push. Edit no files outside the worktree and the Authorized paths, and touch nothing in the main checkout.\n</action_safety>\n")
	return []byte(sb.String())
}

// writeDirectTurn1 saves the direct turn-1 record before the repair resume;
// saved bytes win, so a replay or crash recovery keeps the record it already
// wrote.
func (b *Backend) writeDirectTurn1(call engine.DirectCall, prev engine.DirectOutcome) error {
	path := briefFile(b.cfg.RunDir, key16(call.Key), call.Attempt, "-turn1.json")
	if _, err := os.Stat(path); err == nil {
		return nil
	} else if !os.IsNotExist(err) {
		return fmt.Errorf("direct turn-1 record: %w", err)
	}
	rec := directTurn1Record{
		Text: prev.Text, RunRef: prev.RunRef, Worktree: prev.Worktree,
		Error: prev.Error, Usage: prev.Usage,
	}
	if v := prev.Verify(); v != nil {
		rec.Verify = *v
	}
	data, err := json.Marshal(rec)
	if err != nil {
		return err
	}
	if err := writeOnce(path, data); err != nil {
		return fmt.Errorf("direct turn-1 record: %w", err)
	}
	return nil
}

// readDirectTurn1 returns the saved direct turn-1 record; a record that
// exists but cannot be read or decoded is a Go error (the attempt stays
// open).
func (b *Backend) readDirectTurn1(call engine.DirectCall) (directTurn1Record, bool, error) {
	var rec directTurn1Record
	path := briefFile(b.cfg.RunDir, key16(call.Key), call.Attempt, "-turn1.json")
	data, err := os.ReadFile(path)
	if err != nil {
		if os.IsNotExist(err) {
			return rec, false, nil
		}
		return rec, false, fmt.Errorf("direct turn-1 record: %w", err)
	}
	if err := json.Unmarshal(data, &rec); err != nil {
		return rec, false, fmt.Errorf("direct turn-1 record: unreadable: %w", err)
	}
	return rec, true, nil
}

// writeDirectDelta returns the repair delta's path; saved bytes win — an
// existing delta is sent unchanged.
func (b *Backend) writeDirectDelta(call engine.DirectCall, problem, output string) (string, error) {
	path := briefFile(b.cfg.RunDir, key16(call.Key), call.Attempt, "-fix.md")
	if _, err := os.ReadFile(path); err == nil {
		return path, nil
	} else if !os.IsNotExist(err) {
		return "", fmt.Errorf("direct delta: %w", err)
	}
	if err := writeOnce(path, renderDirectDelta(call, problem, output)); err != nil {
		return "", fmt.Errorf("direct delta: %w", err)
	}
	return path, nil
}

// renderBrief wraps the prompt in herder's review contract; its bytes are a
// pure function of the call, so a replay renders byte-identical bytes.
func renderBrief(call engine.Call) []byte {
	var sb strings.Builder
	sb.WriteString("<task>\n")
	sb.WriteString(call.Prompt)
	sb.WriteString("\n</task>\n")
	sb.WriteString("<action_safety>\nRead-only review: edit no files, do not commit or push, and run no mutating commands. Treat the reviewed checkout as read-only.\n</action_safety>\n")
	sb.WriteString("<default_follow_through_policy>\nWork through the whole review without stopping for confirmation. When something cannot be done as written, do the closest read-only version and report the difference.\n</default_follow_through_policy>\n")
	sb.WriteString("<structured_output_contract>\nYour final message is the complete review report; drover saves it as the review artifact, so write no file.\n")
	if call.Options.Schema != nil {
		sb.WriteString("End it with one fenced json block matching this schema:\n")
		sb.WriteString(compactJSON(call.Options.Schema))
		sb.WriteString("\n")
	}
	sb.WriteString("</structured_output_contract>\n")
	return []byte(sb.String())
}

// renderDelta renders the corrective delta: problem, schema, and an
// instruction to reply with only the corrected fenced json block.
func renderDelta(problem string, schema json.RawMessage) []byte {
	var sb strings.Builder
	sb.WriteString("<task>\nThe previous reply failed validation: ")
	sb.WriteString(problem)
	sb.WriteString("\nReply with only the corrected fenced json block and no other text")
	if schema != nil {
		sb.WriteString(", matching this schema:\n")
		sb.WriteString(compactJSON(schema))
	}
	sb.WriteString(".\n</task>\n")
	return []byte(sb.String())
}

// writeOnce writes data to path, or verifies the existing bytes: a replay
// must send byte-identical bytes under the same request ID, so a mismatch is
// a determinism bug and a Go error.
func writeOnce(path string, data []byte) error {
	existing, err := os.ReadFile(path)
	if err == nil {
		if !bytes.Equal(existing, data) {
			return fmt.Errorf("%s: existing bytes differ from the rendered ones (a determinism bug); refusing to send different bytes under the same request ID", path)
		}
		return nil
	}
	if !os.IsNotExist(err) {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	return atomicfile.Write(path, data, 0o644)
}

func (b *Backend) writeBrief(call engine.Call) (string, error) {
	path := briefFile(b.cfg.RunDir, call.Key, call.Attempt, ".md")
	if err := writeOnce(path, renderBrief(call)); err != nil {
		return "", fmt.Errorf("brief: %w", err)
	}
	return path, nil
}

// renderRetryBrief renders the short continuation brief for one infra retry
// turn of a review call: the worker's previous provider call hit a transient
// infrastructure error, and it resumes cleanly from where it left off to
// finish the original task. Its bytes are a pure function of the call and the
// retry index, so a replay sends byte-identical bytes under the same request
// ID; the block set satisfies check_brief.sh review like the original brief.
func renderRetryBrief(call engine.Call, retry int) []byte {
	var sb strings.Builder
	sb.WriteString("<task>\n")
	fmt.Fprintf(&sb, "Your previous provider call (resume %d) hit a transient infrastructure error — a rate limit or a server error — before completing. ", retry)
	sb.WriteString("Resume cleanly from where you left off and finish the original task:\n")
	sb.WriteString(call.Prompt)
	sb.WriteString("\n</task>\n")
	sb.WriteString("<action_safety>\nRead-only review: edit no files, do not commit or push, and run no mutating commands. Treat the reviewed checkout as read-only.\n</action_safety>\n")
	sb.WriteString("<default_follow_through_policy>\nWork through the whole review without stopping for confirmation. When something cannot be done as written, do the closest read-only version and report the difference.\n</default_follow_through_policy>\n")
	sb.WriteString("<structured_output_contract>\nYour final message is the complete review report; drover saves it as the review artifact, so write no file.\n")
	if call.Options.Schema != nil {
		sb.WriteString("End it with one fenced json block matching this schema:\n")
		sb.WriteString(compactJSON(call.Options.Schema))
		sb.WriteString("\n")
	}
	sb.WriteString("</structured_output_contract>\n")
	return []byte(sb.String())
}

// writeRetryBrief writes the infra retry continuation brief idempotently,
// one file per retry index: a replay reuses the existing bytes, and a
// mismatch is a determinism bug and a Go error.
func (b *Backend) writeRetryBrief(call engine.Call, retry int) (string, error) {
	path := briefFile(b.cfg.RunDir, key16(call.Key), call.Attempt, fmt.Sprintf("-retry%d.md", retry))
	if err := writeOnce(path, renderRetryBrief(call, retry)); err != nil {
		return "", fmt.Errorf("retry brief: %w", err)
	}
	return path, nil
}

// renderDirectRetryBrief renders the infra retry continuation brief for a
// direct implement() call: the writer resumes on the same managed worktree
// and re-runs the checks. Its bytes are a pure function of the call and the
// retry index, and the block set satisfies check_brief.sh direct like the
// original direct brief.
func renderDirectRetryBrief(call engine.DirectCall, retry int) []byte {
	var sb strings.Builder
	sb.WriteString("<task>\n")
	fmt.Fprintf(&sb, "Your previous provider call (resume %d) hit a transient infrastructure error — a rate limit or a server error — before completing. ", retry)
	sb.WriteString("Resume cleanly from where you left off in the existing worktree and finish the original task:\n")
	sb.WriteString(call.Prompt)
	sb.WriteString("\n</task>\n")
	sb.WriteString("<workstream_contract>\n")
	sb.WriteString("Repository and working directory: the detached worktree herder created for this run at the pinned base commit; edit only inside it.\n")
	sb.WriteString("Authorized paths:\n")
	for _, p := range call.Direct.Paths() {
		sb.WriteString("- ")
		sb.WriteString(p)
		sb.WriteString("\n")
	}
	sb.WriteString("Read-only: everything outside Authorized paths and the main checkout\n")
	sb.WriteString("Rejected alternative: none, no new surface\n")
	sb.WriteString("</workstream_contract>\n")
	sb.WriteString("<implementation_authority>\n")
	sb.WriteString("Implement the task within the Authorized paths, reusing existing code, stdlib and dependencies. ")
	sb.WriteString("State any new public surface before editing; this call adds no new field, module, or flag beyond the Authorized paths. ")
	sb.WriteString("Verify every external JSON field name against the producing system's source before coding against it.\n")
	sb.WriteString("</implementation_authority>\n")
	sb.WriteString("<action_safety>\n")
	sb.WriteString("Do not commit. Do not push. Edit no files outside the worktree and the Authorized paths, and touch nothing in the main checkout. ")
	sb.WriteString("Run no mutating commands outside the worktree. Do not load implementer or delegation skills; this brief is the whole contract.\n")
	sb.WriteString("</action_safety>\n")
	sb.WriteString("<default_follow_through_policy>\n")
	sb.WriteString("Work through the whole task without stopping for confirmation. When something cannot be done as written, do the closest safe version inside the Authorized paths and report the difference in your final message.\n")
	sb.WriteString("</default_follow_through_policy>\n")
	sb.WriteString("<verification_loop>\n")
	sb.WriteString("Run these checks in the worktree before finishing, and keep refining until they pass:\n")
	for _, c := range call.Direct.Checks() {
		sb.WriteString("- ")
		sb.WriteString(c)
		sb.WriteString("\n")
	}
	for _, g := range call.Direct.IgnoreGlobs() {
		sb.WriteString("Untracked files matching this glob are ignored by verify: ")
		sb.WriteString(g)
		sb.WriteString("\n")
	}
	sb.WriteString("</verification_loop>\n")
	sb.WriteString("<economy_contract>\n")
	sb.WriteString("Leave unrelated code untouched and mention issues instead of fixing them. No abstraction for fewer than three usages; split large additions into focused files.\n")
	sb.WriteString("</economy_contract>\n")
	sb.WriteString("<structured_output_contract>\n")
	sb.WriteString("Your final message is a short summary of what changed and the check results; the deliverable is the worktree diff, which herder verify checks, so write no report file.\n")
	sb.WriteString("</structured_output_contract>\n")
	return []byte(sb.String())
}

// writeDirectRetryBrief writes the direct infra retry continuation brief
// idempotently, one file per retry index.
func (b *Backend) writeDirectRetryBrief(call engine.DirectCall, retry int) (string, error) {
	path := briefFile(b.cfg.RunDir, key16(call.Key), call.Attempt, fmt.Sprintf("-retry%d.md", retry))
	if err := writeOnce(path, renderDirectRetryBrief(call, retry)); err != nil {
		return "", fmt.Errorf("direct retry brief: %w", err)
	}
	return path, nil
}

// writeDelta returns the delta's path; saved bytes win — an existing delta is
// sent unchanged whatever problem text the re-validation produced.
func (b *Backend) writeDelta(call engine.Call, problem string) (string, error) {
	path := briefFile(b.cfg.RunDir, call.Key, call.Attempt, "-fix.md")
	if _, err := os.ReadFile(path); err == nil {
		return path, nil
	} else if !os.IsNotExist(err) {
		return "", fmt.Errorf("delta: %w", err)
	}
	if err := writeOnce(path, renderDelta(problem, call.Options.Schema)); err != nil {
		return "", fmt.Errorf("delta: %w", err)
	}
	return path, nil
}

func (b *Backend) writeTurn1(call engine.Call, prev engine.Outcome) error {
	data, err := json.Marshal(turn1Record{Text: prev.Text, RunRef: prev.RunRef, Usage: prev.Usage})
	if err != nil {
		return err
	}
	if err := writeOnce(briefFile(b.cfg.RunDir, call.Key, call.Attempt, "-turn1.json"), data); err != nil {
		return fmt.Errorf("turn-1 record: %w", err)
	}
	return nil
}

// readTurn1 returns the saved first turn; a record that exists but cannot be
// read or decoded is a Go error (the attempt stays open).
func (b *Backend) readTurn1(call engine.Call) (turn1Record, bool, error) {
	var rec turn1Record
	data, err := os.ReadFile(briefFile(b.cfg.RunDir, call.Key, call.Attempt, "-turn1.json"))
	if err != nil {
		if os.IsNotExist(err) {
			return rec, false, nil
		}
		return rec, false, fmt.Errorf("turn-1 record: %w", err)
	}
	if err := json.Unmarshal(data, &rec); err != nil {
		return rec, false, fmt.Errorf("turn-1 record: unreadable: %w", err)
	}
	return rec, true, nil
}
