package engine

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// lookupStub returns a ModuleLookup that serves canned sources by name.
func lookupStub(modules map[string]string) ModuleLookup {
	return func(name string) ([]byte, string, bool) {
		src, ok := modules[name]
		if !ok {
			return nil, "", false
		}
		return []byte(src), "@drover/" + name, true
	}
}

// ---- ResolveModules: specifier resolution ----

// TestResolveModulesDrover: @drover/ specifiers resolve through the lookup
// and are keyed by their canonical ID.
func TestResolveModulesDrover(t *testing.T) {
	t.Parallel()
	root := `load("@drover/lib", "helper")
def main():
    return helper()
`
	modules, err := ResolveModules([]byte(root), t.TempDir(), "", lookupStub(map[string]string{
		"lib": "def helper():\n    return 42\n",
	}))
	if err != nil {
		t.Fatalf("ResolveModules: %v", err)
	}
	if len(modules) != 1 {
		t.Fatalf("got %d modules, want 1", len(modules))
	}
	if _, ok := modules["@drover/lib"]; !ok {
		t.Errorf("modules keyed %v, want @drover/lib", keysOf(modules))
	}
}

// TestResolveModulesRelative: ./relative.star specifiers resolve against the
// script root and are keyed by their clean root-relative path.
func TestResolveModulesRelative(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	if err := os.MkdirAll(filepath.Join(dir, "helpers"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "helpers", "a.star"), []byte("value = 1\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	root := `load("./helpers/a.star", "value")
def main():
    return value
`
	modules, err := ResolveModules([]byte(root), dir, "", nil)
	if err != nil {
		t.Fatalf("ResolveModules: %v", err)
	}
	if _, ok := modules["./helpers/a.star"]; !ok {
		t.Errorf("modules keyed %v, want ./helpers/a.star", keysOf(modules))
	}
}

// TestResolveModulesTransitive: nested relative loads resolve against the
// importing module's directory, not the root.
func TestResolveModulesTransitive(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	if err := os.MkdirAll(filepath.Join(dir, "helpers"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "helpers", "b.star"), []byte("b = 2\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "helpers", "a.star"), []byte("load(\"./b.star\", \"b\")\na = b + 1\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	root := `load("./helpers/a.star", "a")
def main():
    return a
`
	modules, err := ResolveModules([]byte(root), dir, "", nil)
	if err != nil {
		t.Fatalf("ResolveModules: %v", err)
	}
	if len(modules) != 2 {
		t.Fatalf("got %d modules, want 2: %v", len(modules), keysOf(modules))
	}
	for _, want := range []string{"./helpers/a.star", "./helpers/b.star"} {
		if _, ok := modules[want]; !ok {
			t.Errorf("missing module %q; got %v", want, keysOf(modules))
		}
	}
}

// TestResolveModulesCycle: a load cycle is detected and refused cleanly.
func TestResolveModulesCycle(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "a.star"), []byte("load(\"./b.star\", \"b\")\na = 1\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "b.star"), []byte("load(\"./a.star\", \"a\")\nb = 2\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	root := `load("./a.star", "a")
def main():
    return a
`
	_, err := ResolveModules([]byte(root), dir, "", nil)
	if err == nil || !strings.Contains(err.Error(), "cycle") {
		t.Errorf("got err %v, want a cycle error", err)
	}
}

// TestResolveModulesSelfCycle: a module that loads itself is a cycle.
func TestResolveModulesSelfCycle(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "a.star"), []byte("load(\"./a.star\", \"a\")\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	root := `load("./a.star", "a")
def main():
    return a
`
	_, err := ResolveModules([]byte(root), dir, "", nil)
	if err == nil || !strings.Contains(err.Error(), "cycle") {
		t.Errorf("got err %v, want a cycle error", err)
	}
}

// TestResolveModulesDotDotEscape: a relative specifier that escapes the
// script root via ".." is refused.
func TestResolveModulesDotDotEscape(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	sub := filepath.Join(dir, "sub")
	if err := os.MkdirAll(sub, 0o755); err != nil {
		t.Fatal(err)
	}
	// secret.star lives OUTSIDE the script root.
	outside := filepath.Join(filepath.Dir(dir), "secret.star")
	if err := os.WriteFile(outside, []byte("secret = 1\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	defer os.Remove(outside)
	root := `load("./sub/../../secret.star", "secret")
def main():
    return secret
`
	_, err := ResolveModules([]byte(root), sub, "", nil)
	if err == nil || !strings.Contains(err.Error(), "escapes") {
		t.Errorf("got err %v, want an escape error", err)
	}
}

// TestResolveModulesAbsoluteRefused: an absolute path specifier is refused.
func TestResolveModulesAbsoluteRefused(t *testing.T) {
	t.Parallel()
	root := `load("/etc/passwd", "x")
def main():
    return x
`
	_, err := ResolveModules([]byte(root), t.TempDir(), "", nil)
	if err == nil {
		t.Error("absolute specifier accepted, want refusal")
	}
}

// TestResolveModulesSymlinkEscape: a symlink inside the root that points
// outside is refused by os.OpenRoot containment.
func TestResolveModulesSymlinkEscape(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	outside := t.TempDir()
	secret := filepath.Join(outside, "secret.star")
	if err := os.WriteFile(secret, []byte("secret = 1\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(dir, "link.star")
	if err := os.Symlink(secret, link); err != nil {
		t.Skipf("symlinks not available: %v", err)
	}
	root := `load("./link.star", "secret")
def main():
    return secret
`
	_, err := ResolveModules([]byte(root), dir, "", nil)
	if err == nil {
		t.Error("symlink escape accepted, want refusal")
	}
}

// TestResolveModulesUnknownDrover: an unknown @drover/ name fails closed.
func TestResolveModulesUnknownDrover(t *testing.T) {
	t.Parallel()
	root := `load("@drover/nonexistent", "x")
def main():
    return x
`
	_, err := ResolveModules([]byte(root), t.TempDir(), "", lookupStub(map[string]string{}))
	if err == nil || !strings.Contains(err.Error(), "unknown") {
		t.Errorf("got err %v, want an unknown-module error", err)
	}
}

// TestResolveModulesUnsupportedSpecifier: a bare specifier that is neither
// @drover/ nor ./ is refused.
func TestResolveModulesUnsupportedSpecifier(t *testing.T) {
	t.Parallel()
	root := `load("bare.star", "x")
def main():
    return x
`
	_, err := ResolveModules([]byte(root), t.TempDir(), "", nil)
	if err == nil || !strings.Contains(err.Error(), "unsupported") {
		t.Errorf("got err %v, want an unsupported-specifier error", err)
	}
}

// TestResolveModulesNoLoads: a script with no load() statements resolves to
// an empty module map.
func TestResolveModulesNoLoads(t *testing.T) {
	t.Parallel()
	modules, err := ResolveModules([]byte("def main():\n    return 1\n"), t.TempDir(), "", nil)
	if err != nil {
		t.Fatalf("ResolveModules: %v", err)
	}
	if len(modules) != 0 {
		t.Errorf("got %d modules, want 0", len(modules))
	}
}

// ---- Engine.Run with modules ----

// TestRunWithDroverModule: a script that loads an @drover/ module runs
// end to end when Config.ModuleLookup is set.
func TestRunWithDroverModule(t *testing.T) {
	t.Parallel()
	script := `
load("@drover/lib", "double")
def main():
    return double(21)
`
	cfg := testConfig(t, &fakeExec{}, fakeResolver{})
	cfg.ModuleLookup = lookupStub(map[string]string{
		"lib": "def double(x):\n    return x * 2\n",
	})
	result, err := Run(context.Background(), cfg, []byte(script), "test.star", json.RawMessage("{}"))
	if err != nil {
		t.Fatalf("run: %v", err)
	}
	assertJSONEqual(t, "result", result, "42")
}

// TestRunWithRelativeModule: a script that loads a ./relative.star module
// runs end to end when Config.ScriptRootDir points at the module directory.
func TestRunWithRelativeModule(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "helper.star"), []byte("def triple(x):\n    return x * 3\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	script := `
load("./helper.star", "triple")
def main():
    return triple(7)
`
	cfg := testConfig(t, &fakeExec{}, fakeResolver{})
	cfg.ScriptRootDir = dir
	cfg.ModuleLookup = lookupStub(map[string]string{})
	result, err := Run(context.Background(), cfg, []byte(script), "test.star", json.RawMessage("{}"))
	if err != nil {
		t.Fatalf("run: %v", err)
	}
	assertJSONEqual(t, "result", result, "21")
}

// TestRunModulesNilWithLoads: a script with load() statements and neither
// Modules nor ModuleLookup fails closed.
func TestRunModulesNilWithLoads(t *testing.T) {
	t.Parallel()
	script := `
load("@drover/lib", "x")
def main():
    return x
`
	cfg := testConfig(t, &fakeExec{}, fakeResolver{})
	_, err := Run(context.Background(), cfg, []byte(script), "test.star", json.RawMessage("{}"))
	if err == nil || !strings.Contains(err.Error(), "Modules") {
		t.Errorf("got err %v, want a Modules-not-configured error", err)
	}
}

// TestRunModulesNilNoLoads: a script with no load() statements runs fine
// with Modules nil (backward compatibility).
func TestRunModulesNilNoLoads(t *testing.T) {
	t.Parallel()
	script := `def main():
    return 1
`
	cfg := testConfig(t, &fakeExec{}, fakeResolver{})
	result, err := Run(context.Background(), cfg, []byte(script), "test.star", json.RawMessage("{}"))
	if err != nil {
		t.Fatalf("run: %v", err)
	}
	assertJSONEqual(t, "result", result, "1")
}

// ---- Module purity: top-level side effects fail closed ----

// TestModuleTopLevelAgentRefused: agent() at a module's top level fails.
func TestModuleTopLevelAgentRefused(t *testing.T) {
	t.Parallel()
	script := `
load("@drover/bad", "x")
def main():
    return x
`
	cfg := testConfig(t, &fakeExec{}, fakeResolver{})
	cfg.ModuleLookup = lookupStub(map[string]string{
		"bad": `result = agent("prompt", model="m")
x = 1
`,
	})
	_, err := Run(context.Background(), cfg, []byte(script), "test.star", json.RawMessage("{}"))
	if err == nil || !strings.Contains(err.Error(), "loading") {
		t.Errorf("got err %v, want a loading-side-effect error", err)
	}
}

// TestModuleTopLevelParallelRefused: parallel() at a module's top level fails.
func TestModuleTopLevelParallelRefused(t *testing.T) {
	t.Parallel()
	script := `
load("@drover/bad", "x")
def main():
    return x
`
	cfg := testConfig(t, &fakeExec{}, fakeResolver{})
	cfg.ModuleLookup = lookupStub(map[string]string{
		"bad": `results = parallel([lambda: 1])
x = 1
`,
	})
	_, err := Run(context.Background(), cfg, []byte(script), "test.star", json.RawMessage("{}"))
	if err == nil || !strings.Contains(err.Error(), "loading") {
		t.Errorf("got err %v, want a loading-side-effect error", err)
	}
}

// TestModuleTopLevelPlanRefused: plan() at a module's top level fails (plan
// is not even in the module's predeclared globals).
func TestModuleTopLevelPlanRefused(t *testing.T) {
	t.Parallel()
	script := `
load("@drover/bad", "x")
def main():
    return x
`
	cfg := testConfig(t, &fakeExec{}, fakeResolver{})
	cfg.ModuleLookup = lookupStub(map[string]string{
		"bad": `plan(["a"])
x = 1
`,
	})
	_, err := Run(context.Background(), cfg, []byte(script), "test.star", json.RawMessage("{}"))
	if err == nil {
		t.Error("plan() at module top level accepted, want refusal")
	}
}

// TestModuleNoArgs: args is not in a module's predeclared globals.
func TestModuleNoArgs(t *testing.T) {
	t.Parallel()
	script := `
load("@drover/bad", "x")
def main():
    return x
`
	cfg := testConfig(t, &fakeExec{}, fakeResolver{})
	cfg.ModuleLookup = lookupStub(map[string]string{
		"bad": `x = args["key"]
`,
	})
	_, err := Run(context.Background(), cfg, []byte(script), "test.star", json.RawMessage("{}"))
	if err == nil {
		t.Error("args reference in module accepted, want refusal")
	}
}

// TestModuleStaticChecks: literal agent() calls in a loaded module go through
// staticChecks (requireMain=false): a bad option name fails at compile time.
func TestModuleStaticChecks(t *testing.T) {
	t.Parallel()
	script := `
load("@drover/bad", "x")
def main():
    return x
`
	cfg := testConfig(t, &fakeExec{}, fakeResolver{})
	cfg.ModuleLookup = lookupStub(map[string]string{
		"bad": `def f():
    return agent("p", model="m", bogus_option=1)
x = 1
`,
	})
	_, err := Run(context.Background(), cfg, []byte(script), "test.star", json.RawMessage("{}"))
	if err == nil || !strings.Contains(err.Error(), "bogus_option") {
		t.Errorf("got err %v, want a static-check error naming bogus_option", err)
	}
}

// TestModuleNoMainRequired: a loaded module does not need a main() function.
func TestModuleNoMainRequired(t *testing.T) {
	t.Parallel()
	script := `
load("@drover/lib", "value")
def main():
    return value
`
	cfg := testConfig(t, &fakeExec{}, fakeResolver{})
	cfg.ModuleLookup = lookupStub(map[string]string{
		"lib": "value = 42\n",
	})
	result, err := Run(context.Background(), cfg, []byte(script), "test.star", json.RawMessage("{}"))
	if err != nil {
		t.Fatalf("run: %v", err)
	}
	assertJSONEqual(t, "result", result, "42")
}

// ---- Frozen globals ----

// TestModuleGlobalsFrozen: exported module globals are frozen before caching,
// so a script cannot mutate them across loads.
func TestModuleGlobalsFrozen(t *testing.T) {
	t.Parallel()
	script := `
load("@drover/lib", "shared_list")
def main():
    shared_list.append(99)
    return shared_list
`
	cfg := testConfig(t, &fakeExec{}, fakeResolver{})
	cfg.ModuleLookup = lookupStub(map[string]string{
		"lib": "shared_list = [1, 2, 3]\n",
	})
	_, err := Run(context.Background(), cfg, []byte(script), "test.star", json.RawMessage("{}"))
	if err == nil {
		t.Error("mutating a frozen module global accepted, want refusal")
	}
}

// TestModuleDiamondLoad: two modules loading the same shared dependency get
// the same frozen globals (diamond dependency).
func TestModuleDiamondLoad(t *testing.T) {
	t.Parallel()
	script := `
load("@drover/a", "a_val")
load("@drover/b", "b_val")
def main():
    return [a_val, b_val]
`
	cfg := testConfig(t, &fakeExec{}, fakeResolver{})
	cfg.ModuleLookup = lookupStub(map[string]string{
		"common": "shared = [1, 2]\n",
		"a":      "load(\"@drover/common\", \"shared\")\na_val = shared\n",
		"b":      "load(\"@drover/common\", \"shared\")\nb_val = shared\n",
	})
	result, err := Run(context.Background(), cfg, []byte(script), "test.star", json.RawMessage("{}"))
	if err != nil {
		t.Fatalf("run: %v", err)
	}
	assertJSONEqual(t, "result", result, "[[1,2],[1,2]]")
}

// ---- Composition: replay key stability ----

// TestComposeModulesReplayStable: composing two module calls in one script
// keeps replay keys stable across resume. The first run settles all calls;
// the second run (resume) makes zero executor calls and returns identical
// JSON.
func TestComposeModulesReplayStable(t *testing.T) {
	t.Parallel()
	script := `
load("@drover/mod_a", "run_a")
load("@drover/mod_b", "run_b")
def main():
    a = run_a({"prompt": "first"})
    b = run_b({"prompt": "second"})
    return {"a": a, "b": b}
`
	lookup := lookupStub(map[string]string{
		"mod_a": `def run_a(cfg):
    return agent(cfg["prompt"], model="m", label="a")
`,
		"mod_b": `def run_b(cfg):
    return agent(cfg["prompt"], model="m", label="b")
`,
	})
	fake1 := &fakeExec{}
	cfg := testConfig(t, fake1, fakeResolver{})
	cfg.ModuleLookup = lookup
	result1, err := Run(context.Background(), cfg, []byte(script), "test.star", json.RawMessage("{}"))
	if err != nil {
		t.Fatalf("run 1: %v", err)
	}
	if n := fake1.numCalls(); n != 2 {
		t.Fatalf("run 1: got %d calls, want 2", n)
	}
	// Resume: same RunDir, fresh executor. Zero new calls, identical result.
	fake2 := &fakeExec{}
	cfg.Exec = fake2
	result2, err := Run(context.Background(), cfg, []byte(script), "test.star", json.RawMessage("{}"))
	if err != nil {
		t.Fatalf("run 2: %v", err)
	}
	if n := fake2.numCalls(); n != 0 {
		t.Errorf("run 2: got %d calls, want 0 (full replay)", n)
	}
	assertJSONEqual(t, "resume result", result2, string(result1))
}

// TestComposeModulesConditionalSlotStable: a module with a conditional call
// slot (fixed-slot parallel pattern) keeps downstream replay keys stable when
// the condition flips on resume.
func TestComposeModulesConditionalSlotStable(t *testing.T) {
	t.Parallel()
	script := `
load("@drover/racer", "run_race")
load("@drover/after", "run_after")
def main():
    r = run_race({"flag": args["flag"]})
    a = run_after({"prompt": "after"})
    return {"race": r, "after": a}
`
	lookup := lookupStub(map[string]string{
		"racer": `def run_race(cfg):
    # Fixed-slot pattern: the conditional call always occupies parallel slot 0.
    thunk = lambda: None
    if cfg["flag"]:
        thunk = lambda: agent("judge prompt", model="m", label="judge")
    result = parallel([thunk])[0]
    return result
`,
		"after": `def run_after(cfg):
    return agent(cfg["prompt"], model="m", label="after")
`,
	})
	// Run 1: flag=false, so the judge slot is a no-op. Only "after" dispatches.
	fake1 := &fakeExec{}
	cfg := testConfig(t, fake1, fakeResolver{})
	cfg.ModuleLookup = lookup
	args1 := json.RawMessage(`{"flag": false}`)
	result1, err := Run(context.Background(), cfg, []byte(script), "test.star", args1)
	if err != nil {
		t.Fatalf("run 1: %v", err)
	}
	if n := fake1.numCalls(); n != 1 {
		t.Fatalf("run 1: got %d calls, want 1 (only after)", n)
	}
	// Run 2 (resume): flag=true, so the judge slot activates. The judge
	// dispatches at its reserved slot; "after" replays from the journal
	// without shifting its key.
	fake2 := &fakeExec{}
	cfg.Exec = fake2
	args2 := json.RawMessage(`{"flag": true}`)
	_, err = Run(context.Background(), cfg, []byte(script), "test.star", args2)
	if err != nil {
		t.Fatalf("run 2: %v", err)
	}
	// The judge is new (1 call); "after" must NOT re-dispatch (its key is
	// stable because the judge slot was always reserved at parallel0).
	labels := fake2.labels()
	if len(labels) != 1 || labels[0] != "judge" {
		t.Errorf("run 2: got calls %v, want exactly [judge] (after must replay)", labels)
	}
	_ = result1
}

// ---- Pre-populated Config.Modules: cycle guard, phase guard, precompile ----

// TestPrepopulatedModulesCycleRefused: a pre-populated Config.Modules map
// with a load cycle (A loads B, B loads A) fails with a clean cycle error
// from the host's loadingSet guard, not a stack overflow.
func TestPrepopulatedModulesCycleRefused(t *testing.T) {
	t.Parallel()
	script := `
load("@drover/a", "x")
def main():
    return x
`
	cfg := testConfig(t, &fakeExec{}, fakeResolver{})
	cfg.Modules = map[string][]byte{
		"@drover/a": []byte("load(\"@drover/b\", \"y\")\nx = y\n"),
		"@drover/b": []byte("load(\"@drover/a\", \"x\")\ny = x\n"),
	}
	_, err := Run(context.Background(), cfg, []byte(script), "test.star", json.RawMessage("{}"))
	if err == nil || !strings.Contains(err.Error(), "cycle") {
		t.Errorf("got err %v, want a cycle error", err)
	}
}

// TestPrepopulatedModulesSelfCycleRefused: a pre-populated module that loads
// itself fails with a clean cycle error.
func TestPrepopulatedModulesSelfCycleRefused(t *testing.T) {
	t.Parallel()
	script := `
load("@drover/a", "x")
def main():
    return x
`
	cfg := testConfig(t, &fakeExec{}, fakeResolver{})
	cfg.Modules = map[string][]byte{
		"@drover/a": []byte("load(\"@drover/a\", \"y\")\nx = y\n"),
	}
	_, err := Run(context.Background(), cfg, []byte(script), "test.star", json.RawMessage("{}"))
	if err == nil || !strings.Contains(err.Error(), "cycle") {
		t.Errorf("got err %v, want a cycle error", err)
	}
}

// TestModuleTopLevelPhaseRefused: phase() at a module's top level fails
// closed (the host.phase loading guard), like every other flow builtin.
func TestModuleTopLevelPhaseRefused(t *testing.T) {
	t.Parallel()
	script := `
load("@drover/bad", "x")
def main():
    return x
`
	cfg := testConfig(t, &fakeExec{}, fakeResolver{})
	cfg.ModuleLookup = lookupStub(map[string]string{
		"bad": `phase("sneaky")
x = 1
`,
	})
	_, err := Run(context.Background(), cfg, []byte(script), "test.star", json.RawMessage("{}"))
	if err == nil || !strings.Contains(err.Error(), "loading") {
		t.Errorf("got err %v, want a loading-side-effect error", err)
	}
}

// TestModulePrecompileBeforeRunDir: a module with a syntax error fails before
// reports/ is created in RunDir (the engine pre-compiles every resolved
// module upfront).
func TestModulePrecompileBeforeRunDir(t *testing.T) {
	t.Parallel()
	script := `
load("@drover/bad", "x")
def main():
    return x
`
	cfg := testConfig(t, &fakeExec{}, fakeResolver{})
	cfg.ModuleLookup = lookupStub(map[string]string{
		"bad": "def broken(:\n    pass\n",
	})
	_, err := Run(context.Background(), cfg, []byte(script), "test.star", json.RawMessage("{}"))
	if err == nil {
		t.Fatal("syntax error in module accepted, want refusal")
	}
	if _, statErr := os.Stat(filepath.Join(cfg.RunDir, "reports")); !os.IsNotExist(statErr) {
		t.Errorf("reports/ exists after module syntax error: %v", statErr)
	}
}

// TestModuleStaticErrorBeforeRunDir: a module with a static error (bad
// agent() option) fails before reports/ is created in RunDir.
func TestModuleStaticErrorBeforeRunDir(t *testing.T) {
	t.Parallel()
	script := `
load("@drover/bad", "x")
def main():
    return x
`
	cfg := testConfig(t, &fakeExec{}, fakeResolver{})
	cfg.ModuleLookup = lookupStub(map[string]string{
		"bad": `def f():
    return agent("p", model="m", bogus_option=1)
x = 1
`,
	})
	_, err := Run(context.Background(), cfg, []byte(script), "test.star", json.RawMessage("{}"))
	if err == nil || !strings.Contains(err.Error(), "bogus_option") {
		t.Errorf("got err %v, want a static-check error naming bogus_option", err)
	}
	if _, statErr := os.Stat(filepath.Join(cfg.RunDir, "reports")); !os.IsNotExist(statErr) {
		t.Errorf("reports/ exists after module static error: %v", statErr)
	}
}

// TestResolveModulesRootSelfLoad: a script that loads itself via a relative
// specifier is detected as a cycle when the root's relative path is known.
func TestResolveModulesRootSelfLoad(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	root := `load("./main.star", "x")
def main():
    return x
`
	if err := os.WriteFile(filepath.Join(dir, "main.star"), []byte(root), 0o644); err != nil {
		t.Fatal(err)
	}
	_, err := ResolveModules([]byte(root), dir, "main.star", nil)
	if err == nil || !strings.Contains(err.Error(), "cycle") {
		t.Errorf("got err %v, want a cycle error for root self-load", err)
	}
}

// TestRunRelativeOnlyNoLookup: a script with only ./relative.star loads runs
// with ScriptRootDir set and ModuleLookup nil (no @drover/ loads needed).
func TestRunRelativeOnlyNoLookup(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "helper.star"), []byte("def triple(x):\n    return x * 3\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	script := `
load("./helper.star", "triple")
def main():
    return triple(7)
`
	cfg := testConfig(t, &fakeExec{}, fakeResolver{})
	cfg.ScriptRootDir = dir
	// ModuleLookup is deliberately nil: relative-only scripts need no lookup.
	result, err := Run(context.Background(), cfg, []byte(script), "test.star", json.RawMessage("{}"))
	if err != nil {
		t.Fatalf("run: %v", err)
	}
	assertJSONEqual(t, "result", result, "21")
}

// ---- helpers ----

func keysOf(m map[string][]byte) []string {
	var out []string
	for k := range m {
		out = append(out, k)
	}
	return out
}
