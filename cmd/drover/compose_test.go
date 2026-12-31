package main

import (
	"encoding/json"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Shaance/drover/internal/engine"
	"github.com/Shaance/drover/internal/herdertest"
)

// composeWorkflow is the PR D2b-1 end-to-end script: two disjoint implement()
// packets, one compose_tree() over them, one integrated review pinned to the
// composed commit and one downstream implement() cut from it.
const composeWorkflow = `def main():
    a = implement("add a", model="m1", paths=["a"], checks=["test -f a/one.txt"], label="p1")
    b = implement("add b", model="m2", paths=["b"], checks=["test -f b/two.txt"], label="p2")
    c = compose_tree([a, b])
    r = agent("review the composed tree", model="m3", label="rv", base=c["commit"])
    d = implement("add c", model="m1", paths=["c"], checks=["test -f c/three.txt"], label="p3", base=c["commit"])
    return {"compose": c, "review": r, "down": d}
`

// TestComposeTreeEndToEnd drives the whole composition surface through the
// real CLI and stub herder: two verified packets compose into one commit, an
// integrated review pins its base to that commit (with --worktree and a
// post-settle herder clean), a downstream implement() is cut from it, the
// run records v8 with no refs created, and after the packet worktrees are
// gone and `git gc --prune=now` takes the unreferenced composed commit, a
// resume replays everything with zero re-dispatches and restores the commit
// from the run's own pack.
func TestComposeTreeEndToEnd(t *testing.T) {
	t.Parallel()

	changedA := []string{"a/one.txt"}
	changedB := []string{"b/two.txt"}
	changedC := []string{"c/three.txt"}
	// Two disjoint packets, an integrated review, and one downstream packet
	// cut from the composed commit; each verify carries the authoritative
	// changed_files its receipt needs to mint a TreeOID.
	e := newCLIEnv(t, herdertest.Scenario{Rules: []herdertest.Rule{
		{Cmd: "dispatch", Match: map[string]string{"executor": "vibe"}, Limit: 1,
			CreateRun: true, SetState: "finished",
			WorktreeEdits: []herdertest.FileEdit{{Path: "a/one.txt", Content: "a\n"}}},
		{Cmd: "dispatch", Match: map[string]string{"executor": "codex"},
			CreateRun: true, SetState: "finished",
			WorktreeEdits: []herdertest.FileEdit{{Path: "b/two.txt", Content: "b\n"}}},
		{Cmd: "dispatch", Match: map[string]string{"executor": "claude"},
			CreateRun: true, SetState: "finished"},
		{Cmd: "dispatch", CreateRun: true, SetState: "finished",
			WorktreeEdits: []herdertest.FileEdit{{Path: "c/three.txt", Content: "c\n"}}},
		{Cmd: "wait", SetState: "finished", SetReport: stubReport},
		{Cmd: "verify", Limit: 1, ChangedFiles: &changedA},
		{Cmd: "verify", Limit: 1, ChangedFiles: &changedB},
		{Cmd: "verify", ChangedFiles: &changedC},
	}})
	script := e.writeScript("compose.star", composeWorkflow)
	head := strings.TrimSpace(git(t, e.repo, "rev-parse", "HEAD"))
	_, stderr, code := e.run("run", script, "--repo", e.repo,
		"--route", "m1=vibe:v1", "--route", "m2=codex:c1", "--route", "m3=claude:c3")
	if code != 0 {
		t.Fatalf("run exit %d\nstderr:\n%s", code, stderr)
	}
	runID := runIDFrom(t, stderr)
	runDir := e.runDir()
	if got := e.readMeta(t, runDir)["version"]; got != float64(8) {
		t.Errorf("meta.json version = %v, want 8 (composition run)", got)
	}
	if refs := git(t, e.repo, "for-each-ref", "refs/drover"); refs != "" {
		t.Errorf("composition created refs %q, want none", refs)
	}
	// The composition sidecar and its 0o600 pack are beside the run.
	recs, err := engine.ReadCompositions(runDir)
	if err != nil {
		t.Fatalf("ReadCompositions: %v", err)
	}
	if len(recs) != 1 {
		t.Fatalf("compositions.json = %+v, want one record", recs)
	}
	composed := recs[0].CommitOID
	if len(recs[0].Sources) != 2 || recs[0].BaseSHA != head {
		t.Errorf("composition record = %+v, want two sources based on %s", recs[0], head)
	}
	packPath := filepath.Join(runDir, "composed", recs[0].Key[:16]+".pack")
	fi, err := os.Stat(packPath)
	if err != nil {
		t.Fatalf("composition pack %s: %v", packPath, err)
	}
	if perm := fi.Mode().Perm(); perm != 0o600 {
		t.Errorf("pack mode = %o, want 600", perm)
	}
	// The composed commit carries both packets' files.
	for _, want := range []string{"a/one.txt", "b/two.txt"} {
		if out := git(t, e.repo, "ls-tree", "-r", "--name-only", composed); !strings.Contains(out, want) {
			t.Errorf("composed tree %s missing %s:\n%s", composed, want, out)
		}
	}
	// The downstream implement() was cut from the composed commit, and it is
	// what the journal records for the call.
	states, err := engine.ReadState(runDir)
	if err != nil {
		t.Fatalf("ReadState: %v", err)
	}
	var reviewRun, downstreamBase string
	for _, cs := range states {
		if cs.Kind == engine.CallKindDirect && cs.Label == "p3" && cs.Direct != nil {
			downstreamBase = cs.Direct.BaseSHA
		}
		if cs.Path == "main/agent0" {
			reviewRun = cs.RunRef
		}
	}
	if downstreamBase != composed {
		t.Errorf("downstream implement base_sha = %q, want the composed commit %s", downstreamBase, composed)
	}
	// The base-pinned review dispatched into a temporary worktree of the
	// composed commit while keeping the run's pinned HEAD as --expected-head,
	// and its temporary worktree was cleaned after the call settled.
	var sawReview bool
	for _, ent := range herdertest.ReadLog(t, e.herderDir) {
		if ent.Command() != "dispatch" || ent.Flag("mode") != "review" {
			continue
		}
		sawReview = true
		if got := ent.Flag("worktree"); got != composed {
			t.Errorf("review --worktree = %q, want the composed commit %s", got, composed)
		}
		if got := ent.Flag("expected-head"); got != head {
			t.Errorf("review --expected-head = %q, want %s", got, head)
		}
	}
	if !sawReview {
		t.Fatal("no review dispatch reached the stub herder")
	}
	var cleanedRun string
	for _, ent := range herdertest.ReadLog(t, e.herderDir) {
		if ent.Command() == "clean" && len(ent.Argv) > 0 {
			cleanedRun = ent.Argv[len(ent.Argv)-1]
		}
	}
	if cleanedRun != reviewRun || cleanedRun == "" {
		t.Errorf("herder clean ran for %q, want the review run %q", cleanedRun, reviewRun)
	}

	// Drop the packet worktrees, then prune the unreferenced composed commit:
	// a resume must replay the composition from the sidecar and restore the
	// commit from the run's pack, with zero new dispatches.
	dispatchesBefore := e.logCount("dispatch")
	worktreesDir := filepath.Join(e.herderDir, "worktrees")
	if err := os.RemoveAll(worktreesDir); err != nil {
		t.Fatalf("removing packet worktrees: %v", err)
	}
	gcPrunesSnapshot(t, e.repo, composed)
	if _, stderr, code := e.run("resume", runID); code != 0 {
		t.Fatalf("resume exit %d\n%s", code, stderr)
	}
	if got := e.logCount("dispatch"); got != dispatchesBefore {
		t.Errorf("resume dispatched %d times, want 0 new dispatches", got-dispatchesBefore)
	}
	if out, err := gitTry(t, e.repo, "cat-file", "-e", composed+"^{commit}"); err != nil {
		t.Errorf("resume did not restore the composed commit from its pack: %v\n%s", err, out)
	}
	// The replayed composition returns the exact same commit.
	result, err := os.ReadFile(filepath.Join(runDir, "result.json"))
	if err != nil {
		t.Fatalf("result.json: %v", err)
	}
	var out struct {
		Compose struct {
			Commit  string   `json:"commit"`
			Tree    string   `json:"tree"`
			Base    string   `json:"base"`
			Sources []string `json:"sources"`
		} `json:"compose"`
	}
	if err := json.Unmarshal(result, &out); err != nil {
		t.Fatalf("result.json parse: %v\n%s", err, result)
	}
	if out.Compose.Commit != composed || out.Compose.Tree != recs[0].TreeOID || len(out.Compose.Sources) != 2 {
		t.Errorf("result composition = %+v, want the persisted commit %s", out.Compose, composed)
	}
}

// composedBaseRun drives the CLI into a packet cut from the composed commit
// whose verification failed on scope, so `drover reverify` and the read-only
// diff views have a composed base to restore. Two disjoint implement()
// packets compose; a downstream implement(..., base=C) edits a tracked file
// outside its declared paths, so its receipt is a scope failure with a
// non-empty tracked diff against C.
func composedBaseRun(t *testing.T, e *cliEnv) (runID, runDir, composed string, down engine.CallState) {
	t.Helper()
	script := e.writeScript("composedbase.star", `def main():
    a = implement("add a", model="m1", paths=["a"], checks=["test -f a/one.txt"], label="p1")
    b = implement("add b", model="m2", paths=["b"], checks=["test -f b/two.txt"], label="p2")
    c = compose_tree([a, b])
    d = implement("edit the root file", model="m1", paths=["a"], checks=["test -f file.txt"], label="p3", base=c["commit"])
    return {"compose": c, "down": d}
`)
	changedA := []string{"a/one.txt"}
	changedB := []string{"b/two.txt"}
	changedC := []string{"file.txt"}
	e.scenario = herdertest.WriteScenario(t, t.TempDir(), herdertest.Scenario{Rules: []herdertest.Rule{
		{Cmd: "dispatch", Match: map[string]string{"executor": "vibe"}, Limit: 1,
			CreateRun: true, SetState: "finished",
			WorktreeEdits: []herdertest.FileEdit{{Path: "a/one.txt", Content: "a\n"}}},
		{Cmd: "dispatch", Match: map[string]string{"executor": "codex"},
			CreateRun: true, SetState: "finished",
			WorktreeEdits: []herdertest.FileEdit{{Path: "b/two.txt", Content: "b\n"}}},
		{Cmd: "dispatch", CreateRun: true, SetState: "finished",
			WorktreeEdits: []herdertest.FileEdit{{Path: "file.txt", Content: "reworked\n"}}},
		{Cmd: "wait", SetState: "finished", SetReport: stubReport},
		{Cmd: "verify", Limit: 1, ChangedFiles: &changedA},
		{Cmd: "verify", Limit: 1, ChangedFiles: &changedB},
		{Cmd: "verify", ChangedFiles: &changedC},
	}})
	_, stderr, code := e.run("run", script, "--repo", e.repo,
		"--route", "m1=vibe:v1", "--route", "m2=codex:c1")
	if code != 3 || !strings.Contains(stderr, "verify_failed") {
		t.Fatalf("run exit %d stderr %q, want 3 with the scope-failed downstream packet", code, stderr)
	}
	runID = runIDFrom(t, stderr)
	runDir = runDirPath(e.stateDir, runID)
	recs, err := engine.ReadCompositions(runDir)
	if err != nil || len(recs) != 1 {
		t.Fatalf("ReadCompositions = %v (err %v), want one record", recs, err)
	}
	if head := strings.TrimSpace(git(t, e.repo, "rev-parse", "HEAD")); recs[0].BaseSHA != head {
		t.Fatalf("composition base = %s, want the run's pinned HEAD %s", recs[0].BaseSHA, head)
	}
	states, err := engine.ReadState(runDir)
	if err != nil {
		t.Fatalf("ReadState: %v", err)
	}
	for _, cs := range states {
		if cs.Kind == engine.CallKindDirect && cs.Label == "p3" {
			down = cs
		}
	}
	if down.Direct == nil || down.Direct.BaseSHA != recs[0].CommitOID {
		t.Fatalf("downstream packet base_sha = %+v, want the composed commit %s", down.Direct, recs[0].CommitOID)
	}
	if down.Worktree == "" || down.Status != engine.StatusVerifyFailed {
		t.Fatalf("downstream packet = %+v, want a verify_failed packet with a worktree", down)
	}
	return runID, runDir, recs[0].CommitOID, down
}

// TestComposedBaseAfterGCReadOnly (C5/C2): after the composed base a
// base-pinned packet was cut from is gone from the object database
// (`git gc --prune=now`), `drover logs --diff` and the web diff view still
// read the packet's tracked diff against it — unpacking the run's own pack
// into a scratch object directory, so the repository's object database gains
// nothing — and `drover reverify` restores the composed base cleanly.
func TestComposedBaseAfterGCReadOnly(t *testing.T) {
	t.Parallel()

	e := newCLIEnv(t, herdertest.Scenario{})
	runID, _, composed, down := composedBaseRun(t, e)
	gcPrunesSnapshot(t, e.repo, composed)
	objectsBefore := countObjects(t, e.repo)

	stdout, stderr, code := e.run("logs", runID, "--call", "p3", "--diff")
	if code != 0 {
		t.Fatalf("logs --diff exit %d\n%s", code, stderr)
	}
	if !strings.Contains(stdout, "tracked diff vs "+composed) {
		t.Errorf("logs --diff stdout missing the composed base header\n%s", stdout)
	}
	if !strings.Contains(stdout, "+reworked") {
		t.Errorf("logs --diff stdout missing the packet delta:\n%s", stdout)
	}
	srv := webTestServer(t, e)
	if code, _, body := webGet(t, srv, "/api/runs/"+runID+"/calls/"+url.PathEscape(down.Path)+"/diff"); code != 200 {
		t.Fatalf("web diff: status %d\n%s", code, body)
	} else {
		var d diffResponse
		if err := json.Unmarshal(body, &d); err != nil {
			t.Fatalf("decode: %v\n%s", err, body)
		}
		if d.BaseHead != composed {
			t.Errorf("base_head = %q, want the composed commit %s", d.BaseHead, composed)
		}
		if !strings.Contains(d.TrackedDiff, "+reworked") {
			t.Errorf("tracked_diff missing the packet delta:\n%s", d.TrackedDiff)
		}
	}
	if after := countObjects(t, e.repo); after != objectsBefore {
		t.Errorf("read-only diff views wrote %d object(s) into .git/objects", after-objectsBefore)
	}
	if _, err := gitTry(t, e.repo, "cat-file", "-e", composed+"^{commit}"); err == nil {
		t.Error("a read-only diff view restored the composed commit into .git/objects")
	}
	// reverify restores the composed base from the run's pack and verifies the
	// packet against it.
	if _, stderr, code := e.run("reverify", runID, "--packet", "p3", "--add-path", "file.txt", "--json"); code != 0 {
		t.Fatalf("reverify exit %d\n%s", code, stderr)
	}
	if _, err := gitTry(t, e.repo, "cat-file", "-e", composed+"^{commit}"); err != nil {
		t.Errorf("reverify did not restore the composed base %s: %v", composed, err)
	}
}

// TestLandRefusesComposedBasePacket (C4): `drover land` fails closed on a
// packet built on a composed commit, naming the packet and the composed commit
// and leaving the repository untouched — whole-tree composed landing is PR
// D2b-2's job, and landing such a packet today would report false drift, seed
// a --create-branch landing at a synthetic composed commit, and silently omit
// the source packets' changes.
func TestLandRefusesComposedBasePacket(t *testing.T) {
	t.Parallel()

	e := newCLIEnv(t, herdertest.Scenario{})
	runID, _, composed, _ := composedBaseRun(t, e)
	// reverify certifies the scope-failed downstream packet so land considers
	// it, which is the path the guard has to intercept.
	if _, stderr, code := e.run("reverify", runID, "--packet", "p3", "--add-path", "file.txt"); code != 0 {
		t.Fatalf("reverify exit %d\n%s", code, stderr)
	}
	head := strings.TrimSpace(git(t, e.repo, "rev-parse", "HEAD"))
	refsBefore := git(t, e.repo, "for-each-ref")

	_, stderr, code := e.run("land", runID)
	if code != 1 {
		t.Fatalf("land exit %d, want 1\n%s", code, stderr)
	}
	if !strings.Contains(stderr, "was built on composed commit "+shortSHA(composed)) ||
		!strings.Contains(stderr, "whole-tree composed landing is not yet supported") {
		t.Fatalf("land stderr = %q, want the composed-base refusal naming %s", stderr, shortSHA(composed))
	}
	if got := strings.TrimSpace(git(t, e.repo, "rev-parse", "HEAD")); got != head {
		t.Errorf("refused land moved HEAD from %s to %s", head, got)
	}
	if after := git(t, e.repo, "for-each-ref"); after != refsBefore {
		t.Errorf("refused land changed refs:\nbefore: %s\nafter:  %s", refsBefore, after)
	}
	if data, err := os.ReadFile(filepath.Join(e.repo, "file.txt")); err == nil && strings.Contains(string(data), "reworked") {
		t.Errorf("refused land wrote the packet content into the checkout: %q", data)
	}
	if recs := readLandedFile(t, e, runID); len(recs) != 0 {
		t.Errorf("refused land recorded %d landed packet(s), want none", len(recs))
	}
}
