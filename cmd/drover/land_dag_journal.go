package main

import (
	"fmt"
	"slices"

	"github.com/Shaance/drover/internal/engine"
)

// land_dag_journal.go is the journal half of the composition DAG: the record
// identity check and the per-source projection that reads a landing's checks
// and changed files from the run's own journal instead of the sidecar.

// validateCompositionRecord re-derives one sidecar record's identity from its
// own fields: the key must reproduce from the path, base and sources it claims,
// so a hand-edited record cannot rename its commit, tree or packfile to another
// composition's.
func validateCompositionRecord(rec engine.ComposedTree) error {
	if want := engine.ComposeKey(rec.Path, rec.BaseSHA, rec.Sources); rec.Key != want {
		return fmt.Errorf("land: compositions.json record %s: key %s does not reproduce from its path, base and sources (want %s); refusing",
			shortSHA(rec.CommitOID), shortSHA(rec.Key), shortSHA(want))
	}
	return nil
}

// journalSource validates one sidecar source against the journaled call it
// claims to be and projects it from that CallState, so the checks and changed
// files a landing acts on are the ones the run actually recorded. Every field a
// landing reads is compared — including the call KEY, the settle status and the
// verify receipt, so a same-tree sibling cannot be substituted for the call the
// composition actually named, and a failed or unverified call can never pose as
// a covered source. A source the journal does not support is a tampered record,
// not a composition.
func (d *composeDAG) journalSource(rec engine.ComposedTree, i int, src engine.ComposeSource) (coveredSource, error) {
	bad := func(format string, args ...any) (coveredSource, error) {
		return coveredSource{}, fmt.Errorf("land: compositions.json record %s: sources[%d] "+format+"; refusing",
			append([]any{shortSHA(rec.CommitOID), i}, args...)...)
	}
	cs, ok := d.byRun[src.HerderRunID]
	if !ok {
		return bad("names herder run %q which no journaled direct call produced", src.HerderRunID)
	}
	// The run's own base: the base a source with no journaled base of its own
	// was cut from, so the cross-check compares like with like on a legacy journal.
	runBase := ""
	if d.m != nil {
		runBase = d.m.baseSHA()
	}
	checks := journalChecks(cs)
	switch {
	case cs.Key != src.CallKey:
		return bad("names call key %s, but herder run %q was produced by %s", shortSHA(src.CallKey), src.HerderRunID, shortSHA(cs.Key))
	case cs.Status != engine.StatusOK:
		return bad("names herder run %q which settled %q, want %q", src.HerderRunID, cs.Status, engine.StatusOK)
	case cs.Verify == nil || cs.Verify.Verdict != "pass" || !cs.Verify.ScopeOK || cs.Verify.TreeOID == "":
		return bad("names herder run %q whose verify receipt is not a passing in-scope tree (tree %s)",
			src.HerderRunID, shortSHA(verifyTreeOf(cs)))
	case cs.Verify.TreeOID != src.TreeOID:
		return bad("names verified tree %s, but herder run %q verified %s", shortSHA(src.TreeOID), src.HerderRunID, shortSHA(verifyTreeOf(cs)))
	case src.BaseSHA != rec.BaseSHA:
		return bad("names base %s, but record %s was composed on base %s", shortSHA(src.BaseSHA), shortSHA(rec.CommitOID), shortSHA(rec.BaseSHA))
	case callBaseSHA(cs, runBase) != src.BaseSHA:
		return bad("names base %s, but herder run %q was cut from %s", shortSHA(src.BaseSHA), src.HerderRunID, shortSHA(callBaseSHA(cs, runBase)))
	case cs.Path != src.CallPath:
		return bad("names call path %q, but herder run %q was %s", src.CallPath, src.HerderRunID, cs.Path)
	case cs.Attempt != src.Attempt:
		return bad("names attempt %d, but herder run %q settled attempt %d", src.Attempt, src.HerderRunID, cs.Attempt)
	case cs.Worktree != src.Worktree:
		return bad("names worktree %q, but herder run %q used %q", src.Worktree, src.HerderRunID, cs.Worktree)
	case !slices.Equal(sortedChecks(checks), src.Checks):
		return bad("names checks %v, but herder run %q ran %v", src.Checks, src.HerderRunID, sortedChecks(checks))
	case !slices.Equal(journalFiles(cs), src.ChangedFiles):
		return bad("names changed files %v, but herder run %q changed %v", src.ChangedFiles, src.HerderRunID, journalFiles(cs))
	}
	return coveredSource{PacketID: packetID(cs), CallPath: cs.Path, HerderRunID: cs.RunRef,
		Worktree: cs.Worktree, BaseSHA: src.BaseSHA, TreeOID: cs.Verify.TreeOID,
		ChangedFiles: journalFiles(cs), Checks: checks}, nil
}

// verifyTreeOf is the verified tree OID of a journaled call, "" when its receipt
// carries none.
func verifyTreeOf(cs engine.CallState) string {
	if cs.Verify == nil {
		return ""
	}
	return cs.Verify.TreeOID
}

// journalChecks is a call's journaled check command list in the order the run
// declared and executed them: combinedVerify re-runs a covered source's checks
// in this order, so a check that depends on an earlier one still sees it.
func journalChecks(cs engine.CallState) []string {
	var out []string
	if cs.Verify != nil {
		for _, c := range cs.Verify.Checks {
			out = append(out, c.Cmd)
		}
	}
	if len(out) == 0 && cs.Direct != nil {
		out = slices.Clone(cs.Direct.Checks)
	}
	return out
}

// sortedChecks is a canonical (sorted) clone of a check list, the shape
// compose_tree() records a source's checks in: the sidecar cross-check
// compares against this copy so an order-preserving journal still matches.
func sortedChecks(checks []string) []string {
	out := slices.Clone(checks)
	slices.Sort(out)
	return out
}

// journalFiles is a call's journaled changed-file list, sorted the way
// compose_tree() records a source's files.
func journalFiles(cs engine.CallState) []string {
	var out []string
	if cs.Verify != nil {
		out = slices.Clone(cs.Verify.ChangedFiles)
	}
	slices.Sort(out)
	return out
}
