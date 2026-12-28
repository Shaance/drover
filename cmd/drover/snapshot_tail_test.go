package main

// snapshot_tail_test.go unit-tests the new tail-scan helper introduced by the
// carry-back. It references scanEventTail, which does not exist in the frozen
// original, so this file fails on frozen at compile time; the behavioral
// coverage of the same rules on frozen is in snapshot_rules_test.go
// (TestRulesF5aTailReadsBigLastLine, TestRulesF5cDurationsNeverNegative) and
// in the corpus race.

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func tailWrite(t *testing.T, content string) *os.File {
	t.Helper()
	p := filepath.Join(t.TempDir(), "events.jsonl")
	if err := os.WriteFile(p, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
	f, err := os.Open(p)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { f.Close() })
	return f
}

func TestScanEventTailReadsWholeBigLine(t *testing.T) {
	t.Parallel()

	big := `{"type":"tool_call","title":"apply_patch","output":"` + strings.Repeat("A", 20*1024) + `"}`
	f := tailWrite(t, "{\"title\":\"bash\"}\n"+big+"\n")
	st, err := f.Stat()
	if err != nil {
		t.Fatal(err)
	}
	if got := scanEventTail(f, st.Size()); got != "apply_patch" {
		t.Errorf("scanEventTail = %q, want apply_patch", got)
	}
}

func TestScanEventTailToleratesShrink(t *testing.T) {
	t.Parallel()

	// The recorded size is larger than the file: ReadAt returns io.EOF and
	// the scan must still return the kind from the bytes actually read.
	f := tailWrite(t, "{\"title\":\"x\"}\n")
	if got := scanEventTail(f, 100); got != "x" {
		t.Errorf("scanEventTail with inflated size = %q, want x", got)
	}
}

func TestScanEventTailShrinkNoTrailingNewline(t *testing.T) {
	t.Parallel()

	// The recorded size is stale (the file shrank concurrently) and the
	// final valid JSON line has no trailing newline: the scan must parse
	// the bytes actually read, never zero-pad up to the stale size.
	f := tailWrite(t, "{\"title\":\"a\"}\n{\"title\":\"b\"}")
	if got := scanEventTail(f, 100); got != "b" {
		t.Errorf("scanEventTail shrink without trailing newline = %q, want b", got)
	}
	g := tailWrite(t, "{\"title\":\"solo\"}")
	if got := scanEventTail(g, 100); got != "solo" {
		t.Errorf("scanEventTail single line without trailing newline = %q, want solo", got)
	}
}

func TestScanEventTailCapSkipsHugeLine(t *testing.T) {
	t.Parallel()

	// A single line larger than the 256 KiB cap yields no kind rather than
	// a truncated parse.
	big := `{"title":"huge","output":"` + strings.Repeat("B", 300*1024) + `"}`
	f := tailWrite(t, big+"\n")
	st, err := f.Stat()
	if err != nil {
		t.Fatal(err)
	}
	if got := scanEventTail(f, st.Size()); got != "" {
		t.Errorf("scanEventTail over the cap = %q, want \"\"", got)
	}
}

func TestScanEventTailSkipsTornAndCRLF(t *testing.T) {
	t.Parallel()

	f := tailWrite(t, "{\"title\":\"z\"}\r\n{\"tit")
	st, err := f.Stat()
	if err != nil {
		t.Fatal(err)
	}
	if got := scanEventTail(f, st.Size()); got != "z" {
		t.Errorf("scanEventTail with CRLF + torn tail = %q, want z", got)
	}
}

func TestScanEventTailEmptyAndMissing(t *testing.T) {
	t.Parallel()

	f := tailWrite(t, "")
	if got := scanEventTail(f, 0); got != "" {
		t.Errorf("scanEventTail empty = %q, want \"\"", got)
	}
	if got := scanEventTail(f, 100); got != "" {
		t.Errorf("scanEventTail empty inflated = %q, want \"\"", got)
	}
}

func TestScanEventTailLastKindWins(t *testing.T) {
	t.Parallel()

	f := tailWrite(t, "{\"title\":\"first\"}\n{\"a\":1}\n{\"title\":\"last\"}\n")
	st, err := f.Stat()
	if err != nil {
		t.Fatal(err)
	}
	if got := scanEventTail(f, st.Size()); got != "last" {
		t.Errorf("scanEventTail = %q, want last (a later kind-less line must not mask it)", got)
	}
}
