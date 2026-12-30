package workflows

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/Shaance/drover/internal/engine"
)

// debateArgs is the full two-round scenario: two labelled members, one
// inheriting default_effort, plus a synthesizer whose label defaults to its
// model and which receives the args schema.
func debateArgs() string {
	return `{
		"prompt": "Decide: do we ship the retry policy change?",
		"default_effort": "high",
		"artifact_dir": "debate-out",
		"schema": ` + panelSchema + `,
		"members": [
			{"model": "opus", "role": "Proposer", "label": "prop"},
			{"model": "astra", "effort": "max", "role": "Opposer", "label": "opp"}
		],
		"synthesizer": {"model": "neon", "role": "Editor"}
	}`
}

// debateReports are the canned replies keyed by call label; every position
// text is distinctive so tests can prove who saw whose Round 1 output.
func debateReports() map[string]string {
	return map[string]string{
		"r1-prop": "POSITION-PROP-ALPHA: ship it now.",
		"r1-opp":  "POSITION-OPP-BETA: hold until the soak tests pass.",
		"r2-prop": "UPDATED-PROP: ship behind a flag.",
		"r2-opp":  "UPDATED-OPP: concede the flag idea.",
		"neon":    "Synthesis.\n\n```json\n{\"decision\": \"ship\", \"confidence\": 3}\n```\n",
	}
}

type debateEntry struct {
	Model    string          `json:"model"`
	Label    string          `json:"label"`
	Status   string          `json:"status"`
	Artifact *string         `json:"artifact"`
	Value    json.RawMessage `json:"value"`
}

type debateResult struct {
	Round1    []debateEntry `json:"round1"`
	Round2    []debateEntry `json:"round2"`
	Synthesis *debateEntry  `json:"synthesis"`
}

func decodeDebate(t *testing.T, result json.RawMessage) debateResult {
	t.Helper()
	var out debateResult
	if err := json.Unmarshal(result, &out); err != nil {
		t.Fatalf("result %s: %v", result, err)
	}
	return out
}

func entryText(t *testing.T, e debateEntry) string {
	t.Helper()
	var s string
	if err := json.Unmarshal(e.Value, &s); err != nil {
		t.Fatalf("entry %s value %s is not a string: %v", e.Label, e.Value, err)
	}
	return s
}

// TestDebateFullRounds: two blind Round 1 positions, a Round 2 that sees only
// the OTHER member's position, and a synthesizer that receives both rounds
// plus the args schema; artifacts are named r1-/r2-<label>.md and synthesis.md.
func TestDebateFullRounds(t *testing.T) {
	t.Parallel()

	reports := debateReports()
	h := newScriptRun(t, "debate.star", debateArgs(), reports, nil, nil)
	res := decodeDebate(t, h.run())
	if len(res.Round1) != 2 || len(res.Round2) != 2 {
		t.Fatalf("round1 %d round2 %d entries, want 2 each", len(res.Round1), len(res.Round2))
	}
	r1 := res.Round1[0]
	if r1.Model != "opus" || r1.Label != "prop" || r1.Status != "ok" ||
		r1.Artifact == nil || *r1.Artifact != "debate-out/r1-prop.md" || entryText(t, r1) != reports["r1-prop"] {
		t.Errorf("round1[0] %+v, want ok opus/prop with its artifact and value", r1)
	}
	r2 := res.Round2[1]
	if r2.Model != "astra" || r2.Label != "opp" || r2.Status != "ok" ||
		r2.Artifact == nil || *r2.Artifact != "debate-out/r2-opp.md" || entryText(t, r2) != reports["r2-opp"] {
		t.Errorf("round2[1] %+v, want ok astra/opp with its artifact and value", r2)
	}
	syn := res.Synthesis
	if syn == nil || syn.Model != "neon" || syn.Label != "neon" || syn.Status != "ok" ||
		syn.Artifact == nil || *syn.Artifact != "debate-out/synthesis.md" {
		t.Fatalf("synthesis %+v, want ok neon with the synthesis.md artifact", syn)
	}
	var decision struct {
		Decision string `json:"decision"`
	}
	if err := json.Unmarshal(syn.Value, &decision); err != nil || decision.Decision != "ship" {
		t.Errorf("synthesis value %s, want the validated schema block (%v)", syn.Value, err)
	}
	// Five calls keyed by label; Round 2 prompts carry only the other
	// member's Round 1 position, never their own.
	if n := len(h.fake.calls); n != 5 {
		t.Fatalf("want 5 executor calls, got %d", n)
	}
	byLabel := callByLabel(h.fake.calls)
	c := byLabel["r1-prop"]
	if c.Options.Model != "opus" || c.Options.Effort != "high" || c.Options.Artifact != "debate-out/r1-prop.md" || c.Options.Schema != nil {
		t.Errorf("r1-prop options %+v, want inherited effort, artifact, no schema", c.Options)
	}
	if !strings.Contains(c.Prompt, "You cannot see the other members") || strings.Contains(c.Prompt, "POSITION-") {
		t.Errorf("r1-prop prompt must be blind:\n%s", c.Prompt)
	}
	if c := byLabel["r1-opp"]; c.Options.Effort != "max" {
		t.Errorf("r1-opp effort %q, want the member override max", c.Options.Effort)
	}
	c = byLabel["r2-prop"]
	if !strings.Contains(c.Prompt, "POSITION-OPP-BETA") || strings.Contains(c.Prompt, "POSITION-PROP-ALPHA") {
		t.Errorf("r2-prop prompt must see only opp's position:\n%s", c.Prompt)
	}
	if !strings.Contains(c.Prompt, "cross-examination") || c.Options.Artifact != "debate-out/r2-prop.md" {
		t.Errorf("r2-prop prompt/artifact wrong:\n%s", c.Prompt)
	}
	c = byLabel["r2-opp"]
	if !strings.Contains(c.Prompt, "POSITION-PROP-ALPHA") || strings.Contains(c.Prompt, "POSITION-OPP-BETA") {
		t.Errorf("r2-opp prompt must see only prop's position:\n%s", c.Prompt)
	}
	c = byLabel["neon"]
	if c.Options.Model != "neon" || c.Options.Effort != "high" || string(c.Options.Schema) != panelSchema ||
		c.Options.Artifact != "debate-out/synthesis.md" {
		t.Errorf("synthesizer options %+v, want the args schema pass-through", c.Options)
	}
	for _, part := range []string{"POSITION-PROP-ALPHA", "POSITION-OPP-BETA", "UPDATED-PROP", "UPDATED-OPP", "Role: Editor"} {
		if !strings.Contains(c.Prompt, part) {
			t.Errorf("synthesizer prompt misses %q:\n%s", part, c.Prompt)
		}
	}
	if strings.Contains(c.Prompt, panelSchema) {
		t.Errorf("synthesizer prompt embeds the raw schema (PD3)")
	}
	for label, rel := range map[string]string{
		"r1-prop": "debate-out/r1-prop.md", "r1-opp": "debate-out/r1-opp.md",
		"r2-prop": "debate-out/r2-prop.md", "r2-opp": "debate-out/r2-opp.md",
		"neon": "debate-out/synthesis.md",
	} {
		if got := h.artifact(t, rel); got != reports[label] {
			t.Errorf("artifact %s holds %q, want the call's final message", rel, got)
		}
	}
	p := h.progress.String()
	ip, ic, is := strings.Index(p, "phase: round-1\n"), strings.Index(p, "phase: round-2\n"), strings.Index(p, "phase: synthesis\n")
	if ip < 0 || ic < 0 || is < 0 || ip > ic || ic > is {
		t.Errorf("progress %q misses the ordered round-1, round-2, synthesis phases", p)
	}
}

// TestDebateNoSynthesizer: without a synthesizer the run is just the two
// rounds, labels default to models, and no artifact is configured.
func TestDebateNoSynthesizer(t *testing.T) {
	t.Parallel()

	argsJSON := `{
		"prompt": "Decide: do we ship?",
		"members": [
			{"model": "opus", "role": "Proposer"},
			{"model": "astra", "role": "Opposer"}
		]
	}`
	reports := map[string]string{
		"r1-opus": "POSITION-OPUS: yes.", "r1-astra": "POSITION-ASTRA: no.",
		"r2-opus": "UPDATED-OPUS.", "r2-astra": "UPDATED-ASTRA.",
	}
	h := newScriptRun(t, "debate.star", argsJSON, reports, nil, nil)
	res := decodeDebate(t, h.run())
	if res.Synthesis != nil {
		t.Errorf("synthesis %+v, want null without a synthesizer", res.Synthesis)
	}
	if n := len(h.fake.calls); n != 4 {
		t.Fatalf("want 4 executor calls (2 members x 2 rounds), got %d", n)
	}
	for _, e := range append(res.Round1, res.Round2...) {
		if e.Status != "ok" || e.Artifact != nil {
			t.Errorf("entry %+v, want ok with a null artifact", e)
		}
	}
	if res.Round1[0].Label != "opus" || res.Round1[1].Label != "astra" {
		t.Errorf("labels %q %q, want the model defaults", res.Round1[0].Label, res.Round1[1].Label)
	}
}

// TestDebatePartialRound1: a member whose Round 1 call fails comes back
// None; Round 2 still runs, the others see a clean "no position" note, and
// the failed member still cross-examines the surviving positions.
func TestDebatePartialRound1(t *testing.T) {
	t.Parallel()

	argsJSON := `{
		"prompt": "Decide: do we ship?",
		"members": [
			{"model": "opus", "role": "Proposer", "label": "prop"},
			{"model": "astra", "role": "Opposer", "label": "opp"}
		]
	}`
	reports := map[string]string{
		"r1-prop": "POSITION-PROP-ALPHA: ship it.",
		"r2-prop": "UPDATED-PROP.",
		"r2-opp":  "UPDATED-OPP.",
	}
	statuses := map[string]engine.Status{"r1-opp": engine.StatusFailed}
	h := newScriptRun(t, "debate.star", argsJSON, reports, nil, statuses)
	res := decodeDebate(t, h.run())
	if len(res.Round1) != 2 || res.Round1[1].Status != "incomplete" || string(res.Round1[1].Value) != "null" {
		t.Errorf("round1 %+v, want opp incomplete with a null value", res.Round1)
	}
	if res.Round1[0].Status != "ok" || res.Round2[0].Status != "ok" || res.Round2[1].Status != "ok" {
		t.Errorf("rounds %+v %+v, want the surviving calls ok", res.Round1, res.Round2)
	}
	if n := len(h.fake.calls); n != 4 {
		t.Fatalf("want 4 executor calls, got %d", n)
	}
	byLabel := callByLabel(h.fake.calls)
	if c := byLabel["r2-prop"]; !strings.Contains(c.Prompt, "opp (Opposer): no position (Round 1 incomplete)") {
		t.Errorf("r2-prop prompt must note opp's missing position:\n%s", c.Prompt)
	}
	if c := byLabel["r2-opp"]; !strings.Contains(c.Prompt, "POSITION-PROP-ALPHA") {
		t.Errorf("r2-opp prompt must still see prop's position:\n%s", c.Prompt)
	}
}

// TestDebateUpfrontValidation: every manifest error fails before any dispatch.
func TestDebateUpfrontValidation(t *testing.T) {
	t.Parallel()

	twoMembers := `"members": [{"model": "opus", "role": "Proposer", "label": "prop"}, {"model": "astra", "role": "Opposer", "label": "opp"}]`
	for _, tc := range []struct{ name, argsJSON, want string }{
		{"no brief", `{` + twoMembers + `}`, "needs prompt or brief_path"},
		{"one member", `{"prompt": "P.", "members": [{"model": "opus", "role": "Proposer"}]}`, "at least 2 members"},
		{"no members", `{"prompt": "P."}`, "at least 2 members"},
		{"duplicate labels", `{"prompt": "P.", "members": [{"model": "opus", "role": "A", "label": "dup"}, {"model": "astra", "role": "B", "label": "dup"}]}`, "duplicate member label dup"},
		{"member label with slash", `{"prompt": "P.", "members": [{"model": "opus", "role": "A", "label": "a/b"}, {"model": "astra", "role": "B"}]}`, "forbidden path character"},
		{"member label with dotdot", `{"prompt": "P.", "members": [{"model": "opus", "role": "A", "label": "x/../a"}, {"model": "astra", "role": "B"}]}`, "forbidden path character"},
		{"member without model", `{"prompt": "P.", "members": [{"role": "A"}, {"model": "astra", "role": "B"}]}`, "needs model and role"},
		{"member without role", `{"prompt": "P.", "members": [{"model": "opus"}, {"model": "astra", "role": "B"}]}`, "needs model and role"},
		{"synthesizer without model", `{"prompt": "P.", ` + twoMembers + `, "synthesizer": {"role": "Editor"}}`, "synthesizer needs a non-empty model"},
		{"synthesizer label collides", `{"prompt": "P.", "artifact_dir": "out", ` + twoMembers + `, "synthesizer": {"model": "neon", "label": "prop"}}`, "collides with a member label"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := newScriptRun(t, "debate.star", tc.argsJSON, nil, nil, nil)
			err := h.runErr()
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("err = %v, want it to contain %q", err, tc.want)
			}
			if n := len(h.fake.calls); n != 0 {
				t.Errorf("invalid manifest dispatched %d calls, want 0", n)
			}
		})
	}
}

// TestDebateReplay: two fresh runs and a resume of the first return identical
// result bytes, and the resume makes zero executor calls.
func TestDebateReplay(t *testing.T) {
	t.Parallel()

	checkReplay(t, "debate.star", debateArgs(), debateReports())
}
