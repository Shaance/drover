package engine

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

// composeFake is the engine-side test double for compose_tree(): fakeDirect's
// canned direct calls plus the Compose/EnsureComposed callbacks, counting
// compositions and recording every restore attempt, refused or not.
type composeFake struct {
	fakeDirect
	cmpMu       sync.Mutex
	composes    []composeCall
	ensureCalls []string
	// wtRoot is the test-owned scratch directory every canned packet's
	// worktree lives under: a replay test removes exactly this directory and
	// nothing outside its own t.TempDir().
	wtRoot string
}

type composeCall struct {
	Key     string
	Path    string
	BaseSHA string
	Sources []ComposeSource
}

func (f *composeFake) Compose(_ context.Context, key, path, baseSHA string, sources []ComposeSource) (string, string, []byte, error) {
	f.cmpMu.Lock()
	defer f.cmpMu.Unlock()
	f.composes = append(f.composes, composeCall{key, path, baseSHA, sources})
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

// EnsureComposed models the git layer's restore plus its record binding: the
// pack has to exist and name the same call path, and the commit the pack
// restores must still reproduce from the record's tree, base and message, so
// a tampered record cannot authorize a commit.
func (f *composeFake) EnsureComposed(_ context.Context, rec ComposedTree, packPath string) error {
	f.cmpMu.Lock()
	defer f.cmpMu.Unlock()
	// Recorded before the checks, so a test can tell an attempted restore
	// that refused from one that never ran.
	f.ensureCalls = append(f.ensureCalls, rec.CommitOID)
	data, err := os.ReadFile(packPath)
	if err != nil {
		return err
	}
	path, ok := strings.CutPrefix(string(data), "PACK ")
	if !ok || fakeCommit(path) != rec.CommitOID || fakeTree(path) != rec.TreeOID || rec.Path != path {
		return fmt.Errorf("composed commit %s does not hash to tree %s (pack %q)", rec.CommitOID, rec.TreeOID, string(data))
	}
	return nil
}

func (f *composeFake) numComposes() int {
	f.cmpMu.Lock()
	defer f.cmpMu.Unlock()
	return len(f.composes)
}

func (f *composeFake) ensureCallsMade() []string {
	f.cmpMu.Lock()
	defer f.cmpMu.Unlock()
	return append([]string(nil), f.ensureCalls...)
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
// writing disjoint trees. Every packet worktree is a real directory under the
// fake's own t.TempDir(), so no test ever names a path outside it.
func newComposeFake(t *testing.T) *composeFake {
	t.Helper()
	root := t.TempDir()
	wt := func(name string) string {
		dir := filepath.Join(root, name)
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
		return dir
	}
	return &composeFake{wtRoot: root, fakeDirect: fakeDirect{outcomes: map[string]DirectOutcome{
		"a": DirectOK("", "run-a", wt("a"), VerifyReceipt{
			Verdict: "pass", ScopeOK: true,
			Checks:       []CheckResult{{Cmd: "make a", ExitCode: intPtr(0), Passed: true}},
			ChangedFiles: []string{"a/x.go"}, TreeOID: "tree-a-oid",
		}),
		"b": DirectOK("", "run-b", wt("b"), VerifyReceipt{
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

	fake := newComposeFake(t)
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

	fake := newComposeFake(t)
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
	// Remove every worktree: nothing on replay may read them. Only the
	// directory this test owns is ever removed.
	if err := os.RemoveAll(fake.wtRoot); err != nil {
		t.Fatal(err)
	}
	fake2 := newComposeFake(t)
	cfg.Exec = fake2
	cfg.Compose, cfg.EnsureComposed = fake2.Compose, fake2.EnsureComposed
	secondResult, err := runScript(t, cfg, script, "")
	if err != nil {
		t.Fatalf("run 2: %v", err)
	}
	if n := fake2.numComposes(); n != 0 {
		t.Errorf("resume Compose calls = %d, want 0 (replayed from the sidecar)", n)
	}
	if got := fake2.ensureCallsMade(); len(got) != 1 || got[0] != fakeCommit("main/compose0") {
		t.Errorf("EnsureComposed calls = %v, want [commit of main/compose0]", got)
	}
	if n := len(fake2.directs) + len(fake2.calls); n != 0 {
		t.Errorf("resume dispatched %d calls, want 0 (replayed)", n)
	}
	assertJSONEqual(t, "resume result", secondResult, string(firstResult))
}

// reviewCleanerFake adds the optional ReviewCleaner surface and records the
// order Correct/RetryInfra and CleanReview ran in, so a test can prove the
// clean happens strictly AFTER the attempt settled. It also reads the journal
// off disk at the moment CleanReview is invoked and records whether the call's
// settle line was already durable there: the ordering that matters is the
// one on disk, so a CleanReview moved before appendSettle fails this check
// even when the in-memory event order still looks right.
type reviewCleanerFake struct {
	fakeExec
	mu       sync.Mutex
	events   []string
	cleanErr error
	// runDir is the journal this spy inspects; settleDurable holds one entry
	// per CleanReview call naming whether that call's settle line was on disk.
	runDir        string
	settleDurable []bool
}

func (f *reviewCleanerFake) CleanReview(_ context.Context, runRef string) error {
	f.mu.Lock()
	f.events = append(f.events, "clean:"+runRef)
	runDir := f.runDir
	f.mu.Unlock()
	var durable bool
	if runDir != "" {
		if data, err := os.ReadFile(journalPath(runDir)); err == nil {
			durable = journalHasSettleFor(data, runRef)
		}
	}
	f.mu.Lock()
	f.settleDurable = append(f.settleDurable, durable)
	err := f.cleanErr
	f.mu.Unlock()
	return err
}

// journalHasSettleFor reports whether the journal bytes hold a durable settle
// line for the herder run ref.
func journalHasSettleFor(data []byte, runRef string) bool {
	for _, line := range strings.Split(string(data), "\n") {
		if strings.TrimSpace(line) == "" {
			continue
		}
		var sl settleLine
		if json.Unmarshal([]byte(line), &sl) != nil {
			continue
		}
		if sl.Type == "settle" && sl.RunRef == runRef {
			return true
		}
	}
	return false
}

// settledBeforeClean returns, per CleanReview call, whether the settle line was
// already durable on disk when the clean was invoked.
func (f *reviewCleanerFake) settledBeforeClean() []bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]bool(nil), f.settleDurable...)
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
	seed := newComposeFake(t)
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
	sc.runDir = cfg.RunDir
	if _, err := runScript(t, cfg, baseReviewScript(`agent("review it", model="m", label="rv", base=c["commit"])`), ""); err != nil {
		t.Fatalf("run: %v", err)
	}
	if got := sc.scope(); len(got) != 1 || got[0] != "clean:run-rv" {
		t.Fatalf("cleaner events = %v, want [clean:run-rv]", got)
	}
	if got := sc.settledBeforeClean(); len(got) != 1 || !got[0] {
		t.Errorf("journaled settle present when CleanReview ran = %v, want [true]: the settle line must be durable before the worktree is cleaned", got)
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
	corr.runDir = cfg2.RunDir
	schema := `{"type":"object","properties":{"x":{"type":"integer"}},"required":["x"]}`
	if _, err := runScript(t, cfg2, baseReviewScript(`agent("review it", model="m", label="rv", schema=`+schema+`, base=c["commit"])`), ""); err != nil {
		t.Fatalf("corrective run: %v", err)
	}
	if ev := corr.scope(); len(ev) < 2 || ev[0] != "correct" || ev[1] != "clean:run-rv" {
		t.Errorf("events = %v, want Correct before CleanReview", ev)
	}
	if got := corr.settledBeforeClean(); len(got) != 1 || !got[0] {
		t.Errorf("journaled settle present when CleanReview ran = %v, want [true]", got)
	}

	// (c) an infra retry runs BEFORE the clean too.
	infra := newReviewCleanerFake()
	infra.outcomeFor = map[string]Outcome{"rv": retryableFail("rv", 1, nil)}
	cfg3, _ := reviewBaseSetup(t, infra)
	infra.runDir = cfg3.RunDir
	cfg3.MaxInfraRetries = 2
	cfg3.CallDeadline = time.Hour
	cfg3.InfraRetryBackoff = func(int, time.Duration) time.Duration { return 0 }
	if _, err := runScript(t, cfg3, baseReviewScript(`agent("review it", model="m", label="rv", base=c["commit"])`), ""); err != nil {
		t.Fatalf("infra-retry run: %v", err)
	}
	if ev := infra.scope(); len(ev) < 2 || ev[0] != "retry" || ev[1] != "clean:run-rv" {
		t.Errorf("events = %v, want RetryInfra before CleanReview", ev)
	}
	if got := infra.settledBeforeClean(); len(got) != 1 || !got[0] {
		t.Errorf("journaled settle present when CleanReview ran = %v, want [true]", got)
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

		fake := newComposeFake(t)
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
		{"empty base= disabled", `def main():
    return agent("r", model="m", label="rv", base="")
`, func(_ *composeFake, c *Config) { c.DisableComposition = true }, "base= is disabled for this run"},
		{"empty implement base= disabled", `def main():
    return implement("do a", model="m", paths=["a"], checks=["make a"], label="a", base="")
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

			fake := newComposeFake(t)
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
	// A base= passed to a user `def` declared in the file, or to a builtin
	// other than agent/implement, never reaches a drover option parser and
	// must not bump an ordinary script to v8. A call through a variable that
	// can alias agent()/implement() (an assignment, a lambda bound to a name)
	// or any dynamic callee is counted: such a call carries a base= a pre-v8
	// binary rejects, so the run has to stamp v8.
	for _, tc := range []struct {
		script string
		want   bool
	}{
		{"def main():\n    return compose_tree([])\n", true},
		{"def main():\n    return agent(\"p\", model=\"m\", base=\"abc\")\n", true},
		{"def main():\n    b = \"abc\"\n    return implement(\"p\", model=\"m\", base=b)\n", true},
		{"def main():\n    return (getattr(agent, \"x\"))(base=\"abc\")\n", true},
		{"def main():\n    f = agent\n    return f(\"p\", model=\"m\", base=\"\")\n", true},
		{"f = agent\n\ndef main():\n    return f(\"p\", model=\"m\", base=\"\")\n", true},
		{"def main():\n    return agent(\"p\", model=\"m\")\n", false},
		{"def helper(base=1):\n    return base\n\ndef main():\n    return helper(base=2)\n", false},
		{"def main():\n    return dict(base=1)\n", false},
		{"def main():\n    f = lambda base=0: base\n    return f(base=1)\n", true},
	} {
		if got := ScriptUsesComposition([]byte(tc.script), nil); got != tc.want {
			t.Errorf("ScriptUsesComposition(%q) = %v, want %v", tc.script, got, tc.want)
		}
	}
}

// composeRunner drives the compose_tree() resolution split out of the
// builtin: the runner-level unit a stop-latch test can call without a Starlark
// thread, so the ordering is established by the calls, not by timing. The
// runner owns its own Config copy, which is what the stop tests mutate.
func composeRunner(t *testing.T, fake *composeFake) (*runner, Config) {
	t.Helper()
	cfg := composeConfig(t, fake, fakeResolver{})
	r, err := openRunner(context.Background(), cfg, 8)
	if err != nil {
		t.Fatalf("openRunner: %v", err)
	}
	return r, cfg
}

// TestComposeTreeRefusesStoppedRun (C1/C6): a stopped runner and a cancelled
// context both refuse compose_tree() before Config.Compose runs and before any
// compositions.json or pack is written.
func TestComposeTreeRefusesStoppedRun(t *testing.T) {
	t.Parallel()

	sources := []ComposeSource{{
		CallPath: "main/implement0", CallKey: strings.Repeat("a", 64), Attempt: 1,
		HerderRunID: "run-a", BaseSHA: strings.Repeat("1", 40),
		Worktree: "/wt/a", TreeOID: "tree-a-oid",
	}}

	t.Run("stopped runner", func(t *testing.T) {
		t.Parallel()

		fake := newComposeFake(t)
		r, cfg := composeRunner(t, fake)
		defer r.close()
		r.stop(errors.New("sibling failed"))
		if _, err := r.composeAndReplay(nil, "main/compose0", cfg.BaseSHA, sources); err == nil ||
			!strings.Contains(err.Error(), "already stopping") {
			t.Fatalf("composeAndReplay err = %v, want the stop-latch refusal", err)
		}
		if n := fake.numComposes(); n != 0 {
			t.Errorf("Compose calls = %d, want 0 (a stopped run composes nothing)", n)
		}
		if _, err := os.Stat(compositionsPath(cfg.RunDir)); !os.IsNotExist(err) {
			t.Errorf("compositions.json exists (err %v) after a refused composition", err)
		}
	})

	t.Run("cancelled context", func(t *testing.T) {
		t.Parallel()

		fake := newComposeFake(t)
		cfg := composeConfig(t, fake, fakeResolver{})
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		r, err := openRunner(ctx, cfg, 8)
		if err != nil {
			t.Fatalf("openRunner: %v", err)
		}
		defer r.close()
		if _, err := r.composeAndReplay(nil, "main/compose0", cfg.BaseSHA, sources); !errors.Is(err, context.Canceled) {
			t.Fatalf("composeAndReplay err = %v, want context.Canceled", err)
		}
		if n := fake.numComposes(); n != 0 {
			t.Errorf("Compose calls = %d, want 0 under a cancelled context", n)
		}
		if _, err := os.Stat(compositionsPath(cfg.RunDir)); !os.IsNotExist(err) {
			t.Errorf("compositions.json exists (err %v) after a cancelled composition", err)
		}
	})

	// The stop re-check under r.mu is the second gate: a stop that latches
	// WHILE the git work runs must still leave no pack and no sidecar entry.
	t.Run("stop latched during the git work", func(t *testing.T) {
		t.Parallel()

		fake := newComposeFake(t)
		r, cfg := composeRunner(t, fake)
		defer r.close()
		// A composition that stops the run while it is in flight, exactly the
		// ordering a sibling's failure produces.
		stopping := func(ctx context.Context, key, path, baseSHA string, srcs []ComposeSource) (string, string, []byte, error) {
			commit, tree, pack, err := fake.Compose(ctx, key, path, baseSHA, srcs)
			r.stop(errors.New("sibling failed mid-compose"))
			return commit, tree, pack, err
		}
		base := r.cfg.BaseSHA
		r.cfg.Compose = stopping
		if _, err := r.composeAndReplay(nil, "main/compose0", base, sources); err == nil ||
			!strings.Contains(err.Error(), "already stopping") {
			t.Fatalf("composeAndReplay err = %v, want the post-Compose stop refusal", err)
		}
		packPath, err := ComposedPackPath(cfg.RunDir, composeKey("main/compose0", base, sources))
		if err != nil {
			t.Fatalf("ComposedPackPath: %v", err)
		}
		if _, err := os.Stat(packPath); !os.IsNotExist(err) {
			t.Errorf("pack %s exists (err %v) after a mid-compose stop", packPath, err)
		}
		if _, err := os.Stat(compositionsPath(cfg.RunDir)); !os.IsNotExist(err) {
			t.Errorf("compositions.json exists (err %v) after a mid-compose stop", err)
		}
	})
}

// TestComposeTreeReplayRefusesTamperedSidecar (C9): a replayed record
// authorizes its commit only when every field still matches the journal-derived
// call, so an edited compositions.json can never pin a script's base= to a
// commit this run did not produce.
func TestComposeTreeReplayRefusesTamperedSidecar(t *testing.T) {
	t.Parallel()

	// One recorded composition, then a tampered copy per case.
	tamper := []struct {
		name   string
		break_ func(*ComposedTree)
		want   string
	}{
		{"mismatched base sha", func(rec *ComposedTree) { rec.BaseSHA = strings.Repeat("f", 40) }, "base_sha"},
		{"mismatched commit oid", func(rec *ComposedTree) { rec.CommitOID = strings.Repeat("e", 40) }, "does not hash to tree"},
		{"mismatched tree oid", func(rec *ComposedTree) { rec.TreeOID = strings.Repeat("d", 40) }, "does not hash to tree"},
		{"short commit oid", func(rec *ComposedTree) { rec.CommitOID = "deadbeef" }, "not a pinned"},
		{"mismatched source tree oid", func(rec *ComposedTree) { rec.Sources[0].TreeOID = "other-tree" }, "sources[0].tree_oid"},
		{"mismatched source base sha", func(rec *ComposedTree) {
			rec.Sources[0].BaseSHA = strings.Repeat("c", 40)
		}, "sources[0].base_sha"},
		{"mismatched source call key", func(rec *ComposedTree) { rec.Sources[0].CallKey = strings.Repeat("b", 64) }, "sources[0].call_key"},
		{"mismatched source call path", func(rec *ComposedTree) { rec.Sources[0].CallPath = "main/other" }, "sources[0].call_path"},
		{"mismatched source run id", func(rec *ComposedTree) { rec.Sources[0].HerderRunID = "run-other" }, "sources[0].herder_run_id"},
		{"mismatched source attempt", func(rec *ComposedTree) { rec.Sources[0].Attempt = 7 }, "sources[0].attempt"},
		{"dropped source", func(rec *ComposedTree) { rec.Sources = rec.Sources[:1] }, "sources 1, want 2"},
		{"mismatched path", func(rec *ComposedTree) { rec.Path = "main/compose9" }, "path"},
		{"mismatched source worktree", func(rec *ComposedTree) { rec.Sources[0].Worktree = "/wt/other" }, "sources[0].worktree"},
		{"mismatched source changed files", func(rec *ComposedTree) {
			rec.Sources[0].ChangedFiles = []string{"a/other.go"}
		}, "sources[0].changed_files"},
		{"mismatched source checks", func(rec *ComposedTree) { rec.Sources[0].Checks = []string{"make other"} }, "sources[0].checks"},
	}
	for _, tc := range tamper {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			fake := newComposeFake(t)
			cfg := composeConfig(t, fake, fakeResolver{})
			if _, err := runScript(t, cfg, composeScript, ""); err != nil {
				t.Fatalf("seed run: %v", err)
			}
			recs, err := ReadCompositions(cfg.RunDir)
			if err != nil || len(recs) != 1 {
				t.Fatalf("ReadCompositions = %v (err %v), want one record", recs, err)
			}
			tc.break_(&recs[0])
			if err := writeCompositions(cfg.RunDir, recs); err != nil {
				t.Fatal(err)
			}
			fake2 := newComposeFake(t)
			cfg.Exec = fake2
			cfg.Compose, cfg.EnsureComposed = fake2.Compose, fake2.EnsureComposed
			_, err = runScript(t, cfg, composeScript, "")
			if err == nil {
				t.Fatalf("replay of a tampered sidecar succeeded, want a fail-closed refusal")
			}
			if !strings.Contains(err.Error(), tc.want) {
				t.Errorf("error = %v, want it to contain %q", err, tc.want)
			}
			if n := fake2.numComposes(); n != 0 {
				t.Errorf("Compose calls = %d, want 0 (a tampered record must not re-compose either)", n)
			}
			// The two git-identity rows pass the record validation and are
			// then refused by the restore itself; every other row fails
			// before the restore is attempted.
			wantRestores := 0
			if tc.want == "does not hash to tree" {
				wantRestores = 1
			}
			if got := fake2.ensureCallsMade(); len(got) != wantRestores {
				t.Errorf("restore attempts = %v, want %d (a tampered record must never be authorized)", got, wantRestores)
			}
		})
	}
}

// TestComposeTreeReplayRefusesSharedHerderRunID (C12): two distinct call keys
// carrying the same herder run ID are ambiguous, so the source resolution
// fails closed instead of picking whichever key the index scan reached first.
func TestComposeTreeReplayRefusesSharedHerderRunID(t *testing.T) {
	t.Parallel()

	fake := newComposeFake(t)
	cfg := composeConfig(t, fake, fakeResolver{})
	const now = "2026-01-01T00:00:00Z"
	craftDirectJournal(t, cfg.RunDir, []craftedDirect{
		{Path: "main/implement0", Label: "a", RunID: "run-shared", Time: now, BaseSHA: cfg.BaseSHA},
		{Path: "main/implement1", Label: "b", RunID: "run-shared", Time: now, BaseSHA: cfg.BaseSHA},
	})
	_, err := runScript(t, cfg, `def main():
    return compose_tree(["run-shared"])
`, "")
	if err == nil || !strings.Contains(err.Error(), "share herder run") {
		t.Fatalf("err = %v, want the ambiguous shared-run refusal", err)
	}
}

// TestJournalRefusesBadTimeBeforeWriting (C3): appendDispatch and appendSettle
// parse the line's timestamp BEFORE appending, so a bad time fails without
// writing a line the in-memory index cannot mirror — which would leave
// j.idx.keys permanently behind journal.jsonl for the rest of the run.
func TestJournalRefusesBadTimeBeforeWriting(t *testing.T) {
	t.Parallel()

	j, err := openJournal(journalPath(t.TempDir()))
	if err != nil {
		t.Fatalf("openJournal: %v", err)
	}
	defer j.close()
	const key = "k1"
	if err := j.appendDispatch(&dispatchLine{Type: "dispatch", Time: now(), Key: key, Path: "main/implement0", Attempt: 1}); err != nil {
		t.Fatalf("appendDispatch: %v", err)
	}
	written := j.end

	if err := j.appendSettle(&settleLine{Type: "settle", Time: "not-a-time", Key: key, Path: "main/implement0", Attempt: 1, Status: StatusOK}); err == nil {
		t.Fatal("appendSettle with a bad time succeeded, want the parse error")
	}
	if j.end != written {
		t.Errorf("journal end = %d after a refused settle, want %d (no bytes written)", j.end, written)
	}
	if ks, ok := j.lookup(key); !ok || ks.settled() {
		t.Errorf("index after a refused settle = %+v (ok %v), want the dispatch-only state", ks, ok)
	}
	if err := j.appendDispatch(&dispatchLine{Type: "dispatch", Time: "not-a-time", Key: "k2", Path: "main/implement1", Attempt: 1}); err == nil {
		t.Fatal("appendDispatch with a bad time succeeded, want the parse error")
	}
	if _, ok := j.lookup("k2"); ok {
		t.Error("index holds a key whose dispatch line was refused")
	}
}

// TestCompositionKeyValidation (C6): a composition key names a packfile under
// the run directory, so a record carrying a traversal (or any non-sha256 key)
// is refused by ReadCompositions — the one door every reader goes through —
// and ComposedPackPath refuses it again for a direct caller.
func TestCompositionKeyValidation(t *testing.T) {
	t.Parallel()

	good := strings.Repeat("ab", 32)
	if p, err := ComposedPackPath("/run", good); err != nil || p != filepath.Join("/run", "composed", good[:16]+".pack") {
		t.Errorf("ComposedPackPath(good) = %q (err %v), want the composed pack path", p, err)
	}
	for _, key := range []string{
		"../../other", "", "abc", strings.ToUpper(good), strings.Repeat("g", 64),
		strings.Repeat("a", 63), strings.Repeat("a", 65), good + "/x", "../" + strings.Repeat("a", 61),
	} {
		if p, err := ComposedPackPath("/run", key); err == nil {
			t.Errorf("ComposedPackPath(%q) = %q, want a refusal", key, p)
		}
	}

	// A sidecar record whose key is a traversal fails closed at read time,
	// before any path is derived from it.
	runDir := t.TempDir()
	rec := ComposedTree{
		Key: "../../other", Path: "main/compose0", BaseSHA: strings.Repeat("1", 40),
		CommitOID: strings.Repeat("2", 40), TreeOID: strings.Repeat("3", 40),
	}
	if err := writeCompositions(runDir, []ComposedTree{rec}); err != nil {
		t.Fatal(err)
	}
	if _, err := ReadCompositions(runDir); err == nil || !strings.Contains(err.Error(), "key") {
		t.Errorf("ReadCompositions with a traversal key: err = %v, want a key refusal", err)
	}
	// Every other malformed OID is refused the same way.
	for name, break_ := range map[string]func(*ComposedTree){
		"commit oid": func(r *ComposedTree) { r.Key = good; r.CommitOID = "deadbeef" },
		"tree oid":   func(r *ComposedTree) { r.Key = good; r.TreeOID = strings.Repeat("z", 40) },
		"base sha":   func(r *ComposedTree) { r.Key = good; r.BaseSHA = "short" },
	} {
		bad := rec
		break_(&bad)
		if err := writeCompositions(runDir, []ComposedTree{bad}); err != nil {
			t.Fatal(err)
		}
		if _, err := ReadCompositions(runDir); err == nil {
			t.Errorf("ReadCompositions with a malformed %s succeeded, want a refusal", name)
		}
	}
	// An empty base_sha is still allowed: a composition record may carry none.
	emptyBase := rec
	emptyBase.Key, emptyBase.BaseSHA = good, ""
	if err := writeCompositions(runDir, []ComposedTree{emptyBase}); err != nil {
		t.Fatal(err)
	}
	if _, err := ReadCompositions(runDir); err != nil {
		t.Errorf("ReadCompositions with an empty base_sha: %v, want it allowed", err)
	}
}

// TestReadCompositionsRefusesSymlink (C7): the sidecar is read through
// os.OpenRoot(runDir), so a symlinked compositions.json — whether it points
// outside the run directory or at another run's sidecar inside it — fails
// closed instead of loading a record the run never wrote.
func TestReadCompositionsRefusesSymlink(t *testing.T) {
	t.Parallel()

	rec := ComposedTree{
		Key: strings.Repeat("ab", 32), Path: "main/compose0", BaseSHA: strings.Repeat("1", 40),
		CommitOID: strings.Repeat("2", 40), TreeOID: strings.Repeat("3", 40),
	}
	outside := t.TempDir()
	if err := writeCompositions(outside, []ComposedTree{rec}); err != nil {
		t.Fatal(err)
	}
	// One link pointing outside the run directory (which os.OpenRoot itself
	// refuses), one pointing at another sidecar inside the same run directory:
	// that second link is relative, so os.OpenRoot would follow it and only
	// the explicit root.Lstat guard refuses it.
	refused := func(name, runDir, target string) {
		t.Helper()
		if err := os.Symlink(target, filepath.Join(runDir, "compositions.json")); err != nil {
			t.Skipf("symlink: %v", err)
		}
		if got, err := ReadCompositions(runDir); err == nil {
			t.Errorf("ReadCompositions followed a compositions.json symlink %s: got %+v, want a refusal", name, got)
		}
	}
	refused("outside run dir", t.TempDir(), filepath.Join(outside, "compositions.json"))
	runDir := t.TempDir()
	if err := writeCompositions(runDir, []ComposedTree{rec}); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(filepath.Join(runDir, "compositions.json"), filepath.Join(runDir, "real-target")); err != nil {
		t.Fatal(err)
	}
	refused("inside run dir", runDir, "real-target")
	// A missing run directory still reads as no compositions.
	if got, err := ReadCompositions(filepath.Join(t.TempDir(), "absent")); err != nil || got != nil {
		t.Errorf("ReadCompositions(absent run dir) = %+v (err %v), want nil, nil", got, err)
	}
}

// TestComposeTreeRefusesSymlinkedComposedDir (C6): a symlink planted at
// <runDir>/composed must be refused before any pack is written, so a
// compose_tree() run can never write composed content outside the run
// directory — and the symlink's target stays untouched.
func TestComposeTreeRefusesSymlinkedComposedDir(t *testing.T) {
	t.Parallel()

	fake := newComposeFake(t)
	cfg := composeConfig(t, fake, fakeResolver{})
	outside := t.TempDir()
	if err := os.Symlink(outside, filepath.Join(cfg.RunDir, "composed")); err != nil {
		t.Skipf("symlink: %v", err)
	}
	_, err := runScript(t, cfg, composeScript, "")
	if err == nil || !strings.Contains(err.Error(), "symlink") {
		t.Fatalf("compose_tree err = %v, want a symlink refusal", err)
	}
	if n := fake.numComposes(); n != 1 {
		t.Errorf("Compose calls = %d, want 1 (the git work precedes the pack write)", n)
	}
	ents, rerr := os.ReadDir(outside)
	if rerr != nil {
		t.Fatal(rerr)
	}
	if len(ents) != 0 {
		t.Errorf("symlinked composed dir received %d entries (%v), want none", len(ents), ents)
	}
	if _, err := os.Stat(compositionsPath(cfg.RunDir)); !os.IsNotExist(err) {
		t.Errorf("compositions.json exists (err %v) after a refused composition", err)
	}
}

// TestBasePinnedReviewProjectsBaseSHA (C7): a base-pinned review's dispatch
// line journals the composed commit it ran in, and the read-only CallState
// projects it — so `drover logs --diff` and the web diff view diff that
// review's worktree against C instead of the run's pinned HEAD. An ordinary
// review's dispatch line still carries no base_sha at all.
func TestBasePinnedReviewProjectsBaseSHA(t *testing.T) {
	t.Parallel()

	sc := newReviewCleanerFake()
	cfg, composed := reviewBaseSetup(t, sc)
	if _, err := runScript(t, cfg, baseReviewScript(`agent("review it", model="m", label="rv", base=c["commit"])`), ""); err != nil {
		t.Fatalf("run: %v", err)
	}
	states, err := ReadState(cfg.RunDir)
	if err != nil {
		t.Fatalf("ReadState: %v", err)
	}
	var review *CallState
	for i, cs := range states {
		if cs.Kind == CallKindReview {
			review = &states[i]
		}
	}
	if review == nil {
		t.Fatalf("states = %+v, want the one review call", states)
	}
	if review.BaseSHA != composed {
		t.Errorf("base-pinned review CallState.BaseSHA = %q, want the composed commit %s", review.BaseSHA, composed)
	}
	if review.Direct != nil {
		t.Errorf("review CallState.Direct = %+v, want nil (a review carries no direct spec)", review.Direct)
	}

	// The journaled dispatch line names it too, at the line's top level; an
	// ordinary review's dispatch line still carries no base_sha at all.
	if got := dispatchBaseSHA(t, cfg.RunDir, "main/agent0"); got != composed {
		t.Errorf("journaled review dispatch base_sha = %q, want the composed commit %s", got, composed)
	}
	plain := newReviewCleanerFake()
	cfgPlain, _ := reviewBaseSetup(t, plain)
	if _, err := runScript(t, cfgPlain, `def main():
    return agent("review it", model="m", label="rv")
`, ""); err != nil {
		t.Fatalf("plain run: %v", err)
	}
	if got := dispatchBaseSHA(t, cfgPlain.RunDir, "main/agent0"); got != "" {
		t.Errorf("an ordinary review's dispatch line gained base_sha %q, want it absent", got)
	}
	plainStates, err := ReadState(cfgPlain.RunDir)
	if err != nil {
		t.Fatalf("ReadState: %v", err)
	}
	for _, cs := range plainStates {
		if cs.BaseSHA != "" {
			t.Errorf("ordinary review CallState.BaseSHA = %q, want empty", cs.BaseSHA)
		}
	}
}

// dispatchBaseSHA returns the top-level base_sha a call path's dispatch line
// carries in the run's journal, "" when the line names none. Reading the line
// as raw JSON keeps a nested direct.base_sha from being mistaken for it.
func dispatchBaseSHA(t *testing.T, runDir, path string) string {
	t.Helper()
	raw, err := os.ReadFile(journalPath(runDir))
	if err != nil {
		t.Fatal(err)
	}
	for _, line := range strings.Split(string(raw), "\n") {
		if strings.TrimSpace(line) == "" {
			continue
		}
		var d struct {
			Type    string `json:"type"`
			Path    string `json:"path"`
			BaseSHA string `json:"base_sha"`
		}
		if json.Unmarshal([]byte(line), &d) != nil {
			continue
		}
		if d.Type == "dispatch" && d.Path == path {
			return d.BaseSHA
		}
	}
	return ""
}
