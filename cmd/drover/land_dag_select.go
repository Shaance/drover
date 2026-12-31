package main

import (
	"fmt"
	"slices"
	"strings"

	"github.com/Shaance/drover/internal/engine"
)

// land_dag_select.go holds the selection rules that read a packet's composition
// DAG: composed-base supersession, the effective file-overlap check, the
// integrated ship batch gate and the landed-entry expansion. Keeping them
// beside land_dag.go leaves selectPackets itself readable as one linear
// refusal list.

// dagSupersession adds every transitive source of a composed-base head to
// superseded: a packet cut from a composed commit already carries its chain's
// sources, so landing both would apply the same changes twice. A composed-base
// head supersedes its sources both when it is landable (it lands now) and when
// it already landed (its tree already holds them); a FAILING head — not
// landable and not landed — supersedes nothing, so a broken composition still
// leaves its sources eligible.
func dagSupersession(dag *composeDAG, heads []engine.CallState, doneCallPaths, doneLegacyLabels, superseded map[string]bool, fallbackBase string) error {
	if dag == nil {
		return nil
	}
	for _, cs := range heads {
		base := callBaseSHA(cs, fallbackBase)
		if !dag.isComposed(base) {
			continue
		}
		landed := doneCallPaths[cs.Path] || doneLegacyLabels[packetID(cs)]
		if !landed && landableErr(cs) != nil {
			continue
		}
		_, covered, err := dag.ancestry(base)
		if err != nil {
			return err
		}
		for _, src := range covered {
			if src.CallPath != cs.Path {
				superseded[src.CallPath] = true
			}
		}
	}
	return nil
}

// checkSelection runs the two selected-selection refusals in order: first the
// composed-coverage duplicate (one packet's composed base already carries
// another selected packet), then the file overlap. The composed duplicate wins
// because the plain overlap message would tell the operator to pick one packet
// rather than to drop the packet the composed base already includes.
func checkSelection(sel []landPacket) error {
	for _, p := range sel {
		for _, src := range p.covered {
			for _, other := range sel {
				if other.callPath != src.CallPath {
					continue
				}
				return fmt.Errorf("packet %s already includes packet %s via composed base %s; omit %s",
					p.id, other.id, shortSHA(p.baseSHA), other.id)
			}
		}
	}
	return checkPacketOverlaps(sel)
}

// checkPacketOverlaps refuses a selection whose packets land the same file. Two
// packets cut from the SAME base are compared on their own changed-file lists:
// those lists are relative to that shared base, so they are exactly the deltas
// a landing composes. Any other pair is compared on its EFFECTIVE file set —
// the packet's own files plus every sibling change its composed base already
// carries — because landing a composed packet materializes those too.
func checkPacketOverlaps(sel []landPacket) error {
	effective := func(a, b landPacket) ([]string, []string) {
		if a.baseSHA == b.baseSHA {
			return a.files, b.files
		}
		return a.effectiveFiles(), b.effectiveFiles()
	}
	for i := range sel {
		for j := i + 1; j < len(sel); j++ {
			left, right := effective(sel[i], sel[j])
			set := map[string]bool{}
			for _, f := range left {
				set[f] = true
			}
			var common []string
			for _, f := range right {
				if set[f] && !slices.Contains(common, f) {
					common = append(common, f)
				}
			}
			if len(common) > 0 {
				return fmt.Errorf("packets %s and %s both change %s; pick one with --packet <id>",
					sel[i].id, sel[j].id, strings.Join(common, ", "))
			}
		}
	}
	return nil
}

// shipResult is the decoded result.json: its packets plus the review scope the
// run declared ("per_packet" when the field is absent, which is every run
// before review.scope existed).
type shipResult struct {
	Packets     []shipResultPacket
	ReviewScope string
}

// shipResultsGate fails closed when a ship run that COMPOSED packets has no
// usable authoritative verdict: with result.json absent or meta.json not "ok"
// there is no record of which packets the integrated batch actually cleared, so
// auto-select must not land a composed-base head — nor let dagSupersession
// consume the sources it carries — on the strength of the journal alone. A ship
// run that composed nothing keeps its existing per-packet rules; explicit
// --packet selection never reaches this gate.
func shipResultsGate(ship *shipResult, shipRun bool, metaStatus string, heads []engine.CallState, dag *composeDAG, fallbackBase string) error {
	if !shipRun || (ship != nil && metaStatus == "ok") {
		return nil
	}
	composed := (dag != nil && len(dag.byCommit) > 0) || (ship != nil && ship.ReviewScope == "integrated")
	for _, cs := range heads {
		if dag.isComposed(callBaseSHA(cs, fallbackBase)) {
			composed = true
			break
		}
	}
	if !composed {
		return nil
	}
	return fmt.Errorf("ship review results are unavailable; pass --packet explicitly to land")
}

// integratedReadyHeads narrows an integrated ship run's direct heads to the
// receipts its authoritative result.json names as a ready packet's final
// receipt. A resumed run's journal still holds an earlier attempt's passing
// head that the finished verdict never mentions; letting it be a candidate would
// land a superseded tree and let it supersede the packet that actually cleared.
func integratedReadyHeads(ship *shipResult, metaStatus string, heads []engine.CallState) []engine.CallState {
	if ship == nil || ship.ReviewScope != "integrated" || metaStatus != "ok" {
		return heads
	}
	ready := map[string]bool{}
	for _, p := range ship.Packets {
		if p.Status == "ready" && p.FinalRunID != "" {
			ready[p.FinalRunID] = true
		}
	}
	out := make([]engine.CallState, 0, len(heads))
	for _, cs := range heads {
		if cs.RunRef != "" && ready[cs.RunRef] {
			out = append(out, cs)
		}
	}
	return out
}

// integratedShipGate fails closed when an integrated ship review left any
// packet that participated in the composed batch blocked while its unlanded
// direct call still exists: an integrated batch clears whole or blocks whole,
// so landing a "ready" sibling would materialize a blocked packet's changes
// under a verdict that never cleared them. A packet whose own call is
// unlandable (e.g. implement_failed, which ship.star excludes from the
// composition) never joined the batch and blocks nothing. A per_packet run
// keeps its existing supersession rules untouched.
func integratedShipGate(ship *shipResult, heads []engine.CallState, doneCallPaths, doneLegacyLabels map[string]bool) error {
	if ship == nil || ship.ReviewScope != "integrated" {
		return nil
	}
	byRun := make(map[string]engine.CallState, len(heads))
	for _, cs := range heads {
		if cs.RunRef != "" {
			byRun[cs.RunRef] = cs
		}
	}
	for _, p := range ship.Packets {
		if p.Status == "ready" {
			continue
		}
		// The packet's own direct call: its initial receipt, and its final
		// receipt when a fix round ran — the fix carries the whole batch, so
		// either one still unlanded blocks the landing.
		for _, runID := range []string{p.InitialRunID, p.FinalRunID} {
			cs, ok := byRun[runID]
			if !ok || cs.Path == "" {
				continue
			}
			if doneCallPaths[cs.Path] || doneLegacyLabels[packetID(cs)] {
				continue
			}
			if landableErr(cs) != nil {
				continue
			}
			return fmt.Errorf("packet %s is blocked by integrated ship review (status %q); fix it or pass --packet explicitly",
				packetID(cs), p.Status)
		}
	}
	return nil
}

// landedEntry is one packet a landing records as landed: the selected packet
// itself, or a covered source its composed base landed with it.
type landedEntry struct {
	packetID, callPath, runRef string
	treeOID                    string
	// packetIdx is the index of the selected packet this entry belongs to; a
	// covered source carries the index of the packet whose base carried it, so
	// landed.json's commit column still names the landing commit.
	packetIdx int
}

// landedEntries expands a selection into every packet the landing records as
// landed, in deterministic order: each selected packet, then the unique covered
// sources its composed chain carried that no landed record already names. A
// source already recorded landed is left out, so a re-land never duplicates a
// row.
func landedEntries(todo []landPacket, landed []landedRecord) []landedEntry {
	doneCallPaths := map[string]bool{}
	doneLegacyLabels := map[string]bool{}
	for _, r := range landed {
		if r.Status == "pending" {
			continue
		}
		if r.CallPath != "" {
			doneCallPaths[r.CallPath] = true
		}
		if r.PacketID != "" {
			doneLegacyLabels[r.PacketID] = true
		}
	}
	seen := map[string]bool{}
	var out []landedEntry
	for i, p := range todo {
		out = append(out, landedEntry{packetID: p.id, callPath: p.callPath, runRef: p.runRef, treeOID: p.treeOID, packetIdx: i})
		seen[p.callPath] = true
		for _, src := range p.covered {
			if seen[src.CallPath] || doneCallPaths[src.CallPath] || doneLegacyLabels[src.PacketID] {
				continue
			}
			seen[src.CallPath] = true
			out = append(out, landedEntry{packetID: src.PacketID, callPath: src.CallPath,
				runRef: src.HerderRunID, treeOID: src.TreeOID, packetIdx: i})
		}
	}
	return out
}
