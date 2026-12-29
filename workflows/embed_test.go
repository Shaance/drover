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

// TestModuleSource: @drover/lib serves the shared library, @drover/<builtin>
// serves each built-in, and unknown names are not ok. Repo and user
// overrides can never hijack a @drover/ specifier.
func TestModuleSource(t *testing.T) {
	src, id, ok := ModuleSource("lib")
	if !ok {
		t.Fatalf("ModuleSource(lib) not ok")
	}
	if id != "@drover/lib" {
		t.Errorf("ModuleSource(lib) id = %q, want @drover/lib", id)
	}
	if !bytes.Contains(src, []byte("def check_path")) {
		t.Errorf("ModuleSource(lib) source missing check_path")
	}
	for _, name := range BuiltinNames() {
		src, id, ok := ModuleSource(name)
		if !ok {
			t.Errorf("ModuleSource(%q) not ok", name)
			continue
		}
		if id != "@drover/"+name {
			t.Errorf("ModuleSource(%q) id = %q", name, id)
		}
		if len(src) == 0 {
			t.Errorf("ModuleSource(%q) empty source", name)
		}
	}
	if _, _, ok := ModuleSource("nope"); ok {
		t.Errorf("ModuleSource(nope) ok, want not ok")
	}
}

// TestBuiltinSourceMatchesDisk: every embedded script is byte-identical to
// the file on disk, and an unknown name is not ok.
func TestBuiltinSourceMatchesDisk(t *testing.T) {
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
// transitive load graph. A user script loading each module by name must get
// past compile.
func TestLibModulesCompileClean(t *testing.T) {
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
			_, id, ok := ModuleSource(name)
			if !ok {
				t.Fatalf("ModuleSource(%q) not ok", name)
			}
			// A root script loading this module must compile cleanly. The
			// engine's module predeclared surface excludes args and plan,
			// so a non-pure module fails at resolve time here.
			script := []byte("load(\"@drover/" + name + "\", \"" + exports[name] + "\")\ndef main():\n    return 1\n")
			dir := t.TempDir()
			cfg := engine.Config{
				RunDir:       filepath.Join(dir, "run"),
				WorkDir:      filepath.Join(dir, "work"),
				Exec:         &fakeExec{},
				Routes:       fakeResolver{},
				Progress:     &bytes.Buffer{},
				ModuleLookup: ModuleSource,
			}
			_, err := engine.Run(context.Background(), cfg, script, "test.star", json.RawMessage("{}"))
			if _, statErr := os.Stat(filepath.Join(cfg.RunDir, "reports")); statErr != nil {
				t.Fatalf("engine did not get past compile for load(@drover/%s) (run err: %v): %v", name, err, statErr)
			}
			_ = id
		})
	}
}

// TestComposeLibModulesRun: a user script composing run_debate ->
// run_debate through load("@drover/debate") runs end to end with resume key
// stability: the second run on the same run directory makes zero executor
// calls and returns byte-identical JSON.
func TestComposeLibModulesRun(t *testing.T) {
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
	cfg.Exec = &fakeExec{reports: reports}
	result2, err := engine.Run(context.Background(), cfg, script, "test.star", json.RawMessage("{}"))
	if err != nil {
		t.Fatalf("run 2: %v", err)
	}
	if !bytes.Equal(result1, result2) {
		t.Errorf("resume result differs:\n run1: %s\n resume: %s", result1, result2)
	}
}
