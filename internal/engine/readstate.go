package engine

import (
	"bytes"
	"fmt"
	"os"
	"path/filepath"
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
}

// ReadState returns the journal's per-key state, sorted by Path then Key. It
// is read-only: it never creates, truncates or writes the journal, and on a
// journal with a torn tail (crash debris after the last newline) it returns
// the complete prefix and leaves the file's bytes unchanged. A missing
// journal reads as empty. A malformed complete line is an error. Decoding
// reuses the journal's own loader on an in-memory index, so the read-only
// projection cannot diverge from the writer's replay.
func ReadState(runDir string) ([]CallState, error) {
	data, err := os.ReadFile(filepath.Join(runDir, "journal.jsonl"))
	if err != nil {
		if os.IsNotExist(err) {
			return nil, nil
		}
		return nil, err
	}
	j := &journal{keys: map[string]keyState{}, latest: map[string]Status{}}
	good := int64(bytes.LastIndexByte(data, '\n') + 1)
	if err := j.load(data[:good]); err != nil {
		return nil, fmt.Errorf("journal: %w", err)
	}
	out := make([]CallState, 0, len(j.keys))
	for key, ks := range j.keys {
		cs := CallState{Key: key}
		if ks.sett != nil && (ks.disp == nil || ks.disp.Attempt <= ks.sett.Attempt) {
			cs.Path, cs.Attempt = ks.sett.Path, ks.sett.Attempt
			cs.Status, cs.RunRef = ks.sett.Status, ks.sett.RunRef
			if cs.Settled, err = time.Parse(time.RFC3339Nano, ks.sett.Time); err != nil {
				return nil, fmt.Errorf("journal: bad settle time %q: %w", ks.sett.Time, err)
			}
			if ks.disp != nil && ks.disp.Attempt == ks.sett.Attempt {
				if cs.Dispatched, err = time.Parse(time.RFC3339Nano, ks.disp.Time); err != nil {
					return nil, fmt.Errorf("journal: bad dispatch time %q: %w", ks.disp.Time, err)
				}
			}
		} else {
			// A dispatch line without a settle for its attempt: open. An
			// older attempt's settle is still the key's latest settle time,
			// so Settled keeps it for the stall clock.
			cs.Path, cs.Attempt = ks.disp.Path, ks.disp.Attempt
			if cs.Dispatched, err = time.Parse(time.RFC3339Nano, ks.disp.Time); err != nil {
				return nil, fmt.Errorf("journal: bad dispatch time %q: %w", ks.disp.Time, err)
			}
			if ks.sett != nil {
				if cs.Settled, err = time.Parse(time.RFC3339Nano, ks.sett.Time); err != nil {
					return nil, fmt.Errorf("journal: bad settle time %q: %w", ks.sett.Time, err)
				}
			}
		}
		out = append(out, cs)
	}
	slices.SortFunc(out, func(a, b CallState) int {
		if c := strings.Compare(a.Path, b.Path); c != 0 {
			return c
		}
		return strings.Compare(a.Key, b.Key)
	})
	return out, nil
}
