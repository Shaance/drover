package main

import (
	"strings"
	"testing"

	"github.com/Shaance/drover/internal/herdertest"
)

// TestRoutesCommand: `drover routes` prints the resolved routing table
// offline (no gateway HTTP), with --route preview overrides and --json.
func TestRoutesCommand(t *testing.T) {
	t.Parallel()

	t.Run("empty table", func(t *testing.T) {
		t.Parallel()

		e := newCLIEnv(t, herdertest.Scenario{})
		stdout, _, code := e.run("routes")
		if code != 0 {
			t.Fatalf("routes exit %d, want 0", code)
		}
		if !strings.Contains(stdout, "no configured models") {
			t.Errorf("stdout = %q, want the empty-table notice", stdout)
		}
	})

	t.Run("flag routes print as a table", func(t *testing.T) {
		t.Parallel()

		e := newCLIEnv(t, herdertest.Scenario{})
		stdout, _, code := e.run("routes", "--route", "m=vibe:m1", "--route", "n=codex:n1@high")
		if code != 0 {
			t.Fatalf("routes exit %d, want 0", code)
		}
		for _, want := range []string{"MODEL", "TARGET", "EFFORTS", "FALLBACK", "SOURCE", "m", "vibe:m1", "n", "codex:n1@high", "flag"} {
			if !strings.Contains(stdout, want) {
				t.Errorf("stdout missing %q:\n%s", want, stdout)
			}
		}
	})

	t.Run("json output", func(t *testing.T) {
		t.Parallel()

		e := newCLIEnv(t, herdertest.Scenario{})
		stdout, _, code := e.run("routes", "--route", "m=vibe:m1", "--json")
		if code != 0 {
			t.Fatalf("routes exit %d, want 0", code)
		}
		if !strings.Contains(stdout, `"model":"m"`) {
			t.Errorf("stdout = %q, want JSON with model m", stdout)
		}
		if !strings.Contains(stdout, `"source":"flag"`) {
			t.Errorf("stdout = %q, want source flag", stdout)
		}
	})

	t.Run("bad flag is a usage error", func(t *testing.T) {
		t.Parallel()

		e := newCLIEnv(t, herdertest.Scenario{})
		_, stderr, code := e.run("routes", "--route", "bad")
		if code != 2 {
			t.Errorf("routes --route bad: exit %d, want 2", code)
		}
		if !strings.Contains(stderr, "invalid --route") {
			t.Errorf("stderr = %q, want an invalid --route error", stderr)
		}
	})
}
