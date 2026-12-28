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
// under a slower sibling still being scheduled. A nested parallel() frame
// gets a scope whose parent is the enclosing frame's scope; a reserve checks
// and registers across the whole chain, so nesting cannot bypass the guard
// in either order.
type pathScope struct {
	mu     sync.Mutex
	parent *pathScope
	byKey  map[string][]string // call key -> normalized paths
}

func newPathScope(parent *pathScope) *pathScope {
	return &pathScope{parent: parent, byKey: map[string][]string{}}
}

// reserve registers the call's paths in every enclosing scope and refuses a
// pairwise prefix overlap with a different call's reservation in any of them.
// A call re-attaching to its own open attempt keeps its reservation; an
// allow_overlap call neither reserves nor checks, which is what permits
// best-of-N races. The whole chain is locked innermost-first, the order every
// reserve walks, so concurrent reserves cannot deadlock.
func (s *pathScope) reserve(key string, paths []string, allowOverlap bool) error {
	if s == nil || allowOverlap {
		return nil
	}
	// Paths arrive validated by checkRelPath (at most one trailing slash), so
	// normRelPath is the same normalizer unpackImplementArgs applies.
	norm := make([]string, len(paths))
	for i, p := range paths {
		norm[i] = normRelPath(p)
	}
	var chain []*pathScope
	for sc := s; sc != nil; sc = sc.parent {
		chain = append(chain, sc)
	}
	for _, sc := range chain {
		sc.mu.Lock()
	}
	defer func() {
		for _, sc := range chain {
			sc.mu.Unlock()
		}
	}()
	for _, sc := range chain {
		for other, res := range sc.byKey {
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
	}
	for _, sc := range chain {
		sc.byKey[key] = norm
	}
	return nil
}

// pathsOverlap reports a pairwise prefix overlap at a path boundary: equal
// paths, or one a parent directory of the other.
func pathsOverlap(a, b string) bool {
	return a == b || strings.HasPrefix(b, a+"/") || strings.HasPrefix(a, b+"/")
}
