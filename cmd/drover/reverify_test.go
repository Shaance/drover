package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Shaance/drover/internal/checkout"
	"github.com/Shaance/drover/internal/engine"
	"github.com/Shaance/drover/internal/herdertest"
)

// reverifyScopeFailedRun drives a real `drover run` whose single implement()
// packet settles verify_failed because its edit sits outside the allowed
// paths (a scope failure, never repair-eligible), and returns the run ID.
func reverifyScopeFailedRun(t *testing.T, e *cliEnv) string {
	t.Helper()
	changed := []string{"extra/x.txt"}
	sc := herdertest.Scenario{Rules: []herdertest.Rule{
		{Cmd: "dispatch", CreateRun: true, SetState: "finished",
			WorktreeEdits: []herdertest.FileEdit{{Path: "extra/x.txt", Content: "x\n"}}},
		{Cmd: "wait"},
		{Cmd: "verify", Limit: 1},
		{Cmd: "verify", ChangedFiles: &changed},
	}}
	e.scenario = herdertest.WriteScenario(t, t.TempDir(), sc)
	script := e.writeScript("reverify.star", `def main():
    return implement("edit", model="m", paths=["a"], checks=["true"], label="p1")
`)
	_, stderr, code := e.run("run", script, "--repo", e.repo, "--route", "m=vibe:v1")
	if code != 3 || !strings.Contains(stderr, "verify_failed") {
		t.Fatalf("run exit %d stderr %q, want 3 with a verify_failed packet", code, stderr)
	}
	return runIDFrom(t, stderr)
}

// TestReverifyScopeThenLand: a scope-failed packet is re-verified with an
// added path prefix, the sidecar records the fresh receipt with its TreeOID
// while journal.jsonl stays byte-identical, and drover land then lands it
// with the TreeOID tamper check satisfied.
func TestReverifyScopeThenLand(t *testing.T) {
	t.Parallel()

	e := newCLIEnv(t, herdertest.Scenario{})
	runID := reverifyScopeFailedRun(t, e)
	runDir := runDirPath(e.stateDir, runID)
	journalBefore := mustRead(t, filepath.Join(runDir, "journal.jsonl"))

	stdout, stderr, code := e.run("reverify", runID, "--packet", "p1", "--add-path", "extra/", "--json")
	if code != 0 {
		t.Fatalf("reverify exit %d\n%s", code, stderr)
	}
	if !bytes.Equal(journalBefore, mustRead(t, filepath.Join(runDir, "journal.jsonl"))) {
		t.Error("reverify mutated journal.jsonl; the sidecar must be the only record")
	}
	var out struct {
		Passed   bool                 `json:"passed"`
		Worktree string               `json:"worktree"`
		Verify   engine.VerifyReceipt `json:"verify"`
		Added    []string             `json:"added_paths"`
	}
	if err := json.Unmarshal([]byte(stdout), &out); err != nil {
		t.Fatalf("reverify --json: %v\n%s", err, stdout)
	}
	if !out.Passed || out.Worktree == "" || out.Verify.TreeOID == "" {
		t.Fatalf("reverify output = %+v, want passed with worktree and tree_oid", out)
	}
	if len(out.Added) != 1 || out.Added[0] != "extra" {
		t.Errorf("added_paths = %v, want [extra]", out.Added)
	}
	recs, err := readReverify(runDir)
	if err != nil || len(recs) != 1 {
		t.Fatalf("reverify.json = %v (err %v), want one record", recs, err)
	}
	if recs[0].Verify == nil || recs[0].Verify.TreeOID == "" || !recs[0].Verify.ScopeOK {
		t.Fatalf("reverify.json record = %+v, want a scope-ok passing receipt with tree_oid", recs[0])
	}
	if _, stderr, code := e.run("land", runID, "--commit"); code != 0 {
		t.Fatalf("land exit %d\n%s", code, stderr)
	}
	if data, _ := os.ReadFile(filepath.Join(e.repo, "extra/x.txt")); string(data) != "x\n" {
		t.Errorf("extra/x.txt = %q after land, want the packet content", data)
	}
	if recs := readLandedFile(t, e, runID); len(recs) != 1 || recs[0].PacketID != "p1" {
		t.Errorf("landed.json = %+v, want the single p1 record", recs)
	}
}

// TestReverifyChecksOverrideOnFailedWorktree: a stopped (failed) direct writer
// whose checks were misconfigured is re-verified with an overridden check, and
// the overridden check is the one combinedVerify then runs.
func TestReverifyChecksOverrideOnFailedWorktree(t *testing.T) {
	t.Parallel()

	e := newCLIEnv(t, herdertest.Scenario{})
	changed := []string{"b/two.txt"}
	sc := herdertest.Scenario{Rules: []herdertest.Rule{
		{Cmd: "dispatch", CreateRun: true,
			WorktreeEdits: []herdertest.FileEdit{{Path: "b/two.txt", Content: "two\n"}}},
		{Cmd: "wait", SetState: "stopped", SetReport: "stopped\n"},
		{Cmd: "verify", ChangedFiles: &changed},
	}}
	e.scenario = herdertest.WriteScenario(t, t.TempDir(), sc)
	script := e.writeScript("failed.star", `def main():
    return implement("edit", model="m", paths=["b"], checks=["false"], label="p2")
`)
	_, stderr, code := e.run("run", script, "--repo", e.repo, "--route", "m=vibe:v1")
	if code != 3 || !strings.Contains(stderr, "settled failed") {
		t.Fatalf("run exit %d stderr %q, want 3 with a failed packet", code, stderr)
	}
	runID := runIDFrom(t, stderr)
	// The override both proves itself in the reverify worktree and leaves a
	// marker when combinedVerify runs it in the composed worktree.
	marker := filepath.Join(t.TempDir(), "combined-ran")
	check := fmt.Sprintf("test -f b/two.txt && touch %s", marker)
	if _, stderr, code := e.run("reverify", runID, "--packet", "p2", "--check", check); code != 0 {
		t.Fatalf("reverify exit %d\n%s", code, stderr)
	}
	if _, stderr, code := e.run("land", runID, "--verify"); code != 0 {
		t.Fatalf("land exit %d\n%s", code, stderr)
	}
	if _, err := os.Stat(marker); err != nil {
		t.Errorf("combined verify did not run the overridden check: %v", err)
	}
}

// TestReverifyFailureWritesNothing: a reverify that still fails exits 1,
// names the failing scope, and leaves no sidecar behind.
func TestReverifyFailureWritesNothing(t *testing.T) {
	t.Parallel()

	e := newCLIEnv(t, herdertest.Scenario{})
	runID := reverifyScopeFailedRun(t, e)
	runDir := runDirPath(e.stateDir, runID)
	_, stderr, code := e.run("reverify", runID, "--packet", "p1")
	if code != 1 || !strings.Contains(stderr, "out of scope: extra/x.txt") {
		t.Fatalf("reverify exit %d stderr %q, want exit 1 naming the out-of-scope file", code, stderr)
	}
	if _, err := os.Stat(reverifyPath(runDir)); !os.IsNotExist(err) {
		t.Errorf("reverify.json written on a failed reverify: %v", err)
	}
}

// TestReverifyBadAddPathExits2: every invalid --add-path is a usage error
// before any herder invocation.
func TestReverifyBadAddPathExits2(t *testing.T) {
	t.Parallel()

	e := newCLIEnv(t, herdertest.Scenario{})
	packets := []fakePacket{{id: "p1", status: "verify_failed", setup: func(t *testing.T, wt string) {
		writeFile(t, filepath.Join(wt, "a.txt"), "A\n")
	}}}
	fabricateLandRun(t, e, "reverify-badpath", packets)
	for _, p := range []string{"../escape", "src/*", ".git/foo"} {
		_, stderr, code := e.run("reverify", "reverify-badpath", "--packet", "p1", "--add-path", p)
		if code != 2 {
			t.Errorf("--add-path %q: exit %d, want 2\n%s", p, code, stderr)
		}
	}
	if n := e.logCount("status") + e.logCount("verify"); n != 0 {
		t.Errorf("herder ran %d time(s) for an invalid --add-path, want 0", n)
	}
}

// TestReverifyLegacyJournalFailsClosed: a legacy direct journal without a
// persisted DirectSpec can never be re-verified.
func TestReverifyLegacyJournalFailsClosed(t *testing.T) {
	t.Parallel()

	e := newCLIEnv(t, herdertest.Scenario{})
	packets := []fakePacket{{id: "p1", status: "verify_failed", setup: func(t *testing.T, wt string) {
		writeFile(t, filepath.Join(wt, "a.txt"), "A\n")
	}}}
	fabricateLandRun(t, e, "reverify-legacy", packets)
	_, stderr, code := e.run("reverify", "reverify-legacy", "--packet", "p1")
	if code != 1 || !strings.Contains(stderr, "no recorded direct spec in journal") {
		t.Fatalf("reverify exit %d stderr %q, want exit 1 naming the missing direct spec", code, stderr)
	}
	if n := e.logCount("verify"); n != 0 {
		t.Errorf("herder verify ran %d time(s), want 0", n)
	}
}

// reverifyRecordFor fabricates the exact reverify.json record for one
// fabricated packet, bound to its worktree, base and snapshot tree.
func reverifyRecordFor(t *testing.T, cs engine.CallState, base string, files []string) reverifyRecord {
	t.Helper()
	tree, _, err := checkout.Snapshot(context.Background(), checkout.LandPacket{
		ID: cs.RunRef, Worktree: cs.Worktree, BaseSHA: base, ChangedFiles: files,
	})
	if err != nil {
		t.Fatalf("Snapshot: %v", err)
	}
	var checks []engine.CheckResult
	for _, c := range cs.Verify.Checks {
		c := c
		checks = append(checks, c)
	}
	return reverifyRecord{
		CallPath: cs.Path, CallKey: cs.Key, Attempt: cs.Attempt, HerderRunID: cs.RunRef,
		BaseSHA: base, Worktree: cs.Worktree,
		Verify: &engine.VerifyReceipt{Verdict: "pass", ScopeOK: true, Checks: checks, ChangedFiles: files, TreeOID: tree},
	}
}

// TestLandIgnoresStaleReverifyRecord: a reverify record whose 4-tuple, base
// SHA, or receipt does not match the call is silently ignored, so the packet
// stays unlandable; the exact record is what lands it.
func TestLandIgnoresStaleReverifyRecord(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		name   string
		mutate func(rec *reverifyRecord)
	}{
		{"wrong call key", func(r *reverifyRecord) { r.CallKey = "k-other" }},
		{"wrong attempt", func(r *reverifyRecord) { r.Attempt = 2 }},
		{"wrong herder run", func(r *reverifyRecord) { r.HerderRunID = "herder-other" }},
		{"wrong base", func(r *reverifyRecord) { r.BaseSHA = strings.Repeat("b", 40) }},
		{"non-passing receipt", func(r *reverifyRecord) { r.Verify.Verdict = "fail" }},
		{"unbound receipt", func(r *reverifyRecord) { r.Verify.TreeOID = "" }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			e := newCLIEnv(t, herdertest.Scenario{})
			runID := "reverify-stale-" + strings.ReplaceAll(tc.name, " ", "-")
			packets := []fakePacket{{id: "p1", status: "verify_failed", checks: []string{"true"}, setup: func(t *testing.T, wt string) {
				writeFile(t, filepath.Join(wt, "a.txt"), "A\n")
			}}}
			runDir, base, _ := fabricateLandRun(t, e, runID, packets)
			states, err := engine.ReadState(runDir)
			if err != nil {
				t.Fatal(err)
			}
			cs := states[0]
			rec := reverifyRecordFor(t, cs, base, []string{"a.txt"})
			tc.mutate(&rec)
			if err := writeReverify(runDir, []reverifyRecord{rec}); err != nil {
				t.Fatal(err)
			}
			_, stderr, code := e.run("land", runID, "--packet", "p1")
			if code != 1 || !strings.Contains(stderr, `status "verify_failed", want ok`) {
				t.Fatalf("land exit %d stderr %q, want exit 1 refusing the unverified packet", code, stderr)
			}
		})
	}
	t.Run("exact record lands", func(t *testing.T) {
		t.Parallel()

		e := newCLIEnv(t, herdertest.Scenario{})
		packets := []fakePacket{{id: "p1", status: "verify_failed", checks: []string{"true"}, setup: func(t *testing.T, wt string) {
			writeFile(t, filepath.Join(wt, "a.txt"), "A\n")
		}}}
		runDir, base, _ := fabricateLandRun(t, e, "reverify-exact", packets)
		states, err := engine.ReadState(runDir)
		if err != nil {
			t.Fatal(err)
		}
		if err := writeReverify(runDir, []reverifyRecord{reverifyRecordFor(t, states[0], base, []string{"a.txt"})}); err != nil {
			t.Fatal(err)
		}
		if _, stderr, code := e.run("land", "reverify-exact", "--commit"); code != 0 {
			t.Fatalf("land exit %d\n%s", code, stderr)
		}
		if data, _ := os.ReadFile(filepath.Join(e.repo, "a.txt")); string(data) != "A\n" {
			t.Errorf("a.txt = %q after land", data)
		}
	})
}

// TestLandShipGateSurvivesReverify: a ship packet blocked as implement_failed
// was never reviewed, so a reverified receipt must not bypass ship's review
// gate during auto-land; the operator's explicit --packet still lands it.
func TestLandShipGateSurvivesReverify(t *testing.T) {
	t.Parallel()

	e := newCLIEnv(t, herdertest.Scenario{})
	packets := []fakePacket{{id: "p1", phase: "implement", status: "verify_failed", checks: []string{"true"},
		setup: func(t *testing.T, wt string) {
			writeFile(t, filepath.Join(wt, "file.txt"), "p1\n")
		}}}
	agents := []fakeAgentCall{{label: "review-p1-astra", phase: "review", status: "ok"}}
	runDir, base, _ := fabricateRun(t, e, "reverify-ship-gate", packets, agents)
	// Ship recorded the packet blocked (implement_failed, never fixed).
	if m, err := readMeta(runDir); err == nil {
		m.Status = "ok"
		if err := writeMeta(runDir, m); err != nil {
			t.Fatal(err)
		}
	}
	states, err := engine.ReadState(runDir)
	if err != nil {
		t.Fatal(err)
	}
	var cs engine.CallState
	for _, s := range states {
		if s.Kind == engine.CallKindDirect {
			cs = s
		}
	}
	payload := map[string]any{
		"ready": []string{}, "blocked": []string{"p1"}, "overlaps": []any{},
		"packets": []map[string]any{{
			"id": "p1", "status": "blocked", "fixed": false, "block_reason": "implement_failed",
			"initial_receipt": map[string]any{"run_id": cs.RunRef},
			"final_receipt":   map[string]any{"run_id": cs.RunRef},
		}},
	}
	data, err := json.Marshal(payload)
	if err != nil {
		t.Fatal(err)
	}
	writeFile(t, filepath.Join(runDir, "result.json"), string(data))
	if err := writeReverify(runDir, []reverifyRecord{reverifyRecordFor(t, cs, base, []string{"file.txt"})}); err != nil {
		t.Fatal(err)
	}
	_, stderr, code := e.run("land", "reverify-ship-gate")
	if code != 1 || !strings.Contains(stderr, `blocked in ship (status "blocked"); pass --packet explicitly to land it`) {
		t.Fatalf("auto land exit %d stderr %q, want the ship review-gate refusal", code, stderr)
	}
	if got := git(t, e.repo, "status", "--porcelain"); got != "" {
		t.Errorf("checkout dirty after refused auto land: %q", got)
	}
	if _, stderr, code := e.run("land", "reverify-ship-gate", "--packet", "p1", "--commit"); code != 0 {
		t.Fatalf("explicit --packet land exit %d\n%s", code, stderr)
	}
	if data, _ := os.ReadFile(filepath.Join(e.repo, "file.txt")); string(data) != "p1\n" {
		t.Errorf("file.txt = %q after explicit land", data)
	}
}
