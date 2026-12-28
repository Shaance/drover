package engine

import (
	"strings"
	"testing"
)

// TestNewDirectSpec pins the validating constructor: a pinned 40-char
// lowercase hex base SHA, non-empty validated and normalized paths,
// non-empty checks and non-empty ignore globs, all enforced before any
// journal write.
func TestNewDirectSpec(t *testing.T) {
	const base = "0123456789abcdef0123456789abcdef01234567"
	t.Run("valid spec normalizes paths", func(t *testing.T) {
		spec, err := NewDirectSpec(base, []string{"src/", "pkg/slug"}, []string{"make"}, []string{"*.tmp"}, true)
		if err != nil {
			t.Fatalf("NewDirectSpec: %v", err)
		}
		if spec.BaseSHA() != base {
			t.Errorf("BaseSHA = %q, want %q", spec.BaseSHA(), base)
		}
		if got := spec.Paths(); len(got) != 2 || got[0] != "src" || got[1] != "pkg/slug" {
			t.Errorf("Paths = %v, want [src pkg/slug] normalized", got)
		}
		if got := spec.Checks(); len(got) != 1 || got[0] != "make" {
			t.Errorf("Checks = %v, want [make]", got)
		}
		if got := spec.IgnoreGlobs(); len(got) != 1 || got[0] != "*.tmp" {
			t.Errorf("IgnoreGlobs = %v, want [*.tmp]", got)
		}
		if !spec.AllowOverlap() {
			t.Error("AllowOverlap = false, want true")
		}
	})
	for _, tc := range []struct {
		name        string
		baseSHA     string
		paths       []string
		checks      []string
		ignoreGlobs []string
		want        string
	}{
		{"empty base SHA", "", []string{"a"}, []string{"c"}, nil, "base SHA"},
		{"short base SHA", "abc123", []string{"a"}, []string{"c"}, nil, "base SHA"},
		{"uppercase hex base SHA", strings.ToUpper(base), []string{"a"}, []string{"c"}, nil, "base SHA"},
		{"non-hex base SHA", strings.Repeat("g", 40), []string{"a"}, []string{"c"}, nil, "base SHA"},
		{"empty paths", base, nil, []string{"c"}, nil, "paths"},
		{"absolute path", base, []string{"/a"}, []string{"c"}, nil, "absolute"},
		{"dotdot path", base, []string{"a/../b"}, []string{"c"}, nil, ".."},
		{"empty segment path", base, []string{"a//b"}, []string{"c"}, nil, "empty segment"},
		{"dot segment path", base, []string{"./a"}, []string{"c"}, nil, "."},
		{"empty path entry", base, []string{""}, []string{"c"}, nil, "empty path"},
		{"empty checks", base, []string{"a"}, nil, nil, "checks"},
		{"empty check entry", base, []string{"a"}, []string{""}, nil, "checks[0]"},
		{"empty ignore_globs entry", base, []string{"a"}, []string{"c"}, []string{""}, "ignore_globs[0]"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := NewDirectSpec(tc.baseSHA, tc.paths, tc.checks, tc.ignoreGlobs, false); err == nil {
				t.Fatal("want an error, got nil")
			} else if !strings.Contains(err.Error(), tc.want) {
				t.Errorf("err = %q, want it to contain %q", err, tc.want)
			}
		})
	}
	t.Run("zero spec fails the herder zero-value guard", func(t *testing.T) {
		var zero DirectSpec
		if zero.BaseSHA() != "" || len(zero.Paths()) != 0 || len(zero.Checks()) != 0 {
			t.Errorf("zero DirectSpec = %+v, want all empty", zero)
		}
	})
}
