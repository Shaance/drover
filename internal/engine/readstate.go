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
