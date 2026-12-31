package workflows

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"os"
	"strings"
	"sync"
	"testing"

	"github.com/Shaance/drover/internal/engine"
)

// shipComposeFake is the integrated-scope executor: directFake plus the
// engine's composition callbacks, so a ship run with review.scope
// "integrated" composes real (fake-backed) trees and records every
// compose_tree() call the script made.
type shipComposeFake struct {
	*directFake
	cmpMu    sync.Mutex
	composes []shipComposeCall
	ensures  []string
}

type shipComposeCall struct {
	Key, Path, BaseSHA string
	Sources            []engine.ComposeSource
}

func (f *shipComposeFake) Compose(_ context.Context, key, path, baseSHA string, sources []engine.ComposeSource) (string, string, []byte, error) {
	f.cmpMu.Lock()
	defer f.cmpMu.Unlock()
	f.composes = append(f.composes, shipComposeCall{key, path, baseSHA, sources})
	return shipFakeCommit(path), shipFakeTree(path), []byte("PACK " + path), nil
}

func (f *shipComposeFake) EnsureComposed(_ context.Context, rec engine.ComposedTree, packPath string) error {
	f.cmpMu.Lock()
	f.ensures = append(f.ensures, rec.CommitOID)
	f.cmpMu.Unlock()
	if _, err := os.Stat(packPath); err != nil {
		return err
	}
	if rec.CommitOID != shipFakeCommit(rec.Path) || rec.TreeOID != shipFakeTree(rec.Path) {
		return os.ErrInvalid
	}
	return nil
}

// shipFakeCommit and shipFakeTree are the deterministic commit/tree a
// composition of one call-tree path produces (40-char hex, the shape
// implement(base=...) accepts).
func shipFakeCommit(path string) string {
	sum := sha256.Sum256([]byte("compose:" + path))
	return hex.EncodeToString(sum[:])[:40]
}

func shipFakeTree(path string) string {
	sum := sha256.Sum256([]byte("tree:" + path))
	return hex.EncodeToString(sum[:])[:40]
}

// integratedRun runs ship.star with the composition surface wired: a
// shipComposeFake stands in for the git layer so compose_tree() and base=
// work without a repository.
type integratedRun struct {
	*directRun
	integrated *shipComposeFake
}

// newIntegratedRun builds a ship run with the composition surface wired, so a
// script may call compose_tree() and pass base=.
func newIntegratedRun(t *testing.T, argsJSON string, outcomes map[string]engine.DirectOutcome, reports map[string]string, statuses map[string]engine.Status) *integratedRun {
	t.Helper()
	h := newDirectRun(t, "ship.star", argsJSON, outcomes, reports, statuses)
	fake := &shipComposeFake{directFake: h.fake}
	h.cfg.Exec = fake
	h.cfg.Compose = fake.Compose
	h.cfg.EnsureComposed = fake.EnsureComposed
	return &integratedRun{directRun: h, integrated: fake}
}

// resume reruns the same run directory with a fresh executor, keeping the
// composition surface wired and recording the compositions the replay made.
func (h *integratedRun) resume() json.RawMessage {
	h.t.Helper()
	fake := &shipComposeFake{directFake: &directFake{outcomes: h.integrated.outcomes, reports: h.integrated.reports, statuses: h.integrated.statuses}}
	h.cfg.Exec = fake
	h.cfg.Compose = fake.Compose
	h.cfg.EnsureComposed = fake.EnsureComposed
	h.integrated = fake
	h.directRun.fake = fake.directFake
	return h.run()
}

// shipOkTree is shipOk plus the content binding compose_tree() requires: a
// verified TreeOID and a recorded worktree.
func shipOkTree(run, wt, tree string, files ...string) engine.DirectOutcome {
	return engine.DirectOK("", run, wt, engine.VerifyReceipt{
		Verdict: "pass", ScopeOK: true, ChangedFiles: files, TreeOID: tree,
		Checks: []engine.CheckResult{{Cmd: "make " + tree, ExitCode: intp(0), Passed: true}},
	})
}

// integratedFinding is a review finding carrying the packet attribution the
// integrated schema requires: a packet id, or "*" for a cross-packet finding.
func integratedFinding(id, packet, severity string, blocking bool, location, summary string) map[string]any {
	f := finding(id, severity, blocking, location, summary)
	f["packet"] = packet
	return f
}

// integratedArgs is a two-packet ship manifest under review.scope
// "integrated": two reviewers, one optional fix round, and an artifact dir.
func integratedArgs(scope string) string {
	return `{
		"default_model": "opus",
		"packets": [
			{"id": "p1", "prompt": "A.", "paths": ["a"], "checks": ["make a"]},
			{"id": "p2", "prompt": "B.", "paths": ["b"], "checks": ["make b"]}
		],
		"review": {"scope": "` + scope + `", "members": [{"model": "astra", "role": "Skeptic"}, {"model": "neon", "role": "Advisor"}],
			"contract": "Focus on correctness.", "artifact_dir": "review-out"}
	}`
}

// integratedOutcomes is the passing two-packet implement stage: each packet
// carries a verified TreeOID so compose_tree() may resolve it from the journal.
func integratedOutcomes() map[string]engine.DirectOutcome {
	return map[string]engine.DirectOutcome{
		"p1":     shipOkTree("run-p1", "/wt/p1", "tree-p1", "a/x.go"),
		"p2":     shipOkTree("run-p2", "/wt/p2", "tree-p2", "b/y.go"),
		"fix-p1": shipOkTree("run-fix-p1", "/wt/p1-fix", "tree-fix-p1", "a/x.go"),
		"fix-p2": shipOkTree("run-fix-p2", "/wt/p2-fix", "tree-fix-p2", "b/y.go"),
	}
}

// integratedResult decodes the standard ship result plus the two integrated
// fields (review_scope and the composition the batch landed on).
type integratedResult struct {
	shipResult
	ReviewScope string `json:"review_scope"`
	Composition *struct {
		Commit  string   `json:"commit"`
		Tree    string   `json:"tree"`
		Base    string   `json:"base"`
		Sources []string `json:"sources"`
	} `json:"composition"`
}

func decodeIntegrated(t *testing.T, result json.RawMessage) integratedResult {
	t.Helper()
	var out integratedResult
	if err := json.Unmarshal(result, &out); err != nil {
		t.Fatalf("result %s: %v", result, err)
	}
	return out
}

// reviewSchemaPackets returns the packet enum and required list of a review
// call's schema, so a test can assert the attribution surface without
// pasting the whole schema literal.
func reviewSchemaPackets(t *testing.T, raw json.RawMessage) (enum, required []string) {
	t.Helper()
	var doc struct {
		Properties struct {
			Findings struct {
				Items struct {
					Properties struct {
						Packet struct {
							Enum []string `json:"enum"`
						} `json:"packet"`
					} `json:"properties"`
					Required []string `json:"required"`
				} `json:"items"`
			} `json:"findings"`
		} `json:"properties"`
	}
	if err := json.Unmarshal(raw, &doc); err != nil {
		t.Fatalf("schema %s: %v", raw, err)
	}
	return doc.Properties.Findings.Items.Properties.Packet.Enum, doc.Properties.Findings.Items.Required
}

// TestShipIntegratedScopeValidation: review.scope accepts only "per_packet"
// (the default) and "integrated" — every other value fails _validate() before
// any dispatch and fails the pure validate() preflight hook the same way.
func TestShipIntegratedScopeValidation(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		name, scope string
	}{
		{"empty string", `""`},
		{"unknown scope", `"whole"`},
		{"non-string", `5`},
		{"boolean", `true`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			argsJSON := strings.Replace(integratedArgs("integrated"), `"scope": "integrated"`, `"scope": `+tc.scope, 1)
			h := newIntegratedRun(t, argsJSON, nil, nil, nil)
			err := h.runErr()
			if err == nil || !strings.Contains(err.Error(), `review.scope must be "per_packet" or "integrated"`) {
				t.Fatalf("err = %v, want the review.scope refusal", err)
			}
			if n := h.fake.numCalls(); n != 0 {
				t.Errorf("invalid scope dispatched %d calls, want 0", n)
			}
			// The same args fail drover's pure validate() preflight hook.
			if sum := engine.Check(h.cfg, "ship.star", h.code, moduleSourceMap(t), json.RawMessage(argsJSON)); sum.OK ||
				!strings.Contains(sum.Error, `review.scope must be "per_packet" or "integrated"`) {
				t.Errorf("validate() summary = %+v, want the scope refusal", sum)
			}
		})
	}
	// validate() still passes (and names the integrated scope) for the valid value.
	h := newIntegratedRun(t, integratedArgs("integrated"), nil, nil, nil)
	sum := engine.Check(h.cfg, "ship.star", h.code, moduleSourceMap(t), json.RawMessage(integratedArgs("integrated")))
	if !sum.OK || !strings.Contains(sum.Summary, "integrated review") {
		t.Errorf("validate() summary = %+v, want ok naming the integrated review", sum)
	}
}

// TestShipIntegratedCleanApproval: a clean integrated review composes the
// passing packets ONCE, dispatches ONE review per member (never n *
// len(members)) pinned to the composed commit, and lands every packet ready
// with the standard result shape plus review_scope and composition.
func TestShipIntegratedCleanApproval(t *testing.T) {
	t.Parallel()

	reports := map[string]string{
		"review-integrated-astra": shipReviewReport("approve",
			integratedFinding("F1", "p1", "P2", false, "a/x.go:10", "Unclear naming")),
		"review-integrated-neon": shipReviewReport("approve"),
	}
	h := newIntegratedRun(t, integratedArgs("integrated"), integratedOutcomes(), reports, nil)
	res := decodeIntegrated(t, h.run())
	if strings.Join(res.Ready, ",") != "p1,p2" || len(res.Blocked) != 0 {
		t.Fatalf("ready %v blocked %v, want [p1 p2] and none", res.Ready, res.Blocked)
	}
	if res.ReviewScope != "integrated" {
		t.Errorf("review_scope = %q, want %q", res.ReviewScope, "integrated")
	}
	// ONE composition over both passing packets.
	composes := h.integrated.composes
	if len(composes) != 1 {
		t.Fatalf("compose_tree calls = %d, want 1", len(composes))
	}
	if len(composes[0].Sources) != 2 || composes[0].Sources[0].HerderRunID != "run-p1" || composes[0].Sources[1].HerderRunID != "run-p2" {
		t.Errorf("composition sources = %+v, want run-p1 then run-p2", composes[0].Sources)
	}
	composed := shipFakeCommit(composes[0].Path)
	if res.Composition == nil || res.Composition.Commit != composed {
		t.Errorf("result composition = %+v, want commit %s", res.Composition, composed)
	}
	// ONE review per member, not one per packet.
	if n := len(h.fake.calls); n != 2 {
		t.Fatalf("agent calls = %d, want 2 (one review per member, no recheck)", n)
	}
	by := reviewByLabel(h.fake.calls)
	for _, tc := range []struct{ label, role string }{
		{"review-integrated-astra", "Skeptic"},
		{"review-integrated-neon", "Advisor"},
	} {
		label := tc.label
		c, ok := by[label]
		if !ok {
			t.Fatalf("no review call labeled %s", label)
		}
		if c.Options.BaseSHA != composed {
			t.Errorf("%s base = %q, want the composed commit %s", label, c.Options.BaseSHA, composed)
		}
		if c.Options.Artifact != "review-out/"+strings.TrimPrefix(label, "review-")+".md" {
			t.Errorf("%s artifact = %q", label, c.Options.Artifact)
		}
		enum, required := reviewSchemaPackets(t, c.Options.Schema)
		if strings.Join(enum, ",") != "p1,p2,*" {
			t.Errorf("%s schema packet enum = %v, want [p1 p2 *]", label, enum)
		}
		if !strings.Contains(strings.Join(required, ","), "packet") {
			t.Errorf("%s schema required = %v, want packet required", label, required)
		}
		for _, part := range []string{"Composed commit: " + composed, "Base commit: " + waveBaseSHA,
			"Packet p1:", "a/x.go", "Packet p2:", "b/y.go", "Focus on correctness.", "You are the " + tc.role + "."} {
			if !strings.Contains(c.Prompt, part) {
				t.Errorf("%s prompt misses %q:\n%s", label, part, c.Prompt)
			}
		}
	}
	// The finding is attributed to its packet and recorded as backlog there only.
	p1, p2 := res.Packets[0], res.Packets[1]
	if p1.Status != "ready" || len(p1.BacklogFindings) != 1 || len(p1.BlockingFindings) != 0 || p1.Fixed {
		t.Errorf("p1 = %+v, want ready with the backlog finding", p1)
	}
	if p2.Status != "ready" || len(p2.BacklogFindings) != 0 || len(p2.BlockingFindings) != 0 {
		t.Errorf("p2 = %+v, want ready with no findings", p2)
	}
	if n := len(h.fake.directs); n != 2 {
		t.Errorf("implement calls = %d, want 2 and no fix", n)
	}
}

// TestShipIntegratedBlockingFixRecheck: a blocking finding attributed to one
// packet fixes ONLY that packet on a worktree cut from the composed commit,
// recomposes the fix on top of the composed tree, and rechecks the recomposed
// commit with the raising reviewer only.
func TestShipIntegratedBlockingFixRecheck(t *testing.T) {
	t.Parallel()

	reports := map[string]string{
		"review-integrated-astra": shipReviewReport("block",
			integratedFinding("F1", "p2", "P0", true, "b/y.go:1", "Bug")),
		"review-integrated-neon":   shipReviewReport("approve"),
		"recheck-integrated-astra": recheckReport("approve"),
	}
	h := newIntegratedRun(t, integratedArgs("integrated"), integratedOutcomes(), reports, nil)
	res := decodeIntegrated(t, h.run())
	if strings.Join(res.Ready, ",") != "p1,p2" || len(res.Blocked) != 0 {
		t.Fatalf("ready %v blocked %v, want [p1 p2] and none", res.Ready, res.Blocked)
	}
	composes := h.integrated.composes
	if len(composes) != 2 {
		t.Fatalf("compose_tree calls = %d, want 2 (initial + recompose)", len(composes))
	}
	composed := shipFakeCommit(composes[0].Path)
	recomposed := shipFakeCommit(composes[1].Path)
	if len(composes[1].Sources) != 1 || composes[1].Sources[0].HerderRunID != "run-fix-p2" {
		t.Fatalf("second composition sources = %+v, want only run-fix-p2", composes[1].Sources)
	}
	if res.Composition == nil || res.Composition.Commit != recomposed {
		t.Errorf("result composition = %+v, want the recomposed commit %s", res.Composition, recomposed)
	}
	// Only fix-p2 ran, cut from the composed commit.
	byDirect := directByLabel(h.fake.directs)
	fix, ok := byDirect["fix-p2"]
	if !ok {
		t.Fatal("no fix call labeled fix-p2")
	}
	if fix.Direct.BaseSHA() != composed {
		t.Errorf("fix-p2 base = %q, want the composed commit %s", fix.Direct.BaseSHA(), composed)
	}
	if _, ok := byDirect["fix-p1"]; ok {
		t.Error("fix-p1 ran for a finding attributed to p2")
	}
	for _, part := range []string{"starts from the composed tree " + composed, "Bug", "Resolve ONLY", "inside your authorized paths (b)"} {
		if !strings.Contains(fix.Prompt, part) {
			t.Errorf("fix prompt misses %q:\n%s", part, fix.Prompt)
		}
	}
	// The recheck goes to the raising reviewer only, pinned to the recomposed commit.
	byReview := reviewByLabel(h.fake.calls)
	c, ok := byReview["recheck-integrated-astra"]
	if !ok {
		t.Fatal("no recheck call labeled recheck-integrated-astra")
	}
	if c.Options.BaseSHA != recomposed {
		t.Errorf("recheck base = %q, want the recomposed commit %s", c.Options.BaseSHA, recomposed)
	}
	if string(c.Options.Schema) != recheckSchemaJSON {
		t.Errorf("recheck schema = %s, want the RECHECK literal", c.Options.Schema)
	}
	for _, part := range []string{"Recomposed tree: " + recomposed, "Prior composed tree: " + composed,
		"git diff " + composed + " " + recomposed, "Bug"} {
		if !strings.Contains(c.Prompt, part) {
			t.Errorf("recheck prompt misses %q:\n%s", part, c.Prompt)
		}
	}
	if _, ok := byReview["recheck-integrated-neon"]; ok {
		t.Error("a reviewer that raised nothing was rechecked")
	}
	if res.Packets[0].Fixed || !res.Packets[1].Fixed {
		t.Errorf("packets fixed flags = %v/%v, want only p2 fixed", res.Packets[0].Fixed, res.Packets[1].Fixed)
	}
}

// TestShipIntegratedCrossPacketFinding: a "*" finding is attached to every
// composed packet, so every packet gets a fix cut from the composed commit and
// the fixes recompose in packet order.
func TestShipIntegratedCrossPacketFinding(t *testing.T) {
	t.Parallel()

	reports := map[string]string{
		"review-integrated-astra":  shipReviewReport("block", integratedFinding("F1", "*", "P1", true, "a/x.go:1", "Shared helper duplicated")),
		"review-integrated-neon":   shipReviewReport("approve"),
		"recheck-integrated-astra": recheckReport("approve"),
	}
	h := newIntegratedRun(t, integratedArgs("integrated"), integratedOutcomes(), reports, nil)
	res := decodeIntegrated(t, h.run())
	if strings.Join(res.Ready, ",") != "p1,p2" || len(res.Blocked) != 0 {
		t.Fatalf("ready %v blocked %v, want [p1 p2] and none", res.Ready, res.Blocked)
	}
	composes := h.integrated.composes
	if len(composes) != 2 || len(composes[1].Sources) != 2 {
		t.Fatalf("compose_tree calls = %+v, want 2 with both fixes recomposed", composes)
	}
	if composes[1].Sources[0].HerderRunID != "run-fix-p1" || composes[1].Sources[1].HerderRunID != "run-fix-p2" {
		t.Errorf("recomposed sources = %+v, want the fixes in packet order", composes[1].Sources)
	}
	composed := shipFakeCommit(composes[0].Path)
	byDirect := directByLabel(h.fake.directs)
	for _, label := range []string{"fix-p1", "fix-p2"} {
		d, ok := byDirect[label]
		if !ok {
			t.Fatalf("no fix call labeled %s", label)
		}
		if d.Direct.BaseSHA() != composed {
			t.Errorf("%s base = %q, want the composed commit %s", label, d.Direct.BaseSHA(), composed)
		}
	}
	for _, p := range res.Packets {
		if len(p.BlockingFindings) != 1 || p.BlockingFindings[0].ID != "F1" {
			t.Errorf("packet %s blocking_findings = %+v, want the cross-packet F1", p.ID, p.BlockingFindings)
		}
	}
}

// TestShipIntegratedFailClosed: a partial fix round blocks the WHOLE batch —
// a clean sibling of a peer whose fix failed never lands ready, because a
// base=composed fix carries its siblings' changes — and no recheck runs.
func TestShipIntegratedFailClosed(t *testing.T) {
	t.Parallel()

	t.Run("partial fix failure blocks the whole batch", func(t *testing.T) {
		t.Parallel()
		outcomes := integratedOutcomes()
		outcomes["fix-p2"] = engine.DirectVerifyFailed("", "run-fix-p2", "/wt/p2-fix",
			engine.VerifyReceipt{Verdict: "fail", ScopeOK: true, ChangedFiles: []string{"b/y.go"}, TreeOID: "tree-fix-p2"}, "check failed")
		reports := map[string]string{
			"review-integrated-astra": shipReviewReport("block", integratedFinding("F1", "p2", "P0", true, "b/y.go:1", "Bug")),
			"review-integrated-neon":  shipReviewReport("approve"),
		}
		h := newIntegratedRun(t, integratedArgs("integrated"), outcomes, reports, nil)
		res := decodeIntegrated(t, h.run())
		if len(res.Ready) != 0 || strings.Join(res.Blocked, ",") != "p1,p2" {
			t.Fatalf("ready %v blocked %v, want none and [p1 p2] (fail closed)", res.Ready, res.Blocked)
		}
		p1, p2 := res.Packets[0], res.Packets[1]
		if p1.BlockReason == nil || *p1.BlockReason != "integrated_blocked" {
			t.Errorf("p1 block_reason = %v, want integrated_blocked (clean sibling of a failed fix)", p1.BlockReason)
		}
		if p2.BlockReason == nil || *p2.BlockReason != "blocking_findings" {
			t.Errorf("p2 block_reason = %v, want blocking_findings", p2.BlockReason)
		}
		if n := len(h.integrated.composes); n != 1 {
			t.Errorf("compose_tree calls = %d, want 1 (no recompose after a failed fix)", n)
		}
		for _, c := range h.fake.calls {
			if strings.HasPrefix(c.Options.Label, "recheck-") {
				t.Errorf("unexpected recheck call %s after a failed fix", c.Options.Label)
			}
		}
	})

	t.Run("missing reviewer fails the batch closed", func(t *testing.T) {
		t.Parallel()
		reports := map[string]string{
			"review-integrated-astra": shipReviewReport("approve"),
			"fix-p1":                  "unused",
		}
		statuses := map[string]engine.Status{"review-integrated-neon": engine.StatusFailed}
		h := newIntegratedRun(t, integratedArgs("integrated"), integratedOutcomes(), reports, statuses)
		res := decodeIntegrated(t, h.run())
		if len(res.Ready) != 0 || strings.Join(res.Blocked, ",") != "p1,p2" {
			t.Fatalf("ready %v blocked %v, want none and [p1 p2]", res.Ready, res.Blocked)
		}
		for _, p := range res.Packets {
			if p.BlockReason == nil || *p.BlockReason != "reviewer_failed" {
				t.Errorf("packet %s block_reason = %v, want reviewer_failed", p.ID, p.BlockReason)
			}
			if len(p.MissingMembers) != 1 || p.MissingMembers[0] != "neon" {
				t.Errorf("packet %s missing_members = %v, want [neon]", p.ID, p.MissingMembers)
			}
		}
		if n := len(h.fake.directs); n != 2 {
			t.Errorf("direct calls = %d, want 2 and no fix", n)
		}
	})

	t.Run("inconsistent reviewer fails the batch closed", func(t *testing.T) {
		t.Parallel()
		reports := map[string]string{
			// approve with a blocking finding is inconsistent.
			"review-integrated-astra": shipReviewReport("approve", integratedFinding("F1", "p1", "P0", true, "a/x.go:1", "Critical")),
			"review-integrated-neon":  shipReviewReport("approve"),
		}
		h := newIntegratedRun(t, integratedArgs("integrated"), integratedOutcomes(), reports, nil)
		res := decodeIntegrated(t, h.run())
		if len(res.Ready) != 0 || strings.Join(res.Blocked, ",") != "p1,p2" {
			t.Fatalf("ready %v blocked %v, want none and [p1 p2]", res.Ready, res.Blocked)
		}
		for _, p := range res.Packets {
			if p.BlockReason == nil || *p.BlockReason != "reviewer_failed" ||
				len(p.InconsistentMembers) != 1 || p.InconsistentMembers[0] != "astra" {
				t.Errorf("packet %s = %+v, want reviewer_failed with inconsistent_members=[astra]", p.ID, p)
			}
		}
	})

	t.Run("failed implement is excluded from the composition", func(t *testing.T) {
		t.Parallel()
		outcomes := integratedOutcomes()
		outcomes["p1"] = engine.DirectFailed("", "run-p1", "/wt/p1", "writer crashed")
		reports := map[string]string{"review-integrated-astra": shipReviewReport("approve"),
			"review-integrated-neon": shipReviewReport("approve")}
		h := newIntegratedRun(t, integratedArgs("integrated"), outcomes, reports, nil)
		res := decodeIntegrated(t, h.run())
		if strings.Join(res.Blocked, ",") != "p1" || strings.Join(res.Ready, ",") != "p2" {
			t.Fatalf("ready %v blocked %v, want [p2] ready and [p1] blocked", res.Ready, res.Blocked)
		}
		if composes := h.integrated.composes; len(composes) != 1 || len(composes[0].Sources) != 1 ||
			composes[0].Sources[0].HerderRunID != "run-p2" {
			t.Errorf("composition sources = %+v, want only the passing packet", composes)
		}
		if p1 := res.Packets[0]; p1.BlockReason == nil || *p1.BlockReason != "implement_failed" {
			t.Errorf("p1 block_reason = %v, want implement_failed", p1.BlockReason)
		}
	})

	t.Run("no passing packet composes nothing", func(t *testing.T) {
		t.Parallel()
		outcomes := map[string]engine.DirectOutcome{
			"p1": engine.DirectFailed("", "run-p1", "/wt/p1", "writer crashed"),
			"p2": engine.DirectFailed("", "run-p2", "/wt/p2", "writer crashed"),
		}
		h := newIntegratedRun(t, integratedArgs("integrated"), outcomes, nil, nil)
		res := decodeIntegrated(t, h.run())
		if n := len(h.integrated.composes); n != 0 {
			t.Errorf("compose_tree calls = %d, want 0", n)
		}
		if n := len(h.fake.calls); n != 0 {
			t.Errorf("agent calls = %d, want 0", n)
		}
		if res.Composition != nil {
			t.Errorf("composition = %+v, want null", res.Composition)
		}
		for _, p := range res.Packets {
			if p.BlockReason == nil || *p.BlockReason != "implement_failed" {
				t.Errorf("packet %s block_reason = %v, want implement_failed", p.ID, p.BlockReason)
			}
		}
	})
}

// TestShipPerPacketScopeUnchanged: an explicit review.scope "per_packet" and
// the defaulted one are the same run — identical result bytes, no compose_tree()
// call, no base= keyword on any call, and none of the integrated-only result
// fields. It proves scope equivalence between the two spellings, not
// compatibility with a script from before review.scope existed.
func TestShipPerPacketScopeUnchanged(t *testing.T) {
	t.Parallel()

	reports := map[string]string{
		"review-p1-astra": shipReviewReport("approve"),
		"review-p1-neon":  shipReviewReport("approve"),
	}
	args := `{
		"default_model": "opus",
		"packets": [{"id": "p1", "prompt": "A.", "paths": ["a"], "checks": ["make a"]}],
		"review": {"members": [{"model": "astra"}, {"model": "neon"}]}
	}`
	explicit := strings.Replace(args, `"members":`, `"scope": "per_packet", "members":`, 1)
	outcomes := map[string]engine.DirectOutcome{"p1": shipOk("run-p1", "/wt/p1", "a/x.go")}
	var results []json.RawMessage
	for _, argsJSON := range []string{args, explicit} {
		h := newIntegratedRun(t, argsJSON, outcomes, reports, nil)
		results = append(results, h.run())
		if n := len(h.integrated.composes); n != 0 {
			t.Errorf("per_packet called compose_tree %d times, want 0", n)
		}
		for _, c := range h.fake.directs {
			if c.Direct.BaseSHA() != waveBaseSHA {
				t.Errorf("implement %s base = %q, want the run base %q", c.Label, c.Direct.BaseSHA(), waveBaseSHA)
			}
		}
		for _, c := range h.fake.calls {
			if c.Options.BaseSHA != "" {
				t.Errorf("agent %s base = %q, want none", c.Options.Label, c.Options.BaseSHA)
			}
		}
		if strings.Contains(string(results[len(results)-1]), `"review_scope"`) ||
			strings.Contains(string(results[len(results)-1]), `"composition"`) {
			t.Errorf("per_packet result carries integrated fields: %s", results[len(results)-1])
		}
	}
	if string(results[0]) != string(results[1]) {
		t.Errorf("explicit per_packet differs from the default:\n default: %s\nexplicit: %s", results[0], results[1])
	}
}

// TestShipIntegratedReplay: a fresh run and a resume of the full integrated
// fix scenario return identical bytes with zero extra executor calls and one
// composition per composed tree.
func TestShipIntegratedReplay(t *testing.T) {
	t.Parallel()

	reports := map[string]string{
		"review-integrated-astra":  shipReviewReport("block", integratedFinding("F1", "p2", "P0", true, "b/y.go:1", "Bug")),
		"review-integrated-neon":   shipReviewReport("approve"),
		"recheck-integrated-astra": recheckReport("approve"),
	}
	run := func() (json.RawMessage, *integratedRun) {
		h := newIntegratedRun(t, integratedArgs("integrated"), integratedOutcomes(), reports, nil)
		return h.run(), h
	}
	first, h := run()
	second, _ := run()
	if string(first) != string(second) {
		t.Errorf("two fresh runs differ:\n run1: %s\n run2: %s", first, second)
	}
	resumed := h.resume()
	if n := h.fake.numCalls(); n != 0 {
		t.Errorf("resume made %d executor calls, want 0", n)
	}
	if string(first) != string(resumed) {
		t.Errorf("resume result differs:\n run1: %s\nresume: %s", first, resumed)
	}
	// A resume replays both compositions from the run's own sidecar and
	// restores each commit from its pack: zero new compositions, two restores.
	if n := len(h.integrated.composes); n != 0 {
		t.Errorf("resume called compose_tree %d time(s), want 0 (replayed from the sidecar)", n)
	}
	if n := len(h.integrated.ensures); n != 2 {
		t.Errorf("resume restored %d composed commit(s), want 2", n)
	}
}

// moduleSourceMap exposes the embedded module sources to the tests that drive
// engine.Check directly, so a validate() preflight sees a real @drover/lib.
func moduleSourceMap(t *testing.T) map[string][]byte {
	t.Helper()
	src, id, ok := ModuleSource("lib")
	if !ok {
		t.Fatal("ModuleSource(lib) not ok")
	}
	return map[string][]byte{id: src}
}

// TestShipIntegratedBlockReasons: under review.scope "integrated", a packet
// that raised nothing still blocked by a peer's FAILED recheck is
// "integrated_blocked", never "recheck_unresolved" — it has nothing unresolved
// of its own. Only the packet whose own recheck stayed unresolved carries
// "recheck_unresolved".
func TestShipIntegratedBlockReasons(t *testing.T) {
	t.Parallel()

	reports := map[string]string{
		"review-integrated-astra":  shipReviewReport("block", integratedFinding("F1", "p2", "P0", true, "b/y.go:1", "Bug")),
		"review-integrated-neon":   shipReviewReport("approve"),
		"recheck-integrated-astra": recheckReport("changes_requested", "F1"),
	}
	h := newIntegratedRun(t, integratedArgs("integrated"), integratedOutcomes(), reports, nil)
	res := decodeIntegrated(t, h.run())
	if len(res.Ready) != 0 || strings.Join(res.Blocked, ",") != "p1,p2" {
		t.Fatalf("ready %v blocked %v, want none and [p1 p2]", res.Ready, res.Blocked)
	}
	p1, p2 := res.Packets[0], res.Packets[1]
	if p1.BlockReason == nil || *p1.BlockReason != "integrated_blocked" {
		t.Errorf("p1 block_reason = %v, want integrated_blocked (a clean sibling of an unresolved peer)", p1.BlockReason)
	}
	if p2.BlockReason == nil || *p2.BlockReason != "recheck_unresolved" {
		t.Errorf("p2 block_reason = %v, want recheck_unresolved (its own recheck stayed unresolved)", p2.BlockReason)
	}
}

// TestShipIntegratedRecheckPromptDedupesCrossPacketFindings: a "*" finding is
// attached to every composed packet, so the recheck prompt must list it ONCE
// instead of once per batch member.
func TestShipIntegratedRecheckPromptDedupesCrossPacketFindings(t *testing.T) {
	t.Parallel()

	reports := map[string]string{
		"review-integrated-astra":  shipReviewReport("block", integratedFinding("F1", "*", "P1", true, "a/x.go:1", "Shared helper duplicated")),
		"review-integrated-neon":   shipReviewReport("approve"),
		"recheck-integrated-astra": recheckReport("approve"),
	}
	h := newIntegratedRun(t, integratedArgs("integrated"), integratedOutcomes(), reports, nil)
	decodeIntegrated(t, h.run())
	c, ok := reviewByLabel(h.fake.calls)["recheck-integrated-astra"]
	if !ok {
		t.Fatal("no recheck call labeled recheck-integrated-astra")
	}
	if n := strings.Count(c.Prompt, "Shared helper duplicated"); n != 1 {
		t.Errorf("recheck prompt names the cross-packet finding %d time(s), want exactly 1:\n%s", n, c.Prompt)
	}
}
