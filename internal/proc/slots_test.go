package proc

import (
	"bufio"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/Shaance/drover/internal/atomicfile"
)

// withClock pins a SlotPool's clock so cooldown and pace arithmetic are exact.
func withClock(p *SlotPool, now *time.Time) {
	p.nowFunc = func() time.Time { return *now }
}

func slotFile(t *testing.T, stateDir, modelKey string, i int) string {
	t.Helper()
	return filepath.Join(stateDir, "slots", modelKey, fmt.Sprintf("slot-%d.lock", i))
}

// TestSlotPoolEnforcesMaxConcurrent: maxConcurrent slots are acquirable, the
// next TryAcquire reports "slots" with a wait hint, and releasing one frees
// exactly one slot.
func TestSlotPoolEnforcesMaxConcurrent(t *testing.T) {
	t.Parallel()

	pool := NewSlotPool(t.TempDir())
	var releases []func()
	for i := 0; i < 2; i++ {
		rel, wait, reason, ok, err := pool.TryAcquire("alpha-model", 2, 0)
		if err != nil || !ok {
			t.Fatalf("slot %d: ok=%v reason=%q wait=%v err=%v", i, ok, reason, wait, err)
		}
		releases = append(releases, rel)
	}
	rel, wait, reason, ok, err := pool.TryAcquire("alpha-model", 2, 0)
	if err != nil || ok || reason != "slots" || wait <= 0 {
		t.Fatalf("third acquire: ok=%v reason=%q wait=%v err=%v, want slots refusal", ok, reason, wait, err)
	}
	if rel != nil {
		t.Error("a refused acquire returned a release func")
	}
	if snap := pool.Inspect("alpha-model", 2); snap.ActiveSlots != 2 {
		t.Errorf("Inspect active_slots = %d, want 2", snap.ActiveSlots)
	}
	releases[0]()
	releases[0]() // releasing twice must be a no-op
	if snap := pool.Inspect("alpha-model", 2); snap.ActiveSlots != 1 {
		t.Errorf("after one release active_slots = %d, want 1", snap.ActiveSlots)
	}
	if snap := pool.Inspect("alpha-model", 2); snap.CooldownRemaining != 0 || snap.Recent429s != 0 {
		t.Errorf("unexpected cooldown state: %+v", snap)
	}
	if rel, _, _, ok, err := pool.TryAcquire("alpha-model", 2, 0); err != nil || !ok {
		t.Errorf("acquire after release: ok=%v err=%v", ok, err)
	} else {
		rel()
	}
	releases[1]()
}

// TestSlotPoolDifferentModelsAreIndependent: a saturated model A never blocks
// model B.
func TestSlotPoolDifferentModelsAreIndependent(t *testing.T) {
	t.Parallel()

	pool := NewSlotPool(t.TempDir())
	relA, _, _, ok, err := pool.TryAcquire("alpha-model", 1, 0)
	if err != nil || !ok {
		t.Fatalf("alpha acquire: ok=%v err=%v", ok, err)
	}
	defer relA()
	if _, _, _, ok, err := pool.TryAcquire("alpha-model", 1, 0); err != nil || ok {
		t.Errorf("alpha second acquire: ok=%v err=%v, want refusal", ok, err)
	}
	relB, _, _, ok, err := pool.TryAcquire("beta-model", 1, 0)
	if err != nil || !ok {
		t.Errorf("beta acquire under saturated alpha: ok=%v err=%v, want success", ok, err)
		return
	}
	relB()
}

// TestSlotPoolPaceStagger: launch_interval_ms spaces consecutive acquisitions
// of the same model, and never stamps a launch when no slot was acquired.
func TestSlotPoolPaceStagger(t *testing.T) {
	t.Parallel()

	pool := NewSlotPool(t.TempDir())
	now := time.Unix(1_700_000_000, 0)
	withClock(pool, &now)

	rel, _, _, ok, err := pool.TryAcquire("alpha-model", 1, 1000)
	if err != nil || !ok {
		t.Fatalf("first acquire: ok=%v err=%v", ok, err)
	}
	rel()
	_, wait, reason, ok, err := pool.TryAcquire("alpha-model", 1, 1000)
	if err != nil || ok || reason != "pace" {
		t.Fatalf("paced acquire: ok=%v reason=%q err=%v, want pace refusal", ok, reason, err)
	}
	if wait <= 0 || wait > time.Second {
		t.Errorf("pace wait = %v, want in (0, 1s]", wait)
	}
	now = now.Add(time.Second)
	rel2, _, _, ok, err := pool.TryAcquire("alpha-model", 1, 1000)
	if err != nil || !ok {
		t.Fatalf("acquire after stagger: ok=%v err=%v", ok, err)
	}
	rel2()

	// A refused acquire (all slots busy) must not refresh the launch stamp:
	// the pace clock keeps running from the last real launch.
	pool2 := NewSlotPool(t.TempDir())
	now2 := time.Unix(1_700_000_000, 0)
	withClock(pool2, &now2)
	r1, _, _, ok, _ := pool2.TryAcquire("beta-model", 1, 500)
	if !ok {
		t.Fatal("first beta acquire failed")
	}
	if _, _, reason, ok, _ := pool2.TryAcquire("beta-model", 1, 500); ok || reason == "" {
		t.Fatalf("second beta acquire: ok=%v reason=%q", ok, reason)
	}
	now2 = now2.Add(600 * time.Millisecond)
	r1()
	r2, _, _, ok, err := pool2.TryAcquire("beta-model", 1, 500)
	if err != nil || !ok {
		t.Fatalf("beta acquire after the original stagger: ok=%v err=%v", ok, err)
	}
	r2()
}

// TestSlotPoolUnlimitedConcurrencyStaggerOnly: maxConcurrent <= 0 is unlimited
// concurrency, so a stagger-only model (max_concurrent 0, launch_interval_ms
// > 0) admits a new launch on every launch tick even while earlier holders are
// still running, never blocking on slot-0.lock and never creating a slot file.
func TestSlotPoolUnlimitedConcurrencyStaggerOnly(t *testing.T) {
	t.Parallel()

	stateDir := t.TempDir()
	pool := NewSlotPool(stateDir)
	now := time.Unix(1_700_000_000, 0)
	withClock(pool, &now)

	rel1, _, _, ok, err := pool.TryAcquire("alpha-model", 0, 1000)
	if err != nil || !ok {
		t.Fatalf("first unlimited acquire: ok=%v err=%v", ok, err)
	}
	// Still inside the stagger: refused on pace while holder 1 is live.
	_, wait, reason, ok, err := pool.TryAcquire("alpha-model", 0, 1000)
	if err != nil || ok || reason != "pace" {
		t.Fatalf("acquire inside the stagger: ok=%v reason=%q err=%v, want a pace refusal", ok, reason, err)
	}
	if wait <= 0 || wait > time.Second {
		t.Errorf("pace wait = %v, want in (0, 1s]", wait)
	}

	// One stagger later holder 1 is still held; a second launch must be
	// admitted anyway, so concurrency is not capped at one hidden slot.
	now = now.Add(time.Second)
	rel2, wait2, reason2, ok, err := pool.TryAcquire("alpha-model", 0, 1000)
	if err != nil || !ok {
		t.Fatalf("second unlimited acquire while the first is held: ok=%v reason=%q wait=%v err=%v, want success", ok, reason2, wait2, err)
	}
	if snap := pool.Inspect("alpha-model", 0); snap.ActiveSlots != 0 {
		t.Errorf("active_slots for an unlimited model = %d, want 0 (no slot file is locked)", snap.ActiveSlots)
	}
	if _, err := os.Stat(slotFile(t, stateDir, "alpha-model", 0)); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("slot-0.lock stat err = %v, want the file never created", err)
	}
	// The stagger keeps running from the newest launch.
	if _, _, reason, ok, _ := pool.TryAcquire("alpha-model", 0, 1000); ok || reason != "pace" {
		t.Errorf("third acquire immediately after the second: ok=%v reason=%q, want pace", ok, reason)
	}
	now = now.Add(time.Second)
	rel3, _, _, ok, err := pool.TryAcquire("alpha-model", 0, 1000)
	if err != nil || !ok {
		t.Fatalf("third unlimited acquire after the stagger: ok=%v err=%v", ok, err)
	}
	// Every release is a safe no-op, twice over.
	rel1()
	rel1()
	rel2()
	rel3()
}

// TestSlotPoolUnlimitedCooldownAndNoDirectory: with no cap and no stagger an
// unlimited model still refuses while a 429 cooldown is live, and an idle
// unlimited model leaves no slot directory at all: TryAcquire reads pace.json
// without creating the directory or pace.lock.
func TestSlotPoolUnlimitedCooldownAndNoDirectory(t *testing.T) {
	t.Parallel()

	stateDir := t.TempDir()
	pool := NewSlotPool(stateDir)
	now := time.Unix(1_700_000_000, 0)
	withClock(pool, &now)

	// Idle unlimited model: admitted at once, nothing created on disk.
	rel, wait, reason, ok, err := pool.TryAcquire("alpha-model", 0, 0)
	if err != nil || !ok || wait != 0 || reason != "" {
		t.Fatalf("idle unlimited acquire: ok=%v wait=%v reason=%q err=%v", ok, wait, reason, err)
	}
	rel()
	rel() // releasing twice must be a no-op
	if entries, err := os.ReadDir(filepath.Join(stateDir, "slots")); err == nil && len(entries) != 0 {
		t.Errorf("unlimited acquire created %v, want no slot directory", entries)
	}
	if _, err := os.Stat(filepath.Join(stateDir, "slots", "alpha-model")); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("model dir stat err = %v, want it never created", err)
	}

	// A recorded 429 cools the unlimited model too.
	pool.RecordRateLimit("alpha-model", 0)
	_, wait, reason, ok, err = pool.TryAcquire("alpha-model", 0, 0)
	if err != nil || ok || reason != "cooldown" {
		t.Fatalf("unlimited acquire during cooldown: ok=%v reason=%q err=%v, want a cooldown refusal", ok, reason, err)
	}
	if wait < 29*time.Second || wait > 30*time.Second {
		t.Errorf("cooldown wait = %v, want the clamped ~30s", wait)
	}
	// A tampered cooldown far in the future is still clamped on read.
	dir := pool.modelDir("beta-model")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	data, _ := json.Marshal(paceState{CooldownUntilUnixMs: time.Now().Add(10 * time.Hour).UnixMilli()})
	if err := atomicfile.Write(paceJSONPath(dir), data, 0o600); err != nil {
		t.Fatal(err)
	}
	if _, wait, reason, ok, err := pool.TryAcquire("beta-model", 0, 0); err != nil || ok || reason != "cooldown" {
		t.Errorf("tampered cooldown acquire: ok=%v reason=%q err=%v, want cooldown", ok, reason, err)
	} else if wait != slotCooldownMax {
		t.Errorf("tampered cooldown wait = %v, want the %v ceiling", wait, slotCooldownMax)
	}

	// The cooldown expires: the unlimited model is admitted again.
	now = now.Add(31 * time.Second)
	rel2, _, _, ok, err := pool.TryAcquire("alpha-model", 0, 0)
	if err != nil || !ok {
		t.Fatalf("unlimited acquire after the cooldown expired: ok=%v err=%v", ok, err)
	}
	rel2()
}

// TestRecordRateLimitCooldownAndWindow: a recorded 429 cools the model for
// clamp(retryAfter, 15s, 60s) (30s default), counts inside the 5m sliding
// window, caps at 64 entries and clamps a tampered cooldown on read.
func TestRecordRateLimitCooldownAndWindow(t *testing.T) {
	t.Parallel()

	pool := NewSlotPool(t.TempDir())
	now := time.Unix(1_700_000_000, 0)
	withClock(pool, &now)

	pool.RecordRateLimit("alpha-model", 0) // default 30s
	snap := pool.Inspect("alpha-model", 1)
	if snap.CooldownRemaining != 30 || snap.Recent429s != 1 {
		t.Fatalf("default cooldown: %+v, want 30s and 1 recent 429", snap)
	}
	if _, wait, reason, ok, _ := pool.TryAcquire("alpha-model", 1, 0); ok || reason != "cooldown" {
		t.Fatalf("acquire during cooldown: ok=%v reason=%q", ok, reason)
	} else if wait < 29*time.Second || wait > 30*time.Second {
		t.Errorf("cooldown wait = %v, want ~30s", wait)
	}

	// retryAfter below the floor clamps up to 15s.
	now = now.Add(31 * time.Second)
	pool.RecordRateLimit("alpha-model", time.Second)
	if snap := pool.Inspect("alpha-model", 1); snap.CooldownRemaining != 15 || snap.Recent429s != 2 {
		t.Fatalf("clamped minimum: %+v, want 15s and 2 recent 429s", snap)
	}

	// retryAfter above the ceiling clamps down to 60s.
	now = now.Add(16 * time.Second)
	pool.RecordRateLimit("alpha-model", time.Hour)
	if snap := pool.Inspect("alpha-model", 1); snap.CooldownRemaining != 60 || snap.Recent429s != 3 {
		t.Fatalf("clamped maximum: %+v, want 60s and 3 recent 429s", snap)
	}

	// The 5m sliding window forgets an old 429.
	now = now.Add(6 * time.Minute)
	pool.RecordRateLimit("alpha-model", time.Second)
	if snap := pool.Inspect("alpha-model", 1); snap.Recent429s != 1 {
		t.Errorf("sliding window recent 429s = %d, want 1 (the 6m-old entries pruned)", snap.Recent429s)
	}
	pool.RecordRateLimit("alpha-model", time.Second)
	if snap := pool.Inspect("alpha-model", 1); snap.Recent429s != 2 {
		t.Errorf("recent 429s = %d, want 2", snap.Recent429s)
	}

	// A tampered cooldown far in the future is clamped to 60s on read.
	dir := filepath.Join(t.TempDir(), "slots", "beta-model")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	tampered := paceState{CooldownUntilUnixMs: time.Now().Add(10 * time.Hour).UnixMilli()}
	data, _ := json.Marshal(tampered)
	if err := atomicfile.Write(filepath.Join(dir, "pace.json"), data, 0o600); err != nil {
		t.Fatal(err)
	}
	fresh := NewSlotPool(filepath.Dir(filepath.Dir(dir)))
	if snap := fresh.Inspect("beta-model", 1); snap.CooldownRemaining != 60 {
		t.Errorf("tampered cooldown = %ds, want 60s clamp", snap.CooldownRemaining)
	}

	// The 64-entry cap holds.
	many := NewSlotPool(t.TempDir())
	clock := time.Unix(1_700_000_000, 0)
	withClock(many, &clock)
	for i := 0; i < 100; i++ {
		many.RecordRateLimit("gamma-model", time.Second)
	}
	if snap := many.Inspect("gamma-model", 1); snap.Recent429s != slot429Cap {
		t.Errorf("capped recent 429s = %d, want %d", snap.Recent429s, slot429Cap)
	}
}

// TestInspectReadOnlyAndGlobsAllSlots: Inspect never creates a file, and it
// reports slots beyond a shrunken max_concurrent because it globs every
// existing slot-*.lock.
func TestInspectReadOnlyAndGlobsAllSlots(t *testing.T) {
	t.Parallel()

	stateDir := t.TempDir()
	pool := NewSlotPool(stateDir)
	// No pool directory yet: Inspect returns zeros and creates nothing.
	if snap := pool.Inspect("alpha-model", 4); snap.ActiveSlots != 0 || snap.CooldownRemaining != 0 || snap.Recent429s != 0 {
		t.Errorf("empty pool snapshot = %+v", snap)
	}
	entries, err := os.ReadDir(filepath.Join(stateDir, "slots"))
	if err == nil && len(entries) != 0 {
		t.Errorf("Inspect created files: %v", entries)
	}
	if _, err := os.Stat(filepath.Join(stateDir, "slots", "alpha-model")); !errors.Is(err, os.ErrNotExist) {
		t.Error("Inspect created the model directory")
	}

	// Fill four slots, then inspect with a shrunken max_concurrent of 1.
	var rels []func()
	for i := 0; i < 4; i++ {
		rel, _, _, ok, err := pool.TryAcquire("alpha-model", 4, 0)
		if err != nil || !ok {
			t.Fatalf("slot %d: ok=%v err=%v", i, ok, err)
		}
		rels = append(rels, rel)
	}
	if snap := pool.Inspect("alpha-model", 1); snap.ActiveSlots != 4 {
		t.Errorf("shrunken cap active_slots = %d, want 4 (globbed, not capped)", snap.ActiveSlots)
	}
	for _, rel := range rels {
		rel()
	}
	if snap := pool.Inspect("alpha-model", 1); snap.ActiveSlots != 0 {
		t.Errorf("after all releases active_slots = %d, want 0", snap.ActiveSlots)
	}
}

// TestSlotPoolNeverUnlinksLockFiles: slot-*.lock and pace.lock survive
// release, cooldown and a second pool instance over the same directory.
func TestSlotPoolNeverUnlinksLockFiles(t *testing.T) {
	t.Parallel()

	stateDir := t.TempDir()
	pool := NewSlotPool(stateDir)
	rel, _, _, ok, err := pool.TryAcquire("alpha-model", 1, 0)
	if err != nil || !ok {
		t.Fatalf("acquire: ok=%v err=%v", ok, err)
	}
	slotFileBefore, err := os.Stat(slotFile(t, stateDir, "alpha-model", 0))
	if err != nil {
		t.Fatal(err)
	}
	rel()
	pool.RecordRateLimit("alpha-model", time.Second)
	slotFileAfter, err := os.Stat(slotFile(t, stateDir, "alpha-model", 0))
	if err != nil {
		t.Fatalf("slot file vanished: %v", err)
	}
	if !os.SameFile(slotFileBefore, slotFileAfter) {
		t.Error("slot file inode changed (unlinked or replaced)")
	}
	paceBefore, err := os.Stat(filepath.Join(stateDir, "slots", "alpha-model", "pace.lock"))
	if err != nil {
		t.Fatalf("pace.lock missing: %v", err)
	}
	// A fresh pool over the same dir keeps the same files.
	pool2 := NewSlotPool(stateDir)
	pool2.RecordRateLimit("alpha-model", time.Second)
	paceAfter, err := os.Stat(filepath.Join(stateDir, "slots", "alpha-model", "pace.lock"))
	if err != nil {
		t.Fatalf("pace.lock vanished: %v", err)
	}
	if !os.SameFile(paceBefore, paceAfter) {
		t.Error("pace.lock inode changed (unlinked or replaced)")
	}
}

// TestSlotPoolCrossProcessKillReleases: a real subprocess holds a slot with
// flock; SIGKILL releases it at once with no cleanup code running.
func TestSlotPoolCrossProcessKillReleases(t *testing.T) {
	if os.Getenv("GO_PROC_SLOT_HELPER") == "1" {
		slotHelper()
		return
	}
	stateDir := t.TempDir()
	cmd := exec.Command(os.Args[0], "-test.run=^TestSlotPoolCrossProcessKillReleases$", "--", "slot", stateDir)
	cmd.Env = append(os.Environ(), "GO_PROC_SLOT_HELPER=1")
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	cmd.Stderr = os.Stderr
	c := startChild(t, cmd)

	line := make(chan string, 1)
	go func() {
		s, _ := bufio.NewReader(stdout).ReadString('\n')
		line <- s
	}()
	select {
	case s := <-line:
		if strings.TrimSpace(s) != "acquired" {
			t.Fatalf("helper reported %q, want acquired", strings.TrimSpace(s))
		}
	case <-time.After(15 * time.Second):
		t.Fatal("helper did not acquire the slot within 15s")
	}
	pool := NewSlotPool(stateDir)
	if snap := pool.Inspect("alpha-model", 1); snap.ActiveSlots != 1 {
		t.Fatalf("active_slots while the helper holds it = %d, want 1", snap.ActiveSlots)
	}
	if _, _, reason, ok, err := pool.TryAcquire("alpha-model", 1, 0); err != nil || ok || reason != "slots" {
		t.Fatalf("acquire while the helper holds it: ok=%v reason=%q err=%v", ok, reason, err)
	}

	// Kill the holder: the kernel releases the flock immediately.
	if err := c.cmd.Process.Kill(); err != nil {
		t.Fatal(err)
	}
	c.join(t)
	if snap := pool.Inspect("alpha-model", 1); snap.ActiveSlots != 0 {
		t.Errorf("active_slots after SIGKILL = %d, want 0", snap.ActiveSlots)
	}
	rel, _, _, ok, err := pool.TryAcquire("alpha-model", 1, 0)
	if err != nil || !ok {
		t.Fatalf("acquire after the holder was killed: ok=%v err=%v", ok, err)
	}
	rel()
}

// slotHelper runs in the re-execed test binary: acquire one slot, report,
// hold it until killed.
func slotHelper() {
	args := os.Args
	for i, a := range args {
		if a == "--" && i+2 < len(args) {
			pool := NewSlotPool(args[i+2])
			rel, _, _, ok, err := pool.TryAcquire("alpha-model", 1, 0)
			if err != nil || !ok {
				fmt.Fprintln(os.Stderr, "helper acquire:", err, ok)
				os.Exit(2)
			}
			fmt.Println("acquired")
			time.Sleep(60 * time.Second) // bounded: a lost parent cannot leak us
			rel()
			os.Exit(0)
		}
	}
	fmt.Fprintln(os.Stderr, "helper: missing -- slot <stateDir> args")
	os.Exit(2)
}

// TestRecordRateLimitWaitsForPaceLock: a 429 recorded while another holder
// keeps pace.lock busy for a moment still lands, rather than being silently
// dropped on the first contention check.
func TestRecordRateLimitWaitsForPaceLock(t *testing.T) {
	t.Parallel()

	stateDir := t.TempDir()
	pool := NewSlotPool(stateDir)
	dir := pool.modelDir("alpha-model")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	lf, err := os.OpenFile(paceLockPath(dir), os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	defer lf.Close()
	if err := flockNB(lf); err != nil {
		t.Fatalf("taking pace.lock: %v", err)
	}
	done := make(chan struct{})
	go func() {
		defer close(done)
		pool.RecordRateLimit("alpha-model", time.Second)
	}()
	// Hold the lock a beat: the recorder must wait, not give up outright.
	select {
	case <-done:
		t.Fatal("RecordRateLimit returned while pace.lock was held")
	case <-time.After(150 * time.Millisecond):
	}
	unlock(lf)
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("RecordRateLimit never completed after pace.lock was released")
	}
	if snap := pool.Inspect("alpha-model", 0); snap.CooldownRemaining <= 0 || snap.Recent429s != 1 {
		t.Errorf("after contention: cooldown=%d 429s=%d, want the recorded cooldown and 429", snap.CooldownRemaining, snap.Recent429s)
	}
}

// TestSlotPoolBurstSeesSlotsNotPace: when every slot is held AND the launch
// stagger has not elapsed, TryAcquire reports "slots" (the pool is full),
// not "pace" (the stagger is still running). Fallback spillover keys on
// "slots" and "cooldown", never on "pace", so a burst launch against a full
// pool must surface "slots" for the spillover to trigger.
func TestSlotPoolBurstSeesSlotsNotPace(t *testing.T) {
	t.Parallel()

	pool := NewSlotPool(t.TempDir())
	now := time.Unix(1_700_000_000, 0)
	withClock(pool, &now)

	// Hold the only slot and stamp a launch, so both the slot pool is full
	// and the stagger is still running.
	rel, _, _, ok, err := pool.TryAcquire("alpha-model", 1, 5000)
	if err != nil || !ok {
		t.Fatalf("first acquire: ok=%v err=%v", ok, err)
	}
	defer rel()

	// A second acquire inside the stagger window with the slot held: the
	// reason must be "slots" (pool full), not "pace" (stagger running).
	_, _, reason, ok, err := pool.TryAcquire("alpha-model", 1, 5000)
	if err != nil {
		t.Fatalf("second acquire: err=%v", err)
	}
	if ok {
		t.Fatal("second acquire succeeded, want refusal")
	}
	if reason != "slots" {
		t.Errorf("second acquire reason = %q, want \"slots\" (pool full masks the stagger)", reason)
	}

	// With the slot free but the stagger still running, the reason is "pace".
	rel()
	_, _, reason, ok, err = pool.TryAcquire("alpha-model", 1, 5000)
	if err != nil {
		t.Fatalf("third acquire: err=%v", err)
	}
	if ok {
		t.Fatal("third acquire succeeded, want pace refusal")
	}
	if reason != "pace" {
		t.Errorf("third acquire reason = %q, want \"pace\" (slot free, stagger running)", reason)
	}
}
