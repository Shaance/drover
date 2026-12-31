package main

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Shaance/drover/internal/checkout"
	"github.com/Shaance/drover/internal/engine"
	"github.com/Shaance/drover/internal/herdertest"
)

// reviewJSON and approveJSON are the schema-valid review and recheck replies the
// integrated ship runs below are scripted with: the review raises one blocking
// finding attributed to a packet, the recheck clears it.
func reviewJSON(packet string) string {
	return "Review.\n\n```json\n" + `{"verdict":"block","findings":[` +
		`{"id":"F1","severity":"P0","blocking":true,"location":"file.txt:1","summary":"Bug","packet":"` + packet + `"}]}` + "\n```\n"
}

func recheckJSON() string {
	return "Recheck.\n\n```json\n" + `{"verdict":"approve","unresolved":[],"summary":"closed"}` + "\n```\n"
}

// integratedShipRun drives a real ship.star run with review.scope "integrated"
// through the CLI: two disjoint packets, one integrated review per member, one
// fix round cut from the composed commit, and an approving recheck. The packet
// and fix worktrees are real linked worktrees of e.repo, so the landing
// exercises the whole git path.
func integratedShipRun(t *testing.T, e *cliEnv, fixPacket, findingPacket string, extraChecks bool) (runID, runDir string) {
	t.Helper()
	changedA := []string{"a/one.txt"}
	changedB := []string{"b/two.txt"}
	changedFix := []string{"b/two.txt"}
	changedFixA := []string{"a/one.txt"}
	sc := herdertest.Scenario{Rules: []herdertest.Rule{
		// Each dispatch rule carries the changed_files its run's verify reply
		// reports (a dispatch rule rewrites the run's record, so the later
		// verify answers with an authoritative list and the receipt mints its
		// TreeOID — what compose_tree() needs). The implement stage always
		// precedes the fix stage, so the per-executor rules stay ordered: p1
		// (model pm -> vibe) then fix-p1, p2 (model qm -> codex) then fix-p2.
		{Cmd: "dispatch", Match: map[string]string{"executor": "vibe"}, Limit: 1,
			CreateRun: true, SetState: "finished", ChangedFiles: &changedA,
			WorktreeEdits: []herdertest.FileEdit{{Path: "a/one.txt", Content: "a\n"}}},
		{Cmd: "dispatch", Match: map[string]string{"executor": "vibe"},
			CreateRun: true, SetState: "finished", ChangedFiles: &changedFixA,
			WorktreeEdits: []herdertest.FileEdit{{Path: "a/one.txt", Content: "a-fixed\n"}}},
		{Cmd: "dispatch", Match: map[string]string{"executor": "codex"}, Limit: 1,
			CreateRun: true, SetState: "finished", ChangedFiles: &changedB,
			WorktreeEdits: []herdertest.FileEdit{{Path: "b/two.txt", Content: "b\n"}}},
		{Cmd: "dispatch", Match: map[string]string{"executor": "codex"},
			CreateRun: true, SetState: "finished", ChangedFiles: &changedFix,
			WorktreeEdits: []herdertest.FileEdit{{Path: "b/two.txt", Content: "b-fixed\n"}}},
		// Both review members sit on claude: the first two dispatches are the
		// integrated review (blocking finding attributed to one packet), the
		// next are the recheck approvals.
		{Cmd: "dispatch", Match: map[string]string{"executor": "claude"}, Limit: 2,
			CreateRun: true, SetState: "finished", SetReport: reviewJSON(findingPacket)},
		{Cmd: "dispatch", Match: map[string]string{"executor": "claude"},
			CreateRun: true, SetState: "finished", SetReport: recheckJSON()},
	}}
	e.scenario = herdertest.WriteScenario(t, t.TempDir(), sc)
	checksA, checksB := "true", "true"
	if extraChecks {
		// Each packet's check appends the commit the check ran in, so the
		// landing's combinedVerify proves it re-ran the union of every check.
		log := markerLog(t, e)
		checksA = "echo p1-$(git rev-parse HEAD) >> " + log
		checksB = "echo p2-$(git rev-parse HEAD) >> " + log
	}
	args := map[string]any{
		"packets": []map[string]any{
			{"id": "p1", "prompt": "A.", "model": "pm", "paths": []string{"a"}, "checks": []string{checksA}},
			{"id": "p2", "prompt": "B.", "model": "qm", "paths": []string{"b"}, "checks": []string{checksB}},
		},
		"review": map[string]any{
			"scope":    "integrated",
			"members":  []map[string]any{{"model": "ra"}, {"model": "rb"}},
			"contract": "Focus on correctness.",
		},
	}
	data, err := json.Marshal(args)
	if err != nil {
		t.Fatal(err)
	}
	argsPath := filepath.Join(t.TempDir(), "args.json")
	mustWrite(t, argsPath, data)
	_, stderr, code := e.run("run", "ship", "--repo", e.repo, "--args", argsPath,
		"--route", "pm=vibe:v1", "--route", "qm=codex:c1",
		"--route", "ra=claude:a1", "--route", "rb=claude:b1")
	if code != 0 {
		if data, err := os.ReadFile(filepath.Join(runDirPath(e.stateDir, runIDFrom(t, stderr)), "journal.jsonl")); err == nil {
			t.Logf("journal:\n%s", data)
		}
		t.Fatalf("ship run exit %d\nstderr: %s", code, stderr)
	}
	runID = runIDFrom(t, stderr)
	return runID, runDirPath(e.stateDir, runID)
}

// markerLog is the file the packet checks append their (label, commit) line to,
// living outside the repository so no landing collision check sees it.
func markerLog(t *testing.T, e *cliEnv) string {
	t.Helper()
	return filepath.Join(e.work, "land-check-markers.log")
}

// readMarkerLog returns the check marker lines, "" when none ran.
func readMarkerLog(t *testing.T, e *cliEnv) []string {
	t.Helper()
	data, err := os.ReadFile(markerLog(t, e))
	if err != nil {
		if os.IsNotExist(err) {
			return nil
		}
		t.Fatalf("reading the check marker log: %v", err)
	}
	var out []string
	for _, l := range strings.Split(strings.TrimSpace(string(data)), "\n") {
		if l != "" {
			out = append(out, l)
		}
	}
	return out
}

// TestLandIntegratedShipEndToEnd (PR D2b-2): an integrated ship run with one
// fix round lands WHOLE — the composed tree's every packet change, the fix
// applied on top — re-runs the union of every packet's checks in combinedVerify,
// records every packet in the composed chain landed, cleans the packet
// worktrees, and leaves nothing for a second land to do.
func TestLandIntegratedShipEndToEnd(t *testing.T) {
	t.Parallel()

	e := newCLIEnv(t, herdertest.Scenario{})
	runID, runDir := integratedShipRun(t, e, "fix-p2", "p2", true)
	// The landing's combinedVerify is what these markers prove: clear the ones
	// the packet verifies wrote, so only the landing's re-run is left.
	if err := os.Remove(markerLog(t, e)); err != nil && !os.IsNotExist(err) {
		t.Fatal(err)
	}
	recs, err := engine.ReadCompositions(runDir)
	if err != nil || len(recs) < 1 {
		t.Fatalf("ReadCompositions = %v (err %v), want the composed tree", recs, err)
	}

	stdout, stderr, code := e.run("land", runID, "--commit", "--clean")
	if code != 0 {
		t.Fatalf("land exit %d\nstdout: %s\nstderr: %s", code, stdout, stderr)
	}
	head := strings.TrimSpace(git(t, e.repo, "rev-parse", "HEAD"))
	// The landed tree carries the whole composed delta plus the fix.
	tree := git(t, e.repo, "ls-tree", "-r", "--name-only", "HEAD")
	for _, want := range []string{"a/one.txt", "b/two.txt"} {
		if !strings.Contains(tree, want) {
			t.Errorf("landed tree missing %s:\n%s", want, tree)
		}
	}
	if data, _ := os.ReadFile(filepath.Join(e.repo, "b", "two.txt")); string(data) != "b-fixed\n" {
		t.Errorf("b/two.txt = %q, want the fix content", data)
	}
	// combinedVerify re-ran BOTH packets' checks (the union) against the landed
	// commit, proven by the markers each check appended.
	markers := readMarkerLog(t, e)
	for _, want := range []string{"p1-" + head, "p2-" + head} {
		if !containsString(markers, want) {
			t.Errorf("combinedVerify markers = %v, missing %s (the union of p1 and p2 checks)", markers, want)
		}
	}
	// Every packet the composed chain carried is recorded landed.
	landed := map[string]bool{}
	for _, r := range readLandedFile(t, e, runID) {
		if r.Status == "landed" {
			landed[r.PacketID] = true
		}
	}
	for _, want := range []string{"p1", "p2", "fix-p2"} {
		if !landed[want] {
			t.Errorf("landed.json %+v missing %s", readLandedFile(t, e, runID), want)
		}
	}
	// --clean cleaned the packet worktrees through the real herder stub.
	if !strings.Contains(stdout, "cleaned:") {
		t.Errorf("land stdout missing a cleaned line:\n%s", stdout)
	}
	// A second landing has nothing left to land.
	if _, stderr, code := e.run("land", runID); code != 1 || !strings.Contains(stderr, "no unlanded passing") {
		t.Fatalf("second land exit %d stderr %q, want the nothing-unlanded refusal", code, stderr)
	}
}

func containsString(list []string, want string) bool {
	for _, s := range list {
		if s == want {
			return true
		}
	}
	return false
}

// TestLandComposedBaseDrift (PR D2b-2): with the target advanced beyond the
// composed commit's root base, a composed-base landing lands as a real 3-way
// merge from that root base — never from the synthetic composed commit, which
// no target holds — and A --into new-branch --create-branch landing seeds the
// branch at the ROOT base, not the composed commit.
func TestLandComposedBaseDrift(t *testing.T) {
	t.Parallel()

	t.Run("3-way merge onto an advanced target from the root base", func(t *testing.T) {
		t.Parallel()
		e := newCLIEnv(t, herdertest.Scenario{})
		runID, _ := integratedShipRun(t, e, "fix-p2", "p2", false)
		root := strings.TrimSpace(git(t, e.repo, "rev-parse", "HEAD"))
		// Advance the target with a DISJOINT file, so the landing is a real
		// 3-way merge from the root base: a merge base of the composed commit
		// would report every sibling change as a conflict.
		writeFile(t, filepath.Join(e.repo, "later.txt"), "later\n")
		git(t, e.repo, "add", "later.txt")
		git(t, e.repo, "-c", "user.email=t@e", "-c", "user.name=t", "commit", "-q", "-m", "drift")
		drifted := strings.TrimSpace(git(t, e.repo, "rev-parse", "HEAD"))

		stdout, stderr, code := e.run("land", runID, "--commit", "--json")
		if code != 0 {
			t.Fatalf("land exit %d\nstdout: %s\nstderr: %s", code, stdout, stderr)
		}
		var plan struct {
			Base  string   `json:"base"`
			Drift string   `json:"drift"`
			Mode  string   `json:"mode"`
			Heads []string `json:"commits"`
		}
		if err := json.Unmarshal([]byte(stdout), &plan); err != nil {
			t.Fatalf("land --json stdout %q: %v", stdout, err)
		}
		// The reported base is the ROOT base: a synthetic composed commit is not
		// a commit the target holds.
		if plan.Base != root {
			t.Errorf("reported base = %q, want the root base %s", plan.Base, root)
		}
		if plan.Drift != "fast-forward" {
			t.Errorf("reported drift = %q, want fast-forward (the root base is an ancestor of the target)", plan.Drift)
		}
		head := strings.TrimSpace(git(t, e.repo, "rev-parse", "HEAD"))
		if anc, err := checkout.IsAncestor(context.Background(), e.repo, drifted, head); err != nil || !anc {
			t.Errorf("landed commit %s does not descend from the drifted target %s (ancestor %v, err %v)", head, drifted, anc, err)
		}
		tree := git(t, e.repo, "ls-tree", "-r", "--name-only", "HEAD")
		for _, want := range []string{"a/one.txt", "b/two.txt", "later.txt"} {
			if !strings.Contains(tree, want) {
				t.Errorf("landed tree missing %s:\n%s", want, tree)
			}
		}
	})

	t.Run("--create-branch seeds at the root base", func(t *testing.T) {
		t.Parallel()
		e := newCLIEnv(t, herdertest.Scenario{})
		runID, runDir := integratedShipRun(t, e, "fix-p2", "p2", false)
		root := strings.TrimSpace(git(t, e.repo, "rev-parse", "HEAD"))
		recs, err := engine.ReadCompositions(runDir)
		if err != nil || len(recs) == 0 {
			t.Fatalf("ReadCompositions = %v (err %v)", recs, err)
		}
		composed := recs[0].CommitOID

		stdout, stderr, code := e.run("land", runID, "--into", "new-branch", "--create-branch", "--commit")
		if code != 0 {
			t.Fatalf("land --into exit %d\nstdout: %s\nstderr: %s", code, stdout, stderr)
		}
		branch := strings.TrimSpace(git(t, e.repo, "rev-parse", "refs/heads/new-branch"))
		if anc, err := checkout.IsAncestor(context.Background(), e.repo, root, branch); err != nil || !anc {
			t.Errorf("new-branch %s does not descend from the root base %s (ancestor %v, err %v)", branch, root, anc, err)
		}
		// The synthetic composed commit is NOT what the branch was seeded at:
		// a target holding it as an ancestor could not be the real repository.
		if anc, err := checkout.IsAncestor(context.Background(), e.repo, composed, branch); err != nil || anc {
			t.Errorf("new-branch descends from the synthetic composed commit %s (ancestor %v, err %v); it was seeded at the composed commit instead of the root base",
				composed, anc, err)
		}
		tree := git(t, e.repo, "ls-tree", "-r", "--name-only", "refs/heads/new-branch")
		for _, want := range []string{"a/one.txt", "b/two.txt"} {
			if !strings.Contains(tree, want) {
				t.Errorf("new-branch tree missing %s:\n%s", want, tree)
			}
		}
		// The checked-out branch is untouched by an --into landing.
		if got := strings.TrimSpace(git(t, e.repo, "rev-parse", "HEAD")); got != root {
			t.Errorf("checked-out branch moved: %s, want %s", got, root)
		}
	})
}

// TestLandMultiFixSameComposedBase (PR D2b-2): two fixes cut from the SAME
// composed commit land as one composed group — both fixes compose onto the
// composed tree, then the group merges onto the target with the root base as
// the merge base — and a --commit landing records one commit for the whole
// group.
func TestLandMultiFixSameComposedBase(t *testing.T) {
	t.Parallel()

	e := newCLIEnv(t, herdertest.Scenario{})
	// A screen-level finding attributed to "*" targets BOTH packets, so both
	// fixes are cut from the composed commit.
	runID, runDir := integratedShipRun(t, e, "*", "*", false)
	recs, err := engine.ReadCompositions(runDir)
	if err != nil || len(recs) < 2 {
		t.Fatalf("ReadCompositions = %v (err %v), want the composed tree and its recomposition", recs, err)
	}
	// Find the recomposition (both fixes on the initial composed base).
	var fixes int
	for _, rec := range recs {
		if len(rec.Sources) > fixes {
			fixes = len(rec.Sources)
		}
	}
	if fixes != 2 {
		t.Fatalf("the largest composition carried %d source(s), want both fixes", fixes)
	}
	stdout, stderr, code := e.run("land", runID, "--commit", "--json")
	if code != 0 {
		t.Fatalf("land --commit exit %d\nstdout: %s\nstderr: %s", code, stdout, stderr)
	}
	var plan struct {
		Packets []string `json:"packets"`
		Commits []string `json:"commits"`
	}
	if err := json.Unmarshal([]byte(stdout), &plan); err != nil {
		t.Fatalf("land --json stdout %q: %v", stdout, err)
	}
	// Both packets land under ONE commit: a group sharing one composed base
	// lands as a single landing commit, not one per packet.
	if len(plan.Commits) != 1 {
		t.Errorf("commits = %v, want one commit for the composed group", plan.Commits)
	}
	if subject := git(t, e.repo, "log", "--format=%s", "-1"); !strings.Contains(subject, "composed 2 packets") {
		t.Errorf("group commit subject = %q, want the composed-group message", subject)
	}
	tree := git(t, e.repo, "ls-tree", "-r", "--name-only", "HEAD")
	for _, want := range []string{"a/one.txt", "b/two.txt"} {
		if !strings.Contains(tree, want) {
			t.Errorf("landed tree missing %s:\n%s", want, tree)
		}
	}
	// Both fix packets and both originals are recorded landed.
	landed := map[string]bool{}
	for _, r := range readLandedFile(t, e, runID) {
		if r.Status == "landed" {
			landed[r.PacketID] = true
		}
	}
	for _, want := range []string{"p1", "p2", "fix-p1", "fix-p2"} {
		if !landed[want] {
			t.Errorf("landed.json %+v missing %s", readLandedFile(t, e, runID), want)
		}
	}
}

// TestLandComposedBaseAfterGC (PR D2b-2): `git gc --prune=now` takes the
// unreferenced composed commits, so the landing restores them from the run's own
// packs, verifies each is exactly the deterministic commit its record names, and
// composes from it.
func TestLandComposedBaseAfterGC(t *testing.T) {
	t.Parallel()

	e := newCLIEnv(t, herdertest.Scenario{})
	runID, runDir := integratedShipRun(t, e, "fix-p2", "p2", false)
	recs, err := engine.ReadCompositions(runDir)
	if err != nil || len(recs) == 0 {
		t.Fatalf("ReadCompositions = %v (err %v)", recs, err)
	}
	for _, rec := range recs {
		gcPrunesSnapshot(t, e.repo, rec.CommitOID)
	}
	if _, stderr, code := e.run("land", runID, "--commit"); code != 0 {
		t.Fatalf("land after gc exit %d\n%s", code, stderr)
	}
	tree := git(t, e.repo, "ls-tree", "-r", "--name-only", "HEAD")
	for _, want := range []string{"a/one.txt", "b/two.txt"} {
		if !strings.Contains(tree, want) {
			t.Errorf("landed tree after gc missing %s:\n%s", want, tree)
		}
	}
}

// TestLandFromDirtyComposedBase (PR D2b-2 / PR #7): a --from-dirty run whose
// packets compose and whose downstream packet is cut from the composed commit
// lands its full delta onto the dirty checkout without touching .git/index.
func TestLandFromDirtyComposedBase(t *testing.T) {
	t.Parallel()

	e := newCLIEnv(t, herdertest.Scenario{})
	makeDirty(t, e)
	indexBefore := readIndexBytesT(t, e.repo)
	changedA := []string{"a/one.txt"}
	changedB := []string{"b/two.txt"}
	changedDown := []string{"later.txt"}
	e.scenario = herdertest.WriteScenario(t, t.TempDir(), herdertest.Scenario{Rules: []herdertest.Rule{
		{Cmd: "dispatch", Match: map[string]string{"executor": "vibe"}, Limit: 1,
			CreateRun: true, SetState: "finished",
			WorktreeEdits: []herdertest.FileEdit{{Path: "a/one.txt", Content: "a\n"}}},
		{Cmd: "dispatch", Match: map[string]string{"executor": "codex"}, Limit: 1,
			CreateRun: true, SetState: "finished",
			WorktreeEdits: []herdertest.FileEdit{{Path: "b/two.txt", Content: "b\n"}}},
		{Cmd: "dispatch", CreateRun: true, SetState: "finished",
			WorktreeEdits: []herdertest.FileEdit{{Path: "later.txt", Content: "downstream\n"}}},
		{Cmd: "wait", SetState: "finished", SetReport: stubReport},
		{Cmd: "verify", Limit: 1, ChangedFiles: &changedA},
		{Cmd: "verify", Limit: 1, ChangedFiles: &changedB},
		{Cmd: "verify", ChangedFiles: &changedDown},
	}})
	script := e.writeScript("dirtydag.star", `def main():
    a = implement("add a", model="m1", paths=["a"], checks=["test -f a/one.txt"], label="p1")
    b = implement("add b", model="m2", paths=["b"], checks=["test -f b/two.txt"], label="p2")
    c = compose_tree([a, b])
    d = implement("add downstream", model="m1", paths=["later.txt"], checks=["test -f later.txt"], label="p3", base=c["commit"])
    return {"compose": c, "down": d}
`)
	_, stderr, code := e.run("run", script, "--repo", e.repo,
		"--route", "m1=vibe:v1", "--route", "m2=codex:c1", "--from-dirty")
	if code != 0 {
		t.Fatalf("run exit %d\nstderr: %s", code, stderr)
	}
	runID := runIDFrom(t, stderr)
	if _, stderr, code := e.run("land", runID); code != 0 {
		t.Fatalf("land exit %d\n%s", code, stderr)
	}
	// The whole composed delta plus the downstream packet is on disk.
	for _, rel := range []string{"a/one.txt", "b/two.txt", "later.txt"} {
		if _, err := os.Stat(filepath.Join(e.repo, rel)); err != nil {
			t.Errorf("landed checkout missing %s: %v", rel, err)
		}
	}
	if data, _ := os.ReadFile(filepath.Join(e.repo, "later.txt")); string(data) != "downstream\n" {
		t.Errorf("later.txt = %q, want the downstream packet content", data)
	}
	if after := readIndexBytesT(t, e.repo); after != indexBefore {
		t.Error("the dirty composed landing rewrote .git/index")
	}
}

// TestLandComposedBaseTamperedSidecarFailsClosed (PR D2b-2): every record a
// landing reads is re-derived from the run's journal, so a sidecar that dropped
// a check, whose key no longer reproduces, or that substituted another commit
// refuses the whole landing before anything touches the repository.
func TestLandComposedBaseTamperedSidecarFailsClosed(t *testing.T) {
	t.Parallel()

	// rewriteSidecar applies fn to the run's composition records and writes the
	// sidecar back, returning the records it wrote.
	rewriteSidecar := func(t *testing.T, runDir string, fn func(recs []engine.ComposedTree) []engine.ComposedTree) {
		t.Helper()
		recs, err := engine.ReadCompositions(runDir)
		if err != nil || len(recs) == 0 {
			t.Fatalf("ReadCompositions = %v (err %v)", recs, err)
		}
		data, err := json.MarshalIndent(fn(recs), "", "  ")
		if err != nil {
			t.Fatal(err)
		}
		mustWrite(t, filepath.Join(runDir, "compositions.json"), append(data, '\n'))
	}
	refuse := func(t *testing.T, e *cliEnv, runID string, want ...string) string {
		t.Helper()
		head := strings.TrimSpace(git(t, e.repo, "rev-parse", "HEAD"))
		_, stderr, code := e.run("land", runID, "--commit")
		if code == 0 {
			t.Fatalf("land accepted a tampered sidecar:\n%s", stderr)
		}
		if len(want) > 0 {
			matched := false
			for _, w := range want {
				matched = matched || strings.Contains(stderr, w)
			}
			if !matched {
				t.Errorf("land stderr = %q, want one of %v", stderr, want)
			}
		}
		if got := strings.TrimSpace(git(t, e.repo, "rev-parse", "HEAD")); got != head {
			t.Errorf("refused land moved HEAD from %s to %s", head, got)
		}
		if recs := readLandedFile(t, e, runID); len(recs) != 0 {
			t.Errorf("refused land recorded %d landed packet(s), want none", len(recs))
		}
		return stderr
	}

	t.Run("dropped check from a source", func(t *testing.T) {
		t.Parallel()
		e := newCLIEnv(t, herdertest.Scenario{})
		runID, runDir := integratedShipRun(t, e, "fix-p2", "p2", false)
		// Drop a check from a source's list while keeping its key: the key still
		// reproduces (it hashes call_key, attempt and tree_oid only), so only
		// the journal cross-check can catch the missing check — which is
		// exactly what keeps the landing's combinedVerify from skipping it.
		rewriteSidecar(t, runDir, func(recs []engine.ComposedTree) []engine.ComposedTree {
			for i := range recs {
				for j := range recs[i].Sources {
					recs[i].Sources[j].Checks = recs[i].Sources[j].Checks[:0]
				}
			}
			return recs
		})
		refuse(t, e, runID, "names checks", "refusing")
	})

	t.Run("key no longer reproduces", func(t *testing.T) {
		t.Parallel()
		e := newCLIEnv(t, herdertest.Scenario{})
		runID, runDir := integratedShipRun(t, e, "fix-p2", "p2", false)
		// Rename a source's herder run ID, which the composition key hashes: the
		// record's key no longer reproduces from its own fields.
		rewriteSidecar(t, runDir, func(recs []engine.ComposedTree) []engine.ComposedTree {
			recs[0].Sources[0].HerderRunID = "someone-elses-run"
			return recs
		})
		refuse(t, e, runID, "which no journaled direct call produced")
	})

	t.Run("substituted tree", func(t *testing.T) {
		t.Parallel()
		e := newCLIEnv(t, herdertest.Scenario{})
		runID, runDir := integratedShipRun(t, e, "fix-p2", "p2", false)
		// Keep every field the composition key hashes but swap the record's tree
		// for the repository's HEAD tree: the commit no longer reproduces from
		// the record's tree, parent and message, so the deterministic-identity
		// check refuses it before anything is unpacked.
		headTree := strings.TrimSpace(git(t, e.repo, "rev-parse", "HEAD^{tree}"))
		rewriteSidecar(t, runDir, func(recs []engine.ComposedTree) []engine.ComposedTree {
			recs[0].TreeOID = headTree
			return recs
		})
		refuse(t, e, runID, "deterministic composed commit")
	})

	t.Run("substituted commit", func(t *testing.T) {
		t.Parallel()
		e := newCLIEnv(t, herdertest.Scenario{})
		runID, runDir := integratedShipRun(t, e, "fix-p2", "p2", false)
		// Point the composed commit the packet was cut from at an unrelated
		// commit: the record naming the real base is gone, and a v8+ packet base
		// that no record names can only be a composed commit, so the landing
		// refuses instead of reading it as an ordinary base.
		writeFile(t, filepath.Join(e.repo, "other.txt"), "other\n")
		git(t, e.repo, "add", "other.txt")
		git(t, e.repo, "-c", "user.email=t@e", "-c", "user.name=t", "commit", "-q", "-m", "other")
		other := strings.TrimSpace(git(t, e.repo, "rev-parse", "HEAD"))
		rewriteSidecar(t, runDir, func(recs []engine.ComposedTree) []engine.ComposedTree {
			recs[0].CommitOID = other
			return recs
		})
		refuse(t, e, runID, "references composed commit", "which is missing from compositions.json")
	})

	t.Run("corrupt sidecar", func(t *testing.T) {
		t.Parallel()
		e := newCLIEnv(t, herdertest.Scenario{})
		runID, runDir := integratedShipRun(t, e, "fix-p2", "p2", false)
		mustWrite(t, filepath.Join(runDir, "compositions.json"), []byte("{not json"))
		refuse(t, e, runID, "compositions.json")
	})
}

// TestLandExplicitComposedDuplicateCoverageRefuses (PR D2b-2): an explicit
// --packet selection naming both a composed-base packet and a packet its
// composed chain already carries refuses, naming the packet to omit, instead of
// applying the same changes twice.
func TestLandExplicitComposedDuplicateCoverageRefuses(t *testing.T) {
	t.Parallel()

	e := newCLIEnv(t, herdertest.Scenario{})
	runID, _ := integratedShipRun(t, e, "fix-p2", "p2", false)
	_, stderr, code := e.run("land", runID, "--packet", "p1", "--packet", "fix-p2")
	if code == 0 {
		t.Fatal("land accepted a duplicated composed coverage")
	}
	if !strings.Contains(stderr, "already includes packet p1") && !strings.Contains(stderr, "already includes packet p2") {
		t.Errorf("land stderr = %q, want the duplicate-coverage refusal naming the packet to omit", stderr)
	}
}

// TestLandBlockedIntegratedShipRefusesAutoLand (PR D2b-2): an integrated ship
// review that left a packet blocked refuses the automatic landing even when a
// sibling landed ready — a base=composed fix carries its siblings' changes, so
// landing the ready one would materialize the blocked one's changes too.
func TestLandBlockedIntegratedShipRefusesAutoLand(t *testing.T) {
	t.Parallel()

	e := newCLIEnv(t, herdertest.Scenario{})
	runID, runDir := integratedShipRun(t, e, "fix-p2", "p2", false)
	// Rewrite the authoritative result.json so p2 is blocked while p1 is ready.
	result := filepath.Join(runDir, "result.json")
	data := mustRead(t, result)
	var doc map[string]any
	if err := json.Unmarshal(data, &doc); err != nil {
		t.Fatal(err)
	}
	doc["blocked"] = []string{"p2"}
	doc["ready"] = []string{"p1"}
	packets, _ := doc["packets"].([]any)
	for _, raw := range packets {
		p, _ := raw.(map[string]any)
		if p["id"] == "p2" {
			p["status"] = "blocked"
		}
	}
	out, err := json.Marshal(doc)
	if err != nil {
		t.Fatal(err)
	}
	mustWrite(t, result, out)

	head := strings.TrimSpace(git(t, e.repo, "rev-parse", "HEAD"))
	_, stderr, code := e.run("land", runID, "--commit")
	if code == 0 {
		t.Fatal("land accepted an integrated run with a blocked packet")
	}
	if !strings.Contains(stderr, "blocked by integrated ship review") {
		t.Errorf("land stderr = %q, want the integrated blocked refusal", stderr)
	}
	if got := strings.TrimSpace(git(t, e.repo, "rev-parse", "HEAD")); got != head {
		t.Errorf("refused land moved HEAD from %s to %s", head, got)
	}
}

// readIndexBytesT reads the checkout's index bytes, so a landing can be proven
// to have left .git/index byte-for-byte untouched.
func readIndexBytesT(t *testing.T, repo string) string {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(repo, ".git", "index"))
	if err != nil {
		t.Fatalf("reading .git/index: %v", err)
	}
	return string(data)
}
