package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Shaance/drover/internal/herdertest"
)

// TestPhysicalRootRejectsDotDot: D5. A ".." in the not-yet-created suffix is
// refused, because the kernel would resolve it against the symlink target at
// use time and a retargeted symlink could move the root to a second store. A
// ".." inside the existing prefix is fine: EvalSymlinks resolves it
// physically.
func TestPhysicalRootRejectsDotDot(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	if _, err := physicalRoot(dir + "/missing/../real"); err == nil {
		t.Fatal("want an error for .. in the unresolved suffix")
	}
	if err := os.MkdirAll(filepath.Join(dir, "existing"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(dir, "real"), 0o755); err != nil {
		t.Fatal(err)
	}
	got, err := physicalRoot(dir + "/existing/../real")
	if err != nil {
		t.Fatalf("existing-prefix ..: %v", err)
	}
	want, err := filepath.EvalSymlinks(filepath.Join(dir, "real"))
	if err != nil {
		t.Fatal(err)
	}
	if got != want {
		t.Errorf("got %q, want %q", got, want)
	}
	if got, err := physicalRoot(filepath.Join(dir, "a", "b")); err != nil || got != filepath.Join(dir, "a", "b") {
		// dir itself may be reached through a symlink (macOS TempDir), so
		// compare against the physically resolved dir.
		phys, perr := filepath.EvalSymlinks(dir)
		if perr != nil {
			t.Fatal(perr)
		}
		if err != nil || got != filepath.Join(phys, "a", "b") {
			t.Errorf("plain suffix: got %q, err %v", got, err)
		}
	}
}

// TestStateRootResolvesHome: the default root joins $HOME textually so
// physicalRoot evaluates symlinks in $HOME instead of filepath.Join cleaning
// them away, and refuses a ".." in $HOME's unresolved suffix.
func TestStateRootResolvesHome(t *testing.T) {
	real := t.TempDir()
	link := filepath.Join(t.TempDir(), "home")
	if err := os.Symlink(real, link); err != nil {
		t.Skipf("symlink: %v", err)
	}
	t.Setenv("HOME", link)
	got, err := stateRoot("DROVER_TEST_STATE_ROOT", "drover")
	if err != nil {
		t.Fatal(err)
	}
	phys, err := filepath.EvalSymlinks(real)
	if err != nil {
		t.Fatal(err)
	}
	if want := filepath.Join(phys, ".local", "state", "drover"); got != want {
		t.Errorf("got %q, want %q", got, want)
	}
	t.Setenv("HOME", real+"/missing/..")
	if _, err := stateRoot("DROVER_TEST_STATE_ROOT", "drover"); err == nil {
		t.Error("want an error for a .. in HOME's unresolved suffix")
	}
}

// TestCLIStateDirDotDotRefused: D5 end to end. A state dir spelled with a
// missing component followed by .. is refused with exit 2 before any run
// directory is reserved.
func TestCLIStateDirDotDotRefused(t *testing.T) {
	t.Parallel()

	e := newCLIEnv(t, herdertest.Scenario{})
	script := e.writeScript("one.star", `def main():
    return 1
`)
	for _, tc := range []struct{ name, envVar, dir string }{
		{"drover state dir", "DROVER_STATE_DIR", e.stateDir},
		{"herder state dir", "HERDER_STATE_DIR", e.herderDir},
	} {
		t.Run(tc.name, func(t *testing.T) {
			bad := tc.dir + "/missing/../real" // textual: filepath.Join would clean it
			c := e.cmd("run", script, "--repo", e.repo)
			c.Env = append(filterEnv(e.env(), tc.envVar), tc.envVar+"="+bad)
			out, err := c.CombinedOutput()
			if code := exitCodeOf(err); code != 2 {
				t.Fatalf("exit %d, want 2\n%s", code, out)
			}
			if !strings.Contains(string(out), "..") {
				t.Errorf("output %q, want the .. refusal named", out)
			}
			if entries, err := os.ReadDir(filepath.Join(e.stateDir, "runs")); err == nil && len(entries) > 0 {
				t.Errorf("run directories created despite the refusal: %v", entries)
			}
		})
	}
}

// TestCLIHelp: D8. -h and --help print usage to stdout and exit 0, at the top
// level and per subcommand, and win over every other argument error.
func TestCLIHelp(t *testing.T) {
	t.Parallel()

	e := newCLIEnv(t, herdertest.Scenario{})
	script := e.writeScript("one.star", `def main():
    return 1
`)
	for _, args := range [][]string{
		{"--help"}, {"-h"},
		{"run", "--help"}, {"run", "-h"}, {"run", script, "--help"},
		{"resume", "--help"}, {"status", "--help"}, {"status", "-h"},
	} {
		stdout, stderr, code := e.run(args...)
		if code != 0 {
			t.Errorf("%v: exit %d, want 0\nstderr: %s", args, code, stderr)
			continue
		}
		if !strings.Contains(stdout, "Usage:") {
			t.Errorf("%v: stdout %q, want usage", args, stdout)
		}
		if stderr != "" {
			t.Errorf("%v: stderr %q, want empty", args, stderr)
		}
	}
	// PD8: the top-level usage documents --max-calls 0 as unlimited.
	stdout, _, code := e.run("--help")
	if code != 0 || !strings.Contains(stdout, "Commands:") {
		t.Errorf("exit %d stdout %q, want the commands list", code, stdout)
	}
	// Root help shows the tagline, the commands table and -h/--help, and does
	// not dump subcommand flags at the root.
	for _, want := range []string{"Deterministic, resumable Starlark workflow runner", "Commands:", "run", "workflows", "ls", "resume", "status", "result", "logs", "land", "-h, --help"} {
		if !strings.Contains(stdout, want) {
			t.Errorf("root help missing %q\n%s", want, stdout)
		}
	}
	if strings.Contains(stdout, "--max-calls") || strings.Contains(stdout, "--packet") {
		t.Errorf("root help dumps subcommand flags:\n%s", stdout)
	}
	// Unknown flags stay usage errors (exit 2), help aside.
	if _, _, code := e.run("run", script, "--bogus", "x"); code != 2 {
		t.Errorf("unknown flag: exit %d, want 2", code)
	}
}
