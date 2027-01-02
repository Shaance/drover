package proc

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	"golang.org/x/sys/unix"

	"github.com/Shaance/drover/internal/atomicfile"
)

// Slot pool cooldown bounds. A rate-limited model pauses for at least 15s and
// at most 60s, whatever retry-after or clock skew says: a tampered pace.json
// or a skewed clock can never freeze runs forever.
const (
	slotCooldownMin = 15 * time.Second
	slotCooldownMax = 60 * time.Second
	slotCooldownDef = 30 * time.Second
	slot429Window   = 5 * time.Minute
	slot429Cap      = 64
)

// paceState is pace.json: the per-model launch pace and rate-limit state,
// written only while holding pace.lock. All timestamps are Unix milliseconds.
type paceState struct {
	LastLaunchUnixMs    int64   `json:"last_launch_unix_ms"`
	CooldownUntilUnixMs int64   `json:"cooldown_until_unix_ms"`
	Recent429Ms         []int64 `json:"recent_429_ms,omitempty"`
}

// SlotSnapshot is the read-only view of one model's slot pool: how many
// flock slots are currently held across all processes, the remaining
// cooldown in seconds, and the 429 count inside the 5m sliding window.
type SlotSnapshot struct {
	ActiveSlots       int `json:"active_slots"`
	CooldownRemaining int `json:"cooldown_remaining_s"`
	Recent429s        int `json:"recent_429s"`
}

// SlotPool is the crash-proof, cross-run per-model concurrency pool under
// <stateDir>/slots/<modelKey>/. Each slot is a permanent flock file whose
// kernel lock dies with the process, so a SIGKILL releases the slot at once;
// pace.json carries the launch stagger and the 429 cooldown. The flock files
// make the pool safe across processes and across goroutines in one process.
type SlotPool struct {
	stateDir string

	// nowFunc is a test hook; nil means time.Now.
	nowFunc func() time.Time
}

// NewSlotPool returns a pool rooted at stateDir.
func NewSlotPool(stateDir string) *SlotPool { return &SlotPool{stateDir: stateDir} }

func (p *SlotPool) now() time.Time {
	if p.nowFunc != nil {
		return p.nowFunc()
	}
	return time.Now()
}

// modelDir is <stateDir>/slots/<modelKey>. The key is already sanitized by
// routes.SlotKey; SlotPool re-sanitizes defensively so a hand-built key
// cannot traverse directories.
func (p *SlotPool) modelDir(modelKey string) string {
	return filepath.Join(p.stateDir, "slots", sanitizeKey(modelKey))
}

func sanitizeKey(key string) string {
	var b strings.Builder
	for _, r := range strings.ToLower(key) {
		switch {
		case r >= 'a' && r <= 'z', r >= '0' && r <= '9', r == '.', r == '_', r == '-':
			b.WriteRune(r)
		default:
			b.WriteByte('-')
		}
	}
	s := strings.Trim(b.String(), "-.")
	if s == "" {
		s = "model"
	}
	return s
}

func slotPath(dir string, i int) string { return filepath.Join(dir, "slot-"+strconv.Itoa(i)+".lock") }
func paceLockPath(dir string) string    { return filepath.Join(dir, "pace.lock") }
func paceJSONPath(dir string) string    { return filepath.Join(dir, "pace.json") }

// TryAcquire is the non-blocking slot admission for one model. Under one
// pace.lock hold it checks the 429 cooldown first, then tries LOCK_EX|LOCK_NB
// on slot-0..slot-(maxConcurrent-1), then checks the launch stagger;
// maxConcurrent <= 0 means unlimited concurrency, so no slot is locked at all
// and only the cooldown and the optional launch stagger bound admission. The
// launch time is stamped only when admission succeeds. It never sleeps while
// holding pace.lock and never returns holding anything but the acquired slot.
// On failure it returns the wait hint and the reason ("cooldown", "slots" or
// "pace"). The slots check runs BEFORE the launch stagger so a burst launch
// sees "slots" (the pool is full) rather than "pace" (the stagger has not
// elapsed) when both would refuse: fallback spillover keys on "slots" and
// "cooldown", never on "pace". The returned release unlocks the slot exactly
// once; slot and pace files are never unlinked or renamed over.
//
// With no concurrency cap and no stagger there is nothing to enforce but a
// live cooldown, so the model directory is only read, never created: an
// unlimited model that has not been rate limited leaves no slot directory
// behind.
func (p *SlotPool) TryAcquire(modelKey string, maxConcurrent, launchIntervalMs int) (release func(), wait time.Duration, reason string, ok bool, err error) {
	dir := p.modelDir(modelKey)
	if maxConcurrent <= 0 && launchIntervalMs <= 0 {
		if rem := p.readPace(dir).CooldownUntilUnixMs - p.now().UnixMilli(); rem > 0 {
			// Clamp on read so clock skew or tampering cannot freeze runs: at
			// most the 60s ceiling remains.
			return nil, time.Duration(min(rem, slotCooldownMax.Milliseconds())) * time.Millisecond, "cooldown", false, nil
		}
		return func() {}, 0, "", true, nil
	}
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return nil, 0, "", false, err
	}
	lf, err := os.OpenFile(paceLockPath(dir), os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return nil, 0, "", false, err
	}
	defer lf.Close()
	if err := flockNB(lf); err != nil {
		if isWouldBlock(err) {
			// Another process holds pace.lock for a moment; retry later.
			return nil, 50 * time.Millisecond, "pace", false, nil
		}
		return nil, 0, "", false, err
	}
	defer unlock(lf)
	st := p.readPace(dir)
	now := p.now().UnixMilli()
	if rem := st.CooldownUntilUnixMs - now; rem > 0 {
		// Clamp on read so clock skew or tampering cannot freeze runs: at
		// most the 60s ceiling remains.
		return nil, time.Duration(min(rem, slotCooldownMax.Milliseconds())) * time.Millisecond, "cooldown", false, nil
	}
	if maxConcurrent <= 0 {
		// Unlimited concurrency: the cooldown above and the stagger below are
		// the whole admission rule.
		if launchIntervalMs > 0 && st.LastLaunchUnixMs > 0 {
			if rem := st.LastLaunchUnixMs + int64(launchIntervalMs) - now; rem > 0 {
				return nil, time.Duration(rem) * time.Millisecond, "pace", false, nil
			}
		}
		st.LastLaunchUnixMs = now
		p.writePace(dir, st)
		return func() {}, 0, "", true, nil
	}
	// Slots BEFORE pace: try LOCK_EX|LOCK_NB on slot-0..slot-(maxConcurrent-1)
	// first, so a burst launch sees "slots" when the pool is full even inside
	// the stagger window.
	for i := 0; i < maxConcurrent; i++ {
		f, err := os.OpenFile(slotPath(dir, i), os.O_CREATE|os.O_RDWR, 0o600)
		if err != nil {
			return nil, 0, "", false, err
		}
		if err := flockNB(f); err != nil {
			f.Close()
			if isWouldBlock(err) {
				continue
			}
			return nil, 0, "", false, err
		}
		// A slot is held: now check the launch stagger before stamping.
		if launchIntervalMs > 0 && st.LastLaunchUnixMs > 0 {
			if rem := st.LastLaunchUnixMs + int64(launchIntervalMs) - now; rem > 0 {
				unlockAndClose(f)
				return nil, time.Duration(rem) * time.Millisecond, "pace", false, nil
			}
		}
		_ = writeSlotPid(f, os.Getpid())
		st.LastLaunchUnixMs = now
		p.writePace(dir, st)
		var once sync.Once
		return func() {
			once.Do(func() {
				// Free the flock slot; the launch stagger stays anchored to
				// acquisition time.
				unlockAndClose(f)
			})
		}, 0, "", true, nil
	}
	// Every slot is busy across all processes.
	return nil, time.Duration(max(launchIntervalMs, 200)) * time.Millisecond, "slots", false, nil
}

// RecordRateLimit records one HTTP 429 for the model: under pace.lock it
// appends now to the 5m sliding window (capped at 64 entries) and extends the
// cooldown to at least now + clamp(retryAfter, 15s, 60s), defaulting to 30s
// when retryAfter <= 0. The pace.lock hold blocks rather than giving up on
// contention: pace.lock is only ever held for the length of one small
// read-modify-write, so waiting a moment beats silently dropping a cooldown an
// operator or sibling run is relying on. A write failure is still ignored:
// cooldown is advisory.
func (p *SlotPool) RecordRateLimit(modelKey string, retryAfter time.Duration) {
	dir := p.modelDir(modelKey)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return
	}
	lf, err := os.OpenFile(paceLockPath(dir), os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return
	}
	defer lf.Close()
	if err := unix.Flock(int(lf.Fd()), unix.LOCK_EX); err != nil {
		return
	}
	defer unlock(lf)
	nowMs := p.now().UnixMilli()
	st := p.readPace(dir)
	d := clampDur(retryAfter, slotCooldownMin, slotCooldownMax, slotCooldownDef)
	st.CooldownUntilUnixMs = max(st.CooldownUntilUnixMs, nowMs+d.Milliseconds())
	st.Recent429Ms = prune429(append(st.Recent429Ms, nowMs), nowMs)
	if len(st.Recent429Ms) > slot429Cap {
		st.Recent429Ms = st.Recent429Ms[len(st.Recent429Ms)-slot429Cap:]
	}
	p.writePace(dir, st)
}

// Inspect returns the read-only snapshot of one model's pool: it globs every
// existing slot-*.lock file in the model directory (never creating any) and
// probes each, so active_slots stays accurate after max_concurrent shrinks
// or grows between runs. maxConcurrent is accepted for caller symmetry; the
// glob covers every slot file that exists on disk.
func (p *SlotPool) Inspect(modelKey string, maxConcurrent int) SlotSnapshot {
	_ = maxConcurrent
	dir := p.modelDir(modelKey)
	snap := SlotSnapshot{}
	matches, _ := filepath.Glob(filepath.Join(dir, "slot-*.lock"))
	for _, path := range matches {
		if held, _, err := Probe(path); err == nil && held {
			snap.ActiveSlots++
		}
	}
	st := p.readPace(dir)
	nowMs := p.now().UnixMilli()
	if rem := st.CooldownUntilUnixMs - nowMs; rem > 0 {
		rem = min(rem, slotCooldownMax.Milliseconds())
		snap.CooldownRemaining = int((time.Duration(rem)*time.Millisecond + time.Second - 1) / time.Second)
	}
	snap.Recent429s = len(prune429(st.Recent429Ms, nowMs))
	return snap
}

// readPace reads pace.json leniently: a missing or corrupt file is zero state.
func (p *SlotPool) readPace(dir string) paceState {
	data, err := os.ReadFile(paceJSONPath(dir))
	if err != nil {
		return paceState{}
	}
	var st paceState
	if json.Unmarshal(data, &st) != nil {
		return paceState{}
	}
	return st
}

// writePace writes pace.json atomically, never touching pace.lock.
func (p *SlotPool) writePace(dir string, st paceState) {
	data, err := json.Marshal(st)
	if err != nil {
		return
	}
	_ = atomicfile.Write(paceJSONPath(dir), data, 0o600)
}

// prune429 drops timestamps older than the 5m sliding window.
func prune429(ms []int64, nowMs int64) []int64 {
	cutoff := nowMs - slot429Window.Milliseconds()
	out := ms[:0]
	for _, v := range ms {
		if v >= cutoff {
			out = append(out, v)
		}
	}
	return out
}

func clampDur(d, lo, hi, def time.Duration) time.Duration {
	if d <= 0 {
		return def
	}
	if d < lo {
		return lo
	}
	if d > hi {
		return hi
	}
	return d
}

func flockNB(f *os.File) error { return unix.Flock(int(f.Fd()), unix.LOCK_EX|unix.LOCK_NB) }

func isWouldBlock(err error) bool { return errors.Is(err, unix.EWOULDBLOCK) }

func unlock(f *os.File) { _ = unix.Flock(int(f.Fd()), unix.LOCK_UN) }

func unlockAndClose(f *os.File) {
	_ = unix.Flock(int(f.Fd()), unix.LOCK_UN)
	_ = f.Close()
}

func writeSlotPid(f *os.File, pid int) error {
	if err := f.Truncate(0); err != nil {
		return err
	}
	_, err := f.WriteAt([]byte(strconv.Itoa(pid)), 0)
	return err
}
