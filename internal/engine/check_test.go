package engine

import (
	"strings"
	"testing"
)

// TestCheckFreezesGlobalsBounded: a script or loaded module whose globals
// cannot be frozen for sharing fails Check cleanly through freezeForSharing
// instead of bypassing the bound, exactly as host.run and host.loadModule
// refuse the same value. A self-reaching closure and an oversized value graph
// are the two ways the bound trips.
func TestCheckFreezesGlobalsBounded(t *testing.T) {
	t.Parallel()

	cfg := Config{Routes: fakeResolver{}}

	t.Run("cyclic root global", func(t *testing.T) {
		t.Parallel()
		script := []byte(`def outer():
    def f():
        return f
    return f

CYCLE = outer()

def main():
    return 1
`)
		s := Check(cfg, "cyclic.star", script, nil, nil)
		if s.OK {
			t.Fatal("Check ok for a cyclic root global, want a share-freeze failure")
		}
		if !strings.Contains(s.Error, "reaches itself") {
			t.Errorf("Check error = %q, want the share-freeze cycle message", s.Error)
		}
	})

	t.Run("cyclic module global", func(t *testing.T) {
		t.Parallel()
		modules := map[string][]byte{
			"@drover/cyclic": []byte(`def outer():
    def f():
        return f
    return f

CYCLE = outer()
`),
		}
		script := []byte(`load("@drover/cyclic", "CYCLE")

def main():
    return 1
`)
		s := Check(cfg, "main.star", script, modules, nil)
		if s.OK {
			t.Fatal("Check ok for a cyclic module global, want a share-freeze failure")
		}
		if !strings.Contains(s.Error, "reaches itself") {
			t.Errorf("Check error = %q, want the share-freeze cycle message", s.Error)
		}
		if !strings.Contains(s.Error, "@drover/cyclic") {
			t.Errorf("Check error = %q, want it to name the offending module", s.Error)
		}
	})

	t.Run("oversized global graph", func(t *testing.T) {
		t.Parallel()
		// Each function's parameter defaults are its children, so pointing
		// two defaults at the previous function doubles the expanded graph
		// per step: without a list or dict to cut the walk it passes
		// maxShareSize after a handful of iterations.
		script := []byte(`def build():
    f = lambda: 1
    for i in range(25):
        f = lambda a=f, b=f: a
    return f

HUGE = build()

def main():
    return 1
`)
		s := Check(cfg, "huge.star", script, nil, nil)
		if s.OK {
			t.Fatal("Check ok for an oversized global graph, want a share-freeze failure")
		}
		if !strings.Contains(s.Error, "too large to freeze for sharing") {
			t.Errorf("Check error = %q, want the share-freeze size message", s.Error)
		}
	})

	t.Run("ordinary globals still pass", func(t *testing.T) {
		t.Parallel()
		script := []byte(`SCHEMA = {"type": "object"}

def validate():
    return {"summary": "ok", "models": []}

def main():
    return 1
`)
		s := Check(cfg, "ok.star", script, nil, nil)
		if !s.OK {
			t.Fatalf("Check failed for ordinary globals: %s", s.Error)
		}
	})
}
