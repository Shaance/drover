package main

import (
	"context"
	"fmt"
	"slices"

	"github.com/Shaance/drover/internal/engine"
)

// land_dag.go is the authoritative composition DAG of a run: the compose_tree()
// results a landing may read as packet bases, re-derived from the run's own
// journal before any of them is trusted. compositions.json is a file the
// operator or a crash can edit, truncate or delete, so every record a landing
// reads is re-checked (land_dag_journal.go) rather than believed.

// coveredSource is one transitive source of a composed base as the run's
// journal states it: a settled implement() packet whose verified changes the
// composed commit carries.
type coveredSource struct {
	PacketID     string
	CallPath     string
	HerderRunID  string
	Worktree     string
	BaseSHA      string
	TreeOID      string
	ChangedFiles []string
	Checks       []string
}

// composedChain is one composed commit's validated ancestry: the composed
// records from the root-most composition down to the commit itself, the real
// repository commit at the bottom of the chain, and the transitive sources the
// whole chain carries.
type composedChain struct {
	chain    []engine.ComposedTree
	rootBase string
	covered  []coveredSource
}

// journalRunIndex indexes the journal's direct calls by the herder run each
// produced: the only identity a composition sidecar source may name, and the
// one mapping the landing's supersession, ship gates and composition
// cross-check all read. A herder run claimed by two different direct calls
// names two packets, so the index keeps every claimant in journal order and the
// readers word their own refusal: none of them may pick among an ambiguous run.
type journalRunIndex struct {
	claims map[string][]engine.CallState
	// order lists the claimed run IDs in journal order, so a refusal names the
	// same pair every time.
	order []string
}

// newJournalRunIndex indexes states by herder run ID. A later state of the SAME
// call key replaces the attempt before it (one call, one claim); a different
// call key claiming the same run stays as a second claim.
func newJournalRunIndex(states []engine.CallState) journalRunIndex {
	idx := journalRunIndex{claims: map[string][]engine.CallState{}}
	for _, cs := range states {
		if cs.Kind != engine.CallKindDirect || cs.RunRef == "" {
			continue
		}
		prior, seen := idx.claims[cs.RunRef]
		if !seen {
			idx.order = append(idx.order, cs.RunRef)
			idx.claims[cs.RunRef] = []engine.CallState{cs}
			continue
		}
		replaced := false
		for i, prev := range prior {
			if prev.Key == cs.Key {
				prior[i], replaced = cs, true
			}
		}
		if !replaced {
			idx.claims[cs.RunRef] = append(prior, cs)
		}
	}
	return idx
}

// one returns the single direct call that produced run: ok is false when no
// call claims it and when more than one does, so a caller that must not guess
// learns nothing from an ambiguous run.
func (idx journalRunIndex) one(run string) (engine.CallState, bool) {
	claims := idx.claims[run]
	if len(claims) != 1 {
		return engine.CallState{}, false
	}
	return claims[0], true
}

// ambiguous returns every run ID two or more distinct direct calls claim, in
// journal order.
func (idx journalRunIndex) ambiguous() []string {
	var out []string
	for _, run := range idx.order {
		if len(idx.claims[run]) > 1 {
			out = append(out, run)
		}
	}
	return out
}

// composeDAG is a run's composition sidecar indexed by composed commit, plus the
// journal state every source is verified against.
type composeDAG struct {
	// composed indexes the run's composition sidecar by composed commit; two
	// records naming one commit already failed closed when it was read.
	composed compositionIndex
	// runs indexes the journal's direct calls by herder run ID.
	runs journalRunIndex
	// m is the run's metadata: on a v8+ run a packet base that differs from the
	// run's own base can only be a composed commit, so a missing record fails
	// closed instead of being read as an ordinary base.
	m *meta
	// chains memoizes each composed commit's validated chain.
	chains map[string]*composedChain
}

// loadComposeDAG reads and indexes the run's composition sidecar. A corrupt
// sidecar, a symlinked one, an invalid key, two records claiming the same
// composed commit, and two direct calls claiming one herder run all fail
// closed: no landing composes from a record set it cannot trust.
//
// A run with no composition records has nothing to cross-check, so the journal
// ambiguity check is skipped: the per-run identity check exists only to stop a
// sidecar source from naming an ambiguous call.
func loadComposeDAG(runDir string, m *meta, states []engine.CallState) (*composeDAG, error) {
	composed, err := readCompositionIndex(runDir)
	if err != nil {
		return nil, fmt.Errorf("land: %w", err)
	}
	d := &composeDAG{composed: composed, runs: newJournalRunIndex(states), m: m,
		chains: map[string]*composedChain{}}
	if len(composed) == 0 {
		return d, nil
	}
	for _, runRef := range d.runs.ambiguous() {
		claims := d.runs.claims[runRef]
		return nil, fmt.Errorf("land: herder run %s is journaled by two direct calls (%s, %s); refusing an ambiguous composition source",
			runRef, claims[0].Path, claims[1].Path)
	}
	return d, nil
}

// isComposed reports whether commitOID is a recorded composed commit.
func (d *composeDAG) isComposed(commitOID string) bool {
	return d.composed.composed(commitOID)
}

// resolve walks commitOID's composition chain back to the real repository commit
// at its bottom — validating every record and every source against the journal
// on the way — and returns the memoized chain. A cycle, a key that does not
// reproduce from its own fields, an empty base, an incomplete chain and a source
// the journal does not support all fail closed.
func (d *composeDAG) resolve(commitOID string) (*composedChain, error) {
	if commitOID == "" {
		return nil, nil
	}
	if c, ok := d.chains[commitOID]; ok {
		return c, nil
	}
	// Walk leaf-first up to the first non-composed commit, refusing a cycle
	// before it can loop.
	var leafFirst []engine.ComposedTree
	visited := map[string]bool{}
	for cur := commitOID; ; {
		rec, ok := d.composed[cur]
		if !ok {
			break
		}
		if visited[cur] {
			return nil, fmt.Errorf("land: compositions.json cycle at composed commit %s; refusing", shortSHA(cur))
		}
		visited[cur] = true
		if err := validateCompositionRecord(rec); err != nil {
			return nil, err
		}
		leafFirst = append(leafFirst, rec)
		if rec.BaseSHA == "" {
			return nil, fmt.Errorf("land: compositions.json record %s has an empty base_sha; refusing", shortSHA(rec.CommitOID))
		}
		cur = rec.BaseSHA
	}
	if len(leafFirst) == 0 {
		return nil, nil
	}
	// The chain runs root-most first; the covered sources follow it, so a
	// composition built on another one carries the deeper chain's sources too.
	slices.Reverse(leafFirst)
	rootBase := leafFirst[0].BaseSHA
	if _, ok := d.composed[rootBase]; ok {
		return nil, fmt.Errorf("land: compositions.json cycle through %s; refusing", shortSHA(rootBase))
	}
	// The walk stops at the first commit no record names. On a v8+ run that
	// commit can only be the run's own base: any other stop means a record
	// between the chain's root and the run base was removed, and the chain
	// would silently lose those sources (and their checks) from the landing.
	if d.m.Version >= metaVersionComposed && rootBase != d.m.baseSHA() {
		return nil, fmt.Errorf("land: compositions.json: composition chain for %s ended at %s, want run base %s (missing intermediate composition record); refusing",
			shortSHA(commitOID), shortSHA(rootBase), shortSHA(d.m.baseSHA()))
	}
	covered, err := d.chainSources(leafFirst)
	if err != nil {
		return nil, err
	}
	chain := &composedChain{chain: leafFirst, rootBase: rootBase, covered: covered}
	d.chains[commitOID] = chain
	return chain, nil
}

// chainSources projects every source of the chain's records from the journal,
// root-most record first and deduplicated by call path, so a composition built
// on another one carries the deeper chain's sources exactly once.
func (d *composeDAG) chainSources(leafFirst []engine.ComposedTree) ([]coveredSource, error) {
	covered := make([]coveredSource, 0, len(leafFirst))
	seen := map[string]bool{}
	for _, rec := range leafFirst {
		for i, src := range rec.Sources {
			cs, err := d.journalSource(rec, i, src)
			if err != nil {
				return nil, err
			}
			if seen[cs.CallPath] {
				continue
			}
			seen[cs.CallPath] = true
			covered = append(covered, cs)
		}
	}
	return covered, nil
}

// unrecordedBase refuses a packet base that a v8+ run's sidecar should name and
// does not: the sidecar is a file the operator or a crash can delete, and a
// composed commit is indistinguishable from an ordinary one once the record
// naming it is gone. The only other way a packet base can differ from the run's
// own base is compose_tree(), so the guard holds with the sidecar missing too.
func (d *composeDAG) unrecordedBase(id, base string) error {
	if !unrecordedComposedBase(d.m, d.composed, base) {
		return nil
	}
	return fmt.Errorf("packet %s references composed commit %s which is missing from compositions.json", id, shortSHA(base))
}

// ancestry resolves one packet base into its real repository base and the
// transitive sources its composed chain carries: the identity every landing
// rule reads. A base that is neither the run's own nor recorded as a composed
// commit on a v8+ run fails closed, so a deleted sidecar can never turn a
// composed packet into an ordinary one.
func (d *composeDAG) ancestry(base string) (rootBase string, covered []coveredSource, err error) {
	if base == "" || !d.isComposed(base) {
		return base, nil, nil
	}
	c, err := d.resolve(base)
	if err != nil {
		return "", nil, err
	}
	if c == nil {
		return base, nil, nil
	}
	return c.rootBase, c.covered, nil
}

// ensureComposed restores every composed commit in commitOID's chain into the
// repository and verifies each one is exactly the deterministic commit its
// record names: a `git gc --prune=now` between the run and the landing takes
// the unreferenced composed commits, and the landing must still compose from
// them. A commit whose tree, base or message disagrees with the record fails
// the deterministic-identity check instead of authorizing a commit this run
// never produced.
func (d *composeDAG) ensureComposed(ctx context.Context, repo, runDir, commitOID string) error {
	c, err := d.resolve(commitOID)
	if err != nil || c == nil {
		return err
	}
	for _, rec := range c.chain {
		packPath, err := engine.ComposedPackPath(runDir, rec.Key)
		if err != nil {
			return fmt.Errorf("land: %w", err)
		}
		if err := ensureComposedInRepo(ctx, repo, runDir, rec, packPath); err != nil {
			return fmt.Errorf("land: %w", err)
		}
	}
	return nil
}
