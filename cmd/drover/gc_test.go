package main

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/Shaance/drover/internal/herdertest"
	"github.com/Shaance/drover/internal/proc"
)

// gcRunEnv is a CLI environment with a known state dir whose run directories
// the test crafts directly. It returns the env and the runs directory.
func gcRunEnv(t *testing.T) (*cliEnv, string) {
	t.Helper()
	e := newCLIEnv(t, herdertest.Scenario{})
	t.Setenv("DROVER_STATE_DIR", e.stateDir)
	dir := runsDir(e.stateDir)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	return e, dir
}

// gcRunDir writes a finished run directory with the given status, timestamps
// and payload bytes, returning its directory.
func gcRunDir(t *testing.T, e *cliEnv, id, status, started, finished string, payload int) string {
	t.Helper()
	runDir := craftRun(t, e, id, &meta{Status: status, ScriptName: "swarm.star", Repo: e.repo,
		Started: started, Finished: finished})
	if payload > 0 {
		mustWrite(t, filepath.Join(runDir, "result.json"), bytes.Repeat([]byte("x"), payload))
	}
	return runDir
}

// stampAge renders an age as an RFC3339Nano timestamp relative to now.
func stampAge(d time.Duration) string { return time.Now().Add(-d).UTC().Format(time.RFC3339Nano) }

// runRm runs cmdRm in-process (the command is not in cliRoot yet) and returns
// its stdout, stderr and exit code.
func runRm(args ...string) (string, string, int) {
	var stdout, stderr bytes.Buffer
	code := cmdRm(args, &stdout, &stderr)
	return stdout.String(), stderr.String(), code
}

// runGC runs cmdGC in-process and returns its stdout, stderr and exit code.
func runGC(args ...string) (string, string, int) {
	var stdout, stderr bytes.Buffer
	code := cmdGC(args, &stdout, &stderr)
	return stdout.String(), stderr.String(), code
}

func decodeGC(t *testing.T, stdout string) gcResult {
	t.Helper()
	var res gcResult
	if err := json.Unmarshal([]byte(stdout), &res); err != nil {
		t.Fatalf("gc json %q: %v", stdout, err)
	}
	return res
}

func TestParseAgeDuration(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		in   string
		want time.Duration
	}{
		{"0", 0},
		{"0s", 0},
		{"30s", 30 * time.Second},
		{"45m", 45 * time.Minute},
		{"24h", 24 * time.Hour},
		{"7d", 7 * 24 * time.Hour},
		{"2w", 14 * 24 * time.Hour},
	} {
		got, err := parseAgeDuration(tc.in)
		if err != nil || got != tc.want {
			t.Errorf("parseAgeDuration(%q) = %v, %v; want %v", tc.in, got, err, tc.want)
		}
	}
	for _, bad := range []string{"", "d", "w", "-1d", "+7d", "7", "7x", "1.5d", "7 d", "abc", "d7"} {
		if got, err := parseAgeDuration(bad); err == nil {
			t.Errorf("parseAgeDuration(%q) = %v, want an error", bad, got)
		}
	}
	// A bad --older-than is a usage error (exit 2).
	if _, stderr, code := runGC("--older-than", "7x"); code != 2 || !strings.Contains(stderr, "--older-than") {
		t.Errorf("bad --older-than: exit %d stderr %q, want exit 2 naming the flag", code, stderr)
	}
}

// TestCmdRmRemovesFinishedRun: a finished unlocked run is removed, reported in
// text and JSON, and its directory is gone.
func TestCmdRmRemovesFinishedRun(t *testing.T) {
	e, dir := gcRunEnv(t)
	gcRunDir(t, e, "run-ok", "ok", stampAge(48*time.Hour), stampAge(47*time.Hour), 128)

	stdout, stderr, code := runRm("--json", "run-ok")
	if code != 0 {
		t.Fatalf("rm exit %d stderr %q", code, stderr)
	}
	res := decodeGC(t, stdout)
	if res.DryRun || len(res.Removed) != 1 || res.Removed[0].RunID != "run-ok" ||
		res.Removed[0].Bytes < 128 || res.BytesReclaimed != res.Removed[0].Bytes {
		t.Errorf("rm result %+v, want one run-ok of at least 128 bytes", res)
	}
	if len(res.Skipped) != 0 {
		t.Errorf("skipped %+v, want none", res.Skipped)
	}
	if _, err := os.Lstat(filepath.Join(dir, "run-ok")); !os.IsNotExist(err) {
		t.Errorf("run directory survived removal: %v", err)
	}
}

// TestCmdRmMultipleIDs: several run IDs are handled in one pass; one skipped
// run makes the whole command exit 1 while the other is still removed.
func TestCmdRmMultipleIDs(t *testing.T) {
	e, dir := gcRunEnv(t)
	gcRunDir(t, e, "run-a", "ok", stampAge(2*time.Hour), stampAge(time.Hour), 8)
	gcRunDir(t, e, "run-b", "ok", stampAge(2*time.Hour), stampAge(time.Hour), 8)
	orphan := craftRun(t, e, "run-orphan", &meta{Status: "running", Started: stampAge(time.Hour)})

	stdout, _, code := runRm("--json", "run-a", "run-orphan", "run-b")
	if code != 1 {
		t.Errorf("rm with one skipped run: exit %d, want 1", code)
	}
	res := decodeGC(t, stdout)
	if len(res.Removed) != 2 || len(res.Skipped) != 1 || res.Skipped[0].RunID != "run-orphan" {
		t.Errorf("result %+v, want run-a and run-b removed and run-orphan skipped", res)
	}
	for _, id := range []string{"run-a", "run-b"} {
		if _, err := os.Lstat(filepath.Join(dir, id)); !os.IsNotExist(err) {
			t.Errorf("%s survived removal: %v", id, err)
		}
	}
	if _, err := os.Lstat(orphan); err != nil {
		t.Errorf("skipped orphan was removed: %v", err)
	}
	if _, _, code := runRm("run-a", "run-a"); code != 2 {
		t.Errorf("duplicate ID: exit %d, want 2", code)
	}
}

// TestCmdRmRefusesLiveLockedRun: a run whose lock is held is refused even with
// --force, and its directory survives.
func TestCmdRmRefusesLiveLockedRun(t *testing.T) {
	e, dir := gcRunEnv(t)
	runDir := gcRunDir(t, e, "run-live", "running", stampAge(time.Minute), "", 64)
	lock, err := proc.TryLock(lockPath(runDir))
	if err != nil {
		t.Fatal(err)
	}
	defer lock.Close()

	for _, args := range [][]string{{"run-live"}, {"--force", "run-live"}} {
		stdout, _, code := runRm(append([]string{"--json"}, args...)...)
		if code != 1 {
			t.Errorf("rm %v: exit %d, want 1", args, code)
		}
		res := decodeGC(t, stdout)
		if len(res.Removed) != 0 || len(res.Skipped) != 1 || res.Skipped[0].Reason != skipLive {
			t.Errorf("rm %v: result %+v, want one live skip", args, res)
		}
	}
	if _, err := os.Lstat(filepath.Join(dir, "run-live")); err != nil {
		t.Errorf("live run directory removed: %v", err)
	}
}

// TestCmdRmRefusesUnsafeAndPending: orphaned (status running, free lock),
// interrupted, pending landed.json and corrupt landed.json all refuse without
// --force and delete with it.
func TestCmdRmRefusesUnsafeAndPending(t *testing.T) {
	e, dir := gcRunEnv(t)
	// Orphaned: status still "running" with a free lock.
	orphan := craftRun(t, e, "run-orphan", &meta{Status: "running", Started: stampAge(time.Hour)})
	interrupted := craftRun(t, e, "run-int", &meta{Status: "interrupted", Started: stampAge(time.Hour)})
	pending := gcRunDir(t, e, "run-pend", "ok", stampAge(time.Hour), stampAge(time.Hour), 16)
	if err := writeLanded(pending, []landedRecord{{Status: "pending", TargetRef: "refs/heads/main"}}); err != nil {
		t.Fatal(err)
	}
	corruptLanded := gcRunDir(t, e, "run-badland", "ok", stampAge(time.Hour), stampAge(time.Hour), 16)
	mustWrite(t, filepath.Join(corruptLanded, "landed.json"), []byte("{not json"))
	corruptMeta := filepath.Join(dir, "run-badmeta")
	mustMkdir(t, corruptMeta)
	mustWrite(t, filepath.Join(corruptMeta, "meta.json"), []byte("{not json"))

	for _, tc := range []struct{ id, reason string }{
		{"run-orphan", skipUnsafe},
		{"run-int", skipUnsafe},
		{"run-pend", skipPending},
		{"run-badland", skipPending},
		{"run-badmeta", skipCorrupt},
	} {
		stdout, _, code := runRm("--json", tc.id)
		if code != 1 {
			t.Errorf("rm %s: exit %d, want 1", tc.id, code)
		}
		res := decodeGC(t, stdout)
		if len(res.Skipped) != 1 || res.Skipped[0].Reason != tc.reason {
			t.Errorf("rm %s: skipped %+v, want one %s skip", tc.id, res.Skipped, tc.reason)
		}
	}
	// Every refused directory still exists.
	for _, d := range []string{orphan, interrupted, pending, corruptLanded, corruptMeta} {
		if _, err := os.Lstat(d); err != nil {
			t.Errorf("%s removed before --force: %v", d, err)
		}
	}
	// --force deletes them all.
	for _, id := range []string{"run-orphan", "run-int", "run-pend", "run-badland", "run-badmeta"} {
		stdout, stderr, code := runRm("--force", "--json", id)
		if code != 0 {
			t.Fatalf("rm --force %s: exit %d stderr %q", id, code, stderr)
		}
		if res := decodeGC(t, stdout); len(res.Removed) != 1 {
			t.Errorf("rm --force %s: result %+v, want one removal", id, res)
		}
		if _, err := os.Lstat(filepath.Join(dir, id)); !os.IsNotExist(err) {
			t.Errorf("%s survived --force: %v", id, err)
		}
	}
}

// TestCmdRmRefusesSymlinkAndBadID: a symlinked run directory and a traversal
// run ID are refused, and the symlink target survives.
func TestCmdRmRefusesSymlinkAndBadID(t *testing.T) {
	_, dir := gcRunEnv(t)
	outside := t.TempDir()
	mustWrite(t, filepath.Join(outside, "keep.txt"), []byte("keep"))
	link := filepath.Join(dir, "run-link")
	if err := os.Symlink(outside, link); err != nil {
		t.Skipf("symlinks not available: %v", err)
	}
	stdout, _, code := runRm("--json", "run-link")
	if code != 1 {
		t.Errorf("symlinked run: exit %d, want 1", code)
	}
	if res := decodeGC(t, stdout); len(res.Skipped) != 1 || res.Skipped[0].Reason != skipSymlink {
		t.Errorf("symlinked run: skipped %+v, want one symlink skip", res.Skipped)
	}
	if _, err := os.Lstat(link); err != nil {
		t.Errorf("symlink removed: %v", err)
	}
	if _, err := os.Stat(filepath.Join(outside, "keep.txt")); err != nil {
		t.Errorf("symlink target damaged: %v", err)
	}
	// A bad run ID is a usage error before any filesystem work.
	for _, bad := range []string{"../escape", "a/b", ".."} {
		if _, stderr, code := runRm(bad); code != 2 || !strings.Contains(stderr, "invalid run ID") {
			t.Errorf("rm %q: exit %d stderr %q, want exit 2 naming the invalid ID", bad, code, stderr)
		}
	}
	if _, _, code := runRm(); code != 2 {
		t.Errorf("rm with no run IDs: exit %d, want 2", code)
	}
}

// TestCmdGCAgeAndKeep: a run is eligible only when older than --older-than AND
// outside the newest --keep runs, ordered by Finished, then Started, then
// meta.json's mtime — never the directory's mtime.
func TestCmdGCAgeAndKeep(t *testing.T) {
	e, dir := gcRunEnv(t)
	// Three old runs by Finished, with a fresh directory mtime on the oldest so
	// a directory-mtime reading would keep it.
	old1 := gcRunDir(t, e, "run-old1", "ok", stampAge(72*time.Hour), stampAge(70*time.Hour), 8)
	gcRunDir(t, e, "run-old2", "ok", stampAge(60*time.Hour), stampAge(58*time.Hour), 8)
	gcRunDir(t, e, "run-old3", "ok", stampAge(50*time.Hour), stampAge(48*time.Hour), 8)
	// A run with no Finished falls back to Started.
	gcRunDir(t, e, "run-started", "ok", stampAge(40*time.Hour), "", 8)
	// Two recent runs, one of them the newest overall.
	gcRunDir(t, e, "run-recent1", "ok", stampAge(3*time.Hour), stampAge(2*time.Hour), 8)
	gcRunDir(t, e, "run-recent2", "ok", stampAge(time.Hour), stampAge(30*time.Minute), 8)
	// Touch the oldest run's directory so its mtime is now.
	now := time.Now()
	if err := os.Chtimes(old1, now, now); err != nil {
		t.Fatal(err)
	}

	// Older than 24h, keep the newest 2: the two recent runs are inside keep,
	// the four old ones are eligible.
	stdout, stderr, code := runGC("--older-than", "24h", "--keep", "2", "--json")
	if code != 0 {
		t.Fatalf("gc exit %d stderr %q", code, stderr)
	}
	res := decodeGC(t, stdout)
	got := map[string]bool{}
	for _, r := range res.Removed {
		got[r.RunID] = true
	}
	for _, id := range []string{"run-old1", "run-old2", "run-old3", "run-started"} {
		if !got[id] {
			t.Errorf("removed %v, want %s pruned (older than 24h and outside keep 2)", res.Removed, id)
		}
	}
	for _, id := range []string{"run-recent1", "run-recent2"} {
		if got[id] {
			t.Errorf("removed %v, want %s kept by --keep 2", res.Removed, id)
		}
	}
	// The recent runs survive on disk; the old ones are gone.
	for _, id := range []string{"run-recent1", "run-recent2"} {
		if _, err := os.Lstat(filepath.Join(dir, id)); err != nil {
			t.Errorf("%s pruned: %v", id, err)
		}
	}

	// --keep 0 disables the keep gate; --older-than 0 disables the age gate.
	stdout, _, code = runGC("--older-than", "0s", "--keep", "0", "--dry-run", "--json")
	if code != 0 {
		t.Fatalf("gc zero gates exit %d", code)
	}
	if res := decodeGC(t, stdout); len(res.Removed) != 2 {
		t.Errorf("gc with both gates disabled: removed %+v, want both remaining runs eligible", res.Removed)
	}
}

// TestCmdGCDryRun: --dry-run reports exact bytes and leaves every file intact.
func TestCmdGCDryRun(t *testing.T) {
	e, dir := gcRunEnv(t)
	runDir := gcRunDir(t, e, "run-old", "ok", stampAge(48*time.Hour), stampAge(47*time.Hour), 512)
	mustWrite(t, filepath.Join(runDir, "journal.jsonl"), []byte("{\"type\":\"settle\"}\n"))

	// A live locked run is reported skipped by a dry run too, which probes the
	// lock read-only instead of taking it.
	live := gcRunDir(t, e, "run-live", "running", stampAge(48*time.Hour), "", 32)
	lock, err := proc.TryLock(lockPath(live))
	if err != nil {
		t.Fatal(err)
	}
	defer lock.Close()

	stdout, stderr, code := runGC("--older-than", "24h", "--keep", "0", "--dry-run", "--json")
	if code != 0 {
		t.Fatalf("gc --dry-run exit %d stderr %q", code, stderr)
	}
	if res := decodeGC(t, stdout); len(res.Skipped) != 1 || res.Skipped[0].RunID != "run-live" || res.Skipped[0].Reason != skipLive {
		t.Errorf("dry-run skipped %+v, want the live run refused", res.Skipped)
	}
	if err := lock.Close(); err != nil {
		t.Fatal(err)
	}
	if err := os.RemoveAll(live); err != nil {
		t.Fatal(err)
	}

	stdout, stderr, code = runGC("--older-than", "24h", "--keep", "0", "--dry-run", "--json")
	if code != 0 {
		t.Fatalf("gc --dry-run exit %d stderr %q", code, stderr)
	}
	res := decodeGC(t, stdout)
	if !res.DryRun || len(res.Removed) != 1 {
		t.Fatalf("dry-run result %+v, want one dry-run removal", res)
	}
	if res.BytesReclaimed <= 512 {
		t.Errorf("dry-run bytes %d, want the payload plus meta.json", res.BytesReclaimed)
	}
	// Every file still exists at its exact size.
	fi, err := os.Stat(filepath.Join(runDir, "result.json"))
	if err != nil || fi.Size() != 512 {
		t.Errorf("dry-run touched result.json: %v", err)
	}
	// A real run afterward reclaims at least the dry-run's bytes.
	stdout, _, code = runGC("--older-than", "24h", "--keep", "0", "--json")
	if code != 0 {
		t.Fatalf("gc exit %d", code)
	}
	if real := decodeGC(t, stdout); real.BytesReclaimed < res.BytesReclaimed {
		t.Errorf("real gc reclaimed %d bytes, dry-run reported %d", real.BytesReclaimed, res.BytesReclaimed)
	}
	if _, err := os.Lstat(filepath.Join(dir, "run-old")); !os.IsNotExist(err) {
		t.Errorf("run-old survived a real gc: %v", err)
	}
}

// TestCmdGCForceRefusesLiveRun: --force prunes orphaned and pending-landing runs but still refuses live runs
// but still refuses a live locked run, which appears in skipped_live.
func TestCmdGCForceRefusesLiveRun(t *testing.T) {
	e, dir := gcRunEnv(t)
	live := gcRunDir(t, e, "run-live", "running", stampAge(72*time.Hour), "", 32)
	lock, err := proc.TryLock(lockPath(live))
	if err != nil {
		t.Fatal(err)
	}
	defer lock.Close()
	orphan := craftRun(t, e, "run-orphan", &meta{Status: "running", Started: stampAge(72 * time.Hour)})
	pending := gcRunDir(t, e, "run-pend", "ok", stampAge(72*time.Hour), stampAge(70*time.Hour), 32)
	if err := writeLanded(pending, []landedRecord{{Status: "pending", TargetRef: "refs/heads/main"}}); err != nil {
		t.Fatal(err)
	}

	stdout, _, code := runGC("--older-than", "24h", "--keep", "0", "--force", "--json")
	if code != 0 {
		t.Fatalf("gc --force exit %d", code)
	}
	res := decodeGC(t, stdout)
	removed := map[string]bool{}
	for _, r := range res.Removed {
		removed[r.RunID] = true
	}
	if !removed["run-orphan"] || !removed["run-pend"] {
		t.Errorf("removed %v, want the orphan and pending run pruned with --force", res.Removed)
	}
	if removed["run-live"] {
		t.Errorf("removed %v, want the live locked run kept", res.Removed)
	}
	if len(res.Skipped) != 1 || res.Skipped[0].RunID != "run-live" || res.Skipped[0].Reason != skipLive {
		t.Errorf("skipped %+v, want the live run refused", res.Skipped)
	}
	if _, err := os.Lstat(live); err != nil {
		t.Errorf("live run directory removed: %v", err)
	}
	if _, err := os.Lstat(orphan); !os.IsNotExist(err) {
		t.Errorf("orphan survived --force: %v", err)
	}
	_ = dir
}

// TestCmdGCPreMetaDirRespectsAge: a brand-new run directory with no meta.json
// yet (the window between mkdir and the first meta write) is dated by the
// directory's own mtime, so --older-than still protects it under --force
// instead of an unstamped directory being treated as infinitely old.
func TestCmdGCPreMetaDirRespectsAge(t *testing.T) {
	_, dir := gcRunEnv(t)
	bare := filepath.Join(dir, "20260101-000000-aaaa")
	if err := os.MkdirAll(bare, 0o755); err != nil {
		t.Fatal(err)
	}
	// A pre-meta dir with an old mtime is past --older-than: it is eligible.
	old := time.Now().Add(-48 * time.Hour)
	if err := os.Chtimes(bare, old, old); err != nil {
		t.Fatal(err)
	}
	stdout, stderr, code := runGC("--older-than", "24h", "--keep", "0", "--force", "--json")
	if code != 0 {
		t.Fatalf("gc --force exit %d stderr %q", code, stderr)
	}
	res := decodeGC(t, stdout)
	if len(res.Removed) != 1 || res.Removed[0].RunID != "20260101-000000-aaaa" {
		t.Errorf("removed %+v, want the aged pre-meta dir gone", res.Removed)
	}

	// A fresh pre-meta dir is inside --older-than and must survive --force.
	fresh := filepath.Join(dir, "20260101-000000-bbbb")
	if err := os.MkdirAll(fresh, 0o755); err != nil {
		t.Fatal(err)
	}
	stdout, stderr, code = runGC("--older-than", "24h", "--keep", "0", "--force", "--json")
	if code != 0 {
		t.Fatalf("gc --force exit %d stderr %q", code, stderr)
	}
	res = decodeGC(t, stdout)
	if len(res.Removed) != 0 {
		t.Errorf("removed %+v, want the fresh pre-meta dir kept inside --older-than", res.Removed)
	}
	if _, err := os.Lstat(fresh); err != nil {
		t.Errorf("fresh pre-meta dir removed: %v", err)
	}
}
