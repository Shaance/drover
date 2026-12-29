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
