package workflows

import (
	"bytes"
	"encoding/json"
	"reflect"
	"strconv"
	"strings"
	"testing"

	"github.com/Shaance/drover/internal/engine"
)

// reviewSchemaJSON and recheckSchemaJSON are the exact compact, sorted-key
// renderings of ship.star's REVIEW_SCHEMA and RECHECK_SCHEMA that agent()
// must receive as its schema option (PD3: the script never embeds them).
const reviewSchemaJSON = `{"properties":{"findings":{"items":{"properties":{"blocking":{"type":"boolean"},"id":{"type":"string"},"location":{"type":"string"},"severity":{"enum":["P0","P1","P2","P3"],"type":"string"},"summary":{"type":"string"}},"required":["id","severity","blocking","location","summary"],"type":"object"},"type":"array"},"verdict":{"enum":["approve","changes_requested","block"],"type":"string"}},"required":["verdict","findings"],"type":"object"}`

const recheckSchemaJSON = `{"properties":{"summary":{"type":"string"},"unresolved":{"items":{"type":"string"},"type":"array"},"verdict":{"enum":["approve","changes_requested"],"type":"string"}},"required":["verdict","unresolved","summary"],"type":"object"}`

func shipOk(run, wt string, files ...string) engine.DirectOutcome {
	return engine.DirectOK("", run, wt, engine.VerifyReceipt{Verdict: "pass", ScopeOK: true, ChangedFiles: files})
}

func finding(id, severity string, blocking bool, location, summary string) map[string]any {
	return map[string]any{"id": id, "severity": severity, "blocking": blocking, "location": location, "summary": summary}
}

// shipReviewReport builds a schema-valid review reply carrying the findings.
func shipReviewReport(verdict string, findings ...map[string]any) string {
	if findings == nil {
		findings = []map[string]any{}
	}
	block, err := json.Marshal(map[string]any{"verdict": verdict, "findings": findings})
	if err != nil {
		panic(err)
	}
	return "Review.\n\n```json\n" + string(block) + "\n```\n"
}

// recheckReport builds a schema-valid recheck reply.
func recheckReport(verdict string, unresolved ...string) string {
	if unresolved == nil {
		unresolved = []string{}
	}
	block, err := json.Marshal(map[string]any{"verdict": verdict, "unresolved": unresolved, "summary": "recheck " + verdict})
	if err != nil {
		panic(err)
	}
	return "Recheck.\n\n```json\n" + string(block) + "\n```\n"
}

type shipFinding struct {
	Reviewer string     `json:"reviewer"`
	ID       string     `json:"id"`
	CID      string     `json:"cid"`
	Packet   string     `json:"packet"`
	Severity string     `json:"severity"`
	Blocking bool       `json:"blocking"`
	Location string     `json:"location"`
	Summary  string     `json:"summary"`
	Gate     string     `json:"gate"`
	Checks   []checkRec `json:"checks"`
	Survives bool       `json:"survives"`
}

// shipGate is the adjudicated gate @drover/council's adjudicate_findings
// returns, reported per packet (per_packet scope) or once for the batch
// (integrated scope).
type shipGate struct {
	Status    string   `json:"status"`
	Blocking  []string `json:"blocking"`
	Backlog   []string `json:"backlog"`
	Refuted   []string `json:"refuted"`
	Unchecked []string `json:"unchecked"`
}

type shipPacket struct {
	ID                  string        `json:"id"`
	Status              string        `json:"status"`
	InitialReceipt      waveReceipt   `json:"initial_receipt"`
	FinalReceipt        waveReceipt   `json:"final_receipt"`
	Reviews             []shipReview  `json:"reviews"`
	BlockingFindings    []shipFinding `json:"blocking_findings"`
	BacklogFindings     []shipFinding `json:"backlog_findings"`
	Fixed               bool          `json:"fixed"`
	Rechecks            []shipRecheck `json:"rechecks"`
	MissingMembers      []string      `json:"missing_members"`
	InconsistentMembers []string      `json:"inconsistent_members"`
	ReviewGate          *shipGate     `json:"review_gate"`
	BlockReason         *string       `json:"block_reason"`
}

type shipReview struct {
	Model string          `json:"model"`
	Role  string          `json:"role"`
	Value json.RawMessage `json:"value"`
}

type shipRecheck struct {
	Model string          `json:"model"`
	Value json.RawMessage `json:"value"`
}

type shipOverlap struct {
	Packets []string `json:"packets"`
	Files   []string `json:"files"`
}

type shipResult struct {
	Packets  []shipPacket  `json:"packets"`
	Ready    []string      `json:"ready"`
	Blocked  []string      `json:"blocked"`
	Overlaps []shipOverlap `json:"overlaps"`
}

func decodeShip(t *testing.T, result json.RawMessage) shipResult {
	t.Helper()
	var out shipResult
	if err := json.Unmarshal(result, &out); err != nil {
		t.Fatalf("result %s: %v", result, err)
	}
	return out
}

func reviewVerdict(t *testing.T, raw json.RawMessage) string {
	t.Helper()
	var v struct {
		Verdict string `json:"verdict"`
	}
	if err := json.Unmarshal(raw, &v); err != nil {
		t.Fatalf("review value %s: %v", raw, err)
	}
	return v.Verdict
}

// shipFixArgs is the blocking scenario: one packet, two reviewers, fix
// overrides, so the fix pass and the scoped recheck both run.
func shipFixArgs() string {
	return `{
		"default_model": "opus",
		"default_effort": "high",
		"fix_model": "neon",
		"fix_effort": "max",
		"packets": [{"id": "p1", "prompt": "Implement the fee change.", "paths": ["a"], "checks": ["make a"]}],
		"review": {
			"members": [{"model": "astra", "role": "Skeptic"}, {"model": "neon", "role": "Advisor", "effort": "max"}],
			"contract": "Focus on correctness.",
			"artifact_dir": "review-out"
		}
	}`
}

// shipFixScenario returns the args, outcomes and reports of a run where astra
// raises a blocking P0 plus a non-blocking P1, neon raises a blocking P1, the
// fix settles ok and both raising reviewers approve the recheck.
func shipFixScenario() (string, map[string]engine.DirectOutcome, map[string]string) {
	outcomes := map[string]engine.DirectOutcome{
		"p1":     shipOk("run-p1", "/wt/p1", "a/x.go"),
		"fix-p1": shipOk("run-fix-p1", "/wt/p1-fix", "a/x.go", "a/y.go"),
	}
	reports := map[string]string{
		"review-p1-astra": shipReviewReport("block",
			finding("F1", "P0", false, "a/x.go:42", "Fee applied twice"),
			finding("F2", "P1", false, "a/x.go:87", "Missing refund path")),
		"review-p1-neon": shipReviewReport("changes_requested",
			finding("F3", "P1", true, "a/x.go:50", "Race on counter")),
		"recheck-p1-astra": recheckReport("approve"),
		"recheck-p1-neon":  recheckReport("approve"),
	}
	return shipFixArgs(), outcomes, reports
}

// TestShipCleanPass: no blocking findings means zero fix and recheck calls;
// P2 and non-blocking P1 findings are recorded as backlog and the packets
// land in ready.
func TestShipCleanPass(t *testing.T) {
	t.Parallel()

	argsJSON := `{
		"default_model": "opus",
		"default_effort": "high",
		"packets": [
			{"id": "p1", "prompt": "A.", "paths": ["a"], "checks": ["make a"]},
			{"id": "p2", "prompt": "B.", "paths": ["b"], "checks": ["make b"], "model": "astra", "effort": "max"}
		],
		"review": {
			"members": [{"model": "astra", "role": "Skeptic"}, {"model": "neon", "role": "Advisor", "effort": "max"}],
			"contract": "Focus on correctness.",
			"artifact_dir": "review-out"
		}
	}`
	outcomes := map[string]engine.DirectOutcome{
		"p1": shipOk("run-p1", "/wt/p1", "a/x.go"),
		"p2": shipOk("run-p2", "/wt/p2", "b/y.go"),
	}
	reports := map[string]string{
		"review-p1-astra": shipReviewReport("approve", finding("F1", "P2", false, "a/x.go:10", "Unclear naming")),
		"review-p1-neon":  shipReviewReport("approve"),
		"review-p2-astra": shipReviewReport("approve"),
		"review-p2-neon":  shipReviewReport("approve", finding("F2", "P1", false, "b/y.go:5", "Minor style")),
	}
	h := newDirectRun(t, "ship.star", argsJSON, outcomes, reports, nil)
	res := decodeShip(t, h.run())
	if strings.Join(res.Ready, ",") != "p1,p2" || len(res.Blocked) != 0 {
		t.Errorf("ready %v blocked %v, want [p1 p2] and none", res.Ready, res.Blocked)
	}
	if len(res.Packets) != 2 {
		t.Fatalf("packets %+v, want 2 entries", res.Packets)
	}
	p1 := res.Packets[0]
	if p1.Status != "ready" || p1.Fixed || len(p1.BlockingFindings) != 0 || len(p1.BacklogFindings) != 1 ||
		p1.BacklogFindings[0].ID != "F1" || p1.BacklogFindings[0].Severity != "P2" || p1.BacklogFindings[0].Reviewer != "astra" {
		t.Errorf("p1 %+v, want ready, unfixed, F1 in backlog", p1)
	}
	if len(p1.Reviews) != 2 || reviewVerdict(t, p1.Reviews[0].Value) != "approve" || reviewVerdict(t, p1.Reviews[1].Value) != "approve" {
		t.Errorf("p1 reviews %+v, want both reviewer values recorded", p1.Reviews)
	}
	p2 := res.Packets[1]
	if p2.Status != "ready" || len(p2.BacklogFindings) != 1 || p2.BacklogFindings[0].ID != "F2" || p2.BacklogFindings[0].Blocking {
		t.Errorf("p2 %+v, want ready with the non-blocking P1 in backlog", p2)
	}
	// No fix or recheck dispatches: only the 2 implement and 4 review calls.
	if n := len(h.fake.directs); n != 2 {
		t.Errorf("want 2 implement calls and no fix, got %d directs", n)
	}
	for _, c := range h.fake.directs {
		if strings.HasPrefix(c.Label, "fix-") {
			t.Errorf("unexpected fix call %s on a clean pass", c.Label)
		}
	}
	if n := len(h.fake.calls); n != 4 {
		t.Fatalf("want 4 review calls and no recheck, got %d", n)
	}
	by := reviewByLabel(h.fake.calls)
	c := by["review-p1-astra"]
	if c.Options.Model != "astra" || string(c.Options.Schema) != reviewSchemaJSON || c.Options.Artifact != "review-out/p1-astra.md" {
		t.Errorf("review-p1-astra options %+v", c.Options)
	}
	for _, part := range []string{"Worktree: /wt/p1", "Base SHA: " + waveBaseSHA, "a/x.go", "Focus on correctness.", "You are the Skeptic."} {
		if !strings.Contains(c.Prompt, part) {
			t.Errorf("review prompt misses %q:\n%s", part, c.Prompt)
		}
	}
	if strings.Contains(c.Prompt, reviewSchemaJSON) {
		t.Errorf("review prompt embeds the raw schema (PD3)")
	}
	if c := by["review-p1-neon"]; c.Options.Effort != "max" {
		t.Errorf("review-p1-neon effort %q, want the member override max", c.Options.Effort)
	}
	if got := h.artifact(t, "review-out/p1-astra.md"); got != reports["review-p1-astra"] {
		t.Errorf("review artifact holds %q, want the reviewer's final message", got)
	}
	p := h.progress.String()
	ii, ir := strings.Index(p, "phase: implement\n"), strings.Index(p, "phase: review\n")
	if ii < 0 || ir < 0 || ii > ir || strings.Contains(p, "phase: fix\n") {
		t.Errorf("progress %q misses the ordered implement/review phases or shows a fix", p)
	}
}

// TestShipBlockingFixRecheck: blocking P0 and blocking P1 findings trigger
// exactly one fix round on the packet, then a scoped recheck by only the
// raising reviewers; all approvals land the packet in ready.
func TestShipBlockingFixRecheck(t *testing.T) {
	t.Parallel()

	argsJSON, outcomes, reports := shipFixScenario()
	h := newDirectRun(t, "ship.star", argsJSON, outcomes, reports, nil)
	res := decodeShip(t, h.run())
	if strings.Join(res.Ready, ",") != "p1" || len(res.Blocked) != 0 {
		t.Errorf("ready %v blocked %v, want [p1] and none", res.Ready, res.Blocked)
	}
	p := res.Packets[0]
	if p.Status != "ready" || !p.Fixed || p.InitialReceipt.Worktree != "/wt/p1" || p.FinalReceipt.Worktree != "/wt/p1-fix" {
		t.Errorf("packet %+v, want ready and fixed with the replacement receipt final", p)
	}
	if len(p.BlockingFindings) != 2 || p.BlockingFindings[0].ID != "F1" || p.BlockingFindings[1].ID != "F3" {
		t.Errorf("blocking_findings %+v, want F1 (P0) and F3 (blocking P1)", p.BlockingFindings)
	}
	if len(p.BacklogFindings) != 1 || p.BacklogFindings[0].ID != "F2" {
		t.Errorf("backlog_findings %+v, want only the non-blocking P1 F2", p.BacklogFindings)
	}
	if len(p.Rechecks) != 2 || reviewVerdict(t, p.Rechecks[0].Value) != "approve" || reviewVerdict(t, p.Rechecks[1].Value) != "approve" {
		t.Errorf("rechecks %+v, want both raising reviewers approving", p.Rechecks)
	}
	// The fix call carries the overrides and only the blocking findings.
	if n := len(h.fake.directs); n != 2 {
		t.Fatalf("want 2 direct calls (implement + fix), got %d", n)
	}
	by := directByLabel(h.fake.directs)
	fix, ok := by["fix-p1"]
	if !ok {
		t.Fatal("no fix call labeled fix-p1")
	}
	if fix.Route.Model != "neon" || fix.Route.Effort != "max" ||
		strings.Join(fix.Direct.Paths(), ",") != "a" || strings.Join(fix.Direct.Checks(), ",") != "make a" {
		t.Errorf("fix call %+v, want the fix_model/fix_effort overrides on the packet scope", fix)
	}
	for _, part := range []string{"git -C /wt/p1 diff " + waveBaseSHA, "Fee applied twice", "Race on counter", "Resolve ONLY"} {
		if !strings.Contains(fix.Prompt, part) {
			t.Errorf("fix prompt misses %q:\n%s", part, fix.Prompt)
		}
	}
	if strings.Contains(fix.Prompt, "Missing refund path") {
		t.Errorf("fix prompt must not carry the backlog finding:\n%s", fix.Prompt)
	}
	// The recheck goes only to the raising reviewers, on the replacement
	// worktree, with the recheck schema.
	if n := len(h.fake.calls); n != 4 {
		t.Fatalf("want 4 agent calls (2 reviews + 2 rechecks), got %d", n)
	}
	rby := reviewByLabel(h.fake.calls)
	for _, label := range []string{"recheck-p1-astra", "recheck-p1-neon"} {
		c, ok := rby[label]
		if !ok {
			t.Errorf("no recheck call labeled %s", label)
			continue
		}
		if string(c.Options.Schema) != recheckSchemaJSON {
			t.Errorf("%s schema = %s, want the RECHECK literal", label, c.Options.Schema)
		}
		for _, part := range []string{"Replacement worktree: /wt/p1-fix", "Fee applied twice", "Race on counter"} {
			if !strings.Contains(c.Prompt, part) {
				t.Errorf("%s prompt misses %q:\n%s", label, part, c.Prompt)
			}
		}
	}
	prog := h.progress.String()
	ii, ir, ifx, rc := strings.Index(prog, "phase: implement\n"), strings.Index(prog, "phase: review\n"),
		strings.Index(prog, "phase: fix\n"), strings.Index(prog, "phase: recheck\n")
	if ii < 0 || ir < 0 || ifx < 0 || rc < 0 || ii > ir || ir > ifx || ifx > rc {
		t.Errorf("progress %q misses the ordered implement/review/fix/recheck phases", prog)
	}
}

// TestShipNonBlockingP1NoFix: a P1 with blocking=false is backlog, never a
// fix trigger; the packet lands in ready without any fix call.
func TestShipNonBlockingP1NoFix(t *testing.T) {
	t.Parallel()

	argsJSON := `{
		"default_model": "opus",
		"packets": [{"id": "p1", "prompt": "A.", "paths": ["a"], "checks": ["ca"]}],
		"review": {"members": [{"model": "astra"}, {"model": "neon"}]}
	}`
	// The fix-p1 outcome and recheck report are only reachable under a
	// mutation that treats the non-blocking P1 as blocking; with them canned
	// the mutation fails on the assertions below instead of a missing outcome.
	outcomes := map[string]engine.DirectOutcome{
		"p1":     shipOk("run-p1", "/wt/p1", "a/x.go"),
		"fix-p1": shipOk("run-fix-p1", "/wt/p1-fix", "a/x.go"),
	}
	reports := map[string]string{
		"review-p1-astra":  shipReviewReport("approve", finding("F1", "P1", false, "a/x.go:9", "Style nit")),
		"review-p1-neon":   shipReviewReport("approve", finding("F2", "P3", false, "a/x.go:12", "Typo")),
		"recheck-p1-astra": recheckReport("approve"),
	}
	h := newDirectRun(t, "ship.star", argsJSON, outcomes, reports, nil)
	res := decodeShip(t, h.run())
	if strings.Join(res.Ready, ",") != "p1" || len(res.Blocked) != 0 {
		t.Errorf("ready %v blocked %v, want [p1] and none", res.Ready, res.Blocked)
	}
	p := res.Packets[0]
	if p.Fixed || len(p.BlockingFindings) != 0 || len(p.BacklogFindings) != 2 {
		t.Errorf("packet %+v, want unfixed with both findings in backlog", p)
	}
	if n := len(h.fake.directs); n != 1 {
		t.Errorf("want exactly 1 implement call and no fix, got %d directs", n)
	}
	if n := len(h.fake.calls); n != 2 {
		t.Errorf("want 2 review calls and no recheck, got %d", n)
	}
}

// TestShipBlocked: every fail-closed path lands the packet in blocked —
// a failed fix verify, a recheck rejection, a raising reviewer returning no
// recheck value, and max_fix_rounds=0 leaving blocking findings unresolved.
func TestShipBlocked(t *testing.T) {
	t.Parallel()

	t.Run("fix verify failed", func(t *testing.T) {
		argsJSON, outcomes, reports := shipFixScenario()
		outcomes["fix-p1"] = engine.DirectVerifyFailed("", "run-fix-p1", "/wt/p1-fix",
			engine.VerifyReceipt{Verdict: "fail", ScopeOK: true, ChangedFiles: []string{"a/x.go"}}, "check failed")
		h := newDirectRun(t, "ship.star", argsJSON, outcomes, reports, nil)
		res := decodeShip(t, h.run())
		if len(res.Ready) != 0 || strings.Join(res.Blocked, ",") != "p1" {
			t.Errorf("ready %v blocked %v, want none and [p1]", res.Ready, res.Blocked)
		}
		p := res.Packets[0]
		if !p.Fixed || p.FinalReceipt.Status != "verify_failed" || len(p.Rechecks) != 0 {
			t.Errorf("packet %+v, want fixed with a verify_failed final receipt and no recheck", p)
		}
		for _, c := range h.fake.calls {
			if strings.HasPrefix(c.Options.Label, "recheck-") {
				t.Errorf("unexpected recheck call %s after a failed fix", c.Options.Label)
			}
		}
	})
	t.Run("recheck rejects", func(t *testing.T) {
		argsJSON, outcomes, reports := shipFixScenario()
		reports["recheck-p1-neon"] = recheckReport("changes_requested", "F3")
		h := newDirectRun(t, "ship.star", argsJSON, outcomes, reports, nil)
		res := decodeShip(t, h.run())
		if len(res.Ready) != 0 || strings.Join(res.Blocked, ",") != "p1" {
			t.Errorf("ready %v blocked %v, want none and [p1]", res.Ready, res.Blocked)
		}
	})
	t.Run("recheck reviewer returned nothing", func(t *testing.T) {
		argsJSON, outcomes, reports := shipFixScenario()
		h := newDirectRun(t, "ship.star", argsJSON, outcomes, reports, map[string]engine.Status{"recheck-p1-neon": engine.StatusFailed})
		res := decodeShip(t, h.run())
		if len(res.Ready) != 0 || strings.Join(res.Blocked, ",") != "p1" {
			t.Errorf("ready %v blocked %v, want none and [p1]", res.Ready, res.Blocked)
		}
	})
	t.Run("max_fix_rounds zero", func(t *testing.T) {
		argsJSON, outcomes, reports := shipFixScenario()
		argsJSON = strings.Replace(argsJSON, `"fix_model": "neon",`, `"max_fix_rounds": 0,`, 1)
		h := newDirectRun(t, "ship.star", argsJSON, outcomes, reports, nil)
		res := decodeShip(t, h.run())
		if len(res.Ready) != 0 || strings.Join(res.Blocked, ",") != "p1" {
			t.Errorf("ready %v blocked %v, want none and [p1]", res.Ready, res.Blocked)
		}
		p := res.Packets[0]
		if p.Fixed || len(p.BlockingFindings) != 2 {
			t.Errorf("packet %+v, want unfixed with the blocking findings recorded", p)
		}
		if n := len(h.fake.directs); n != 1 {
			t.Errorf("want exactly 1 implement call and no fix, got %d directs", n)
		}
	})
}

// TestShipAllReviewersNone: when every reviewer returns no value the packet
// fails closed into blocked even with zero findings on record.
func TestShipAllReviewersNone(t *testing.T) {
	t.Parallel()

	argsJSON := `{
		"default_model": "opus",
		"packets": [{"id": "p1", "prompt": "A.", "paths": ["a"], "checks": ["ca"]}],
		"review": {"members": [{"model": "astra"}, {"model": "neon"}]}
	}`
	outcomes := map[string]engine.DirectOutcome{"p1": shipOk("run-p1", "/wt/p1", "a/x.go")}
	statuses := map[string]engine.Status{"review-p1-astra": engine.StatusFailed, "review-p1-neon": engine.StatusFailed}
	h := newDirectRun(t, "ship.star", argsJSON, outcomes, nil, statuses)
	res := decodeShip(t, h.run())
	if len(res.Ready) != 0 || strings.Join(res.Blocked, ",") != "p1" {
		t.Errorf("ready %v blocked %v, want none and [p1] (fail closed)", res.Ready, res.Blocked)
	}
	p := res.Packets[0]
	if p.Status != "blocked" || len(p.Reviews) != 2 || string(p.Reviews[0].Value) != "null" || string(p.Reviews[1].Value) != "null" {
		t.Errorf("packet %+v, want blocked with two null review values", p)
	}
	if n := len(h.fake.directs); n != 1 {
		t.Errorf("want exactly 1 implement call and no fix, got %d directs", n)
	}
}

// TestShipUpfrontValidation: every manifest error fails before any dispatch.
func TestShipUpfrontValidation(t *testing.T) {
	t.Parallel()

	valid := `"default_model": "opus", "packets": [{"id": "p1", "prompt": "A.", "paths": ["a"], "checks": ["ca"]}], "review": {"members": [{"model": "astra"}]}`
	for _, tc := range []struct{ name, argsJSON, want string }{
		{"no packets", `{}`, "non-empty packets list"},
		{"no review", `{"default_model": "opus", "packets": [{"id": "p1", "prompt": "A.", "paths": ["a"], "checks": ["ca"]}]}`, "needs a review"},
		{"review without members", `{` + valid + `, "review": {}}`, "needs a review"},
		{"review member without model", `{"default_model": "opus", "packets": [{"id": "p1", "prompt": "A.", "paths": ["a"], "checks": ["ca"]}], "review": {"members": [{"role": "Skeptic"}]}}`, "every review member needs a model"},
		{"duplicate ids", `{"default_model": "opus", "packets": [{"id": "p1", "prompt": "A.", "paths": ["a"], "checks": ["ca"]}, {"id": "p1", "prompt": "B.", "paths": ["b"], "checks": ["cb"]}], "review": {"members": [{"model": "astra"}]}}`, "duplicate packet id p1"},
		{"packet without prompt", `{"default_model": "opus", "packets": [{"id": "p1", "paths": ["a"], "checks": ["ca"]}], "review": {"members": [{"model": "astra"}]}}`, "needs a prompt"},
		{"packet without model", `{"packets": [{"id": "p1", "prompt": "A.", "paths": ["a"], "checks": ["ca"]}], "review": {"members": [{"model": "astra"}]}}`, "has no model and no default_model"},
		{"packet without paths", `{"default_model": "opus", "packets": [{"id": "p1", "prompt": "A.", "checks": ["ca"]}], "review": {"members": [{"model": "astra"}]}}`, "non-empty paths list"},
		{"packet without checks", `{"default_model": "opus", "packets": [{"id": "p1", "prompt": "A.", "paths": ["a"]}], "review": {"members": [{"model": "astra"}]}}`, "non-empty checks list"},
		{"prefix overlap", `{"default_model": "opus", "packets": [{"id": "p1", "prompt": "A.", "paths": ["x"], "checks": ["ca"]}, {"id": "p2", "prompt": "B.", "paths": ["x/y"], "checks": ["cb"]}], "review": {"members": [{"model": "astra"}]}}`, "overlaps packet p1"},
		{"equal paths overlap", `{"default_model": "opus", "packets": [{"id": "p1", "prompt": "A.", "paths": ["x"], "checks": ["ca"]}, {"id": "p2", "prompt": "B.", "paths": ["x"], "checks": ["cb"]}], "review": {"members": [{"model": "astra"}]}}`, "overlaps packet p1"},
		{"max_fix_rounds too high", `{` + valid + `, "max_fix_rounds": 2}`, "must be 0 or 1"},
		{"max_fix_rounds negative", `{` + valid + `, "max_fix_rounds": -1}`, "must be 0 or 1"},
		{"duplicate review models", `{"default_model": "opus", "packets": [{"id": "p1", "prompt": "A.", "paths": ["a"], "checks": ["ca"]}], "review": {"members": [{"model": "astra", "label": "x"}, {"model": "astra", "label": "y"}]}}`, "duplicate review member model astra"},
		{"duplicate review labels", `{"default_model": "opus", "packets": [{"id": "p1", "prompt": "A.", "paths": ["a"], "checks": ["ca"]}], "review": {"members": [{"model": "astra", "label": "x"}, {"model": "neon", "label": "x"}]}}`, "duplicate review member label x"},
		{"packet id with slash", `{"default_model": "opus", "packets": [{"id": "a/b", "prompt": "A.", "paths": ["a"], "checks": ["ca"]}], "review": {"members": [{"model": "astra"}]}}`, "forbidden path character"},
		{"packet id with dotdot", `{"default_model": "opus", "packets": [{"id": "x/../a", "prompt": "A.", "paths": ["a"], "checks": ["ca"]}], "review": {"members": [{"model": "astra"}]}}`, "forbidden path character"},
		{"packet id star", `{"default_model": "opus", "packets": [{"id": "*", "prompt": "A.", "paths": ["a"], "checks": ["ca"]}], "review": {"members": [{"model": "astra"}]}}`, `packet id "*" is reserved`},
		{"review label with backslash", `{"default_model": "opus", "packets": [{"id": "p1", "prompt": "A.", "paths": ["a"], "checks": ["ca"]}], "review": {"members": [{"model": "astra", "label": "a\\b"}]}}`, "forbidden path character"},
		{"absolute path element", `{"default_model": "opus", "packets": [{"id": "p1", "prompt": "A.", "paths": ["/a"], "checks": ["ca"]}], "review": {"members": [{"model": "astra"}]}}`, "is absolute"},
		{"dotdot path element", `{"default_model": "opus", "packets": [{"id": "p1", "prompt": "A.", "paths": ["a/../b"], "checks": ["ca"]}], "review": {"members": [{"model": "astra"}]}}`, "has a bad segment"},
		{"git metadata path element", `{"default_model": "opus", "packets": [{"id": "p1", "prompt": "A.", "paths": [".git/hooks"], "checks": ["ca"]}], "review": {"members": [{"model": "astra"}]}}`, "addresses git metadata (.git)"},
		{"glob path element", `{"default_model": "opus", "packets": [{"id": "p1", "prompt": "A.", "paths": ["cmd/*"], "checks": ["ca"]}], "review": {"members": [{"model": "astra"}]}}`, "is a glob pattern"},
		{"empty path element", `{"default_model": "opus", "packets": [{"id": "p1", "prompt": "A.", "paths": [""], "checks": ["ca"]}], "review": {"members": [{"model": "astra"}]}}`, "has an empty path"},
		{"empty check entry", `{"default_model": "opus", "packets": [{"id": "p1", "prompt": "A.", "paths": ["a"], "checks": [""]}], "review": {"members": [{"model": "astra"}]}}`, "has an empty check"},
		{"empty ignore_globs entry", `{"default_model": "opus", "packets": [{"id": "p1", "prompt": "A.", "paths": ["a"], "checks": ["ca"], "ignore_globs": [""]}], "review": {"members": [{"model": "astra"}]}}`, "has an empty ignore_globs entry"},
		{"invalid sibling never dispatches", `{"default_model": "opus", "packets": [{"id": "p1", "prompt": "A.", "paths": ["a"], "checks": ["ca"]}, {"id": "p2", "prompt": "B.", "paths": ["/b"], "checks": ["cb"]}], "review": {"members": [{"model": "astra"}]}}`, "is absolute"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := newDirectRun(t, "ship.star", tc.argsJSON, nil, nil, nil)
			err := h.runErr()
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("err = %v, want it to contain %q", err, tc.want)
			}
			if n := h.fake.numCalls(); n != 0 {
				t.Errorf("invalid manifest dispatched %d calls, want 0", n)
			}
		})
	}
}

// TestShipReplay: two fresh runs of the full fix scenario return identical
// bytes, and a resume replays the journal with zero executor calls.
func TestShipReplay(t *testing.T) {
	t.Parallel()

	argsJSON, outcomes, reports := shipFixScenario()
	run := func() (json.RawMessage, *directRun) {
		h := newDirectRun(t, "ship.star", argsJSON, outcomes, reports, nil)
		return h.run(), h
	}
	result1, h1 := run()
	result2, _ := run()
	if !bytes.Equal(result1, result2) {
		t.Errorf("two fresh runs differ:\n run1: %s\n run2: %s", result1, result2)
	}
	result3 := h1.resume()
	if n := h1.fake.numCalls(); n != 0 {
		t.Errorf("resume made %d executor calls, want 0", n)
	}
	if !bytes.Equal(result1, result3) {
		t.Errorf("resume result differs:\n run1: %s\nresume: %s", result1, result3)
	}
}

// TestShipContradictoryClearance (C2): an explicit block or changes_requested
// verdict must never mark a packet ready, even with empty findings, and an
// approving recheck with non-empty unresolved must keep the packet blocked.
func TestShipContradictoryClearance(t *testing.T) {
	t.Parallel()

	argsJSON := `{
		"default_model": "opus",
		"packets": [{"id": "p1", "prompt": "A.", "paths": ["a"], "checks": ["ca"]}],
		"review": {"members": [{"model": "astra"}, {"model": "neon"}]}
	}`
	outcomes := map[string]engine.DirectOutcome{"p1": shipOk("run-p1", "/wt/p1", "a/x.go")}
	t.Run("block verdict with empty findings", func(t *testing.T) {
		reports := map[string]string{
			"review-p1-astra": shipReviewReport("block"),
			"review-p1-neon":  shipReviewReport("approve"),
		}
		h := newDirectRun(t, "ship.star", argsJSON, outcomes, reports, nil)
		res := decodeShip(t, h.run())
		if len(res.Ready) != 0 || strings.Join(res.Blocked, ",") != "p1" {
			t.Errorf("ready %v blocked %v, want none and [p1]", res.Ready, res.Blocked)
		}
		if n := h.fake.numCalls(); n != 3 {
			t.Errorf("want 1 implement + 2 review calls and no fix, got %d", n)
		}
	})
	t.Run("changes_requested with only backlog findings", func(t *testing.T) {
		reports := map[string]string{
			"review-p1-astra": shipReviewReport("changes_requested", finding("F1", "P2", false, "a/x.go:10", "Naming")),
			"review-p1-neon":  shipReviewReport("approve"),
		}
		h := newDirectRun(t, "ship.star", argsJSON, outcomes, reports, nil)
		res := decodeShip(t, h.run())
		if len(res.Ready) != 0 || strings.Join(res.Blocked, ",") != "p1" {
			t.Errorf("ready %v blocked %v, want none and [p1]: not every reviewer approved", res.Ready, res.Blocked)
		}
	})
	t.Run("approving recheck with unresolved", func(t *testing.T) {
		argsJSON, outcomes, reports := shipFixScenario()
		reports["recheck-p1-astra"] = recheckReport("approve", "F1")
		reports["recheck-p1-neon"] = recheckReport("approve")
		h := newDirectRun(t, "ship.star", argsJSON, outcomes, reports, nil)
		res := decodeShip(t, h.run())
		if len(res.Ready) != 0 || strings.Join(res.Blocked, ",") != "p1" {
			t.Errorf("ready %v blocked %v, want none and [p1]: unresolved findings remain", res.Ready, res.Blocked)
		}
	})
}

// TestShipResumeStableCallPaths (C3): when packet 0's implement fails on run
// 1 and packet 1 completes review/fix/recheck, a resume that lets packet 0
// recover must replay packet 1's settled calls from the journal with zero
// extra executor calls for packet 1: every stage keeps fixed per-packet slots.
func TestShipResumeStableCallPaths(t *testing.T) {
	t.Parallel()

	argsJSON := `{
		"default_model": "opus",
		"packets": [
			{"id": "p0", "prompt": "A.", "paths": ["a"], "checks": ["ca"]},
			{"id": "p1", "prompt": "B.", "paths": ["b"], "checks": ["cb"]}
		],
		"review": {"members": [{"model": "astra"}, {"model": "neon"}]}
	}`
	outcomes := map[string]engine.DirectOutcome{
		"p0":     engine.DirectFailed("", "run-p0", "/wt/p0", "writer crashed"),
		"p1":     shipOk("run-p1", "/wt/p1", "b/y.go"),
		"fix-p1": shipOk("run-fix-p1", "/wt/p1-fix", "b/y.go", "b/z.go"),
	}
	reports := map[string]string{
		"review-p1-astra":  shipReviewReport("block", finding("F1", "P0", true, "b/y.go:1", "Bug")),
		"review-p1-neon":   shipReviewReport("approve"),
		"recheck-p1-astra": recheckReport("approve"),
	}
	h := newDirectRun(t, "ship.star", argsJSON, outcomes, reports, nil)
	res1 := decodeShip(t, h.run())
	if strings.Join(res1.Ready, ",") != "p1" || strings.Join(res1.Blocked, ",") != "p0" {
		t.Fatalf("run 1: ready %v blocked %v, want [p1] and [p0]", res1.Ready, res1.Blocked)
	}
	if !res1.Packets[1].Fixed || len(res1.Packets[1].Rechecks) != 1 {
		t.Fatalf("run 1: packet 1 %+v, want fixed with one recheck", res1.Packets[1])
	}
	// Packet 0 recovers on resume; packet 1 must replay from the journal.
	outcomes["p0"] = shipOk("run-p0", "/wt/p0", "a/x.go")
	reports["review-p0-astra"] = shipReviewReport("approve")
	reports["review-p0-neon"] = shipReviewReport("approve")
	res2 := decodeShip(t, h.resume())
	if strings.Join(res2.Ready, ",") != "p0,p1" || len(res2.Blocked) != 0 {
		t.Errorf("resume: ready %v blocked %v, want [p0 p1] and none", res2.Ready, res2.Blocked)
	}
	if !reflect.DeepEqual(res1.Packets[1], res2.Packets[1]) {
		t.Errorf("resume changed packet 1's settled entry:\n run1: %+v\nresume: %+v", res1.Packets[1], res2.Packets[1])
	}
	for _, c := range h.fake.directs {
		if strings.Contains(c.Label, "p1") {
			t.Errorf("resume redispatched packet 1 direct call %s", c.Label)
		}
	}
	for _, c := range h.fake.calls {
		if strings.Contains(c.Options.Label, "p1") {
			t.Errorf("resume redispatched packet 1 agent call %s", c.Options.Label)
		}
	}
	if n := len(h.fake.directs); n != 1 {
		t.Errorf("resume made %d direct calls, want exactly packet 0's implement retry", n)
	}
	if n := len(h.fake.calls); n != 2 {
		t.Errorf("resume made %d agent calls, want exactly packet 0's two reviews", n)
	}
}

// TestShipFinalReceiptOverlaps (C8): overlaps are computed from the final
// receipts, so files introduced by a fix round are reported even when the
// initial receipts shared nothing.
func TestShipFinalReceiptOverlaps(t *testing.T) {
	t.Parallel()

	argsJSON := `{
		"default_model": "opus",
		"packets": [
			{"id": "p1", "prompt": "A.", "paths": ["a"], "checks": ["ca"]},
			{"id": "p2", "prompt": "B.", "paths": ["b"], "checks": ["cb"]}
		],
		"review": {"members": [{"model": "astra"}, {"model": "neon"}]}
	}`
	outcomes := map[string]engine.DirectOutcome{
		"p1":     shipOk("run-p1", "/wt/p1", "a/x.go"),
		"p2":     shipOk("run-p2", "/wt/p2", "b/y.go", "shared.go"),
		"fix-p1": shipOk("run-fix-p1", "/wt/p1-fix", "a/x.go", "shared.go"),
	}
	reports := map[string]string{
		"review-p1-astra":  shipReviewReport("block", finding("F1", "P0", true, "a/x.go:1", "Bug")),
		"review-p1-neon":   shipReviewReport("approve"),
		"review-p2-astra":  shipReviewReport("approve"),
		"review-p2-neon":   shipReviewReport("approve"),
		"recheck-p1-astra": recheckReport("approve"),
	}
	h := newDirectRun(t, "ship.star", argsJSON, outcomes, reports, nil)
	res := decodeShip(t, h.run())
	if strings.Join(res.Ready, ",") != "p1,p2" || len(res.Blocked) != 0 {
		t.Fatalf("ready %v blocked %v, want [p1 p2] and none", res.Ready, res.Blocked)
	}
	want := []shipOverlap{{Packets: []string{"p1", "p2"}, Files: []string{"shared.go"}}}
	if !reflect.DeepEqual(res.Overlaps, want) {
		t.Errorf("overlaps %+v, want %+v (from the final receipts)", res.Overlaps, want)
	}
}

// TestShipMissingReviewerFailClosed (C4): every configured review member is
// required. One of two reviewers returning None on an otherwise clean pass
// must block the packet, not mark it ready (the old fail-open bug).
func TestShipMissingReviewerFailClosed(t *testing.T) {
	t.Parallel()

	argsJSON := `{
		"default_model": "opus",
		"packets": [{"id": "p1", "prompt": "A.", "paths": ["a"], "checks": ["ca"]}],
		"review": {"members": [{"model": "astra"}, {"model": "neon"}]}
	}`
	outcomes := map[string]engine.DirectOutcome{"p1": shipOk("run-p1", "/wt/p1", "a/x.go")}
	t.Run("one of two reviewers returns None on clean pass", func(t *testing.T) {
		reports := map[string]string{
			"review-p1-astra": shipReviewReport("approve"),
		}
		statuses := map[string]engine.Status{"review-p1-neon": engine.StatusFailed}
		h := newDirectRun(t, "ship.star", argsJSON, outcomes, reports, statuses)
		res := decodeShip(t, h.run())
		if len(res.Ready) != 0 || strings.Join(res.Blocked, ",") != "p1" {
			t.Errorf("ready %v blocked %v, want none and [p1] (missing reviewer fails closed)", res.Ready, res.Blocked)
		}
		p := res.Packets[0]
		if p.Status != "blocked" || len(p.MissingMembers) != 1 || p.MissingMembers[0] != "neon" {
			t.Errorf("packet %+v, want blocked with missing_members=[neon]", p)
		}
	})
	t.Run("one missing reviewer after fix stays blocked", func(t *testing.T) {
		argsJSON, outcomes, reports := shipFixScenario()
		// astra raises the blocking P0; neon returns None during R1.
		statuses := map[string]engine.Status{"review-p1-neon": engine.StatusFailed}
		h := newDirectRun(t, "ship.star", argsJSON, outcomes, reports, statuses)
		res := decodeShip(t, h.run())
		if len(res.Ready) != 0 || strings.Join(res.Blocked, ",") != "p1" {
			t.Errorf("ready %v blocked %v, want none and [p1] (missing R1 reviewer blocks even after fix)", res.Ready, res.Blocked)
		}
		p := res.Packets[0]
		if p.Status != "blocked" || len(p.MissingMembers) == 0 {
			t.Errorf("packet %+v, want blocked with non-empty missing_members", p)
		}
	})
}

// TestShipConsistentClearance (C5): _consistent() rejects contradictory
// verdict-vs-findings replies, and a panel where every member answered
// consistently with zero blocking findings clears as ready (no deadlock).
func TestShipConsistentClearance(t *testing.T) {
	t.Parallel()

	argsJSON := `{
		"default_model": "opus",
		"packets": [{"id": "p1", "prompt": "A.", "paths": ["a"], "checks": ["ca"]}],
		"review": {"members": [{"model": "astra"}, {"model": "neon"}]}
	}`
	outcomes := map[string]engine.DirectOutcome{"p1": shipOk("run-p1", "/wt/p1", "a/x.go")}
	t.Run("approve with a blocking finding is inconsistent", func(t *testing.T) {
		// max_fix_rounds=0 isolates the consistency check: the P0 finding would
		// otherwise trigger a fix round, but the inconsistent approve must block.
		noFix := strings.Replace(argsJSON, `"packets":`, `"max_fix_rounds": 0, "packets":`, 1)
		reports := map[string]string{
			"review-p1-astra": shipReviewReport("approve", finding("F1", "P0", true, "a/x.go:1", "Critical")),
			"review-p1-neon":  shipReviewReport("approve"),
		}
		h := newDirectRun(t, "ship.star", noFix, outcomes, reports, nil)
		res := decodeShip(t, h.run())
		if len(res.Ready) != 0 || strings.Join(res.Blocked, ",") != "p1" {
			t.Errorf("ready %v blocked %v, want none and [p1] (approve+P0 is inconsistent)", res.Ready, res.Blocked)
		}
		p := res.Packets[0]
		if len(p.InconsistentMembers) != 1 || p.InconsistentMembers[0] != "astra" {
			t.Errorf("packet %+v, want inconsistent_members=[astra]", p)
		}
	})
	t.Run("all non-blocking findings with approve verdicts clears ready", func(t *testing.T) {
		reports := map[string]string{
			"review-p1-astra": shipReviewReport("approve", finding("F1", "P2", false, "a/x.go:10", "Naming")),
			"review-p1-neon":  shipReviewReport("approve", finding("F2", "P1", false, "a/x.go:20", "Minor")),
		}
		h := newDirectRun(t, "ship.star", argsJSON, outcomes, reports, nil)
		res := decodeShip(t, h.run())
		if strings.Join(res.Ready, ",") != "p1" || len(res.Blocked) != 0 {
			t.Errorf("ready %v blocked %v, want [p1] and none (zero blocking + all consistent = clean)", res.Ready, res.Blocked)
		}
		p := res.Packets[0]
		if len(p.MissingMembers) != 0 || len(p.InconsistentMembers) != 0 || len(p.BlockingFindings) != 0 || len(p.BacklogFindings) != 2 {
			t.Errorf("packet %+v, want ready with 2 backlog findings and no missing/inconsistent", p)
		}
	})
	t.Run("changes_requested with only non-blocking findings is inconsistent", func(t *testing.T) {
		reports := map[string]string{
			"review-p1-astra": shipReviewReport("changes_requested", finding("F1", "P2", false, "a/x.go:10", "Naming")),
			"review-p1-neon":  shipReviewReport("approve"),
		}
		h := newDirectRun(t, "ship.star", argsJSON, outcomes, reports, nil)
		res := decodeShip(t, h.run())
		if len(res.Ready) != 0 || strings.Join(res.Blocked, ",") != "p1" {
			t.Errorf("ready %v blocked %v, want none and [p1] (changes_requested with zero blocking is inconsistent)", res.Ready, res.Blocked)
		}
		p := res.Packets[0]
		if len(p.InconsistentMembers) != 1 || p.InconsistentMembers[0] != "astra" {
			t.Errorf("packet %+v, want inconsistent_members=[astra]", p)
		}
	})
}

// TestShipRecheckPromptDelta (C6): the recheck prompt instructs the reviewer
// to inspect the worktree-to-worktree delta across the union of changed
// files (not a commit range), lists both file sets explicitly, and scopes
// the audit to modified hunks plus their enclosing functions.
func TestShipRecheckPromptDelta(t *testing.T) {
	t.Parallel()

	argsJSON, outcomes, reports := shipFixScenario()
	h := newDirectRun(t, "ship.star", argsJSON, outcomes, reports, nil)
	res := decodeShip(t, h.run())
	if strings.Join(res.Ready, ",") != "p1" {
		t.Fatalf("ready %v blocked %v, want [p1]", res.Ready, res.Blocked)
	}
	by := reviewByLabel(h.fake.calls)
	for _, label := range []string{"recheck-p1-astra", "recheck-p1-neon"} {
		c, ok := by[label]
		if !ok {
			t.Fatalf("no recheck call labeled %s", label)
		}
		for _, part := range []string{
			"Prior worktree: /wt/p1",
			"Replacement worktree: /wt/p1-fix",
			"uncommitted + untracked files, NOT commits",
			"Prior worktree changed files: a/x.go",
			"Replacement worktree changed files: a/x.go, a/y.go",
			"enclosing function",
			"Do NOT re-audit untouched files",
			"Do NOT re-run the full test suite",
			"never stamps PR merges",
		} {
			if !strings.Contains(c.Prompt, part) {
				t.Errorf("%s prompt misses %q:\n%s", label, part, c.Prompt)
			}
		}
	}
}

// TestShipFlatPacket (Friction #2): a flat single-packet one-liner is
// normalized into one packets entry before dispatch, so its paths/checks
// inherit nothing and its optional model/effort/id apply, while flat keys
// mixed with packets fail closed.
func TestShipFlatPacket(t *testing.T) {
	t.Parallel()

	argsJSON := `{
		"default_model": "opus",
		"default_effort": "high",
		"prompt": "Implement the fee change.",
		"paths": ["a"],
		"checks": ["make a"],
		"model": "model-a",
		"id": "flatpkt",
		"review": {"members": [{"model": "model-b", "role": "Reviewer"}]}
	}`
	outcomes := map[string]engine.DirectOutcome{"flatpkt": shipOk("run-p1", "/wt/p1", "a/x.go")}
	reports := map[string]string{"review-flatpkt-model-b": shipReviewReport("approve")}
	h := newDirectRun(t, "ship.star", argsJSON, outcomes, reports, nil)
	res := decodeShip(t, h.run())
	if strings.Join(res.Ready, ",") != "flatpkt" || len(res.Blocked) != 0 {
		t.Fatalf("ready %v blocked %v, want [flatpkt] and none", res.Ready, res.Blocked)
	}
	d := h.fake.directs[0]
	if d.Label != "flatpkt" || d.Prompt != "Implement the fee change." {
		t.Errorf("flat implement call: label %q prompt %q", d.Label, d.Prompt)
	}
	if got := d.Direct.Checks(); len(got) != 1 || got[0] != "make a" {
		t.Errorf("checks %v, want the flat checks", got)
	}
	if d.Route.Model != "model-a" || d.Route.Effort != "high" {
		t.Errorf("model %q effort %q, want the flat model override model-a and the default effort high", d.Route.Model, d.Route.Effort)
	}
	if got := d.Direct.Paths(); len(got) != 1 || got[0] != "a" {
		t.Errorf("paths %v, want the flat paths [a]", got)
	}
	// Flat keys mixed with packets fail before any dispatch.
	for _, tc := range []struct{ name, argsJSON, want string }{
		{"ignore_globs mixes", `{"default_model": "opus", "ignore_globs": ["*.log"], "packets": [{"id": "p1", "prompt": "B.", "paths": ["a"], "checks": ["c"]}], "review": {"members": [{"model": "model-b"}]}}`, "cannot be mixed with packets"},
		{"prompt mixes", `{"default_model": "opus", "prompt": "A.", "packets": [{"id": "p1", "prompt": "B.", "paths": ["a"], "checks": ["c"]}], "review": {"members": [{"model": "model-b"}]}}`, "cannot be mixed with packets"},
		{"paths mixes", `{"default_model": "opus", "paths": ["a"], "packets": [{"id": "p1", "prompt": "B.", "paths": ["a"], "checks": ["c"]}], "review": {"members": [{"model": "model-b"}]}}`, "cannot be mixed with packets"},
		{"id mixes", `{"default_model": "opus", "id": "x", "packets": [{"id": "p1", "prompt": "B.", "paths": ["a"], "checks": ["c"]}], "review": {"members": [{"model": "model-b"}]}}`, "cannot be mixed with packets"},
		{"flat without paths", `{"default_model": "opus", "prompt": "A.", "checks": ["c"], "review": {"members": [{"model": "model-b"}]}}`, "needs a non-empty paths list"},
		{"flat without checks", `{"default_model": "opus", "prompt": "A.", "paths": ["a"], "review": {"members": [{"model": "model-b"}]}}`, "needs a non-empty checks list"},
		{"flat empty prompt", `{"default_model": "opus", "prompt": "", "paths": ["a"], "checks": ["c"], "review": {"members": [{"model": "model-b"}]}}`, "args needs a non-empty packets list or a flat prompt"},
		{"flat empty id", `{"default_model": "opus", "prompt": "A.", "paths": ["a"], "checks": ["c"], "id": "", "review": {"members": [{"model": "model-b"}]}}`, "args.id must be a non-empty string"},
		{"flat without model", `{"prompt": "A.", "paths": ["a"], "checks": ["c"], "review": {"members": [{"model": "model-b"}]}}`, "has no model and no default_model"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := newDirectRun(t, "ship.star", tc.argsJSON, nil, nil, nil)
			err := h.runErr()
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Errorf("err = %v, want it to contain %q", err, tc.want)
			}
			if n := h.fake.numCalls(); n != 0 {
				t.Errorf("invalid flat args dispatched %d calls, want 0", n)
			}
		})
	}
}

// TestShipAllowFallback: workhorse implement() calls (initial implement and
// fix) opt into allow_fallback=True; review and recheck agent() calls never do.
func TestShipAllowFallback(t *testing.T) {
	t.Parallel()
	argsJSON, outcomes, reports := shipFixScenario()
	h := newDirectRun(t, "ship.star", argsJSON, outcomes, reports, nil)
	h.run()
	if n := len(h.fake.directs); n != 2 {
		t.Fatalf("want 2 implement calls (implement + fix), got %d", n)
	}
	for _, d := range h.fake.directs {
		if !d.AllowFallback {
			t.Errorf("implement call %q AllowFallback = false, want true (workhorse opt-in)", d.Label)
		}
	}
	if n := len(h.fake.calls); n != 4 {
		t.Fatalf("want 4 agent calls (2 reviews + 2 rechecks), got %d", n)
	}
	for _, c := range h.fake.calls {
		if c.Options.AllowFallback {
			t.Errorf("agent call %q AllowFallback = true, want false (reviews/rechecks never opt in)", c.Options.Label)
		}
	}
}

// TestShipBlockReason: every packet entry carries an explicit block_reason:
// null when ready, and one of the four blocked causes otherwise.
func TestShipBlockReason(t *testing.T) {
	t.Parallel()

	t.Run("ready packet has null block_reason", func(t *testing.T) {
		t.Parallel()
		argsJSON := `{
			"default_model": "opus",
			"packets": [{"id": "p1", "prompt": "A.", "paths": ["a"], "checks": ["ca"]}],
			"review": {"members": [{"model": "astra"}]}
		}`
		outcomes := map[string]engine.DirectOutcome{"p1": shipOk("run-p1", "/wt/p1", "a/x.go")}
		reports := map[string]string{"review-p1-astra": shipReviewReport("approve")}
		h := newDirectRun(t, "ship.star", argsJSON, outcomes, reports, nil)
		res := decodeShip(t, h.run())
		p := res.Packets[0]
		if p.Status != "ready" {
			t.Fatalf("status %q, want ready", p.Status)
		}
		if p.BlockReason != nil {
			t.Errorf("block_reason = %q, want null for a ready packet", *p.BlockReason)
		}
	})

	t.Run("implement_failed", func(t *testing.T) {
		t.Parallel()
		argsJSON := `{
			"default_model": "opus",
			"packets": [{"id": "p1", "prompt": "A.", "paths": ["a"], "checks": ["ca"]}],
			"review": {"members": [{"model": "astra"}]}
		}`
		outcomes := map[string]engine.DirectOutcome{
			"p1": engine.DirectVerifyFailed("", "run-p1", "/wt/p1",
				engine.VerifyReceipt{Verdict: "fail", ScopeOK: true}, "check failed"),
		}
		h := newDirectRun(t, "ship.star", argsJSON, outcomes, nil, nil)
		res := decodeShip(t, h.run())
		p := res.Packets[0]
		if p.Status != "blocked" {
			t.Fatalf("status %q, want blocked", p.Status)
		}
		if p.BlockReason == nil || *p.BlockReason != "implement_failed" {
			t.Errorf("block_reason = %v, want implement_failed", p.BlockReason)
		}
	})

	t.Run("reviewer_failed", func(t *testing.T) {
		t.Parallel()
		argsJSON := `{
			"default_model": "opus",
			"packets": [{"id": "p1", "prompt": "A.", "paths": ["a"], "checks": ["ca"]}],
			"review": {"members": [{"model": "astra"}, {"model": "neon"}]}
		}`
		outcomes := map[string]engine.DirectOutcome{"p1": shipOk("run-p1", "/wt/p1", "a/x.go")}
		// astra approves; neon returns nothing (failed call): missing reviewer.
		reports := map[string]string{"review-p1-astra": shipReviewReport("approve")}
		statuses := map[string]engine.Status{"review-p1-neon": engine.StatusFailed}
		h := newDirectRun(t, "ship.star", argsJSON, outcomes, reports, statuses)
		res := decodeShip(t, h.run())
		p := res.Packets[0]
		if p.Status != "blocked" {
			t.Fatalf("status %q, want blocked", p.Status)
		}
		if p.BlockReason == nil || *p.BlockReason != "reviewer_failed" {
			t.Errorf("block_reason = %v, want reviewer_failed", p.BlockReason)
		}
	})

	t.Run("blocking_findings with max_fix_rounds zero", func(t *testing.T) {
		t.Parallel()
		argsJSON, outcomes, reports := shipFixScenario()
		argsJSON = strings.Replace(argsJSON, `"fix_model": "neon",`, `"max_fix_rounds": 0,`, 1)
		h := newDirectRun(t, "ship.star", argsJSON, outcomes, reports, nil)
		res := decodeShip(t, h.run())
		p := res.Packets[0]
		if p.Status != "blocked" {
			t.Fatalf("status %q, want blocked", p.Status)
		}
		if p.BlockReason == nil || *p.BlockReason != "blocking_findings" {
			t.Errorf("block_reason = %v, want blocking_findings", p.BlockReason)
		}
	})

	t.Run("blocking_findings when fix itself failed", func(t *testing.T) {
		t.Parallel()
		argsJSON, outcomes, reports := shipFixScenario()
		outcomes["fix-p1"] = engine.DirectVerifyFailed("", "run-fix-p1", "/wt/p1-fix",
			engine.VerifyReceipt{Verdict: "fail", ScopeOK: true, ChangedFiles: []string{"a/x.go"}}, "check failed")
		h := newDirectRun(t, "ship.star", argsJSON, outcomes, reports, nil)
		res := decodeShip(t, h.run())
		p := res.Packets[0]
		if p.Status != "blocked" {
			t.Fatalf("status %q, want blocked", p.Status)
		}
		if p.BlockReason == nil || *p.BlockReason != "blocking_findings" {
			t.Errorf("block_reason = %v, want blocking_findings (fix failed)", p.BlockReason)
		}
	})

	t.Run("recheck_unresolved", func(t *testing.T) {
		t.Parallel()
		argsJSON, outcomes, reports := shipFixScenario()
		// Fix passes but a raising reviewer rejects the recheck.
		reports["recheck-p1-neon"] = recheckReport("changes_requested", "F3")
		h := newDirectRun(t, "ship.star", argsJSON, outcomes, reports, nil)
		res := decodeShip(t, h.run())
		p := res.Packets[0]
		if p.Status != "blocked" {
			t.Fatalf("status %q, want blocked", p.Status)
		}
		if p.BlockReason == nil || *p.BlockReason != "recheck_unresolved" {
			t.Errorf("block_reason = %v, want recheck_unresolved", p.BlockReason)
		}
	})
}

// TestShipReviewIgnoresUnconstrainedCounts: ship's REVIEW_SCHEMA and
// _integrated_schema constrain only verdict and findings, so a reviewer reply
// that also carries an unconstrained "counts" object (empty, malformed, or
// simply extra) must never be indexed and must never crash or pass as
// inconsistent. `consistent_review`'s counts reconciliation is opt-in and only
// council — whose REVIEW schema defines that object — turns it on.
func TestShipReviewIgnoresUnconstrainedCounts(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct{ name, extra string }{
		{"empty counts object", `, "counts": {}`},
		{"malformed counts object", `, "counts": {"p0": "x"}`},
		{"counts disagreeing with the findings", `, "counts": {"p0": 9, "p1": 9, "p2": 9}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			argsJSON := `{
				"default_model": "opus",
				"packets": [{"id": "p1", "prompt": "A.", "paths": ["a"], "checks": ["ca"]}],
				"review": {"members": [{"model": "astra"}, {"model": "neon"}]}
			}`
			outcomes := map[string]engine.DirectOutcome{"p1": shipOk("run-p1", "/wt/p1", "a/x.go")}
			reports := map[string]string{
				"review-p1-astra": "Review.\n\n```json\n" + `{"verdict": "approve", "findings": []` + tc.extra + `}` + "\n```\n",
				"review-p1-neon":  shipReviewReport("approve"),
			}
			h := newDirectRun(t, "ship.star", argsJSON, outcomes, reports, nil)
			res := decodeShip(t, h.run())
			if strings.Join(res.Ready, ",") != "p1" || len(res.Blocked) != 0 {
				t.Fatalf("ready %v blocked %v, want [p1] and none: an extra counts object must not change the verdict", res.Ready, res.Blocked)
			}
			if len(res.Packets[0].InconsistentMembers) != 0 {
				t.Errorf("inconsistent_members = %v, want none: ship does not constrain counts", res.Packets[0].InconsistentMembers)
			}
		})
	}
}

// shipPeerArgs is a three-member per_packet manifest with peer checking on:
// one dissenter (astra) raises a blocking P1, neon and grok are the two
// cross-family peers under check_mode "disputed".
func shipPeerArgs(extra string) string {
	return `{
		"default_model": "opus",
		"packets": [{"id": "p1", "prompt": "A.", "paths": ["a"], "checks": ["ca"]}],
		"review": {"members": [{"model": "astra"}, {"model": "neon"}, {"model": "grok"}], "check_mode": "disputed"` + extra + `}
	}`
}

// shipPeerReports is the R1 round of shipPeerArgs: astra blocks on one P1,
// the other two approve (so the dissolved checkers are both non-authors).
func shipPeerReports() map[string]string {
	return map[string]string{
		"review-p1-astra": shipReviewReport("changes_requested", finding("F1", "P1", true, "a/x.go:1", "Race on counter")),
		"review-p1-neon":  shipReviewReport("approve"),
		"review-p1-grok":  shipReviewReport("approve"),
	}
}

// TestShipPeerChecksDisputed covers the calibrated adjudication under
// review.scope "per_packet": a lone dissenter's blocking P1 is checked by two
// distinct peer families, a refuted P1 never triggers a fix round, an upheld
// one does, and a checker that never answered leaves the gate incomplete and
// the packet blocked (fail closed).
func TestShipPeerChecksDisputed(t *testing.T) {
	t.Parallel()

	outcomes := map[string]engine.DirectOutcome{
		"p1":     shipOk("run-p1", "/wt/p1", "a/x.go"),
		"fix-p1": shipOk("run-fix-p1", "/wt/p1-fix", "a/x.go"),
	}
	peerRefute := checkReport(checkResultJSON("p1-C1", "refuted", false, "ev"))
	peerUphold := checkReport(checkResultJSON("p1-C1", "upheld", true, "ev"))

	t.Run("both peers refute so the P1 clears without a fix", func(t *testing.T) {
		t.Parallel()
		shipPeerRefuteClears(t, outcomes, peerRefute)
	})

	t.Run("both peers uphold so the fix and recheck run", func(t *testing.T) {
		t.Parallel()
		shipPeerUpholdFixes(t, outcomes, peerUphold)
	})

	t.Run("a missed peer checker leaves the gate incomplete and the packet blocked", func(t *testing.T) {
		t.Parallel()
		shipPeerMissedBlocks(t, outcomes, peerUphold)
	})
}

// shipPeerRefuteClears runs the two-peer refutation: the P1 never triggers a
// fix round, and the packet clears on the refuted verdict.
func shipPeerRefuteClears(t *testing.T, outcomes map[string]engine.DirectOutcome, peerRefute string) {
	t.Helper()
	reports := shipPeerReports()
	reports["check:p1:neon:b1"] = peerRefute
	reports["check:p1:grok:b1"] = peerRefute
	h := newDirectRun(t, "ship.star", shipPeerArgs(""), outcomes, reports, nil)
	res := decodeShip(t, h.run())
	if strings.Join(res.Ready, ",") != "p1" || len(res.Blocked) != 0 {
		t.Fatalf("ready %v blocked %v, want [p1] and none (refuted P1 does not block)", res.Ready, res.Blocked)
	}
	p := res.Packets[0]
	if p.Fixed || len(p.BlockingFindings) != 0 || len(p.BacklogFindings) != 0 {
		t.Errorf("packet %+v, want unfixed with the refuted finding in neither list", p)
	}
	if p.ReviewGate == nil || p.ReviewGate.Status != "pass" || len(p.ReviewGate.Refuted) != 1 || p.ReviewGate.Refuted[0] != "p1-C1" {
		t.Errorf("review_gate %+v, want pass with the refuted cid", p.ReviewGate)
	}
	// Two peers, then the verdict clears: one implement call, no fix, no recheck.
	if n := len(h.fake.directs); n != 1 {
		t.Errorf("direct calls = %d, want 1 (no fix after a refutation)", n)
	}
	by := reviewByLabel(h.fake.calls)
	for _, label := range []string{"check:p1:neon:b1", "check:p1:grok:b1"} {
		c, ok := by[label]
		if !ok {
			t.Fatalf("no checker call %s; calls: %v", label, by)
		}
		if c.Options.Artifact != "" || c.Options.AllowFallback {
			t.Errorf("%s options %+v, want no artifact and no allow_fallback", label, c.Options)
		}
		for _, want := range []string{"Checking findings raised by the review of packet p1.", "Worktree: /wt/p1", "a/x.go", "p1-C1 (P1 at a/x.go:1): Race on counter"} {
			if !strings.Contains(c.Prompt, want) {
				t.Errorf("%s prompt misses %q:\n%s", label, want, c.Prompt)
			}
		}
	}
	if c := by["check:p1:neon:b1"]; c.Options.Model != "neon" || c.Options.BaseSHA != "" {
		t.Errorf("checker call model %q base %q, want neon and no base", c.Options.Model, c.Options.BaseSHA)
	}
	if !strings.Contains(h.progress.String(), "phase: check\n") {
		t.Errorf("progress %q misses the check phase", h.progress.String())
	}
}

// shipPeerUpholdFixes runs the two-peer upholding: the surviving blocker
// triggers its fix round, and only its author rechecks it.
func shipPeerUpholdFixes(t *testing.T, outcomes map[string]engine.DirectOutcome, peerUphold string) {
	t.Helper()
	reports := shipPeerReports()
	reports["check:p1:neon:b1"] = peerUphold
	reports["check:p1:grok:b1"] = peerUphold
	reports["recheck-p1-astra"] = recheckReport("approve")
	h := newDirectRun(t, "ship.star", shipPeerArgs(""), outcomes, reports, nil)
	res := decodeShip(t, h.run())
	if strings.Join(res.Ready, ",") != "p1" || len(res.Blocked) != 0 {
		t.Fatalf("ready %v blocked %v, want [p1] and none", res.Ready, res.Blocked)
	}
	p := res.Packets[0]
	if !p.Fixed || len(p.BlockingFindings) != 1 || p.BlockingFindings[0].CID != "p1-C1" || p.ReviewGate.Status != "block" {
		t.Errorf("packet %+v, want fixed with the surviving P1 as blocking", p)
	}
	// Only the surviving blocker's author is rechecked.
	if _, ok := reviewByLabel(h.fake.calls)["recheck-p1-astra"]; !ok {
		t.Error("no recheck for the author that raised the surviving finding")
	}
	for label := range reviewByLabel(h.fake.calls) {
		if strings.HasPrefix(label, "recheck-p1-") && label != "recheck-p1-astra" {
			t.Errorf("unexpected recheck %s for a member that raised nothing", label)
		}
	}
	if _, ok := directByLabel(h.fake.directs)["fix-p1"]; !ok {
		t.Error("no fix call after both peers upheld the blocking finding")
	}
}

// shipPeerMissedBlocks runs the missed-checker path: the gate stays incomplete
// and the packet blocks with block_reason "reviewer_failed".
func shipPeerMissedBlocks(t *testing.T, outcomes map[string]engine.DirectOutcome, peerUphold string) {
	t.Helper()
	reports := shipPeerReports()
	reports["check:p1:neon:b1"] = peerUphold
	statuses := map[string]engine.Status{"check:p1:grok:b1": engine.StatusFailed}
	h := newDirectRun(t, "ship.star", shipPeerArgs(""), outcomes, reports, statuses)
	res := decodeShip(t, h.run())
	if len(res.Ready) != 0 || strings.Join(res.Blocked, ",") != "p1" {
		t.Fatalf("ready %v blocked %v, want none and [p1] (incomplete gate fails closed)", res.Ready, res.Blocked)
	}
	p := res.Packets[0]
	if p.BlockReason == nil || *p.BlockReason != "reviewer_failed" {
		t.Errorf("block_reason = %v, want reviewer_failed for an incomplete gate", p.BlockReason)
	}
	if p.ReviewGate == nil || p.ReviewGate.Status != "incomplete" || len(p.ReviewGate.Unchecked) != 1 {
		t.Errorf("review_gate %+v, want incomplete with one unchecked cid", p.ReviewGate)
	}
	if n := len(h.fake.directs); n != 1 {
		t.Errorf("direct calls = %d, want 1 (no fix on an incomplete gate)", n)
	}
}

// TestShipDisputedTwoFamilyRosterNeverClears (R2-1): under check_mode
// "disputed" a lone dissenter's blocking P1 needs TWO DISTINCT peer families.
// A two-member ship roster (`[astra, neon]`) has only ONE eligible peer, so that
// peer's refutation must never retire the finding or clear the packet: the
// blocker keeps its author's blocking flag, the fix round runs, and the packet
// cannot land ready on a single peer's word.
func TestShipDisputedTwoFamilyRosterNeverClears(t *testing.T) {
	t.Parallel()

	argsJSON := `{
		"default_model": "opus",
		"packets": [{"id": "p1", "prompt": "A.", "paths": ["a"], "checks": ["ca"]}],
		"review": {"members": [{"model": "astra"}, {"model": "neon"}], "check_mode": "disputed"}
	}`
	outcomes := map[string]engine.DirectOutcome{
		"p1":     shipOk("run-p1", "/wt/p1", "a/x.go"),
		"fix-p1": shipOk("run-fix-p1", "/wt/p1-fix", "a/x.go"),
	}
	for _, tc := range []struct {
		name     string
		verdict  string
		blocking bool
	}{
		{"the lone peer refutes", "refuted", false},
		{"the lone peer downgrades", "upheld", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			reports := map[string]string{
				// astra dissents with a blocking P1; neon approves, so astra's
				// finding wants two peer families but only neon is eligible.
				"review-p1-astra":  shipReviewReport("changes_requested", finding("F1", "P1", true, "a/x.go:1", "Race on counter")),
				"review-p1-neon":   shipReviewReport("approve"),
				"check:p1:neon:b1": checkReport(checkResultJSON("p1-C1", tc.verdict, tc.blocking, "evN")),
				// The fix and recheck are only reached because the blocker
				// survived; canned so a mutation that clears it fails on the
				// assertions below instead of a missing outcome.
				"recheck-p1-astra": recheckReport("changes_requested", "F1"),
			}
			h := newDirectRun(t, "ship.star", argsJSON, outcomes, reports, nil)
			res := decodeShip(t, h.run())
			if len(res.Ready) != 0 {
				t.Errorf("ready %v, want none: one peer cannot retire a two-family blocker", res.Ready)
			}
			p := res.Packets[0]
			if len(p.BlockingFindings) != 1 || p.BlockingFindings[0].CID != "p1-C1" {
				t.Errorf("blocking_findings %+v, want the surviving p1-C1 blocker", p.BlockingFindings)
			}
			if p.ReviewGate == nil || p.ReviewGate.Status != "block" || len(p.ReviewGate.Unchecked) != 0 {
				t.Errorf("review_gate %+v, want block with nothing unchecked", p.ReviewGate)
			}
			if _, ok := directByLabel(h.fake.directs)["fix-p1"]; !ok {
				t.Error("no fix-p1 after the two-family blocker survived a lone peer's word")
			}
		})
	}
}

// TestShipUnansweredNonBlockingCheckerBlocksFix (R2-2): ANY assigned checker
// that missed leaves the gate incomplete, so an untouched non-blocking P1 under
// check_all_p1 cannot let a blocking P1's fix run while that checker's verdict
// is still unknown — a retry on resume could promote it, changing the fix
// prompt and its replay key. Run 1 blocks without a fix; on resume the checker
// answers "upheld blocking", the P1 is promoted, and the fix runs ONCE
// carrying both findings.
func TestShipUnansweredNonBlockingCheckerBlocksFix(t *testing.T) {
	t.Parallel()

	argsJSON := `{
		"default_model": "opus",
		"packets": [{"id": "p1", "prompt": "A.", "paths": ["a"], "checks": ["ca"]}],
		"review": {"members": [{"model": "astra"}, {"model": "neon"}, {"model": "grok"}],
			"check_mode": "all", "check_all_p1": true, "check_batch_size": 1}
	}`
	outcomes := map[string]engine.DirectOutcome{
		"p1":     shipOk("run-p1", "/wt/p1", "a/x.go"),
		"fix-p1": shipOk("run-fix-p1", "/wt/p1-fix", "a/x.go"),
	}
	reports := map[string]string{
		// astra raises a blocking P1 AND a non-blocking P1; check_all_p1 opts
		// the second into checking too. Each finding gets its own batch
		// (check_batch_size 1), so a checker that misses isolates one cid.
		"review-p1-astra": shipReviewReport("changes_requested", finding("F1", "P1", true, "a/x.go:1", "Race on counter"), finding("F2", "P1", false, "a/x.go:9", "Rare edge case")),
		"review-p1-neon":  shipReviewReport("approve"),
		"review-p1-grok":  shipReviewReport("approve"),
		// check_batch_size 1 gives each checker ONE finding: neon checks the
		// blocking p1-C1, grok checks the non-blocking p1-C2.
		"check:p1:neon:b1": checkReport(checkResultJSON("p1-C1", "upheld", true, "evN")),
	}
	// Run 1: grok's checker on the NON-blocking P1 (p1-C2) never answers.
	statuses := map[string]engine.Status{"check:p1:grok:b1": engine.StatusFailed}
	h := newDirectRun(t, "ship.star", argsJSON, outcomes, reports, statuses)
	res1 := decodeShip(t, h.run())
	p1 := res1.Packets[0]
	if p1.ReviewGate == nil || p1.ReviewGate.Status != "incomplete" {
		t.Fatalf("run 1 review_gate %+v, want incomplete (a missed checker on a non-blocking P1 still leaves the round unsettled)", p1.ReviewGate)
	}
	if len(p1.ReviewGate.Unchecked) != 1 || p1.ReviewGate.Unchecked[0] != "p1-C2" {
		t.Errorf("run 1 unchecked %v, want [p1-C2]", p1.ReviewGate.Unchecked)
	}
	if p1.Status != "blocked" || p1.BlockReason == nil || *p1.BlockReason != "reviewer_failed" {
		t.Errorf("run 1 packet %+v, want blocked reviewer_failed", p1)
	}
	for _, d := range h.fake.directs {
		if strings.HasPrefix(d.Label, "fix-") {
			t.Errorf("run 1 dispatched %s although an assigned checker missed, want no fix", d.Label)
		}
	}

	// Resume: grok answers "upheld blocking", promoting p1-C2 to blocking. The
	// fix now runs ONCE carrying BOTH findings, and astra's recheck clears it.
	reports["check:p1:grok:b1"] = checkReport(checkResultJSON("p1-C2", "upheld", true, "evG"))
	reports["recheck-p1-astra"] = recheckReport("approve")
	delete(h.fake.statuses, "check:p1:grok:b1")
	res2 := decodeShip(t, h.resume())
	p2 := res2.Packets[0]
	if len(p2.BlockingFindings) != 2 {
		t.Errorf("resume blocking_findings %+v, want both findings (the promoted P1 included)", p2.BlockingFindings)
	}
	if p2.Status != "ready" {
		t.Errorf("resume packet status %q block_reason %v, want ready after the fix and recheck", p2.Status, p2.BlockReason)
	}
	fix, ok := directByLabel(h.fake.directs)["fix-p1"]
	if !ok {
		t.Fatal("resume never dispatched the fix, so the promotion is unobservable")
	}
	for _, want := range []string{"Race on counter", "Rare edge case"} {
		if !strings.Contains(fix.Prompt, want) {
			t.Errorf("fix prompt misses %q:\n%s", want, fix.Prompt)
		}
	}
}

// TestShipPeerChecksOptIn: an omitted review.check_mode and review.check
// resolve to "off", so a manifest that names neither dispatches exactly the
// calls (and returns the same bytes as) an explicit check_mode "off" — the
// backward-compatibility contract every pre-existing ship manifest relies on.
func TestShipPeerChecksOptIn(t *testing.T) {
	t.Parallel()

	outcomes := map[string]engine.DirectOutcome{"p1": shipOk("run-p1", "/wt/p1", "a/x.go")}
	// A blocking finding still triggers its fix round with checking off (no
	// checker is spent), which is how every manifest written before
	// review.check_mode existed behaved.
	reports := shipPeerReports()
	reports["fix-p1"] = "fix"
	reports["recheck-p1-astra"] = recheckReport("approve")
	outcomes["fix-p1"] = shipOk("run-fix-p1", "/wt/p1-fix", "a/x.go")
	base := `{
		"default_model": "opus",
		"packets": [{"id": "p1", "prompt": "A.", "paths": ["a"], "checks": ["ca"]}],
		"review": {"members": [{"model": "astra"}, {"model": "neon"}, {"model": "grok"}]` + `%s` + `}
	}`
	var results []json.RawMessage
	for _, extra := range []string{"", `, "check_mode": "off"`} {
		h := newDirectRun(t, "ship.star", strings.Replace(base, "%s", extra, 1), outcomes, reports, nil)
		results = append(results, h.run())
		if n := len(h.fake.calls); n != 4 {
			t.Errorf("args %q made %d agent calls, want 4 (3 reviews + 1 recheck, no checker)", extra, n)
		}
		if strings.Contains(h.progress.String(), "phase: check") {
			t.Errorf("args %q entered the check phase although checking is off", extra)
		}
	}
	if !bytes.Equal(results[0], results[1]) {
		t.Errorf("omitted check_mode differs from explicit off:\n omitted: %s\nexplicit: %s", results[0], results[1])
	}
	// check: false contradicting an explicit check_mode fails before any
	// dispatch; check: true is the "disputed" shorthand.
	h := newDirectRun(t, "ship.star", strings.Replace(base, "%s", `, "check": false, "check_mode": "all"`, 1), outcomes, reports, nil)
	err := h.runErr()
	if err == nil || !strings.Contains(err.Error(), "conflicts with check_mode") {
		t.Errorf("err = %v, want the check/check_mode conflict refusal", err)
	}
	if n := h.fake.numCalls(); n != 0 {
		t.Errorf("conflicting args dispatched %d calls, want 0", n)
	}
}

// TestShipReviewBarArgs: the optional review.threat_model and review.deferred
// reach every reviewer, checker and recheck prompt, and fail upfront when
// malformed.
func TestShipReviewBarArgs(t *testing.T) {
	t.Parallel()

	const threat = "Single-UID local CLI; repo-controlled hooks are P0."
	outcomes := map[string]engine.DirectOutcome{
		"p1":     shipOk("run-p1", "/wt/p1", "a/x.go"),
		"fix-p1": shipOk("run-fix-p1", "/wt/p1-fix", "a/x.go"),
	}
	reports := shipPeerReports()
	reports["check:p1:neon:b1"] = checkReport(checkResultJSON("p1-C1", "upheld", true, "ev"))
	reports["check:p1:grok:b1"] = checkReport(checkResultJSON("p1-C1", "upheld", true, "ev"))
	reports["recheck-p1-astra"] = recheckReport("approve")
	extra := `, "threat_model": ` + strconv.Quote(threat) +
		`, "deferred": [{"cid": "C7", "severity": "P2", "location": "a/x.go:9", "summary": "Naming nit", "reason": "backlogged"}]`
	h := newDirectRun(t, "ship.star", shipPeerArgs(extra), outcomes, reports, nil)
	res := decodeShip(t, h.run())
	if strings.Join(res.Ready, ",") != "p1" {
		t.Fatalf("ready %v blocked %v, want [p1]", res.Ready, res.Blocked)
	}
	by := reviewByLabel(h.fake.calls)
	for _, label := range []string{"review-p1-astra", "check:p1:neon:b1", "recheck-p1-astra"} {
		c, ok := by[label]
		if !ok {
			t.Fatalf("no call labeled %s", label)
		}
		for _, want := range []string{"Threat model:\n" + threat, "C7 P2 at a/x.go:9: Naming nit (reason: backlogged)"} {
			if !strings.Contains(c.Prompt, want) {
				t.Errorf("%s prompt misses %q:\n%s", label, want, c.Prompt)
			}
		}
	}
	for _, tc := range []struct{ name, extra, want string }{
		{"non-string threat_model", `, "threat_model": 5`, "threat_model must be a string"},
		{"deferred not a list", `, "deferred": "C7"`, "deferred must be a list"},
		{"deferred missing summary", `, "deferred": [{"location": "a/x.go:1"}]`, "non-empty location and summary"},
		{"bad check_mode", `, "check_mode": "bogus"`, "check_mode must be one of"},
		{"bad check_batch_size", `, "check_batch_size": 0`, "check_batch_size must be a positive integer"},
		{"non-bool check_all_p1", `, "check_all_p1": "yes"`, "check_all_p1 must be a boolean"},
		{"check true conflicts with check_mode off", `, "check_mode": "off", "check": true`, `check=true conflicts with check_mode="off"`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			bad := shipPeerArgs(tc.extra)
			// The bad option replaces the default disputed mode so each case
			// isolates its own refusal.
			bad = strings.Replace(bad, `, "check_mode": "disputed"`, "", 1)
			h := newDirectRun(t, "ship.star", bad, nil, nil, nil)
			err := h.runErr()
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Errorf("err = %v, want it to contain %q", err, tc.want)
			}
			if n := h.fake.numCalls(); n != 0 {
				t.Errorf("invalid args dispatched %d calls, want 0", n)
			}
		})
	}
}

// TestShipPeerChecksArePerPacketSlots: the check stage gives every packet its
// OWN fixed parallel() slot, so a packet whose reviewer never answered neither
// spends a sibling's checker nor silently skips the sibling's check. Both
// halves of the isolation contract are asserted here:
//   - packet p1, whose review is trustworthy and whose own P0 needs checking,
//     still gets its two peers and clears on their refutations — no unchecked
//     `fix-p1` is dispatched while a sibling is broken, and
//   - p2, whose reviewer is missing, spends no checker, blocks, and on resume
//     fills only its own slot — p1's settled checkers replay.
//
// Before the per-packet split, one missing reviewer skipped the whole wave:
// p1's P0 went unchecked yet its gate reported complete, dispatching a
// `fix-p1` that a later refutation on resume would orphan.
func TestShipPeerChecksArePerPacketSlots(t *testing.T) {
	t.Parallel()

	argsJSON := `{
		"default_model": "opus",
		"packets": [
			{"id": "p1", "prompt": "A.", "paths": ["a"], "checks": ["ca"]},
			{"id": "p2", "prompt": "B.", "paths": ["b"], "checks": ["cb"]}
		],
		"review": {"members": [{"model": "astra"}, {"model": "neon"}, {"model": "grok"}], "check_mode": "disputed"}
	}`
	outcomes := map[string]engine.DirectOutcome{
		"p1":     shipOk("run-p1", "/wt/p1", "a/x.go"),
		"p2":     shipOk("run-p2", "/wt/p2", "b/y.go"),
		"fix-p1": shipOk("run-fix-p1", "/wt/p1-fix", "a/x.go"),
		"fix-p2": shipOk("run-fix-p2", "/wt/p2-fix", "b/y.go"),
	}
	reports := map[string]string{
		// Both packets block on one P0 in R1, and both packets' peers refute it.
		"review-p1-astra":  shipReviewReport("block", finding("F1", "P0", true, "a/x.go:1", "Critical")),
		"review-p1-neon":   shipReviewReport("approve"),
		"review-p1-grok":   shipReviewReport("approve"),
		"review-p2-astra":  shipReviewReport("block", finding("F2", "P0", true, "b/y.go:1", "Critical")),
		"review-p2-neon":   shipReviewReport("approve"),
		"review-p2-grok":   shipReviewReport("approve"),
		"check:p1:neon:b1": checkReport(checkResultJSON("p1-C1", "refuted", false, "evN")),
		"check:p1:grok:b1": checkReport(checkResultJSON("p1-C1", "refuted", false, "evG")),
		"check:p2:neon:b1": checkReport(checkResultJSON("p2-C1", "refuted", false, "evN")),
		"check:p2:grok:b1": checkReport(checkResultJSON("p2-C1", "refuted", false, "evG")),
	}

	// Baseline: every reviewer answers, defining each packet's checker slots.
	baseline := newDirectRun(t, "ship.star", argsJSON, outcomes, reports, nil)
	baseline.run()
	wantPaths := map[string]string{}
	for _, c := range baseline.fake.calls {
		if strings.HasPrefix(c.Options.Label, "check:") {
			wantPaths[c.Options.Label] = c.Path
		}
	}
	if len(wantPaths) != 4 {
		t.Fatalf("baseline checker calls = %v, want 4 (two peers per packet)", wantPaths)
	}

	// Run 1: p2-astra returns None. p1 is untouched: its own P0 is checked and
	// refuted, so it lands ready with no fix; p2 spends no checker and blocks.
	statuses := map[string]engine.Status{"review-p2-astra": engine.StatusFailed}
	h := newDirectRun(t, "ship.star", argsJSON, outcomes, reports, statuses)
	res1 := decodeShip(t, h.run())
	if res1.Packets[0].Status != "ready" {
		t.Errorf("run 1 p1 = %+v, want ready (its own P0 was checked and refuted; a sibling's missing reviewer must not skip its checkers)", res1.Packets[0])
	}
	if res1.Packets[0].Fixed {
		t.Error("run 1 dispatched a fix for p1 while its own P0 was refuted while a sibling was broken")
	}
	p2 := res1.Packets[1]
	if p2.Status != "blocked" || p2.BlockReason == nil || *p2.BlockReason != "reviewer_failed" {
		t.Fatalf("run 1 p2 = %+v, want blocked reviewer_failed", p2)
	}
	for _, c := range h.fake.calls {
		if strings.HasPrefix(c.Options.Label, "check:p2:") {
			t.Errorf("run 1 spent a checker (%s) on a packet whose reviewer never answered", c.Options.Label)
		}
	}
	for _, d := range h.fake.directs {
		if strings.HasPrefix(d.Label, "fix-") {
			t.Errorf("run 1 dispatched %s, want no fix at all (both P0s were refuted or unchecked)", d.Label)
		}
	}

	// Resume: astra recovers. resume() swaps in a fresh executor, so every
	// recorded call below is one the resume dispatched: p1's settled checkers
	// must replay, and p2's fresh pair must land on the baseline slots.
	delete(h.fake.statuses, "review-p2-astra")
	res2 := decodeShip(t, h.resume())
	if strings.Join(res2.Ready, ",") != "p1,p2" || len(res2.Blocked) != 0 {
		t.Errorf("resume: ready %v blocked %v, want [p1 p2] and none", res2.Ready, res2.Blocked)
	}
	var resumeChecks []engine.Call
	for _, c := range h.fake.calls {
		if strings.HasPrefix(c.Options.Label, "check:p1:") {
			t.Errorf("resume re-dispatched settled checker %s, want a journal replay", c.Options.Label)
		}
		if strings.HasPrefix(c.Options.Label, "check:") {
			resumeChecks = append(resumeChecks, c)
		}
	}
	if len(resumeChecks) != 2 {
		t.Fatalf("resume dispatched %d checker calls, want 2 (p2's two peers)", len(resumeChecks))
	}
	for _, c := range resumeChecks {
		if want := wantPaths[c.Options.Label]; c.Path != want {
			t.Errorf("resume checker %s path %q, want the baseline slot %q", c.Options.Label, c.Path, want)
		}
	}
}

// TestShipPeerCheckSlotsStableAfterImplementRecovery: a packet that fails
// implement() on run 1 and recovers on resume must not shift a settled
// sibling's peer-check slots. One fixed check slot per packet is what makes
// that true: run 1 puts packet 1's own checkers in its slot and packet 0 spends
// none, so on resume packet 1's already-settled checks replay from the journal
// and packet 0's fresh checks land in its own empty slot.
func TestShipPeerCheckSlotsStableAfterImplementRecovery(t *testing.T) {
	t.Parallel()

	argsJSON := `{
		"default_model": "opus",
		"packets": [
			{"id": "p0", "prompt": "A.", "paths": ["a"], "checks": ["ca"]},
			{"id": "p1", "prompt": "B.", "paths": ["b"], "checks": ["cb"]}
		],
		"review": {"members": [{"model": "astra"}, {"model": "neon"}, {"model": "grok"}], "check_mode": "disputed"}
	}`
	outcomes := map[string]engine.DirectOutcome{
		"p0":     engine.DirectFailed("", "run-p0", "/wt/p0", "writer crashed"),
		"p1":     shipOk("run-p1", "/wt/p1", "b/y.go"),
		"fix-p0": shipOk("run-fix-p0", "/wt/p0-fix", "a/x.go"),
	}
	reports := map[string]string{
		"review-p1-astra":  shipReviewReport("block", finding("F2", "P1", true, "b/y.go:1", "Bug")),
		"review-p1-neon":   shipReviewReport("approve"),
		"review-p1-grok":   shipReviewReport("approve"),
		"check:p1:neon:b1": checkReport(checkResultJSON("p1-C1", "refuted", false, "evN")),
		"check:p1:grok:b1": checkReport(checkResultJSON("p1-C1", "refuted", false, "evG")),
	}
	h := newDirectRun(t, "ship.star", argsJSON, outcomes, reports, nil)
	res1 := decodeShip(t, h.run())
	if strings.Join(res1.Ready, ",") != "p1" || strings.Join(res1.Blocked, ",") != "p0" {
		t.Fatalf("run 1: ready %v blocked %v, want [p1] and [p0]", res1.Ready, res1.Blocked)
	}
	run1CheckPaths := map[string]string{}
	for _, c := range h.fake.calls {
		if strings.HasPrefix(c.Options.Label, "check:") {
			run1CheckPaths[c.Options.Label] = c.Path
		}
	}
	if len(run1CheckPaths) != 2 {
		t.Fatalf("run 1 checker calls = %v, want 2 (p1's two peers)", run1CheckPaths)
	}

	// p0 recovers on resume carrying a blocking P0 its peers uphold; p1's
	// already-settled checks replay with zero extra checker dispatches and
	// p0's fresh checkers land in its own slot.
	outcomes["p0"] = shipOk("run-p0", "/wt/p0", "a/x.go")
	reports["review-p0-astra"] = shipReviewReport("block", finding("F1", "P0", true, "a/x.go:1", "Critical"))
	reports["review-p0-neon"] = shipReviewReport("approve")
	reports["review-p0-grok"] = shipReviewReport("approve")
	reports["check:p0:neon:b1"] = checkReport(checkResultJSON("p0-C1", "upheld", true, "evN"))
	reports["check:p0:grok:b1"] = checkReport(checkResultJSON("p0-C1", "upheld", true, "evG"))
	reports["recheck-p0-astra"] = recheckReport("approve")
	res2 := decodeShip(t, h.resume())
	if strings.Join(res2.Ready, ",") != "p0,p1" || len(res2.Blocked) != 0 {
		t.Fatalf("resume: ready %v blocked %v, want [p0 p1] and none", res2.Ready, res2.Blocked)
	}
	// resume() swaps in a fresh executor: every call recorded now is one the
	// resume dispatched. p1's two settled checkers must NOT appear (they replay),
	// and p0's fresh pair must sit in packet 0's own check slot.
	resumeChecks := map[string]string{}
	for _, c := range h.fake.calls {
		if strings.HasPrefix(c.Options.Label, "check:") {
			resumeChecks[c.Options.Label] = c.Path
		}
	}
	for label := range resumeChecks {
		if strings.Contains(label, ":p1:") {
			t.Errorf("resume re-dispatched settled checker %s, want a journal replay", label)
		}
	}
	// The check stage is the third parallel frame (implement, review, check), so
	// packet 0's checkers occupy parallel2[0] and packet 1's parallel2[1].
	if len(resumeChecks) != 2 {
		t.Fatalf("resume checker calls = %v, want packet 0's 2 fresh checkers", resumeChecks)
	}
	for label, got := range resumeChecks {
		if !strings.Contains(label, ":p0:") || !strings.Contains(got, "parallel2[0]") {
			t.Errorf("resume checker %s path = %q, want packet 0's check slot parallel2[0]", label, got)
		}
	}
}
