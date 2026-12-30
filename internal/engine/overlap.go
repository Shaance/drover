package engine

import (
	"fmt"
	"strings"
	"sync"
)

// pathScope tracks the paths reserved by the implement() calls of one
// parallel() or pipeline() frame, so concurrent direct calls with
// pairwise-overlapping paths are refused before either launches, unless a
// call passes allow_overlap. A scope lives exactly as long as its frame:
// reservations are never released inside it, so a fast first call cannot
// free its paths out from under a slower sibling still being scheduled. A
// nested frame gets a scope whose parent is the enclosing frame's scope; a
// reserve checks and registers across the whole chain, so nesting cannot
// bypass the guard in either order.
//
// Reservations are keyed by OWNER, not by call: two reservations conflict
// only when their owners differ. A parallel() frame's children reserve under
// their call key (siblings are concurrent and must stay disjoint, and a
// re-attaching call keeps its own reservation). A pipeline() item thread
// reserves under a dedicated item owner inherited by its sequential stage
// threads, so the stages of one item may touch the same paths while
// different items — different owners, running concurrently — still conflict.
type pathScope struct {
	mu      sync.Mutex
	parent  *pathScope
	byOwner map[string][]string // reservation owner -> normalized paths
}

func newPathScope(parent *pathScope) *pathScope {
	return &pathScope{parent: parent, byOwner: map[string][]string{}}
}

// reserve registers the owner's paths in every enclosing scope and refuses a
// pairwise prefix overlap with a DIFFERENT owner's reservation in any of
// them. The same owner re-reserving keeps its reservation (a re-attached
// call, or one item's later stage); an allow_overlap call neither reserves
// nor checks, which is what permits best-of-N races. The whole chain is
// locked innermost-first, the order every reserve walks, so concurrent
// reserves cannot deadlock.
func (s *pathScope) reserve(owner string, paths []string, allowOverlap bool) error {
	if s == nil || allowOverlap {
		return nil
	}
	// Paths arrive validated and normalized by NewDirectSpec.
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
		for other, res := range sc.byOwner {
			if other == owner {
				continue
			}
			for _, a := range paths {
				for _, b := range res {
					if pathsOverlap(a, b) {
						return fmt.Errorf("paths %q and %q overlap across concurrent implement() calls in one frame (give each concurrent call disjoint paths or pass allow_overlap=True to race them)", a, b)
					}
				}
			}
		}
	}
	for _, sc := range chain {
		sc.byOwner[owner] = paths
	}
	return nil
}

// pathsOverlap reports a pairwise prefix overlap at a path boundary: equal
// paths, or one a parent directory of the other.
func pathsOverlap(a, b string) bool {
	return a == b || strings.HasPrefix(b, a+"/") || strings.HasPrefix(a, b+"/")
}
