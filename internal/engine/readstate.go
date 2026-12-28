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
	Worktree            string
	Verify              *VerifyReceipt
	// Usage is the latest settle line's reported spend, nil when it carried
	// none. Additive: replay never reads it, and old journals decode nil.
	Usage *Usage
}

// ReadState returns the journal's per-key state, sorted by Path then Key. It
// is read-only: it never creates, truncates or writes the journal, and on a
// journal with a torn tail (crash debris after the last newline) it returns
// the complete prefix and leaves the file's bytes unchanged. A missing
// journal reads as empty. A malformed complete line is an error. Decoding
// goes through the same parseIndex and per-key projection as the writer, so
// the read-only view cannot diverge from the writer's replay.
func ReadState(runDir string) ([]CallState, error) {
	data, err := os.ReadFile(journalPath(runDir))
	if err != nil {
		if os.IsNotExist(err) {
			return nil, nil
		}
		return nil, err
	}
	idx, _, err := parseIndex(data)
	if err != nil {
		return nil, fmt.Errorf("journal: %w", err)
	}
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
	return out, nil
}

// UsageSummary is the run's total spend over ALL journaled settle lines,
// superseded attempts included, for the read-only status view.
type UsageSummary struct {
	Present bool     // some settle line carried a usage field
	Tokens  *int64   // sum of known token totals; nil when none are known
	CostUSD *float64 // sum of known costs; nil when none are known
	Partial bool     // a rendered figure is only a lower bound
}

// summary projects the tally; a run without any usage field projects the
// zero summary, so old runs render byte-identical. Partial marks a rendered
// figure that is only a lower bound.
func (t usageTally) summary() UsageSummary {
	var s UsageSummary
	s.Present = t.present
	s.Partial = t.present && (t.knownTokens && t.unknownToken != "" || t.knownUSD && t.unknownUSD != "")
	if t.knownTokens {
		s.Tokens = &t.tokens
	}
	if t.knownUSD {
		s.CostUSD = &t.usd
	}
	return s
}

// ReadUsageSummary returns the run's total spend over ALL journaled settle
// lines, superseded attempts included, so status shows true total spend, not
// just the headline attempts ReadState projects. Read-only like ReadState.
func ReadUsageSummary(runDir string) (UsageSummary, error) {
	data, err := os.ReadFile(journalPath(runDir))
	if err != nil {
		if os.IsNotExist(err) {
			return UsageSummary{}, nil
		}
		return UsageSummary{}, err
	}
	idx, _, err := parseIndex(data)
	if err != nil {
		return UsageSummary{}, fmt.Errorf("journal: %w", err)
	}
	return idx.usage.summary(), nil
}
