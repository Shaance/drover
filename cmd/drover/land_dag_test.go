package main

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/Shaance/drover/internal/checkout"
	"github.com/Shaance/drover/internal/engine"
	"github.com/Shaance/drover/internal/herdertest"
)

// reviewJSON and approveJSON are the schema-valid review and recheck replies the
// integrated ship runs below are scripted with: the review raises one blocking
// finding attributed to a packet, the recheck clears it.
func reviewJSON(packet string) string {
	return "Review.\n\n```json\n" + `{"verdict":"block","findings":[` +
		`{"id":"F1","severity":"P0","blocking":true,"location":"file.txt:1","summary":"Bug","packet":"` + packet + `"}]}` + "\n```\n"
}

func recheckJSON() string {
	return "Recheck.\n\n```json\n" + `{"verdict":"approve","unresolved":[],"summary":"closed"}` + "\n```\n"
}

// integratedShipRun drives a real ship.star run with review.scope "integrated"
// through the CLI: two disjoint packets, one integrated review per member, one
// fix round cut from the composed commit, and an approving recheck. The packet
// and fix worktrees are real linked worktrees of e.repo, so the landing
// exercises the whole git path.
func integratedShipRun(t *testing.T, e *cliEnv, fixPacket, findingPacket string, extraChecks bool) (runID, runDir string) {
	t.Helper()
	changedA := []string{"a/one.txt"}
	changedB := []string{"b/two.txt"}
	changedFix := []string{"b/two.txt"}
	changedFixA := []string{"a/one.txt"}
	sc := herdertest.Scenario{Rules: []herdertest.Rule{
		// Each dispatch rule carries the changed_files its run's verify reply
		// reports (a dispatch rule rewrites the run's record, so the later
		// verify answers with an authoritative list and the receipt mints its
		// TreeOID — what compose_tree() needs). The implement stage always
		// precedes the fix stage, so the per-executor rules stay ordered: p1
		// (model pm -> vibe) then fix-p1, p2 (model qm -> codex) then fix-p2.
		{Cmd: "dispatch", Match: map[string]string{"executor": "vibe"}, Limit: 1,
			CreateRun: true, SetState: "finished", ChangedFiles: &changedA,
			WorktreeEdits: []herdertest.FileEdit{{Path: "a/one.txt", Content: "a\n"}}},
		{Cmd: "dispatch", Match: map[string]string{"executor": "vibe"},
			CreateRun: true, SetState: "finished", ChangedFiles: &changedFixA,
			WorktreeEdits: []herdertest.FileEdit{{Path: "a/one.txt", Content: "a-fixed\n"}}},
		{Cmd: "dispatch", Match: map[string]string{"executor": "codex"}, Limit: 1,
			CreateRun: true, SetState: "finished", ChangedFiles: &changedB,
			WorktreeEdits: []herdertest.FileEdit{{Path: "b/two.txt", Content: "b\n"}}},
		{Cmd: "dispatch", Match: map[string]string{"executor": "codex"},
			CreateRun: true, SetState: "finished", ChangedFiles: &changedFix,
			WorktreeEdits: []herdertest.FileEdit{{Path: "b/two.txt", Content: "b-fixed\n"}}},
		// Both review members sit on claude: the first two dispatches are the
		// integrated review (blocking finding attributed to one packet), the
		// next are the recheck approvals.
		{Cmd: "dispatch", Match: map[string]string{"executor": "claude"}, Limit: 2,
			CreateRun: true, SetState: "finished", SetReport: reviewJSON(findingPacket)},
		{Cmd: "dispatch", Match: map[string]string{"executor": "claude"},
			CreateRun: true, SetState: "finished", SetReport: recheckJSON()},
	}}
	e.scenario = herdertest.WriteScenario(t, t.TempDir(), sc)
	checksA, checksB := "true", "true"
	if extraChecks {
		// Each packet's check appends the commit the check ran in, so the
		// landing's combinedVerify proves it re-ran the union of every check.
		log := markerLog(t, e)
		checksA = "echo p1-$(git rev-parse HEAD) >> " + log
		checksB = "echo p2-$(git rev-parse HEAD) >> " + log
	}
	args := map[string]any{
		"packets": []map[string]any{
			{"id": "p1", "prompt": "A.", "model": "pm", "paths": []string{"a"}, "checks": []string{checksA}},
			{"id": "p2", "prompt": "B.", "model": "qm", "paths": []string{"b"}, "checks": []string{checksB}},
		},
		"review": map[string]any{
			"scope":    "integrated",
			"members":  []map[string]any{{"model": "ra"}, {"model": "rb"}},
			"contract": "Focus on correctness.",
		},
	}
	data, err := json.Marshal(args)
	if err != nil {
		t.Fatal(err)
	}
	argsPath := filepath.Join(t.TempDir(), "args.json")
	mustWrite(t, argsPath, data)
	_, stderr, code := e.run("run", "ship", "--repo", e.repo, "--args", argsPath,
		"--route", "pm=vibe:v1", "--route", "qm=codex:c1",
		"--route", "ra=claude:a1", "--route", "rb=claude:b1")
	if code != 0 {
		if data, err := os.ReadFile(filepath.Join(runDirPath(e.stateDir, runIDFrom(t, stderr)), "journal.jsonl")); err == nil {
			t.Logf("journal:\n%s", data)
		}
		t.Fatalf("ship run exit %d\nstderr: %s", code, stderr)
	}
	runID = runIDFrom(t, stderr)
	return runID, runDirPath(e.stateDir, runID)
}

// markerLog is the file the packet checks append their (label, commit) line to,
// living outside the repository so no landing collision check sees it.
func markerLog(t *testing.T, e *cliEnv) string {
	t.Helper()
	return filepath.Join(e.work, "land-check-markers.log")
}

// readMarkerLog returns the check marker lines, "" when none ran.
func readMarkerLog(t *testing.T, e *cliEnv) []string {
	t.Helper()
	data, err := os.ReadFile(markerLog(t, e))
	if err != nil {
		if os.IsNotExist(err) {
			return nil
		}
		t.Fatalf("reading the check marker log: %v", err)
	}
	var out []string
	for _, l := range strings.Split(strings.TrimSpace(string(data)), "\n") {
		if l != "" {
			out = append(out, l)
		}
	}
	return out
}

// appendSyntheticPacket appends one more settled direct packet to a finished
// run's journal: a real detached worktree cut from base holding content in one
// file, snapshotted so its receipt is content-bound. Its journal pair sits at a
// path and label of its own, which is how a scenario plants a head the finished
// run never produced (a pre-resume attempt) or a plain packet on the run base.
// It returns the worktree path.
func appendSyntheticPacket(t *testing.T, e *cliEnv, runDir, label, base, file, content string) string {
	t.Helper()
	return appendSyntheticCall(t, e, runDir, label, "main/implement-"+label, label+"-key", label+"-run",
		"2026-01-01T00:00:00Z", base, file, content)
}

// appendSyntheticCall appends one settled direct call to a finished run's
// journal under the given path, call key, herder run ID and settle time: a real
// detached worktree cut from base holding content in one file, snapshotted so
// its receipt is content-bound. It returns the worktree path.
func appendSyntheticCall(t *testing.T, e *cliEnv, runDir, label, path, key, runRef, at, base, file, content string) string {
	t.Helper()
	wt := filepath.Join(t.TempDir(), "wt-"+label)
	git(t, e.repo, "worktree", "add", "--detach", wt, base)
	writeFile(t, filepath.Join(wt, file), content)
	files, err := checkout.LandChangedFiles(context.Background(), wt, base)
	if err != nil {
		t.Fatal(err)
	}
	tree, _, err := checkout.Snapshot(context.Background(), checkout.LandPacket{
		ID: label, Worktree: wt, BaseSHA: base, ChangedFiles: files})
	if err != nil {
		t.Fatal(err)
	}
	payload, err := json.Marshal(files)
	if err != nil {
		t.Fatal(err)
	}
	lines := strings.Join([]string{
		`{"type":"dispatch","time":"` + at + `","key":"` + key + `","path":"` + path + `","attempt":1,"label":"` + label + `","phase":"implement","kind":"direct","direct":{"base_sha":"` + base + `","paths":["` + file + `"],"checks":["true"]}}`,
		`{"type":"settle","time":"` + at + `","key":"` + key + `","path":"` + path + `","attempt":1,"status":"ok","run_ref":"` + runRef + `","worktree":"` + wt + `","verify":{"verdict":"pass","scope_ok":true,"checks":[{"cmd":"true","exit_code":0,"passed":true}],"changed_files":` + string(payload) + `,"tree_oid":"` + tree + `"}}`,
	}, "\n")
	journal := mustRead(t, filepath.Join(runDir, "journal.jsonl"))
	mustWrite(t, filepath.Join(runDir, "journal.jsonl"), append(append(journal, []byte(lines)...), '\n'))
	return wt
}

// synthPacketSpec is one implemented packet the integrated-ship fixture
// fabricates: the label and call-tree path its implement() call journals under,
// the phase it ran in, the single file it changes and the paths it was
// authorized to touch.
type synthPacketSpec struct {
	label, path, phase, file, content string
	paths                             []string
}

// synthCall is one fabricated settled direct implement() call: the identity its
// journal pair was written under, the real worktree and snapshot commit its
// content lives in, and the content binding its verify receipt carries.
type synthCall struct {
	label, path, key, runRef, worktree, snap string
	base                                     string
	files, checks                            []string
	tree                                     string
}

// source is the compose_tree() source the engine's compose replay projects from
// this call: the journal-derived identity and content binding a composition
// sidecar record names, with its checks and changed files in the sorted shape
// compose_tree() records them.
func (c synthCall) source() engine.ComposeSource {
	files := slices.Clone(c.files)
	slices.Sort(files)
	return engine.ComposeSource{
		CallPath: c.path, CallKey: c.key, Attempt: 1, HerderRunID: c.runRef,
		BaseSHA: c.base, Worktree: c.worktree, TreeOID: c.tree,
		ChangedFiles: files, Checks: sortedChecks(c.checks),
	}
}

// synthDispatch and synthSettle are the journal lines the fixture writes, in
// the exact on-disk shape engine.ReadState decodes back: every field the
// landing cross-checks a composition source against comes from here.
type synthDispatch struct {
	Type    string                 `json:"type"`
	Time    string                 `json:"time"`
	Key     string                 `json:"key"`
	Path    string                 `json:"path"`
	Attempt int                    `json:"attempt"`
	Label   string                 `json:"label"`
	Phase   string                 `json:"phase,omitempty"`
	Kind    engine.CallKind        `json:"kind,omitempty"`
	Direct  *engine.DirectSpecJSON `json:"direct,omitempty"`
	BaseSHA string                 `json:"base_sha,omitempty"`
}

type synthSettle struct {
	Type     string                `json:"type"`
	Time     string                `json:"time"`
	Key      string                `json:"key"`
	Path     string                `json:"path"`
	Attempt  int                   `json:"attempt"`
	Status   engine.Status         `json:"status"`
	RunRef   string                `json:"run_ref"`
	Value    json.RawMessage       `json:"value"`
	Report   string                `json:"report"`
	Error    string                `json:"error"`
	Worktree string                `json:"worktree,omitempty"`
	Verify   *engine.VerifyReceipt `json:"verify,omitempty"`
}

// synthShipRun is one fabricated integrated ship.star run under construction:
// the run directory it is written into, the checkout it was cut from and the
// artifacts it has accumulated so far.
type synthShipRun struct {
	t       *testing.T
	e       *cliEnv
	runDir  string
	pinHead string
	seq     int
	runs    int
	journal []string
	records []engine.ComposedTree
}

// stamp returns the next deterministic journal timestamp, so the fixture's
// dispatch and settle lines order the way a live run's do.
func (s *synthShipRun) stamp() string {
	s.seq++
	return fmt.Sprintf("2026-01-01T00:%02d:%02d.000000000Z", s.seq/60, s.seq%60)
}

// nextRunRef allocates the next herder run ID, in the shape herder mints.
func (s *synthShipRun) nextRunRef() string {
	s.runs++
	return fmt.Sprintf("stub-%04d", s.runs)
}

// appendLines marshals the given journal lines onto the run's journal.
func (s *synthShipRun) appendLines(lines ...any) {
	s.t.Helper()
	for _, ln := range lines {
		data, err := json.Marshal(ln)
		if err != nil {
			s.t.Fatal(err)
		}
		s.journal = append(s.journal, string(data))
	}
}

// writeHerderRun writes the herder state record a direct dispatch leaves: the
// managed worktree, the source repo it was cut from and its baseline commit,
// plus the terminal run state a post-run reverify and clean read.
func (s *synthShipRun) writeHerderRun(c synthCall, paths []string) {
	s.t.Helper()
	record := map[string]any{
		"id": c.runRef, "name": c.label, "repo": c.worktree, "executor": "vibe", "model": "v1",
		"request_id": "", "attempt": 1, "request_attempts": map[string]int{},
		"mode": "direct", "source_repo": s.e.repo, "worktree_managed": true,
		"baseline_commit": c.base, "authorized_paths": paths,
	}
	data, err := json.Marshal(record)
	if err != nil {
		s.t.Fatal(err)
	}
	dir := filepath.Join(s.e.herderDir, "runs", c.runRef)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		s.t.Fatal(err)
	}
	mustWrite(s.t, filepath.Join(dir, "meta.json"), data)
	mustWrite(s.t, filepath.Join(dir, "state"), []byte("finished"))
}

// direct writes one settled direct implement() call: a real linked worktree of
// the checkout cut from base holding the packet's content in one file, a
// snapshot of it so the receipt is content-bound, the journal's dispatch/settle
// pair and the herder state record the run it produced leaves behind.
func (s *synthShipRun) direct(spec synthPacketSpec, base string) synthCall {
	s.t.Helper()
	runRef := s.nextRunRef()
	wt := filepath.Join(s.e.herderDir, "worktrees", runRef)
	if err := os.MkdirAll(filepath.Dir(wt), 0o755); err != nil {
		s.t.Fatal(err)
	}
	git(s.t, s.e.repo, "worktree", "add", "--detach", wt, base)
	target := filepath.Join(wt, filepath.FromSlash(spec.file))
	if err := os.MkdirAll(filepath.Dir(target), 0o755); err != nil {
		s.t.Fatal(err)
	}
	writeFile(s.t, target, spec.content)
	files, err := checkout.LandChangedFiles(context.Background(), wt, base)
	if err != nil {
		s.t.Fatal(err)
	}
	tree, snap, err := checkout.Snapshot(context.Background(), checkout.LandPacket{
		ID: spec.label, Worktree: wt, BaseSHA: base, ChangedFiles: files})
	if err != nil {
		s.t.Fatal(err)
	}
	c := synthCall{label: spec.label, path: spec.path, key: synthCallKey(spec), runRef: runRef,
		worktree: wt, snap: snap, tree: tree, base: base, files: files, checks: []string{"true"}}
	s.writeHerderRun(c, spec.paths)
	s.appendLines(
		synthDispatch{Type: "dispatch", Time: s.stamp(), Key: c.key, Path: spec.path, Attempt: 1,
			Label: spec.label, Phase: spec.phase, Kind: engine.CallKindDirect,
			Direct: &engine.DirectSpecJSON{BaseSHA: base, Paths: spec.paths, Checks: c.checks}},
		synthSettle{Type: "settle", Time: s.stamp(), Key: c.key, Path: spec.path, Attempt: 1,
			Status: engine.StatusOK, RunRef: runRef, Worktree: wt,
			Verify: synthReceipt(tree, files, c.checks)},
	)
	return c
}

// synthCallKey is the sha256-hex call key one fixture packet journals under:
// ComposeKey hashes it, and the landing's journal cross-check compares it
// against the source's, so it has to be a distinct stable digest per call.
func synthCallKey(spec synthPacketSpec) string {
	return fmt.Sprintf("%x", sha256.Sum256([]byte(spec.phase+"/"+spec.path)))
}

// synthReceipt is the passing verify receipt a settled direct call carries: the
// checks the fixture ran, the changed files the worktree holds and the TreeOID
// binding that content.
func synthReceipt(tree string, files, checks []string) *engine.VerifyReceipt {
	zero := 0
	rows := make([]engine.CheckResult, 0, len(checks))
	for _, c := range checks {
		rows = append(rows, engine.CheckResult{Cmd: c, ExitCode: &zero, Passed: true})
	}
	return &engine.VerifyReceipt{Verdict: "pass", ScopeOK: true, Checks: rows,
		ChangedFiles: files, TreeOID: tree}
}

// agent writes one settled read-only review() call at a base-pinned worktree:
// the journal pair an integrated ship review and recheck leave. The landing
// reads no receipt from a review call, so the pair carries only the identity,
// phase and base every ship journal records.
func (s *synthShipRun) agent(label, phase, base string) {
	s.t.Helper()
	path := "main/" + phase + "/" + label
	key := fmt.Sprintf("%x", sha256.Sum256([]byte(path+"/"+label)))
	s.appendLines(
		synthDispatch{Type: "dispatch", Time: s.stamp(), Key: key, Path: path, Attempt: 1,
			Label: label, Phase: phase, BaseSHA: base},
		synthSettle{Type: "settle", Time: s.stamp(), Key: key, Path: path, Attempt: 1,
			Status: engine.StatusOK, RunRef: "stub-review-" + label},
	)
}

// compose writes one compose_tree() result: the sources composed onto base
// inside the object database, committed once deterministically with base as its
// only parent, packed from the pinned HEAD so `git gc --prune=now` cannot take
// the unreferenced composed commit, and recorded in the run's sidecar. The
// composition is the one the composer would have produced — same snapshots,
// same merge base, same commit message and key — so a landing's re-derivation
// checks it exactly as it checks a live run's.
func (s *synthShipRun) compose(path, base string, srcs []synthCall) engine.ComposedTree {
	s.t.Helper()
	ctx := context.Background()
	sources := make([]engine.ComposeSource, 0, len(srcs))
	cur := base
	for _, src := range srcs {
		sources = append(sources, src.source())
		merged, err := checkout.MergeOnto(ctx, s.e.repo, src.base, cur, src.snap)
		if err != nil {
			s.t.Fatalf("compose %s: merging %s onto %s: %v", path, src.label, shortSHA(cur), err)
		}
		cur = merged
	}
	key := engine.ComposeKey(path, base, sources)
	commit, err := checkout.CommitTreeDeterministic(ctx, s.e.repo, cur, []string{base},
		engine.ComposedCommitMessage(path, key))
	if err != nil {
		s.t.Fatal(err)
	}
	pack, err := checkout.PackCommitRange(ctx, s.e.repo, s.pinHead, commit)
	if err != nil {
		s.t.Fatal(err)
	}
	packPath, err := engine.ComposedPackPath(s.runDir, key)
	if err != nil {
		s.t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Dir(packPath), 0o700); err != nil {
		s.t.Fatal(err)
	}
	mustWrite(s.t, packPath, pack)
	rec := engine.ComposedTree{Key: key, Path: path, BaseSHA: base, CommitOID: commit, TreeOID: cur, Sources: sources}
	s.records = append(s.records, rec)
	return rec
}

// synthRunReceipt is the one field of a ship result's initial/final receipt the
// landing resolves a packet's verdict by: the herder run that produced it.
type synthRunReceipt struct {
	RunID string `json:"run_id"`
}

// synthResultPacket is one packet a finished integrated run's result.json
// records: its verdict, whether a fix round replaced its initial receipt and the
// run IDs the landing matches against the journal.
type synthResultPacket struct {
	ID             string          `json:"id"`
	Status         string          `json:"status"`
	Fixed          bool            `json:"fixed"`
	BlockReason    *string         `json:"block_reason"`
	InitialReceipt synthRunReceipt `json:"initial_receipt"`
	FinalReceipt   synthRunReceipt `json:"final_receipt"`
}

// synthComposition is the composed tree an integrated result.json names as the
// tree the batch landed on.
type synthComposition struct {
	Commit  string   `json:"commit"`
	Tree    string   `json:"tree"`
	Base    string   `json:"base"`
	Sources []string `json:"sources"`
}

// synthShipResult is the integrated ship.star output result.json: the packets'
// verdicts plus the ready and blocked lists and the composed tree.
type synthShipResult struct {
	Packets     []synthResultPacket `json:"packets"`
	Ready       []string            `json:"ready"`
	Blocked     []string            `json:"blocked"`
	ReviewScope string              `json:"review_scope"`
	Composition synthComposition    `json:"composition"`
}

// syntheticIntegratedShipRun builds the run directory a finished integrated
// ship.star run leaves behind — meta.json, journal.jsonl, compositions.json
// with its packs, result.json, args.json and the herder state run records —
// over real git worktrees, snapshots and deterministic composed commits in
// e.repo, without spawning a drover or herder process. It exists so the landing
// rules below exercise the REAL `drover land` against the same on-disk state a
// live ship run leaves; TestLandIntegratedShipEndToEnd and
// TestLandMultiFixSameComposedBase keep driving the real ship.star run, which is
// where the workflow's own execution belongs.
//
// findingPacket is the packet the integrated review's blocking finding is
// attributed to: "*" is a cross-packet finding and targets both composed
// packets, any packet id targets that one, and "" is a clean review that raises
// nothing so no fix round runs and the initial receipts stay final. Each targeted
// packet gets a fix round cut from the composed commit, and the passing fixes are
// recomposed into one tree — the recomposition the landing reads as the batch's
// composed base.
//
// Nothing here fakes a check the landing makes: each receipt's TreeOID is a
// snapshot of the packet's real worktree, each composition record's key
// reproduces through ComposeKey, each composed commit is the deterministic
// commit engine.ComposedCommitMessage names for its tree, base and sources, and
// each pack restores that commit after `git gc --prune=now`.
func syntheticIntegratedShipRun(t *testing.T, e *cliEnv, findingPacket string) (runID, runDir string) {
	t.Helper()
	runID = "20260101-000000-a2a2"
	runDir = runDirPath(e.stateDir, runID)
	if err := os.MkdirAll(runDir, 0o755); err != nil {
		t.Fatal(err)
	}
	pin, err := checkout.Read(context.Background(), e.repo)
	if err != nil {
		t.Fatal(err)
	}
	s := &synthShipRun{t: t, e: e, runDir: runDir, pinHead: pin.Head}

	impl := map[string]synthCall{
		"p1": s.direct(synthPacketSpec{label: "p1", path: "main/parallel0[0]/implement0", phase: "implement",
			file: "a/one.txt", content: "a\n", paths: []string{"a"}}, pin.Head),
		"p2": s.direct(synthPacketSpec{label: "p2", path: "main/parallel0[1]/implement0", phase: "implement",
			file: "b/two.txt", content: "b\n", paths: []string{"b"}}, pin.Head),
	}
	composed := s.compose("main/compose0", pin.Head, []synthCall{impl["p1"], impl["p2"]})
	s.agent("review-integrated-ra", "review", composed.CommitOID)
	s.agent("review-integrated-rb", "review", composed.CommitOID)

	fixSpecs := map[string]synthPacketSpec{
		"p1": {label: "fix-p1", path: "main/parallel2[0]/implement0", phase: "fix",
			file: "a/one.txt", content: "a-fixed\n", paths: []string{"a"}},
		"p2": {label: "fix-p2", path: "main/parallel2[1]/implement0", phase: "fix",
			file: "b/two.txt", content: "b-fixed\n", paths: []string{"b"}},
	}
	// findingPacket "" is the clean integrated review: no finding was raised, so
	// no fix round runs and both initial receipts stay the verdict's final ones.
	var targets []string
	switch findingPacket {
	case "":
	case "*":
		targets = []string{"p1", "p2"}
	default:
		targets = []string{findingPacket}
	}
	fixed := map[string]synthCall{}
	var fixes []synthCall
	for _, tgt := range targets {
		spec, ok := fixSpecs[tgt]
		if !ok {
			t.Fatalf("synthetic integrated ship run: no fix round for finding attribution %q", tgt)
		}
		fix := s.direct(spec, composed.CommitOID)
		fixed[tgt] = fix
		fixes = append(fixes, fix)
	}
	final := composed
	if len(fixes) > 0 {
		final = s.compose("main/compose1", composed.CommitOID, fixes)
		s.agent("recheck-integrated-ra", "recheck", final.CommitOID)
		s.agent("recheck-integrated-rb", "recheck", final.CommitOID)
	}
	writeSyntheticShipRun(t, s, pin, impl, fixed, final)
	return runID, runDir
}

// writeSyntheticShipRun writes the remaining artifacts of a fabricated
// integrated ship run: the journal, the composition sidecar, meta.json,
// args.json and the authoritative result.json the landing reads its verdicts
// from.
func writeSyntheticShipRun(t *testing.T, s *synthShipRun, pin checkout.Pin,
	impl, fixed map[string]synthCall, final engine.ComposedTree) {
	t.Helper()
	res := synthShipResult{Ready: []string{"p1", "p2"}, Blocked: []string{}, ReviewScope: "integrated",
		Composition: synthComposition{Commit: final.CommitOID, Tree: final.TreeOID, Base: final.BaseSHA}}
	for _, src := range final.Sources {
		res.Composition.Sources = append(res.Composition.Sources, src.HerderRunID)
	}
	for _, id := range []string{"p1", "p2"} {
		pkt := synthResultPacket{ID: id, Status: "ready",
			InitialReceipt: synthRunReceipt{RunID: impl[id].runRef},
			FinalReceipt:   synthRunReceipt{RunID: impl[id].runRef}}
		if fix, ok := fixed[id]; ok {
			pkt.Fixed, pkt.FinalReceipt.RunID = true, fix.runRef
		}
		res.Packets = append(res.Packets, pkt)
	}
	args := map[string]any{
		"packets": []map[string]any{
			{"id": "p1", "prompt": "A.", "model": "pm", "paths": []string{"a"}, "checks": []string{"true"}},
			{"id": "p2", "prompt": "B.", "model": "qm", "paths": []string{"b"}, "checks": []string{"true"}},
		},
		"review": map[string]any{"scope": "integrated", "contract": "Focus on correctness.",
			"members": []map[string]any{{"model": "ra"}, {"model": "rb"}}},
	}
	for name, v := range map[string]any{"result.json": res, "args.json": args} {
		data, err := json.Marshal(v)
		if err != nil {
			t.Fatal(err)
		}
		mustWrite(t, filepath.Join(s.runDir, name), data)
	}
	recs, err := json.MarshalIndent(s.records, "", "  ")
	if err != nil {
		t.Fatal(err)
	}
	mustWrite(t, filepath.Join(s.runDir, "compositions.json"), append(recs, '\n'))
	mustWrite(t, filepath.Join(s.runDir, "journal.jsonl"), []byte(strings.Join(s.journal, "\n")+"\n"))
	writeSyntheticShipMeta(t, s, pin)
}

// writeSyntheticShipMeta writes the finished run's meta.json: a v8 run pinned at
// the checkout it was cut from, whose recorded script is ship.star and whose
// status is the terminal "ok" a landing reads its verdicts under.
func writeSyntheticShipMeta(t *testing.T, s *synthShipRun, pin checkout.Pin) {
	t.Helper()
	m := &meta{Version: metaVersionComposed, RunID: filepath.Base(s.runDir), Repo: s.e.repo, Pin: pin,
		ScriptName: "ship.star", HerderBin: s.e.stubBin, HerderStateDir: s.e.herderDir,
		MaxCalls: 200, Cap: 8, Deadline: "1h0m0s", VerifyCap: 1, VerifyDeadline: "10m0s",
		Started: "2026-01-01T00:00:00Z", Status: "ok", Finished: "2026-01-01T00:01:00Z",
		Title: "ship: p1, p2"}
	if err := writeMeta(s.runDir, m); err != nil {
		t.Fatal(err)
	}
}

// TestLandIntegratedShipEndToEnd (PR D2b-2): an integrated ship run with one
// fix round lands WHOLE — the composed tree's every packet change, the fix
// applied on top — re-runs the union of every packet's checks in combinedVerify,
// records every packet in the composed chain landed, cleans the packet
// worktrees, and leaves nothing for a second land to do.
func TestLandIntegratedShipEndToEnd(t *testing.T) {
	t.Parallel()

	e := newCLIEnv(t, herdertest.Scenario{})
	runID, runDir := integratedShipRun(t, e, "fix-p2", "p2", true)
	// The landing's combinedVerify is what these markers prove: clear the ones
	// the packet verifies wrote, so only the landing's re-run is left.
	if err := os.Remove(markerLog(t, e)); err != nil && !os.IsNotExist(err) {
		t.Fatal(err)
	}
	recs, err := engine.ReadCompositions(runDir)
	if err != nil || len(recs) < 1 {
		t.Fatalf("ReadCompositions = %v (err %v), want the composed tree", recs, err)
	}

	stdout, stderr, code := e.run("land", runID, "--commit", "--clean")
	if code != 0 {
		t.Fatalf("land exit %d\nstdout: %s\nstderr: %s", code, stdout, stderr)
	}
	head := strings.TrimSpace(git(t, e.repo, "rev-parse", "HEAD"))
	// The landed tree carries the whole composed delta plus the fix.
	tree := git(t, e.repo, "ls-tree", "-r", "--name-only", "HEAD")
	for _, want := range []string{"a/one.txt", "b/two.txt"} {
		if !strings.Contains(tree, want) {
			t.Errorf("landed tree missing %s:\n%s", want, tree)
		}
	}
	if data, _ := os.ReadFile(filepath.Join(e.repo, "b", "two.txt")); string(data) != "b-fixed\n" {
		t.Errorf("b/two.txt = %q, want the fix content", data)
	}
	// combinedVerify re-ran BOTH packets' checks (the union) against the landed
	// commit, proven by the markers each check appended.
	markers := readMarkerLog(t, e)
	for _, want := range []string{"p1-" + head, "p2-" + head} {
		if !containsString(markers, want) {
			t.Errorf("combinedVerify markers = %v, missing %s (the union of p1 and p2 checks)", markers, want)
		}
	}
	// Every packet the composed chain carried is recorded landed.
	landed := map[string]bool{}
	for _, r := range readLandedFile(t, e, runID) {
		if r.Status == "landed" {
			landed[r.PacketID] = true
		}
	}
	for _, want := range []string{"p1", "p2", "fix-p2"} {
		if !landed[want] {
			t.Errorf("landed.json %+v missing %s", readLandedFile(t, e, runID), want)
		}
	}
	// --clean cleaned every worktree the landing carried: the selected fix and
	// the covered sources of its composed chain, proven by the herder clean
	// invocations the stub logged (not by the summary line alone).
	cleaned := map[string]bool{}
	for _, ent := range herdertest.ReadLog(t, e.herderDir) {
		if ent.Command() == "clean" && len(ent.Argv) > 0 {
			cleaned[ent.Argv[len(ent.Argv)-1]] = true
		}
	}
	wantCleaned := map[string]bool{}
	for _, r := range readLandedFile(t, e, runID) {
		wantCleaned[r.HerderRunID] = true
	}
	for ref := range wantCleaned {
		if !cleaned[ref] {
			t.Errorf("herder clean ran for %v, want every landed run %v to be cleaned", cleaned, wantCleaned)
		}
	}
	if !strings.Contains(stdout, "cleaned:") {
		t.Errorf("land stdout missing a cleaned line:\n%s", stdout)
	}
	// A second landing has nothing left to land.
	if _, stderr, code := e.run("land", runID); code != 1 || !strings.Contains(stderr, "no unlanded passing") {
		t.Fatalf("second land exit %d stderr %q, want the nothing-unlanded refusal", code, stderr)
	}
}

func containsString(list []string, want string) bool {
	for _, s := range list {
		if s == want {
			return true
		}
	}
	return false
}

// TestLandComposedBaseDrift (PR D2b-2): with the target advanced beyond the
// composed commit's root base, a composed-base landing lands as a real 3-way
// merge from that root base — never from the synthetic composed commit, which
// no target holds — and A --into new-branch --create-branch landing seeds the
// branch at the ROOT base, not the composed commit.
func TestLandComposedBaseDrift(t *testing.T) {
	t.Parallel()

	t.Run("3-way merge onto an advanced target from the root base", func(t *testing.T) {
		t.Parallel()
		e := newCLIEnv(t, herdertest.Scenario{})
		runID, _ := syntheticIntegratedShipRun(t, e, "p2")
		root := strings.TrimSpace(git(t, e.repo, "rev-parse", "HEAD"))
		// Advance the target with a DISJOINT file, so the landing is a real
		// 3-way merge from the root base: a merge base of the composed commit
		// would report every sibling change as a conflict.
		writeFile(t, filepath.Join(e.repo, "later.txt"), "later\n")
		git(t, e.repo, "add", "later.txt")
		git(t, e.repo, "-c", "user.email=t@e", "-c", "user.name=t", "commit", "-q", "-m", "drift")
		drifted := strings.TrimSpace(git(t, e.repo, "rev-parse", "HEAD"))

		stdout, stderr, code := e.run("land", runID, "--commit", "--json")
		if code != 0 {
			t.Fatalf("land exit %d\nstdout: %s\nstderr: %s", code, stdout, stderr)
		}
		var plan struct {
			Base  string   `json:"base"`
			Drift string   `json:"drift"`
			Mode  string   `json:"mode"`
			Heads []string `json:"commits"`
		}
		if err := json.Unmarshal([]byte(stdout), &plan); err != nil {
			t.Fatalf("land --json stdout %q: %v", stdout, err)
		}
		// The reported base is the ROOT base: a synthetic composed commit is not
		// a commit the target holds.
		if plan.Base != root {
			t.Errorf("reported base = %q, want the root base %s", plan.Base, root)
		}
		if plan.Drift != "fast-forward" {
			t.Errorf("reported drift = %q, want fast-forward (the root base is an ancestor of the target)", plan.Drift)
		}
		head := strings.TrimSpace(git(t, e.repo, "rev-parse", "HEAD"))
		if anc, err := checkout.IsAncestor(context.Background(), e.repo, drifted, head); err != nil || !anc {
			t.Errorf("landed commit %s does not descend from the drifted target %s (ancestor %v, err %v)", head, drifted, anc, err)
		}
		tree := git(t, e.repo, "ls-tree", "-r", "--name-only", "HEAD")
		for _, want := range []string{"a/one.txt", "b/two.txt", "later.txt"} {
			if !strings.Contains(tree, want) {
				t.Errorf("landed tree missing %s:\n%s", want, tree)
			}
		}
	})

	t.Run("--create-branch seeds at the root base", func(t *testing.T) {
		t.Parallel()
		e := newCLIEnv(t, herdertest.Scenario{})
		runID, runDir := syntheticIntegratedShipRun(t, e, "p2")
		root := strings.TrimSpace(git(t, e.repo, "rev-parse", "HEAD"))
		recs, err := engine.ReadCompositions(runDir)
		if err != nil || len(recs) == 0 {
			t.Fatalf("ReadCompositions = %v (err %v)", recs, err)
		}
		composed := recs[0].CommitOID

		stdout, stderr, code := e.run("land", runID, "--into", "new-branch", "--create-branch", "--commit")
		if code != 0 {
			t.Fatalf("land --into exit %d\nstdout: %s\nstderr: %s", code, stdout, stderr)
		}
		branch := strings.TrimSpace(git(t, e.repo, "rev-parse", "refs/heads/new-branch"))
		if anc, err := checkout.IsAncestor(context.Background(), e.repo, root, branch); err != nil || !anc {
			t.Errorf("new-branch %s does not descend from the root base %s (ancestor %v, err %v)", branch, root, anc, err)
		}
		// The synthetic composed commit is NOT what the branch was seeded at:
		// a target holding it as an ancestor could not be the real repository.
		if anc, err := checkout.IsAncestor(context.Background(), e.repo, composed, branch); err != nil || anc {
			t.Errorf("new-branch descends from the synthetic composed commit %s (ancestor %v, err %v); it was seeded at the composed commit instead of the root base",
				composed, anc, err)
		}
		tree := git(t, e.repo, "ls-tree", "-r", "--name-only", "refs/heads/new-branch")
		for _, want := range []string{"a/one.txt", "b/two.txt"} {
			if !strings.Contains(tree, want) {
				t.Errorf("new-branch tree missing %s:\n%s", want, tree)
			}
		}
		// The checked-out branch is untouched by an --into landing.
		if got := strings.TrimSpace(git(t, e.repo, "rev-parse", "HEAD")); got != root {
			t.Errorf("checked-out branch moved: %s, want %s", got, root)
		}
	})
}

// TestLandMultiFixSameComposedBase (PR D2b-2): two fixes cut from the SAME
// composed commit land as one composed group — both fixes compose onto the
// composed tree, then the group merges onto the target with the root base as
// the merge base — and a --commit landing records one commit for the whole
// group.
func TestLandMultiFixSameComposedBase(t *testing.T) {
	t.Parallel()

	e := newCLIEnv(t, herdertest.Scenario{})
	// A screen-level finding attributed to "*" targets BOTH packets, so both
	// fixes are cut from the composed commit.
	runID, runDir := integratedShipRun(t, e, "*", "*", false)
	recs, err := engine.ReadCompositions(runDir)
	if err != nil || len(recs) < 2 {
		t.Fatalf("ReadCompositions = %v (err %v), want the composed tree and its recomposition", recs, err)
	}
	// The recomposition is the record composed ON the initial composed commit.
	// Identifying it by base (not by source count, which the initial
	// composition also reaches) and comparing its sources' herder runs against
	// the journal's two fix calls proves BOTH fixes were recomposed together.
	states, err := engine.ReadState(runDir)
	if err != nil {
		t.Fatal(err)
	}
	fixRuns := map[string]bool{}
	for _, cs := range states {
		if cs.Kind == engine.CallKindDirect && strings.HasPrefix(cs.Label, "fix-") {
			fixRuns[cs.RunRef] = true
		}
	}
	if len(fixRuns) != 2 {
		t.Fatalf("journal fix calls = %v, want both fix rounds", fixRuns)
	}
	initial := recs[0].CommitOID
	foundCombined := false
	for _, rec := range recs {
		if rec.BaseSHA != initial {
			continue
		}
		got := map[string]bool{}
		for _, src := range rec.Sources {
			got[src.HerderRunID] = true
		}
		if len(got) == len(fixRuns) {
			all := true
			for runRef := range fixRuns {
				if !got[runRef] {
					all = false
					break
				}
			}
			if all {
				foundCombined = true
				break
			}
		}
	}
	if !foundCombined {
		t.Errorf("no single recomposition record on %s combines both fix runs %v", initial, fixRuns)
	}
	stdout, stderr, code := e.run("land", runID, "--commit", "--json")
	if code != 0 {
		t.Fatalf("land --commit exit %d\nstdout: %s\nstderr: %s", code, stdout, stderr)
	}
	var plan struct {
		Packets []string `json:"packets"`
		Commits []string `json:"commits"`
	}
	if err := json.Unmarshal([]byte(stdout), &plan); err != nil {
		t.Fatalf("land --json stdout %q: %v", stdout, err)
	}
	// Both packets land under ONE commit: a group sharing one composed base
	// lands as a single landing commit, not one per packet. commits stays
	// 1:1 positional with packets, so both entries name that one commit.
	if len(plan.Commits) != 2 || plan.Commits[0] != plan.Commits[1] {
		t.Errorf("commits = %v, want the same landing commit once per packet", plan.Commits)
	}
	if subject := git(t, e.repo, "log", "--format=%s", "-1"); !strings.Contains(subject, "composed 2 packets") {
		t.Errorf("group commit subject = %q, want the composed-group message", subject)
	}
	tree := git(t, e.repo, "ls-tree", "-r", "--name-only", "HEAD")
	for _, want := range []string{"a/one.txt", "b/two.txt"} {
		if !strings.Contains(tree, want) {
			t.Errorf("landed tree missing %s:\n%s", want, tree)
		}
	}
	// BOTH fixes recomposed into the one landing commit: a fix round that lost
	// either side would leave that file at its pre-fix content.
	for rel, want := range map[string]string{"a/one.txt": "a-fixed\n", "b/two.txt": "b-fixed\n"} {
		if data, _ := os.ReadFile(filepath.Join(e.repo, rel)); string(data) != want {
			t.Errorf("%s = %q, want the recomposed fix content %q", rel, data, want)
		}
	}
	// Both fix packets and both originals are recorded landed.
	landed := map[string]bool{}
	for _, r := range readLandedFile(t, e, runID) {
		if r.Status == "landed" {
			landed[r.PacketID] = true
		}
	}
	for _, want := range []string{"p1", "p2", "fix-p1", "fix-p2"} {
		if !landed[want] {
			t.Errorf("landed.json %+v missing %s", readLandedFile(t, e, runID), want)
		}
	}
}

// TestLandComposedBaseAfterGC (PR D2b-2): `git gc --prune=now` takes the
// unreferenced composed commits, so the landing restores them from the run's own
// packs, verifies each is exactly the deterministic commit its record names, and
// composes from it.
func TestLandComposedBaseAfterGC(t *testing.T) {
	t.Parallel()

	e := newCLIEnv(t, herdertest.Scenario{})
	runID, runDir := syntheticIntegratedShipRun(t, e, "p2")
	recs, err := engine.ReadCompositions(runDir)
	if err != nil || len(recs) == 0 {
		t.Fatalf("ReadCompositions = %v (err %v)", recs, err)
	}
	for _, rec := range recs {
		gcPrunesSnapshot(t, e.repo, rec.CommitOID)
	}
	if _, stderr, code := e.run("land", runID, "--commit"); code != 0 {
		t.Fatalf("land after gc exit %d\n%s", code, stderr)
	}
	tree := git(t, e.repo, "ls-tree", "-r", "--name-only", "HEAD")
	for _, want := range []string{"a/one.txt", "b/two.txt"} {
		if !strings.Contains(tree, want) {
			t.Errorf("landed tree after gc missing %s:\n%s", want, tree)
		}
	}
}

// TestLandFromDirtyComposedBase (PR D2b-2 / PR #7): a --from-dirty run whose
// packets compose and whose downstream packet is cut from the composed commit
// lands its full delta onto the dirty checkout without touching .git/index.
func TestLandFromDirtyComposedBase(t *testing.T) {
	t.Parallel()

	e := newCLIEnv(t, herdertest.Scenario{})
	makeDirty(t, e)
	indexBefore := readIndexBytesT(t, e.repo)
	changedA := []string{"a/one.txt"}
	changedB := []string{"b/two.txt"}
	changedDown := []string{"later.txt"}
	e.scenario = herdertest.WriteScenario(t, t.TempDir(), herdertest.Scenario{Rules: []herdertest.Rule{
		{Cmd: "dispatch", Match: map[string]string{"executor": "vibe"}, Limit: 1,
			CreateRun: true, SetState: "finished",
			WorktreeEdits: []herdertest.FileEdit{{Path: "a/one.txt", Content: "a\n"}}},
		{Cmd: "dispatch", Match: map[string]string{"executor": "codex"}, Limit: 1,
			CreateRun: true, SetState: "finished",
			WorktreeEdits: []herdertest.FileEdit{{Path: "b/two.txt", Content: "b\n"}}},
		{Cmd: "dispatch", CreateRun: true, SetState: "finished",
			WorktreeEdits: []herdertest.FileEdit{{Path: "later.txt", Content: "downstream\n"}}},
		{Cmd: "wait", SetState: "finished", SetReport: stubReport},
		{Cmd: "verify", Limit: 1, ChangedFiles: &changedA},
		{Cmd: "verify", Limit: 1, ChangedFiles: &changedB},
		{Cmd: "verify", ChangedFiles: &changedDown},
	}})
	script := e.writeScript("dirtydag.star", `def main():
    a = implement("add a", model="m1", paths=["a"], checks=["test -f a/one.txt"], label="p1")
    b = implement("add b", model="m2", paths=["b"], checks=["test -f b/two.txt"], label="p2")
    c = compose_tree([a, b])
    d = implement("add downstream", model="m1", paths=["later.txt"], checks=["test -f later.txt"], label="p3", base=c["commit"])
    return {"compose": c, "down": d}
`)
	_, stderr, code := e.run("run", script, "--repo", e.repo,
		"--route", "m1=vibe:v1", "--route", "m2=codex:c1", "--from-dirty")
	if code != 0 {
		t.Fatalf("run exit %d\nstderr: %s", code, stderr)
	}
	runID := runIDFrom(t, stderr)
	if _, stderr, code := e.run("land", runID); code != 0 {
		t.Fatalf("land exit %d\n%s", code, stderr)
	}
	// The whole composed delta plus the downstream packet is on disk.
	for _, rel := range []string{"a/one.txt", "b/two.txt", "later.txt"} {
		if _, err := os.Stat(filepath.Join(e.repo, rel)); err != nil {
			t.Errorf("landed checkout missing %s: %v", rel, err)
		}
	}
	if data, _ := os.ReadFile(filepath.Join(e.repo, "later.txt")); string(data) != "downstream\n" {
		t.Errorf("later.txt = %q, want the downstream packet content", data)
	}
	if after := readIndexBytesT(t, e.repo); after != indexBefore {
		t.Error("the dirty composed landing rewrote .git/index")
	}
}

// TestLandComposedBaseTamperedSidecarFailsClosed (PR D2b-2): every record a
// landing reads is re-derived from the run's journal, so a sidecar that dropped
// a check, whose key no longer reproduces, or that substituted another commit
// refuses the whole landing before anything touches the repository.
func TestLandComposedBaseTamperedSidecarFailsClosed(t *testing.T) {
	t.Parallel()

	// rewriteSidecar applies fn to the run's composition records and writes the
	// sidecar back, returning the records it wrote.
	rewriteSidecar := func(t *testing.T, runDir string, fn func(recs []engine.ComposedTree) []engine.ComposedTree) {
		t.Helper()
		recs, err := engine.ReadCompositions(runDir)
		if err != nil || len(recs) == 0 {
			t.Fatalf("ReadCompositions = %v (err %v)", recs, err)
		}
		data, err := json.MarshalIndent(fn(recs), "", "  ")
		if err != nil {
			t.Fatal(err)
		}
		mustWrite(t, filepath.Join(runDir, "compositions.json"), append(data, '\n'))
	}
	refuse := func(t *testing.T, e *cliEnv, runID string, want ...string) string {
		t.Helper()
		head := strings.TrimSpace(git(t, e.repo, "rev-parse", "HEAD"))
		_, stderr, code := e.run("land", runID, "--commit")
		if code == 0 {
			t.Fatalf("land accepted a tampered sidecar:\n%s", stderr)
		}
		if len(want) > 0 {
			matched := false
			for _, w := range want {
				matched = matched || strings.Contains(stderr, w)
			}
			if !matched {
				t.Errorf("land stderr = %q, want one of %v", stderr, want)
			}
		}
		if got := strings.TrimSpace(git(t, e.repo, "rev-parse", "HEAD")); got != head {
			t.Errorf("refused land moved HEAD from %s to %s", head, got)
		}
		if recs := readLandedFile(t, e, runID); len(recs) != 0 {
			t.Errorf("refused land recorded %d landed packet(s), want none", len(recs))
		}
		return stderr
	}

	t.Run("dropped check from a source", func(t *testing.T) {
		t.Parallel()
		e := newCLIEnv(t, herdertest.Scenario{})
		runID, runDir := syntheticIntegratedShipRun(t, e, "p2")
		// Drop a check from a source's list while keeping its key: the key still
		// reproduces (it hashes call_key, attempt and tree_oid only), so only
		// the journal cross-check can catch the missing check — which is
		// exactly what keeps the landing's combinedVerify from skipping it.
		rewriteSidecar(t, runDir, func(recs []engine.ComposedTree) []engine.ComposedTree {
			for i := range recs {
				for j := range recs[i].Sources {
					recs[i].Sources[j].Checks = recs[i].Sources[j].Checks[:0]
				}
			}
			return recs
		})
		refuse(t, e, runID, "names checks", "refusing")
	})

	t.Run("key no longer reproduces", func(t *testing.T) {
		t.Parallel()
		e := newCLIEnv(t, herdertest.Scenario{})
		runID, runDir := syntheticIntegratedShipRun(t, e, "p2")
		// Swap a source's call KEY, which is what the composition key hashes: the
		// record's own key no longer reproduces from its own fields, so the
		// self-identity check refuses it before any journal lookup.
		rewriteSidecar(t, runDir, func(recs []engine.ComposedTree) []engine.ComposedTree {
			recs[0].Sources[0].CallKey = strings.Repeat("b", 64)
			return recs
		})
		refuse(t, e, runID, "does not reproduce from its path, base and sources")
	})

	t.Run("source names an unknown herder run", func(t *testing.T) {
		t.Parallel()
		e := newCLIEnv(t, herdertest.Scenario{})
		runID, runDir := syntheticIntegratedShipRun(t, e, "p2")
		rewriteSidecar(t, runDir, func(recs []engine.ComposedTree) []engine.ComposedTree {
			recs[0].Sources[0].HerderRunID = "someone-elses-run"
			return recs
		})
		refuse(t, e, runID, "which no journaled direct call produced")
	})

	t.Run("substituted tree", func(t *testing.T) {
		t.Parallel()
		e := newCLIEnv(t, herdertest.Scenario{})
		runID, runDir := syntheticIntegratedShipRun(t, e, "p2")
		// Keep every field the composition key hashes but swap the record's tree
		// for the repository's HEAD tree: the commit no longer reproduces from
		// the record's tree, parent and message, so the deterministic-identity
		// check refuses it before anything is unpacked.
		headTree := strings.TrimSpace(git(t, e.repo, "rev-parse", "HEAD^{tree}"))
		rewriteSidecar(t, runDir, func(recs []engine.ComposedTree) []engine.ComposedTree {
			recs[0].TreeOID = headTree
			return recs
		})
		refuse(t, e, runID, "deterministic composed commit")
	})

	t.Run("substituted commit", func(t *testing.T) {
		t.Parallel()
		e := newCLIEnv(t, herdertest.Scenario{})
		runID, runDir := syntheticIntegratedShipRun(t, e, "p2")
		// Point the composed commit the packet was cut from at an unrelated
		// commit: the record naming the real base is gone, and a v8+ packet base
		// that no record names can only be a composed commit, so the landing
		// refuses instead of reading it as an ordinary base.
		writeFile(t, filepath.Join(e.repo, "other.txt"), "other\n")
		git(t, e.repo, "add", "other.txt")
		git(t, e.repo, "-c", "user.email=t@e", "-c", "user.name=t", "commit", "-q", "-m", "other")
		other := strings.TrimSpace(git(t, e.repo, "rev-parse", "HEAD"))
		rewriteSidecar(t, runDir, func(recs []engine.ComposedTree) []engine.ComposedTree {
			recs[0].CommitOID = other
			return recs
		})
		refuse(t, e, runID, "references composed commit", "which is missing from compositions.json")
	})

	t.Run("corrupt sidecar", func(t *testing.T) {
		t.Parallel()
		e := newCLIEnv(t, herdertest.Scenario{})
		runID, runDir := syntheticIntegratedShipRun(t, e, "p2")
		mustWrite(t, filepath.Join(runDir, "compositions.json"), []byte("{not json"))
		refuse(t, e, runID, "compositions.json")
	})
}

// TestLandExplicitComposedDuplicateCoverageRefuses (PR D2b-2): an explicit
// --packet selection naming both a composed-base packet and a packet its
// composed chain already carries refuses, naming the packet to omit, instead of
// applying the same changes twice.
func TestLandExplicitComposedDuplicateCoverageRefuses(t *testing.T) {
	t.Parallel()

	e := newCLIEnv(t, herdertest.Scenario{})
	runID, _ := syntheticIntegratedShipRun(t, e, "p2")
	_, stderr, code := e.run("land", runID, "--packet", "p1", "--packet", "fix-p2")
	if code == 0 {
		t.Fatal("land accepted a duplicated composed coverage")
	}
	if !strings.Contains(stderr, "already includes packet p1") && !strings.Contains(stderr, "already includes packet p2") {
		t.Errorf("land stderr = %q, want the duplicate-coverage refusal naming the packet to omit", stderr)
	}
}

// TestLandBlockedIntegratedShipRefusesAutoLand (PR D2b-2): an integrated ship
// review that left a packet blocked refuses the automatic landing even when a
// sibling landed ready — a base=composed fix carries its siblings' changes, so
// landing the ready one would materialize the blocked one's changes too.
func TestLandBlockedIntegratedShipRefusesAutoLand(t *testing.T) {
	t.Parallel()

	e := newCLIEnv(t, herdertest.Scenario{})
	runID, runDir := syntheticIntegratedShipRun(t, e, "p2")
	// Rewrite the authoritative result.json so p2 is blocked while p1 is ready.
	result := filepath.Join(runDir, "result.json")
	data := mustRead(t, result)
	var doc map[string]any
	if err := json.Unmarshal(data, &doc); err != nil {
		t.Fatal(err)
	}
	doc["blocked"] = []string{"p2"}
	doc["ready"] = []string{"p1"}
	packets, _ := doc["packets"].([]any)
	for _, raw := range packets {
		p, _ := raw.(map[string]any)
		if p["id"] == "p2" {
			p["status"] = "blocked"
		}
	}
	out, err := json.Marshal(doc)
	if err != nil {
		t.Fatal(err)
	}
	mustWrite(t, result, out)

	head := strings.TrimSpace(git(t, e.repo, "rev-parse", "HEAD"))
	_, stderr, code := e.run("land", runID, "--commit")
	if code == 0 {
		t.Fatal("land accepted an integrated run with a blocked packet")
	}
	if !strings.Contains(stderr, "blocked by integrated ship review") {
		t.Errorf("land stderr = %q, want the integrated blocked refusal", stderr)
	}
	if got := strings.TrimSpace(git(t, e.repo, "rev-parse", "HEAD")); got != head {
		t.Errorf("refused land moved HEAD from %s to %s", head, got)
	}
}

// readIndexBytesT reads the checkout's index bytes, so a landing can be proven
// to have left .git/index byte-for-byte untouched.
func readIndexBytesT(t *testing.T, repo string) string {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(repo, ".git", "index"))
	if err != nil {
		t.Fatalf("reading .git/index: %v", err)
	}
	return string(data)
}

// TestResolveLandBaseFallsBackToRootBase (C1/C11): with a selection whose
// packets' ROOT bases are incomparable and an --into branch that already
// exists, resolveLandBase falls back to the first packet's root base — the real
// repository commit at the bottom of its composition chain — never its
// synthetic composed base, which no target holds.
func TestResolveLandBaseFallsBackToRootBase(t *testing.T) {
	t.Parallel()

	e := newCLIEnv(t, herdertest.Scenario{})
	root := strings.TrimSpace(git(t, e.repo, "rev-parse", "HEAD"))
	// An orphan commit is incomparable with `root`, so neither is an ancestor
	// of the other and the shared-base preference cannot fire.
	git(t, e.repo, "checkout", "-q", "--orphan", "other")
	writeFile(t, filepath.Join(e.repo, "other.txt"), "other\n")
	git(t, e.repo, "add", "other.txt")
	git(t, e.repo, "-c", "user.email=t@e", "-c", "user.name=t", "commit", "-q", "-m", "orphan")
	other := strings.TrimSpace(git(t, e.repo, "rev-parse", "HEAD"))
	git(t, e.repo, "checkout", "-q", "master")
	// A composed base is a real commit the target never holds: it must never be
	// the base a landing reports or seeds a branch at.
	writeFile(t, filepath.Join(e.repo, "composed.txt"), "composed\n")
	git(t, e.repo, "add", "composed.txt")
	git(t, e.repo, "-c", "user.email=t@e", "-c", "user.name=t", "commit", "-q", "-m", "composed")
	composed := strings.TrimSpace(git(t, e.repo, "rev-parse", "HEAD"))
	git(t, e.repo, "checkout", "-q", "master")
	git(t, e.repo, "reset", "-q", "--hard", root)

	todo := []landPacket{
		{id: "fix-p1", baseSHA: composed, rootBase: root},
		{id: "p2", baseSHA: other, rootBase: other},
	}
	got, err := resolveLandBase(context.Background(), e.repo, todo, "master", true)
	if err != nil {
		t.Fatalf("resolveLandBase: %v", err)
	}
	if got != root {
		t.Errorf("resolved base = %q, want the root base %q (not the synthetic composed base %q)", got, root, composed)
	}
}

// testComposeDAG builds the composition DAG a journal cross-check reads: the
// run's journal index and metadata, with no sidecar on disk, since these tests
// hand the record and the source to journalSource directly.
func testComposeDAG(m *meta, states ...engine.CallState) *composeDAG {
	return &composeDAG{composed: compositionIndex{}, runs: newJournalRunIndex(states), m: m,
		chains: map[string]*composedChain{}}
}

// TestComposeDAGJournalSourceCrossCheck (C5/C17): every field a landing acts on
// is re-derived from the journaled call, so a sidecar source that names another
// call's key, a failed call, an unverified receipt, or a base the record does
// not carry refuses the composition instead of landing a forged one.
func TestComposeDAGJournalSourceCrossCheck(t *testing.T) {
	t.Parallel()

	const (
		callKey  = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
		otherKey = "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
		treeOID  = "1111111111111111111111111111111111111111"
		baseSHA  = "2222222222222222222222222222222222222222"
		otherSHA = "3333333333333333333333333333333333333333"
	)
	callState := func() engine.CallState {
		return engine.CallState{Key: callKey, Path: "main/implement0", Label: "p1", Attempt: 1,
			Kind: engine.CallKindDirect, Status: engine.StatusOK, RunRef: "run-a", Worktree: "/wt/a",
			Verify: &engine.VerifyReceipt{Verdict: "pass", ScopeOK: true, TreeOID: treeOID,
				ChangedFiles: []string{"a.txt"}, Checks: []engine.CheckResult{{Cmd: "true"}}},
			Direct: &engine.DirectSpecJSON{BaseSHA: baseSHA}}
	}
	record := func(base string) engine.ComposedTree {
		return engine.ComposedTree{Path: "main/compose0", BaseSHA: base,
			CommitOID: otherSHA, TreeOID: otherSHA}
	}
	source := func(base string) engine.ComposeSource {
		return engine.ComposeSource{CallPath: "main/implement0", CallKey: callKey, Attempt: 1,
			HerderRunID: "run-a", BaseSHA: base, Worktree: "/wt/a", TreeOID: treeOID,
			ChangedFiles: []string{"a.txt"}, Checks: []string{"true"}}
	}
	// The untampered triple resolves: the record, the call and the source agree
	// on every field the landing reads.
	dag := testComposeDAG(&meta{}, callState())
	if _, err := dag.journalSource(record(baseSHA), 0, source(baseSHA)); err != nil {
		t.Fatalf("journalSource refused the agreeing source: %v", err)
	}
	for _, tc := range []struct {
		name   string
		tamper func(*engine.CallState, *engine.ComposedTree, *engine.ComposeSource)
		want   string
	}{
		{"substituted call key", func(_ *engine.CallState, _ *engine.ComposedTree, s *engine.ComposeSource) {
			s.CallKey = otherKey
		}, "names call key"},
		{"failed call", func(cs *engine.CallState, _ *engine.ComposedTree, _ *engine.ComposeSource) {
			cs.Status = engine.StatusFailed
		}, `want "ok"`},
		{"unverified call", func(cs *engine.CallState, _ *engine.ComposedTree, _ *engine.ComposeSource) {
			cs.Verify = nil
		}, "not a passing in-scope tree"},
		{"out of scope verdict", func(cs *engine.CallState, _ *engine.ComposedTree, _ *engine.ComposeSource) {
			cs.Verify.ScopeOK = false
		}, "not a passing in-scope tree"},
		{"base outside the record", func(_ *engine.CallState, _ *engine.ComposedTree, s *engine.ComposeSource) {
			s.BaseSHA = otherSHA
		}, "was composed on base"},
		{"call cut from another base", func(cs *engine.CallState, _ *engine.ComposedTree, _ *engine.ComposeSource) {
			cs.Direct.BaseSHA = otherSHA
			cs.Verify.ChangedFiles = []string{"a.txt"}
		}, "was cut from"},
		{"substituted call path", func(_ *engine.CallState, _ *engine.ComposedTree, s *engine.ComposeSource) {
			s.CallPath = "main/implement9"
		}, "names call path"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cs, src := callState(), source(baseSHA)
			rec := record(baseSHA)
			tc.tamper(&cs, &rec, &src)
			d := testComposeDAG(&meta{}, cs)
			_, err := d.journalSource(rec, 0, src)
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Errorf("journalSource err = %v, want it to contain %q", err, tc.want)
			}
		})
	}
}

// TestLandIntegratedShipWithoutVerdictFailsClosed (C2/C9/C14): an integrated
// ship run whose authoritative result.json is gone (or whose meta.json never
// reached "ok") must refuse auto-land even though a composed-base fix head
// would otherwise be landable and would supersede its sources. Without the
// verdict there is no record of which packets the batch cleared, so the
// landing passes no gate at all rather than landing on journal evidence alone.
func TestLandIntegratedShipWithoutVerdictFailsClosed(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		name string
		// spoil makes the run's verdict unavailable.
		spoil func(t *testing.T, runDir string)
	}{
		{"missing result.json", func(t *testing.T, runDir string) {
			if err := os.Remove(filepath.Join(runDir, "result.json")); err != nil {
				t.Fatal(err)
			}
		}},
		{"non-ok meta status", func(t *testing.T, runDir string) {
			m, err := readMeta(runDir)
			if err != nil {
				t.Fatal(err)
			}
			m.Status = "running"
			if err := writeMeta(runDir, m); err != nil {
				t.Fatal(err)
			}
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			e := newCLIEnv(t, herdertest.Scenario{})
			runID, runDir := syntheticIntegratedShipRun(t, e, "p2")
			tc.spoil(t, runDir)
			head := strings.TrimSpace(git(t, e.repo, "rev-parse", "HEAD"))
			_, stderr, code := e.run("land", runID, "--commit")
			if code == 0 {
				t.Fatal("land auto-landed a composed ship batch with no usable review verdict")
			}
			if !strings.Contains(stderr, "ship review results are unavailable; pass --packet explicitly to land") {
				t.Errorf("land stderr = %q, want the unavailable-review-results refusal", stderr)
			}
			if got := strings.TrimSpace(git(t, e.repo, "rev-parse", "HEAD")); got != head {
				t.Errorf("refused land moved HEAD from %s to %s", head, got)
			}
			if recs := readLandedFile(t, e, runID); len(recs) != 0 {
				t.Errorf("refused land recorded %d landed packet(s), want none", len(recs))
			}
		})
	}
}

// integratedShipRunWithFailedSibling drives a real ship.star integrated run
// whose THIRD packet's implement settles failed while the other two pass and
// the integrated review is clean: ship.star excludes the failed packet from the
// composition, so the composed batch holds only p1 and p2.
func integratedShipRunWithFailedSibling(t *testing.T) (*cliEnv, string, string) {
	t.Helper()
	changedA, changedB := []string{"a/one.txt"}, []string{"b/two.txt"}
	changedC := []string{"c/three.txt"}
	sc := herdertest.Scenario{Rules: []herdertest.Rule{
		{Cmd: "dispatch", Match: map[string]string{"executor": "vibe"}, Limit: 1,
			CreateRun: true, SetState: "finished", ChangedFiles: &changedA,
			WorktreeEdits: []herdertest.FileEdit{{Path: "a/one.txt", Content: "a\n"}}},
		{Cmd: "dispatch", Match: map[string]string{"executor": "codex"}, Limit: 1,
			CreateRun: true, SetState: "finished", ChangedFiles: &changedB,
			WorktreeEdits: []herdertest.FileEdit{{Path: "b/two.txt", Content: "b\n"}}},
		// p3's implement dispatches first among the claude rules and settles
		// failed, so ship.star records it implement_failed and excludes it.
		// Its worktree still holds a change of its own, so a post-run
		// reverify can certify it.
		{Cmd: "dispatch", Match: map[string]string{"executor": "claude"}, Limit: 1,
			CreateRun: true, SetState: "failed", ChangedFiles: &changedC,
			WorktreeEdits: []herdertest.FileEdit{{Path: "c/three.txt", Content: "c\n"}}},
		{Cmd: "dispatch", Match: map[string]string{"executor": "claude"},
			CreateRun: true, SetState: "finished", SetReport: approveJSON()},
	}}
	e := newCLIEnv(t, sc)
	args := map[string]any{
		"packets": []map[string]any{
			{"id": "p1", "prompt": "A.", "model": "pm", "paths": []string{"a"}, "checks": []string{"true"}},
			{"id": "p2", "prompt": "B.", "model": "qm", "paths": []string{"b"}, "checks": []string{"true"}},
			{"id": "p3", "prompt": "C.", "model": "sm", "paths": []string{"c"}, "checks": []string{"true"}},
		},
		"review": map[string]any{
			"scope":   "integrated",
			"members": []map[string]any{{"model": "ra"}, {"model": "rb"}},
		},
	}
	data, err := json.Marshal(args)
	if err != nil {
		t.Fatal(err)
	}
	argsPath := filepath.Join(t.TempDir(), "args.json")
	mustWrite(t, argsPath, data)
	_, stderr, code := e.run("run", "ship", "--repo", e.repo, "--args", argsPath,
		"--route", "pm=vibe:v1", "--route", "qm=codex:c1", "--route", "sm=claude:s1",
		"--route", "ra=claude:a1", "--route", "rb=claude:b1")
	if code == 0 {
		t.Fatalf("ship run exit 0, want exit 3 for the implement_failed packet\n%s", stderr)
	}
	runID := runIDFrom(t, stderr)
	return e, runID, runDirPath(e.stateDir, runID)
}

// approveJSON is the schema-valid integrated review reply with no findings.
func approveJSON() string {
	return "Review.\n\n```json\n" + `{"verdict":"approve","findings":[]}` + "\n```\n"
}

// TestLandIntegratedShipLandsReadySiblingsWithFailedPacket (C2/C12): a packet
// whose implement settled failed never joined the composed batch (ship.star
// excludes it, and its call is unlandable anyway), so it must not block the
// ready siblings from auto-landing. Landing the ready batch leaves the failed
// packet out of landed.json.
func TestLandIntegratedShipLandsReadySiblingsWithFailedPacket(t *testing.T) {
	t.Parallel()

	e, runID, runDir := integratedShipRunWithFailedSibling(t)
	var result struct {
		Ready   []string `json:"ready"`
		Blocked []string `json:"blocked"`
	}
	if err := json.Unmarshal(mustRead(t, filepath.Join(runDir, "result.json")), &result); err != nil {
		t.Fatal(err)
	}
	if strings.Join(result.Ready, ",") != "p1,p2" || strings.Join(result.Blocked, ",") != "p3" {
		t.Fatalf("result ready %v blocked %v, want ready p1,p2 and blocked p3", result.Ready, result.Blocked)
	}
	if _, stderr, code := e.run("land", runID, "--commit"); code != 0 {
		t.Fatalf("land exit %d, want the two ready siblings to auto-land\n%s", code, stderr)
	}
	tree := git(t, e.repo, "ls-tree", "-r", "--name-only", "HEAD")
	for _, want := range []string{"a/one.txt", "b/two.txt"} {
		if !strings.Contains(tree, want) {
			t.Errorf("landed tree missing %s:\n%s", want, tree)
		}
	}
	landed := map[string]bool{}
	for _, r := range readLandedFile(t, e, runID) {
		landed[r.PacketID] = true
	}
	for _, want := range []string{"p1", "p2"} {
		if !landed[want] {
			t.Errorf("landed.json %+v missing %s", readLandedFile(t, e, runID), want)
		}
	}
	if landed["p3"] {
		t.Errorf("landed.json %+v records the implement_failed packet p3", readLandedFile(t, e, runID))
	}
}

// TestLandReverifiedExcludedSiblingKeepsBatchLanding (C1): ship.star excluded
// p3 from the composed batch (block_reason "implement_failed"), and the operator
// then re-verified p3's worktree, which makes that call look landable. The
// exclusion is the verdict's block_reason, not the call's current
// landability, so the ready batch still auto-lands — while p3, which no review
// ever cleared, is never auto-landed and needs an explicit --packet.
func TestLandReverifiedExcludedSiblingKeepsBatchLanding(t *testing.T) {
	t.Parallel()

	e, runID, runDir := integratedShipRunWithFailedSibling(t)
	if _, stderr, code := e.run("reverify", runID, "--packet", "p3"); code != 0 {
		t.Fatalf("reverify exit %d, want p3's worktree to certify\n%s", code, stderr)
	}
	if recs, err := readReverify(runDir); err != nil || len(recs) != 1 {
		t.Fatalf("reverify.json = %v (err %v), want the p3 receipt", recs, err)
	}

	if _, stderr, code := e.run("land", runID, "--commit"); code != 0 {
		t.Fatalf("land exit %d, want the two ready siblings to auto-land\n%s", code, stderr)
	}
	landed := map[string]bool{}
	for _, r := range readLandedFile(t, e, runID) {
		landed[r.PacketID] = true
	}
	for _, want := range []string{"p1", "p2"} {
		if !landed[want] {
			t.Errorf("landed.json %+v missing the ready sibling %s", readLandedFile(t, e, runID), want)
		}
	}
	if landed["p3"] {
		t.Errorf("landed.json %+v auto-landed the reverified excluded packet p3", readLandedFile(t, e, runID))
	}
	if _, err := os.Stat(filepath.Join(e.repo, "c", "three.txt")); err == nil {
		t.Error("the reverified excluded packet's change reached the landed tree")
	}
}

// repoWithoutComposition drives a real ship.star run with review.scope
// "integrated" whose two implement() calls settle passing but whose
// compose_tree() cannot resolve them (their verify replies carry no
// authoritative changed_files, so no receipt mints a TreeOID). The workflow
// errors before any composition is persisted, so the run has NO result.json and
// NO compositions.json while its journal still holds two passing direct calls.
func repoWithoutComposition(t *testing.T) (*cliEnv, string, string) {
	t.Helper()
	sc := herdertest.Scenario{Rules: []herdertest.Rule{
		{Cmd: "dispatch", Match: map[string]string{"executor": "vibe"}, Limit: 1,
			CreateRun: true, SetState: "finished",
			WorktreeEdits: []herdertest.FileEdit{{Path: "a/one.txt", Content: "a\n"}}},
		{Cmd: "dispatch", Match: map[string]string{"executor": "codex"}, Limit: 1,
			CreateRun: true, SetState: "finished",
			WorktreeEdits: []herdertest.FileEdit{{Path: "b/two.txt", Content: "b\n"}}},
	}}
	e := newCLIEnv(t, sc)
	_, stderr, code := runIntegratedShipTwoPackets(t, e)
	if code == 0 {
		t.Fatalf("ship run exit 0, want the composition failure\n%s", stderr)
	}
	runID := runIDFrom(t, stderr)
	return e, runID, runDirPath(e.stateDir, runID)
}

// TestLandIntegratedScopeWithoutCompositionRefusesAutoLand (C3): an integrated
// run that stopped after its implement() calls settled ok and before
// compose_tree() persisted its first record has neither a composition nor a
// result.json. The run's own declared review.scope decides: those packets were
// queued for an integrated review that never ran, so auto-select must refuse
// instead of landing implementations no reviewer ever saw.
func TestLandIntegratedScopeWithoutCompositionRefusesAutoLand(t *testing.T) {
	t.Parallel()

	e, runID, runDir := repoWithoutComposition(t)
	states, err := engine.ReadState(runDir)
	if err != nil {
		t.Fatalf("ReadState: %v", err)
	}
	var passing int
	for _, cs := range states {
		if cs.Kind == engine.CallKindDirect && cs.Status == engine.StatusOK {
			passing++
		}
	}
	if passing != 2 {
		t.Fatalf("journal holds %d passing direct call(s), want the two implementations", passing)
	}
	for _, absent := range []string{"result.json", "compositions.json"} {
		if _, err := os.Stat(filepath.Join(runDir, absent)); err == nil {
			t.Fatalf("%s exists; the fixture must stop before the composition and the verdict", absent)
		}
	}
	if m, err := readMeta(runDir); err != nil || m.Status != "error" {
		t.Fatalf("meta.json status = %q (err %v), want the error finish", m.Status, err)
	}
	if got, err := argsIntegratedScope(runDir, false); err != nil || !got {
		t.Fatalf("argsIntegratedScope = %v (err %v), want the declared integrated scope", got, err)
	}

	head := strings.TrimSpace(git(t, e.repo, "rev-parse", "HEAD"))
	_, stderr, code := e.run("land", runID, "--commit")
	if code == 0 {
		t.Fatal("land auto-landed an integrated run that never ran its review")
	}
	if !strings.Contains(stderr, "ship review results are unavailable; pass --packet explicitly to land") {
		t.Errorf("land stderr = %q, want the unavailable-review-results refusal", stderr)
	}
	if got := strings.TrimSpace(git(t, e.repo, "rev-parse", "HEAD")); got != head {
		t.Errorf("refused land moved HEAD from %s to %s", head, got)
	}
}

// runIntegratedShipTwoPackets writes a two-packet integrated ship manifest to
// args.json and runs ship.star over e with it, returning its stderr and exit
// code. The run's scenario must already be written into e.scenario.
func runIntegratedShipTwoPackets(t *testing.T, e *cliEnv) (stdout, stderr string, code int) {
	t.Helper()
	args := map[string]any{
		"packets": []map[string]any{
			{"id": "p1", "prompt": "A.", "model": "pm", "paths": []string{"a"}, "checks": []string{"true"}},
			{"id": "p2", "prompt": "B.", "model": "qm", "paths": []string{"b"}, "checks": []string{"true"}},
		},
		"review": map[string]any{
			"scope":   "integrated",
			"members": []map[string]any{{"model": "ra"}, {"model": "rb"}},
		},
	}
	data, err := json.Marshal(args)
	if err != nil {
		t.Fatal(err)
	}
	argsPath := filepath.Join(t.TempDir(), "args.json")
	mustWrite(t, argsPath, data)
	return e.run("run", "ship", "--repo", e.repo, "--args", argsPath,
		"--route", "pm=vibe:v1", "--route", "qm=codex:c1",
		"--route", "ra=claude:a1", "--route", "rb=claude:b1")
}

// TestLandIntegratedShipLandsVerdictReceiptAfterRouteRestore (C4): a resume
// whose --route changed and was then restored replays the original route's
// settled receipt, whose settle time is OLDER than the alternate route's key at
// the SAME call path. The verdict names the original receipt as the packet's
// final receipt, so the ready batch is resolved against the journal's complete
// per-key state: the packet lands from that exact receipt instead of being
// silently dropped out of the batch by the headline-per-path view.
func TestLandIntegratedShipLandsVerdictReceiptAfterRouteRestore(t *testing.T) {
	t.Parallel()

	e := newCLIEnv(t, herdertest.Scenario{})
	runID, runDir := syntheticIntegratedShipRun(t, e, "")
	states, err := engine.ReadState(runDir)
	if err != nil {
		t.Fatal(err)
	}
	var p1 engine.CallState
	for _, cs := range states {
		if cs.Kind == engine.CallKindDirect && cs.Label == "p1" {
			p1 = cs
		}
	}
	if p1.Path == "" || p1.Key == "" || p1.RunRef == "" {
		t.Fatalf("no journaled p1 direct call: %+v", p1)
	}
	base := strings.TrimSpace(git(t, e.repo, "rev-parse", "HEAD"))
	// The alternate route's key at the SAME path, settled AFTER the verdict's
	// receipt: exactly what a --route round-trip replay leaves in the journal.
	wtAlt := appendSyntheticCall(t, e, runDir, "p1-alt", p1.Path, p1.Key+"-alt", "p1-alt-run",
		"2030-01-01T00:00:00Z", base, "alt.txt", "alt\n")

	stdout, stderr, code := e.run("land", runID, "--commit", "--json")
	if code != 0 {
		t.Fatalf("land --commit exit %d\nstdout: %s\nstderr: %s", code, stdout, stderr)
	}
	var plan struct {
		Packets []string `json:"packets"`
	}
	if err := json.Unmarshal([]byte(stdout), &plan); err != nil {
		t.Fatalf("land --json stdout %q: %v", stdout, err)
	}
	if !containsString(plan.Packets, "p1") {
		t.Errorf("landed packets = %v, want p1 resolved from its verdict receipt", plan.Packets)
	}
	if !containsString(plan.Packets, "p2") {
		t.Errorf("landed packets = %v, want the batch's p2", plan.Packets)
	}
	// p1 landed from its OWN receipt: the alternate-route call's change is not
	// in the landed tree, and its worktree was never the landed source.
	if _, err := os.Stat(filepath.Join(e.repo, "alt.txt")); err == nil {
		t.Error("the alternate-route call's change reached the landed tree; p1 landed from the latest settle instead of the verdict's receipt")
	}
	_ = wtAlt
}

// TestLandIntegratedShipIgnoresObsoleteFix (C15): on a resumed integrated ship
// run, an earlier attempt's passing fix cut from the composed commit is still
// in the journal and its composed base is still in compositions.json, but the
// finished result.json names a DIFFERENT receipt as the packet's final receipt.
// Auto-select must consider only the receipts the verdict names, so the
// obsolete head is neither landed nor allowed to supersede the ready batch.
func TestLandIntegratedShipIgnoresObsoleteFix(t *testing.T) {
	t.Parallel()

	e := newCLIEnv(t, herdertest.Scenario{})
	runID, runDir := syntheticIntegratedShipRun(t, e, "p2")
	recs, err := engine.ReadCompositions(runDir)
	if err != nil || len(recs) < 2 {
		t.Fatalf("ReadCompositions = %v (err %v), want the composed tree and its recomposition", recs, err)
	}
	// The pre-resume attempt's passing fix: cut from the composed commit, holding
	// a change the finished verdict never cleared.
	appendSyntheticPacket(t, e, runDir, "fix-p2-obsolete", recs[0].CommitOID, "b/two.txt", "b-obsolete\n")

	if _, stderr, code := e.run("land", runID, "--commit"); code != 0 {
		t.Fatalf("land exit %d, want the current ready receipts to auto-land\n%s", code, stderr)
	}
	// The current fix's content landed, never the obsolete attempt's.
	if data, _ := os.ReadFile(filepath.Join(e.repo, "b", "two.txt")); string(data) != "b-fixed\n" {
		t.Errorf("b/two.txt = %q, want the current fix's content", data)
	}
	landed := map[string]bool{}
	for _, r := range readLandedFile(t, e, runID) {
		landed[r.PacketID] = true
	}
	if landed["fix-p2-obsolete"] {
		t.Errorf("landed.json %+v records the obsolete pre-resume fix", readLandedFile(t, e, runID))
	}
	for _, want := range []string{"p1", "p2", "fix-p2"} {
		if !landed[want] {
			t.Errorf("landed.json %+v missing %s", readLandedFile(t, e, runID), want)
		}
	}
}

// TestLandNonContiguousComposedGroup (C3/C10/C21): an explicit --packet order
// that interleaves a plain packet between two fixes cut from the SAME composed
// commit still lands as ONE composed group. Grouping them by composed base keeps
// one landing commit and applies the shared composed base's sibling changes
// once: a contiguous-only grouping would merge the same base onto the target
// twice.
func TestLandNonContiguousComposedGroup(t *testing.T) {
	t.Parallel()

	e := newCLIEnv(t, herdertest.Scenario{})
	// A screen-level finding attributed to "*" targets BOTH packets, so both
	// fixes are cut from the same composed commit.
	runID, runDir := syntheticIntegratedShipRun(t, e, "*")
	recs, err := engine.ReadCompositions(runDir)
	if err != nil || len(recs) < 2 {
		t.Fatalf("ReadCompositions = %v (err %v), want the composed tree and its recomposition", recs, err)
	}
	// A third, PLAIN packet on the run's own base: it makes the two fixes'
	// composed group non-contiguous in the explicit order below.
	appendSyntheticPacket(t, e, runDir, "plain", strings.TrimSpace(git(t, e.repo, "rev-parse", "HEAD")), "plain.txt", "plain\n")

	// The explicit order interleaves: fix-p1 (composed base), plain (run base),
	// fix-p2 (composed base).
	stdout, stderr, code := e.run("land", runID, "--commit", "--json",
		"--packet", "fix-p1", "--packet", "plain", "--packet", "fix-p2")
	if code != 0 {
		t.Fatalf("land exit %d\nstdout: %s\nstderr: %s", code, stdout, stderr)
	}
	var plan struct {
		Packets []string `json:"packets"`
		Commits []string `json:"commits"`
	}
	if err := json.Unmarshal([]byte(stdout), &plan); err != nil {
		t.Fatalf("land --json stdout %q: %v", stdout, err)
	}
	if strings.Join(plan.Packets, ",") != "fix-p1,plain,fix-p2" {
		t.Fatalf("packets = %v, want the interleaved order to be preserved", plan.Packets)
	}
	// The two fixes land under ONE composed group commit; the plain packet has
	// its own, so the fixes' commits match each other and differ from plain's.
	if plan.Commits[0] != plan.Commits[2] {
		t.Errorf("commits = %v, want the two fixes on one composed group commit", plan.Commits)
	}
	if plan.Commits[1] == plan.Commits[0] {
		t.Errorf("commits = %v, want the plain packet's own commit", plan.Commits)
	}
	treeNames := git(t, e.repo, "ls-tree", "-r", "--name-only", "HEAD")
	for _, want := range []string{"a/one.txt", "b/two.txt", "plain.txt"} {
		if !strings.Contains(treeNames, want) {
			t.Errorf("landed tree missing %s:\n%s", want, treeNames)
		}
	}
	if data, _ := os.ReadFile(filepath.Join(e.repo, "a", "one.txt")); string(data) != "a-fixed\n" {
		t.Errorf("a/one.txt = %q, want fix-p1's content", data)
	}
	if data, _ := os.ReadFile(filepath.Join(e.repo, "b", "two.txt")); string(data) != "b-fixed\n" {
		t.Errorf("b/two.txt = %q, want fix-p2's content", data)
	}
}

// TestLandChainedCompositionMissingIntermediateRefuses (C16): a chained
// composition H -> C1 -> C2 whose intermediate record C1 was deleted from
// compositions.json would silently land C2's sources without C1's. The chain
// walk stops at a commit that is not the run's own base, so the missing
// intermediate record fails closed instead of composing from a partial chain.
func TestLandChainedCompositionMissingIntermediateRefuses(t *testing.T) {
	t.Parallel()

	e := newCLIEnv(t, herdertest.Scenario{})
	changedA, changedB := []string{"a/one.txt"}, []string{"b/two.txt"}
	changedD, changedE := []string{"later.txt"}, []string{"last.txt"}
	e.scenario = herdertest.WriteScenario(t, t.TempDir(), herdertest.Scenario{Rules: []herdertest.Rule{
		{Cmd: "dispatch", Match: map[string]string{"executor": "vibe"}, Limit: 1,
			CreateRun: true, SetState: "finished",
			WorktreeEdits: []herdertest.FileEdit{{Path: "a/one.txt", Content: "a\n"}}},
		{Cmd: "dispatch", Match: map[string]string{"executor": "codex"}, Limit: 1,
			CreateRun: true, SetState: "finished",
			WorktreeEdits: []herdertest.FileEdit{{Path: "b/two.txt", Content: "b\n"}}},
		{Cmd: "dispatch", Match: map[string]string{"executor": "claude"}, Limit: 1,
			CreateRun: true, SetState: "finished",
			WorktreeEdits: []herdertest.FileEdit{{Path: "later.txt", Content: "downstream\n"}}},
		{Cmd: "dispatch", Match: map[string]string{"executor": "vibe"},
			CreateRun: true, SetState: "finished",
			WorktreeEdits: []herdertest.FileEdit{{Path: "last.txt", Content: "last\n"}}},
		{Cmd: "verify", Limit: 1, ChangedFiles: &changedA},
		{Cmd: "verify", Limit: 1, ChangedFiles: &changedB},
		{Cmd: "verify", Limit: 1, ChangedFiles: &changedD},
		{Cmd: "verify", ChangedFiles: &changedE},
	}})
	script := e.writeScript("chained.star", `def main():
    a = implement("add a", model="m1", paths=["a"], checks=["true"], label="p1")
    b = implement("add b", model="m2", paths=["b"], checks=["true"], label="p2")
    c1 = compose_tree([a, b])
    d = implement("add later", model="m3", paths=["later.txt"], checks=["true"], label="p3", base=c1["commit"])
    c2 = compose_tree([d])
    e = implement("add last", model="m1", paths=["last.txt"], checks=["true"], label="p4", base=c2["commit"])
    return {"c1": c1, "c2": c2, "e": e}
`)
	_, runStderr, code := e.run("run", script, "--repo", e.repo,
		"--route", "m1=vibe:v1", "--route", "m2=codex:c1", "--route", "m3=claude:c3")
	if code != 0 {
		t.Fatalf("run exit %d\nstderr: %s", code, runStderr)
	}
	runID := runIDFrom(t, runStderr)
	runDir := runDirPath(e.stateDir, runID)
	recs, err := engine.ReadCompositions(runDir)
	if err != nil || len(recs) != 2 {
		t.Fatalf("ReadCompositions = %v (err %v), want the chained composition pair", recs, err)
	}
	// Keep only the outer record C2, whose base_sha names C1: p4's composed
	// base is recorded but its chain's root is not the run's own base.
	kept := []engine.ComposedTree{}
	for _, rec := range recs {
		if rec.BaseSHA == recs[0].BaseSHA {
			continue
		}
		kept = append(kept, rec)
	}
	if len(kept) != 1 {
		t.Skipf("composition records are not chained as expected: %+v", recs)
	}
	data, err := json.MarshalIndent(kept, "", "  ")
	if err != nil {
		t.Fatal(err)
	}
	mustWrite(t, filepath.Join(runDir, "compositions.json"), append(data, '\n'))

	_, stderr, code := e.run("land", runID, "--commit")
	if code == 0 {
		t.Fatal("land accepted a composition chain with its intermediate record deleted")
	}
	if !strings.Contains(stderr, "missing intermediate composition record") {
		t.Errorf("land stderr = %q, want the missing-intermediate-record refusal", stderr)
	}
}

// TestLandCombinedVerifyPreservesDeclaredCheckOrder (C5): a covered source's
// journaled checks are re-run by combinedVerify in the order the run declared
// them, never alphabetically. The two checks are ordered so the alphabetically
// first one requires the marker its declared predecessor creates: re-sorting the
// list makes the landing's combined verification fail, while the declared order
// passes.
func TestLandCombinedVerifyPreservesDeclaredCheckOrder(t *testing.T) {
	t.Parallel()

	e := newCLIEnv(t, herdertest.Scenario{})
	// Both checks keep their artifacts outside the repository so no check
	// mutates the deliverable. "test -f ..." sorts before "touch ...", so the
	// sorted order runs the dependent check first and fails.
	dir := t.TempDir()
	first := "touch " + dir + "/z_first"
	second := "test -f " + dir + "/z_first && touch " + dir + "/a_second"
	if sorted := slices.Sorted(slices.Values([]string{first, second})); sorted[0] == first {
		t.Fatalf("fixture order is already sorted (%q before %q)", first, second)
	}
	changedA, changedDown := []string{"a/one.txt"}, []string{"later.txt"}
	e.scenario = herdertest.WriteScenario(t, t.TempDir(), herdertest.Scenario{Rules: []herdertest.Rule{
		{Cmd: "dispatch", Match: map[string]string{"executor": "vibe"}, Limit: 1,
			CreateRun: true, SetState: "finished",
			WorktreeEdits: []herdertest.FileEdit{{Path: "a/one.txt", Content: "a\n"}}},
		{Cmd: "dispatch", Match: map[string]string{"executor": "codex"}, Limit: 1,
			CreateRun: true, SetState: "finished",
			WorktreeEdits: []herdertest.FileEdit{{Path: "later.txt", Content: "downstream\n"}}},
		{Cmd: "verify", Limit: 1, ChangedFiles: &changedA},
		{Cmd: "verify", ChangedFiles: &changedDown},
	}})
	script := e.writeScript("checkorder.star", `def main():
    a = implement("add a", model="m1", paths=["a"], checks=["`+first+`", "`+second+`"], label="p1")
    c = compose_tree([a])
    d = implement("add downstream", model="m2", paths=["later.txt"], checks=["test -f later.txt"], label="p2", base=c["commit"])
    return {"compose": c, "down": d}
`)
	_, stderr, code := e.run("run", script, "--repo", e.repo,
		"--route", "m1=vibe:v1", "--route", "m2=codex:c1")
	if code != 0 {
		t.Fatalf("run exit %d\nstderr: %s", code, stderr)
	}
	runID := runIDFrom(t, stderr)
	runDir := runDirPath(e.stateDir, runID)
	states, err := engine.ReadState(runDir)
	if err != nil {
		t.Fatal(err)
	}
	var ordered []string
	for _, cs := range states {
		if cs.Kind == engine.CallKindDirect && cs.Label == "p1" {
			ordered = journalChecks(cs)
		}
	}
	if len(ordered) != 2 || ordered[0] != first || ordered[1] != second {
		t.Fatalf("journalChecks = %v, want the declared order [%q %q]", ordered, first, second)
	}
	// Clear the markers the implement verify wrote, so only the landing's own
	// combined verification can recreate them.
	if err := os.RemoveAll(dir); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	if _, stderr, code := e.run("land", runID, "--commit"); code != 0 {
		t.Fatalf("land exit %d, want combinedVerify to re-run the covered source's checks in declared order\n%s", code, stderr)
	}
	if _, err := os.Stat(filepath.Join(dir, "a_second")); err != nil {
		t.Errorf("combinedVerify did not run the covered source's checks in declared order: %v", err)
	}
	if data, _ := os.ReadFile(filepath.Join(e.repo, "a", "one.txt")); string(data) != "a\n" {
		t.Errorf("a/one.txt = %q, want the covered source's content", data)
	}
}

// TestLandIntegratedShipRestoredRouteGateAndArgsContainment (C1/C4):
// integratedShipGate resolves InitialRunID/FinalRunID against all direct
// CallStates so a --route restore shadowing p1 in headlineDirect still blocks
// auto-land, and missing or symlinked args.json fails closed on v8 verdict-less
// ship runs.
func TestLandIntegratedShipRestoredRouteGateAndArgsContainment(t *testing.T) {
	t.Parallel()

	e := newCLIEnv(t, herdertest.Scenario{})
	runID, runDir := syntheticIntegratedShipRun(t, e, "")
	states, err := engine.ReadState(runDir)
	if err != nil {
		t.Fatal(err)
	}
	var p1 engine.CallState
	for _, cs := range states {
		if cs.Kind == engine.CallKindDirect && cs.Label == "p1" {
			p1 = cs
		}
	}
	base := strings.TrimSpace(git(t, e.repo, "rev-parse", "HEAD"))
	// Add a later-settled alternate key at p1's path so headlineDirect drops p1.
	appendSyntheticCall(t, e, runDir, "p1-alt", p1.Path, p1.Key+"-alt", "p1-alt-run",
		"2030-01-01T00:00:00Z", base, "alt.txt", "alt\n")

	// Mark p1 blocked in result.json; integratedShipGate must still see p1's
	// original receipt (not shadowed by p1-alt) and refuse auto-land.
	resPath := filepath.Join(runDir, "result.json")
	raw, err := os.ReadFile(resPath)
	if err != nil {
		t.Fatal(err)
	}
	var res map[string]any
	if err := json.Unmarshal(raw, &res); err != nil {
		t.Fatal(err)
	}
	pkts := res["packets"].([]any)
	pkts[0].(map[string]any)["status"] = "blocked"
	pkts[0].(map[string]any)["block_reason"] = "blocking_findings"
	res["ready"] = []string{}
	res["blocked"] = []string{"p1", "p2"}
	patched, _ := json.Marshal(res)
	mustWrite(t, resPath, patched)

	if _, stderr, code := e.run("land", runID, "--dry-run"); code == 0 || !strings.Contains(stderr, "blocked by integrated ship review") {
		t.Fatalf("blocked restored-route packet exit %d stderr=%q, want blocked by integrated ship review", code, stderr)
	}

	// Now verify missing and symlinked args.json both fail closed on a v8
	// verdict-less ship run (C4).
	if err := os.Remove(resPath); err != nil {
		t.Fatal(err)
	}
	// Clear compositions.json too so args.json is the sole witness.
	_ = os.Remove(filepath.Join(runDir, "compositions.json"))
	argsFile := filepath.Join(runDir, "args.json")
	if err := os.Remove(argsFile); err != nil {
		t.Fatal(err)
	}
	if _, stderr, code := e.run("land", runID, "--dry-run"); code == 0 || !strings.Contains(stderr, "ship review results are unavailable") {
		t.Fatalf("missing args.json exit %d stderr=%q, want ship review results are unavailable", code, stderr)
	}
	outside := filepath.Join(t.TempDir(), "fake-args.json")
	mustWrite(t, outside, []byte(`{"review":{"scope":"per_packet"}}`))
	if err := os.Symlink(outside, argsFile); err != nil {
		t.Fatal(err)
	}
	if _, stderr, code := e.run("land", runID, "--dry-run"); code == 0 || !strings.Contains(stderr, "not a regular file") {
		t.Fatalf("symlinked args.json exit %d stderr=%q, want not a regular file", code, stderr)
	}
}
