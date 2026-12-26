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
// corrective resume so a crash cannot lose it.
type turn1Record struct {
	Text   string `json:"text"`
	RunRef string `json:"run_ref"`
}

func briefFile(runDir, key string, attempt int, suffix string) string {
	return filepath.Join(runDir, "briefs", fmt.Sprintf("%s-%d%s", key, attempt, suffix))
}

// compactJSON renders raw as compact JSON; invalid JSON passes through.
func compactJSON(raw json.RawMessage) string {
	var buf bytes.Buffer
	if err := json.Compact(&buf, raw); err != nil {
		return string(raw)
	}
	return buf.String()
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
	data, err := json.Marshal(turn1Record{Text: prev.Text, RunRef: prev.RunRef})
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
