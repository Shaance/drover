package workflows

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"testing"

	"github.com/Shaance/drover/internal/engine"
)

func TestBuiltinNames(t *testing.T) {
	t.Parallel()

	want := []string{"ab_eval", "council", "debate", "panel", "race", "ship", "swarm", "wave"}
	if got := BuiltinNames(); !reflect.DeepEqual(got, want) {
		t.Errorf("BuiltinNames() = %v, want %v", got, want)
	}
	// The shared library directory must NEVER appear as a runnable workflow.
	for _, name := range BuiltinNames() {
		if name == "lib" {
			t.Errorf("BuiltinNames() lists \"lib\": the shared library is loadable via @drover/lib but not runnable")
		}
	}
}

// TestModuleSource: @drover/<name> serves ONLY the pure library modules from
// Lib (lib/*.star). Runnable entrypoints (ab_eval, panel, ship, swarm)
// reference args/plan and can never compile as modules, so they return
// ok=false. Traversal names are rejected. Repo and user overrides can never
// hijack a @drover/ specifier.
func TestModuleSource(t *testing.T) {
	t.Parallel()

	for _, name := range []string{"lib", "council", "wave", "debate", "race"} {
		src, id, ok := ModuleSource(name)
		if !ok {
			t.Errorf("ModuleSource(%q) not ok, want ok (pure lib module)", name)
			continue
		}
		if id != "@drover/"+name {
			t.Errorf("ModuleSource(%q) id = %q, want @drover/%s", name, id, name)
		}
		if len(src) == 0 {
			t.Errorf("ModuleSource(%q) empty source", name)
		}
	}
	// Runnable entrypoints are NOT loadable as modules.
	for _, name := range []string{"ab_eval", "ship", "panel", "swarm"} {
		if _, _, ok := ModuleSource(name); ok {
			t.Errorf("ModuleSource(%q) ok, want not ok (runnable entrypoint, not a pure module)", name)
		}
	}
	// Traversal and unknown names are rejected.
	for _, name := range []string{"nope", "..", "../lib", "a/b", `a\b`, "", "."} {
		if _, _, ok := ModuleSource(name); ok {
			t.Errorf("ModuleSource(%q) ok, want not ok", name)
		}
	}
	// The lib source is the shared library with check_path.
	src, _, ok := ModuleSource("lib")
	if !ok {
		t.Fatalf("ModuleSource(lib) not ok")
	}
	if !bytes.Contains(src, []byte("def check_path")) {
		t.Errorf("ModuleSource(lib) source missing check_path")
	}
}

// TestBuiltinSourceMatchesDisk: every embedded script is byte-identical to
// the file on disk, and an unknown name is not ok.
func TestBuiltinSourceMatchesDisk(t *testing.T) {
	t.Parallel()

	for _, name := range BuiltinNames() {
		src, filename, ok := BuiltinSource(name)
		if !ok {
			t.Errorf("BuiltinSource(%q) not ok", name)
			continue
		}
		if filename != name+".star" {
			t.Errorf("BuiltinSource(%q) filename = %q", name, filename)
		}
		disk, err := os.ReadFile(filename)
		if err != nil {
			t.Errorf("reading %s: %v", filename, err)
			continue
		}
		if !bytes.Equal(src, disk) {
			t.Errorf("embedded %s differs from the file on disk", filename)
		}
	}
	if _, _, ok := BuiltinSource("nope"); ok {
		t.Errorf("BuiltinSource(nope) ok, want not ok")
	}
}

// TestBuiltinLoadParse: every embedded workflow loads and parses through the
// engine. engine.Run compiles the script and runs the static checks before it
// creates the run directory's reports/ directory, so that directory existing
// proves the embedded bytes compiled; with empty args each script then fails
// its own upfront validation, which this test does not care about.
func TestBuiltinLoadParse(t *testing.T) {
	t.Parallel()

	for _, name := range BuiltinNames() {
		t.Run(name, func(t *testing.T) {
			src, filename, ok := BuiltinSource(name)
			if !ok {
				t.Fatalf("BuiltinSource(%q) not ok", name)
			}
			dir := t.TempDir()
			cfg := engine.Config{
				RunDir:       filepath.Join(dir, "run"),
				WorkDir:      filepath.Join(dir, "work"),
				Exec:         &fakeExec{},
				Routes:       fakeResolver{},
				Progress:     &bytes.Buffer{},
				ModuleLookup: ModuleSource,
			}
			_, err := engine.Run(context.Background(), cfg, src, filename, json.RawMessage("{}"))
			if _, statErr := os.Stat(filepath.Join(cfg.RunDir, "reports")); statErr != nil {
				t.Fatalf("engine did not get past compile (run err: %v): %v", err, statErr)
			}
		})
	}
}

// TestLibModulesCompileClean: every embedded library module is pure (no
// args, no plan(), no main() — enforced by the engine's module predeclared
// surface, which excludes args and plan) and compiles cleanly with its own
// transitive load graph. ValidateScript compiles the root and every resolved
// module and runs static checks, returning any error directly.
func TestLibModulesCompileClean(t *testing.T) {
	t.Parallel()

	// Each module loads one of its real exported symbols.
	exports := map[string]string{
		"lib":     "check_path",
		"council": "run_council",
		"wave":    "run_wave",
		"debate":  "run_debate",
		"race":    "run_race",
	}
	for _, name := range []string{"lib", "council", "wave", "debate", "race"} {
		t.Run(name, func(t *testing.T) {
			_, _, ok := ModuleSource(name)
			if !ok {
				t.Fatalf("ModuleSource(%q) not ok", name)
			}
			script := []byte("load(\"@drover/" + name + "\", \"" + exports[name] + "\")\ndef main():\n    return 1\n")
			modules, err := engine.ResolveModules(script, t.TempDir(), "", ModuleSource)
			if err != nil {
				t.Fatalf("ResolveModules for load(@drover/%s): %v", name, err)
			}
			if _, err := engine.ValidateScript(engine.Config{Routes: fakeResolver{}}, "test.star", script, modules); err != nil {
				t.Fatalf("ValidateScript for load(@drover/%s): %v", name, err)
			}
		})
	}
}

// TestComposeLibModulesRun: a user script composing run_debate ->
// run_debate through load("@drover/debate") runs end to end with resume key
// stability: the second run on the same run directory makes zero executor
// calls and returns byte-identical JSON.
func TestComposeLibModulesRun(t *testing.T) {
	t.Parallel()

	script := []byte(`
load("@drover/debate", "run_debate")
def main():
    d1 = run_debate({
        "prompt": "Debate the approach.",
        "members": [
            {"model": "m1", "role": "Pro", "label": "d1pro"},
            {"model": "m2", "role": "Con", "label": "d1con"},
        ],
    })
    d2 = run_debate({
        "prompt": "Debate the alternative.",
        "members": [
            {"model": "m1", "role": "Pro", "label": "d2pro"},
            {"model": "m2", "role": "Con", "label": "d2con"},
        ],
    })
    return {"r1": len(d1["round1"]), "r2": len(d2["round1"])}
`)
	reports := map[string]string{
		"r1-d1pro": "Position A.",
		"r1-d1con": "Position B.",
		"r2-d1pro": "Challenge A.",
		"r2-d1con": "Challenge B.",
		"r1-d2pro": "Position C.",
		"r1-d2con": "Position D.",
		"r2-d2pro": "Challenge C.",
		"r2-d2con": "Challenge D.",
	}
	dir := t.TempDir()
	cfg := engine.Config{
		RunDir:       filepath.Join(dir, "run"),
		WorkDir:      filepath.Join(dir, "work"),
		Exec:         &fakeExec{reports: reports},
		Routes:       fakeResolver{},
		Progress:     &bytes.Buffer{},
		ModuleLookup: ModuleSource,
	}
	result1, err := engine.Run(context.Background(), cfg, script, "test.star", json.RawMessage("{}"))
	if err != nil {
		t.Fatalf("run 1: %v", err)
	}
	// Resume: same RunDir, fresh executor. Zero new calls, identical result.
	fake2 := &fakeExec{reports: reports}
	cfg.Exec = fake2
	result2, err := engine.Run(context.Background(), cfg, script, "test.star", json.RawMessage("{}"))
	if err != nil {
		t.Fatalf("run 2: %v", err)
	}
	if n := len(fake2.calls); n != 0 {
		t.Errorf("resume: got %d executor calls, want 0 (full replay)", n)
	}
	if !bytes.Equal(result1, result2) {
		t.Errorf("resume result differs:\n run1: %s\n resume: %s", result1, result2)
	}
}
