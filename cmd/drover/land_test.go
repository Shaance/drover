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
	"github.com/Shaance/drover/internal/engine"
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
// ref. noTreeOID omits the content binding, simulating a pre-TreeOID receipt.
// phase stamps the dispatch line's phase ("" keeps the legacy unphased
// line); status overrides the settle status ("" settles ok), simulating a
// fix pass whose verify failed.
type fakePacket struct {
	id        string
	phase     string
	status    string
	setup     func(t *testing.T, wt string)
	checks    []string
	runRef    string
	noTreeOID bool
	// base, when set, is an ancestor commit the packet's worktree is cut from
	// and that its dispatch line journals as "direct".base_sha. empty means
	// the run's pinned HEAD and a dispatch line with no direct key.
	base string
}

// fakeAgentCall is one fabricated non-direct call — a ship review or
// recheck. Its label, dispatch phase and settle status are exactly what the
// land clearance evidence reads; "" status settles ok.
type fakeAgentCall struct {
	label  string
	phase  string
	status string
}

// fabricateLandRun writes a run directory with meta.json and a journal of
// passing direct calls whose worktrees are real linked worktrees of e.repo
// holding the packets' uncommitted changes. Each receipt carries the
// snapshot TreeOID binding the verified content, unless the packet opts out.
// It returns the run dir, the base SHA and each packet's worktree path.
func fabricateLandRun(t *testing.T, e *cliEnv, runID string, packets []fakePacket) (runDir, base string, wts map[string]string) {
	t.Helper()
	return fabricateRun(t, e, runID, packets, nil)
}

// fabricateRun is fabricateLandRun plus optional phased packets and
// fabricated non-direct agent calls, for ship-shaped journals.
func fabricateRun(t *testing.T, e *cliEnv, runID string, packets []fakePacket, agents []fakeAgentCall) (runDir, base string, wts map[string]string) {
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
		pbase := p.base
		if pbase == "" {
			pbase = base
		}
		git(t, e.repo, "worktree", "add", "--detach", wt, pbase)
		p.setup(t, wt)
		wts[p.id] = wt
		files, err := checkout.LandChangedFiles(context.Background(), wt, pbase)
		if err != nil {
			t.Fatal(err)
		}
		verdict := "pass"
		if p.status == "verify_failed" {
			verdict = "fail"
		}
		verify := map[string]any{"verdict": verdict, "scope_ok": true, "changed_files": files}
		if !p.noTreeOID && len(files) > 0 {
			tree, _, err := checkout.Snapshot(context.Background(), checkout.LandPacket{ID: p.id, Worktree: wt, BaseSHA: pbase, ChangedFiles: files})
			if err != nil {
				t.Fatal(err)
			}
			verify["tree_oid"] = tree
		}
		key, path := fmt.Sprintf("k%d", i), "main/implement-"+p.id
		runRef := p.runRef
		if runRef == "" {
			runRef = "herder-" + p.id
		}
		phaseJSON := ""
		if p.phase != "" {
			phaseJSON = fmt.Sprintf(`,"phase":%q`, p.phase)
		}
		directJSON := ""
		if p.base != "" {
			directJSON = fmt.Sprintf(`,"direct":{"base_sha":%q,"paths":["."],"checks":[]}`, p.base)
		}
		fmt.Fprintf(&journal, `{"type":"dispatch","time":%q,"key":%q,"path":%q,"attempt":1,"label":%q,"kind":"direct"`+phaseJSON+directJSON+"}\n", now, key, path, p.id)
		var checks []map[string]any
		for _, c := range p.checks {
			checks = append(checks, map[string]any{"cmd": c, "exit_code": 0, "passed": true})
		}
		verify["checks"] = checks
		status := p.status
		if status == "" {
			status = "ok"
		}
		settle := map[string]any{"type": "settle", "time": now, "key": key, "path": path, "attempt": 1,
			"status": status, "run_ref": runRef, "worktree": wt, "verify": verify}
		data, err := json.Marshal(settle)
		if err != nil {
			t.Fatal(err)
		}
		journal.Write(data)
		journal.WriteByte('\n')
	}
	for j, a := range agents {
		key, path := fmt.Sprintf("ka%d", j), "main/agent-"+a.label
		status := a.status
		if status == "" {
			status = "ok"
		}
		phaseJSON := ""
		if a.phase != "" {
			phaseJSON = fmt.Sprintf(`,"phase":%q`, a.phase)
		}
		fmt.Fprintf(&journal, `{"type":"dispatch","time":%q,"key":%q,"path":%q,"attempt":1,"label":%q`+phaseJSON+"}\n", now, key, path, a.label)
		fmt.Fprintf(&journal, `{"type":"settle","time":%q,"key":%q,"path":%q,"attempt":1,"status":%q,"run_ref":%q,"value":null}`+"\n",
			now, key, path, status, "herder-"+a.label)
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
	t.Parallel()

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
	t.Parallel()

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
	t.Parallel()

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
	t.Parallel()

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
	t.Parallel()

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
	t.Parallel()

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
	t.Parallel()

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
	t.Parallel()

	e, _, _ := landTwoPacketEnv(t, "land-clean")
	_, stderr, code := e.run("land", "land-clean", "--clean")
	if code != 0 {
		t.Fatalf("land --clean exit %d\n%s", code, stderr)
	}
	if n := e.logCount("clean"); n != 2 {
		t.Errorf("herder clean ran %d times, want 2 (one per packet)", n)
	}
}

// TestLandSinglePacketTrustsReceipt: one packet on an undrifted target with
// a content-bound (TreeOID) receipt skips combined verification unless
// --verify forces it. A receipt WITHOUT a TreeOID predates content binding
// and forces combined verification even for a single packet.
func TestLandSinglePacketTrustsReceipt(t *testing.T) {
	t.Parallel()

	marker := filepath.Join(t.TempDir(), "marker")
	mk := func(runID string, noTreeOID bool) *cliEnv {
		e := newCLIEnv(t, herdertest.Scenario{})
		packets := []fakePacket{{id: "alpha", noTreeOID: noTreeOID, checks: []string{"touch " + marker}, setup: func(t *testing.T, wt string) {
			writeFile(t, filepath.Join(wt, "alpha.txt"), "A\n")
		}}}
		fabricateLandRun(t, e, runID, packets)
		return e
	}
	// Content-bound receipt: single undrifted packet skips combined verify.
	e1 := mk("land-trust", false)
	if _, stderr, code := e1.run("land", "land-trust"); code != 0 {
		t.Fatalf("land exit %d\n%s", code, stderr)
	}
	if _, err := os.Stat(marker); !os.IsNotExist(err) {
		t.Errorf("combined verify ran for a single undrifted content-bound packet: %v", err)
	}
	// --verify still forces it.
	e2 := mk("land-forced", false)
	if _, stderr, code := e2.run("land", "land-forced", "--verify"); code != 0 {
		t.Fatalf("land --verify exit %d\n%s", code, stderr)
	}
	if _, err := os.Stat(marker); err != nil {
		t.Errorf("--verify did not run the combined check: %v", err)
	}
	// Legacy receipt without TreeOID: combined verify is forced.
	e3 := mk("land-legacy", true)
	if _, stderr, code := e3.run("land", "land-legacy"); code != 0 {
		t.Fatalf("land legacy exit %d\n%s", code, stderr)
	}
	if _, err := os.Stat(marker); err != nil {
		t.Errorf("combined verify did not run for a legacy receipt without TreeOID: %v", err)
	}
}

// TestLandDivergedRefused: a target that diverged from the run base refuses
// without --allow-drift.
func TestLandDivergedRefused(t *testing.T) {
	t.Parallel()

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
	t.Parallel()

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

// TestLandIgnoredFileCollision: an ignored local file in the target at the
// same path a packet adds refuses both --commit and --squash, preserving the
// ignored file byte-for-byte with unchanged HEAD, index, landed.json and
// zero herder clean calls. (P0-1)
func TestLandIgnoredFileCollision(t *testing.T) {
	t.Parallel()

	for _, mode := range []string{"--commit", "--squash"} {
		t.Run(mode, func(t *testing.T) {
			t.Parallel()

			e := newCLIEnv(t, herdertest.Scenario{})
			packets := []fakePacket{{id: "alpha", checks: []string{"true"}, setup: func(t *testing.T, wt string) {
				writeFile(t, filepath.Join(wt, "config.local"), "packet\n")
			}}}
			runDir, base, _ := fabricateLandRun(t, e, "land-ignored"+mode, packets)
			// Target advances with a .gitignore covering config.local, then
			// the operator creates a private local file there.
			writeFile(t, filepath.Join(e.repo, ".gitignore"), "config.local\n")
			git(t, e.repo, "add", ".gitignore")
			git(t, e.repo, "-c", "user.email=t@e", "-c", "user.name=t", "commit", "-q", "-m", "ignore")
			writeFile(t, filepath.Join(e.repo, "config.local"), "precious operator config\n")
			target := strings.TrimSpace(git(t, e.repo, "rev-parse", "HEAD"))
			indexBefore := git(t, e.repo, "status", "--porcelain")

			_, stderr, code := e.run("land", "land-ignored"+mode, mode, "--clean")
			if code != 1 {
				t.Fatalf("exit %d, want 1; stderr %q", code, stderr)
			}
			if data, _ := os.ReadFile(filepath.Join(e.repo, "config.local")); string(data) != "precious operator config\n" {
				t.Errorf("ignored file clobbered: %q", data)
			}
			if got := strings.TrimSpace(git(t, e.repo, "rev-parse", "HEAD")); got != target {
				t.Errorf("HEAD moved: %s, want %s", got, target)
			}
			if got := git(t, e.repo, "status", "--porcelain"); got != indexBefore {
				t.Errorf("index changed: %q, want %q", got, indexBefore)
			}
			if _, err := os.Stat(landedPath(runDir)); !os.IsNotExist(err) {
				t.Errorf("landed.json written on refused landing: %v", err)
			}
			if n := e.logCount("clean"); n != 0 {
				t.Errorf("herder clean ran %d times on a refused landing", n)
			}
			_ = base
		})
	}
}

// TestLandContentTamper: modifying the CONTENT of an already-verified file
// (same filename set) is caught by the TreeOID binding and refused before
// the target is touched. (P1-2 / Opus P1-4)
func TestLandContentTamper(t *testing.T) {
	t.Parallel()

	e := newCLIEnv(t, herdertest.Scenario{})
	var wtAlpha string
	packets := []fakePacket{{id: "alpha", checks: []string{"true"}, setup: func(t *testing.T, wt string) {
		wtAlpha = wt
		writeFile(t, filepath.Join(wt, "file.txt"), "alpha\n")
	}}}
	_, base, _ := fabricateLandRun(t, e, "land-content-tamper", packets)
	// Tamper: same filename, different content.
	writeFile(t, filepath.Join(wtAlpha, "file.txt"), "evil tampered content\n")
	_, stderr, code := e.run("land", "land-content-tamper")
	if code != 1 || !strings.Contains(stderr, "tampered") && !strings.Contains(stderr, "changed after herder verify") {
		t.Fatalf("exit %d stderr %q, want exit 1 naming the tamper", code, stderr)
	}
	if got := strings.TrimSpace(git(t, e.repo, "rev-parse", "HEAD")); got != base {
		t.Errorf("HEAD moved: %s", got)
	}
	if got := git(t, e.repo, "status", "--porcelain"); got != "" {
		t.Errorf("checkout dirty: %q", got)
	}
}

// TestLandSymlinkTamper: replacing a verified file with a symlink (same
// filename) is caught by the TreeOID binding. (P1-2)
func TestLandSymlinkTamper(t *testing.T) {
	t.Parallel()

	e := newCLIEnv(t, herdertest.Scenario{})
	var wtAlpha string
	packets := []fakePacket{{id: "alpha", checks: []string{"true"}, setup: func(t *testing.T, wt string) {
		wtAlpha = wt
		writeFile(t, filepath.Join(wt, "file.txt"), "alpha\n")
	}}}
	_, base, _ := fabricateLandRun(t, e, "land-symlink-tamper", packets)
	if err := os.Remove(filepath.Join(wtAlpha, "file.txt")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("/etc/passwd", filepath.Join(wtAlpha, "file.txt")); err != nil {
		t.Fatal(err)
	}
	_, stderr, code := e.run("land", "land-symlink-tamper")
	if code != 1 {
		t.Fatalf("exit %d stderr %q, want exit 1", code, stderr)
	}
	if got := strings.TrimSpace(git(t, e.repo, "rev-parse", "HEAD")); got != base {
		t.Errorf("HEAD moved: %s", got)
	}
}

// TestLandDuplicatePacketFlag: repeating --packet <id> exits 2. (P1-4)
func TestLandDuplicatePacketFlag(t *testing.T) {
	t.Parallel()

	e := newCLIEnv(t, herdertest.Scenario{})
	packets := []fakePacket{{id: "alpha", checks: []string{"true"}, setup: func(t *testing.T, wt string) {
		writeFile(t, filepath.Join(wt, "a.txt"), "A\n")
	}}}
	fabricateLandRun(t, e, "land-dup", packets)
	_, _, code := e.run("land", "land-dup", "--packet", "alpha", "--packet", "alpha")
	if code != 2 {
		t.Errorf("duplicate --packet: exit %d, want 2", code)
	}
}

// TestLandExplicitOverlap: --packet alpha --packet beta with overlapping
// files refuses, same as auto-selection. (P1-4 / Opus P1-2)
func TestLandExplicitOverlap(t *testing.T) {
	t.Parallel()

	e := newCLIEnv(t, herdertest.Scenario{})
	packets := []fakePacket{
		{id: "alpha", checks: []string{"true"}, setup: func(t *testing.T, wt string) {
			writeFile(t, filepath.Join(wt, "file.txt"), "alpha\n")
		}},
		{id: "beta", checks: []string{"true"}, setup: func(t *testing.T, wt string) {
			writeFile(t, filepath.Join(wt, "file.txt"), "beta\n")
		}},
	}
	_, base, _ := fabricateLandRun(t, e, "land-explicit-overlap", packets)
	_, stderr, code := e.run("land", "land-explicit-overlap", "--packet", "alpha", "--packet", "beta")
	if code != 1 || !strings.Contains(stderr, "both change") {
		t.Fatalf("exit %d stderr %q, want exit 1 naming the overlap", code, stderr)
	}
	if got := strings.TrimSpace(git(t, e.repo, "rev-parse", "HEAD")); got != base {
		t.Errorf("HEAD moved: %s", got)
	}
}

// TestLandIntoInvalidRef: --into with an invalid refname exits 2 upfront.
// (P1-5 / Opus P1-5)
func TestLandIntoInvalidRef(t *testing.T) {
	t.Parallel()

	e := newCLIEnv(t, herdertest.Scenario{})
	packets := []fakePacket{{id: "alpha", checks: []string{"true"}, setup: func(t *testing.T, wt string) {
		writeFile(t, filepath.Join(wt, "a.txt"), "A\n")
	}}}
	fabricateLandRun(t, e, "land-badref", packets)
	for _, bad := range []string{"main@{0}", "../evil", "foo..bar"} {
		_, _, code := e.run("land", "land-badref", "--into", bad)
		if code != 2 {
			t.Errorf("--into %q: exit %d, want 2", bad, code)
		}
	}
}

// TestLandCreateBranchWithoutInto: --create-branch without --into exits 2.
// (P1-5 / Opus P1-5)
func TestLandCreateBranchWithoutInto(t *testing.T) {
	t.Parallel()

	e := newCLIEnv(t, herdertest.Scenario{})
	packets := []fakePacket{{id: "alpha", checks: []string{"true"}, setup: func(t *testing.T, wt string) {
		writeFile(t, filepath.Join(wt, "a.txt"), "A\n")
	}}}
	fabricateLandRun(t, e, "land-cb-no-into", packets)
	_, _, code := e.run("land", "land-cb-no-into", "--create-branch")
	if code != 2 {
		t.Errorf("--create-branch without --into: exit %d, want 2", code)
	}
}

// TestLandSymbolicRefAlias: --into <alias> where the branch is a symbolic-ref
// alias is refused. (P1-6)
func TestLandSymbolicRefAlias(t *testing.T) {
	t.Parallel()

	e := newCLIEnv(t, herdertest.Scenario{})
	packets := []fakePacket{{id: "alpha", checks: []string{"true"}, setup: func(t *testing.T, wt string) {
		writeFile(t, filepath.Join(wt, "a.txt"), "A\n")
	}}}
	_, base, _ := fabricateLandRun(t, e, "land-alias", packets)
	git(t, e.repo, "symbolic-ref", "refs/heads/alias", "refs/heads/main")
	_, stderr, code := e.run("land", "land-alias", "--into", "alias", "--commit")
	if code != 1 || !strings.Contains(stderr, "alias") {
		t.Fatalf("exit %d stderr %q, want exit 1 naming the alias", code, stderr)
	}
	if got := strings.TrimSpace(git(t, e.repo, "rev-parse", "HEAD")); got != base {
		t.Errorf("HEAD moved: %s", got)
	}
}

// TestLandInvalidRunID: a run ID that is not a single clean path segment
// exits 2 before any lock is acquired. (P1-11)
func TestLandInvalidRunID(t *testing.T) {
	t.Parallel()

	e := newCLIEnv(t, herdertest.Scenario{})
	for _, bad := range []string{"../evil", "a/b", `a\b`, "..", ""} {
		_, _, code := e.run("land", bad)
		if code != 2 {
			t.Errorf("run ID %q: exit %d, want 2", bad, code)
		}
	}
}

// TestLandSymlinkRunDir: a symlinked run directory is refused before locking.
// (P1-11)
func TestLandSymlinkRunDir(t *testing.T) {
	t.Parallel()

	e := newCLIEnv(t, herdertest.Scenario{})
	packets := []fakePacket{{id: "alpha", checks: []string{"true"}, setup: func(t *testing.T, wt string) {
		writeFile(t, filepath.Join(wt, "a.txt"), "A\n")
	}}}
	runDir, _, _ := fabricateLandRun(t, e, "land-symlink-run", packets)
	// Replace the run directory with a symlink to it.
	realDir := runDir + "-real"
	if err := os.Rename(runDir, realDir); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(realDir, runDir); err != nil {
		t.Fatal(err)
	}
	_, stderr, code := e.run("land", "land-symlink-run")
	if code != 2 || !strings.Contains(stderr, "symlink") {
		t.Fatalf("exit %d stderr %q, want exit 2 naming the symlink", code, stderr)
	}
}

// TestLandJSONNeverNull: --json output serializes commits and cleaned as []
// never null, in every mode. (Opus P2-4)
func TestLandJSONNeverNull(t *testing.T) {
	t.Parallel()

	e, _, _ := landTwoPacketEnv(t, "land-json-null")
	// Uncommitted mode: commits is empty.
	stdout, _, code := e.run("land", "land-json-null", "--dry-run", "--json")
	if code != 0 {
		t.Fatalf("dry-run --json exit %d", code)
	}
	if strings.Contains(stdout, `"commits":null`) || strings.Contains(stdout, `"cleaned":null`) {
		t.Errorf("JSON contains null slice: %s", stdout)
	}
	var plan map[string]any
	if err := json.Unmarshal([]byte(strings.TrimSpace(stdout)), &plan); err != nil {
		t.Fatal(err)
	}
	if _, ok := plan["commits"].([]any); !ok {
		t.Errorf("commits is not a list: %v", plan["commits"])
	}
	if _, ok := plan["cleaned"].([]any); !ok {
		t.Errorf("cleaned is not a list: %v", plan["cleaned"])
	}
}

// TestLandIntoImpliesCommit: --into <current-branch> without --commit lands
// as a commit, not uncommitted. (P1-5 / Opus P1-5)
func TestLandIntoImpliesCommit(t *testing.T) {
	t.Parallel()

	e := newCLIEnv(t, herdertest.Scenario{})
	packets := []fakePacket{{id: "alpha", checks: []string{"true"}, setup: func(t *testing.T, wt string) {
		writeFile(t, filepath.Join(wt, "a.txt"), "A\n")
	}}}
	_, base, _ := fabricateLandRun(t, e, "land-into-implies", packets)
	cur := strings.TrimSpace(git(t, e.repo, "symbolic-ref", "-q", "--short", "HEAD"))
	_, stderr, code := e.run("land", "land-into-implies", "--into", cur)
	if code != 0 {
		t.Fatalf("land --into %s exit %d\n%s", cur, code, stderr)
	}
	if got := strings.TrimSpace(git(t, e.repo, "rev-parse", "HEAD")); got == base {
		t.Errorf("HEAD did not move; --into should imply --commit")
	}
	if got := git(t, e.repo, "status", "--porcelain"); got != "" {
		t.Errorf("checkout dirty after --into landing: %q", got)
	}
}

// TestLandTOCTOUBranchSwitch: switching branches during combined verification
// is caught by the post-verify revalidation and refused. (P1-5 TOCTOU)
func TestLandTOCTOUBranchSwitch(t *testing.T) {
	t.Parallel()

	e := newCLIEnv(t, herdertest.Scenario{})
	origBranch := strings.TrimSpace(git(t, e.repo, "symbolic-ref", "-q", "--short", "HEAD"))
	packets := []fakePacket{
		{id: "alpha", checks: []string{"true"}, setup: func(t *testing.T, wt string) {
			writeFile(t, filepath.Join(wt, "a.txt"), "A\n")
		}},
		{id: "beta", checks: []string{"git -C " + e.repo + " checkout -q -b toctou-switched && true"}, setup: func(t *testing.T, wt string) {
			writeFile(t, filepath.Join(wt, "b.txt"), "B\n")
		}},
	}
	_, base, _ := fabricateLandRun(t, e, "land-toctou", packets)
	_, stderr, code := e.run("land", "land-toctou")
	if code != 1 || !strings.Contains(stderr, "branch changed") && !strings.Contains(stderr, "during verification") {
		t.Fatalf("exit %d stderr %q, want exit 1 naming the branch drift", code, stderr)
	}
	if got := strings.TrimSpace(git(t, e.repo, "rev-parse", origBranch)); got != base {
		t.Errorf("original branch moved: %s, want %s", got, base)
	}
}

// TestLandTOCTOUHeadAdvance: advancing HEAD during combined verification is
// caught by the post-verify revalidation and refused. (P1-5 TOCTOU)
func TestLandTOCTOUHeadAdvance(t *testing.T) {
	t.Parallel()

	e := newCLIEnv(t, herdertest.Scenario{})
	packets := []fakePacket{
		{id: "alpha", checks: []string{"true"}, setup: func(t *testing.T, wt string) {
			writeFile(t, filepath.Join(wt, "a.txt"), "A\n")
		}},
		{id: "beta", checks: []string{"cd " + e.repo + " && git -c user.name=test -c user.email=test@example.com commit -q --allow-empty -m drift"}, setup: func(t *testing.T, wt string) {
			writeFile(t, filepath.Join(wt, "b.txt"), "B\n")
		}},
	}
	_, base, _ := fabricateLandRun(t, e, "land-toctou-head", packets)
	_, stderr, code := e.run("land", "land-toctou-head")
	if code != 1 || !strings.Contains(stderr, "HEAD moved") && !strings.Contains(stderr, "during verification") {
		t.Fatalf("exit %d stderr %q, want exit 1 naming the HEAD drift", code, stderr)
	}
	if got := strings.TrimSpace(git(t, e.repo, "rev-parse", "HEAD")); got == base {
		t.Errorf("HEAD did not move (drift commit missing)")
	}
	// The landing must not have been recorded.
	recs := readLandedFile(t, e, "land-toctou-head")
	for _, r := range recs {
		if r.Status == "landed" {
			t.Errorf("landing recorded despite TOCTOU drift: %+v", r)
		}
	}
}

// TestLandCleanSkipsExtraFile: an extra untracked file added to the packet
// worktree during combined verification is caught by cleanLanded's
// LandChangedFiles check, skipping the herder clean. (R2-01)
func TestLandCleanSkipsExtraFile(t *testing.T) {
	t.Parallel()

	e := newCLIEnv(t, herdertest.Scenario{})
	pathFile := filepath.Join(t.TempDir(), "wtpath")
	packets := []fakePacket{{id: "alpha", checks: []string{"touch $(cat " + pathFile + ")/evil.txt"}, setup: func(t *testing.T, wt string) {
		writeFile(t, filepath.Join(wt, "file.txt"), "alpha\n")
		writeFile(t, pathFile, wt)
	}}}
	fabricateLandRun(t, e, "land-clean-extra", packets)
	_, stderr, code := e.run("land", "land-clean-extra", "--verify", "--clean")
	if code != 0 {
		t.Fatalf("land exit %d\n%s", code, stderr)
	}
	if n := e.logCount("clean"); n != 0 {
		t.Errorf("herder clean ran %d times, want 0 (extra file must skip clean)", n)
	}
	if !strings.Contains(stderr, "skipping clean") {
		t.Errorf("stderr missing skip warning: %q", stderr)
	}
}

// TestLandTOCTOUIgnoredFile: an ignored file created in the target repo
// during combined verification collides with the landing delta; the
// CheckCollisions re-run inside RevalidateTarget must refuse before
// MaterializeUncommitted clobbers it. (R2-05)
func TestLandTOCTOUIgnoredFile(t *testing.T) {
	t.Parallel()

	e := newCLIEnv(t, herdertest.Scenario{})
	packets := []fakePacket{
		{id: "alpha", checks: []string{"true"}, setup: func(t *testing.T, wt string) {
			writeFile(t, filepath.Join(wt, "config.local"), "packet\n")
		}},
		{id: "beta", checks: []string{"echo config.local > " + e.repo + "/.gitignore && touch " + e.repo + "/config.local"}, setup: func(t *testing.T, wt string) {
			writeFile(t, filepath.Join(wt, "b.txt"), "B\n")
		}},
	}
	_, base, _ := fabricateLandRun(t, e, "land-toctou-ignored", packets)
	_, stderr, code := e.run("land", "land-toctou-ignored")
	if code != 1 {
		t.Fatalf("exit %d, want 1; stderr %q", code, stderr)
	}
	if data, _ := os.ReadFile(filepath.Join(e.repo, "config.local")); string(data) == "packet\n" {
		t.Errorf("ignored file clobbered by materialize")
	}
	if got := strings.TrimSpace(git(t, e.repo, "rev-parse", "HEAD")); got != base {
		t.Errorf("HEAD moved: %s, want %s", got, base)
	}
}

// TestLandReconcilePendingAdvance: a crash after UpdateRefCAS leaves a
// pending record; another commit lands on top. On retry, reconcilePending
// must detect the planned commit as an ancestor, expand per-packet records,
// and persist immediately so the early exit never leaves a stale pending
// record on disk. (R2-07)
func TestLandReconcilePendingAdvance(t *testing.T) {
	t.Parallel()

	e := newCLIEnv(t, herdertest.Scenario{})
	packets := []fakePacket{{id: "alpha", checks: []string{"true"}, setup: func(t *testing.T, wt string) {
		writeFile(t, filepath.Join(wt, "a.txt"), "A\n")
	}}}
	runDir, _, _ := fabricateLandRun(t, e, "land-reconcile", packets)
	// First landing succeeds, giving us the planned commit and target ref.
	if _, stderr, code := e.run("land", "land-reconcile", "--commit"); code != 0 {
		t.Fatalf("first land exit %d\n%s", code, stderr)
	}
	recs := readLandedFile(t, e, "land-reconcile")
	if len(recs) != 1 || recs[0].Commit == "" {
		t.Fatalf("landed.json = %+v", recs)
	}
	// Simulate the crash: rewrite landed.json with only a pending record.
	pending := landedRecord{Status: "pending", TargetRef: recs[0].TargetRef, PlannedCommit: recs[0].Commit,
		PendingPackets: []pendingPacket{{PacketID: "alpha", CallPath: recs[0].CallPath, HerderRunID: recs[0].HerderRunID}},
		CommitMode:     true, TreeOID: recs[0].TreeOID, LandedAt: recs[0].LandedAt}
	if err := writeLanded(runDir, []landedRecord{pending}); err != nil {
		t.Fatal(err)
	}
	// Another commit lands on top of the planned commit.
	writeFile(t, filepath.Join(e.repo, "other.txt"), "other\n")
	git(t, e.repo, "add", "other.txt")
	git(t, e.repo, "-c", "user.email=t@e", "-c", "user.name=t", "commit", "-q", "-m", "other")
	// Retry: reconcilePending must resolve via IsAncestor and refuse re-land.
	_, stderr, code := e.run("land", "land-reconcile", "--commit")
	if code != 1 || !strings.Contains(stderr, "no unlanded") {
		t.Fatalf("retry exit %d stderr %q, want exit 1 'no unlanded'", code, stderr)
	}
	// The reconciled records must be persisted on disk immediately.
	recs = readLandedFile(t, e, "land-reconcile")
	if len(recs) != 1 || recs[0].Status != "landed" || recs[0].PacketID != "alpha" || recs[0].CallPath == "" {
		t.Errorf("landed.json after reconcile = %+v, want one landed per-packet record", recs)
	}
}

// TestLandSymlinkLock: a symlinked lock file is refused before TryLock.
// (R2-08)
func TestLandSymlinkLock(t *testing.T) {
	t.Parallel()

	e := newCLIEnv(t, herdertest.Scenario{})
	packets := []fakePacket{{id: "alpha", checks: []string{"true"}, setup: func(t *testing.T, wt string) {
		writeFile(t, filepath.Join(wt, "a.txt"), "A\n")
	}}}
	runDir, _, _ := fabricateLandRun(t, e, "land-symlink-lock", packets)
	// Replace the lock file with a symlink.
	realLock := filepath.Join(t.TempDir(), "real-lock")
	writeFile(t, realLock, "99999")
	if err := os.Symlink(realLock, lockPath(runDir)); err != nil {
		t.Fatal(err)
	}
	_, stderr, code := e.run("land", "land-symlink-lock")
	if code != 2 || !strings.Contains(stderr, "symlink") {
		t.Fatalf("exit %d stderr %q, want exit 2 naming the symlink", code, stderr)
	}
}

// ---- ship fix supersession ----

// shipFixPair builds the ship-shaped journal pair for one packet id: the
// original implement-phase call and its fix-phase replacement, both touching
// file.txt, plus the review and recheck agent calls that carry the clearance
// evidence. recheckStatus overrides the recheck settle status ("" = ok,
// "none" = no recheck call at all, as after a failed fix).
func shipFixPair(id, recheckStatus string) ([]fakePacket, []fakeAgentCall) {
	packets := []fakePacket{
		{id: id, phase: "implement", checks: []string{"true"}, setup: func(t *testing.T, wt string) {
			writeFile(t, filepath.Join(wt, "file.txt"), id+"\n")
		}},
		{id: "fix-" + id, phase: "fix", checks: []string{"true"}, setup: func(t *testing.T, wt string) {
			writeFile(t, filepath.Join(wt, "file.txt"), "fixed-"+id+"\n")
		}},
	}
	agents := []fakeAgentCall{
		{label: "review-" + id + "-astra", phase: "review"},
		{label: "review-" + id + "-neon", phase: "review"},
	}
	if recheckStatus != "none" {
		agents = append(agents,
			fakeAgentCall{label: "recheck-" + id + "-astra", phase: "recheck", status: recheckStatus},
			fakeAgentCall{label: "recheck-" + id + "-neon", phase: "recheck", status: recheckStatus})
	}
	return packets, agents
}

// TestLandAutoPrefersFixPacket: on a ship-shaped run where a review triggered
// a fix pass, both <id> and fix-<id> passed and touch the same file. With no
// --packet filter and the recheck clearance on record, land selects ONLY
// fix-<id> instead of dying on the file overlap. Every fail-closed path is
// pinned: a re-land never resurrects the superseded original, a failed fix
// blocks it, a missing or failed recheck keeps the overlap refusal, name
// twins without the ship phase structure keep the normal rules, and explicit
// --packet selection is untouched.
// writeShipResult writes an authoritative ship.star result.json binding the
// initial and final herder run IDs from the fabricated journal: the ship fix
// shape, where the packet DID run a fix round (`fixed: true`).
func writeShipResult(t *testing.T, runDir, id, status string) {
	t.Helper()
	writeShipResultVerdict(t, runDir, id, status, true, "")
}

// writeShipResultVerdict writes an authoritative ship.star result.json for ONE
// packet with an explicit `fixed` flag and `block_reason`, so a test can pin a
// verdict the fix pair does not produce: a per_packet run with no fix round at
// all, blocked by its review (`fixed: false`, block_reason "reviewer_failed").
func writeShipResultVerdict(t *testing.T, runDir, id, status string, fixed bool, blockReason string) {
	t.Helper()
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
	var initID, finalID string
	for _, cs := range states {
		if cs.Label == id && cs.Phase == "implement" {
			initID = cs.RunRef
		}
		if cs.Label == "fix-"+id && cs.Phase == "fix" {
			finalID = cs.RunRef
		}
	}
	ready, blocked := []string{}, []string{}
	if status == "ready" {
		ready = append(ready, id)
	} else {
		blocked = append(blocked, id)
	}
	packet := map[string]any{
		"id": id, "status": status, "fixed": fixed,
		"initial_receipt": map[string]any{"run_id": initID},
		"final_receipt":   map[string]any{"run_id": finalID},
	}
	if blockReason != "" {
		packet["block_reason"] = blockReason
	}
	payload := map[string]any{
		"ready": ready, "blocked": blocked, "overlaps": []any{},
		"review_scope": "per_packet", "packets": []map[string]any{packet},
	}
	data, err := json.Marshal(payload)
	if err != nil {
		t.Fatal(err)
	}
	writeFile(t, filepath.Join(runDir, "result.json"), string(data))
}

func TestLandAutoPrefersFixPacket(t *testing.T) {
	t.Parallel()
	t.Run("auto-select lands only the fix", func(t *testing.T) {
		t.Parallel()

		e := newCLIEnv(t, herdertest.Scenario{})
		packets, agents := shipFixPair("p1", "")
		runDir, base, _ := fabricateRun(t, e, "land-fix-pref", packets, agents)
		writeShipResult(t, runDir, "p1", "ready")
		stdout, stderr, code := e.run("land", "land-fix-pref")
		if code != 0 {
			t.Fatalf("land exit %d\n%s\n%s", code, stdout, stderr)
		}
		if data, _ := os.ReadFile(filepath.Join(e.repo, "file.txt")); string(data) != "fixed-p1\n" {
			t.Errorf("file.txt = %q, want the fix content", data)
		}
		recs := readLandedFile(t, e, "land-fix-pref")
		if len(recs) != 1 || recs[0].PacketID != "fix-p1" || recs[0].Status != "landed" {
			t.Errorf("landed.json = %+v, want exactly one landed fix-p1 record", recs)
		}
		if got := strings.TrimSpace(git(t, e.repo, "rev-parse", "HEAD")); got != base {
			t.Errorf("HEAD moved in uncommitted mode: %s", got)
		}
		if status := git(t, e.repo, "status", "--porcelain"); status != "M  file.txt\n" {
			t.Errorf("status = %q, want only the fix's file.txt modification", status)
		}
	})
	t.Run("fix round keeps the original packet commit_message", func(t *testing.T) {
		t.Parallel()

		e := newCLIEnv(t, herdertest.Scenario{})
		packets, agents := shipFixPair("p1", "")
		runDir, _, _ := fabricateRun(t, e, "land-fix-msg", packets, agents)
		writeShipResult(t, runDir, "p1", "ready")
		mustWrite(t, filepath.Join(runDir, "args.json"),
			[]byte(`{"packets":[{"id":"p1","commit_message":"p1 subject from args"}]}`))
		if _, stderr, code := e.run("land", "land-fix-msg", "--commit"); code != 0 {
			t.Fatalf("land --commit exit %d\n%s", code, stderr)
		}
		if got := strings.TrimSpace(git(t, e.repo, "log", "--format=%s", "-1")); got != "p1 subject from args" {
			t.Errorf("fix-round commit subject = %q, want the superseded packet's args.json commit_message", got)
		}
	})
	t.Run("re-land never resurrects the superseded original", func(t *testing.T) {
		t.Parallel()

		e := newCLIEnv(t, herdertest.Scenario{})
		packets, agents := shipFixPair("p1", "")
		runDir, base, _ := fabricateRun(t, e, "land-fix-reland", packets, agents)
		writeShipResult(t, runDir, "p1", "ready")
		if _, stderr, code := e.run("land", "land-fix-reland"); code != 0 {
			t.Fatalf("first land exit %d\n%s", code, stderr)
		}
		// fix-p1 is now landed; a second automatic land must not fall back
		// to the superseded p1 on top of the fix.
		_, stderr, code := e.run("land", "land-fix-reland")
		if code != 1 || !strings.Contains(stderr, "superseded") {
			t.Fatalf("re-land exit %d stderr %q, want the supersession refusal", code, stderr)
		}
		if data, _ := os.ReadFile(filepath.Join(e.repo, "file.txt")); string(data) != "fixed-p1\n" {
			t.Errorf("file.txt = %q after re-land, want the fix content untouched", data)
		}
		if got := strings.TrimSpace(git(t, e.repo, "rev-parse", "HEAD")); got != base {
			t.Errorf("HEAD moved on refused re-land: %s", got)
		}
		if recs := readLandedFile(t, e, "land-fix-reland"); len(recs) != 1 {
			t.Errorf("landed.json = %+v after re-land, want the single fix record", recs)
		}
	})
	t.Run("blocked ship fix refuses auto-landing both original and fix", func(t *testing.T) {
		t.Parallel()

		e := newCLIEnv(t, herdertest.Scenario{})
		packets, agents := shipFixPair("p1", "")
		runDir, base, _ := fabricateRun(t, e, "land-fix-blocked", packets, agents)
		writeShipResult(t, runDir, "p1", "blocked")
		_, stderr, code := e.run("land", "land-fix-blocked")
		if code != 1 || !strings.Contains(stderr, "blocked by ship review") {
			t.Fatalf("exit %d stderr %q, want the blocked-by-ship refusal", code, stderr)
		}
		if got := strings.TrimSpace(git(t, e.repo, "rev-parse", "HEAD")); got != base {
			t.Errorf("HEAD moved on refused landing: %s", got)
		}
		if got := git(t, e.repo, "status", "--porcelain"); got != "" {
			t.Errorf("checkout dirty after refused landing: %q", got)
		}
	})
	t.Run("failed fix blocks the unfixed original", func(t *testing.T) {
		t.Parallel()

		e := newCLIEnv(t, herdertest.Scenario{})
		packets, agents := shipFixPair("p1", "none")
		packets[1].status = "verify_failed"
		runDir, base, _ := fabricateRun(t, e, "land-fix-failed", packets, agents)
		writeShipResult(t, runDir, "p1", "blocked")
		_, stderr, code := e.run("land", "land-fix-failed")
		if code != 1 || !strings.Contains(stderr, "blocked by ship review") {
			t.Fatalf("exit %d stderr %q, want the failed-fix refusal", code, stderr)
		}
		if got := strings.TrimSpace(git(t, e.repo, "rev-parse", "HEAD")); got != base {
			t.Errorf("HEAD moved on refused landing: %s", got)
		}
		if got := git(t, e.repo, "status", "--porcelain"); got != "" {
			t.Errorf("checkout dirty after refused landing: %q", got)
		}
	})
	t.Run("failed recheck keeps the overlap refusal", func(t *testing.T) {
		t.Parallel()

		e := newCLIEnv(t, herdertest.Scenario{})
		packets, agents := shipFixPair("p1", "failed")
		_, base, _ := fabricateRun(t, e, "land-fix-recheck-failed", packets, agents)
		_, stderr, code := e.run("land", "land-fix-recheck-failed")
		if code != 1 || !strings.Contains(stderr, "both change") {
			t.Fatalf("exit %d stderr %q, want the overlap refusal", code, stderr)
		}
		if got := strings.TrimSpace(git(t, e.repo, "rev-parse", "HEAD")); got != base {
			t.Errorf("HEAD moved on refused overlap: %s", got)
		}
	})
	t.Run("missing recheck keeps the overlap refusal", func(t *testing.T) {
		t.Parallel()

		e := newCLIEnv(t, herdertest.Scenario{})
		packets, agents := shipFixPair("p1", "none")
		_, base, _ := fabricateRun(t, e, "land-fix-no-recheck", packets, agents)
		_, stderr, code := e.run("land", "land-fix-no-recheck")
		if code != 1 || !strings.Contains(stderr, "both change") {
			t.Fatalf("exit %d stderr %q, want the overlap refusal", code, stderr)
		}
		if got := strings.TrimSpace(git(t, e.repo, "rev-parse", "HEAD")); got != base {
			t.Errorf("HEAD moved on refused overlap: %s", got)
		}
	})
	t.Run("name twins without the ship phases keep the normal rules", func(t *testing.T) {
		t.Parallel()

		// Two independent packets named p1 and fix-p1 in an unphased
		// (non-ship) journal: name inference alone must never suppress one.
		t.Run("disjoint both land", func(t *testing.T) {
			t.Parallel()

			e := newCLIEnv(t, herdertest.Scenario{})
			packets := []fakePacket{
				{id: "p1", checks: []string{"true"}, setup: func(t *testing.T, wt string) {
					writeFile(t, filepath.Join(wt, "file.txt"), "p1\n")
				}},
				{id: "fix-p1", checks: []string{"true"}, setup: func(t *testing.T, wt string) {
					writeFile(t, filepath.Join(wt, "other.txt"), "fix\n")
				}},
			}
			fabricateLandRun(t, e, "land-fix-twins-disjoint", packets)
			if _, stderr, code := e.run("land", "land-fix-twins-disjoint"); code != 0 {
				t.Fatalf("land exit %d\n%s", code, stderr)
			}
			if recs := readLandedFile(t, e, "land-fix-twins-disjoint"); len(recs) != 2 {
				t.Errorf("landed.json = %+v, want both independent packets landed", recs)
			}
		})
		t.Run("overlapping still refused", func(t *testing.T) {
			t.Parallel()

			e := newCLIEnv(t, herdertest.Scenario{})
			packets, _ := shipFixPair("p1", "none")
			for i := range packets {
				packets[i].phase = ""
			}
			_, base, _ := fabricateLandRun(t, e, "land-fix-twins-overlap", packets)
			_, stderr, code := e.run("land", "land-fix-twins-overlap")
			if code != 1 || !strings.Contains(stderr, "both change") {
				t.Fatalf("exit %d stderr %q, want the overlap refusal", code, stderr)
			}
			if got := strings.TrimSpace(git(t, e.repo, "rev-parse", "HEAD")); got != base {
				t.Errorf("HEAD moved on refused overlap: %s", got)
			}
		})
	})
	t.Run("fix-prefixed packet id pairs with its fix-fix replacement", func(t *testing.T) {
		t.Parallel()

		e := newCLIEnv(t, herdertest.Scenario{})
		packets, agents := shipFixPair("fix-auth", "")
		runDir, _, _ := fabricateRun(t, e, "land-fix-prefixed", packets, agents)
		writeShipResult(t, runDir, "fix-auth", "ready")
		if _, stderr, code := e.run("land", "land-fix-prefixed"); code != 0 {
			t.Fatalf("land exit %d\n%s", code, stderr)
		}
		recs := readLandedFile(t, e, "land-fix-prefixed")
		if len(recs) != 1 || recs[0].PacketID != "fix-fix-auth" {
			t.Errorf("landed.json = %+v, want exactly the fix-fix-auth record", recs)
		}
		if data, _ := os.ReadFile(filepath.Join(e.repo, "file.txt")); string(data) != "fixed-fix-auth\n" {
			t.Errorf("file.txt = %q, want the fix content", data)
		}
	})
	t.Run("explicit --packet selection is untouched", func(t *testing.T) {
		t.Parallel()

		e := newCLIEnv(t, herdertest.Scenario{})
		packets, agents := shipFixPair("p1", "")
		runDir, base, _ := fabricateRun(t, e, "land-fix-explicit", packets, agents)
		writeShipResult(t, runDir, "p1", "ready")
		// Naming both explicitly still refuses on the overlap.
		_, stderr, code := e.run("land", "land-fix-explicit", "--packet", "p1", "--packet", "fix-p1")
		if code != 1 || !strings.Contains(stderr, "both change") {
			t.Fatalf("explicit both: exit %d stderr %q, want the overlap refusal", code, stderr)
		}
		// The original alone still lands when picked explicitly, even though
		// the automatic path would have superseded it.
		_, stderr, code = e.run("land", "land-fix-explicit", "--packet", "p1")
		if code != 0 {
			t.Fatalf("explicit p1: exit %d\n%s", code, stderr)
		}
		if data, _ := os.ReadFile(filepath.Join(e.repo, "file.txt")); string(data) != "p1\n" {
			t.Errorf("file.txt = %q, want the original content", data)
		}
		if got := strings.TrimSpace(git(t, e.repo, "rev-parse", "HEAD")); got != base {
			t.Errorf("HEAD moved in uncommitted mode: %s", got)
		}
	})
	t.Run("unrelated overlapping packets still fail closed", func(t *testing.T) {
		t.Parallel()

		e := newCLIEnv(t, herdertest.Scenario{})
		packets := []fakePacket{
			{id: "p1", checks: []string{"true"}, setup: func(t *testing.T, wt string) {
				writeFile(t, filepath.Join(wt, "file.txt"), "p1\n")
			}},
			{id: "p2", checks: []string{"true"}, setup: func(t *testing.T, wt string) {
				writeFile(t, filepath.Join(wt, "file.txt"), "p2\n")
			}},
		}
		_, base, _ := fabricateLandRun(t, e, "land-fix-unrelated", packets)
		_, stderr, code := e.run("land", "land-fix-unrelated")
		if code != 1 || !strings.Contains(stderr, "both change") {
			t.Fatalf("exit %d stderr %q, want the overlap refusal", code, stderr)
		}
		if got := strings.TrimSpace(git(t, e.repo, "rev-parse", "HEAD")); got != base {
			t.Errorf("HEAD moved on refused overlap: %s", got)
		}
		if got := git(t, e.repo, "status", "--porcelain"); got != "" {
			t.Errorf("checkout dirty after refused landing: %q", got)
		}
	})
}

// TestLandShipFixEndToEnd drives a REAL ship.star run through the stub
// herder — implement, blocking review, fix pass, approving recheck — and
// then lands it. The engine's own journal must carry the phase and label
// structure the supersession reads, and drover land must select ONLY fix-p1.
// This pins the feature against the engine's actual journal shape, not a
// fabricated one.
// TestLandBlockedPerPacketShipRefusesAutoLand (C9): under review_scope
// "per_packet" the ship verdict alone decides a packet, so a VERIFIED PASSING
// implementation that ship still blocked (no fix round ran: `fixed: false`,
// block_reason "reviewer_failed") must never auto-land on the strength of its
// verify receipt — a review verdict cannot be inferred from a passing verify.
// Explicit --packet selection stays the operator's override and still lands it.
func TestLandBlockedPerPacketShipRefusesAutoLand(t *testing.T) {
	t.Parallel()
	t.Run("automatic land refuses, explicit --packet still lands", func(t *testing.T) {
		t.Parallel()

		e := newCLIEnv(t, herdertest.Scenario{})
		// One passing packet with NO fix round: the fix pair's fix packet is
		// simply absent from the journal, exactly as a run blocked before its
		// fix round looks.
		packets := []fakePacket{
			{id: "p1", phase: "implement", checks: []string{"true"}, setup: func(t *testing.T, wt string) {
				writeFile(t, filepath.Join(wt, "file.txt"), "p1\n")
			}},
		}
		agents := []fakeAgentCall{
			{label: "review-p1-astra", phase: "review"},
			{label: "review-p1-neon", phase: "review"},
		}
		runDir, base, _ := fabricateRun(t, e, "land-blocked-perpkt", packets, agents)
		writeShipResultVerdict(t, runDir, "p1", "blocked", false, "reviewer_failed")

		_, stderr, code := e.run("land", "land-blocked-perpkt")
		if code != 1 || !strings.Contains(stderr, "blocked by ship review") {
			t.Fatalf("automatic land exit %d stderr %q, want the blocked-by-ship refusal", code, stderr)
		}
		if got := strings.TrimSpace(git(t, e.repo, "rev-parse", "HEAD")); got != base {
			t.Errorf("HEAD moved on refused landing: %s", got)
		}
		if got := git(t, e.repo, "status", "--porcelain"); got != "" {
			t.Errorf("checkout dirty after refused landing: %q", got)
		}
		// The blocking verdict names the packet, so the operator knows which
		// --packet to pass.
		if !strings.Contains(stderr, "packet p1 is blocked by ship review") {
			t.Errorf("stderr %q, want it to name packet p1", stderr)
		}

		// Explicit selection is the override: it still lands the verified head.
		_, stderr, code = e.run("land", "land-blocked-perpkt", "--packet", "p1")
		if code != 0 {
			t.Fatalf("explicit --packet land exit %d\n%s", code, stderr)
		}
		if data, _ := os.ReadFile(filepath.Join(e.repo, "file.txt")); string(data) != "p1\n" {
			t.Errorf("file.txt = %q, want the explicitly selected packet's content", data)
		}
	})
	t.Run("an implement_failed verdict keeps the ordinary selection rules", func(t *testing.T) {
		t.Parallel()

		e := newCLIEnv(t, herdertest.Scenario{})
		// A second, independent passing packet pairs with an implement_failed
		// verdict: that packet never reached review, so it must not refuse the
		// auto-land of the sibling that DID clear.
		packets := []fakePacket{
			{id: "ok1", phase: "implement", checks: []string{"true"}, setup: func(t *testing.T, wt string) {
				writeFile(t, filepath.Join(wt, "ok\n"), "ok\n")
			}},
		}
		runDir, _, _ := fabricateRun(t, e, "land-implement-failed", packets, nil)
		writeShipResultVerdict(t, runDir, "ok1", "blocked", false, "implement_failed")
		// The single head's receipt is landable, so the packet lands: the
		// implement_failed verdict is not a review refusal.
		_, stderr, code := e.run("land", "land-implement-failed")
		if code != 0 {
			t.Fatalf("land exit %d stderr %q, want the ordinary landing (implement_failed is not a review refusal)", code, stderr)
		}
	})
}

func TestLandShipFixEndToEnd(t *testing.T) {
	t.Parallel()
	reviewReport := "Review done.\n\n```json\n" +
		`{"verdict":"changes_requested","findings":[{"id":"F1","severity":"P1","blocking":true,"location":"file.txt:1","summary":"Bug in file"}]}` +
		"\n```\n"
	recheckReport := "Recheck done.\n\n```json\n" +
		`{"verdict":"approve","unresolved":[],"summary":"closed"}` +
		"\n```\n"
	changed := []string{"file.txt"}
	sc := herdertest.Scenario{Rules: []herdertest.Rule{
		// The packet implement (model pm -> vibe) and its fix (fix_model fm
		// -> codex) each edit file.txt in their managed worktree.
		{Cmd: "dispatch", Match: map[string]string{"executor": "vibe"}, CreateRun: true, SetState: "finished",
			WorktreeEdits: []herdertest.FileEdit{{Path: "file.txt", Content: "p1\n"}}},
		{Cmd: "dispatch", Match: map[string]string{"executor": "codex"}, CreateRun: true, SetState: "finished",
			WorktreeEdits: []herdertest.FileEdit{{Path: "file.txt", Content: "fixed\n"}}},
		// Both reviewers sit on claude: the first two dispatches are the
		// review stage (blocking finding), the next two the recheck stage
		// (approval). Stage order in ship.star guarantees the sequence.
		{Cmd: "dispatch", Match: map[string]string{"executor": "claude"}, Limit: 2, CreateRun: true, SetState: "finished", SetReport: reviewReport},
		{Cmd: "dispatch", Match: map[string]string{"executor": "claude"}, CreateRun: true, SetState: "finished", SetReport: recheckReport},
		// Authoritative changed_files on every verify reply so the receipts
		// mint their TreeOID and land trusts them without a combined verify.
		{Cmd: "verify", ChangedFiles: &changed},
	}}
	e := newCLIEnv(t, sc)
	argsPath := filepath.Join(t.TempDir(), "args.json")
	writeFile(t, argsPath, `{
		"packets": [{"id": "p1", "prompt": "Edit file.txt.", "model": "pm", "paths": ["file.txt"], "checks": ["true"]}],
		"fix_model": "fm",
		"review": {"members": [{"model": "ra"}, {"model": "rb"}]}
	}`)
	_, stderr, code := e.run("run", "ship", "--repo", e.repo, "--args", argsPath,
		"--route", "pm=vibe:v1", "--route", "fm=codex:c1", "--route", "ra=claude:a1", "--route", "rb=claude:b1")
	if code != 0 {
		t.Fatalf("ship run exit %d\nstderr: %s", code, stderr)
	}
	runID := runIDFrom(t, stderr)
	runDir := e.runDir()
	// The run derived its title from args.packets and finished ready.
	if m := e.readMeta(t, runDir); m["title"] != "ship: p1" {
		t.Errorf("meta title %v, want %q", m["title"], "ship: p1")
	}
	var result struct {
		Ready   []string `json:"ready"`
		Blocked []string `json:"blocked"`
	}
	if data, err := os.ReadFile(filepath.Join(runDir, "result.json")); err != nil {
		t.Fatal(err)
	} else if err := json.Unmarshal(data, &result); err != nil {
		t.Fatal(err)
	}
	if len(result.Ready) != 1 || result.Ready[0] != "p1" || len(result.Blocked) != 0 {
		t.Fatalf("result ready %v blocked %v, want ready [p1]", result.Ready, result.Blocked)
	}
	// The real journal carries the ship phase/label structure the
	// supersession reads: p1 in "implement", fix-p1 in "fix", the review
	// and recheck agent calls in their phases.
	journal, err := os.ReadFile(filepath.Join(runDir, "journal.jsonl"))
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{
		`"label":"p1","phase":"implement","kind":"direct"`,
		`"label":"fix-p1","phase":"fix","kind":"direct"`,
		`"label":"review-p1-`, `"phase":"review"`,
		`"label":"recheck-p1-`, `"phase":"recheck"`,
	} {
		if !strings.Contains(string(journal), want) {
			t.Errorf("journal missing %s\n%s", want, journal)
		}
	}
	// Land with no --packet: ONLY fix-p1 lands, carrying the fix content.
	_, stderr, code = e.run("land", runID)
	if code != 0 {
		t.Fatalf("land exit %d\n%s", code, stderr)
	}
	if data, _ := os.ReadFile(filepath.Join(e.repo, "file.txt")); string(data) != "fixed\n" {
		t.Errorf("file.txt = %q, want the fix content", data)
	}
	recs := readLandedFile(t, e, runID)
	if len(recs) != 1 || recs[0].PacketID != "fix-p1" || recs[0].Status != "landed" {
		t.Errorf("landed.json = %+v, want exactly one landed fix-p1 record", recs)
	}
	// A re-land must not resurrect the superseded p1 on top of the fix.
	_, stderr, code = e.run("land", runID)
	if code != 1 || !strings.Contains(stderr, "superseded") {
		t.Errorf("re-land exit %d stderr %q, want the supersession refusal", code, stderr)
	}
	if data, _ := os.ReadFile(filepath.Join(e.repo, "file.txt")); string(data) != "fixed\n" {
		t.Errorf("file.txt = %q after re-land, want the fix content untouched", data)
	}
}

// TestLandProgressLines: normal mode emits one single-line progress message
// per slow stage on stderr, so a monorepo run never sits silent; --json
// leaves both streams spotless.
func TestLandProgressLines(t *testing.T) {
	t.Parallel()

	e, _, _ := landTwoPacketEnv(t, "land-progress")
	_, stderr, code := e.run("land", "land-progress", "--clean")
	if code != 0 {
		t.Fatalf("land exit %d\n%s", code, stderr)
	}
	for _, want := range []string{
		"drover land: planning 2 packet(s) onto",
		"drover land: composing tree (alpha)...",
		"drover land: composing tree (beta)...",
		"drover land: creating verification worktree...",
		"drover land: running combined checks (4 check(s))...",
		"drover land: updating ",
		"drover land: cleaning worktree herder-alpha...",
		"drover land: cleaning worktree herder-beta...",
	} {
		if !strings.Contains(stderr, want) {
			t.Errorf("stderr missing progress %q\n%s", want, stderr)
		}
	}
	e2, _, _ := landTwoPacketEnv(t, "land-progress-json")
	stdout, jstderr, code := e2.run("land", "land-progress-json", "--clean", "--json")
	var out map[string]any
	if code != 0 || json.Unmarshal([]byte(strings.TrimSpace(stdout)), &out) != nil || jstderr != "" {
		t.Errorf("--json: exit %d, stderr %q, stdout %q; want exit 0, silent stderr, pure JSON", code, jstderr, stdout)
	}
}

// TestLandMonorepoTimeouts: the temp verification worktree removal and the
// per-packet clean are bounded by 2 minutes, not the old 15s and 30s.
func TestLandMonorepoTimeouts(t *testing.T) {
	t.Parallel()
	if landRemoveWorktreeTimeout != 2*time.Minute || landCleanTimeout != 2*time.Minute {
		t.Errorf("land timeouts = %v / %v, want 2m each", landRemoveWorktreeTimeout, landCleanTimeout)
	}
}

// TestLandMessageUsageAndCommit: -m is refused (exit 2) without
// --commit/--squash, when blank, and with --commit on a multi-packet landing;
// it sets the squash and single-packet commit subject; and an args.json
// per-packet commit_message is honored when no --message is given.
func TestLandMessageUsageAndCommit(t *testing.T) {
	t.Parallel()

	e, _, _ := landTwoPacketEnv(t, "land-message-usage")
	for _, tc := range []struct {
		args []string
		want string
	}{
		{[]string{"land", "land-message-usage", "-m", "custom"}, "--message requires --commit or --squash"},
		{[]string{"land", "land-message-usage", "--commit", "-m", "   "}, "--message must not be blank"},
		{[]string{"land", "land-message-usage", "--commit", "-m", "custom"}, "ambiguous"},
	} {
		if _, stderr, code := e.run(tc.args...); code != 2 || !strings.Contains(stderr, tc.want) {
			t.Errorf("%v: exit %d stderr %q, want exit 2 naming %q", tc.args, code, stderr, tc.want)
		}
	}

	es, _, _ := landTwoPacketEnv(t, "land-msg-squash")
	if _, stderr, code := es.run("land", "land-msg-squash", "--squash", "-m", "custom squash subject"); code != 0 {
		t.Fatalf("squash exit %d\n%s", code, stderr)
	}
	if got := strings.TrimSpace(git(t, es.repo, "log", "--format=%s", "-1")); got != "custom squash subject" {
		t.Errorf("squash commit subject = %q", got)
	}

	ec := newCLIEnv(t, herdertest.Scenario{})
	fabricateLandRun(t, ec, "land-msg-commit", []fakePacket{{id: "alpha", checks: []string{"true"}, setup: func(t *testing.T, wt string) {
		writeFile(t, filepath.Join(wt, "a.txt"), "A\n")
	}}})
	if _, stderr, code := ec.run("land", "land-msg-commit", "--commit", "-m", "single packet subject"); code != 0 {
		t.Fatalf("commit exit %d\n%s", code, stderr)
	}
	if got := strings.TrimSpace(git(t, ec.repo, "log", "--format=%s", "-1")); got != "single packet subject" {
		t.Errorf("commit subject = %q", got)
	}

	ea, _, _ := landTwoPacketEnv(t, "land-msg-args")
	mustWrite(t, filepath.Join(runDirPath(ea.stateDir, "land-msg-args"), "args.json"),
		[]byte(`{"packets":[{"id":"alpha","commit_message":"alpha from args"},{"id":"beta","commit_message":"beta from args"}]}`))
	if _, stderr, code := ea.run("land", "land-msg-args", "--commit"); code != 0 {
		t.Fatalf("args commit exit %d\n%s", code, stderr)
	}
	log := git(t, ea.repo, "log", "--format=%s", "-3")
	if !strings.Contains(log, "alpha from args") || !strings.Contains(log, "beta from args") {
		t.Errorf("args.json commit_message not honored:\n%s", log)
	}
}

// TestLandFlatCommitMessage: a flat single-packet one-liner saves no packets
// list in args.json, so its top-level commit_message is keyed by the flat id
// (default "packet") and honored on a --commit landing; an explicit --message
// still wins over it.
func TestLandFlatCommitMessage(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct{ name, runID, packetID, argsJSON, want string }{
		{"default id", "land-flat-msg-default", "packet",
			`{"prompt": "Implement the fee change.", "paths": ["a"], "checks": ["true"], "commit_message": "flat subject from args"}`,
			"flat subject from args"},
		{"explicit id", "land-flat-msg-id", "solo",
			`{"prompt": "Implement the fee change.", "paths": ["a"], "checks": ["true"], "id": "solo", "commit_message": "solo subject from args"}`,
			"solo subject from args"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			e := newCLIEnv(t, herdertest.Scenario{})
			runDir, _, _ := fabricateLandRun(t, e, tc.runID, []fakePacket{{id: tc.packetID, checks: []string{"true"}, setup: func(t *testing.T, wt string) {
				writeFile(t, filepath.Join(wt, "a.txt"), "A\n")
			}}})
			mustWrite(t, filepath.Join(runDir, "args.json"), []byte(tc.argsJSON))
			if _, stderr, code := e.run("land", tc.runID, "--commit"); code != 0 {
				t.Fatalf("land --commit exit %d\n%s", code, stderr)
			}
			if got := strings.TrimSpace(git(t, e.repo, "log", "--format=%s", "-1")); got != tc.want {
				t.Errorf("commit subject = %q, want %q", got, tc.want)
			}
		})
	}
	t.Run("explicit --message wins", func(t *testing.T) {
		t.Parallel()

		e := newCLIEnv(t, herdertest.Scenario{})
		runDir, _, _ := fabricateLandRun(t, e, "land-flat-msg-override", []fakePacket{{id: "packet", checks: []string{"true"}, setup: func(t *testing.T, wt string) {
			writeFile(t, filepath.Join(wt, "a.txt"), "A\n")
		}}})
		mustWrite(t, filepath.Join(runDir, "args.json"),
			[]byte(`{"prompt": "Implement the fee change.", "paths": ["a"], "checks": ["true"], "commit_message": "flat subject from args"}`))
		if _, stderr, code := e.run("land", "land-flat-msg-override", "--commit", "-m", "explicit wins"); code != 0 {
			t.Fatalf("land --commit -m exit %d\n%s", code, stderr)
		}
		if got := strings.TrimSpace(git(t, e.repo, "log", "--format=%s", "-1")); got != "explicit wins" {
			t.Errorf("commit subject = %q, want the explicit --message", got)
		}
	})
}
