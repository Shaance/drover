package engine

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

// composeFake is the engine-side test double for compose_tree(): fakeDirect's
// canned direct calls plus the Compose/EnsureComposed callbacks, counting
// compositions and recording every restore.
type composeFake struct {
	fakeDirect
	cmpMu    sync.Mutex
	composes []composeCall
	ensured  []string
}

type composeCall struct {
	Path    string
	BaseSHA string
	Sources []ComposeSource
}

func (f *composeFake) Compose(_ context.Context, path, baseSHA string, sources []ComposeSource) (string, string, []byte, error) {
	f.cmpMu.Lock()
	defer f.cmpMu.Unlock()
	f.composes = append(f.composes, composeCall{path, baseSHA, sources})
	// A deterministic fake commit/tree keyed by the path (40-char hex, the
	// shape NewDirectSpec accepts for base=), so replay assertions can prove
	// the same commit comes back.
	return fakeCommit(path), fakeTree(path), []byte("PACK " + path), nil
}

// fakeCommit and fakeTree are the commit/tree composeFake returns for a call
// path.
func fakeCommit(path string) string {
	sum := sha256.Sum256([]byte("compose:" + path))
	return hex.EncodeToString(sum[:])[:40]
}

func fakeTree(path string) string {
	sum := sha256.Sum256([]byte("tree:" + path))
	return hex.EncodeToString(sum[:])[:40]
}

func (f *composeFake) EnsureComposed(_ context.Context, commitOID, packPath string) error {
	f.cmpMu.Lock()
	defer f.cmpMu.Unlock()
	if _, err := os.Stat(packPath); err != nil {
		return err
	}
	f.ensured = append(f.ensured, commitOID)
	return nil
}

func (f *composeFake) numComposes() int {
	f.cmpMu.Lock()
	defer f.cmpMu.Unlock()
	return len(f.composes)
}

func (f *composeFake) ensuredCommits() []string {
	f.cmpMu.Lock()
	defer f.cmpMu.Unlock()
	return append([]string(nil), f.ensured...)
}

// composeConfig is a directConfig with the composition callbacks wired.
func composeConfig(t *testing.T, f *composeFake, res Resolver) Config {
	t.Helper()
	cfg := directConfig(t, f, res)
	cfg.Compose = f.Compose
	cfg.EnsureComposed = f.EnsureComposed
	return cfg
}

// newComposeFake builds a fake with two verified ok packets (run-a, run-b)
// writing disjoint trees.
func newComposeFake() *composeFake {
	return &composeFake{fakeDirect: fakeDirect{outcomes: map[string]DirectOutcome{
		"a": DirectOK("", "run-a", "/wt/a", VerifyReceipt{
			Verdict: "pass", ScopeOK: true,
			Checks:       []CheckResult{{Cmd: "make a", ExitCode: intPtr(0), Passed: true}},
			ChangedFiles: []string{"a/x.go"}, TreeOID: "tree-a-oid",
		}),
		"b": DirectOK("", "run-b", "/wt/b", VerifyReceipt{
			Verdict: "pass", ScopeOK: true,
			Checks:       []CheckResult{{Cmd: "make b", ExitCode: intPtr(0), Passed: true}},
			ChangedFiles: []string{"b/y.go"}, TreeOID: "tree-b-oid",
		}),
	}}}
}

const composeScript = `def main():
    rs = parallel([
        lambda: implement("do a", model="m", paths=["a"], checks=["make a"], label="a"),
        lambda: implement("do b", model="m", paths=["b"], checks=["make b"], label="b"),
    ])
    c = compose_tree(rs)
    return {"composed": c, "base": c["commit"]}
`

// TestComposeTreeResolvesFromJournalAndPersists: compose_tree([r1, r2])
// resolves both receipts strictly from the journal, calls Compose once,
// persists compositions.json plus a 0o600 pack under composed/, and returns
// the {commit, tree, base, sources} dict.
func TestComposeTreeResolvesFromJournalAndPersists(t *testing.T) {
	t.Parallel()

	fake := newComposeFake()
	cfg := composeConfig(t, fake, fakeResolver{})
	result, err := runScript(t, cfg, composeScript, "")
	if err != nil {
		t.Fatalf("run: %v", err)
	}
	if n := fake.numComposes(); n != 1 {
		t.Fatalf("Compose calls = %d, want 1", n)
	}
	call := fake.composes[0]
	if call.Path != "main/compose0" || call.BaseSHA != cfg.BaseSHA {
		t.Errorf("Compose call = (%s, %s), want (main/compose0, %s)", call.Path, call.BaseSHA, cfg.BaseSHA)
	}
	wantCommit := fakeCommit("main/compose0")
	if len(call.Sources) != 2 || call.Sources[0].HerderRunID != "run-a" || call.Sources[1].HerderRunID != "run-b" {
		t.Fatalf("Compose sources = %+v, want run-a then run-b", call.Sources)
	}
	for _, s := range call.Sources {
		if s.TreeOID == "" || s.Worktree == "" || s.BaseSHA != cfg.BaseSHA || s.CallKey == "" || s.CallPath == "" ||
			len(s.ChangedFiles) == 0 || len(s.Checks) == 0 {
			t.Errorf("source %+v is missing a journaled field", s)
		}
	}
	assertJSONEqual(t, "result", result, `{"composed":{"commit":"`+wantCommit+`","tree":"`+fakeTree("main/compose0")+`",`+
		`"base":"`+cfg.BaseSHA+`","sources":["run-a","run-b"]},"base":"`+wantCommit+`"}`)
	recs, err := ReadCompositions(cfg.RunDir)
	if err != nil {
		t.Fatalf("ReadCompositions: %v", err)
	}
	if len(recs) != 1 || recs[0].CommitOID != wantCommit || recs[0].TreeOID != fakeTree("main/compose0") ||
		recs[0].BaseSHA != cfg.BaseSHA || len(recs[0].Sources) != 2 || recs[0].Path != "main/compose0" {
		t.Fatalf("sidecar = %+v, want one record for the composition", recs)
	}
	packPath := filepath.Join(cfg.RunDir, "composed", recs[0].Key[:16]+".pack")
	fi, err := os.Stat(packPath)
	if err != nil {
		t.Fatalf("pack %s: %v", packPath, err)
	}
	if perm := fi.Mode().Perm(); perm != 0o600 {
		t.Errorf("pack mode = %o, want 600", perm)
	}
	// A malformed sidecar fails closed.
	if err := os.WriteFile(compositionsPath(cfg.RunDir), []byte("{not json"), 0o644); err != nil {
		t.Fatal(err)
	}
	_, err = runScript(t, cfg, composeScript, "")
	if err == nil || !strings.Contains(err.Error(), "compositions.json") {
		t.Errorf("malformed sidecar: err = %v, want a compositions.json failure", err)
	}
}

// TestComposeTreeReplayRestoresWithoutComposing: a resumed run replays the
// persisted commit via EnsureComposed without calling Compose again, even
// when the packet worktrees are gone, and the downstream base-pinned calls
// keep their exact call keys.
func TestComposeTreeReplayRestoresWithoutComposing(t *testing.T) {
	t.Parallel()

	fake := newComposeFake()
	cfg := composeConfig(t, fake, fakeResolver{})
	script := `def main():
    rs = parallel([
        lambda: implement("do a", model="m", paths=["a"], checks=["make a"], label="a"),
        lambda: implement("do b", model="m", paths=["b"], checks=["make b"], label="b"),
    ])
    c = compose_tree(rs)
    d = implement("after", model="m", paths=["c"], checks=["true"], label="c", base=c["commit"])
    a = agent("review it", model="m", label="rv", base=c["commit"])
    return {"composed": c, "down": d, "review": a}
`
	firstResult, err := runScript(t, cfg, script, "")
	if err != nil {
		t.Fatalf("run 1: %v", err)
	}
	if n := fake.numComposes(); n != 1 {
		t.Fatalf("run 1 Compose calls = %d, want 1", n)
	}
	for _, d := range fake.directs {
		if d.Label == "c" && d.Direct.BaseSHA() != fakeCommit("main/compose0") {
			t.Fatalf("downstream implement base = %q, want the composed commit", d.Direct.BaseSHA())
		}
	}
	var reviewBase string
	for _, c := range fake.calls {
		if c.Options.Label == "rv" {
			reviewBase = c.Options.BaseSHA
		}
	}
	if reviewBase != fakeCommit("main/compose0") {
		t.Errorf("downstream agent base = %q, want the composed commit", reviewBase)
	}
	// Remove every worktree: nothing on replay may read them.
	if err := os.RemoveAll("/wt"); err != nil {
		t.Fatal(err)
	}
	fake2 := newComposeFake()
	cfg.Exec = fake2
	cfg.Compose, cfg.EnsureComposed = fake2.Compose, fake2.EnsureComposed
	secondResult, err := runScript(t, cfg, script, "")
	if err != nil {
		t.Fatalf("run 2: %v", err)
	}
	if n := fake2.numComposes(); n != 0 {
		t.Errorf("resume Compose calls = %d, want 0 (replayed from the sidecar)", n)
	}
	if got := fake2.ensuredCommits(); len(got) != 1 || got[0] != fakeCommit("main/compose0") {
		t.Errorf("EnsureComposed calls = %v, want [commit of main/compose0]", got)
	}
	if n := len(fake2.directs) + len(fake2.calls); n != 0 {
		t.Errorf("resume dispatched %d calls, want 0 (replayed)", n)
	}
	assertJSONEqual(t, "resume result", secondResult, string(firstResult))
}

// reviewCleanerFake adds the optional ReviewCleaner surface and records the
// order Correct/RetryInfra and CleanReview ran in, so a test can prove the
// clean happens strictly AFTER the attempt settled.
type reviewCleanerFake struct {
	fakeExec
	mu       sync.Mutex
	events   []string
	cleanErr error
}

func (f *reviewCleanerFake) CleanReview(_ context.Context, runRef string) error {
	f.mu.Lock()
	f.events = append(f.events, "clean:"+runRef)
	err := f.cleanErr
	f.mu.Unlock()
	return err
}

func (f *reviewCleanerFake) Correct(_ context.Context, call Call, prev Outcome, problem string) (Outcome, error) {
	f.mu.Lock()
	f.events = append(f.events, "correct")
	text := f.correctText[call.Options.Label]
	f.mu.Unlock()
	if text == "" {
		text = prev.Text
	}
	return OK(text, prev.RunRef), nil
}

func (f *reviewCleanerFake) RetryInfra(_ context.Context, call Call, prev Outcome, retry int) (Outcome, error) {
	f.mu.Lock()
	f.events = append(f.events, "retry")
	f.mu.Unlock()
	return OK("retried "+call.Options.Label, prev.RunRef), nil
}

func (f *reviewCleanerFake) scope() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]string(nil), f.events...)
}

// reviewBaseSetup builds a run whose journal carries the two composed
// packets, then swaps the executor for a base-pinned review: the review
// script calls compose_tree() itself (replaying the persisted composition),
// so its base= is one this run's own journal produced.
func reviewBaseSetup(t *testing.T, exec Executor) (Config, string) {
	t.Helper()
	seed := newComposeFake()
	cfg := composeConfig(t, seed, fakeResolver{})
	if _, err := runScript(t, cfg, composeScript, ""); err != nil {
		t.Fatalf("seed run: %v", err)
	}
	cfg.Exec = exec
	return cfg, fakeCommit("main/compose0")
}

// baseReviewScript wraps one base-pinned review call with the compose_tree()
// call that produces its composed base in the same run.
func baseReviewScript(reviewBody string) string {
	return `def main():
    c = compose_tree(["run-a", "run-b"])
    return ` + reviewBody + `
`
}

func newReviewCleanerFake() *reviewCleanerFake {
	return &reviewCleanerFake{fakeExec: fakeExec{
		reportText: map[string]string{}, invalidFor: map[string]bool{},
		correctText: map[string]string{}, outcomeFor: map[string]Outcome{},
	}}
}

// TestAgentBaseKeyAndCleanAfterSettle: agent(..., base=C) hashes base_sha
// into the call key (distinct from the same call without base=), and the
// temporary review worktree is cleaned strictly AFTER a corrective turn or an
// infra retry settled, never before.
func TestAgentBaseKeyAndCleanAfterSettle(t *testing.T) {
	t.Parallel()

	// (a) base= hashes into the key and CleanReview runs post-settle.
	sc := newReviewCleanerFake()
	cfg, _ := reviewBaseSetup(t, sc)
	if _, err := runScript(t, cfg, baseReviewScript(`agent("review it", model="m", label="rv", base=c["commit"])`), ""); err != nil {
		t.Fatalf("run: %v", err)
	}
	if got := sc.scope(); len(got) != 1 || got[0] != "clean:run-rv" {
		t.Fatalf("cleaner events = %v, want [clean:run-rv]", got)
	}
	baseKey := sc.calls[len(sc.calls)-1].Key
	plain := &composeFake{fakeDirect: fakeDirect{outcomes: map[string]DirectOutcome{}}}
	cfgPlain := composeConfig(t, plain, fakeResolver{})
	if _, err := runScript(t, cfgPlain, `def main():
    return agent("review it", model="m", label="rv")
`, ""); err != nil {
		t.Fatalf("plain run: %v", err)
	}
	if baseKey == plain.calls[0].Key {
		t.Errorf("base-pinned key equals the plain key %s; base_sha must hash into the key", baseKey)
	}

	// (b) a corrective turn runs BEFORE the clean: the temporary worktree
	// must survive Correct.
	corr := newReviewCleanerFake()
	corr.invalidFor["rv"] = true
	corr.correctText["rv"] = "Fixed.\n\n```json\n{\"x\": 1}\n```\n"
	cfg2, _ := reviewBaseSetup(t, corr)
	schema := `{"type":"object","properties":{"x":{"type":"integer"}},"required":["x"]}`
	if _, err := runScript(t, cfg2, baseReviewScript(`agent("review it", model="m", label="rv", schema=`+schema+`, base=c["commit"])`), ""); err != nil {
		t.Fatalf("corrective run: %v", err)
	}
	if ev := corr.scope(); len(ev) < 2 || ev[0] != "correct" || ev[1] != "clean:run-rv" {
		t.Errorf("events = %v, want Correct before CleanReview", ev)
	}

	// (c) an infra retry runs BEFORE the clean too.
	infra := newReviewCleanerFake()
	infra.outcomeFor = map[string]Outcome{"rv": retryableFail("rv", 1, nil)}
	cfg3, _ := reviewBaseSetup(t, infra)
	cfg3.MaxInfraRetries = 2
	cfg3.CallDeadline = time.Hour
	cfg3.InfraRetryBackoff = func(int, time.Duration) time.Duration { return 0 }
	if _, err := runScript(t, cfg3, baseReviewScript(`agent("review it", model="m", label="rv", base=c["commit"])`), ""); err != nil {
		t.Fatalf("infra-retry run: %v", err)
	}
	if ev := infra.scope(); len(ev) < 2 || ev[0] != "retry" || ev[1] != "clean:run-rv" {
		t.Errorf("events = %v, want RetryInfra before CleanReview", ev)
	}

	// (d) a failed clean only warns: the settled call stays ok.
	warn := newReviewCleanerFake()
	warn.reportText["rv"] = "reviewed"
	warn.cleanErr = errors.New("herder clean refused")
	cfg4, _ := reviewBaseSetup(t, warn)
	res, err := runScript(t, cfg4, baseReviewScript(`agent("review it", model="m", label="rv", base=c["commit"])`), "")
	if err != nil {
		t.Fatalf("clean-failure run: %v, want the settled call to stay ok", err)
	}
	if strings.TrimSpace(string(res)) != `"reviewed"` {
		t.Errorf("result = %s, want the settled report", res)
	}
}

// craftedDirect is one hand-written direct dispatch + settle pair for the
// fail-closed composition tests: a journaled shape the engine must resolve
// from, never from the script.
type craftedDirect struct {
	Path, Label, RunID, Time, BaseSHA string
}

// craftDirectJournal appends the dispatch/settle pairs to runDir's journal,
// so a test can pin a journaled shape (differing direct bases, forged run
// ids) independent of what the executor would record.
func craftDirectJournal(t *testing.T, runDir string, entries []craftedDirect) {
	t.Helper()
	f, err := os.OpenFile(journalPath(runDir), os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o644)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	for i, e := range entries {
		key := strings.Repeat("a", 62) + string(rune('0'+i/10)) + string(rune('0'+i%10))
		d := map[string]any{
			"type": "dispatch", "time": e.Time, "key": key, "path": e.Path, "attempt": 1,
			"route": map[string]any{"executor": "fake", "model": "m", "effort": "", "profile": ""},
			"label": e.Label, "kind": "direct",
			"direct": map[string]any{"base_sha": e.BaseSHA, "paths": []string{"a"}, "checks": []string{"make a"}},
		}
		settle := map[string]any{
			"type": "settle", "time": e.Time, "key": key, "path": e.Path, "attempt": 1,
			"status": "ok", "run_ref": e.RunID, "value": nil, "report": "", "error": "",
			"worktree": "/wt/" + e.Label,
			"verify":   map[string]any{"verdict": "pass", "scope_ok": true, "changed_files": []string{"a/x.go"}, "tree_oid": "tree-1"},
		}
		for _, line := range []map[string]any{d, settle} {
			b, err := json.Marshal(line)
			if err != nil {
				t.Fatal(err)
			}
			if _, err := f.Write(append(b, '\n')); err != nil {
				t.Fatal(err)
			}
		}
	}
}

// TestCompositionFailClosed: every unverified, forged, duplicate, mismatched
// or disabled composition input is refused, and compose_tree inside validate()
// fails the static check.
func TestCompositionFailClosed(t *testing.T) {
	t.Parallel()

	const now = "2026-01-01T00:00:00Z"
	t.Run("mismatched source bases", func(t *testing.T) {
		t.Parallel()

		fake := newComposeFake()
		cfg := composeConfig(t, fake, fakeResolver{})
		// Two journaled direct packets settled ok whose journaled direct
		// bases disagree: compose_tree refuses to mix bases.
		craftDirectJournal(t, cfg.RunDir, []craftedDirect{
			{Path: "main/implement0", Label: "a", RunID: "run-a", Time: now, BaseSHA: strings.Repeat("1", 40)},
			{Path: "main/implement1", Label: "b", RunID: "run-b", Time: now, BaseSHA: strings.Repeat("2", 40)},
		})
		_, err := runScript(t, cfg, `def main():
    return compose_tree(["run-a", "run-b"])
`, "")
		if err == nil || !strings.Contains(err.Error(), "share a common base commit") {
			t.Errorf("err = %v, want the common-base refusal", err)
		}
	})

	base := strings.Repeat("3", 40)
	for _, tc := range []struct {
		name   string
		script string
		setup  func(*composeFake, *Config)
		want   string
	}{
		{"arbitrary base sha", `def main():
    return agent("r", model="m", label="rv", base="deadbeef` + strings.Repeat("0", 32) + `")
`, nil, "was not produced by compose_tree()"},
		{"implement arbitrary base", `def main():
    return implement("do a", model="m", paths=["a"], checks=["make a"], label="a", base="` + base + `")
`, nil, "was not produced by compose_tree()"},
		{"forged run_id", `def main():
    return compose_tree(["not-a-run"])
`, nil, "not a settled ok implement() call"},
		{"duplicate source", `def main():
    rs = [implement("do a", model="m", paths=["a"], checks=["make a"], label="a")]
    return compose_tree([rs[0], rs[0]])
`, nil, "duplicate run_id"},
		{"missing tree oid", `def main():
    rs = [implement("do a", model="m", paths=["a"], checks=["make a"], label="a")]
    return compose_tree(rs)
`, func(f *composeFake, _ *Config) {
			f.outcomes["a"] = DirectOK("", "run-a", "/wt/a", VerifyReceipt{Verdict: "pass", ScopeOK: true, ChangedFiles: []string{"a/x.go"}})
		}, "has no verified content"},
		{"failed packet", `def main():
    rs = [implement("do a", model="m", paths=["a"], checks=["make a"], label="a")]
    return compose_tree(rs)
`, func(f *composeFake, _ *Config) {
			f.outcomes["a"] = DirectVerifyFailed("", "run-a", "/wt/a", VerifyReceipt{Verdict: "fail", ScopeOK: true}, "check failed")
		}, "has no verified content"},
		{"disabled composition", `def main():
    return compose_tree(["run-a"])
`, func(_ *composeFake, c *Config) { c.DisableComposition = true }, "disabled for this run"},
		{"base= disabled", `def main():
    return agent("r", model="m", label="rv", base="` + base + `")
`, func(_ *composeFake, c *Config) { c.DisableComposition = true }, "base= is disabled for this run"},
		{"empty receipts", `def main():
    return compose_tree([])
`, nil, "non-empty list"},
		{"non-list receipts", `def main():
    return compose_tree("run-a")
`, nil, "list or tuple"},
		{"dict without run_id", `def main():
    return compose_tree([{"status": "ok"}])
`, nil, "without \"run_id\""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			fake := newComposeFake()
			cfg := composeConfig(t, fake, fakeResolver{})
			if tc.setup != nil {
				tc.setup(fake, &cfg)
			}
			_, err := runScript(t, cfg, tc.script, "")
			if err == nil {
				t.Fatalf("want error containing %q, got nil", tc.want)
			}
			if !strings.Contains(err.Error(), tc.want) {
				t.Errorf("error = %v, want it to contain %q", err, tc.want)
			}
		})
	}

	// compose_tree inside validate() fails the preflight check while main()
	// accepts the same call.
	t.Run("compose_tree in validate", func(t *testing.T) {
		t.Parallel()

		script := []byte(`def validate():
    return compose_tree(["run-a"])

def main():
    return 1
`)
		s := Check(Config{Routes: fakeResolver{}}, "v.star", script, nil, nil)
		if s.OK {
			t.Fatal("Check ok for compose_tree inside validate(), want a refusal")
		}
		if !strings.Contains(s.Error, "compose_tree") || !strings.Contains(s.Error, "refused inside validate()") {
			t.Errorf("Check error = %q, want the compose_tree validate refusal", s.Error)
		}
		if s := Check(Config{Routes: fakeResolver{}}, "ok.star", []byte(`def validate():
    return {"summary": "ok"}

def main():
    return compose_tree([])
`), nil, nil); !s.OK {
			t.Errorf("Check failed for compose_tree in main(): %s", s.Error)
		}
	})

	// ScriptUsesComposition detects the composition surface for the v8 gate.
	for _, tc := range []struct {
		script string
		want   bool
	}{
		{"def main():\n    return compose_tree([])\n", true},
		{"def main():\n    return agent(\"p\", model=\"m\", base=\"abc\")\n", true},
		{"def main():\n    return agent(\"p\", model=\"m\")\n", false},
	} {
		if got := ScriptUsesComposition([]byte(tc.script), nil); got != tc.want {
			t.Errorf("ScriptUsesComposition(%q) = %v, want %v", tc.script, got, tc.want)
		}
	}
}
