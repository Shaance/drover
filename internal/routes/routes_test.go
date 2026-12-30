package routes

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/Shaance/drover/internal/engine"
)

const (
	presetsFixture = "../../testdata/routes/presets.json"
	routesFixture  = "../../testdata/routes/routes.toml"
)

// fullStack is the Sources used by the precedence and snapshot tests: every
// layer present, alpha-model in all three, beta-model in presets and routes,
// epsilon-model in presets only, gamma-model in routes only, delta-model in
// flags only.
var fullStack = Sources{
	PresetsPath: presetsFixture,
	RoutesPath:  routesFixture,
	Flags:       []string{"delta-model=vibe:delta-v1", "alpha-model=claude:claude-alpha"},
}

func load(t *testing.T, src Sources) *Table {
	t.Helper()
	table, err := Load(src)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	return table
}

func mustResolve(t *testing.T, table *Table, model, effort string) engine.Route {
	t.Helper()
	r, err := table.Resolve(model, effort)
	if err != nil {
		t.Fatalf("Resolve(%q, %q): %v", model, effort, err)
	}
	return r
}

func writeFile(t *testing.T, name, content string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), name)
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
	return path
}

// Rule 1: each presets.json model runs on vibe under its own name; the
// fixture's other top-level keys (schema, routes) are ignored, which Load
// succeeding at all proves.
func TestPresetsLayer(t *testing.T) {
	t.Parallel()

	table := load(t, Sources{PresetsPath: presetsFixture})
	if r := mustResolve(t, table, "alpha-model", "low"); r != (engine.Route{Executor: "vibe", Model: "alpha-model", Effort: "low"}) {
		t.Errorf("alpha-model/low: got %+v", r)
	}
	if r := mustResolve(t, table, "beta-model", "max"); r != (engine.Route{Executor: "vibe", Model: "beta-model", Effort: "max"}) {
		t.Errorf("beta-model/max: got %+v", r)
	}
}

// Rule 1 effort rules: a listed effort resolves, an unlisted one fails naming
// the model and the allowed efforts, an empty effort resolves empty.
func TestPresetsEffortRules(t *testing.T) {
	t.Parallel()

	table := load(t, Sources{PresetsPath: presetsFixture})
	if r := mustResolve(t, table, "alpha-model", ""); r.Effort != "" || r.Executor != "vibe" {
		t.Errorf("empty effort: got %+v", r)
	}
	_, err := table.Resolve("alpha-model", "max")
	want := `model alpha-model: effort "max" not allowed (allowed: low, high)`
	if err == nil || err.Error() != want {
		t.Errorf("got %v, want error %q", err, want)
	}
}

// Rule 2: a routes.toml entry sets executor, executor-side model and profile;
// without an efforts table the requested effort passes through unchanged.
func TestRoutesLayer(t *testing.T) {
	t.Parallel()

	table := load(t, Sources{RoutesPath: routesFixture})
	if r := mustResolve(t, table, "alpha-model", "xhigh"); r != (engine.Route{Executor: "codex", Model: "codex-alpha", Effort: "xhigh"}) {
		t.Errorf("alpha-model: got %+v", r)
	}
	if r := mustResolve(t, table, "gamma-model", ""); r != (engine.Route{Executor: "vibe", Model: "vibe-gamma"}) {
		t.Errorf("gamma-model: got %+v", r)
	}
	if r := mustResolve(t, table, "beta-model", "high"); r != (engine.Route{Executor: "claude", Model: "claude-beta", Effort: "high", Profile: "/profiles/beta"}) {
		t.Errorf("beta-model: got %+v", r)
	}
}

// Rule 2 effort rules: with an efforts table only its keys resolve, mapped to
// the executor effort; an empty requested effort resolves empty in every layer.
func TestRoutesEffortsMap(t *testing.T) {
	t.Parallel()

	table := load(t, Sources{RoutesPath: routesFixture})
	if r := mustResolve(t, table, "beta-model", "max"); r.Effort != "xhigh" {
		t.Errorf("beta-model/max: got effort %q, want xhigh", r.Effort)
	}
	// Empty effort resolves empty even with an efforts table; non-empty
	// efforts outside the table fail.
	if r := mustResolve(t, table, "beta-model", ""); r.Effort != "" {
		t.Errorf("beta-model empty effort: got %+v, want empty Effort", r)
	}
	for _, effort := range []string{"low", "medium"} {
		_, err := table.Resolve("beta-model", effort)
		want := fmt.Sprintf("model beta-model: effort %q not in efforts table (allowed: high, max)", effort)
		if err == nil || err.Error() != want {
			t.Errorf("effort %q: got %v, want error %q", effort, err, want)
		}
	}
}

// Rule 2: an entry replaces the layer-1 route for that model entirely,
// effort rule included.
func TestEntryReplacesPresets(t *testing.T) {
	t.Parallel()

	table := load(t, Sources{PresetsPath: presetsFixture, RoutesPath: routesFixture})
	// presets allowed only low/high for alpha-model; the routes entry drops
	// that list, so xhigh passes through on codex.
	if r := mustResolve(t, table, "alpha-model", "xhigh"); r != (engine.Route{Executor: "codex", Model: "codex-alpha", Effort: "xhigh"}) {
		t.Errorf("alpha-model: got %+v", r)
	}
	// presets allowed medium for beta-model; the routes efforts table does
	// not list it, so it now fails.
	if _, err := table.Resolve("beta-model", "medium"); err == nil {
		t.Error("beta-model/medium: presets effort list still applied")
	}
}

// Rule 3: a flag maps model to executor and executor-side model; the
// requested effort passes through unchanged and there is no profile.
func TestFlagLayer(t *testing.T) {
	t.Parallel()

	table := load(t, Sources{Flags: []string{"alpha-model=codex:codex-alpha", "delta-model=vibe:delta-v1"}})
	if r := mustResolve(t, table, "alpha-model", "max"); r != (engine.Route{Executor: "codex", Model: "codex-alpha", Effort: "max"}) {
		t.Errorf("alpha-model: got %+v", r)
	}
	if r := mustResolve(t, table, "delta-model", ""); r != (engine.Route{Executor: "vibe", Model: "delta-v1"}) {
		t.Errorf("delta-model: got %+v", r)
	}
}

// Rule 3: a later flag for the same model wins.
func TestFlagLaterWins(t *testing.T) {
	t.Parallel()

	table := load(t, Sources{Flags: []string{"delta-model=vibe:delta-v1", "delta-model=codex:delta-c1"}})
	if r := mustResolve(t, table, "delta-model", "high"); r != (engine.Route{Executor: "codex", Model: "delta-c1", Effort: "high"}) {
		t.Errorf("got %+v", r)
	}
}

// Precedence: flags over routes.toml over presets.json.
func TestPrecedence(t *testing.T) {
	t.Parallel()

	table := load(t, fullStack)
	cases := []struct {
		model, effort string
		want          engine.Route
	}{
		{"alpha-model", "max", engine.Route{Executor: "claude", Model: "claude-alpha", Effort: "max"}},                            // flag over routes over presets
		{"beta-model", "max", engine.Route{Executor: "claude", Model: "claude-beta", Effort: "xhigh", Profile: "/profiles/beta"}}, // routes over presets
		{"gamma-model", "low", engine.Route{Executor: "vibe", Model: "vibe-gamma", Effort: "low"}},                                // routes only
		{"epsilon-model", "low", engine.Route{Executor: "vibe", Model: "epsilon-model", Effort: "low"}},                           // presets only
		{"delta-model", "high", engine.Route{Executor: "vibe", Model: "delta-v1", Effort: "high"}},                                // flag only
	}
	for _, c := range cases {
		if r := mustResolve(t, table, c.model, c.effort); r != c.want {
			t.Errorf("%s/%s: got %+v, want %+v", c.model, c.effort, r, c.want)
		}
	}
}

// Rule 2 profile rules: profile is a FileError for any executor but claude (accepted case: TestRoutesLayer).
func TestProfileRules(t *testing.T) {
	t.Parallel()

	for _, executor := range []string{"codex", "vibe"} {
		path := writeFile(t, executor+".toml", "[models.\"m\"]\nexecutor = \""+executor+"\"\nmodel = \"x\"\nprofile = \"/p\"\n")
		_, err := Load(Sources{RoutesPath: path})
		var fe *FileError
		if !errors.As(err, &fe) {
			t.Errorf("executor %s: got %v, want *FileError", executor, err)
			continue
		}
		if fe.Path != path {
			t.Errorf("executor %s: FileError.Path = %q, want %q", executor, fe.Path, path)
		}
	}
}

func TestRelativeProfileResolvesAtLoad(t *testing.T) {
	path := writeFile(t, "routes.toml", "[models.\"m\"]\nexecutor = \"claude\"\nmodel = \"x\"\nprofile = \"prof\"\n")
	want := filepath.Join(filepath.Dir(path), "prof")
	t.Chdir(t.TempDir())
	a := load(t, Sources{RoutesPath: path})
	t.Chdir(filepath.Dir(path))
	b := load(t, Sources{RoutesPath: path})
	ra, rb := mustResolve(t, a, "m", ""), mustResolve(t, b, "m", "")
	if ra.Profile != want || rb.Profile != want || string(a.Snapshot()) != string(b.Snapshot()) || !strings.Contains(string(a.Snapshot()), want) {
		t.Errorf("profiles %q/%q, want %q; snapshots equal: %v", ra.Profile, rb.Profile, want, string(a.Snapshot()) == string(b.Snapshot()))
	}
}

// A leading ~ is rejected in every form: drover never expands it, and
// joining it against the routes.toml directory would silently select a
// literal "~" or "~user" directory.
func TestProfileTildeRejected(t *testing.T) {
	t.Parallel()

	for _, profile := range []string{"~", "~/prof", "~alice/prof"} {
		path := writeFile(t, "routes.toml", "[models.\"m\"]\nexecutor = \"claude\"\nmodel = \"x\"\nprofile = \""+profile+"\"\n")
		_, err := Load(Sources{RoutesPath: path})
		var fe *FileError
		if !errors.As(err, &fe) {
			t.Errorf("profile %q: got %v, want *FileError", profile, err)
			continue
		}
		if !strings.Contains(err.Error(), "tilde expansion is not supported") {
			t.Errorf("profile %q: error %q does not explain the tilde refusal", profile, err)
		}
	}
}

// A symlink followed by .. resolves the way the kernel resolves it: an
// existing profile lands at the symlink target's parent, not the lexical
// parent filepath.Join would clean to. A profile that does not exist yet
// keeps the non-cleaned join so the kernel still resolves it at use time.
func TestRelativeProfileSymlinkParent(t *testing.T) {
	t.Parallel()

	base := t.TempDir()
	cfg := filepath.Join(base, "cfg")
	deep := filepath.Join(base, "elsewhere", "deep")
	if err := os.MkdirAll(deep, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(cfg, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(deep, filepath.Join(cfg, "linked")); err != nil {
		t.Fatal(err)
	}
	write := func(name, profile string) string {
		t.Helper()
		path := filepath.Join(cfg, name)
		content := "[models.\"m\"]\nexecutor = \"claude\"\nmodel = \"x\"\nprofile = \"" + profile + "\"\n"
		if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
		return path
	}
	// Existing profile: resolved to its physical form.
	prof := filepath.Join(base, "elsewhere", "prof")
	if err := os.Mkdir(prof, 0o755); err != nil {
		t.Fatal(err)
	}
	got := mustResolve(t, load(t, Sources{RoutesPath: write("routes.toml", "linked/../prof")}), "m", "").Profile
	want, err := filepath.EvalSymlinks(prof)
	if err != nil {
		t.Fatal(err)
	}
	if got != want {
		t.Errorf("profile = %q, want the symlink target's parent %q (lexical cleaning gives %q)", got, want, filepath.Join(cfg, "prof"))
	}
	// Missing profile: the non-cleaned absolute join is kept.
	got = mustResolve(t, load(t, Sources{RoutesPath: write("routes2.toml", "linked/../prof2")}), "m", "").Profile
	if want := cfg + "/linked/../prof2"; got != want {
		t.Errorf("missing profile = %q, want the non-cleaned join %q", got, want)
	}
}

// A plain relative profile (no ..) keeps the lexical absolute spelling even
// when the routes.toml directory is reached through a symlink: physically
// resolving it would rewrite the spelling (the way /var becomes
// /private/var on macOS) and change every recorded call key, while the
// kernel resolves the lexical path to the same directory.
func TestRelativeProfileKeepsLexicalSpelling(t *testing.T) {
	t.Parallel()

	base := t.TempDir()
	real := filepath.Join(base, "real")
	if err := os.MkdirAll(filepath.Join(real, "prof"), 0o755); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(base, "link")
	if err := os.Symlink(real, link); err != nil {
		t.Skipf("symlink: %v", err)
	}
	routesPath := filepath.Join(link, "routes.toml")
	content := "[models.\"m\"]\nexecutor = \"claude\"\nmodel = \"x\"\nprofile = \"prof\"\n"
	if err := os.WriteFile(routesPath, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
	got := mustResolve(t, load(t, Sources{RoutesPath: routesPath}), "m", "").Profile
	want := link + "/prof"
	if got != want {
		t.Errorf("profile = %q, want the lexical join %q (physical resolution would give %q)",
			got, want, filepath.Join(real, "prof"))
	}
	// Sanity: the physical form really differs, so the assertion above
	// distinguishes lexical from physical resolution on this platform.
	if phys, err := filepath.EvalSymlinks(want); err != nil || phys == want {
		t.Skipf("no symlink rewrite on this platform (phys=%q err=%v)", phys, err)
	}
}

// Rule 2: unknown keys anywhere in routes.toml are a FileError; extra
// top-level keys in presets.json are ignored.
func TestUnknownKeys(t *testing.T) {
	t.Parallel()

	cases := map[string]string{
		"key in model entry": "[models.\"m\"]\nexecutor = \"vibe\"\nmodel = \"x\"\nbogus = 1\n",
		"top-level key":      "bogus = 1\n[models.\"m\"]\nexecutor = \"vibe\"\nmodel = \"x\"\n",
		"unknown table":      "[models.\"m\"]\nexecutor = \"vibe\"\nmodel = \"x\"\n[other]\na = 1\n",
		"key in efforts":     "[models.\"m\"]\nexecutor = \"vibe\"\nmodel = \"x\"\n[models.\"m\".efforts]\nhigh = 1\n",
	}
	for name, content := range cases {
		path := writeFile(t, "routes.toml", content)
		_, err := Load(Sources{RoutesPath: path})
		var fe *FileError
		if !errors.As(err, &fe) {
			t.Errorf("%s: got %v, want *FileError", name, err)
		}
	}
	// presets.json: keys outside models are read past, not rejected.
	path := writeFile(t, "presets.json", `{"schema": "v1", "models": {"m": ["low"]}, "extra": {"a": 1}}`)
	table := load(t, Sources{PresetsPath: path})
	if r := mustResolve(t, table, "m", "low"); r.Executor != "vibe" {
		t.Errorf("got %+v", r)
	}
}

// Rule 3: a malformed --route value is a *FlagError carrying the value.
func TestFlagError(t *testing.T) {
	t.Parallel()

	bad := []string{"noequal", "=vibe:x", "m=vibe", "m=vibe:", "m=bogus:x", "m="}
	for _, flag := range bad {
		_, err := Load(Sources{Flags: []string{flag}})
		var fe *FlagError
		if !errors.As(err, &fe) {
			t.Errorf("%q: got %v, want *FlagError", flag, err)
			continue
		}
		if fe.Flag != flag {
			t.Errorf("%q: FlagError.Flag = %q", flag, fe.Flag)
		}
		if fe.Unwrap() == nil {
			t.Errorf("%q: FlagError.Unwrap() = nil", flag)
		}
	}
}

// Rule 1/2: an unreadable or malformed presets.json or routes.toml is a
// *FileError carrying the path.
func TestFileError(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	cases := map[string]Sources{
		"presets is a directory":    {PresetsPath: dir},
		"malformed presets json":    {PresetsPath: writeFile(t, "bad.json", "not json")},
		"presets models wrong type": {PresetsPath: writeFile(t, "type.json", `{"models": {"m": "high"}}`)},
		"malformed routes toml":     {RoutesPath: writeFile(t, "bad.toml", "[[[")},
		"routes unknown executor":   {RoutesPath: writeFile(t, "exec.toml", "[models.\"m\"]\nexecutor = \"bogus\"\nmodel = \"x\"\n")},
		"routes missing executor":   {RoutesPath: writeFile(t, "noexec.toml", "[models.\"m\"]\nmodel = \"x\"\n")},
		"routes missing model":      {RoutesPath: writeFile(t, "nomodel.toml", "[models.\"m\"]\nexecutor = \"vibe\"\n")},
	}
	for name, src := range cases {
		_, err := Load(src)
		var fe *FileError
		if !errors.As(err, &fe) {
			t.Errorf("%s: got %v, want *FileError", name, err)
			continue
		}
		want := src.PresetsPath
		if want == "" {
			want = src.RoutesPath
		}
		if fe.Path != want {
			t.Errorf("%s: FileError.Path = %q, want %q", name, fe.Path, want)
		}
		if fe.Unwrap() == nil {
			t.Errorf("%s: FileError.Unwrap() = nil", name)
		}
	}
}

// A missing file is an empty layer: Load succeeds and the table stays empty.
func TestMissingFiles(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	table := load(t, Sources{
		PresetsPath: filepath.Join(dir, "no-presets.json"),
		RoutesPath:  filepath.Join(dir, "no-routes.toml"),
	})
	if got := string(table.Snapshot()); got != `{"models":{}}` {
		t.Errorf("Snapshot = %s, want empty models", got)
	}
	_, err := table.Resolve("alpha-model", "")
	want := "no route for model alpha-model; add it to routes.toml or pass --route"
	if err == nil || err.Error() != want {
		t.Errorf("got %v, want error %q", err, want)
	}
}

// Rule 6: Snapshot is exact bytes, sorted, with efforts per layer shape.
func TestSnapshot(t *testing.T) {
	t.Parallel()

	full := load(t, fullStack)
	wantFull := `{"models":{"alpha-model":{"source":"flag","executor":"claude","model":"claude-alpha"},"beta-model":{"source":"routes","executor":"claude","model":"claude-beta","profile":"/profiles/beta","efforts":{"high":"high","max":"xhigh"}},"delta-model":{"source":"flag","executor":"vibe","model":"delta-v1"},"epsilon-model":{"source":"presets","executor":"vibe","model":"epsilon-model","efforts":["low"]},"gamma-model":{"source":"routes","executor":"vibe","model":"vibe-gamma"}}}`
	if got := string(full.Snapshot()); got != wantFull {
		t.Errorf("full stack:\n got %s\nwant %s", got, wantFull)
	}
	// Byte-identical across calls.
	if a, b := full.Snapshot(), full.Snapshot(); string(a) != string(b) {
		t.Errorf("two calls differ:\n%s\n%s", a, b)
	}

	presetsOnly := load(t, Sources{PresetsPath: presetsFixture})
	wantPresets := `{"models":{"alpha-model":{"source":"presets","executor":"vibe","model":"alpha-model","efforts":["low","high"]},"beta-model":{"source":"presets","executor":"vibe","model":"beta-model","efforts":["medium","max"]},"epsilon-model":{"source":"presets","executor":"vibe","model":"epsilon-model","efforts":["low"]}}}`
	if got := string(presetsOnly.Snapshot()); got != wantPresets {
		t.Errorf("presets only:\n got %s\nwant %s", got, wantPresets)
	}

	routesOnly := load(t, Sources{RoutesPath: routesFixture})
	wantRoutes := `{"models":{"alpha-model":{"source":"routes","executor":"codex","model":"codex-alpha"},"beta-model":{"source":"routes","executor":"claude","model":"claude-beta","profile":"/profiles/beta","efforts":{"high":"high","max":"xhigh"}},"gamma-model":{"source":"routes","executor":"vibe","model":"vibe-gamma"}}}`
	if got := string(routesOnly.Snapshot()); got != wantRoutes {
		t.Errorf("routes only:\n got %s\nwant %s", got, wantRoutes)
	}

	if got := string(load(t, Sources{}).Snapshot()); got != `{"models":{}}` {
		t.Errorf("empty: got %s", got)
	}
}

// ReadSnapshot stays lenient: an extra unknown field is ignored, missing
// optional fields are allowed and populated ones survive the decode, so
// status reads snapshots written by any drover version.
func TestReadSnapshotLenient(t *testing.T) {
	t.Parallel()

	data := []byte(`{"models":{"m":{"source":"flag","executor":"vibe","model":"m1","future":42},"n":{"executor":"codex","model":"c1"},"p":{"source":"routes","executor":"claude","model":"c2","profile":"/profiles/beta","efforts":{"high":"high","max":"xhigh"}},"q":{"source":"presets","executor":"vibe","model":"v2","efforts":["low","high"]}}}`)
	models, err := ReadSnapshot(data)
	if err != nil {
		t.Fatalf("ReadSnapshot: %v", err)
	}
	if len(models) != 4 {
		t.Fatalf("got %d models, want 4", len(models))
	}
	if e := models["m"]; e.Source != "flag" || e.Executor != "vibe" || e.Model != "m1" {
		t.Errorf("m (unknown field ignored): got %+v", e)
	}
	// n carries no source, profile or efforts: zero values, no error.
	if e := models["n"]; e.Source != "" || e.Profile != "" || e.Efforts != nil || e.Executor != "codex" || e.Model != "c1" {
		t.Errorf("n (missing optional fields): got %+v", e)
	}
	// p and q carry populated optional fields: the reader keeps them.
	if e := models["p"]; e.Profile != "/profiles/beta" || string(e.Efforts) != `{"high":"high","max":"xhigh"}` {
		t.Errorf("p (populated profile and efforts map): got %+v", e)
	}
	if e := models["q"]; string(e.Efforts) != `["low","high"]` {
		t.Errorf("q (populated efforts list): got %+v", e)
	}
}

// Rule 5: Resolve is pure over the loaded table and safe for concurrent use.
func TestConcurrentResolve(t *testing.T) {
	t.Parallel()

	table := load(t, fullStack)
	cases := []struct {
		model, effort string
		want          engine.Route
	}{
		{"alpha-model", "max", engine.Route{Executor: "claude", Model: "claude-alpha", Effort: "max"}},
		{"beta-model", "high", engine.Route{Executor: "claude", Model: "claude-beta", Effort: "high", Profile: "/profiles/beta"}},
		{"epsilon-model", "low", engine.Route{Executor: "vibe", Model: "epsilon-model", Effort: "low"}},
		{"gamma-model", "", engine.Route{Executor: "vibe", Model: "vibe-gamma"}},
		{"delta-model", "xhigh", engine.Route{Executor: "vibe", Model: "delta-v1", Effort: "xhigh"}},
	}
	var wg sync.WaitGroup
	for i := 0; i < 32; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			for j := 0; j < 50; j++ {
				c := cases[(i+j)%len(cases)]
				r, err := table.Resolve(c.model, c.effort)
				// t.Errorf is safe from multiple goroutines; report the
				// first failure and return so a broken Resolve cannot
				// deadlock the test on a full error channel.
				if err != nil {
					t.Errorf("Resolve(%q, %q): %v", c.model, c.effort, err)
					return
				}
				if r != c.want {
					t.Errorf("Resolve(%q, %q) = %+v, want %+v", c.model, c.effort, r, c.want)
					return
				}
			}
		}(i)
	}
	wg.Wait()
}

// Rule 3 @effort override (Friction #6): a trailing @<effort> on a --route
// flag pins the effort for that model, overriding both an empty and a
// non-empty requested effort, and reading back through Resolve.
func TestFlagEffortOverride(t *testing.T) {
	t.Parallel()

	table := load(t, Sources{Flags: []string{"m=vibe:ex-model@high"}})
	for _, requested := range []string{"", "xhigh", "low"} {
		r := mustResolve(t, table, "m", requested)
		if want := (engine.Route{Executor: "vibe", Model: "ex-model", Effort: "high"}); r != want {
			t.Errorf("Resolve(m, %q) = %+v, want %+v (the @effort override wins)", requested, r, want)
		}
	}
	// A flag without @effort keeps passing the requested effort through.
	plain := load(t, Sources{Flags: []string{"m=vibe:ex-model"}})
	if r := mustResolve(t, plain, "m", "xhigh"); r.Effort != "xhigh" {
		t.Errorf("no-override effort = %q, want the requested xhigh", r.Effort)
	}
	if r := mustResolve(t, plain, "m", ""); r.Effort != "" {
		t.Errorf("no-override empty effort = %q, want empty", r.Effort)
	}
	// The override wins over a routes.toml effort table too: the later layer
	// replaces the route entirely.
	both := load(t, Sources{RoutesPath: routesFixture, Flags: []string{"beta-model=vibe:beta-v1@medium"}})
	if r := mustResolve(t, both, "beta-model", "max"); r != (engine.Route{Executor: "vibe", Model: "beta-v1", Effort: "medium"}) {
		t.Errorf("beta-model with a flag override = %+v, want vibe beta-v1 medium", r)
	}
	// A later flag replaces the earlier override, including dropping it.
	seq := load(t, Sources{Flags: []string{"m=vibe:ex-model@high", "m=codex:ex-codex"}})
	if r := mustResolve(t, seq, "m", "low"); r != (engine.Route{Executor: "codex", Model: "ex-codex", Effort: "low"}) {
		t.Errorf("later flag without @effort = %+v, want the requested low passed through", r)
	}
}

// Rule 3 syntax: a malformed @effort suffix fails as a *FlagError before any
// route is applied, alongside the other flag syntax errors.
func TestFlagEffortSyntaxRejected(t *testing.T) {
	t.Parallel()

	for _, flag := range []string{
		"m=vibe:@high",      // no executor model before @
		"m=vibe:ex-model@",  // no effort after @
		"m=vibe:ex-model@ ", // whitespace
		"m=vibe:ex-model@hi gh",
		"m=vibe:ex-model@\n",
		"m=vibe:ex-model@\t",
		"m=vibe:ex-model@\x00high", // control character
		"m=vibe:ex-model@high\r",
	} {
		_, err := Load(Sources{Flags: []string{flag}})
		var fe *FlagError
		if !errors.As(err, &fe) {
			t.Errorf("%q: got %v, want *FlagError", flag, err)
			continue
		}
		if fe.Flag != flag || fe.Unwrap() == nil {
			t.Errorf("%q: FlagError = %+v", flag, fe)
		}
	}
	if _, err := Load(Sources{Flags: []string{"m=bogus:ex-model@high"}}); err == nil {
		t.Error("unknown executor with @effort: Load succeeded, want a FlagError")
	}
}

// Rule 6: Snapshot records the @effort override additively (omitempty) so
// status -v and meta.Routes carry it, while entries without one stay
// byte-identical to earlier snapshots.
func TestSnapshotEffortOverride(t *testing.T) {
	t.Parallel()

	table := load(t, Sources{Flags: []string{"m=codex:ex-model@high", "plain=vibe:ex-plain"}})
	want := `{"models":{"m":{"source":"flag","executor":"codex","model":"ex-model","effort":"high"},"plain":{"source":"flag","executor":"vibe","model":"ex-plain"}}}`
	if got := string(table.Snapshot()); got != want {
		t.Errorf("Snapshot:\n got %s\nwant %s", got, want)
	}
	// ReadSnapshot round-trips the additive field.
	models, err := ReadSnapshot(table.Snapshot())
	if err != nil {
		t.Fatalf("ReadSnapshot: %v", err)
	}
	if e := models["m"]; e.Effort != "high" || e.Source != "flag" || e.Executor != "codex" || e.Model != "ex-model" {
		t.Errorf("m = %+v, want the recorded @effort high", e)
	}
	if e := models["plain"]; e.Effort != "" {
		t.Errorf("plain = %+v, want no recorded effort", e)
	}
}

// TestFallbackValidation: the 1-hop flat fallback contract — valid chains
// load, self-reference, duplicates, unknown targets and 2-hop chaining are
// all refused at Load.
func TestFallbackValidation(t *testing.T) {
	t.Parallel()

	base := `[models.primary]
executor = "vibe"
model = "p1"

[models.secondary]
executor = "vibe"
model = "s1"
`

	t.Run("valid chain loads", func(t *testing.T) {
		path := writeFile(t, "routes.toml", base+`fallback = ["secondary"]
`)
		// The fallback key must be inside [models.primary]; rewrite properly.
		path = writeFile(t, "routes.toml", `[models.primary]
executor = "vibe"
model = "p1"
fallback = ["secondary"]

[models.secondary]
executor = "vibe"
model = "s1"
`)
		table := load(t, Sources{RoutesPath: path})
		if got := table.Fallbacks("primary"); len(got) != 1 || got[0] != "secondary" {
			t.Errorf("Fallbacks(primary) = %v, want [secondary]", got)
		}
		if got := table.Fallbacks("secondary"); got != nil {
			t.Errorf("Fallbacks(secondary) = %v, want nil", got)
		}
		if !table.HasFallbacks() {
			t.Error("HasFallbacks() = false, want true")
		}
		if !table.HasScheduling() {
			t.Error("HasScheduling() = false, want true (fallbacks count)")
		}
		// Snapshot preserves the fallback chain.
		models, err := ReadSnapshot(table.Snapshot())
		if err != nil {
			t.Fatalf("ReadSnapshot: %v", err)
		}
		if got := models["primary"].Fallback; len(got) != 1 || got[0] != "secondary" {
			t.Errorf("snapshot primary.Fallback = %v, want [secondary]", got)
		}
		if got := models["secondary"].Fallback; len(got) != 0 {
			t.Errorf("snapshot secondary.Fallback = %v, want empty", got)
		}
		_ = path
	})

	t.Run("no fallbacks means no scheduling", func(t *testing.T) {
		path := writeFile(t, "routes.toml", base)
		table := load(t, Sources{RoutesPath: path})
		if table.HasFallbacks() {
			t.Error("HasFallbacks() = true, want false")
		}
		if table.HasScheduling() {
			t.Error("HasScheduling() = true, want false (no gateway, no limits, no fallbacks)")
		}
	})

	t.Run("self-reference refused", func(t *testing.T) {
		path := writeFile(t, "routes.toml", `[models.primary]
executor = "vibe"
model = "p1"
fallback = ["primary"]
`)
		if _, err := Load(Sources{RoutesPath: path}); err == nil || !strings.Contains(err.Error(), "itself") {
			t.Errorf("Load err = %v, want a self-reference refusal", err)
		}
	})

	t.Run("duplicate target refused", func(t *testing.T) {
		path := writeFile(t, "routes.toml", `[models.primary]
executor = "vibe"
model = "p1"
fallback = ["secondary", "secondary"]

[models.secondary]
executor = "vibe"
model = "s1"
`)
		if _, err := Load(Sources{RoutesPath: path}); err == nil || !strings.Contains(err.Error(), "duplicate") {
			t.Errorf("Load err = %v, want a duplicate refusal", err)
		}
	})

	t.Run("unknown target refused", func(t *testing.T) {
		path := writeFile(t, "routes.toml", `[models.primary]
executor = "vibe"
model = "p1"
fallback = ["nonexistent"]
`)
		if _, err := Load(Sources{RoutesPath: path}); err == nil || !strings.Contains(err.Error(), "no route") {
			t.Errorf("Load err = %v, want an unknown-target refusal", err)
		}
	})

	t.Run("2-hop chaining refused", func(t *testing.T) {
		path := writeFile(t, "routes.toml", `[models.primary]
executor = "vibe"
model = "p1"
fallback = ["secondary"]

[models.secondary]
executor = "vibe"
model = "s1"
fallback = ["tertiary"]

[models.tertiary]
executor = "vibe"
model = "t1"
`)
		if _, err := Load(Sources{RoutesPath: path}); err == nil || !strings.Contains(err.Error(), "2-hop") {
			t.Errorf("Load err = %v, want a 2-hop refusal", err)
		}
	})
}
