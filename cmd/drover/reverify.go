package main

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/Shaance/drover/internal/atomicfile"
	"github.com/Shaance/drover/internal/engine"
)

// reverify.go owns the <runDir>/reverify.json sidecar of post-run
// re-verifications and the effective call state drover land projects from it.
// journal.jsonl is never touched: the sidecar lives alongside landed.json.
//
// reverifyRecord is one entry in <runDir>/reverify.json, the sidecar of
// post-run re-verifications. It is upserted by the exact 4-tuple
// (CallPath, CallKey, Attempt, HerderRunID) so a stale attempt, a re-cut run
// or a different target run can never certify a call it did not verify.
// journal.jsonl is never touched.
type reverifyRecord struct {
	CallPath       string                `json:"call_path"`
	CallKey        string                `json:"call_key"`
	Attempt        int                   `json:"attempt"`
	HerderRunID    string                `json:"herder_run_id"`
	BaseSHA        string                `json:"base_sha"`
	Worktree       string                `json:"worktree"`
	AddedPaths     []string              `json:"added_paths,omitempty"`
	ChecksOverride []string              `json:"checks_override,omitempty"`
	Verify         *engine.VerifyReceipt `json:"verify"`
	VerifiedAt     string                `json:"verified_at"`
}

// reverifyKey identifies one reverify record: a receipt for a different
// call, attempt, run or base commit is silently ignored by drover land.
type reverifyKey struct {
	CallPath    string
	CallKey     string
	Attempt     int
	HerderRunID string
}

// key is the record's own 4-tuple identity, and keyOfCall the identity of a
// call's future record; both feed the single filterReverify below.
func (r reverifyRecord) key() reverifyKey {
	return reverifyKey{CallPath: r.CallPath, CallKey: r.CallKey, Attempt: r.Attempt, HerderRunID: r.HerderRunID}
}

func keyOfCall(cs engine.CallState) reverifyKey {
	return reverifyKey{CallPath: cs.Path, CallKey: cs.Key, Attempt: cs.Attempt, HerderRunID: cs.RunRef}
}

func reverifyPath(runDir string) string { return filepath.Join(runDir, "reverify.json") }

func readReverify(runDir string) ([]reverifyRecord, error) {
	data, err := os.ReadFile(reverifyPath(runDir))
	if err != nil {
		if os.IsNotExist(err) {
			return nil, nil
		}
		return nil, err
	}
	var recs []reverifyRecord
	if err := json.Unmarshal(data, &recs); err != nil {
		return nil, fmt.Errorf("reverify.json: %w", err)
	}
	return recs, nil
}

func writeReverify(runDir string, recs []reverifyRecord) error {
	data, err := json.MarshalIndent(recs, "", "  ")
	if err != nil {
		return err
	}
	return atomicfile.Write(reverifyPath(runDir), append(data, '\n'), 0o644)
}

// filterReverify returns recs without the record whose 4-tuple is key, plus
// whether one was dropped: the one filter upsert, clear and the land lookup all
// read the same identity through.
func filterReverify(recs []reverifyRecord, key reverifyKey) (kept []reverifyRecord, dropped bool) {
	kept = make([]reverifyRecord, 0, len(recs))
	for _, r := range recs {
		if r.key() == key {
			dropped = true
			continue
		}
		kept = append(kept, r)
	}
	return kept, dropped
}

// upsertReverify replaces the record with the same 4-tuple identity or
// appends a new one, returning the new list.
func upsertReverify(recs []reverifyRecord, rec reverifyRecord) []reverifyRecord {
	kept, _ := filterReverify(recs, rec.key())
	return append(kept, rec)
}

// clearReverifyRecord drops key's record from the sidecar in place, so an
// older passing receipt for the same 4-tuple can never stay eligible for
// drover land after the same packet has just failed to verify. With no such
// record the sidecar is left alone: a reverify that certified nothing never
// creates reverify.json.
func clearReverifyRecord(runDir string, key reverifyKey) error {
	recs, err := readReverify(runDir)
	if err != nil {
		return err
	}
	kept, found := filterReverify(recs, key)
	if !found {
		return nil
	}
	return writeReverify(runDir, kept)
}

// reverifyIndex builds the 4-tuple lookup drover land reads.
func reverifyIndex(recs []reverifyRecord) map[reverifyKey]reverifyRecord {
	idx := make(map[reverifyKey]reverifyRecord, len(recs))
	for _, r := range recs {
		idx[r.key()] = r
	}
	return idx
}

// allChecksPassed reports whether a receipt carries at least one user check and
// every one passed. An empty check list is not a pass: a receipt that records
// no check at all cannot certify the work ran anything.
func allChecksPassed(checks []engine.CheckResult) bool {
	if len(checks) == 0 {
		return false
	}
	for _, c := range checks {
		if !c.Passed {
			return false
		}
	}
	return true
}

// verifyPassed is the one owner of "this verification receipt passed": the
// verdict passed, the change set stayed in scope, and at least one check ran,
// all passing.
func verifyPassed(v *engine.VerifyReceipt) bool {
	return v != nil && v.Verdict == "pass" && v.ScopeOK && allChecksPassed(v.Checks)
}

// isReverifiableStatus reports whether a settled status is one reverify may act
// on: a failed call, never a passing or open one.
func isReverifiableStatus(st engine.Status) bool {
	return st == engine.StatusVerifyFailed || st == engine.StatusFailed
}

// effectiveDirectState applies a valid post-run reverify record to a failed
// direct call, returning the call presented as an ok packet carrying the
// reverified worktree and receipt. Anything else — a non-failed status, a
// stale 4-tuple, an empty worktree, a non-passing or scope-failing receipt,
// non-empty changes without the TreeOID content binding, a different base
// commit — is ignored and reported as not applied.
func effectiveDirectState(cs engine.CallState, fallbackBase string, rev map[reverifyKey]reverifyRecord) (engine.CallState, bool) {
	if !isReverifiableStatus(cs.Status) {
		return cs, false
	}
	rec, ok := rev[keyOfCall(cs)]
	if !ok || rec.Worktree == "" || !verifyPassed(rec.Verify) {
		return cs, false
	}
	if len(rec.Verify.ChangedFiles) > 0 && rec.Verify.TreeOID == "" {
		return cs, false
	}
	if rec.BaseSHA != callBaseSHA(cs, fallbackBase) {
		return cs, false
	}
	merged := cs
	merged.Status = engine.StatusOK
	merged.Worktree = rec.Worktree
	merged.Verify = rec.Verify
	return merged, true
}

// selectReverifyTarget resolves one direct headline call by packet id (its
// label or path) or exact path, failing closed on a missing or ambiguous
// selector or a target that is not eligible for reverify. headlineDirect
// already restricts states to direct calls and to one call per path, so a
// single head can match a selector at most once.
func selectReverifyTarget(states []engine.CallState, landed []landedRecord, sel string) (engine.CallState, error) {
	var matches []engine.CallState
	for _, cs := range headlineDirect(states) {
		if packetID(cs) == sel || cs.Path == sel {
			matches = append(matches, cs)
		}
	}
	if len(matches) == 0 {
		return engine.CallState{}, fmt.Errorf("packet %s: no such direct call in run", sel)
	}
	// Any more than one distinct direct call is an ambiguity, never a
	// preference for the path over the label: a label that happens to equal
	// another call's path would otherwise silently re-verify the wrong one.
	if len(matches) > 1 {
		return engine.CallState{}, fmt.Errorf("packet %s: ambiguous: matches %d direct calls (%s); pass an exact path",
			sel, len(matches), matchingPaths(matches))
	}
	cs := matches[0]
	id := packetID(cs)
	if !isReverifiableStatus(cs.Status) {
		return engine.CallState{}, fmt.Errorf("packet %s: status %q is not reverifiable (want verify_failed or failed)", id, cs.Status)
	}
	if cs.RunRef == "" {
		return engine.CallState{}, fmt.Errorf("packet %s: no herder run recorded", id)
	}
	for _, r := range landed {
		if r.Status != "pending" && ((r.CallPath != "" && r.CallPath == cs.Path) || (r.PacketID != "" && r.PacketID == id)) {
			return engine.CallState{}, fmt.Errorf("packet %s: already landed", id)
		}
	}
	return cs, nil
}

// matchingPaths renders the candidate call paths of an ambiguous selector for
// the error message.
func matchingPaths(matches []engine.CallState) string {
	paths := make([]string, len(matches))
	for i, cs := range matches {
		paths[i] = cs.Path
	}
	slices.Sort(paths)
	return strings.Join(paths, ", ")
}
