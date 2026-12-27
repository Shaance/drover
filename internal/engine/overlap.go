package engine

import (
	"fmt"
	"strings"
	"sync"
)

// pathScope tracks the paths reserved by the implement() calls of one
// parallel() frame, so sibling direct calls with pairwise-overlapping paths
// are refused before either launches, unless a call passes allow_overlap.
// A scope lives exactly as long as its frame: reservations are never
// released inside it, so a fast first call cannot free its paths out from
// under a slower sibling still being scheduled.
type pathScope struct {
	mu    sync.Mutex
	byKey map[string][]string // call key -> normalized paths
}

func newPathScope() *pathScope { return &pathScope{byKey: map[string][]string{}} }

// reserve registers the call's paths and refuses a pairwise prefix overlap
// with a different call's reservation in the same frame. A call re-attaching
// to its own open attempt keeps its reservation; an allow_overlap call
// neither reserves nor checks, which is what permits best-of-N races.
func (s *pathScope) reserve(key string, paths []string, allowOverlap bool) error {
	if s == nil || allowOverlap {
		return nil
	}
	norm := make([]string, len(paths))
	for i, p := range paths {
		norm[i] = strings.TrimRight(p, "/")
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	for other, res := range s.byKey {
		if other == key {
			continue
		}
		for _, a := range norm {
			for _, b := range res {
				if pathsOverlap(a, b) {
					return fmt.Errorf("paths %q and %q overlap across sibling implement() calls in one parallel() (give each call disjoint paths or pass allow_overlap=True to race them)", a, b)
				}
			}
		}
	}
	s.byKey[key] = norm
	return nil
}

// pathsOverlap reports a pairwise prefix overlap at a path boundary: equal
// paths, or one a parent directory of the other.
func pathsOverlap(a, b string) bool {
	return a == b || strings.HasPrefix(b, a+"/") || strings.HasPrefix(a, b+"/")
}
