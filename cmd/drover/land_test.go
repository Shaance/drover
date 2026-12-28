package main

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/Shaance/drover/internal/checkout"
	"github.com/Shaance/drover/internal/herdertest"
)

func writeFile(t *testing.T, path, content string) {
	t.Helper()
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
}

// fakePacket is one fabricated direct call: a setup that mutates its
// worktree, the check commands its receipt claims passed, and its herder run
// ref.
type fakePacket struct {
	id     string
	setup  func(t *testing.T, wt string)
	checks []string
	runRef string
}

// fabricateLandRun writes a run directory with meta.json and a journal of
// passing direct calls whose worktrees are real linked worktrees of e.repo
// holding the packets' uncommitted changes. It returns the run dir, the base
// SHA and each packet's worktree path.
func fabricateLandRun(t *testing.T, e *cliEnv, runID string, packets []fakePacket) (runDir, base string, wts map[string]string) {
	t.Helper()
	base = strings.TrimSpace(git(t, e.repo, "rev-parse", "HEAD"))
	runDir = runDirPath(e.stateDir, runID)
	if err := os.MkdirAll(runDir, 0o755); err != nil {
		t.Fatal(err)
	}
	m := &meta{RunID: runID, Repo: e.repo, Pin: checkout.Pin{Head: base, Changes: "fab"}, HerderBin: e.stubBin,
		HerderStateDir: e.herderDir, Deadline: "30m0s", VerifyDeadline: "10m0s", Cap: 4, MaxCalls: 200, Status: "finished"}
	if err := writeMeta(runDir, m); err != nil {
		t.Fatal(err)
	}
	wts = map[string]string{}
	var journal strings.Builder
	now := time.Now().UTC().Format(time.RFC3339Nano)
	for i, p := range packets {
		wt := filepath.Join(t.TempDir(), "wt")
		git(t, e.repo, "worktree", "add", "--detach", wt, base)
		p.setup(t, wt)
		wts[p.id] = wt
		files, err := checkout.LandChangedFiles(context.Background(), wt, base)
		if err != nil {
			t.Fatal(err)
		}
		key, path := fmt.Sprintf("k%d", i), "main/implement-"+p.id
		runRef := p.runRef
		if runRef == "" {
			runRef = "herder-" + p.id
		}
		fmt.Fprintf(&journal, `{"type":"dispatch","time":%q,"key":%q,"path":%q,"attempt":1,"label":%q,"kind":"direct"}`+"\n", now, key, path, p.id)
		var checks []map[string]any
		for _, c := range p.checks {
			checks = append(checks, map[string]any{"cmd": c, "exit_code": 0, "passed": true})
		}
		settle := map[string]any{"type": "settle", "time": now, "key": key, "path": path, "attempt": 1,
			"status": "ok", "run_ref": runRef, "worktree": wt,
			"verify": map[string]any{"verdict": "pass", "scope_ok": true, "checks": checks, "changed_files": files}}
		data, err := json.Marshal(settle)
		if err != nil {
			t.Fatal(err)
		}
		journal.Write(data)
		journal.WriteByte('\n')
	}
	if err := os.WriteFile(filepath.Join(runDir, "journal.jsonl"), []byte(journal.String()), 0o644); err != nil {
		t.Fatal(err)
	}
	return runDir, base, wts
}

// landTwoPacketEnv builds an env whose run has two disjoint packets: alpha
// modifies file.txt and adds alpha.txt; beta deletes deleteme.txt and adds an
// executable, a symlink and a binary file.
func landTwoPacketEnv(t *testing.T, runID string) (*cliEnv, string, map[string]string) {
	t.Helper()
	e := newCLIEnv(t, herdertest.Scenario{})
	writeFile(t, filepath.Join(e.repo, "deleteme.txt"), "bye\n")
	git(t, e.repo, "add", "deleteme.txt")
	git(t, e.repo, "-c", "user.email=t@e", "-c", "user.name=t", "commit", "-q", "-m", "add deleteme")
	packets := []fakePacket{
		{id: "alpha", checks: []string{"test -f alpha.txt", "grep -q alpha file.txt"}, setup: func(t *testing.T, wt string) {
			writeFile(t, filepath.Join(wt, "file.txt"), "alpha\n")
			writeFile(t, filepath.Join(wt, "alpha.txt"), "A\n")
		}},
		{id: "beta", checks: []string{"test -x run.sh", "test -L link"}, setup: func(t *testing.T, wt string) {
			if err := os.Remove(filepath.Join(wt, "deleteme.txt")); err != nil {
				t.Fatal(err)
			}
			writeFile(t, filepath.Join(wt, "run.sh"), "#!/bin/sh\n")
			if err := os.Chmod(filepath.Join(wt, "run.sh"), 0o755); err != nil {
				t.Fatal(err)
			}
			if err := os.Symlink("run.sh", filepath.Join(wt, "link")); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(wt, "bin.dat"), []byte{0x00, 0xff, 0x42}, 0o644); err != nil {
				t.Fatal(err)
			}
		}},
	}
	runDir, base, wts := fabricateLandRun(t, e, runID, packets)
	_ = runDir
	return e, base, wts
}

func readLandedFile(t *testing.T, e *cliEnv, runID string) []landedRecord {
	t.Helper()
	recs, err := readLanded(runDirPath(e.stateDir, runID))
	if err != nil {
		t.Fatal(err)
	}
	return recs
}

// TestLandModes: two disjoint packets land with full file fidelity in all
// three modes — default stages uncommitted, --commit creates one bisectable
// commit per packet, --squash creates one combined commit.
func TestLandModes(t *testing.T) {
	t.Run("uncommitted", func(t *testing.T) {
		e, base, _ := landTwoPacketEnv(t, "land-uncommitted")
		stdout, stderr, code := e.run("land", "land-uncommitted")
		if code != 0 {
			t.Fatalf("land exit %d\n%s\n%s", code, stdout, stderr)
		}
		if got := strings.TrimSpace(git(t, e.repo, "rev-parse", "HEAD")); got != base {
			t.Errorf("HEAD moved in uncommitted mode: %s", got)
		}
		status := git(t, e.repo, "status", "--porcelain")
		for _, want := range []string{"M  file.txt", "A  alpha.txt", "D  deleteme.txt", "A  run.sh", "A  link", "A  bin.dat"} {
			if !strings.Contains(status, want) {
				t.Errorf("status missing %q:\n%s", want, status)
			}
		}
		if got := git(t, e.repo, "cat-file", "blob", ":file.txt"); got != "alpha\n" {
			t.Errorf("staged file.txt = %q", got)
		}
		if fi, err := os.Stat(filepath.Join(e.repo, "run.sh")); err != nil || fi.Mode()&0o111 == 0 {
			t.Errorf("run.sh not executable: %v %v", fi, err)
		}
		if target, err := os.Readlink(filepath.Join(e.repo, "link")); err != nil || target != "run.sh" {
			t.Errorf("link = %q, %v", target, err)
		}
		if data, err := os.ReadFile(filepath.Join(e.repo, "bin.dat")); err != nil || len(data) != 3 || data[1] != 0xff {
			t.Errorf("bin.dat = %v, %v", data, err)
		}
		recs := readLandedFile(t, e, "land-uncommitted")
		if len(recs) != 2 || recs[0].PacketID != "alpha" || recs[1].PacketID != "beta" {
			t.Errorf("landed.json = %+v", recs)
		}
		if recs[0].Commit != "" {
			t.Errorf("uncommitted landing recorded commit %q", recs[0].Commit)
		}
	})
	t.Run("commit", func(t *testing.T) {
		e, base, _ := landTwoPacketEnv(t, "land-commit")
		_, stderr, code := e.run("land", "land-commit", "--commit")
		if code != 0 {
			t.Fatalf("land --commit exit %d\n%s", code, stderr)
		}
		log := git(t, e.repo, "log", "--format=%s", "-3")
		if !strings.Contains(log, "drover: land beta (run land-commit)") || !strings.Contains(log, "drover: land alpha (run land-commit)") {
			t.Errorf("log missing land commits:\n%s", log)
		}
		// Two bisectable commits chained onto the base.
		head := strings.TrimSpace(git(t, e.repo, "rev-parse", "HEAD"))
		if got := strings.TrimSpace(git(t, e.repo, "rev-parse", "HEAD~2")); got != base {
			t.Errorf("HEAD~2 = %s, want base %s", got, base)
		}
		recs := readLandedFile(t, e, "land-commit")
		if len(recs) != 2 || recs[0].Commit == "" || recs[1].Commit != head {
			t.Errorf("landed.json commits = %+v, head %s", recs, head)
		}
		if got := git(t, e.repo, "status", "--porcelain"); got != "" {
			t.Errorf("dirty after --commit: %q", got)
		}
	})
	t.Run("squash", func(t *testing.T) {
		e, base, _ := landTwoPacketEnv(t, "land-squash")
		_, stderr, code := e.run("land", "land-squash", "--squash")
		if code != 0 {
			t.Fatalf("land --squash exit %d\n%s", code, stderr)
		}
		if got := strings.TrimSpace(git(t, e.repo, "rev-parse", "HEAD~1")); got != base {
			t.Errorf("HEAD~1 = %s, want base %s (one squash commit)", got, base)
		}
		if log := git(t, e.repo, "log", "--format=%s", "-1"); !strings.Contains(log, "squash of 2 packets") {
			t.Errorf("squash message = %q", log)
		}
		recs := readLandedFile(t, e, "land-squash")
		if len(recs) != 2 || recs[0].Commit != recs[1].Commit || recs[0].Commit == "" {
			t.Errorf("squash landed.json = %+v", recs)
		}
	})
}

// TestLandConflictAtomic: a packet conflicting with a drifted target refuses
// with exit 1 and leaves the target checkout, HEAD and refs untouched; --clean
// never runs on a failed landing.
func TestLandConflictAtomic(t *testing.T) {
	e := newCLIEnv(t, herdertest.Scenario{})
	packets := []fakePacket{{id: "alpha", checks: []string{"true"}, setup: func(t *testing.T, wt string) {
		writeFile(t, filepath.Join(wt, "file.txt"), "alpha\n")
	}}}
	runDir, base, _ := fabricateLandRun(t, e, "land-conflict", packets)
	_ = runDir
	// Drift the target with a conflicting edit (fast-forward ancestry).
	writeFile(t, filepath.Join(e.repo, "file.txt"), "target\n")
	git(t, e.repo, "add", "file.txt")
	git(t, e.repo, "-c", "user.email=t@e", "-c", "user.name=t", "commit", "-q", "-m", "drift")
	target := strings.TrimSpace(git(t, e.repo, "rev-parse", "HEAD"))
	if target == base {
		t.Fatal("drift commit did not move HEAD")
	}
	_, stderr, code := e.run("land", "land-conflict", "--clean")
	if code != 1 || !strings.Contains(stderr, "conflicts") {
		t.Fatalf("exit %d stderr %q, want exit 1 naming the conflict", code, stderr)
	}
	if got := strings.TrimSpace(git(t, e.repo, "rev-parse", "HEAD")); got != target {
		t.Errorf("HEAD moved: %s, want %s", got, target)
	}
	if data, _ := os.ReadFile(filepath.Join(e.repo, "file.txt")); string(data) != "target\n" {
		t.Errorf("file.txt = %q, want target content", data)
	}
	if got := git(t, e.repo, "status", "--porcelain"); got != "" {
		t.Errorf("checkout dirty after refused landing: %q", got)
	}
	if _, err := os.Stat(landedPath(runDirPath(e.stateDir, "land-conflict"))); !os.IsNotExist(err) {
		t.Errorf("landed.json written on refused landing: %v", err)
	}
	if n := e.logCount("clean"); n != 0 {
		t.Errorf("herder clean ran %d times on a failed landing", n)
	}
}

// TestLandTamperGuard: changing a packet worktree after its verify receipt
// (here: an extra untracked file, which changes the verified file set)
// refuses the landing before the target is touched.
func TestLandTamperGuard(t *testing.T) {
	e := newCLIEnv(t, herdertest.Scenario{})
	var wtAlpha string
	packets := []fakePacket{{id: "alpha", checks: []string{"true"}, setup: func(t *testing.T, wt string) {
		wtAlpha = wt
		writeFile(t, filepath.Join(wt, "file.txt"), "alpha\n")
	}}}
	_, base, _ := fabricateLandRun(t, e, "land-tamper", packets)
	writeFile(t, filepath.Join(wtAlpha, "evil.txt"), "tampered\n")
	_, stderr, code := e.run("land", "land-tamper")
	if code != 1 || !strings.Contains(stderr, "edited after herder verify") {
		t.Fatalf("exit %d stderr %q, want exit 1 naming the tamper", code, stderr)
	}
	if got := strings.TrimSpace(git(t, e.repo, "rev-parse", "HEAD")); got != base {
		t.Errorf("HEAD moved: %s", got)
	}
	if got := git(t, e.repo, "status", "--porcelain"); got != "" {
		t.Errorf("checkout dirty: %q", got)
	}
}

// TestLandOverlapGuard: two passing packets touching the same file are
// refused without --packet and land when one is picked.
func TestLandOverlapGuard(t *testing.T) {
	e := newCLIEnv(t, herdertest.Scenario{})
	packets := []fakePacket{
		{id: "alpha", checks: []string{"true"}, setup: func(t *testing.T, wt string) {
			writeFile(t, filepath.Join(wt, "file.txt"), "alpha\n")
		}},
		{id: "beta", checks: []string{"true"}, setup: func(t *testing.T, wt string) {
			writeFile(t, filepath.Join(wt, "file.txt"), "beta\n")
		}},
	}
	_, base, _ := fabricateLandRun(t, e, "land-overlap", packets)
	_, stderr, code := e.run("land", "land-overlap")
	if code != 1 || !strings.Contains(stderr, "alpha") || !strings.Contains(stderr, "beta") || !strings.Contains(stderr, "file.txt") {
		t.Fatalf("exit %d stderr %q, want exit 1 naming both packets and the file", code, stderr)
	}
	if got := strings.TrimSpace(git(t, e.repo, "rev-parse", "HEAD")); got != base {
		t.Errorf("HEAD moved on refused overlap: %s", got)
	}
	_, stderr, code = e.run("land", "land-overlap", "--packet", "alpha")
	if code != 0 {
		t.Fatalf("land --packet alpha exit %d\n%s", code, stderr)
	}
	if data, _ := os.ReadFile(filepath.Join(e.repo, "file.txt")); string(data) != "alpha\n" {
		t.Errorf("file.txt = %q, want alpha content", data)
	}
}

// TestLandCombinedVerifyFail: two packets whose checks pass individually but
// fail on the composed result abort with exit 1 before the target moves, and
// --clean never runs.
func TestLandCombinedVerifyFail(t *testing.T) {
	e := newCLIEnv(t, herdertest.Scenario{})
	packets := []fakePacket{
		{id: "alpha", checks: []string{"test -f a.txt", "test ! -f b.txt"}, setup: func(t *testing.T, wt string) {
			writeFile(t, filepath.Join(wt, "a.txt"), "A\n")
		}},
		{id: "beta", checks: []string{"test -f b.txt"}, setup: func(t *testing.T, wt string) {
			writeFile(t, filepath.Join(wt, "b.txt"), "B\n")
		}},
	}
	runDir, base, _ := fabricateLandRun(t, e, "land-verify-fail", packets)
	_, stderr, code := e.run("land", "land-verify-fail", "--clean")
	if code != 1 || !strings.Contains(stderr, "combined verify") || !strings.Contains(stderr, "test ! -f b.txt") {
		t.Fatalf("exit %d stderr %q, want exit 1 naming the failed combined check", code, stderr)
	}
	if got := strings.TrimSpace(git(t, e.repo, "rev-parse", "HEAD")); got != base {
		t.Errorf("HEAD moved: %s", got)
	}
	if got := git(t, e.repo, "status", "--porcelain"); got != "" {
		t.Errorf("checkout dirty: %q", got)
	}
	if _, err := os.Stat(landedPath(runDir)); !os.IsNotExist(err) {
		t.Errorf("landed.json written on failed verify: %v", err)
	}
	if n := e.logCount("clean"); n != 0 {
		t.Errorf("herder clean ran %d times on a failed landing", n)
	}
}

// TestLandIntoCreateBranch: --into <missing> --create-branch --commit creates
// and advances the branch without touching the checked-out branch.
func TestLandIntoCreateBranch(t *testing.T) {
	e := newCLIEnv(t, herdertest.Scenario{})
	packets := []fakePacket{{id: "alpha", checks: []string{"true"}, setup: func(t *testing.T, wt string) {
		writeFile(t, filepath.Join(wt, "alpha.txt"), "A\n")
	}}}
	runDir, base, _ := fabricateLandRun(t, e, "land-into", packets)
	// A missing branch without --create-branch refuses.
	_, stderr, code := e.run("land", "land-into", "--into", "feature", "--commit")
	if code != 1 || !strings.Contains(stderr, "--create-branch") {
		t.Fatalf("exit %d stderr %q, want exit 1 asking for --create-branch", code, stderr)
	}
	_, stderr, code = e.run("land", "land-into", "--into", "feature", "--create-branch", "--commit")
	if code != 0 {
		t.Fatalf("land --into exit %d\n%s", code, stderr)
	}
	feature := strings.TrimSpace(git(t, e.repo, "rev-parse", "refs/heads/feature"))
	if feature == base {
		t.Errorf("feature branch not advanced")
	}
	if log := git(t, e.repo, "log", "--format=%s", "-1", "feature"); !strings.Contains(log, "drover: land alpha (run land-into)") {
		t.Errorf("feature log = %q", log)
	}
	if got := strings.TrimSpace(git(t, e.repo, "rev-parse", "HEAD")); got != base {
		t.Errorf("checked-out branch moved: %s, want %s", got, base)
	}
	if got := git(t, e.repo, "status", "--porcelain"); got != "" {
		t.Errorf("checkout dirty: %q", got)
	}
	if _, err := os.Stat(filepath.Join(e.repo, "alpha.txt")); !os.IsNotExist(err) {
		t.Errorf("alpha.txt materialized in the checked-out worktree: %v", err)
	}
	recs := readLandedFile(t, e, "land-into")
	if len(recs) != 1 || recs[0].TargetRef != "refs/heads/feature" || recs[0].Commit != feature {
		t.Errorf("landed.json = %+v", recs)
	}
	_ = runDir
}

// TestLandDryRunAndDoubleLand: --dry-run touches nothing, and a second landing
// of the same packets is refused via landed.json.
func TestLandDryRunAndDoubleLand(t *testing.T) {
	e, base, _ := landTwoPacketEnv(t, "land-dry")
	stdout, stderr, code := e.run("land", "land-dry", "--dry-run")
	if code != 0 || !strings.Contains(stdout, "alpha") || !strings.Contains(stdout, "beta") || !strings.Contains(stdout, "dry-run") {
		t.Fatalf("exit %d\nstdout %s\nstderr %s", code, stdout, stderr)
	}
	if got := strings.TrimSpace(git(t, e.repo, "rev-parse", "HEAD")); got != base {
		t.Errorf("HEAD moved on dry-run: %s", got)
	}
	if got := git(t, e.repo, "status", "--porcelain"); got != "" {
		t.Errorf("checkout dirty after dry-run: %q", got)
	}
	if _, err := os.Stat(landedPath(runDirPath(e.stateDir, "land-dry"))); !os.IsNotExist(err) {
		t.Errorf("landed.json written on dry-run: %v", err)
	}
	stdout, _, code = e.run("land", "land-dry", "--dry-run", "--json")
	if code != 0 {
		t.Fatalf("dry-run --json exit %d", code)
	}
	var plan map[string]any
	if err := json.Unmarshal([]byte(strings.TrimSpace(stdout)), &plan); err != nil {
		t.Fatalf("dry-run --json not JSON: %v\n%s", err, stdout)
	}
	if plan["dry_run"] != true || plan["run_id"] != "land-dry" {
		t.Errorf("plan = %v", plan)
	}
	// A real landing, then double-land refusals.
	if _, stderr, code := e.run("land", "land-dry", "--commit"); code != 0 {
		t.Fatalf("land exit %d\n%s", code, stderr)
	}
	if _, stderr, code := e.run("land", "land-dry"); code != 1 || !strings.Contains(stderr, "no unlanded passing") {
		t.Errorf("second auto land: exit %d stderr %q", code, stderr)
	}
	if _, stderr, code := e.run("land", "land-dry", "--packet", "alpha"); code != 1 || !strings.Contains(stderr, "already landed") {
		t.Errorf("second --packet land: exit %d stderr %q", code, stderr)
	}
}

// TestLandCleanAfterSuccess: --clean invokes herder clean once per landed
// packet, only after the landing succeeded.
func TestLandCleanAfterSuccess(t *testing.T) {
	e, _, _ := landTwoPacketEnv(t, "land-clean")
	_, stderr, code := e.run("land", "land-clean", "--clean")
	if code != 0 {
		t.Fatalf("land --clean exit %d\n%s", code, stderr)
	}
	if n := e.logCount("clean"); n != 2 {
		t.Errorf("herder clean ran %d times, want 2 (one per packet)", n)
	}
}

// TestLandSinglePacketTrustsReceipt: one packet on an undrifted target skips
// combined verification unless --verify forces it.
func TestLandSinglePacketTrustsReceipt(t *testing.T) {
	marker := filepath.Join(t.TempDir(), "marker")
	mk := func(runID string) *cliEnv {
		e := newCLIEnv(t, herdertest.Scenario{})
		packets := []fakePacket{{id: "alpha", checks: []string{"touch " + marker}, setup: func(t *testing.T, wt string) {
			writeFile(t, filepath.Join(wt, "alpha.txt"), "A\n")
		}}}
		fabricateLandRun(t, e, runID, packets)
		return e
	}
	e1 := mk("land-trust")
	if _, stderr, code := e1.run("land", "land-trust"); code != 0 {
		t.Fatalf("land exit %d\n%s", code, stderr)
	}
	if _, err := os.Stat(marker); !os.IsNotExist(err) {
		t.Errorf("combined verify ran for a single undrifted packet: %v", err)
	}
	e2 := mk("land-forced")
	if _, stderr, code := e2.run("land", "land-forced", "--verify"); code != 0 {
		t.Fatalf("land --verify exit %d\n%s", code, stderr)
	}
	if _, err := os.Stat(marker); err != nil {
		t.Errorf("--verify did not run the combined check: %v", err)
	}
}

// TestLandDivergedRefused: a target that diverged from the run base refuses
// without --allow-drift.
func TestLandDivergedRefused(t *testing.T) {
	e := newCLIEnv(t, herdertest.Scenario{})
	packets := []fakePacket{{id: "alpha", checks: []string{"true"}, setup: func(t *testing.T, wt string) {
		writeFile(t, filepath.Join(wt, "alpha.txt"), "A\n")
	}}}
	_, base, _ := fabricateLandRun(t, e, "land-diverged", packets)
	// Rewrite history so the base is no longer an ancestor of HEAD.
	git(t, e.repo, "-c", "user.email=t@e", "-c", "user.name=t", "commit", "-q", "--amend", "-m", "rewritten")
	if strings.TrimSpace(git(t, e.repo, "rev-parse", "HEAD")) == base {
		t.Fatal("amend did not move HEAD")
	}
	_, stderr, code := e.run("land", "land-diverged")
	if code != 1 || !strings.Contains(stderr, "diverged") {
		t.Fatalf("exit %d stderr %q, want exit 1 naming the divergence", code, stderr)
	}
}

// TestLandUsage: flag and argument errors exit 2, help exits 0.
func TestLandUsage(t *testing.T) {
	e := newCLIEnv(t, herdertest.Scenario{})
	for _, args := range [][]string{
		{"land"},
		{"land", "r1", "r2"},
		{"land", "r1", "--commit", "--squash"},
		{"land", "r1", "--verify", "--no-verify"},
		{"land", "r1", "--bogus"},
		{"land", "no-such-run"},
	} {
		if _, _, code := e.run(args...); code != 2 {
			t.Errorf("%v: exit %d, want 2", args, code)
		}
	}
	stdout, _, code := e.run("land", "-h")
	if code != 0 || !strings.Contains(stdout, "drover land <run>") {
		t.Errorf("land -h: exit %d stdout %q", code, stdout)
	}
}
