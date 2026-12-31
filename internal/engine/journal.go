package engine

import (
	"bytes"
	"encoding/json"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"slices"
	"sync"
	"time"
)

// DirectSpecJSON is the additive journal projection of an implement()
// call's direct contract (base commit, allowed paths, verify commands, and
// ignore globs). It is omitempty on dispatchLine so review calls and legacy
// journals stay byte-identical; replay never reads it.
type DirectSpecJSON struct {
	BaseSHA     string   `json:"base_sha"`
	Paths       []string `json:"paths"`
	Checks      []string `json:"checks"`
	IgnoreGlobs []string `json:"ignore_globs,omitempty"`
}

// clone returns a defensively deep-copied projection: the slices are cloned
// so a reader mutating its own copy can neither corrupt the loaded journal
// index nor another reader's projection. A nil receiver clones to nil, which
// keeps legacy journals (no direct field) projecting CallState.Direct == nil.
func (d *DirectSpecJSON) clone() *DirectSpecJSON {
	if d == nil {
		return nil
	}
	return &DirectSpecJSON{
		BaseSHA:     d.BaseSHA,
		Paths:       slices.Clone(d.Paths),
		Checks:      slices.Clone(d.Checks),
		IgnoreGlobs: slices.Clone(d.IgnoreGlobs),
	}
}

// Journal lines, one JSON object per line in <RunDir>/journal.jsonl.
// Field names are snake_case; time is wall-clock and never exposed to scripts.
type dispatchLine struct {
	Type    string    `json:"type"`
	Time    string    `json:"time"`
	Key     string    `json:"key"`
	Path    string    `json:"path"`
	Attempt int       `json:"attempt"`
	Route   routeJSON `json:"route"`
	Label   string    `json:"label"`
	// Phase is the phase() title the call inherits, purely additive
	// telemetry for the progress view: old journals decode it as "" and
	// replay never reads it.
	Phase string `json:"phase,omitempty"`
	// Kind is the call kind ("direct" for implement()); empty for review
	// calls, so v0 journals keep byte-identical dispatch lines.
	Kind CallKind `json:"kind,omitempty"`
	// ChosenAlias is the fallback alias the attempt actually dispatched
	// under when spillover fired; empty when the primary alias was used, so
	// non-spilled journals stay byte-identical. Route already carries the
	// chosen route; ChosenAlias names the alias it was resolved from, so a
	// re-attached attempt cools the fallback pool that actually 429'd.
	ChosenAlias string `json:"chosen_alias,omitempty"`
	// Direct is the implement() call's direct contract, omitempty so review
	// calls keep their exact dispatch bytes and legacy journals decode nil.
	// Additive: replay never reads it.
	Direct *DirectSpecJSON `json:"direct,omitempty"`
	// BaseSHA is the composed commit a base-pinned review (agent(..., base=C))
	// ran its temporary detached worktree in, omitempty so ordinary reviews
	// keep their exact dispatch bytes and legacy journals decode "". Direct
	// calls carry their base in Direct.BaseSHA instead. Additive: replay
	// never reads it — the read-only diff views do, so an in-flight or
	// uncleaned base-pinned review worktree diffs against the composed commit
	// instead of the run's pinned HEAD.
	BaseSHA string `json:"base_sha,omitempty"`
}

type settleLine struct {
	Type    string          `json:"type"`
	Time    string          `json:"time"`
	Key     string          `json:"key"`
	Path    string          `json:"path"`
	Attempt int             `json:"attempt"`
	Status  Status          `json:"status"`
	RunRef  string          `json:"run_ref"`
	Value   json.RawMessage `json:"value"`
	Report  string          `json:"report"`
	Error   string          `json:"error"`
	// Worktree and Verify are the direct-call settlement record: the managed
	// worktree path and the verification receipt. Both are omitempty, so
	// review settles keep their v0 bytes.
	Worktree string         `json:"worktree,omitempty"`
	Verify   *VerifyReceipt `json:"verify,omitempty"`
	// Usage is the attempt's reported spend. omitempty, so settles without
	// usage keep their v0 bytes.
	Usage *Usage `json:"usage,omitempty"`
}

// turnUsageLine durably records one attempt's spend through a finished
// backend turn when the next turn was refused or is being collected after an
// interruption. Replay ignores it for per-key state; only the usage tally
// sums it, and a settle line for the same (key, attempt) replaces every turn
// of it, so the spend is never double-counted. Additive: journals without
// one keep their exact bytes.
//
// The line carries the CUMULATIVE spend through Turn (every backend turn of
// the attempt so far, merged), keyed by (key, attempt, turn); the tally
// counts, per (key, attempt), only the highest-turn line, so a later
// cumulative line supersedes the earlier ones exactly. Turn is omitempty and
// omitted for turn 1, so single-turn journals keep their v1-v4 bytes and an
// absent or 0 turn decodes as turn 1.
type turnUsageLine struct {
	Type    string `json:"type"`
	Time    string `json:"time"`
	Key     string `json:"key"`
	Path    string `json:"path"`
	Attempt int    `json:"attempt"`
	Turn    int    `json:"turn,omitempty"`
	Usage   *Usage `json:"usage,omitempty"`
}

// normTurn maps a decoded or to-be-written turn to its ledger key: absent,
// zero or negative reads as turn 1 (full v1-v4 compatibility).
func normTurn(turn int) int {
	if turn <= 0 {
		return 1
	}
	return turn
}

// attemptID identifies one call attempt's turn for the usage ledgers.
type attemptID struct {
	key     string
	attempt int
	turn    int
}

type routeJSON struct {
	Executor string `json:"executor"`
	Model    string `json:"model"`
	Effort   string `json:"effort"`
	Profile  string `json:"profile"`
}

func routeOf(r Route) routeJSON {
	return routeJSON{r.Executor, r.Model, r.Effort, r.Profile}
}

func routeFromJSON(r routeJSON) Route {
	return Route{r.Executor, r.Model, r.Effort, r.Profile}
}

func journalTime(kind, value string) (time.Time, error) {
	t, err := time.Parse(time.RFC3339Nano, value)
	if err != nil {
		return time.Time{}, fmt.Errorf("bad %s time %q: %w", kind, value, err)
	}
	return t, nil
}

// keyState is the loaded journal state for one call key: the latest dispatch
// and settle lines with their times parsed at load. The dispatch is a value
// because a key exists only through its first dispatch; the loader rejects a
// settle without one.
type keyState struct {
	disp   dispatchLine
	sett   *settleLine
	dispAt time.Time
	settAt time.Time // zero when the key never settled
}

// settled: a settle line with no newer dispatch; the one rule replay and the
// read-only view share.
func (ks keyState) settled() bool {
	return ks.sett != nil && ks.disp.Attempt == ks.sett.Attempt
}

// callState projects the key's lines into the read-only view. Settled keeps
// the latest settle time even while a newer attempt is open (stall clock).
// The times were parsed at load, so the projection cannot fail; settAt is
// zero exactly when sett is nil (parseIndex sets them together), so both
// times project unconditionally. Label, Phase, Kind and Route come from the
// latest dispatch line, Error, Worktree and Verify from the settle; all are
// additive read-only projections that replay never reads.
func (ks keyState) callState(key string) CallState {
	cs := CallState{Key: key, Dispatched: ks.dispAt, Settled: ks.settAt,
		Label: ks.disp.Label, Phase: ks.disp.Phase, Route: routeFromJSON(ks.disp.Route),
		Kind: ks.disp.Kind, ChosenAlias: ks.disp.ChosenAlias,
		// A defensive deep copy: a reader mutating its projection can
		// neither corrupt the loaded index nor another reading of it.
		Direct:  ks.disp.Direct.clone(),
		BaseSHA: ks.disp.BaseSHA}
	if ks.settled() {
		cs.Path, cs.Attempt = ks.sett.Path, ks.sett.Attempt
		cs.Status, cs.RunRef = ks.sett.Status, ks.sett.RunRef
		cs.Error = ks.sett.Error
		cs.Worktree, cs.Verify = ks.sett.Worktree, ks.sett.Verify
		cs.Usage = ks.sett.Usage
	} else {
		cs.Path, cs.Attempt = ks.disp.Path, ks.disp.Attempt
	}
	return cs
}

// index is the journal's parsed content, built only by parseIndex.
type index struct {
	keys      map[string]keyState
	latest    map[string]Status // path -> status of its latest settle line, in journal order
	dispCount int               // dispatch lines loaded plus appended this run
	// usage accumulates the spend of EVERY settle line, including superseded
	// earlier attempts of a retried key: a failed attempt's tokens were spent
	// all the same, and the budgets and the status totals count them.
	usage usageTally
	// turnUsage holds the durable spend of open attempts, one entry per
	// (key, attempt, turn); each line carries the cumulative spend through
	// its turn, and a settle for the same attempt deletes every turn's entry.
	turnUsage map[attemptID]turnUsageLine
}

// effectiveUsage returns the tally over all settle lines plus the open
// attempts' durable turn_usage lines. Per (key, attempt) only the highest-turn
// turn_usage line counts: lines carry cumulative spend, so the highest turn is
// the fullest total and earlier turns are never double-counted.
func (idx *index) effectiveUsage() usageTally {
	t := idx.usage
	// latestTurn tracks the highest turn seen per (key, attempt).
	latestTurn := map[attemptID]int{}
	for id := range idx.turnUsage {
		base := attemptID{key: id.key, attempt: id.attempt}
		if id.turn > latestTurn[base] {
			latestTurn[base] = id.turn
		}
	}
	for id, l := range idx.turnUsage {
		if id.turn == latestTurn[attemptID{key: id.key, attempt: id.attempt}] {
			t.add(l.Usage)
		}
	}
	return t
}

// parseIndex parses the complete prefix of data and returns the index with
// the prefix's length. The kept lines' times are parsed once here, so no
// reader re-parses them; an unparsable time fails the load.
func parseIndex(data []byte) (index, int64, error) {
	idx := index{keys: map[string]keyState{}, latest: map[string]Status{}, turnUsage: map[attemptID]turnUsageLine{}}
	good := completePrefix(data)
	if err := idx.load(data[:good]); err != nil {
		return index{}, 0, err
	}
	for key, ks := range idx.keys {
		var err error
		if ks.dispAt, err = journalTime("dispatch", ks.disp.Time); err != nil {
			return index{}, 0, fmt.Errorf("key %q: %w", key, err)
		}
		if ks.sett != nil {
			if ks.settAt, err = journalTime("settle", ks.sett.Time); err != nil {
				return index{}, 0, fmt.Errorf("key %q: %w", key, err)
			}
		}
		idx.keys[key] = ks
	}
	return idx, good, nil
}

// journal owns the journal file: the parsed index and the synced appends.
// The index is read-only during a Run; mu serializes appends (lock order:
// runner.mu, then journal.mu).
type journal struct {
	mu  sync.Mutex
	f   *os.File
	end int64 // offset just past the last complete line
	idx index
}

func journalPath(runDir string) string { return filepath.Join(runDir, "journal.jsonl") }

// completePrefix returns the offset just past the last complete line: lines
// are written and fsynced one at a time, so later bytes are crash debris.
func completePrefix(data []byte) int64 {
	return int64(bytes.LastIndexByte(data, '\n') + 1)
}

func openJournal(path string) (*journal, error) {
	data, err := os.ReadFile(path)
	if err != nil && !os.IsNotExist(err) {
		return nil, err
	}
	idx, good, err := parseIndex(data)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", path, err)
	}
	f, err := os.OpenFile(path, os.O_CREATE|os.O_APPEND|os.O_RDWR, 0o644)
	if err != nil {
		return nil, err
	}
	if good < int64(len(data)) {
		// Truncate the torn tail before appending and fsync the truncation,
		// so the next append cannot fuse onto partial bytes.
		if err := f.Truncate(good); err != nil {
			f.Close()
			return nil, err
		}
		if err := f.Sync(); err != nil {
			f.Close()
			return nil, err
		}
	}
	return &journal{f: f, end: good, idx: idx}, nil
}

func (j *journal) close() error { return j.f.Close() }

// load parses the complete prefix; a malformed complete line fails the run.
// A line that breaks the journal's writing order fails too: a settle needs
// the key's latest dispatch at the same attempt, a dispatch attempt never
// drops below the key's latest, and a settle status is one the engine writes.
func (idx *index) load(data []byte) error {
	for i, ln := range bytes.Split(data, []byte("\n")) {
		if len(bytes.TrimSpace(ln)) == 0 {
			continue
		}
		if err := idx.loadLine(ln); err != nil {
			return fmt.Errorf("line %d: %w", i+1, err)
		}
	}
	return nil
}

// validJournalStatus reports the five settle statuses the engine writes,
// checked at the journal wire boundary when loading a line.
func validJournalStatus(s Status) bool {
	switch s {
	case StatusOK, StatusSchemaNull, StatusFailed, StatusVerifyFailed, StatusUnresolved:
		return true
	}
	return false
}

func (idx *index) loadLine(ln []byte) error {
	var head struct {
		Type string `json:"type"`
		Key  string `json:"key"`
	}
	if err := json.Unmarshal(ln, &head); err != nil {
		return err
	}
	ks, ok := idx.keys[head.Key]
	switch head.Type {
	case "dispatch":
		var d dispatchLine
		if err := json.Unmarshal(ln, &d); err != nil {
			return err
		}
		if ok && d.Attempt < ks.disp.Attempt {
			return fmt.Errorf("dispatch attempt %d drops below the key's latest %d", d.Attempt, ks.disp.Attempt)
		}
		ks.disp = d
		idx.dispCount++
	case "settle":
		var s settleLine
		if err := json.Unmarshal(ln, &s); err != nil {
			return err
		}
		if !ok {
			return fmt.Errorf("settle with no dispatch for key %q", head.Key)
		}
		if ks.disp.Attempt != s.Attempt {
			return fmt.Errorf("settle attempt %d does not match the latest dispatch attempt %d", s.Attempt, ks.disp.Attempt)
		}
		if !validJournalStatus(s.Status) {
			return fmt.Errorf("unknown settle status %q", s.Status)
		}
		ks.sett = &s
		idx.latest[s.Path] = s.Status
		idx.deleteTurnUsage(s.Key, s.Attempt) // the settle replaces every turn's turn_usage
		idx.usage.add(s.Usage)
	case "turn_usage":
		var t turnUsageLine
		if err := json.Unmarshal(ln, &t); err != nil {
			return err
		}
		if !ok {
			return fmt.Errorf("turn_usage with no dispatch for key %q", head.Key)
		}
		if ks.disp.Attempt != t.Attempt {
			return fmt.Errorf("turn_usage attempt %d does not match the latest dispatch attempt %d", t.Attempt, ks.disp.Attempt)
		}
		// Redundant once the attempt settled: the settle accounts the spend.
		if ks.settled() && ks.sett.Attempt == t.Attempt {
			break
		}
		idx.turnUsage[attemptID{t.Key, t.Attempt, normTurn(t.Turn)}] = t
	default:
		return fmt.Errorf("unknown line type %q", head.Type)
	}
	idx.keys[head.Key] = ks
	return nil
}

// deleteTurnUsage removes every durable turn_usage entry of one (key,
// attempt): a settle line replaces all of the attempt's turns with its own
// merged total. Caller holds j.mu when called on a live journal.
func (idx *index) deleteTurnUsage(key string, attempt int) {
	for id := range idx.turnUsage {
		if id.key == key && id.attempt == attempt {
			delete(idx.turnUsage, id)
		}
	}
}

// lookup returns key's loaded state from the in-memory index. The index
// itself is unsynchronized; a live journal (journal.lookup) holds j.mu, the
// lock its own appends take, so a reader racing a sibling's append sees a
// consistent index.
func (idx *index) lookup(key string) (keyState, bool) {
	ks, ok := idx.keys[key]
	return ks, ok
}

// lookup returns key's loaded state under j.mu, the lock the journal's own
// appends hold, so a reader racing a sibling's append sees a consistent index.
func (j *journal) lookup(key string) (keyState, bool) {
	j.mu.Lock()
	defer j.mu.Unlock()
	return j.idx.lookup(key)
}

// keysSnapshot returns a copy of every loaded key's state under j.mu, for the
// compose_tree() resolution that must scan the whole index while sibling
// threads append.
func (j *journal) keysSnapshot() map[string]keyState {
	j.mu.Lock()
	defer j.mu.Unlock()
	out := make(map[string]keyState, len(j.idx.keys))
	for k, ks := range j.idx.keys {
		out[k] = ks
	}
	return out
}

func (j *journal) appendDispatch(d *dispatchLine) error {
	b, err := json.Marshal(d)
	if err != nil {
		return err
	}
	// Parse the timestamp BEFORE the append: a bad time must fail without
	// writing a line whose parsed form the index cannot mirror, so
	// j.idx.keys can never desync from journal.jsonl.
	at, err := journalTime("dispatch", d.Time)
	if err != nil {
		return err
	}
	j.mu.Lock()
	defer j.mu.Unlock()
	if err := j.appendLine(b); err != nil {
		return err
	}
	j.idx.dispCount++
	// Keep the in-memory index a complete mirror of the journal: a call
	// dispatched and settled in THIS run must read exactly like the same
	// pair reloaded from disk (compose_tree resolves its sources from the
	// index, and the gate's duplicate-dispatch no-op reads it too).
	ks := j.idx.keys[d.Key]
	ks.disp, ks.dispAt = *d, at
	j.idx.keys[d.Key] = ks
	return nil
}

func (j *journal) appendSettle(s *settleLine) error {
	s.Usage = sanitizeUsage(s.Usage)
	b, err := json.Marshal(s)
	if err != nil {
		return err
	}
	// Like appendDispatch: parse before the append so a bad timestamp fails
	// without writing a line the index cannot mirror.
	at, err := journalTime("settle", s.Time)
	if err != nil {
		return err
	}
	j.mu.Lock()
	defer j.mu.Unlock()
	if err := j.appendLine(b); err != nil {
		return err
	}
	j.idx.latest[s.Path] = s.Status
	j.idx.deleteTurnUsage(s.Key, s.Attempt) // the settle replaces every turn's turn_usage
	j.idx.usage.add(s.Usage)
	ks := j.idx.keys[s.Key]
	ks.sett, ks.settAt = s, at
	j.idx.keys[s.Key] = ks
	return nil
}

// appendTurnUsage durably records one attempt's cumulative spend through one
// finished turn; a line already present for the same (key, attempt, turn), or
// a settle that already accounts the attempt, makes it a no-op, so the spend
// is never double-counted or duplicated across resumes. Turn 1 is written
// with the field omitted, keeping single-turn journals byte-identical to v4.
func (j *journal) appendTurnUsage(l *turnUsageLine) error {
	l.Usage = sanitizeUsage(l.Usage)
	j.mu.Lock()
	defer j.mu.Unlock()
	turn := normTurn(l.Turn)
	if turn == 1 {
		l.Turn = 0 // omit the field for turn 1 (v1-v4 byte compatibility)
	}
	id := attemptID{l.Key, l.Attempt, turn}
	if _, ok := j.idx.turnUsage[id]; ok {
		return nil
	}
	if ks, ok := j.idx.keys[l.Key]; ok && ks.settled() && ks.sett.Attempt == l.Attempt {
		return nil
	}
	b, err := json.Marshal(l)
	if err != nil {
		return err
	}
	if err := j.appendLine(b); err != nil {
		return err
	}
	j.idx.turnUsage[id] = *l
	return nil
}

// admissionTally returns the effective spend tally and whether a durable
// turn_usage line already exists for the attempt. Callers hold runner.mu
// first (lock order: runner.mu, then journal.mu).
func (j *journal) admissionTally(id attemptID) (usageTally, bool) {
	j.mu.Lock()
	defer j.mu.Unlock()
	_, durable := j.idx.turnUsage[id]
	return j.idx.effectiveUsage(), durable
}

// appendLine writes one marshaled line and fsyncs it; the caller holds j.mu.
// On a failed or short write it truncates back to the previous end, so a
// later append cannot fuse onto partial bytes.
func (j *journal) appendLine(b []byte) error {
	line := append(b, '\n')
	n, err := j.f.Write(line)
	if err == nil {
		err = j.f.Sync()
	}
	if err != nil {
		_ = j.f.Truncate(j.end)
		_ = j.f.Sync()
		return err
	}
	j.end += int64(n)
	return nil
}

// dispatchCount returns the number of dispatch lines in the journal, loaded
// plus appended. Called from the dispatch gate, which holds runner.mu; the
// lock order (runner.mu, then journal.mu) is preserved.
func (j *journal) dispatchCount() int {
	j.mu.Lock()
	defer j.mu.Unlock()
	return j.idx.dispCount
}

// usageTally returns a copy of the accumulated spend over all settle lines
// plus the open attempts' durable turn_usage lines, loaded plus appended.
// Callers hold runner.mu first (lock order: runner.mu, then journal.mu).
func (j *journal) usageTally() usageTally {
	j.mu.Lock()
	defer j.mu.Unlock()
	return j.idx.effectiveUsage()
}

// usageTally accumulates spend over every journaled settle line, superseded
// attempts included. USD is accounted in exact integer nano-dollars, so
// decimal limits compare exactly. The zero tally is a run with no settles.
type usageTally struct {
	tokens      int64
	usdNanos    int64
	knownTokens bool
	knownUSD    bool
	// tokenOverflow/usdOverflow latch irreversibly when an aggregate addition
	// would overflow int64: the budgets then fail closed forever and the
	// summary never presents a wrapped or non-finite number.
	tokenOverflow bool
	usdOverflow   bool
	unknownToken  string
	unknownUSD    string
	present       bool // some settle line carried a usage field
}

// add charges one settle line's usage; a line without usage marks both
// spend kinds unknown, so a set budget fails closed against a silent executor.
func (t *usageTally) add(u *Usage) {
	if u == nil {
		// A silent executor: substitute an unknown usage so both spend kinds
		// mark unknown and the tally stays not-present.
		u = &Usage{UnknownReason: "no usage reported"}
	} else {
		t.present = true
	}
	if n, ok := u.TotalTokens(); ok {
		if n > math.MaxInt64-t.tokens {
			t.tokenOverflow = true
			if t.unknownToken == "" {
				t.unknownToken = "token total overflow"
			}
		} else {
			t.tokens += n
			t.knownTokens = true
		}
	} else if t.unknownToken == "" {
		t.unknownToken = unknownReason(u, "tokens")
	}
	if c, ok := u.KnownCostNanos(); ok {
		if c > math.MaxInt64-t.usdNanos {
			t.usdOverflow = true
			if t.unknownUSD == "" {
				t.unknownUSD = "cost total overflow"
			}
		} else {
			t.usdNanos += c
			t.knownUSD = true
		}
	} else if t.unknownUSD == "" {
		t.unknownUSD = unknownReason(u, "cost")
	}
}

// unknownReason names why one spend kind is unknown.
func unknownReason(u *Usage, what string) string {
	if u.UnknownReason != "" {
		return u.UnknownReason
	}
	return "incomplete " + what + " usage"
}

// check returns the budget violation for one more dispatch, nil when it may
// proceed. A zero budget is unlimited; a set budget fails closed on unknown
// prior spend and stops at the budget, not past it. The USD comparison is in
// exact nano-dollars, so decimal limits hold across orderings.
func (t usageTally) check(maxTokens int64, maxUSD float64) error {
	if maxTokens > 0 {
		if t.tokenOverflow || t.unknownToken != "" {
			return fmt.Errorf("budget error: prior token usage unknown (%s); fail closed on --max-tokens %d", t.unknownToken, maxTokens)
		}
		if t.tokens >= maxTokens {
			return fmt.Errorf("budget exceeded: %d tokens spent reach --max-tokens %d", t.tokens, maxTokens)
		}
	}
	if maxUSD > 0 {
		if t.usdOverflow || t.unknownUSD != "" {
			return fmt.Errorf("budget error: prior cost usage unknown (%s); fail closed on --max-usd %g", t.unknownUSD, maxUSD)
		}
		maxNanos, ok := usdToNanos(maxUSD)
		if !ok {
			return fmt.Errorf("budget error: --max-usd %g is outside the supported range; fail closed", maxUSD)
		}
		if t.usdNanos >= maxNanos {
			return fmt.Errorf("budget exceeded: $%.4f spent reach --max-usd %g", float64(t.usdNanos)/usdScale, maxUSD)
		}
	}
	return nil
}

func now() string { return time.Now().UTC().Format(time.RFC3339Nano) }
