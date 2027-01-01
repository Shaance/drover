package main

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/Shaance/drover/internal/atomicfile"
	"github.com/Shaance/drover/internal/checkout"
	"github.com/Shaance/drover/internal/engine"
)

// pendingPacket is one packet in a crashed landing's intent record, preserving
// its identity so reconciliation can expand per-packet landed records without
// an empty-key summary row.
type pendingPacket struct {
	PacketID    string `json:"packet_id"`
	CallPath    string `json:"call_path"`
	HerderRunID string `json:"herder_run_id"`
	// TreeOID is the content binding each packet was landed with, so a
	// reconciled row of a COMPOSED landing keeps the tree the packet's own
	// worktree was snapshotted to instead of the whole landing's composed tree.
	// Additive: a legacy pending record decodes "".
	TreeOID string `json:"tree_oid,omitempty"`
}

// landedRecord is one entry in <runDir>/landed.json. Status "pending" is a
// crash-safe intent written before materializing, finalized to "landed"
// after the ref/tree postcondition is confirmed.
type landedRecord struct {
	PacketID       string          `json:"packet_id,omitempty"`
	CallPath       string          `json:"call_path,omitempty"`
	HerderRunID    string          `json:"herder_run_id,omitempty"`
	Commit         string          `json:"commit,omitempty"`
	TargetRef      string          `json:"target_ref"`
	LandedAt       string          `json:"landed_at,omitempty"`
	Status         string          `json:"status,omitempty"`
	OldOID         string          `json:"old_oid,omitempty"`
	PlannedCommit  string          `json:"planned_commit,omitempty"`
	Packets        []string        `json:"packets,omitempty"`
	PendingPackets []pendingPacket `json:"pending_packets,omitempty"`
	CommitMode     bool            `json:"commit_mode,omitempty"`
	TreeOID        string          `json:"tree_oid,omitempty"`
	// DirtyDelta marks an uncommitted landing onto a dirty-base checkout: the
	// delta from OldOID to TreeOID is applied to the working tree while the
	// index is never touched, so its postcondition is the delta-scoped check
	// VerifyDirtyDeltaApplied (filesystem paths plus a scratch-index tree),
	// never a whole-tree or index-tree comparison.
	DirtyDelta bool `json:"dirty_delta,omitempty"`
}

func landedPath(runDir string) string { return filepath.Join(runDir, "landed.json") }

func readLanded(runDir string) ([]landedRecord, error) {
	data, err := os.ReadFile(landedPath(runDir))
	if err != nil {
		if os.IsNotExist(err) {
			return nil, nil
		}
		return nil, err
	}
	var recs []landedRecord
	if err := json.Unmarshal(data, &recs); err != nil {
		return nil, fmt.Errorf("landed.json: %w", err)
	}
	return recs, nil
}

func writeLanded(runDir string, recs []landedRecord) error {
	data, err := json.MarshalIndent(recs, "", "  ")
	if err != nil {
		return err
	}
	return atomicfile.Write(landedPath(runDir), append(data, '\n'), 0o644)
}

// landedIndex is a run's landed records as every rule after the reconciliation
// reads them: by construction it holds only landed rows, so no rule re-checks a
// record's status, and it answers the two identities a packet has — its call
// path and its legacy label — through one question instead of two maps a caller
// had to keep in step.
type landedIndex struct {
	recs      []landedRecord
	callPaths map[string]bool
	labels    map[string]bool
}

// newLandedIndex indexes the post-reconcile records. reconcilePending resolves
// or drops every pending row, so the list it returns holds only landed ones and
// no row's status needs checking here: a pending intent never claims a packet
// identity, because reconciliation already turned it into the landed rows it
// produced or discarded it.
func newLandedIndex(recs []landedRecord) landedIndex {
	idx := landedIndex{recs: recs, callPaths: map[string]bool{}, labels: map[string]bool{}}
	for _, r := range recs {
		if r.CallPath != "" {
			idx.callPaths[r.CallPath] = true
		}
		if r.PacketID != "" {
			idx.labels[r.PacketID] = true
		}
	}
	return idx
}

// done reports whether a packet with this call path or legacy label already
// landed. The two namespaces stay apart — a label can never collide with a path
// — because each is matched against its own set.
func (idx landedIndex) done(callPath, label string) bool {
	return idx.callPaths[callPath] || idx.labels[label]
}

// doneCall reports whether the call landed under either of its identities.
func (idx landedIndex) doneCall(cs engine.CallState) bool {
	return idx.done(cs.Path, packetID(cs))
}

// landPacket is one selected packet ready to land. origPacketID names the
// packet this one replaces when a ship fix round landed fix-<id>; it carries
// the superseded packet's identity so its commit_message still applies. It is
// set only from result.json's authoritative final_receipt mapping, never by
// guessing from the packet name.
//
// baseSHA is the commit this packet's worktree was cut from (its journaled
// direct spec, else the run's pinned HEAD): every snapshot, diff and
// merge-base in the landing uses it, so a packet started from an earlier
// commit composes as a 3-way onto the target.
type landPacket struct {
	id, runRef, worktree string
	origPacketID         string
	callPath             string
	files, checks        []string
	verify               *engine.VerifyReceipt
	treeOID              string
	baseSHA              string
	// rootBase is the REAL repository commit at the bottom of baseSHA's
	// composition chain: baseSHA for an ordinary packet, the chain's root for
	// a packet cut from a composed commit. Every ancestry, drift and
	// branch-seeding decision uses it, because a synthetic composed commit is
	// not a commit the target can hold; baseSHA stays the commit the packet's
	// worktree and snapshot are cut from.
	rootBase string
	// covered is the deduplicated transitive source list of baseSHA's composed
	// chain, in deterministic order. Every entry is a sibling packet whose
	// changes this packet's composed base already carries: together they are
	// what the landing materializes, verifies and marks landed. Empty for an
	// ordinary packet.
	covered []coveredSource
}

// sharedPacketBase returns the one base commit every packet in todo agrees on,
// or fallback when they disagree. It is the base the landing reports; each
// packet's own base drives its snapshot and merge.
func sharedPacketBase(todo []landPacket, fallback string) string {
	base := todo[0].rootBase
	for _, p := range todo[1:] {
		if p.rootBase != base {
			return fallback
		}
	}
	return base
}

// resolveLandBase returns the base ResolveTarget validates the target against
// and, for a missing --into branch, the commit it seeds that branch at. Using
// one packet's base would make the landing depend on --packet order, so the
// whole selection decides: a shared base is used as is, a unique tip every
// other packet base is an ancestor of is preferred instead, and genuinely
// incomparable bases refuse to seed a new branch rather than inherit whichever
// packet happened to be listed first.
func resolveLandBase(ctx context.Context, repo string, todo []landPacket, into string, createBranch bool) (string, error) {
	var uniq []string
	for _, p := range todo {
		if !slices.Contains(uniq, p.rootBase) {
			uniq = append(uniq, p.rootBase)
		}
	}
	if len(uniq) == 1 {
		return uniq[0], nil
	}
	for _, tip := range uniq {
		anc := true
		for _, other := range uniq {
			if other == tip {
				continue
			}
			ok, err := checkout.IsAncestor(ctx, repo, other, tip)
			if err != nil {
				return "", err
			}
			if !ok {
				anc = false
				break
			}
		}
		if anc {
			return tip, nil
		}
	}
	// An existing target is checked per packet below against its fixed head, so
	// any base is safe there; only a branch created here would inherit an
	// arbitrary ordering-dependent parent. The base reported is still the ROOT
	// base: a composed base is a synthetic commit the target never holds, so
	// reporting it would name a commit outside the target's history.
	if into != "" && createBranch {
		if _, exists, err := checkout.RefOID(ctx, repo, into); err != nil {
			return "", err
		} else if !exists {
			return "", fmt.Errorf("mixed packets have incomparable bases; create branch %s explicitly before landing", into)
		}
	}
	return todo[0].rootBase, nil
}

func packetID(cs engine.CallState) string {
	if cs.Label != "" {
		return cs.Label
	}
	return cs.Path
}

func headlineDirect(states []engine.CallState) []engine.CallState {
	best := map[string]engine.CallState{}
	for _, cs := range states {
		if cs.Kind != engine.CallKindDirect {
			continue
		}
		if b, ok := best[cs.Path]; !ok || laterAttempt(cs, b) {
			best[cs.Path] = cs
		}
	}
	out := make([]engine.CallState, 0, len(best))
	for _, cs := range best {
		out = append(out, cs)
	}
	slices.SortFunc(out, func(a, b engine.CallState) int { return strings.Compare(a.Path, b.Path) })
	return out
}

func landableErr(cs engine.CallState) error {
	id := packetID(cs)
	if cs.Status != engine.StatusOK {
		return fmt.Errorf("packet %s: status %q, want ok", id, cs.Status)
	}
	if cs.Verify == nil || cs.Verify.Verdict != "pass" || !cs.Verify.ScopeOK {
		return fmt.Errorf("packet %s: no passing in-scope herder verify receipt", id)
	}
	if cs.Worktree == "" {
		return fmt.Errorf("packet %s: no worktree recorded", id)
	}
	return nil
}

// selectPackets chooses the packets to land, refusing unknown, unlandable,
// already-landed ids, ambiguous duplicate labels, and — on the final selection
// however chosen — overlapping file sets. Without explicit --packet filters, a
// cleared ship fix recorded in result.json supersedes its original
// (shipResultSupersession). The run's metadata decides the rest: a running run
// is never reverified (its journal is still being written), the fallback base
// is the run's own, and its recorded script decides whether the run is a ship
// run when result.json is missing.
func selectPackets(m *meta, runDir string, states []engine.CallState, landed landedIndex, want []string, dag *composeDAG) ([]landPacket, error) {
	// The post-run reverify sidecar promotes a failed direct packet to ok
	// before any selection rule runs, so both automatic and explicit landings
	// see the same effective state. A running run is never reverified: its
	// journal is still being written.
	rev := map[reverifyKey]reverifyRecord{}
	if m.Status != "running" {
		recs, err := readReverify(runDir)
		if err != nil {
			return nil, err
		}
		rev = reverifyIndex(recs)
	}
	reverified := map[string]bool{}
	effStates := make([]engine.CallState, len(states))
	copy(effStates, states)
	for i := range effStates {
		if effStates[i].Kind != engine.CallKindDirect {
			continue
		}
		if eff, ok := effectiveDirectState(effStates[i], m.baseSHA(), rev); ok {
			effStates[i] = eff
			reverified[eff.Key] = true
		}
	}
	heads := headlineDirect(effStates)
	byLabel := map[string]engine.CallState{}
	for _, cs := range heads {
		id := packetID(cs)
		if prev, ok := byLabel[id]; ok && prev.Path != cs.Path {
			return nil, fmt.Errorf("packet label %q is ambiguous: direct calls %s and %s share it", id, prev.Path, cs.Path)
		}
		byLabel[id] = cs
	}
	chosen, origOf, err := choosePackets(m, runDir,
		selection{states: states, effStates: effStates, heads: heads, byLabel: byLabel, landed: landed, reverified: reverified},
		want, dag)
	if err != nil {
		return nil, err
	}
	out := make([]landPacket, 0, len(chosen))
	for _, cs := range chosen {
		p, err := selectedPacket(cs, origOf[cs.Path], m.baseSHA(), dag)
		if err != nil {
			return nil, err
		}
		out = append(out, p)
	}
	if err := checkSelection(out); err != nil {
		return nil, err
	}
	return out, nil
}

// choosePackets decides WHICH direct calls land: the operator's explicit
// --packet list, else the automatic selection with its ship-review gates and
// supersession rules. origOf names the packet each chosen fix call replaces.
func choosePackets(m *meta, runDir string, sel selection, want []string, dag *composeDAG) ([]engine.CallState, map[string]string, error) {
	if len(want) > 0 {
		chosen, err := explicitPackets(sel.byLabel, sel.landed, want)
		return chosen, map[string]string{}, err
	}
	return autoPackets(m, runDir, sel, dag)
}

// explicitPackets validates an operator's --packet list: every id must name a
// direct head, must not have landed already, and must be landable.
func explicitPackets(byLabel map[string]engine.CallState, landed landedIndex, want []string) ([]engine.CallState, error) {
	var chosen []engine.CallState
	for _, id := range want {
		cs, ok := byLabel[id]
		if !ok {
			return nil, fmt.Errorf("packet %s: no such direct call in run", id)
		}
		if landed.done(cs.Path, id) {
			return nil, fmt.Errorf("packet %s: already landed", id)
		}
		if err := landableErr(cs); err != nil {
			return nil, err
		}
		chosen = append(chosen, cs)
	}
	return chosen, nil
}

// selection is the candidate pool every land rule reads: the run's journal
// states, the effective ones after the reverify sidecar, the headline direct
// calls one per path, the label index over them, the post-reconcile landed
// index and the keys the reverify sidecar promoted.
type selection struct {
	states, effStates, heads []engine.CallState
	byLabel                  map[string]engine.CallState
	landed                   landedIndex
	reverified               map[string]bool
}

// autoPackets picks the packets a run lands when the operator named none: the
// ship-review gates and supersession rules run first, so a re-land never
// resurrects a superseded packet and a ship run with no usable verdict lands
// nothing. A ship-style fix pass re-implements a reviewed packet under the label
// "fix-<id>" in the "fix" phase while the original "<id>" sits in the
// "implement" phase, and the two touch the same files; the replacement
// relationship is determined from ALL direct heads and the landed records BEFORE
// the unlanded/passing filter, and it is structural, never name inference alone:
// unrelated packets that merely share a "fix-" prefix keep the pairwise overlap
// refusal.
func autoPackets(m *meta, runDir string, sel selection, dag *composeDAG) ([]engine.CallState, map[string]string, error) {
	ship := readShipResult(runDir)
	shipRun := isShipRun(m.ScriptName, ship, sel.states)
	// A ship run that composed its batch and has no usable authoritative
	// verdict must not auto-land anything: without result.json there is no
	// record of which packets the integrated batch cleared, and landing a
	// composed-base head would also consume its sources.
	if err := shipResultsGate(ship, shipRun, m.Status, runDir, dag); err != nil {
		return nil, nil, err
	}
	// Supersession matches the candidate pool: integrated runs resolve
	// receipts from all direct states (matching integratedReadyHeads),
	// while per-packet runs keep headline-only supersession so an earlier
	// superseded route cannot hide a later unreviewed key at the same path.
	supStates := sel.heads
	if ship != nil && ship.ReviewScope == "integrated" {
		supStates = sel.effStates
	}
	superseded, shipOrig, err := shipResultSupersession(ship, m.Status, supStates, sel.landed)
	if err != nil {
		return nil, nil, err
	}
	heads, err := integratedReadyHeads(ship, m.Status, sel.heads, sel.effStates)
	if err != nil {
		return nil, nil, err
	}
	// A composed-base head supersedes every source its composed chain
	// carries: landing the packet lands those siblings' changes for it, so
	// auto-select must not land them a second time on top. A composed-base
	// head that already landed supersedes them too — they are inside the
	// landed tree already. A FAILED composed-base head supersedes nothing
	// (it produced no tree to land), unless shipResultSupersession already
	// blocked the run for it above.
	if err := dagSupersession(dag, heads, sel.landed, superseded, m.baseSHA()); err != nil {
		return nil, nil, err
	}
	chosen, skipped, err := unlandedHeads(heads, sel, ship, shipRun, m.Status, superseded)
	if err != nil {
		return nil, nil, err
	}
	if len(chosen) == 0 {
		if len(skipped) > 0 {
			return nil, nil, fmt.Errorf("no unlanded passing direct packets in this run (superseded: %s)", strings.Join(skipped, ", "))
		}
		return nil, nil, fmt.Errorf("no unlanded passing direct packets in this run")
	}
	return chosen, shipOrig, nil
}

// unlandedHeads keeps the heads that may land: not already landed, landable,
// not superseded (those are reported back for the refusal wording), and — when
// the reverify sidecar promoted a packet — clearing the ship-review gate. A
// reverified packet is never auto-landed while ship's own review results are
// missing or say it is blocked (e.g. implement_failed was never reviewed by the
// council): the operator must pass --packet.
func unlandedHeads(heads []engine.CallState, sel selection, ship *shipResult, shipRun bool, metaStatus string, superseded map[string]bool) (chosen []engine.CallState, skipped []string, err error) {
	for _, cs := range heads {
		if sel.landed.doneCall(cs) || landableErr(cs) != nil {
			continue
		}
		if superseded[cs.Path] {
			skipped = append(skipped, packetID(cs))
			continue
		}
		if sel.reverified[cs.Key] {
			if err := reverifyShipGate(ship, shipRun, metaStatus, cs); err != nil {
				return nil, nil, err
			}
		}
		chosen = append(chosen, cs)
	}
	return chosen, skipped, nil
}

// selectedPacket projects one chosen call into the packet the landing composes:
// its sorted changed files, its checks, and the base it was cut from resolved
// through the run's composition DAG.
func selectedPacket(cs engine.CallState, origID, fallbackBase string, dag *composeDAG) (landPacket, error) {
	files := slices.Clone(cs.Verify.ChangedFiles)
	slices.Sort(files)
	var checks []string
	for _, c := range cs.Verify.Checks {
		checks = append(checks, c.Cmd)
	}
	base := callBaseSHA(cs, fallbackBase)
	if err := dag.unrecordedBase(packetID(cs), base); err != nil {
		return landPacket{}, err
	}
	rootBase, covered, err := dag.ancestry(base)
	if err != nil {
		return landPacket{}, err
	}
	return landPacket{id: packetID(cs), origPacketID: origID, runRef: cs.RunRef, worktree: cs.Worktree,
		callPath: cs.Path, files: files, checks: checks, verify: cs.Verify,
		baseSHA: base, rootBase: rootBase, covered: covered}, nil
}

// verifiedTreeOf is the tree a herder verify receipt certifies, "" when the
// packet carries no receipt or no content binding: the tree the landing's
// tamper check compares its fresh snapshot against.
func verifiedTreeOf(v *engine.VerifyReceipt) string {
	if v == nil {
		return ""
	}
	return v.TreeOID
}

// shipResultPacket is one packet's ship review verdict as the run's
// result.json records it, with the herder run IDs of its initial and final
// receipts so a journaled direct call can be matched to its verdict by
// identity.
type shipResultPacket struct {
	ID, Status               string
	Fixed                    bool
	InitialRunID, FinalRunID string
	// BlockReason is why a non-ready packet did not land: "implement_failed"
	// when its own implement() never passed (ship.star excludes it from the
	// composed batch), else a review verdict that did block the batch.
	BlockReason string
}

// readShipResult decodes result.json once for every land rule that needs the
// ship review verdicts (supersession and the reverified-packet gate). It
// returns nil when the file is absent, unparseable, or carries neither a
// ready nor a blocked list plus at least one packet, so a non-ship run reads
// as no verdict at all rather than as an empty one. The callers fail closed
// on a missing verdict where one is needed, and every other landing keeps the
// pairwise overlap rules unchanged.
func readShipResult(runDir string) *shipResult {
	if runDir == "" {
		return nil
	}
	data, err := os.ReadFile(filepath.Join(runDir, "result.json"))
	if err != nil {
		return nil
	}
	var res struct {
		Ready       []string `json:"ready"`
		Blocked     []string `json:"blocked"`
		ReviewScope string   `json:"review_scope"`
		Packets     []struct {
			ID             string `json:"id"`
			Status         string `json:"status"`
			Fixed          bool   `json:"fixed"`
			BlockReason    string `json:"block_reason"`
			InitialReceipt struct {
				RunID string `json:"run_id"`
			} `json:"initial_receipt"`
			FinalReceipt struct {
				RunID string `json:"run_id"`
			} `json:"final_receipt"`
		} `json:"packets"`
	}
	if json.Unmarshal(data, &res) != nil || (res.Ready == nil && res.Blocked == nil) || len(res.Packets) == 0 {
		return nil
	}
	out := &shipResult{ReviewScope: res.ReviewScope, Packets: make([]shipResultPacket, 0, len(res.Packets))}
	for _, p := range res.Packets {
		out.Packets = append(out.Packets, shipResultPacket{
			ID: p.ID, Status: p.Status, Fixed: p.Fixed,
			InitialRunID: p.InitialReceipt.RunID, FinalRunID: p.FinalReceipt.RunID,
			BlockReason: p.BlockReason,
		})
	}
	if out.ReviewScope == "" {
		out.ReviewScope = "per_packet"
	}
	return out
}

// shipResultSupersession reads the run's authoritative ship.star result.json
// (only when metaStatus == "ok") to determine which initial receipts were
// superseded by a cleared fix (status == "ready" && fixed == true). Any
// blocked ship packet with a fix refuses automatic landing of BOTH the
// unfixed initial packet and the blocked fix packet. Non-ship runs or runs
// without a matching result.json return empty maps so normal pairwise
// overlap rules apply unchanged. Explicit --packet selection never calls this.
//
// Under review_scope "per_packet" the verdict alone decides a packet, fixed or
// not: a packet ship marked blocked (a reviewer that missed or contradicted
// itself, or a recheck that stayed unresolved) refuses automatic landing of its
// own verified head unless it is already landed or fails the landable check —
// landing it anyway would let a reviewed-out packet through on the strength of
// its verify receipt. A blocked "implement_failed" packet never produced a
// reviewable head, so the ordinary selection rules handle it. review_scope
// "integrated" is judged by integratedShipGate above, because the composed
// batch clears or blocks whole.
//
// Alongside the superseded set it returns origOf: the fix call's path to the
// superseded packet's id, from the final_receipt mapping in result.json, so a
// fix-round land keeps the original packet's args.json commit_message without
// guessing from names.
func shipResultSupersession(ship *shipResult, metaStatus string, states []engine.CallState, landed landedIndex) (map[string]bool, map[string]string, error) {
	superseded := map[string]bool{}
	origOf := map[string]string{}
	if ship == nil || metaStatus != "ok" {
		return superseded, origOf, nil
	}
	runs := newJournalRunIndex(states)
	for _, runRef := range runs.ambiguous() {
		claims := runs.claims[runRef]
		return nil, nil, fmt.Errorf("herder run %s is journaled by two direct calls (%s, %s); pass --packet explicitly to land", runRef, claims[0].Path, claims[1].Path)
	}
	if err := integratedShipGate(ship, runs, landed); err != nil {
		return nil, nil, err
	}
	for _, p := range ship.Packets {
		if err := shipPacketVerdict(p, ship.ReviewScope, runs, landed, superseded, origOf); err != nil {
			return nil, nil, err
		}
	}
	return superseded, origOf, nil
}

// shipPacketVerdict applies ONE packet's ship verdict to the supersession maps
// and the auto-land gate. A cleared fix (status "ready" with a distinct fix
// receipt) supersedes its original head; every other verdict under
// review_scope "per_packet" refuses the packet's own unlanded head.
func shipPacketVerdict(p shipResultPacket, scope string, runs journalRunIndex, landed landedIndex, superseded map[string]bool, origOf map[string]string) error {
	if handled, err := shipFixPairVerdict(p, runs, landed, superseded, origOf); handled || err != nil {
		return err
	}
	// An integrated batch clears or blocks whole through integratedShipGate,
	// and an implement_failed packet never reached review, so neither is judged
	// by its own per-packet verdict here.
	if scope == "integrated" || p.Status == "ready" || p.BlockReason == "implement_failed" {
		return nil
	}
	runID := p.FinalRunID
	if runID == "" {
		runID = p.InitialRunID
	}
	cs, ok := runs.one(runID)
	// An already-landed or unlandable head cannot auto-land anyway, so the
	// ordinary selection rules decide it instead of a review refusal.
	if !ok || landed.doneCall(cs) || !isLandable(cs) {
		return nil
	}
	return fmt.Errorf("packet %s is blocked by ship review (status %q); fix it or pass --packet explicitly", p.ID, p.Status)
}

// shipFixPairVerdict applies the verdict of a packet whose fix round produced a
// distinct fix receipt: a cleared fix supersedes its original head, and a
// blocked pair refuses automatic landing of BOTH the unfixed original and the
// blocked fix. handled reports whether the packet carried such a pair at all,
// so the caller falls through to its per-packet rule.
func shipFixPairVerdict(p shipResultPacket, runs journalRunIndex, landed landedIndex, superseded map[string]bool, origOf map[string]string) (bool, error) {
	initID, finalID := p.InitialRunID, p.FinalRunID
	if !p.Fixed || initID == "" || finalID == "" || initID == finalID {
		return false, nil
	}
	orig, hasOrig := runs.one(initID)
	fix, hasFix := runs.one(finalID)
	if !hasOrig || !hasFix {
		return false, nil
	}
	if p.Status == "ready" {
		superseded[orig.Path] = true
		if orig.Path != fix.Path {
			origOf[fix.Path] = packetID(orig)
		}
		return true, nil
	}
	if !landed.doneCall(orig) || !landed.doneCall(fix) {
		return true, fmt.Errorf("packet %s is blocked by ship review (status %q); fix it or pass --packet explicitly", p.ID, p.Status)
	}
	return true, nil
}

// isLandable reports whether cs carries everything a landing needs, without
// naming the reason it does not.
func isLandable(cs engine.CallState) bool {
	return landableErr(cs) == nil
}

// reverifyShipGate is the fail-closed review gate on an AUTO-selected
// reverified packet. A fresh reverify receipt proves the worktree verifies; it
// never substitutes for ship's review verdict, so the packet may auto-land
// only when this run is not a ship run at all, or when ship's authoritative
// result.json records status "ready" for the packet's exact receipt. A
// missing, unreadable or unmatched verdict refuses auto-land instead of
// silently standing in for a review. Explicit --packet selection is the
// operator's override and never reaches this check.
//
// shipRun is the last resort for a ship run whose result.json is gone: it is
// decided from the run's recorded script and the phases its calls carry, so a
// lost verdict can never pass as a clean one.
func reverifyShipGate(ship *shipResult, shipRun bool, metaStatus string, cs engine.CallState) error {
	if cs.RunRef == "" {
		return nil
	}
	// result.json is only authoritative on an ok run, and it must exist: a
	// missing or non-ok verdict on a ship run refuses instead of passing as a
	// clean one.
	if ship == nil || metaStatus != "ok" {
		if shipRun {
			return fmt.Errorf("ship review results are unavailable; pass --packet explicitly to land a reverified packet")
		}
		return nil
	}
	for _, p := range ship.Packets {
		if p.InitialRunID != cs.RunRef && p.FinalRunID != cs.RunRef {
			continue
		}
		if p.Status == "ready" {
			return nil
		}
		return fmt.Errorf("packet %s is blocked in ship (status %q); pass --packet explicitly to land it", p.ID, p.Status)
	}
	return fmt.Errorf("ship review results name no packet for herder run %s; pass --packet explicitly to land a reverified packet", cs.RunRef)
}

// isShipRun reports whether this run ships packets under review. Three
// independent signals count, because a lost result.json must not let a
// reviewed run pass the review gate off as a plain implementation run: a
// decodable result.json (only ship writes one), the run's recorded script
// name, and the journaled "recheck" phase (only ship has one). The "review"
// phase is NOT a ship signal: wave.star takes an optional review phase too,
// so a reviewed wave packet must stay eligible to auto-land.
func isShipRun(scriptName string, ship *shipResult, states []engine.CallState) bool {
	if ship != nil {
		return true
	}
	if base := filepath.Base(scriptName); base == "ship.star" || base == "ship" {
		return true
	}
	for _, cs := range states {
		if cs.Kind != engine.CallKindDirect && cs.Phase == "recheck" {
			return true
		}
	}
	return false
}

// landPlan is the immutable composition result.
type landPlan struct {
	finalTree   string
	finalCommit string
	perPacket   []string
}

// composeLand snapshots each selected packet ONCE against the commit its
// worktree was cut from (p.baseSHA), verifies the snapshot tree against the
// receipt's TreeOID when present (catching content, symlink or mode tamper
// after herder verify), and composes onto the target in the ODB with that
// same base as the merge base, so a packet started from an earlier commit
// lands as a real 3-way.
func composeLand(ctx context.Context, m *meta, target *checkout.TargetInfo, todo []landPacket, o landOpts, runID string) (*landPlan, error) {
	cur, finalTree := target.Head, ""
	perPacket := make([]string, len(todo))
	// handled tracks the packets already composed, so a composed base's group is
	// collected from ANY position in the selection (not only a contiguous run)
	// and each packet's commit is recorded at its own index.
	handled := make([]bool, len(todo))
	for i := range todo {
		if handled[i] {
			continue
		}
		p := &todo[i]
		// Packets sharing ONE composed base land as one composed group: their
		// changes compose onto that composed commit, and the group merges onto
		// the target with the real repository commit at the bottom of its chain
		// as the merge base — a composed commit is not in the target's history,
		// so using it as the merge base would report every sibling change as a
		// conflict.
		if p.hasComposedBase() {
			group := composedGroup(todo, handled, i)
			merged, err := composeComposedGroup(ctx, m, todo, group, cur)
			if err != nil {
				return nil, err
			}
			finalTree = merged
			msg := composedGroupTempMsg(p.id, len(group))
			if o.style.perPacketCommits(target) {
				msg = composedGroupCommitMsg(o, *p, len(group), runID)
			}
			if cur, err = checkout.CommitTree(ctx, m.Repo, merged, []string{cur}, msg); err != nil {
				return nil, err
			}
			for _, idx := range group {
				perPacket[idx] = cur
				handled[idx] = true
			}
			continue
		}
		handled[i] = true
		o.progressf("composing tree (%s)...", p.id)
		merged, tree, err := composeMerge(ctx, m.Repo,
			checkout.LandPacket{ID: p.id, Worktree: p.worktree, BaseSHA: p.baseSHA, ChangedFiles: p.files},
			"packet", p.id, verifiedTreeOf(p.verify), cur, "the target")
		if err != nil {
			return nil, err
		}
		p.treeOID = tree
		finalTree = merged
		msg := "drover: land tmp " + p.id
		if o.style.perPacketCommits(target) {
			msg = o.packetCommitMsg(*p, runID)
		}
		if cur, err = checkout.CommitTree(ctx, m.Repo, merged, []string{cur}, msg); err != nil {
			return nil, err
		}
		perPacket[i] = cur
	}
	plan := &landPlan{finalTree: finalTree, finalCommit: cur, perPacket: perPacket}
	if o.style == landSquash {
		msg := landCommitMsg(fmt.Sprintf("squash of %d packets", len(todo)), runID)
		if o.message != "" {
			msg = o.message
		}
		fc, err := checkout.CommitTree(ctx, m.Repo, finalTree, []string{target.Head}, msg)
		if err != nil {
			return nil, err
		}
		plan.finalCommit = fc
		for i := range perPacket {
			perPacket[i] = fc
		}
	} else if !target.Mode.Commits() {
		for i := range perPacket {
			perPacket[i] = ""
		}
	}
	return plan, nil
}

// readPacketCommitMessages reads the optional per-packet commit_message values
// from the run's args.json (packets[].commit_message, matched by packet id).
// A flat single-packet one-liner saves no packets list, so its top-level
// commit_message is keyed by the flat id (default "packet"), matching the
// workflow's own normalization. Like shipResultSupersession, an absent or
// unreadable args.json yields an empty map: the message is display-only and
// never gates the landing.
func readPacketCommitMessages(runDir string) map[string]string {
	out := map[string]string{}
	data, err := os.ReadFile(filepath.Join(runDir, "args.json"))
	if err != nil {
		return out
	}
	var args struct {
		Packets []struct {
			ID            string `json:"id"`
			CommitMessage string `json:"commit_message"`
		} `json:"packets"`
		ID            string `json:"id"`
		CommitMessage string `json:"commit_message"`
	}
	if json.Unmarshal(data, &args) != nil {
		return out
	}
	for _, p := range args.Packets {
		if p.ID != "" && strings.TrimSpace(p.CommitMessage) != "" {
			out[p.ID] = p.CommitMessage
		}
	}
	if args.Packets == nil && strings.TrimSpace(args.CommitMessage) != "" {
		id := args.ID
		if id == "" {
			id = "packet"
		}
		out[id] = args.CommitMessage
	}
	return out
}

// packetCommitMsg resolves the commit message for one --commit packet:
// the explicit --message (single-packet landing only, enforced by cmdLand),
// else the packet's own commit_message from args.json, else the superseded
// packet's commit_message when a ship fix round landed fix-<id>, else the
// default.
func (o landOpts) packetCommitMsg(p landPacket, runID string) string {
	if o.message != "" {
		return o.message
	}
	if msg := o.packetMsg[p.id]; msg != "" {
		return msg
	}
	if p.origPacketID != "" {
		if msg := o.packetMsg[p.origPacketID]; msg != "" {
			return msg
		}
	}
	return landCommitMsg(p.id, runID)
}

// validRunID reports whether runID is a single clean path segment.
func validRunID(runID string) bool {
	if runID == "" || runID == "." || runID == ".." {
		return false
	}
	return !strings.ContainsAny(runID, `/\`)
}

func landCommitMsg(what, runID string) string {
	return fmt.Sprintf("drover: land %s (run %s)\n\nGenerated by Mistral Vibe.\nCo-Authored-By: Mistral Vibe <vibe@mistral.ai>", what, runID)
}

func shortSHA(sha string) string {
	if len(sha) > 12 {
		return sha[:12]
	}
	return sha
}
