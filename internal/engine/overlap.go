package engine

import (
	"fmt"
	"slices"
	"strings"
	"sync"
)

// pathScope holds the paths reserved by the implement() calls of one
// parallel() or pipeline() frame, so concurrent direct calls with
// pairwise-overlapping paths are refused before either launches, unless a
// call passes allow_overlap. A scope lives exactly as long as its frame:
// reservations are never released inside it, so a fast first call cannot
// free its paths out from under a slower sibling still being scheduled.
//
// Reservations are keyed by OWNER, not by call: two reservations conflict
// only when their owners differ, and an owner's reservations ACCUMULATE
// across the calls it makes (a pipeline item's stages, or a re-attached
// call), so a later call never drops an earlier one's paths. See
// scopeBinding for how a frame's scope is paired with the owner its branch
// reserves under.
type pathScope struct {
	mu      sync.Mutex
	byOwner map[string][]string // reservation owner -> normalized paths
}

func newPathScope() *pathScope {
	return &pathScope{byOwner: map[string][]string{}}
}

// scopeBinding pairs one frame's path scope with the owner its branch
// reserves under, and chains to the enclosing frame's binding. Pairing per
// FRAME is what keeps nesting honest: a parallel() frame's children reserve
// under their branch call-tree path (siblings are concurrent and must stay
// disjoint), a pipeline() item thread reserves under its own call-tree path
// — unique per item and stable across resume — which its sequential stage
// threads inherit, so the stages of one item may touch the same paths while
// different items still conflict, and a nested frame checks and registers
// against every enclosing frame under ITS parent's owner, so nesting can
// neither bypass the guard nor self-conflict with the enclosing item's own
// earlier stage. Nil scope outside every frame.
type scopeBinding struct {
	parent *scopeBinding
	scope  *pathScope
	owner  string
}

// reserve registers paths under this binding's owner in every enclosing
// scope and refuses a pairwise prefix overlap with a DIFFERENT owner's
// reservation in any of them. The owner is taken per level, so paths a
// binding's own branch already reserved never conflict with it while another
// branch's do. An allow_overlap call neither checks nor reserves, which is
// what permits best-of-N races. Every level of the chain is locked
// innermost-first — the order every reserve walks, and a strict nesting of
// distinct scopes — so concurrent reserves cannot deadlock.
func (s *scopeBinding) reserve(paths []string, allowOverlap bool) error {
	if s == nil || allowOverlap {
		return nil
	}
	// Paths arrive validated and normalized by NewDirectSpec.
	var chain []*scopeBinding
	for b := s; b != nil; b = b.parent {
		chain = append(chain, b)
	}
	for _, b := range chain {
		b.scope.mu.Lock()
	}
	defer func() {
		for _, b := range chain {
			b.scope.mu.Unlock()
		}
	}()
	for _, b := range chain {
		for other, res := range b.scope.byOwner {
			if other == b.owner {
				continue
			}
			for _, a := range paths {
				for _, p := range res {
					if pathsOverlap(a, p) {
						return fmt.Errorf("paths %q and %q overlap across concurrent implement() calls in one frame (give each concurrent call disjoint paths or pass allow_overlap=True to race them)", a, p)
					}
				}
			}
		}
	}
	// Accumulate, never overwrite: an owner's earlier reservations stay held
	// for the rest of the frame. The elements are copied so mutating the
	// caller's slice can never corrupt the reservation.
	for _, b := range chain {
		for _, p := range paths {
			if !slices.Contains(b.scope.byOwner[b.owner], p) {
				b.scope.byOwner[b.owner] = append(b.scope.byOwner[b.owner], p)
			}
		}
	}
	return nil
}

// pathsOverlap reports a pairwise prefix overlap at a path boundary: equal
// paths, or one a parent directory of the other.
func pathsOverlap(a, b string) bool {
	return a == b || strings.HasPrefix(b, a+"/") || strings.HasPrefix(a, b+"/")
}
