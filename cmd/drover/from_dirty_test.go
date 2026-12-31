package main

import (
	"context"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Shaance/drover/internal/checkout"
	"github.com/Shaance/drover/internal/herdertest"
)

// fromDirtyImplementScript is one direct implement() call scoped to the a/
// directory: the packet adds a/one.txt there while the dirty checkout carries
// the user's unrelated work outside the scope.
const fromDirtyImplementScript = `def main():
    return implement("edit a", model="m", paths=["a"], checks=["test -f a/one.txt"], label="p1")
`

// fromDirtyRules scripts one passing direct implement() call that writes
// a/one.txt into its managed worktree.
func fromDirtyRules() herdertest.Scenario {
	return herdertest.Scenario{Rules: []herdertest.Rule{
		{Cmd: "dispatch", CreateRun: true, SetState: "finished",
			WorktreeEdits: []herdertest.FileEdit{{Path: "a/one.txt", Content: "packet\n"}}},
		{Cmd: "wait"},
		{Cmd: "verify"},
	}}
}

// makeDirty builds the dirty checkout a dirty-base run works on: an unrelated
// staged file, an unrelated unstaged edit, an unrelated untracked file, and a
// tracked file the snapshot also carries. It returns HEAD.
func makeDirty(t *testing.T, e *cliEnv) string {
	t.Helper()
	writeFile(t, filepath.Join(e.repo, "staged.txt"), "staged\n")
	git(t, e.repo, "add", "staged.txt")
	writeFile(t, filepath.Join(e.repo, "file.txt"), "user edit\n")
	writeFile(t, filepath.Join(e.repo, "untracked.txt"), "untracked\n")
	return strings.TrimSpace(git(t, e.repo, "rev-parse", "HEAD"))
}

// TestFromDirtyRun: `drover run --from-dirty` snapshots a dirty checkout into
// the object database, records version 7 with base_commit, packs the snapshot
// beside the run (zero refs), hands herder the snapshot as --worktree and the
// pin as --expected-head, survives `git gc --prune=now` on resume and land, and
// lands only the packet delta while the user's staged, unstaged and untracked
// work stays exactly as it was.
func TestFromDirtyRun(t *testing.T) {
	t.Parallel()

	e := newCLIEnv(t, fromDirtyRules())
	head := makeDirty(t, e)
	script := e.writeScript("impl.star", fromDirtyImplementScript)
	_, stderr, code := e.run("run", script, "--repo", e.repo, "--route", "m=vibe:v1", "--from-dirty")
	if code != 0 {
		t.Fatalf("run --from-dirty exit %d\n%s", code, stderr)
	}
	runDir := e.runDir()
	runID := e.runs()[0]
	m := e.readMeta(t, runDir)
	if got := m["version"]; got != float64(7) {
		t.Errorf("version = %v, want 7 (dirty base)", got)
	}
	snap, _ := m["base_commit"].(string)
	if len(snap) != 40 || snap == head {
		t.Fatalf("base_commit = %q, want a 40-char snapshot commit distinct from HEAD %s", snap, head)
	}
	if pin, ok := m["pin"].(map[string]any); !ok || pin["Head"] != head {
		t.Errorf("pin = %v, want Head %s", m["pin"], head)
	}
	// The snapshot pack is beside the run, and no ref points at the snapshot.
	if _, err := os.Stat(filepath.Join(runDir, "snapshot.pack")); err != nil {
		t.Errorf("snapshot.pack missing: %v", err)
	}
	if refs := git(t, e.repo, "for-each-ref", "refs/drover"); refs != "" {
		t.Errorf("run created refs %q", refs)
	}
	// herder got the snapshot as the worktree base and the pin as expected head.
	var sawDirect bool
	for _, ent := range herdertest.ReadLog(t, e.herderDir) {
		if ent.Command() != "dispatch" || ent.Flag("mode") != "direct" {
			continue
		}
		sawDirect = true
		if got := ent.Flag("worktree"); got != snap {
			t.Errorf("--worktree = %q, want snapshot %s", got, snap)
		}
		if got := ent.Flag("expected-head"); got != head {
			t.Errorf("--expected-head = %q, want pin %s", got, head)
		}
	}
	if !sawDirect {
		t.Fatal("no direct dispatch reached the stub herder")
	}

	// `git gc --prune=now` takes the unreferenced snapshot commit; every later
	// reader restores it from the run's own pack.
	git(t, e.repo, "gc", "--prune=now", "--quiet")
	if _, err := gitTry(t, e.repo, "cat-file", "-e", snap+"^{commit}"); err == nil {
		t.Log("note: gc kept the snapshot loose object; resume still verifies it")
	}
	if _, stderr, code := e.run("resume", runID); code != 0 {
		t.Fatalf("resume after gc exit %d\n%s", code, stderr)
	}
	if _, err := gitTry(t, e.repo, "cat-file", "-e", snap+"^{commit}"); err != nil {
		t.Fatalf("resume did not restore the snapshot commit: %v", err)
	}
	if got := e.readMeta(t, runDir)["version"]; got != float64(7) {
		t.Errorf("resumed version = %v, want 7", got)
	}

	// The landing survives another gc and applies only the packet delta.
	git(t, e.repo, "gc", "--prune=now", "--quiet")
	indexBefore := readIndexBytes(t, e.repo)
	treeBefore, err := checkout.IndexTree(context.Background(), e.repo)
	if err != nil {
		t.Fatal(err)
	}
	indexBefore = readIndexBytes(t, e.repo)
	_, stderr, code = e.run("land", runID)
	if code != 0 {
		t.Fatalf("land exit %d\n%s", code, stderr)
	}
	if got := readIndexBytes(t, e.repo); got != indexBefore {
		t.Error("land rewrote the index")
	}
	if got, err := checkout.IndexTree(context.Background(), e.repo); err != nil || got != treeBefore {
		t.Errorf("IndexTree = %s want %s, err %v", got, treeBefore, err)
	}
	if got := git(t, e.repo, "cat-file", "blob", ":staged.txt"); got != "staged\n" {
		t.Errorf("staged.txt no longer staged after land: %q", got)
	}
	for file, want := range map[string]string{
		"file.txt":      "user edit\n",
		"untracked.txt": "untracked\n",
		"staged.txt":    "staged\n",
		"a/one.txt":     "packet\n",
	} {
		if got := readFileString(t, filepath.Join(e.repo, file)); got != want {
			t.Errorf("%s = %q, want %q", file, got, want)
		}
	}
	if got := strings.TrimSpace(git(t, e.repo, "rev-parse", "HEAD")); got != head {
		t.Errorf("HEAD moved to %s, want %s", got, head)
	}
	recs := readLandedFile(t, e, runID)
	if len(recs) != 1 || recs[0].Status != "landed" || recs[0].PacketID != "p1" {
		t.Errorf("landed.json = %+v, want one landed p1", recs)
	}
}

// TestFromDirtyRefusesCommitModes: a dirty-base run lands only as uncommitted
// work onto the checkout it came from; --commit, --squash and --into refuse
// with exit 2 before anything touches the repository.
func TestFromDirtyRefusesCommitModes(t *testing.T) {
	t.Parallel()

	e := newCLIEnv(t, fromDirtyRules())
	makeDirty(t, e)
	script := e.writeScript("impl.star", fromDirtyImplementScript)
	if _, stderr, code := e.run("run", script, "--repo", e.repo, "--route", "m=vibe:v1", "--from-dirty"); code != 0 {
		t.Fatalf("run --from-dirty exit %d\n%s", code, stderr)
	}
	runID := e.runs()[0]
	statusBefore := git(t, e.repo, "status", "--porcelain")
	for _, extra := range [][]string{{"--commit"}, {"--squash"}, {"--into", "main"}} {
		_, stderr, code := e.run(append([]string{"land", runID}, extra...)...)
		if code != 2 || !strings.Contains(stderr, "dirty-base runs only support uncommitted landing") {
			t.Errorf("land %v: exit %d stderr %q, want exit 2 naming the refusal", extra, code, stderr)
		}
	}
	if got := git(t, e.repo, "status", "--porcelain"); got != statusBefore {
		t.Errorf("refused landing changed the checkout:\n%s", got)
	}
}

// TestFromDirtyLandRefusesStagedCollision: a packet that changes a path the
// user also has staged refuses to land, leaving the checkout untouched.
func TestFromDirtyLandRefusesStagedCollision(t *testing.T) {
	t.Parallel()

	e := newCLIEnv(t, herdertest.Scenario{Rules: []herdertest.Rule{
		{Cmd: "dispatch", CreateRun: true, SetState: "finished",
			// Longer than the user's staged content so a same-second write is
			// never mistaken for an unchanged file by a stat cache.
			WorktreeEdits: []herdertest.FileEdit{{Path: "a/staged.txt", Content: "packet changed\n"}}},
		{Cmd: "wait"},
		{Cmd: "verify"},
	}})
	// The user has a/staged.txt staged; the packet changes the same path.
	mustMkdir(t, filepath.Join(e.repo, "a"))
	writeFile(t, filepath.Join(e.repo, "a", "staged.txt"), "staged\n")
	git(t, e.repo, "add", "a/staged.txt")
	script := e.writeScript("impl.star", `def main():
    return implement("edit staged", model="m", paths=["a"], checks=["test -f a/staged.txt"], label="p1")
`)
	if _, stderr, code := e.run("run", script, "--repo", e.repo, "--route", "m=vibe:v1", "--from-dirty"); code != 0 {
		t.Fatalf("run --from-dirty exit %d\n%s", code, stderr)
	}
	before := readFileString(t, filepath.Join(e.repo, "a", "staged.txt"))
	_, stderr, code := e.run("land", e.runs()[0])
	if code != 1 || !strings.Contains(stderr, "cannot land onto staged path") {
		t.Fatalf("land exit %d stderr %q, want exit 1 naming the staged-path refusal", code, stderr)
	}
	if got := readFileString(t, filepath.Join(e.repo, "a", "staged.txt")); got != before {
		t.Errorf("a/staged.txt = %q, want %q", got, before)
	}
	if got := git(t, e.repo, "cat-file", "blob", ":a/staged.txt"); got != "staged\n" {
		t.Errorf("staged blob changed: %q", got)
	}
}

// TestFromDirtyLandRefusesDrift: editing the checkout after the run refuses
// the landing, because the delta applies only onto the tree it was composed
// from.
func TestFromDirtyLandRefusesDrift(t *testing.T) {
	t.Parallel()

	e := newCLIEnv(t, fromDirtyRules())
	makeDirty(t, e)
	script := e.writeScript("impl.star", fromDirtyImplementScript)
	if _, stderr, code := e.run("run", script, "--repo", e.repo, "--route", "m=vibe:v1", "--from-dirty"); code != 0 {
		t.Fatalf("run --from-dirty exit %d\n%s", code, stderr)
	}
	writeFile(t, filepath.Join(e.repo, "file.txt"), "drifted\n")
	_, stderr, code := e.run("land", e.runs()[0])
	if code != 1 || !strings.Contains(stderr, "checkout changed") {
		t.Fatalf("land exit %d stderr %q, want exit 1 naming the changed checkout", code, stderr)
	}
	if _, err := os.Stat(filepath.Join(e.repo, "a", "one.txt")); !os.IsNotExist(err) {
		t.Errorf("refused landing wrote a/one.txt: %v", err)
	}
}

// TestFromDirtyCleanCheckoutStaysClean: --from-dirty on a checkout with nothing
// uncommitted writes no snapshot commit, records no base_commit, and keeps the
// ordinary metaVersion tier.
func TestFromDirtyCleanCheckoutStaysClean(t *testing.T) {
	t.Parallel()

	e := newCLIEnv(t, fromDirtyRules())
	script := e.writeScript("impl.star", fromDirtyImplementScript)
	if _, stderr, code := e.run("run", script, "--repo", e.repo, "--route", "m=vibe:v1", "--from-dirty"); code != 0 {
		t.Fatalf("run --from-dirty exit %d\n%s", code, stderr)
	}
	m := e.readMeta(t, e.runDir())
	if _, ok := m["base_commit"]; ok {
		t.Errorf("clean run recorded base_commit %v", m["base_commit"])
	}
	if got := m["version"]; got != float64(5) {
		t.Errorf("clean --from-dirty version = %v, want 5 (the retry tier the same run writes without --from-dirty)", got)
	}
	if _, err := os.Stat(filepath.Join(e.runDir(), "snapshot.pack")); !os.IsNotExist(err) {
		t.Errorf("clean run wrote snapshot.pack: %v", err)
	}
}

// TestFromDirtyReconcilePending: a crashed dirty landing (a pending record with
// dirty_delta) reconciles when the checkout's whole-tree snapshot matches the
// recorded tree, without touching the index — a check matching only the index
// tree would drop it, because the delta never stages anything.
func TestFromDirtyReconcilePending(t *testing.T) {
	t.Parallel()

	e := newCLIEnv(t, fromDirtyRules())
	makeDirty(t, e)
	script := e.writeScript("impl.star", fromDirtyImplementScript)
	if _, stderr, code := e.run("run", script, "--repo", e.repo, "--route", "m=vibe:v1", "--from-dirty"); code != 0 {
		t.Fatalf("run --from-dirty exit %d\n%s", code, stderr)
	}
	runDir := e.runDir()
	m, err := readMeta(runDir)
	if err != nil {
		t.Fatal(err)
	}
	if err := ensureSnapshotCommit(context.Background(), m, runDir); err != nil {
		t.Fatal(err)
	}
	// The delta the crashed landing already applied: packet content in the
	// working tree, never staged.
	if err := os.MkdirAll(filepath.Join(e.repo, "a"), 0o755); err != nil {
		t.Fatal(err)
	}
	writeFile(t, filepath.Join(e.repo, "a", "one.txt"), "packet\n")
	live, err := checkout.SnapshotWorkingTree(context.Background(), m.Repo, m.Pin.Head)
	if err != nil {
		t.Fatal(err)
	}
	if idx, err := checkout.IndexTree(context.Background(), m.Repo); err != nil || idx == live {
		t.Fatalf("index tree %s equals live tree %s; the dirty path is not discriminating (err %v)", idx, live, err)
	}
	indexBefore := readIndexBytes(t, e.repo)
	recs := []landedRecord{{
		Status: "pending", TargetRef: "HEAD", OldOID: m.BaseCommit, TreeOID: live,
		DirtyDelta: true, LandedAt: "2026-01-01T00:00:00Z",
		PendingPackets: []pendingPacket{{PacketID: "p1", CallPath: "main/implement-p1", HerderRunID: "herder-p1"}},
	}}
	data, err := json.MarshalIndent(recs, "", "  ")
	if err != nil {
		t.Fatal(err)
	}
	mustWrite(t, filepath.Join(runDir, "landed.json"), append(data, '\n'))
	out, err := reconcilePending(context.Background(), m, runDir, recs, false, &strings.Builder{})
	if err != nil {
		t.Fatalf("reconcilePending: %v", err)
	}
	if len(out) != 1 || out[0].Status != "landed" || out[0].PacketID != "p1" {
		t.Errorf("reconciled records = %+v, want one landed p1", out)
	}
	if got := readIndexBytes(t, e.repo); got != indexBefore {
		t.Error("reconcilePending rewrote the index")
	}
}

// gitTry runs git and returns its output plus the raw error, for the
// assertions that expect a git command to fail.
func gitTry(t *testing.T, dir string, args ...string) (string, error) {
	t.Helper()
	cmd := exec.Command("git", append([]string{"-C", dir}, args...)...)
	cmd.Env = gitEnv(t.TempDir())
	out, err := cmd.CombinedOutput()
	return string(out), err
}

// readFileString reads path as a string.
func readFileString(t *testing.T, path string) string {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return string(data)
}

// readIndexBytes returns the repo index file's exact bytes.
func readIndexBytes(t *testing.T, repo string) string {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(repo, ".git", "index"))
	if err != nil {
		t.Fatal(err)
	}
	return string(data)
}
