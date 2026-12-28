package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"time"

	"github.com/Shaance/drover/internal/atomicfile"
	"github.com/Shaance/drover/internal/checkout"
	"github.com/Shaance/drover/internal/engine"
	"github.com/Shaance/drover/internal/proc"
)

// landedRecord is one packet's entry in <runDir>/landed.json.
type landedRecord struct {
	PacketID    string `json:"packet_id"`
	HerderRunID string `json:"herder_run_id"`
	Commit      string `json:"commit,omitempty"`
	TargetRef   string `json:"target_ref"`
	LandedAt    string `json:"landed_at"`
}

func landedPath(runDir string) string { return filepath.Join(runDir, "landed.json") }

// readLanded loads <runDir>/landed.json; a missing file reads as empty.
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

// landPacket is one selected packet ready to land.
type landPacket struct {
	id, runRef, worktree string
	files, checks        []string
}

// landOpts is the parsed drover land flag set.
type landOpts struct {
	packets                   []string
	into                      string
	commit, squash            bool
	createBranch              bool
	verify, noVerify          bool
	clean, dryRun, allowDrift bool
	jsonOut                   bool
}

func usageLand(w io.Writer) {
	fmt.Fprint(w, `usage:
  drover land <run> [--packet <id>]... [--commit | --squash] [--into <branch>]
      [--create-branch] [--verify | --no-verify] [--clean]
      [--dry-run] [--allow-drift] [--json]

notes:
  Lands the run's verified implement() packets atomically: every packet is
  snapshotted and composed in the object database first, so a conflict or a
  failed combined check leaves the target checkout and refs untouched.
  Without --packet, all unlanded passing packets land; packets touching the
  same file are refused so one can be picked with --packet <id>.
  The default stages the changes uncommitted on the current checkout;
  --commit lands one commit per packet, --squash one combined commit.
  --into <branch> writes commits to <branch>; a branch other than the
  checked-out one implies --commit, and a missing branch needs --create-branch.
  Combined verification re-runs the packets' checks on the composed result
  whenever more than one packet lands or the target drifted from the run's
  base, unless --no-verify; --verify forces it. --dry-run only prints the plan.
  --clean runs herder clean per landed packet, only after landing succeeds.
`)
}

func cmdLand(args []string, stdout, stderr io.Writer) int {
	valueFlags := []string{"packet", "into"}
	boolFlags := []string{"commit", "squash", "create-branch", "verify", "no-verify", "clean", "dry-run", "allow-drift", "json"}
	if helpRequested(args, valueFlags) {
		usageLand(stdout)
		return 0
	}
	pos, vals, err := parseFlags(args, valueFlags, []string{"packet"}, boolFlags)
	if err != nil {
		return fail(stderr, 2, "%v", err)
	}
	if len(pos) != 1 {
		return fail(stderr, 2, "land: want exactly one run ID")
	}
	b := func(name string) bool { return first(vals, name) == "true" }
	o := landOpts{packets: vals["packet"], into: first(vals, "into"), commit: b("commit"), squash: b("squash"),
		createBranch: b("create-branch"), verify: b("verify"), noVerify: b("no-verify"), clean: b("clean"),
		dryRun: b("dry-run"), allowDrift: b("allow-drift"), jsonOut: b("json")}
	if o.commit && o.squash {
		return fail(stderr, 2, "land: --commit and --squash are mutually exclusive")
	}
	if o.verify && o.noVerify {
		return fail(stderr, 2, "land: --verify and --no-verify are mutually exclusive")
	}
	stateDir, err := stateDir()
	if err != nil {
		return fail(stderr, 2, "%v", err)
	}
	runDir := runDirPath(stateDir, pos[0])
	if _, err := os.Stat(runDir); err != nil {
		return fail(stderr, 2, "no such run %s", pos[0])
	}
	lock, err := proc.TryLock(lockPath(runDir))
	if err != nil {
		return fail(stderr, exitCode(err), "land refused: %v", err)
	}
	defer lock.Close()
	m, err := readMeta(runDir)
	if err != nil {
		return fail(stderr, 1, "%v", err)
	}
	return runLand(context.Background(), m, runDir, pos[0], o, stdout, stderr)
}

// runLand selects, preflights, composes, verifies and materializes the run's
// packets. Everything up to the materialization step happens in the object
// database, so every refusal leaves the target untouched.
func runLand(ctx context.Context, m *meta, runDir, runID string, o landOpts, stdout, stderr io.Writer) int {
	base := m.Pin.Head
	states, err := engine.ReadState(runDir)
	if err != nil {
		return fail(stderr, 1, "%v", err)
	}
	landed, err := readLanded(runDir)
	if err != nil {
		return fail(stderr, 1, "%v", err)
	}
	sel, err := selectPackets(states, landed, o.packets)
	if err != nil {
		return fail(stderr, 1, "land: %v", err)
	}
	var todo []landPacket
	for _, p := range sel {
		if len(p.files) == 0 {
			fmt.Fprintf(stderr, "drover: packet %s: no changes, skipped\n", p.id)
			continue
		}
		todo = append(todo, p)
	}
	if len(todo) == 0 {
		return fail(stderr, 1, "land: no packets with changes to land")
	}
	if err := preflightWorktrees(ctx, base, todo); err != nil {
		return fail(stderr, 1, "land: %v", err)
	}
	targetHead, err := checkout.HeadRev(ctx, m.Repo)
	if err != nil {
		return fail(stderr, 1, "%v", err)
	}
	curBranch, err := checkout.CurrentBranch(ctx, m.Repo)
	if err != nil {
		return fail(stderr, 1, "%v", err)
	}
	targetRef := "HEAD"
	if curBranch != "" {
		targetRef = "refs/heads/" + curBranch
	}
	current := o.into == "" || o.into == curBranch
	casOld := ""
	if o.into != "" {
		targetRef = "refs/heads/" + o.into
	}
	if !current {
		oid, ok, err := checkout.RefOID(ctx, m.Repo, o.into)
		if err != nil {
			return fail(stderr, 1, "%v", err)
		}
		if !ok {
			if !o.createBranch {
				return fail(stderr, 1, "land: branch %s does not exist (pass --create-branch)", o.into)
			}
			targetHead, casOld = base, strings.Repeat("0", 40)
		} else {
			elsewhere, err := checkout.BranchCheckedElsewhere(ctx, m.Repo, o.into)
			if err != nil {
				return fail(stderr, 1, "%v", err)
			}
			if elsewhere {
				return fail(stderr, 1, "land: branch %s is checked out in another worktree", o.into)
			}
			targetHead, casOld = oid, oid
		}
	}
	// A --into branch other than the checked-out one implies --commit.
	commitMode := o.commit || o.squash || !current
	if current {
		if err := checkout.RequireCleanTracked(ctx, m.Repo); err != nil {
			return fail(stderr, 1, "%v", err)
		}
		// The tracked tree is clean, so the deterministic listing is only
		// untracked files.
		untracked, err := checkout.LandChangedFiles(ctx, m.Repo, targetHead)
		if err != nil {
			return fail(stderr, 1, "%v", err)
		}
		if clash := intersectFiles(untracked, unionFiles(todo)); len(clash) > 0 {
			return fail(stderr, 1, "land: target has untracked files landing would overwrite: %s", strings.Join(clash, ", "))
		}
	}
	drift := "none"
	if targetHead != base {
		anc, err := checkout.IsAncestor(ctx, m.Repo, base, targetHead)
		if err != nil {
			return fail(stderr, 1, "%v", err)
		}
		switch {
		case anc:
			drift = "fast-forward"
			fmt.Fprintf(stderr, "drover: target advanced from base %s; composing 3-way\n", shortSHA(base))
		case o.allowDrift:
			drift = "diverged-allowed"
		default:
			return fail(stderr, 1, "land: target %s diverged from the run base %s (pass --allow-drift to compose anyway)", shortSHA(targetHead), shortSHA(base))
		}
	}
	// Snapshot and compose in the ODB; no ref or checkout moves yet.
	cur, finalTree := targetHead, ""
	perPacket := make([]string, len(todo))
	for i, p := range todo {
		_, snap, err := checkout.Snapshot(ctx, checkout.LandPacket{ID: p.id, Worktree: p.worktree, BaseSHA: base, ChangedFiles: p.files})
		if err != nil {
			return fail(stderr, 1, "%v", err)
		}
		merged, err := checkout.MergeOnto(ctx, m.Repo, base, cur, snap)
		if err != nil {
			var lc *checkout.LandConflict
			if errors.As(err, &lc) {
				return fail(stderr, 1, "land: packet %s conflicts with the target: %s", p.id, strings.Join(lc.Paths, ", "))
			}
			return fail(stderr, 1, "%v", err)
		}
		finalTree = merged
		msg := "drover: land tmp " + p.id
		if commitMode && !o.squash {
			msg = landCommitMsg(p.id, runID)
		}
		if cur, err = checkout.CommitTree(ctx, m.Repo, merged, []string{cur}, msg); err != nil {
			return fail(stderr, 1, "%v", err)
		}
		perPacket[i] = cur
	}
	finalCommit := cur
	if o.squash {
		if finalCommit, err = checkout.CommitTree(ctx, m.Repo, finalTree, []string{targetHead}, landCommitMsg(fmt.Sprintf("squash of %d packets", len(todo)), runID)); err != nil {
			return fail(stderr, 1, "%v", err)
		}
		for i := range perPacket {
			perPacket[i] = finalCommit
		}
	} else if !commitMode {
		for i := range perPacket {
			perPacket[i] = ""
		}
	}
	runVerify := o.verify || (!o.noVerify && (len(todo) > 1 || targetHead != base))
	mode := "uncommitted"
	if o.squash {
		mode = "squash"
	} else if commitMode {
		mode = "commit"
	}
	if o.dryRun {
		return printLandResult(stdout, runID, targetRef, targetHead, base, drift, mode, runVerify, true, todo, perPacket, nil, o.jsonOut)
	}
	if runVerify {
		if err := combinedVerify(ctx, m, finalCommit, todo); err != nil {
			return fail(stderr, 1, "land: combined verify: %v", err)
		}
	}
	switch {
	case !commitMode:
		err = checkout.MaterializeUncommitted(ctx, m.Repo, targetHead, finalTree)
	case !current:
		err = checkout.UpdateRefCAS(ctx, m.Repo, targetRef, finalCommit, casOld)
	default:
		err = checkout.MergeFFOnly(ctx, m.Repo, finalCommit)
	}
	if err != nil {
		return fail(stderr, 1, "land: %v", err)
	}
	now := time.Now().UTC().Format(time.RFC3339Nano)
	for i, p := range todo {
		landed = append(landed, landedRecord{PacketID: p.id, HerderRunID: p.runRef, Commit: perPacket[i], TargetRef: targetRef, LandedAt: now})
	}
	data, err := json.MarshalIndent(landed, "", "  ")
	if err != nil {
		return fail(stderr, 1, "land: %v", err)
	}
	if err := atomicfile.Write(landedPath(runDir), append(data, '\n'), 0o644); err != nil {
		return fail(stderr, 1, "land: writing landed.json: %v", err)
	}
	var cleaned []string
	if o.clean {
		for _, p := range todo {
			if err := herderClean(m, p.runRef); err != nil {
				fmt.Fprintf(stderr, "drover: landing succeeded but herder clean failed for %s: %v\n", p.runRef, err)
			} else {
				cleaned = append(cleaned, p.runRef)
			}
		}
	}
	return printLandResult(stdout, runID, targetRef, targetHead, base, drift, mode, runVerify, false, todo, perPacket, cleaned, o.jsonOut)
}

// packetID names a call state by its label, falling back to its path.
func packetID(cs engine.CallState) string {
	if cs.Label != "" {
		return cs.Label
	}
	return cs.Path
}

// headlineDirect returns the latest-attempt direct call per path, ordered by
// path so selection is deterministic.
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

// landableErr returns why a call state cannot land, or nil.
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

// selectPackets chooses the packets to land: the named --packet ids, or all
// unlanded passing headline direct calls. It refuses unknown, unlandable or
// already-landed ids, and — without --packet — overlapping selections.
func selectPackets(states []engine.CallState, landed []landedRecord, want []string) ([]landPacket, error) {
	done := map[string]bool{}
	for _, r := range landed {
		done[r.PacketID] = true
	}
	heads := headlineDirect(states)
	byLabel := map[string]engine.CallState{}
	for _, cs := range heads {
		byLabel[packetID(cs)] = cs
	}
	var chosen []engine.CallState
	if len(want) > 0 {
		for _, id := range want {
			cs, ok := byLabel[id]
			if !ok {
				return nil, fmt.Errorf("packet %s: no such direct call in run", id)
			}
			if done[id] {
				return nil, fmt.Errorf("packet %s: already landed", id)
			}
			if err := landableErr(cs); err != nil {
				return nil, err
			}
			chosen = append(chosen, cs)
		}
	} else {
		for _, cs := range heads {
			if done[packetID(cs)] || landableErr(cs) != nil {
				continue
			}
			chosen = append(chosen, cs)
		}
		if len(chosen) == 0 {
			return nil, fmt.Errorf("no unlanded passing direct packets in this run")
		}
		for i := range chosen {
			for j := i + 1; j < len(chosen); j++ {
				if common := intersectFiles(chosen[i].Verify.ChangedFiles, chosen[j].Verify.ChangedFiles); len(common) > 0 {
					return nil, fmt.Errorf("packets %s and %s both change %s; pick one with --packet <id>",
						packetID(chosen[i]), packetID(chosen[j]), strings.Join(common, ", "))
				}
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
		out = append(out, landPacket{id: packetID(cs), runRef: cs.RunRef, worktree: cs.Worktree, files: files, checks: checks})
	}
	return out, nil
}

// preflightWorktrees refuses a packet whose worktree moved off the run base
// or was edited after its herder verify receipt was recorded.
func preflightWorktrees(ctx context.Context, base string, sel []landPacket) error {
	for _, p := range sel {
		if _, err := os.Stat(p.worktree); err != nil {
			return fmt.Errorf("packet %s: worktree %s: %w", p.id, p.worktree, err)
		}
		head, err := checkout.HeadRev(ctx, p.worktree)
		if err != nil {
			return fmt.Errorf("packet %s: %w", p.id, err)
		}
		if head != base {
			return fmt.Errorf("packet %s: worktree HEAD %s moved from the run base %s (stray commits in the worktree)", p.id, shortSHA(head), shortSHA(base))
		}
		live, err := checkout.LandChangedFiles(ctx, p.worktree, base)
		if err != nil {
			return fmt.Errorf("packet %s: %w", p.id, err)
		}
		if !slices.Equal(live, p.files) {
			return fmt.Errorf("packet %s: worktree edited after herder verify (live %v, verified %v)", p.id, live, p.files)
		}
	}
	return nil
}

// combinedVerify re-runs the deduplicated union of the selected packets'
// checks, in order, in an ephemeral detached worktree of the composed commit.
func combinedVerify(ctx context.Context, m *meta, commit string, sel []landPacket) error {
	deadline, err := positiveDuration(m.VerifyDeadline, "verify_deadline", 10*time.Minute, true)
	if err != nil {
		return err
	}
	tmp, err := os.MkdirTemp("", "drover-land-verify-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(tmp)
	wt := filepath.Join(tmp, "wt")
	if err := checkout.AddDetached(ctx, m.Repo, wt, commit); err != nil {
		return err
	}
	defer checkout.RemoveWorktree(ctx, m.Repo, wt)
	seen := map[string]bool{}
	for _, p := range sel {
		for _, c := range p.checks {
			if seen[c] {
				continue
			}
			seen[c] = true
			if err := runLandCheck(ctx, wt, c, deadline); err != nil {
				return fmt.Errorf("packet %s check %q: %w", p.id, c, err)
			}
		}
	}
	return nil
}

// runLandCheck runs one check command via sh -c in dir, bounded by deadline;
// on timeout the whole process group is killed.
func runLandCheck(ctx context.Context, dir, command string, deadline time.Duration) error {
	ctx, cancel := context.WithTimeout(ctx, deadline)
	defer cancel()
	cmd := exec.Command("/bin/sh", "-c", command)
	cmd.Dir = dir
	cmd.Env = append(os.Environ(), "PYTHONDONTWRITEBYTECODE=1")
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	var out bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &out
	if err := cmd.Start(); err != nil {
		return err
	}
	done := make(chan error, 1)
	go func() { done <- cmd.Wait() }()
	select {
	case err := <-done:
		if err == nil {
			return nil
		}
		tail := out.String()
		if len(tail) > 400 {
			tail = tail[len(tail)-400:]
		}
		return fmt.Errorf("%v: %s", err, strings.TrimSpace(tail))
	case <-ctx.Done():
		syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
		<-done
		return fmt.Errorf("timed out after %s", deadline)
	}
}

// herderClean asks herder to clean one landed packet's run, so herder updates
// worktree_managed and revokes the managed worktree's trust.
func herderClean(m *meta, runRef string) error {
	cmd := exec.Command(m.HerderBin, "--json", "clean", runRef)
	cmd.Env = append(os.Environ(), "HERDER_STATE_DIR="+m.HerderStateDir)
	out, err := cmd.CombinedOutput()
	if err != nil {
		return fmt.Errorf("%v: %s", err, strings.TrimSpace(string(out)))
	}
	return nil
}

// landCommitMsg is the commit message for landed work, with Vibe trailers.
func landCommitMsg(what, runID string) string {
	return fmt.Sprintf("drover: land %s (run %s)\n\nGenerated by Mistral Vibe.\nCo-Authored-By: Mistral Vibe <vibe@mistral.ai>", what, runID)
}

func shortSHA(sha string) string {
	if len(sha) > 12 {
		return sha[:12]
	}
	return sha
}

func intersectFiles(a, b []string) []string {
	set := make(map[string]bool, len(a))
	for _, f := range a {
		set[f] = true
	}
	var out []string
	for _, f := range b {
		if set[f] {
			out = append(out, f)
		}
	}
	return out
}

func unionFiles(ps []landPacket) []string {
	seen := map[string]bool{}
	var out []string
	for _, p := range ps {
		for _, f := range p.files {
			if !seen[f] {
				seen[f] = true
				out = append(out, f)
			}
		}
	}
	return out
}

// printLandResult renders the landing plan (dryRun) or the landing summary,
// as JSON when jsonOut is set.
func printLandResult(stdout io.Writer, runID, targetRef, targetHead, base, drift, mode string, runVerify, dryRun bool, todo []landPacket, perPacket, cleaned []string, jsonOut bool) int {
	ids := make([]string, len(todo))
	var commits []string
	for i, p := range todo {
		ids[i] = p.id
		if perPacket[i] != "" {
			commits = append(commits, perPacket[i])
		}
	}
	if jsonOut {
		out := map[string]any{"run_id": runID, "packets": ids, "commits": commits, "target_ref": targetRef,
			"target_head": targetHead, "base": base, "drift": drift, "mode": mode,
			"combined_verify": runVerify, "cleaned": cleaned, "dry_run": dryRun}
		data, err := json.Marshal(out)
		if err != nil {
			return 1
		}
		fmt.Fprintln(stdout, string(data))
		return 0
	}
	if dryRun {
		fmt.Fprintf(stdout, "drover land %s (dry-run): mode %s, target %s @ %s, base %s, drift %s\n", runID, mode, targetRef, shortSHA(targetHead), shortSHA(base), drift)
	} else {
		fmt.Fprintf(stdout, "drover: landed %d packet(s) from run %s onto %s (%s)\n", len(todo), runID, targetRef, mode)
	}
	for i, p := range todo {
		line := fmt.Sprintf("  %s: %d file(s)", p.id, len(p.files))
		if perPacket[i] != "" {
			line += " commit " + shortSHA(perPacket[i])
		}
		fmt.Fprintln(stdout, line)
	}
	verify := "skipped (trusted herder verify receipts)"
	if runVerify {
		verify = "passed"
		if dryRun {
			verify = "would run"
		}
	} else if dryRun {
		verify = "would not run"
	}
	fmt.Fprintf(stdout, "  combined verify: %s\n", verify)
	if cleaned != nil {
		fmt.Fprintf(stdout, "  cleaned: %s\n", strings.Join(cleaned, ", "))
	}
	return 0
}
