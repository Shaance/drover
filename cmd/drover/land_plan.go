package main

import (
	"context"
	"encoding/json"
	"errors"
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

// landPacket is one selected packet ready to land.
type landPacket struct {
	id, runRef, worktree string
	callPath             string
	files, checks        []string
	verify               *engine.VerifyReceipt
	treeOID              string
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
// already-landed or duplicate ids, ambiguous duplicate labels, and — on the
// final selection however chosen — overlapping file sets. Call-path and
// legacy-label identities live in separate maps so a label can never collide
// with a path across namespaces.
func selectPackets(states []engine.CallState, landed []landedRecord, want []string) ([]landPacket, error) {
	doneCallPaths := map[string]bool{}
	doneLegacyLabels := map[string]bool{}
	for _, r := range landed {
		if r.Status != "pending" {
			if r.CallPath != "" {
				doneCallPaths[r.CallPath] = true
			}
			if r.PacketID != "" {
				doneLegacyLabels[r.PacketID] = true
			}
		}
	}
	heads := headlineDirect(states)
	byLabel := map[string]engine.CallState{}
	for _, cs := range heads {
		id := packetID(cs)
		if prev, ok := byLabel[id]; ok && prev.Path != cs.Path {
			return nil, fmt.Errorf("packet label %q is ambiguous: direct calls %s and %s share it", id, prev.Path, cs.Path)
		}
		byLabel[id] = cs
	}
	seen := map[string]bool{}
	var chosen []engine.CallState
	if len(want) > 0 {
		for _, id := range want {
			if seen[id] {
				return nil, fmt.Errorf("packet %s: duplicate --packet flag", id)
			}
			seen[id] = true
			cs, ok := byLabel[id]
			if !ok {
				return nil, fmt.Errorf("packet %s: no such direct call in run", id)
			}
			if doneCallPaths[cs.Path] || doneLegacyLabels[id] {
				return nil, fmt.Errorf("packet %s: already landed", id)
			}
			if err := landableErr(cs); err != nil {
				return nil, err
			}
			chosen = append(chosen, cs)
		}
	} else {
		for _, cs := range heads {
			if doneCallPaths[cs.Path] || doneLegacyLabels[packetID(cs)] || landableErr(cs) != nil {
				continue
			}
			chosen = append(chosen, cs)
		}
		if len(chosen) == 0 {
			return nil, fmt.Errorf("no unlanded passing direct packets in this run")
		}
	}
	for i := range chosen {
		for j := i + 1; j < len(chosen); j++ {
			set := map[string]bool{}
			for _, f := range chosen[i].Verify.ChangedFiles {
				set[f] = true
			}
			var common []string
			for _, f := range chosen[j].Verify.ChangedFiles {
				if set[f] {
					common = append(common, f)
				}
			}
			if len(common) > 0 {
				return nil, fmt.Errorf("packets %s and %s both change %s; pick one with --packet <id>",
					packetID(chosen[i]), packetID(chosen[j]), strings.Join(common, ", "))
			}
		}
	}
	out := make([]landPacket, 0, len(chosen))
	for _, cs := range chosen {
		files := slices.Clone(cs.Verify.ChangedFiles)
		slices.Sort(files)
		var checks []string
		for _, c := range cs.Verify.Checks {
			checks = append(checks, c.Cmd)
		}
		out = append(out, landPacket{id: packetID(cs), runRef: cs.RunRef, worktree: cs.Worktree,
			callPath: cs.Path, files: files, checks: checks, verify: cs.Verify})
	}
	return out, nil
}

// landPlan is the immutable composition result.
type landPlan struct {
	finalTree   string
	finalCommit string
	perPacket   []string
}

// composeLand snapshots each selected packet ONCE, verifies the snapshot tree
// against the receipt's TreeOID when present (catching content, symlink or
// mode tamper after herder verify), and composes onto the target in the ODB.
func composeLand(ctx context.Context, m *meta, base string, target *checkout.TargetInfo, todo []landPacket, o landOpts, runID string) (*landPlan, error) {
	cur, finalTree := target.Head, ""
	perPacket := make([]string, len(todo))
	for i := range todo {
		p := &todo[i]
		tree, snap, err := checkout.Snapshot(ctx, checkout.LandPacket{ID: p.id, Worktree: p.worktree, BaseSHA: base, ChangedFiles: p.files})
		if err != nil {
			return nil, err
		}
		p.treeOID = tree
		if p.verify != nil && p.verify.TreeOID != "" && tree != p.verify.TreeOID {
			return nil, fmt.Errorf("packet %s: content changed after herder verify (tree %s, verified %s); refusing as tampered",
				p.id, shortSHA(tree), shortSHA(p.verify.TreeOID))
		}
		merged, err := checkout.MergeOnto(ctx, m.Repo, base, cur, snap)
		if err != nil {
			var lc *checkout.LandConflict
			if errors.As(err, &lc) {
				return nil, fmt.Errorf("packet %s conflicts with the target: %s", p.id, strings.Join(lc.Paths, ", "))
			}
			return nil, err
		}
		finalTree = merged
		msg := "drover: land tmp " + p.id
		if target.CommitMode && !o.squash {
			msg = landCommitMsg(p.id, runID)
		}
		if cur, err = checkout.CommitTree(ctx, m.Repo, merged, []string{cur}, msg); err != nil {
			return nil, err
		}
		perPacket[i] = cur
	}
	plan := &landPlan{finalTree: finalTree, finalCommit: cur, perPacket: perPacket}
	if o.squash {
		fc, err := checkout.CommitTree(ctx, m.Repo, finalTree, []string{target.Head}, landCommitMsg(fmt.Sprintf("squash of %d packets", len(todo)), runID))
		if err != nil {
			return nil, err
		}
		plan.finalCommit = fc
		for i := range perPacket {
			perPacket[i] = fc
		}
	} else if !target.CommitMode {
		for i := range perPacket {
			perPacket[i] = ""
		}
	}
	return plan, nil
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
