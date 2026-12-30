package engine

import (
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

// rawDispatch is one dispatch line's "direct" member: direct holds its decoded
// object, and hasDirect reports whether the key is present at all, because
// JSON null decodes into a nil map exactly like an absent member.
type rawDispatch struct {
	direct    map[string]json.RawMessage
	hasDirect bool
}

// rawDispatchDirects returns each dispatch line's raw "direct" member, nil for
// a line whose object carries no "direct" key. Read by literal key name, so
// the oracle pins the wire shape instead of re-using the production struct.
func rawDispatchDirects(t *testing.T, runDir string) []rawDispatch {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(runDir, "journal.jsonl"))
	if err != nil {
		t.Fatalf("reading journal: %v", err)
	}
	var out []rawDispatch
	for _, ln := range strings.Split(string(data), "\n") {
		if strings.TrimSpace(ln) == "" {
			continue
		}
		var l map[string]json.RawMessage
		if err := json.Unmarshal([]byte(ln), &l); err != nil {
			t.Fatalf("parsing journal line %q: %v", ln, err)
		}
		if string(l["type"]) == `"dispatch"` {
			d := rawDispatch{}
			if raw, ok := l["direct"]; ok {
				d.hasDirect = true
				if err := json.Unmarshal(raw, &d.direct); err != nil {
					t.Fatalf("parsing the direct object %s: %v", raw, err)
				}
			}
			out = append(out, d)
		}
	}
	return out
}

// TestDirectSpecJournalRoundTrip pins the additive direct-spec projection:
// implement() writes it, ReadState projects it, review calls and legacy
// journals carry no "direct" key, and replay is unchanged.
func TestDirectSpecJournalRoundTrip(t *testing.T) {
	t.Parallel()

	const base = "1111111111111111111111111111111111111111"
	script := `def main():
    return implement("p", model="m", paths=["pkg/slug/"], checks=["make"], ignore_globs=["*.tmp"], label="a")
`
	fake := &fakeDirect{}
	cfg := directConfig(t, fake, fakeResolver{})
	result1, err := runScript(t, cfg, script, "")
	if err != nil {
		t.Fatalf("run: %v", err)
	}
	directs := rawDispatchDirects(t, cfg.RunDir)
	if len(directs) != 1 || directs[0].direct == nil {
		t.Fatalf("direct members = %v, want one carrying the spec", directs)
	}
	for key, want := range map[string]string{
		"base_sha": `"` + base + `"`, "paths": `["pkg/slug"]`, "checks": `["make"]`, "ignore_globs": `["*.tmp"]`,
	} {
		if got := string(directs[0].direct[key]); got != want {
			t.Errorf("direct.%s = %s, want %s", key, got, want)
		}
	}
	states, err := ReadState(cfg.RunDir)
	if err != nil {
		t.Fatalf("ReadState: %v", err)
	}
	if len(states) != 1 || states[0].Direct == nil {
		t.Fatalf("states = %+v, want one carrying the direct spec", states)
	}
	if d := states[0].Direct; d.BaseSHA != base || !slices.Equal(d.Paths, []string{"pkg/slug"}) ||
		!slices.Equal(d.Checks, []string{"make"}) || !slices.Equal(d.IgnoreGlobs, []string{"*.tmp"}) {
		t.Errorf("projected direct spec = %+v, want the journaled one", d)
	}
	// Additive, so a resume replays with zero executor calls and an identical
	// receipt.
	fake2 := &fakeDirect{}
	cfg.Exec = fake2
	result2, err := runScript(t, cfg, script, "")
	if err != nil {
		t.Fatalf("resume: %v", err)
	}
	if n := fake2.numDirects(); n != 0 {
		t.Errorf("resume made %d direct calls, want 0", n)
	}
	if string(result1) != string(result2) {
		t.Errorf("resume result differs: %s vs %s", result1, result2)
	}

	t.Run("review call writes no direct key", func(t *testing.T) {
		t.Parallel()

		cfg := testConfig(t, &fakeExec{}, fakeResolver{})
		if _, err := runScript(t, cfg, "def main():\n    return agent(\"p\", model=\"m\", label=\"r\")\n", ""); err != nil {
			t.Fatalf("run: %v", err)
		}
		if directs := rawDispatchDirects(t, cfg.RunDir); len(directs) != 1 || directs[0].hasDirect {
			t.Errorf("review dispatch direct members = %v, want one with no direct key", directs)
		}
		if states, err := ReadState(cfg.RunDir); err != nil || len(states) != 1 || states[0].Direct != nil {
			t.Errorf("review states = %+v (err %v), want Direct nil", states, err)
		}
	})

	t.Run("legacy journal without direct decodes nil", func(t *testing.T) {
		t.Parallel()

		dir := t.TempDir()
		line := `{"type":"dispatch","time":"2026-01-01T00:00:00Z","key":"k1","path":"main/implement0",` +
			`"attempt":1,"route":{"executor":"vibe","model":"m","effort":"","profile":""},"label":"impl"}` + "\n"
		if err := os.WriteFile(filepath.Join(dir, "journal.jsonl"), []byte(line), 0o644); err != nil {
			t.Fatal(err)
		}
		if states, err := ReadState(dir); err != nil || len(states) != 1 || states[0].Direct != nil {
			t.Errorf("legacy states = %+v (err %v), want Direct nil", states, err)
		}
	})
}

// TestCallStateDirectIsDeepCopy pins the defensive copy: a reader mutating its
// projection cannot corrupt the loaded index or another reading of it.
func TestCallStateDirectIsDeepCopy(t *testing.T) {
	t.Parallel()

	direct := `{"base_sha":"` + strings.Repeat("a", 40) + `","paths":["src"],"checks":["make"],"ignore_globs":["*.tmp"]}`
	line := `{"type":"dispatch","time":"2026-01-01T00:00:00Z","key":"k1","path":"main/implement0","attempt":1,` +
		`"route":{"executor":"vibe","model":"m","effort":"","profile":""},"label":"impl","kind":"direct",` +
		`"direct":` + direct + `}` + "\n"
	idx, _, err := parseIndex([]byte(line))
	if err != nil {
		t.Fatalf("parseIndex: %v", err)
	}
	ks, ok := idx.lookup("k1")
	if !ok {
		t.Fatal("k1 missing from the index")
	}
	first := ks.callState("k1")
	if first.Direct == nil {
		t.Fatal("first projection carries no direct spec")
	}
	for _, s := range [][]string{first.Direct.Paths, first.Direct.Checks, first.Direct.IgnoreGlobs} {
		for i := range s {
			s[i] = "evil"
		}
	}
	first.Direct.BaseSHA = "evil"
	second := ks.callState("k1")
	if second.Direct == nil || second.Direct.BaseSHA != strings.Repeat("a", 40) {
		t.Fatalf("second projection = %+v, want the journaled base unmutated", second.Direct)
	}
	if !slices.Equal(second.Direct.Paths, []string{"src"}) || !slices.Equal(second.Direct.Checks, []string{"make"}) ||
		!slices.Equal(second.Direct.IgnoreGlobs, []string{"*.tmp"}) || ks.disp.Direct.Paths[0] != "src" {
		t.Errorf("second projection = %+v (index %v), want the journaled values unmutated", second.Direct, ks.disp.Direct.Paths)
	}
	// The projection is a copy, never an alias of the index's slices.
	if &second.Direct.Paths[0] == &ks.disp.Direct.Paths[0] {
		t.Error("the projection aliases the index's paths slice")
	}
}
