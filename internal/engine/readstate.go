package engine

import (
	"fmt"
	"os"
	"slices"
	"strings"
	"time"
)

// CallState is the read-only view of one call key's latest journal state.
type CallState struct {
	Path, Key  string
	Attempt    int       // latest attempt for this key
	Dispatched time.Time // that attempt's dispatch time
	Status     Status    // "" while the attempt is open
	Settled    time.Time // the key's latest settle time, also while a newer attempt is open; zero when the key never settled
	RunRef     string
	// Label, Phase and Route project the key's latest dispatch line, Error
	// its settle line. They are additive: replay never reads them, and old
	// journals without a phase decode Phase as "".
	Label, Phase, Error string
	Route               Route
	Kind                CallKind
	// ChosenAlias is the fallback alias the attempt dispatched under when
	// spillover fired; empty when the primary alias was used. Additive:
	// replay never reads it, and old journals decode "".
	ChosenAlias string
	// Direct is the implement() call's direct contract as journaled on its
	// dispatch line, a defensive copy. Additive: replay never reads it, and
	// old journals (and review calls) decode it nil.
	Direct *DirectSpecJSON
	// BaseSHA is the composed commit a base-pinned review (agent(..., base=C))
	// ran its temporary detached worktree in, projected from the dispatch
	// line. Empty for ordinary reviews and for legacy journals. Additive:
	// replay never reads it; the diff views do, so an in-flight or uncleaned
	// review worktree is diffed against C rather than the run's pinned HEAD.
	BaseSHA  string
	Worktree string
	Verify   *VerifyReceipt
	// Usage is the latest settle line's reported spend, nil when it carried
	// none. Additive: replay never reads it, and old journals decode nil.
	Usage *Usage
}

// readIndex loads the journal's complete prefix once; a missing journal
// reads as empty. Shared by the read-only views so one read cannot skew
// against another.
func readIndex(runDir string) (index, error) {
	data, err := os.ReadFile(journalPath(runDir))
	if err != nil && !os.IsNotExist(err) {
		return index{}, err
	}
	idx, _, err := parseIndex(data) // nil data parses as an empty journal
	if err != nil {
		return index{}, fmt.Errorf("journal: %w", err)
	}
	return idx, nil
}

// projectStates projects the index's per-key state, sorted by Path then Key.
func projectStates(idx *index) []CallState {
	out := make([]CallState, 0, len(idx.keys))
	for key, ks := range idx.keys {
		out = append(out, ks.callState(key))
	}
	slices.SortFunc(out, func(a, b CallState) int {
		if c := strings.Compare(a.Path, b.Path); c != 0 {
			return c
		}
		return strings.Compare(a.Key, b.Key)
	})
	return out
}

// ReadState returns the journal's per-key state, sorted by Path then Key. It
// is read-only: it never creates, truncates or writes the journal, and on a
// journal with a torn tail (crash debris after the last newline) it returns
// the complete prefix and leaves the file's bytes unchanged. A missing
// journal reads as empty. A malformed complete line is an error. Decoding
// goes through the same parseIndex and per-key projection as the writer, so
// the read-only view cannot diverge from the writer's replay.
func ReadState(runDir string) ([]CallState, error) {
	states, _, err := ReadStateAndUsage(runDir)
	return states, err
}

// UsageSummary is the run's total spend over ALL journaled settle lines,
// superseded attempts included, plus the open attempts' durable turn_usage
// lines, for the read-only status view.
type UsageSummary struct {
	Present bool     // some settle line carried a usage field
	Tokens  *int64   // sum of known token totals; nil when none are known
	CostUSD *float64 // sum of known costs; nil when none are known
	// TokensPartial and CostPartial mark the dimension whose rendered figure
	// is only a lower bound, tracked separately so an exact total never
	// carries the other dimension's marker.
	TokensPartial bool
	CostPartial   bool
}

// summary projects the tally; a run without any usage field projects the
// zero summary, so old runs render byte-identical.
func (t usageTally) summary() UsageSummary {
	var s UsageSummary
	s.Present = t.present
	if t.knownTokens {
		s.Tokens = &t.tokens
		s.TokensPartial = t.tokenOverflow || t.unknownToken != ""
	}
	if t.knownUSD {
		c := float64(t.usdNanos) / usdScale
		s.CostUSD = &c
		s.CostPartial = t.usdOverflow || t.unknownUSD != ""
	}
	return s
}

// ReadStateAndUsage returns the journal's per-key state and total spend from
// ONE read of journal.jsonl, so a snapshot's calls and totals come from the
// same frame. Read-only like ReadState.
func ReadStateAndUsage(runDir string) ([]CallState, UsageSummary, error) {
	idx, err := readIndex(runDir)
	if err != nil {
		return nil, UsageSummary{}, err
	}
	return projectStates(&idx), idx.effectiveUsage().summary(), nil
}

// ReadUsageSummary returns the run's total spend over ALL journaled settle
// lines, superseded attempts included, so status shows true total spend, not
// just the headline attempts ReadState projects. Read-only like ReadState.
func ReadUsageSummary(runDir string) (UsageSummary, error) {
	_, sum, err := ReadStateAndUsage(runDir)
	return sum, err
}
