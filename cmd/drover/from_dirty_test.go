package main

import (
	"context"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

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
	// The snapshot pack is beside the run, private to its owner — it holds the
	// user's uncommitted work — and no ref points at the snapshot.
	fi, err := os.Stat(filepath.Join(runDir, "snapshot.pack"))
	if err != nil {
		t.Fatalf("snapshot.pack missing: %v", err)
	}
	if perm := fi.Mode().Perm() & 0o077; perm != 0 {
		t.Errorf("snapshot.pack mode = %v, want no group or other access (perm & 0o077 = %o)", fi.Mode().Perm(), perm)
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

	// `git gc --prune=now` takes the unreferenced snapshot commit once no
	// worktree holds it; the gc helper asserts the commit is really gone
	// BEFORE resume runs, so a resume that later finds it has proved it
	// restored it from the run's own pack.
	gcPrunesSnapshot(t, e.repo, snap)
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
	gcPrunesSnapshot(t, e.repo, snap)
	treeBefore, err := checkout.IndexTree(context.Background(), e.repo)
	if err != nil {
		t.Fatal(err)
	}
	indexBefore, mtimeBefore := readIndexBytes(t, e.repo), indexMtime(t, e.repo)
	// A --dry-run plans the landing without touching the checkout at all.
	if _, stderr, code := e.run("land", runID, "--dry-run"); code != 0 {
		t.Fatalf("land --dry-run exit %d\n%s", code, stderr)
	}
	if got := readIndexBytes(t, e.repo); got != indexBefore {
		t.Error("land --dry-run rewrote .git/index bytes")
	}
	if got := indexMtime(t, e.repo); !got.Equal(mtimeBefore) {
		t.Errorf("land --dry-run changed .git/index mtime: %v -> %v", mtimeBefore, got)
	}
	_, stderr, code = e.run("land", runID)
	if code != 0 {
		t.Fatalf("land exit %d\n%s", code, stderr)
	}
	if got := readIndexBytes(t, e.repo); got != indexBefore {
		t.Error("land rewrote the index")
	}
	if got := indexMtime(t, e.repo); !got.Equal(mtimeBefore) {
		t.Errorf("land changed .git/index mtime: %v -> %v", mtimeBefore, got)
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

// TestFromDirtyGitignoreChangeLandsClean: a dirty-base packet that moves
// .gitignore so an existing untracked file becomes ignored still lands and
// finalizes landed.json. A whole-tree re-snapshot as the postcondition would
// run `git add -A` under the packet's new .gitignore, reclassify the user's
// untracked file and fail a landing that applied its delta perfectly.
func TestFromDirtyGitignoreChangeLandsClean(t *testing.T) {
	t.Parallel()

	e := newCLIEnv(t, herdertest.Scenario{Rules: []herdertest.Rule{
		{Cmd: "dispatch", CreateRun: true, SetState: "finished",
			WorktreeEdits: []herdertest.FileEdit{
				{Path: ".gitignore", Content: "untracked.txt\n"},
				{Path: "a/one.txt", Content: "packet\n"},
			}},
		{Cmd: "wait"},
		{Cmd: "verify"},
	}})
	// makeDirty leaves untracked.txt in the checkout: the packet's .gitignore
	// starts excluding it, while the snapshot tree already carries it.
	makeDirty(t, e)
	script := e.writeScript("impl.star", `def main():
    return implement("edit a", model="m", paths=["a", ".gitignore"], checks=["test -f a/one.txt"], label="p1")
`)
	if _, stderr, code := e.run("run", script, "--repo", e.repo, "--route", "m=vibe:v1", "--from-dirty"); code != 0 {
		t.Fatalf("run --from-dirty exit %d\n%s", code, stderr)
	}
	runID := e.runs()[0]
	_, stderr, code := e.run("land", runID)
	if code != 0 {
		t.Fatalf("land exit %d\n%s", code, stderr)
	}
	recs := readLandedFile(t, e, runID)
	if len(recs) != 1 || recs[0].Status != "landed" {
		t.Errorf("landed.json = %+v, want one landed packet", recs)
	}
	if got := readFileString(t, filepath.Join(e.repo, "untracked.txt")); got != "untracked\n" {
		t.Errorf("untracked.txt = %q, want the user's file untouched", got)
	}
	if got := readFileString(t, filepath.Join(e.repo, "a", "one.txt")); got != "packet\n" {
		t.Errorf("a/one.txt = %q, want the packet's content", got)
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
	objectsBefore := countObjects(t, e.repo)
	if _, stderr, code := e.run("run", script, "--repo", e.repo, "--route", "m=vibe:v1", "--from-dirty"); code != 0 {
		t.Fatalf("run --from-dirty exit %d\n%s", code, stderr)
	}
	// Only the herder worktree's own objects may appear: the clean snapshot
	// writes no commit, tree or blob of its own.
	if after := countObjects(t, e.repo); after != objectsBefore {
		t.Errorf("clean --from-dirty changed the object count: %d -> %d", objectsBefore, after)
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

// composedTree builds the composed tree a landing records from the snapshot
// tree plus the packet's own entries, through a scratch index. It is the
// test's independent oracle for the expected landing result: it never reads
// the applied checkout, so a landing that applied the wrong content cannot
// agree with itself.
func composedTree(t *testing.T, repo, snap string, entries map[string]string) string {
	t.Helper()
	scratch := filepath.Join(t.TempDir(), "index")
	env := append(gitEnv(t.TempDir()), "GIT_INDEX_FILE="+scratch)
	run := func(args ...string) string {
		t.Helper()
		cmd := exec.Command("git", append([]string{"-C", repo}, args...)...)
		cmd.Env = env
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
		return string(out)
	}
	run("read-tree", snap)
	for p, content := range entries {
		blob := filepath.Join(t.TempDir(), "blob")
		mustWrite(t, blob, []byte(content))
		oid := strings.TrimSpace(run("hash-object", "-w", blob))
		run("update-index", "--add", "--cacheinfo", "100644,"+oid+","+p)
	}
	return strings.TrimSpace(run("write-tree"))
}

// TestFromDirtyReconcilePending: a crashed dirty landing (a pending record with
// dirty_delta) reconciles when the checkout carries the recorded delta, without
// touching the index — a check matching only the index tree would drop it,
// because the delta never stages anything. The expected tree comes from the
// packet's own delta, never from re-snapshotting the applied checkout.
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
	composed := composedTree(t, e.repo, m.BaseCommit, map[string]string{"a/one.txt": "packet\n"})
	if idx, err := checkout.IndexTree(context.Background(), m.Repo); err != nil || idx == composed {
		t.Fatalf("index tree %s equals the composed tree %s; the dirty path is not discriminating (err %v)", idx, composed, err)
	}
	indexBefore := readIndexBytes(t, e.repo)
	recs := []landedRecord{{
		Status: "pending", TargetRef: "HEAD", OldOID: m.BaseCommit, TreeOID: composed,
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

// TestFromDirtyReconcilePendingStaleDropped is the C1/C2/C3 regression: a
// pending dirty record left behind by a crash BEFORE the landing mutated
// anything — the checkout is still exactly its pin, and still the snapshot tree
// the delta starts from — is stale and must be dropped cleanly, freeing the run
// to land. The comparison it depends on is between two OIDs of the same kind:
// SnapshotWorkingTree returns a TREE, while the record carries the snapshot
// COMMIT, so a comparison that never resolves `snapshot^{tree}` reads a
// perfectly untouched checkout as partially applied and fails closed forever.
func TestFromDirtyReconcilePendingStaleDropped(t *testing.T) {
	t.Parallel()

	e := newCLIEnv(t, fromDirtyRules())
	makeDirty(t, e)
	script := e.writeScript("impl.star", fromDirtyImplementScript)
	if _, stderr, code := e.run("run", script, "--repo", e.repo, "--route", "m=vibe:v1", "--from-dirty"); code != 0 {
		t.Fatalf("run --from-dirty exit %d\n%s", code, stderr)
	}
	runDir := e.runDir()
	runID := e.runs()[0]
	m, err := readMeta(runDir)
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	if err := ensureSnapshotCommit(ctx, m, runDir); err != nil {
		t.Fatal(err)
	}
	// The composed tree the crashed landing never got to apply. The pack
	// beside the run holds it, exactly as a crash between the pack write and
	// the first mutation leaves it.
	composed := composedTree(t, e.repo, m.BaseCommit, map[string]string{"a/one.txt": "packet\n"})
	planned, err := checkout.CommitTreeDeterministic(ctx, e.repo, composed, []string{m.BaseCommit}, "drover: land tmp p1")
	if err != nil {
		t.Fatal(err)
	}
	if err := writePendingLandPack(ctx, m.Repo, runDir, m.BaseCommit, planned); err != nil {
		t.Fatal(err)
	}
	recs := []landedRecord{{
		Status: "pending", TargetRef: "HEAD", OldOID: m.BaseCommit, PlannedCommit: planned, TreeOID: composed,
		DirtyDelta: true, LandedAt: "2026-01-01T00:00:00Z",
		PendingPackets: []pendingPacket{{PacketID: "p1", CallPath: "main/implement-p1", HerderRunID: "herder-p1"}},
	}}
	if err := writeLanded(runDir, recs); err != nil {
		t.Fatal(err)
	}
	// The checkout is untouched, so its working tree IS the snapshot tree the
	// delta starts from: the one state in which dropping the record is safe.
	out, err := reconcilePending(ctx, m, runDir, recs, false, &strings.Builder{})
	if err != nil {
		t.Fatalf("reconcilePending refused an untouched checkout: %v", err)
	}
	if len(out) != 0 {
		t.Errorf("reconciled records = %+v, want the stale pending record dropped", out)
	}
	if got := readLandedFile(t, e, runID); len(got) != 0 {
		t.Errorf("landed.json = %+v, want it emptied of the dropped record", got)
	}
	if _, err := os.Stat(pendingLandPackPath(runDir)); !os.IsNotExist(err) {
		t.Errorf("pending-land.pack kept after the stale record was dropped: %v", err)
	}
	// The dropped record leaves nothing behind: the run lands normally.
	if _, stderr, code := e.run("land", runID); code != 0 {
		t.Fatalf("land after the stale record was dropped exit %d\n%s", code, stderr)
	}
	if got := readFileString(t, filepath.Join(e.repo, "a", "one.txt")); got != "packet\n" {
		t.Errorf("a/one.txt = %q, want the packet's content", got)
	}
}

// TestFromDirtyReconcilePendingPartialLanding: a crash between the individual
// writes of a dirty delta leaves a checkout that matches neither the snapshot
// the delta started from nor the composed tree. Reconcile must fail closed:
// the packet is not reported landed and neither the pending record in
// landed.json nor the composed tree's pending-land.pack is dropped, so an
// operator still has both the record and the tree to restore against.
func TestFromDirtyReconcilePendingPartialLanding(t *testing.T) {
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
	ctx := context.Background()
	if err := ensureSnapshotCommit(ctx, m, runDir); err != nil {
		t.Fatal(err)
	}
	// The landing's delta touches two files; only a/one.txt reached the disk
	// before the crash, so a/two.txt is missing from a checkout that also
	// stopped being the snapshot.
	composed := composedTree(t, e.repo, m.BaseCommit, map[string]string{
		"a/one.txt": "packet\n",
		"a/two.txt": "packet\n",
	})
	planned, err := checkout.CommitTreeDeterministic(ctx, e.repo, composed, []string{m.BaseCommit}, "drover: land tmp p1")
	if err != nil {
		t.Fatal(err)
	}
	if err := writePendingLandPack(ctx, m.Repo, runDir, m.BaseCommit, planned); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(e.repo, "a"), 0o755); err != nil {
		t.Fatal(err)
	}
	writeFile(t, filepath.Join(e.repo, "a", "one.txt"), "packet\n")
	recs := []landedRecord{{
		Status: "pending", TargetRef: "HEAD", OldOID: m.BaseCommit, PlannedCommit: planned, TreeOID: composed,
		DirtyDelta: true, LandedAt: "2026-01-01T00:00:00Z",
		PendingPackets: []pendingPacket{{PacketID: "p1", CallPath: "main/implement-p1", HerderRunID: "herder-p1"}},
	}}
	if err := writeLanded(runDir, recs); err != nil {
		t.Fatal(err)
	}
	landedBefore := readFileString(t, filepath.Join(runDir, "landed.json"))
	if _, err := reconcilePending(ctx, m, runDir, recs, false, &strings.Builder{}); err == nil {
		t.Fatal("reconcilePending accepted a partially applied dirty landing")
	} else if !strings.Contains(err.Error(), "partially applied") {
		t.Errorf("error = %q, want it to name the partial landing", err)
	}
	if got := readFileString(t, filepath.Join(runDir, "landed.json")); got != landedBefore {
		t.Errorf("landed.json was rewritten:\n%s\nwant:\n%s", got, landedBefore)
	}
	if _, err := os.Stat(pendingLandPackPath(runDir)); err != nil {
		t.Errorf("pending-land.pack was dropped by the refused reconciliation: %v", err)
	}
}

// TestFromDirtyReconcilePendingAfterGC: the composed commit of a dirty landing
// is unreferenced, so a `git gc --prune=now` after the crash takes its tree
// with it. The pending pack the landing wrote beside the run restores it, and
// the crashed landing reconciles instead of being dropped as stale.
func TestFromDirtyReconcilePendingAfterGC(t *testing.T) {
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
	ctx := context.Background()
	if err := ensureSnapshotCommit(ctx, m, runDir); err != nil {
		t.Fatal(err)
	}
	// The composed commit the crashed landing had recorded: the packet's delta
	// on top of the snapshot, and the pack that keeps it from the gc.
	composed := composedTree(t, e.repo, m.BaseCommit, map[string]string{"a/one.txt": "packet\n"})
	planned, err := checkout.CommitTreeDeterministic(ctx, e.repo, composed, []string{m.BaseCommit}, "drover: land tmp p1")
	if err != nil {
		t.Fatal(err)
	}
	if err := writePendingLandPack(ctx, m.Repo, runDir, m.BaseCommit, planned); err != nil {
		t.Fatal(err)
	}
	if fi, err := os.Stat(pendingLandPackPath(runDir)); err != nil {
		t.Fatalf("pending-land.pack missing: %v", err)
	} else if fi.Mode().Perm()&0o077 != 0 {
		t.Errorf("pending-land.pack mode = %v, want no group or other access", fi.Mode().Perm())
	}
	// The landing applied its delta to the working tree before it crashed.
	if err := checkout.MaterializeDirtyDelta(ctx, e.repo, m.BaseCommit, composed); err != nil {
		t.Fatal(err)
	}
	gcPrunesSnapshot(t, e.repo, m.BaseCommit)
	if _, err := gitTry(t, e.repo, "cat-file", "-e", planned+"^{commit}"); err == nil {
		t.Fatal("git gc kept the composed commit; the pack restore is not exercised")
	}
	// land restores the run's snapshot commit first, as every entrypoint does.
	if err := ensureSnapshotCommit(ctx, m, runDir); err != nil {
		t.Fatal(err)
	}
	recs := []landedRecord{{
		Status: "pending", TargetRef: "HEAD", OldOID: m.BaseCommit, PlannedCommit: planned, TreeOID: composed,
		DirtyDelta: true, LandedAt: "2026-01-01T00:00:00Z",
		PendingPackets: []pendingPacket{{PacketID: "p1", CallPath: "main/implement-p1", HerderRunID: "herder-p1"}},
	}}
	if err := writeLanded(runDir, recs); err != nil {
		t.Fatal(err)
	}
	out, err := reconcilePending(ctx, m, runDir, recs, false, &strings.Builder{})
	if err != nil {
		t.Fatalf("reconcilePending: %v", err)
	}
	if len(out) != 1 || out[0].Status != "landed" || out[0].PacketID != "p1" {
		t.Errorf("reconciled records = %+v, want one landed p1", out)
	}
	if _, err := os.Stat(pendingLandPackPath(runDir)); !os.IsNotExist(err) {
		t.Errorf("pending-land.pack kept after reconciliation: %v", err)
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

// indexMtime returns the repo index file's modification time: a write-tree
// against the live index refreshes its cache-tree extension, moving mtime even
// when the bytes happen to come out the same.
func indexMtime(t *testing.T, repo string) time.Time {
	t.Helper()
	st, err := os.Stat(filepath.Join(repo, ".git", "index"))
	if err != nil {
		t.Fatal(err)
	}
	return st.ModTime()
}

// gcPrunesSnapshot runs `git gc --prune=now` in repo and fails unless the
// snapshot commit is really unreachable afterwards: a test that then finds the
// commit back has proved a restore, never an intact loose object.
//
// A registered worktree whose HEAD is the snapshot pins it alive, so the
// worktree registrations are set aside for the gc and put back after: this is
// the state of a repo where herder has cleaned up after its run, while the
// worktree directories stay on disk for `drover land`'s packet preflight.
func gcPrunesSnapshot(t *testing.T, repo, snap string) {
	t.Helper()
	registrations := filepath.Join(repo, ".git", "worktrees")
	hidden := filepath.Join(repo, ".git", "worktrees.away")
	moved := false
	if _, err := os.Stat(registrations); err == nil {
		if err := os.Rename(registrations, hidden); err != nil {
			t.Fatal(err)
		}
		moved = true
	}
	git(t, repo, "gc", "--prune=now", "--quiet")
	if moved {
		if err := os.Rename(hidden, registrations); err != nil {
			t.Fatal(err)
		}
	}
	if out, err := gitTry(t, repo, "cat-file", "-e", snap+"^{commit}"); err == nil {
		t.Fatalf("git gc --prune=now kept the snapshot commit (cat-file says %q)", out)
	}
}

// TestFromDirtyDiffAfterGCRedReadOnly is the C17 regression: `drover logs
// --diff` and the web diff view read a snapshot commit `git gc --prune=now`
// took straight from the run's pack, through a scratch object directory, so
// the repository's own object database gains nothing — the inspection stays
// read-only.
func TestFromDirtyDiffAfterGCReadOnly(t *testing.T) {
	t.Parallel()

	// The packet edits a TRACKED file, so the tracked diff is non-empty and
	// really reads the snapshot commit the gc took.
	e := newCLIEnv(t, herdertest.Scenario{Rules: []herdertest.Rule{
		{Cmd: "dispatch", CreateRun: true, SetState: "finished",
			WorktreeEdits: []herdertest.FileEdit{{Path: "file.txt", Content: "packet edit\n"}}},
		{Cmd: "wait"},
		{Cmd: "verify"},
	}})
	makeDirty(t, e)
	script := e.writeScript("impl.star", `def main():
    return implement("edit file", model="m", paths=["file.txt"], checks=["test -f file.txt"], label="p1")
`)
	if _, stderr, code := e.run("run", script, "--repo", e.repo, "--route", "m=vibe:v1", "--from-dirty"); code != 0 {
		t.Fatalf("run --from-dirty exit %d\n%s", code, stderr)
	}
	runID := e.runs()[0]
	runDir := e.runDir()
	m, err := readMeta(runDir)
	if err != nil {
		t.Fatal(err)
	}
	snap := m.BaseCommit
	if snap == "" || snap == m.Pin.Head {
		t.Fatalf("base_commit = %q, want a snapshot commit", snap)
	}
	gcPrunesSnapshot(t, e.repo, snap)
	objectsBefore := countObjects(t, e.repo)

	stdout, stderr, code := e.run("logs", runID, "--call", "p1", "--diff")
	if code != 0 {
		t.Fatalf("logs --diff exit %d\n%s", code, stderr)
	}
	if !strings.Contains(stdout, "+packet edit") {
		t.Errorf("logs --diff stdout missing the packet delta:\n%s", stdout)
	}
	srv := webTestServer(t, e)
	if code, _, body := webGet(t, srv, "/api/runs/"+runID+"/calls/main%2Fimplement0/diff"); code != 200 {
		t.Fatalf("web diff: status %d\n%s", code, body)
	} else {
		var d diffResponse
		if err := json.Unmarshal(body, &d); err != nil {
			t.Fatalf("decode: %v\n%s", err, body)
		}
		if d.BaseHead != snap {
			t.Errorf("base_head = %q, want the snapshot commit %s", d.BaseHead, snap)
		}
		if !strings.Contains(d.TrackedDiff, "+packet edit") {
			t.Errorf("tracked_diff missing the packet delta:\n%s", d.TrackedDiff)
		}
	}
	if after := countObjects(t, e.repo); after != objectsBefore {
		t.Errorf("read-only diff views wrote %d object(s) into .git/objects", after-objectsBefore)
	}
	if _, err := gitTry(t, e.repo, "cat-file", "-e", snap+"^{commit}"); err == nil {
		t.Error("a read-only diff view restored the snapshot commit into .git/objects")
	}
}

// countObjects counts the repository's loose objects plus packfiles: the
// oracle for "this command wrote no object".
func countObjects(t *testing.T, repo string) int {
	t.Helper()
	ents, err := os.ReadDir(filepath.Join(repo, ".git", "objects"))
	if err != nil {
		t.Fatal(err)
	}
	n := 0
	for _, ent := range ents {
		if !ent.IsDir() || len(ent.Name()) != 2 {
			continue
		}
		objs, err := os.ReadDir(filepath.Join(repo, ".git", "objects", ent.Name()))
		if err != nil {
			t.Fatal(err)
		}
		n += len(objs)
	}
	packs, err := os.ReadDir(filepath.Join(repo, ".git", "objects", "pack"))
	if err != nil && !os.IsNotExist(err) {
		t.Fatal(err)
	}
	for _, ent := range packs {
		if strings.HasSuffix(ent.Name(), ".pack") {
			n++
		}
	}
	return n
}

// TestFromDirtyLandRefusesUntrackedModeDrift: the run's pin hashes an untracked
// file's content but not its mode, so flipping an untracked file's exec bit
// after the run would slip past the pin. The landing re-snapshots the whole
// working tree and refuses when it no longer equals the snapshot tree.
func TestFromDirtyLandRefusesUntrackedModeDrift(t *testing.T) {
	t.Parallel()

	e := newCLIEnv(t, fromDirtyRules())
	makeDirty(t, e)
	script := e.writeScript("impl.star", fromDirtyImplementScript)
	if _, stderr, code := e.run("run", script, "--repo", e.repo, "--route", "m=vibe:v1", "--from-dirty"); code != 0 {
		t.Fatalf("run --from-dirty exit %d\n%s", code, stderr)
	}
	untracked := filepath.Join(e.repo, "untracked.txt")
	if err := os.Chmod(untracked, 0o755); err != nil {
		t.Fatal(err)
	}
	_, stderr, code := e.run("land", e.runs()[0])
	if code != 1 || !strings.Contains(stderr, "checkout changed") {
		t.Fatalf("land exit %d stderr %q, want exit 1 naming the changed checkout", code, stderr)
	}
	if _, err := os.Stat(filepath.Join(e.repo, "a", "one.txt")); !os.IsNotExist(err) {
		t.Errorf("refused landing wrote a/one.txt: %v", err)
	}
}
