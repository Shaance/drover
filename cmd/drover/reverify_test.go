package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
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
	// marker when combinedVerify runs it in the composed worktree. The marker
	// is removed after reverify and before land, so its presence afterwards
	// proves combinedVerify itself ran the overridden check instead of the
	// reverify pass having left it behind.
	marker := filepath.Join(t.TempDir(), "combined-ran")
	check := fmt.Sprintf("test -f b/two.txt && touch %s", marker)
	if _, stderr, code := e.run("reverify", runID, "--packet", "p2", "--check", check); code != 0 {
		t.Fatalf("reverify exit %d\n%s", code, stderr)
	}
	if err := os.Remove(marker); err != nil {
		t.Fatalf("reverify did not run the overridden check in its own worktree: %v", err)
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
	// The --json document of a failed reverify must be a complete, non-null
	// report of the failure rather than a partial one.
	stdout, stderr, code := e.run("reverify", runID, "--packet", "p1", "--json")
	if code != 1 {
		t.Fatalf("reverify --json exit %d, want 1\n%s", code, stderr)
	}
	var got map[string]any
	if err := json.Unmarshal([]byte(stdout), &got); err != nil {
		t.Fatalf("unmarshal reverify --json %q: %v", stdout, err)
	}
	if got["passed"] != false {
		t.Errorf("passed = %v, want false", got["passed"])
	}
	if sha, _ := got["base_sha"].(string); sha == "" {
		t.Errorf("base_sha = %v, want the call's base commit", got["base_sha"])
	}
	for _, k := range []string{"added_paths", "checks_override"} {
		if _, ok := got[k].([]any); !ok {
			t.Errorf("%s = %v, want a JSON array (empty, never null)", k, got[k])
		}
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

// TestLandShipGateNoReviewResults: a ship run that lost its result.json — the
// review verdicts are simply gone — must still refuse to auto-land a
// reverified packet, while the operator's explicit --packet lands it. The run
// is recognized as a ship run from its recorded script name and from the
// journaled recheck phase, so neither signal alone can be lost. A journaled
// "review" phase is deliberately not one of them: wave.star takes an optional
// review phase too.
func TestLandShipGateNoReviewResults(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		name       string
		scriptName string
		agents     []fakeAgentCall
	}{
		{"no script name, journaled recheck phase", "", []fakeAgentCall{{label: "recheck-p1-astra", phase: "recheck", status: "ok"}}},
		{"ship script name, no review call", "ship.star", nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			e := newCLIEnv(t, herdertest.Scenario{})
			packets := []fakePacket{{id: "p1", status: "verify_failed", checks: []string{"true"},
				setup: func(t *testing.T, wt string) {
					writeFile(t, filepath.Join(wt, "file.txt"), "p1\n")
				}}}
			runID := "reverify-ship-noresults-" + strings.ReplaceAll(tc.name, " ", "-")
			runDir, base, _ := fabricateRun(t, e, runID, packets, tc.agents)
			m, err := readMeta(runDir)
			if err != nil {
				t.Fatal(err)
			}
			m.Status, m.ScriptName = "ok", tc.scriptName
			if err := writeMeta(runDir, m); err != nil {
				t.Fatal(err)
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
			if err := writeReverify(runDir, []reverifyRecord{reverifyRecordFor(t, cs, base, []string{"file.txt"})}); err != nil {
				t.Fatal(err)
			}
			_, stderr, code := e.run("land", runID)
			if code != 1 || !strings.Contains(stderr, "ship review results are unavailable; pass --packet explicitly to land a reverified packet") {
				t.Fatalf("auto land exit %d stderr %q, want the missing-review-results refusal", code, stderr)
			}
			if got := git(t, e.repo, "status", "--porcelain"); got != "" {
				t.Errorf("checkout dirty after refused auto land: %q", got)
			}
			if _, stderr, code := e.run("land", runID, "--packet", "p1", "--commit"); code != 0 {
				t.Fatalf("explicit --packet land exit %d\n%s", code, stderr)
			}
			if data, _ := os.ReadFile(filepath.Join(e.repo, "file.txt")); string(data) != "p1\n" {
				t.Errorf("file.txt = %q after explicit land", data)
			}
		})
	}
}

// TestLandReverifiedWaveReviewAutoLands: wave.star takes an optional review
// phase too, so a journaled "review" phase never marks a run as a ship run. A
// reviewed wave packet with no ship result.json must therefore still auto-land
// once it is reverified, instead of demanding the operator's --packet.
func TestLandReverifiedWaveReviewAutoLands(t *testing.T) {
	t.Parallel()

	e := newCLIEnv(t, herdertest.Scenario{})
	packets := []fakePacket{{id: "p1", phase: "implement", status: "verify_failed", checks: []string{"true"},
		setup: func(t *testing.T, wt string) {
			writeFile(t, filepath.Join(wt, "file.txt"), "p1\n")
		}}}
	agents := []fakeAgentCall{{label: "review-p1-astra", phase: "review", status: "ok"}}
	runDir, base, _ := fabricateRun(t, e, "reverify-wave-review", packets, agents)
	m, err := readMeta(runDir)
	if err != nil {
		t.Fatal(err)
	}
	m.Status, m.ScriptName = "ok", "wave.star"
	if err := writeMeta(runDir, m); err != nil {
		t.Fatal(err)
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
	if err := writeReverify(runDir, []reverifyRecord{reverifyRecordFor(t, cs, base, []string{"file.txt"})}); err != nil {
		t.Fatal(err)
	}
	if _, stderr, code := e.run("land", "reverify-wave-review", "--commit"); code != 0 {
		t.Fatalf("auto land exit %d, want the reviewed wave packet to auto-land\n%s", code, stderr)
	}
	if data, _ := os.ReadFile(filepath.Join(e.repo, "file.txt")); string(data) != "p1\n" {
		t.Errorf("file.txt = %q after land", data)
	}
}

// TestLandReverifiedDirectRecheckPhaseAutoLands: the journaled "recheck" phase
// is a ship signal only for a review call. A wave.star direct packet whose
// operator-defined phase happens to be "recheck" is still a plain direct
// packet, so it auto-lands once reverified instead of demanding --packet.
func TestLandReverifiedDirectRecheckPhaseAutoLands(t *testing.T) {
	t.Parallel()

	e := newCLIEnv(t, herdertest.Scenario{})
	packets := []fakePacket{{id: "p1", phase: "recheck", status: "verify_failed", checks: []string{"true"},
		setup: func(t *testing.T, wt string) {
			writeFile(t, filepath.Join(wt, "file.txt"), "p1\n")
		}}}
	runDir, base, _ := fabricateLandRun(t, e, "reverify-direct-recheck", packets)
	m, err := readMeta(runDir)
	if err != nil {
		t.Fatal(err)
	}
	m.Status, m.ScriptName = "ok", "wave.star"
	if err := writeMeta(runDir, m); err != nil {
		t.Fatal(err)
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
	if cs.Phase != "recheck" || cs.Kind != engine.CallKindDirect {
		t.Fatalf("fabricated call = kind %q phase %q, want the direct packet with phase recheck", cs.Kind, cs.Phase)
	}
	if err := writeReverify(runDir, []reverifyRecord{reverifyRecordFor(t, cs, base, []string{"file.txt"})}); err != nil {
		t.Fatal(err)
	}
	if _, stderr, code := e.run("land", "reverify-direct-recheck", "--commit"); code != 0 {
		t.Fatalf("auto land exit %d, want the direct recheck-phase packet to auto-land\n%s", code, stderr)
	}
	if data, _ := os.ReadFile(filepath.Join(e.repo, "file.txt")); string(data) != "p1\n" {
		t.Errorf("file.txt = %q after land", data)
	}
}

// TestLandShipGateReadyAutoLands: the same reverified ship packet auto-lands
// once ship's own result.json records status "ready" for its exact receipt,
// so the gate permits the verdict it trusts and refuses only the ones it does
// not.
func TestLandShipGateReadyAutoLands(t *testing.T) {
	t.Parallel()

	e := newCLIEnv(t, herdertest.Scenario{})
	packets := []fakePacket{{id: "p1", phase: "implement", status: "verify_failed", checks: []string{"true"},
		setup: func(t *testing.T, wt string) {
			writeFile(t, filepath.Join(wt, "file.txt"), "p1\n")
		}}}
	runDir, base, _ := fabricateRun(t, e, "reverify-ship-ready", packets,
		[]fakeAgentCall{{label: "review-p1-astra", phase: "review", status: "ok"}})
	m, err := readMeta(runDir)
	if err != nil {
		t.Fatal(err)
	}
	m.Status = "ok"
	if err := writeMeta(runDir, m); err != nil {
		t.Fatal(err)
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
		"ready": []string{"p1"}, "blocked": []string{}, "overlaps": []any{},
		"packets": []map[string]any{{
			"id": "p1", "status": "ready", "fixed": false,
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
	if _, stderr, code := e.run("land", "reverify-ship-ready", "--commit"); code != 0 {
		t.Fatalf("auto land exit %d, want the ready packet to auto-land\n%s", code, stderr)
	}
	if data, _ := os.ReadFile(filepath.Join(e.repo, "file.txt")); string(data) != "p1\n" {
		t.Errorf("file.txt = %q after land", data)
	}
}

// TestReverifyReconcilesPendingLanding: a crashed landing that already
// published its planned commit must be reconciled before target selection, so
// reverify refuses the already-landed packet instead of minting a fresh
// receipt for it. A pending record that never published is dropped and the
// packet stays reverifiable, so the same reverify then succeeds.
func TestReverifyReconcilesPendingLanding(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		name      string
		published bool
	}{
		{"published pending record blocks reverify", true},
		{"unpublished pending record is dropped", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			// A real run, so the packet carries a journaled Direct spec and
			// its worktree is a managed one the reverify can verify.
			e := newCLIEnv(t, herdertest.Scenario{})
			runID := reverifyScopeFailedRun(t, e)
			runDir := runDirPath(e.stateDir, runID)
			// Land the incurable packet with an explicit reverify first: that
			// is what leaves a committed landing record to simulate the crash
			// from.
			if _, stderr, code := e.run("reverify", runID, "--packet", "p1", "--add-path", "extra/"); code != 0 {
				t.Fatalf("setup reverify exit %d\n%s", code, stderr)
			}
			if _, stderr, code := e.run("land", runID, "--packet", "p1", "--commit"); code != 0 {
				t.Fatalf("setup land exit %d\n%s", code, stderr)
			}
			recs := readLandedFile(t, e, runID)
			if len(recs) != 1 || recs[0].Commit == "" {
				t.Fatalf("setup landed.json = %+v, want one committed packet", recs)
			}
			// The sidecar must be gone: reverify below is the operation under
			// test, not a replayed receipt from the setup landing.
			if err := os.Remove(reverifyPath(runDir)); err != nil {
				t.Fatal(err)
			}
			pending := landedRecord{Status: "pending", TargetRef: recs[0].TargetRef, PlannedCommit: recs[0].Commit,
				PendingPackets: []pendingPacket{{PacketID: "p1", CallPath: recs[0].CallPath, HerderRunID: recs[0].HerderRunID}},
				CommitMode:     true, TreeOID: recs[0].TreeOID, LandedAt: recs[0].LandedAt}
			if !tc.published {
				// Never published: a real commit object unrelated to the
				// target ref's history, so neither the ref comparison nor the
				// ancestry check can resolve the pending landing.
				pending.PlannedCommit = strings.TrimSpace(git(t, e.repo, "-c", "user.email=t@example.com", "-c", "user.name=t", "commit-tree", "HEAD^{tree}", "-m", "never published"))
			}
			if err := writeLanded(runDir, []landedRecord{pending}); err != nil {
				t.Fatal(err)
			}
			_, stderr, code := e.run("reverify", runID, "--packet", "p1", "--add-path", "extra/")
			if tc.published {
				if code != 1 || !strings.Contains(stderr, "already landed") {
					t.Fatalf("reverify exit %d stderr %q, want exit 1 refusing the already-landed packet", code, stderr)
				}
				// The reconciled record must be persisted immediately, not left
				// pending for the next land.
				if recs := readLandedFile(t, e, runID); len(recs) != 1 || recs[0].Status != "landed" {
					t.Errorf("landed.json after reconcile = %+v, want one landed record", recs)
				}
				return
			}
			// The unpublished pending record is resolved and dropped before
			// target selection, so the stale intent is persisted away, the
			// packet is no longer treated as landed, and the reverify itself
			// goes on to succeed.
			if !strings.Contains(stderr, "dropping stale pending landing") {
				t.Errorf("reverify stderr %q, want the stale pending landing dropped", stderr)
			}
			if strings.Contains(stderr, "already landed") {
				t.Errorf("reverify stderr %q, want the unpublished pending record not to read as landed", stderr)
			}
			if code != 0 {
				t.Fatalf("reverify exit %d after dropping the stale pending landing, want 0\n%s", code, stderr)
			}
			if recs := readLandedFile(t, e, runID); len(recs) != 0 {
				t.Errorf("landed.json after reconcile = %+v, want the stale pending record dropped", recs)
			}
		})
	}
}

// TestReverifyAmbiguousPacketRefused: a --packet selector matching one call's
// label and another call's path is an ambiguity, not a preference. Neither is
// re-verified, and the error names both candidate paths.
func TestReverifyAmbiguousPacketRefused(t *testing.T) {
	t.Parallel()

	e := newCLIEnv(t, herdertest.Scenario{})
	// Call p1's label is its own path "main/implement-p2", which is also p2's
	// path: one selector, two distinct direct calls.
	packets := []fakePacket{
		{id: "p1", status: "verify_failed", checks: []string{"true"}, setup: func(t *testing.T, wt string) {
			writeFile(t, filepath.Join(wt, "a.txt"), "A\n")
		}},
		{id: "p2", status: "verify_failed", checks: []string{"true"}, setup: func(t *testing.T, wt string) {
			writeFile(t, filepath.Join(wt, "b.txt"), "B\n")
		}},
	}
	runID := "reverify-ambiguous"
	fabricateLandRun(t, e, runID, packets)
	// Rewrite the journal's first dispatch label to the second call's path.
	journalPath := filepath.Join(runDirPath(e.stateDir, runID), "journal.jsonl")
	data, err := os.ReadFile(journalPath)
	if err != nil {
		t.Fatal(err)
	}
	patched := strings.Replace(string(data), `"label":"p1"`, `"label":"main/implement-p2"`, 1)
	if patched == string(data) {
		t.Fatalf("journal patch changed nothing:\n%s", data)
	}
	if err := os.WriteFile(journalPath, []byte(patched), 0o644); err != nil {
		t.Fatal(err)
	}
	_, stderr, code := e.run("reverify", runID, "--packet", "main/implement-p2")
	if code != 1 || !strings.Contains(stderr, "ambiguous: matches 2 direct calls") ||
		!strings.Contains(stderr, "main/implement-p2") {
		t.Fatalf("reverify exit %d stderr %q, want the ambiguity refusal naming both candidates", code, stderr)
	}
	if n := e.logCount("verify"); n != 0 {
		t.Errorf("herder verify ran %d time(s) for an ambiguous selector, want 0", n)
	}
}

// TestReverifyFailureClearsStaleReceipt: a passing receipt for one call must
// not survive a later failing reverify of that same call, or drover land could
// still act on the receipt the operator just superseded. The sidecar loses
// exactly that 4-tuple entry and keeps every other call's record.
func TestReverifyFailureClearsStaleReceipt(t *testing.T) {
	t.Parallel()

	e := newCLIEnv(t, herdertest.Scenario{})
	runID := reverifyScopeFailedRun(t, e)
	runDir := runDirPath(e.stateDir, runID)
	// A first reverify that passes by allowing the out-of-scope prefix.
	if _, stderr, code := e.run("reverify", runID, "--packet", "p1", "--add-path", "extra/"); code != 0 {
		t.Fatalf("passing reverify exit %d\n%s", code, stderr)
	}
	recs, err := readReverify(runDir)
	if err != nil || len(recs) != 1 {
		t.Fatalf("reverify.json = %v (err %v), want the one passing record", recs, err)
	}
	// An unrelated call's record must survive the cleanup untouched.
	other := reverifyRecord{CallPath: "main/implement-other", CallKey: "k-other", Attempt: 1, HerderRunID: "herder-other",
		BaseSHA: strings.Repeat("b", 40), Worktree: "/wt/other", VerifiedAt: "2026-01-01T00:00:00Z"}
	if err := writeReverify(runDir, append(recs, other)); err != nil {
		t.Fatal(err)
	}
	// A second reverify without the added path fails: the stale passing
	// receipt for this exact 4-tuple must be dropped.
	_, stderr, code := e.run("reverify", runID, "--packet", "p1")
	if code != 1 || !strings.Contains(stderr, "out of scope: extra/x.txt") {
		t.Fatalf("failing reverify exit %d stderr %q, want exit 1 naming the out-of-scope file", code, stderr)
	}
	recs, err = readReverify(runDir)
	if err != nil {
		t.Fatal(err)
	}
	if len(recs) != 1 || recs[0].CallPath != other.CallPath {
		t.Fatalf("reverify.json after the failing reverify = %+v, want only the unrelated call's record", recs)
	}
}

// TestReverifyInFlightClearsStaleReceipt: the stale passing receipt for the
// exact 4-tuple is dropped BEFORE herder verify is invoked, under the run lock
// reverify already holds, so a verify still blocked in flight — and therefore
// also one killed mid-flight by SIGKILL, where no post-verify cleanup can run
// at all — has already made the superseded receipt ineligible for drover land.
func TestReverifyInFlightClearsStaleReceipt(t *testing.T) {
	t.Parallel()

	e := newCLIEnv(t, herdertest.Scenario{})
	runID := reverifyScopeFailedRun(t, e)
	runDir := runDirPath(e.stateDir, runID)
	if _, stderr, code := e.run("reverify", runID, "--packet", "p1", "--add-path", "extra/"); code != 0 {
		t.Fatalf("passing reverify exit %d\n%s", code, stderr)
	}
	if recs, err := readReverify(runDir); err != nil || len(recs) != 1 {
		t.Fatalf("reverify.json = %v (err %v), want the one passing record", recs, err)
	}
	// The next verify blocks on a FIFO nobody releases, so the drover child is
	// alive and its verify is in flight while the receipt is inspected.
	fifo := herdertest.Mkfifo(t, t.TempDir(), "verify-gate")
	e.scenario = herdertest.WriteScenario(t, t.TempDir(), herdertest.Scenario{
		Rules: []herdertest.Rule{{Cmd: "verify", Fifo: fifo}},
	})
	before := e.logCount("verify")
	child := e.startChild("reverify", runID, "--packet", "p1", "--add-path", "extra/", "--verify-deadline", "20s")
	// The stub logs its invocation before blocking, so a new verify log entry
	// proves the in-flight verify: the clear has already happened.
	e.waitLogAtLeast("verify", before+1)
	recs, err := readReverify(runDir)
	if err != nil {
		t.Fatal(err)
	}
	if len(recs) != 0 {
		t.Fatalf("reverify.json while the verify is still in flight = %+v, want the stale passing receipt already dropped", recs)
	}
	select {
	case <-child.done:
		t.Fatalf("reverify exited (code %d) while the verify was still blocked on the FIFO gate", exitCodeOf(child.err))
	default:
	}
	child.kill(t)
	// The SIGKILLed drover left its verify process group recorded under the
	// run directory; reap it now so the detached stub does not linger on the
	// unreleased FIFO until its own self-timeout.
	if err := reapOrphanVerifies(runDir, io.Discard); err != nil {
		t.Fatalf("reapOrphanVerifies: %v", err)
	}
}

// TestReverifyTimeoutClearsStaleReceipt: a reverify killed at its verify
// deadline never produced a fresh verdict, so the earlier passing receipt for
// that exact 4-tuple must be dropped instead of surviving a verify that
// certified nothing.
func TestReverifyTimeoutClearsStaleReceipt(t *testing.T) {
	t.Parallel()

	e := newCLIEnv(t, herdertest.Scenario{})
	runID := reverifyScopeFailedRun(t, e)
	runDir := runDirPath(e.stateDir, runID)
	if _, stderr, code := e.run("reverify", runID, "--packet", "p1", "--add-path", "extra/"); code != 0 {
		t.Fatalf("passing reverify exit %d\n%s", code, stderr)
	}
	if recs, err := readReverify(runDir); err != nil || len(recs) != 1 {
		t.Fatalf("reverify.json = %v (err %v), want the one passing record", recs, err)
	}
	// The next verify blocks on a FIFO no one releases, so drover's own
	// verify deadline is what ends it.
	fifo := herdertest.Mkfifo(t, t.TempDir(), "verify-gate")
	e.scenario = herdertest.WriteScenario(t, t.TempDir(), herdertest.Scenario{
		Rules: []herdertest.Rule{{Cmd: "verify", Fifo: fifo}},
	})
	_, stderr, code := e.run("reverify", runID, "--packet", "p1", "--add-path", "extra/", "--verify-deadline", "200ms")
	if code != 1 || !strings.Contains(stderr, "exceeded the 200ms verify deadline") {
		t.Fatalf("timed-out reverify exit %d stderr %q, want exit 1 naming the verify deadline", code, stderr)
	}
	if recs, err := readReverify(runDir); err != nil || len(recs) != 0 {
		t.Fatalf("reverify.json after the timed-out reverify = %+v (err %v), want the stale passing receipt dropped", recs, err)
	}
}

// TestLandRejectsEmptyChecksReceipt: a reverify receipt whose Checks list is
// empty records no check at all, which certifies nothing — drover land must
// refuse it rather than treat an empty list as a vacuous pass.
func TestLandRejectsEmptyChecksReceipt(t *testing.T) {
	t.Parallel()

	e := newCLIEnv(t, herdertest.Scenario{})
	packets := []fakePacket{{id: "p1", status: "verify_failed", checks: []string{"true"}, setup: func(t *testing.T, wt string) {
		writeFile(t, filepath.Join(wt, "a.txt"), "A\n")
	}}}
	runDir, base, _ := fabricateLandRun(t, e, "reverify-empty-checks", packets)
	states, err := engine.ReadState(runDir)
	if err != nil {
		t.Fatal(err)
	}
	rec := reverifyRecordFor(t, states[0], base, []string{"a.txt"})
	rec.Verify.Checks = nil
	if err := writeReverify(runDir, []reverifyRecord{rec}); err != nil {
		t.Fatal(err)
	}
	_, stderr, code := e.run("land", "reverify-empty-checks", "--packet", "p1")
	if code != 1 || !strings.Contains(stderr, `status "verify_failed", want ok`) {
		t.Fatalf("land exit %d stderr %q, want exit 1 ignoring the empty-checks receipt", code, stderr)
	}
}

// TestReverifyReapsStaleVerifyRecords: a killed prior reverify leaves a herder
// verify process-group record under the run directory. reverify reaps those
// records first, exactly as resume does, so a stale record from an earlier
// boot/process can neither block the reverify nor let two verifies share the
// worktree.
func TestReverifyReapsStaleVerifyRecords(t *testing.T) {
	t.Parallel()

	e := newCLIEnv(t, herdertest.Scenario{})
	runID := reverifyScopeFailedRun(t, e)
	runDir := runDirPath(e.stateDir, runID)
	dir := filepath.Join(runDir, "verify-pgids")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	// A PGID that is long gone (an impossible PID) recorded on an earlier
	// boot: the reaper drops it without signalling anything.
	stale := filepath.Join(dir, "stale-1-t1.json")
	record := `{"pgid":999999,"boot_id":"another-boot","started":"2026-01-01T00:00:00Z","run_id":"x","herder_run_id":"stub-0001"}`
	if err := os.WriteFile(stale, []byte(record), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, stderr, code := e.run("reverify", runID, "--packet", "p1", "--add-path", "extra/"); code != 0 {
		t.Fatalf("reverify exit %d\n%s", code, stderr)
	}
	if _, err := os.Stat(stale); !os.IsNotExist(err) {
		t.Errorf("stale verify PGID record survived reverify: %v", err)
	}
}

// TestReverifyRefusesUnreapableVerifyRecords: a reaper error refuses the
// reverify before any herder invocation, exactly as resume refuses to start
// over a verify state it cannot prove is dead — never a silent skip.
func TestReverifyRefusesUnreapableVerifyRecords(t *testing.T) {
	t.Parallel()

	e := newCLIEnv(t, herdertest.Scenario{})
	runID := reverifyScopeFailedRun(t, e)
	runDir := runDirPath(e.stateDir, runID)
	// A regular file where the record directory belongs makes the reaper's
	// ReadDir fail with something other than IsNotExist: it cannot list the
	// records, so it cannot prove no verify survived.
	blocker := filepath.Join(runDir, "verify-pgids")
	if err := os.RemoveAll(blocker); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(blocker, []byte("not a directory\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	before := e.logCount("verify")
	_, stderr, code := e.run("reverify", runID, "--packet", "p1", "--add-path", "extra/")
	if code != 1 || !strings.Contains(stderr, "reverify refused") {
		t.Fatalf("reverify exit %d stderr %q, want exit 1 refusing over unreapable verify records", code, stderr)
	}
	if n := e.logCount("verify") - before; n != 0 {
		t.Errorf("herder verify ran %d time(s) past a reap refusal, want 0", n)
	}
}
