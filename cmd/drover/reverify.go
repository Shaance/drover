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

// upsertReverify replaces the record with the same 4-tuple identity or
// appends a new one, returning the new list.
func upsertReverify(recs []reverifyRecord, rec reverifyRecord) []reverifyRecord {
	key := reverifyKey{CallPath: rec.CallPath, CallKey: rec.CallKey, Attempt: rec.Attempt, HerderRunID: rec.HerderRunID}
	out := make([]reverifyRecord, 0, len(recs)+1)
	for _, r := range recs {
		if (reverifyKey{CallPath: r.CallPath, CallKey: r.CallKey, Attempt: r.Attempt, HerderRunID: r.HerderRunID}) == key {
			continue
		}
		out = append(out, r)
	}
	return append(out, rec)
}

// dropReverify removes the record with the same 4-tuple identity, reporting
// whether one was there. A failed reverify calls it so an older passing
// receipt for the same 4-tuple can never stay eligible for drover land after
// the same packet has just failed to verify.
func dropReverify(recs []reverifyRecord, key reverifyKey) ([]reverifyRecord, bool) {
	out := make([]reverifyRecord, 0, len(recs))
	found := false
	for _, r := range recs {
		if (reverifyKey{CallPath: r.CallPath, CallKey: r.CallKey, Attempt: r.Attempt, HerderRunID: r.HerderRunID}) == key {
			found = true
			continue
		}
		out = append(out, r)
	}
	return out, found
}

// reverifyIndex builds the 4-tuple lookup drover land reads.
func reverifyIndex(recs []reverifyRecord) map[reverifyKey]reverifyRecord {
	idx := make(map[reverifyKey]reverifyRecord, len(recs))
	for _, r := range recs {
		idx[reverifyKey{CallPath: r.CallPath, CallKey: r.CallKey, Attempt: r.Attempt, HerderRunID: r.HerderRunID}] = r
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

// effectiveDirectState applies a valid post-run reverify record to a failed
// direct call, returning the call presented as an ok packet carrying the
// reverified worktree and receipt. Anything else — a non-failed status, a
// stale 4-tuple, an empty worktree, a non-passing or scope-failing receipt,
// non-empty changes without the TreeOID content binding, a different base
// commit — is ignored and reported as not applied.
func effectiveDirectState(cs engine.CallState, fallbackBase string, rev map[reverifyKey]reverifyRecord) (engine.CallState, bool) {
	if cs.Status != engine.StatusVerifyFailed && cs.Status != engine.StatusFailed {
		return cs, false
	}
	rec, ok := rev[reverifyKey{CallPath: cs.Path, CallKey: cs.Key, Attempt: cs.Attempt, HerderRunID: cs.RunRef}]
	if !ok || rec.Worktree == "" || rec.Verify == nil {
		return cs, false
	}
	if rec.Verify.Verdict != "pass" || !rec.Verify.ScopeOK || !allChecksPassed(rec.Verify.Checks) {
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
// selector or a target that is not eligible for reverify.
func selectReverifyTarget(states []engine.CallState, landed []landedRecord, sel string) (engine.CallState, error) {
	heads := headlineDirect(states)
	var matches []engine.CallState
	seenPath := map[string]bool{}
	for _, cs := range heads {
		if packetID(cs) == sel || cs.Path == sel {
			// A single call matching both its label and its path is one match.
			if seenPath[cs.Path] {
				continue
			}
			seenPath[cs.Path] = true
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
	if cs.Kind != engine.CallKindDirect {
		return engine.CallState{}, fmt.Errorf("packet %s is not a direct call", id)
	}
	switch cs.Status {
	case engine.StatusVerifyFailed, engine.StatusFailed:
	default:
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
