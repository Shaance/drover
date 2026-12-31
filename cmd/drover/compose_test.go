package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Shaance/drover/internal/checkout"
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

// TestLandComposedBaseWholeTree (PR D2b-2): a packet built on a composed
// commit lands WHOLE — the composition's source packets' changes come with it,
// not silently omitted — through a 3-way merge whose merge base is the real
// repository commit at the bottom of the composition's chain, and marks every
// source packet landed alongside the packet itself.
func TestLandComposedBaseWholeTree(t *testing.T) {
	t.Parallel()

	e := newCLIEnv(t, herdertest.Scenario{})
	runID, runDir, composed, down := composedBaseRun(t, e)
	// reverify certifies the scope-failed downstream packet so land considers it.
	if _, stderr, code := e.run("reverify", runID, "--packet", "p3", "--add-path", "file.txt"); code != 0 {
		t.Fatalf("reverify exit %d\n%s", code, stderr)
	}
	base := strings.TrimSpace(git(t, e.repo, "rev-parse", "HEAD"))

	if _, stderr, code := e.run("land", runID, "--commit"); code != 0 {
		t.Fatalf("land --commit exit %d\n%s", code, stderr)
	}
	// The landed tree carries the composed base's sources AND the downstream
	// packet's change: the composition is landed whole.
	tree := git(t, e.repo, "ls-tree", "-r", "--name-only", "HEAD")
	for _, want := range []string{"a/one.txt", "b/two.txt", "file.txt"} {
		if !strings.Contains(tree, want) {
			t.Errorf("landed tree missing %s:\n%s", want, tree)
		}
	}
	if data, _ := os.ReadFile(filepath.Join(e.repo, "file.txt")); string(data) != "reworked\n" {
		t.Errorf("file.txt = %q, want the downstream packet's content", data)
	}
	if anc, err := checkout.IsAncestor(context.Background(), e.repo, base, "refs/heads/master"); err != nil || !anc {
		t.Errorf("landed commit is not on top of the run base %s (ancestor %v, err %v)", base, anc, err)
	}
	// Every packet the composed tree carried is recorded landed, so a second
	// land reports nothing unlanded instead of re-landing the sources.
	recs := readLandedFile(t, e, runID)
	landed := map[string]bool{}
	for _, r := range recs {
		if r.Status != "landed" {
			t.Errorf("landed.json row %+v, want status landed", r)
		}
		landed[r.PacketID] = true
	}
	for _, want := range []string{"p1", "p2", "p3"} {
		if !landed[want] {
			t.Errorf("landed.json %+v missing %s", recs, want)
		}
	}
	if _, stderr, code := e.run("land", runID); code != 1 || !strings.Contains(stderr, "no unlanded passing") {
		t.Fatalf("second land exit %d stderr %q, want the nothing-unlanded refusal", code, stderr)
	}
	if down.Path == "" || runDir == "" || composed == "" {
		t.Fatalf("composedBaseRun returned an unusable fixture")
	}
}

// TestLandRefusesComposedBaseWithoutSidecar (C5): the composition sidecar is
// a file the operator or a crash can delete, and a composed commit is
// indistinguishable from an ordinary one once the record naming it is gone — so
// the guard must not depend on it. With compositions.json removed, a v8 run's
// packet whose base differs from the run's own base is still refused, before
// anything creates the branch a --create-branch landing would seed.
func TestLandRefusesComposedBaseWithoutSidecar(t *testing.T) {
	t.Parallel()

	e := newCLIEnv(t, herdertest.Scenario{})
	runID, runDir, composed, _ := composedBaseRun(t, e)
	if _, stderr, code := e.run("reverify", runID, "--packet", "p3", "--add-path", "file.txt"); code != 0 {
		t.Fatalf("reverify exit %d\n%s", code, stderr)
	}
	if err := os.Remove(filepath.Join(runDir, "compositions.json")); err != nil {
		t.Fatalf("removing the sidecar: %v", err)
	}
	head := strings.TrimSpace(git(t, e.repo, "rev-parse", "HEAD"))
	refsBefore := git(t, e.repo, "for-each-ref")

	_, stderr, code := e.run("land", runID, "--into", "new-branch", "--create-branch")
	if code != 1 {
		t.Fatalf("land exit %d, want 1\n%s", code, stderr)
	}
	if !strings.Contains(stderr, "references composed commit "+shortSHA(composed)) ||
		!strings.Contains(stderr, "missing from compositions.json") {
		t.Fatalf("land stderr = %q, want the unrecorded-base refusal naming %s", stderr, shortSHA(composed))
	}
	if out, err := gitTry(t, e.repo, "rev-parse", "--verify", "new-branch"); err == nil {
		t.Errorf("refused land created branch new-branch at %s", strings.TrimSpace(out))
	}
	if got := strings.TrimSpace(git(t, e.repo, "rev-parse", "HEAD")); got != head {
		t.Errorf("refused land moved HEAD from %s to %s", head, got)
	}
	if after := git(t, e.repo, "for-each-ref"); after != refsBefore {
		t.Errorf("refused land changed refs:\nbefore: %s\nafter:  %s", refsBefore, after)
	}
	if recs := readLandedFile(t, e, runID); len(recs) != 0 {
		t.Errorf("refused land recorded %d landed packet(s), want none", len(recs))
	}
}

// substituteComposedRecord rewrites the run's compositions.json so every
// record names the repository's pinned HEAD and HEAD's tree — a commit and
// tree that ALREADY resolve in the object database — while keeping each
// record's key, path, base and sources, so a replay still finds the record.
// When rebase is true the packet's journaled direct base is pointed at that
// commit too, which is the shape `drover reverify` resolves the record
// through.
func substituteComposedRecord(t *testing.T, repo, runDir string, rebase bool) {
	t.Helper()
	head := strings.TrimSpace(git(t, repo, "rev-parse", "HEAD"))
	headTree := strings.TrimSpace(git(t, repo, "rev-parse", "HEAD^{tree}"))
	recs, err := engine.ReadCompositions(runDir)
	if err != nil || len(recs) == 0 {
		t.Fatalf("ReadCompositions = %v (err %v), want records", recs, err)
	}
	old := recs[0].CommitOID
	for i := range recs {
		recs[i].CommitOID, recs[i].TreeOID = head, headTree
	}
	data, err := json.MarshalIndent(recs, "", "  ")
	if err != nil {
		t.Fatal(err)
	}
	mustWrite(t, filepath.Join(runDir, "compositions.json"), append(data, '\n'))
	if !rebase {
		return
	}
	journal := filepath.Join(runDir, "journal.jsonl")
	mustWrite(t, journal, bytes.ReplaceAll(mustRead(t, journal), []byte(old), []byte(head)))
}

// TestSubstitutedComposedCommitFailsClosed (C4): a hand-edited
// compositions.json naming an existing repository commit and that commit's own
// tree must fail closed on resume and reverify. The named commit ALREADY
// resolves in .git/objects, so a restore that only asks "does this commit
// exist" would authorize it as a base and verify a packet against a tree the
// run never composed.
func TestSubstitutedComposedCommitFailsClosed(t *testing.T) {
	t.Parallel()

	t.Run("resume", func(t *testing.T) {
		t.Parallel()

		e := newCLIEnv(t, herdertest.Scenario{})
		runID, runDir, composed, _ := composedBaseRun(t, e)
		gcPrunesSnapshot(t, e.repo, composed)
		substituteComposedRecord(t, e.repo, runDir, false)

		_, stderr, code := e.run("resume", runID)
		if code == 0 {
			t.Fatalf("resume accepted a substituted composed commit (exit 0)\n%s", stderr)
		}
		if !strings.Contains(stderr, "composition pack") && !strings.Contains(stderr, "composed commit") {
			t.Errorf("resume stderr = %q, want a composition-pack refusal", stderr)
		}
	})

	t.Run("reverify substituted commit", func(t *testing.T) {
		t.Parallel()

		e := newCLIEnv(t, herdertest.Scenario{})
		runID, runDir, composed, _ := composedBaseRun(t, e)
		gcPrunesSnapshot(t, e.repo, composed)
		substituteComposedRecord(t, e.repo, runDir, true)

		_, stderr, code := e.run("reverify", runID, "--packet", "p3", "--add-path", "file.txt")
		if code == 0 {
			t.Fatalf("reverify accepted a substituted composed commit (exit 0)\n%s", stderr)
		}
		if !strings.Contains(stderr, "composed commit") && !strings.Contains(stderr, "composition pack") {
			t.Errorf("reverify stderr = %q, want a composed-commit refusal", stderr)
		}
		if _, err := gitTry(t, e.repo, "cat-file", "-e", composed+"^{commit}"); err == nil {
			t.Error("reverify restored a composed commit the sidecar no longer names")
		}
	})

	// With the sidecar deleted, a composed-base packet is unverifiable at all:
	// the run is v8 and its base differs from the run's own base, which only a
	// composed commit can, so reverify fails closed instead of verifying the
	// packet against a commit nothing records (C8).
	t.Run("reverify without sidecar", func(t *testing.T) {
		t.Parallel()

		e := newCLIEnv(t, herdertest.Scenario{})
		runID, runDir, composed, _ := composedBaseRun(t, e)
		if err := os.Remove(filepath.Join(runDir, "compositions.json")); err != nil {
			t.Fatalf("removing the sidecar: %v", err)
		}
		gcPrunesSnapshot(t, e.repo, composed)
		_, stderr, code := e.run("reverify", runID, "--packet", "p3", "--add-path", "file.txt")
		if code == 0 {
			t.Fatalf("reverify accepted a composed-base packet with no sidecar (exit 0)\n%s", stderr)
		}
		if !strings.Contains(stderr, "is not recorded in compositions.json") {
			t.Errorf("reverify stderr = %q, want the unrecorded-base refusal", stderr)
		}
		if _, err := gitTry(t, e.repo, "cat-file", "-e", composed+"^{commit}"); err == nil {
			t.Error("reverify restored the composed commit with no sidecar naming it")
		}
	})

	// The right commit with a substituted tree, still in the object database
	// (no gc): the deterministic-identity check hashes the expected commit
	// payload rather than trusting a commit that merely exists.
	t.Run("reverify substituted tree", func(t *testing.T) {
		t.Parallel()

		e := newCLIEnv(t, herdertest.Scenario{})
		runID, runDir, composed, _ := composedBaseRun(t, e)
		recs, err := engine.ReadCompositions(runDir)
		if err != nil || len(recs) != 1 {
			t.Fatalf("ReadCompositions = %v (err %v), want one record", recs, err)
		}
		recs[0].TreeOID = strings.TrimSpace(git(t, e.repo, "rev-parse", "HEAD^{tree}"))
		data, err := json.MarshalIndent(recs, "", "  ")
		if err != nil {
			t.Fatal(err)
		}
		mustWrite(t, filepath.Join(runDir, "compositions.json"), append(data, '\n'))

		_, stderr, code := e.run("reverify", runID, "--packet", "p3", "--add-path", "file.txt")
		if code == 0 {
			t.Fatalf("reverify accepted a composed commit with a substituted tree (exit 0)\n%s", stderr)
		}
		if !strings.Contains(stderr, "deterministic composed commit") {
			t.Errorf("reverify stderr = %q, want the deterministic-identity refusal", stderr)
		}
		if out, err := gitTry(t, e.repo, "cat-file", "-e", composed+"^{commit}"); err != nil {
			t.Errorf("reverify did not restore the composed commit from its pack: %v %s", err, out)
		}
	})
}

// TestSwappedCompositionFailsClosed (C6): the composed commit message binds
// the composition key, so a sidecar record whose commit OID, tree OID and
// packfile were swapped for another composition's — one with the SAME call
// path and the SAME base commit, so the message without the key would
// reproduce — fails closed on resume instead of restoring and authorizing a
// commit this run never produced.
func TestSwappedCompositionFailsClosed(t *testing.T) {
	t.Parallel()

	e := newCLIEnv(t, herdertest.Scenario{})
	runID, runDir, composed, _ := composedBaseRun(t, e)
	recs, err := engine.ReadCompositions(runDir)
	if err != nil || len(recs) != 1 {
		t.Fatalf("ReadCompositions = %v (err %v), want one record", recs, err)
	}
	rec := recs[0]
	head := strings.TrimSpace(git(t, e.repo, "rev-parse", "HEAD"))
	if rec.BaseSHA != head {
		t.Fatalf("composition base = %s, want %s", rec.BaseSHA, head)
	}
	// A second composition of the same call path over the same base, with a
	// different source tree: its key (and so its composed commit) differs,
	// which is the entire reason the key has to be in the commit message.
	treeB := composedTree(t, e.repo, head, map[string]string{"b/two.txt": "b\n"})
	keyB := strings.Repeat("b", 64)
	commitB, err := checkout.CommitTreeDeterministic(context.Background(), e.repo, treeB, []string{head},
		engine.ComposedCommitMessage(rec.Path, keyB))
	if err != nil {
		t.Fatalf("CommitTreeDeterministic: %v", err)
	}
	packB, err := checkout.PackCommitRange(context.Background(), e.repo, head, commitB)
	if err != nil {
		t.Fatalf("PackCommitRange: %v", err)
	}
	// Swap the triple: B's commit and tree into A's record, B's packfile at
	// A's pack path, keeping A's key, path, base and sources so the record
	// still passes journal validation.
	packPath := filepath.Join(runDir, "composed", rec.Key[:16]+".pack")
	mustWrite(t, packPath, packB)
	rec.CommitOID, rec.TreeOID = commitB, treeB
	data, err := json.MarshalIndent([]engine.ComposedTree{rec}, "", "  ")
	if err != nil {
		t.Fatal(err)
	}
	mustWrite(t, filepath.Join(runDir, "compositions.json"), append(data, '\n'))
	gcPrunesSnapshot(t, e.repo, commitB)

	_, stderr, code := e.run("resume", runID)
	if code == 0 {
		t.Fatalf("resume accepted a swapped composition (exit 0)\n%s", stderr)
	}
	if !strings.Contains(stderr, "deterministic composed commit") {
		t.Errorf("resume stderr = %q, want the deterministic-identity refusal", stderr)
	}
	if _, err := gitTry(t, e.repo, "cat-file", "-e", commitB+"^{commit}"); err == nil {
		t.Error("resume restored the swapped composed commit into .git/objects")
	}
	// The run's own composition is untouched: its commit is still recorded in
	// the journal, and nothing above was restored under its name.
	if _, err := gitTry(t, e.repo, "cat-file", "-e", composed+"^{commit}"); err == nil {
		t.Error("resume restored the run's own composed commit from a refused record")
	}
}

// TestFromDirtyComposeTreeSurvivesGC (C1/C3/C8): a compose_tree() whose base is
// an unreferenced `--from-dirty` snapshot commit must pack its composed commit
// against the pinned repo HEAD, not against that base. `git rev-list --objects
// base..commit` would omit every object the composed commit shares with the
// base, so after `git gc --prune=now` took both the snapshot and the composed
// commit the run's own pack could not restore the composed commit: the
// read-only diff, reverify and resume would all read a half-restored tree.
func TestFromDirtyComposeTreeSurvivesGC(t *testing.T) {
	t.Parallel()

	e := newCLIEnv(t, herdertest.Scenario{})
	makeDirty(t, e)
	changedA := []string{"a/one.txt"}
	changedB := []string{"b/two.txt"}
	changedDown := []string{"file.txt"}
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
		{Cmd: "verify", ChangedFiles: &changedDown},
	}})
	script := e.writeScript("dirtycompose.star", `def main():
    a = implement("add a", model="m1", paths=["a"], checks=["test -f a/one.txt"], label="p1")
    b = implement("add b", model="m2", paths=["b"], checks=["test -f b/two.txt"], label="p2")
    c = compose_tree([a, b])
    d = implement("edit the root file", model="m1", paths=["a"], checks=["test -f file.txt"], label="p3", base=c["commit"])
    return {"compose": c, "down": d}
`)
	_, stderr, code := e.run("run", script, "--repo", e.repo,
		"--route", "m1=vibe:v1", "--route", "m2=codex:c1", "--from-dirty")
	if code != 3 || !strings.Contains(stderr, "verify_failed") {
		t.Fatalf("run exit %d stderr %q, want 3 with the scope-failed downstream packet\n%s", code, stderr, stderr)
	}
	runID := runIDFrom(t, stderr)
	runDir := runDirPath(e.stateDir, runID)
	m, err := readMeta(runDir)
	if err != nil {
		t.Fatalf("readMeta: %v", err)
	}
	if m.BaseCommit == "" || m.BaseCommit == m.Pin.Head {
		t.Fatalf("run recorded base_commit %q, want a --from-dirty snapshot distinct from the pin %s", m.BaseCommit, m.Pin.Head)
	}
	recs, err := engine.ReadCompositions(runDir)
	if err != nil || len(recs) != 1 {
		t.Fatalf("ReadCompositions = %v (err %v), want one record", recs, err)
	}
	composed := recs[0].CommitOID
	if recs[0].BaseSHA != m.BaseCommit {
		t.Fatalf("composition base = %s, want the dirty snapshot base %s", recs[0].BaseSHA, m.BaseCommit)
	}

	// `git gc --prune=now` takes BOTH unreferenced commits: the snapshot base
	// and the composed commit built on it.
	gcPrunesSnapshot(t, e.repo, composed)
	if _, err := gitTry(t, e.repo, "cat-file", "-e", m.BaseCommit+"^{commit}"); err == nil {
		t.Fatalf("the snapshot base %s survived gc; the test cannot prove a restore", m.BaseCommit)
	}

	// (1) `drover logs --diff` on the base-pinned packet reads the composed
	// base straight from the run's pack, writing nothing into .git/objects.
	objectsBefore := countObjects(t, e.repo)
	stdout, stderr, code := e.run("logs", runID, "--call", "p3", "--diff")
	if code != 0 {
		t.Fatalf("logs --diff exit %d\n%s", code, stderr)
	}
	if !strings.Contains(stdout, "tracked diff vs "+composed) {
		t.Errorf("logs --diff stdout missing the composed base header\n%s", stdout)
	}
	if !strings.Contains(stdout, "+reworked") {
		t.Errorf("logs --diff stdout missing the packet delta\n%s", stdout)
	}
	if after := countObjects(t, e.repo); after != objectsBefore {
		t.Errorf("read-only diff wrote %d object(s) into .git/objects", after-objectsBefore)
	}
	if _, err := gitTry(t, e.repo, "cat-file", "-e", composed+"^{commit}"); err == nil {
		t.Error("the read-only diff restored the composed commit into .git/objects")
	}

	// (2) reverify restores the composed base from the same pack and verifies
	// the packet against it.
	if _, stderr, code := e.run("reverify", runID, "--packet", "p3", "--add-path", "file.txt"); code != 0 {
		t.Fatalf("reverify exit %d\n%s", code, stderr)
	}
	if out, err := gitTry(t, e.repo, "cat-file", "-e", composed+"^{commit}"); err != nil {
		t.Fatalf("reverify did not restore the composed base %s: %v\n%s", composed, err, out)
	}
	// The restored composed commit really is complete: its tree lists every
	// entry, including the dirty-base content the old base-relative pack lost.
	files := git(t, e.repo, "ls-tree", "-r", "--name-only", composed)
	for _, want := range []string{"a/one.txt", "b/two.txt", "file.txt"} {
		if !strings.Contains(files, want) {
			t.Errorf("restored composed tree missing %s:\n%s", want, files)
		}
	}

	// (3) resume after another gc replays the composition from the sidecar,
	// restoring the commit from the run's pack again with zero dispatches.
	gcPrunesSnapshot(t, e.repo, composed)
	dispatchesBefore := e.logCount("dispatch")
	if _, stderr, code := e.run("resume", runID); code == 0 {
		t.Fatalf("resume exit 0 after gc; the verify_failed packet must still refuse the run\n%s", stderr)
	}
	if got := e.logCount("dispatch"); got != dispatchesBefore {
		t.Errorf("resume dispatched %d times, want 0 new dispatches", got-dispatchesBefore)
	}
	if out, err := gitTry(t, e.repo, "cat-file", "-e", composed+"^{commit}"); err != nil {
		t.Fatalf("resume did not restore the composed commit from its pack: %v\n%s", err, out)
	}
}

// TestBasePinnedReviewDiffUsesComposedBase (C7): a base-pinned review's
// temporary worktree sits at the composed commit C. Both diff views must
// compare it against C, not the run's pinned HEAD: an uncleaned review
// worktree with no edits is an empty diff, where diffing against HEAD would
// falsely report the whole composition as the reviewer's changes.
func TestBasePinnedReviewDiffUsesComposedBase(t *testing.T) {
	t.Parallel()

	e := newCLIEnv(t, herdertest.Scenario{})
	head := strings.TrimSpace(git(t, e.repo, "rev-parse", "HEAD"))
	// A composed-shaped commit: HEAD's child carrying the composed content.
	mustMkdir(t, filepath.Join(e.repo, "a"))
	mustWrite(t, filepath.Join(e.repo, "a", "one.txt"), []byte("a\n"))
	git(t, e.repo, "add", "a/one.txt")
	git(t, e.repo, "-c", "user.email=t@e", "-c", "user.name=t", "commit", "-q", "-m", "composed")
	composed := strings.TrimSpace(git(t, e.repo, "rev-parse", "HEAD"))
	wt := filepath.Join(t.TempDir(), "review-wt")
	git(t, e.repo, "worktree", "add", "--detach", wt, composed)
	// Put the repo back on the pinned HEAD so the pin and the composed commit
	// really differ, which is what the two diff bases have to be.
	git(t, e.repo, "reset", "--hard", head)

	const now = "2026-01-01T00:00:00Z"
	const key = "rvkey"
	runID := "run-rv-diff"
	craftRun(t, e, runID, &meta{Status: "ok", Repo: e.repo, Pin: checkout.Pin{Head: head}},
		fmt.Sprintf(`{"type":"dispatch","time":%q,"key":%q,"path":"main/agent0","attempt":1,`+
			`"route":{"executor":"claude","model":"m","effort":"","profile":""},"label":"rv","base_sha":%q}`,
			now, key, composed),
		obsSettle(key, "main/agent0", now, 1, "ok", "h-rv", `,"worktree":`+fmt.Sprintf("%q", wt)),
	)

	stdout, stderr, code := e.run("logs", runID, "--call", "rv", "--diff")
	if code != 0 {
		t.Fatalf("logs --diff exit %d\n%s", code, stderr)
	}
	if !strings.Contains(stdout, "tracked diff vs "+composed) {
		t.Errorf("logs --diff diffed against the wrong base\n%s", stdout)
	}
	if !strings.Contains(stdout, "(no tracked changes)") {
		t.Errorf("an untouched base-pinned review worktree reported changes:\n%s", stdout)
	}
	srv := webTestServer(t, e)
	if code, _, body := webGet(t, srv, "/api/runs/"+runID+"/calls/main%2Fagent0/diff"); code != 200 {
		t.Fatalf("web diff: status %d\n%s", code, body)
	} else {
		var d diffResponse
		if err := json.Unmarshal(body, &d); err != nil {
			t.Fatalf("decode: %v\n%s", err, body)
		}
		if d.BaseHead != composed {
			t.Errorf("base_head = %q, want the composed commit %s", d.BaseHead, composed)
		}
		if strings.TrimSpace(d.TrackedDiff) != "" {
			t.Errorf("an untouched base-pinned review worktree reported a tracked diff:\n%s", d.TrackedDiff)
		}
	}
}
