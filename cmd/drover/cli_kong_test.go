package main

import (
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/Shaance/drover/internal/herdertest"
)

// TestKongRootHelpCleanCommands: drover --help shows a clean aligned Commands
// list with the tagline and -h/--help, without dumping subcommand flags.
func TestKongRootHelpCleanCommands(t *testing.T) {
	t.Parallel()

	e := newCLIEnv(t, herdertest.Scenario{})
	stdout, stderr, code := e.run("--help")
	if code != 0 {
		t.Fatalf("--help exit %d, stderr %q", code, stderr)
	}
	for _, want := range []string{
		"Deterministic, resumable Starlark workflow runner for coding agents",
		"Commands:",
		"run", "workflows", "ls", "resume", "status", "result", "logs", "land",
		"-h, --help",
	} {
		if !strings.Contains(stdout, want) {
			t.Errorf("root help missing %q\n%s", want, stdout)
		}
	}
	// No subcommand flags dumped at the root.
	for _, unwanted := range []string{"--max-calls", "--packet", "--route", "--arg-json", "--verify-cap"} {
		if strings.Contains(stdout, unwanted) {
			t.Errorf("root help dumps subcommand flag %q\n%s", unwanted, stdout)
		}
	}
}

// TestKongSepNonePreservesCommas: --arg and --arg-json with sep:"none" must
// not split values on commas; --arg-json 'k=[1,2]' stays one value.
func TestKongSepNonePreservesCommas(t *testing.T) {
	t.Parallel()

	e := newCLIEnv(t, herdertest.Scenario{Rules: []herdertest.Rule{finishedWaitRule()}})
	script := e.writeScript("one.star", `def main():
    return 1
`)
	_, stderr, code := e.run("run", script, "--repo", e.repo,
		"--arg", "msg=a,b",
		"--arg-json", "x=[1,2]",
		"--route", "m=vibe:m1")
	if code != 0 {
		t.Fatalf("exit %d, stderr:\n%s", code, stderr)
	}
	// The stored args.json must carry the unsplit values.
	data := mustRead(t, filepath.Join(e.runDir(), "args.json"))
	if !strings.Contains(string(data), `"msg":"a,b"`) {
		t.Errorf("args.json missing unsplit --arg value: %s", data)
	}
	if !strings.Contains(string(data), `"x":[1,2]`) {
		t.Errorf("args.json missing unsplit --arg-json value: %s", data)
	}
}

// TestKongUnknownShortFlagExits2: an unknown short flag (-z) is a usage error
// (exit 2), never silently treated as a positional argument.
func TestKongUnknownShortFlagExits2(t *testing.T) {
	t.Parallel()

	e := newCLIEnv(t, herdertest.Scenario{})
	script := e.writeScript("one.star", `def main():
    return 1
`)
	for _, args := range [][]string{
		{"run", script, "--repo", e.repo, "-z"},
		{"status", "-z"},
		{"ls", "-z"},
		{"land", "run1", "-z"},
	} {
		if _, _, code := e.run(args...); code != 2 {
			t.Errorf("%v: exit %d, want 2", args, code)
		}
	}
}

// TestKongRepeatedSingleFlagExits2: a repeated single-valued flag is a usage
// error, matching the legacy parseFlags behavior.
func TestKongRepeatedSingleFlagExits2(t *testing.T) {
	t.Parallel()

	e := newCLIEnv(t, herdertest.Scenario{})
	script := e.writeScript("one.star", `def main():
    return 1
`)
	if _, _, code := e.run("run", script, "--repo", e.repo, "--max-calls", "1", "--max-calls", "2"); code != 2 {
		t.Errorf("repeated --max-calls: exit %d, want 2", code)
	}
	if _, _, code := e.run("run", script, "--repo", e.repo, "--repo", e.repo); code != 2 {
		t.Errorf("repeated --repo: exit %d, want 2", code)
	}
}

// TestKongEmptyValueExits2: an empty flag value (--flag= or --flag "") is a
// usage error, matching the legacy parseFlags behavior.
func TestKongEmptyValueExits2(t *testing.T) {
	t.Parallel()

	e := newCLIEnv(t, herdertest.Scenario{})
	script := e.writeScript("one.star", `def main():
    return 1
`)
	for _, args := range [][]string{
		{"run", script, "--repo", e.repo, "--max-calls="},
		{"run", script, "--repo", e.repo, "--cap="},
		{"run", script, "--repo", e.repo, "--deadline", ""},
	} {
		if _, _, code := e.run(args...); code != 2 {
			t.Errorf("%v: exit %d, want 2", args, code)
		}
	}
}

// TestCompactHeaderStripsStarAndHidesSlots: the compact TTY header strips
// .star from the workflow name and omits the slots gloss on finished runs.
func TestCompactHeaderStripsStarAndHidesSlots(t *testing.T) {
	t.Parallel()

	now := time.Now()
	// Finished run: no slots gloss even when SlotsCap is set.
	finished := &snapshot{
		RunID: "run0001", Script: "ship.star", Status: "ok", hasMeta: true,
		SlotsUsed: 0, SlotsCap: 4, ElapsedS: 42,
	}
	out := renderText(finished, renderOpts{Compact: true}, now)
	header := strings.SplitN(out, "\n", 2)[0]
	if !strings.Contains(header, "ship · run0001 · ok") {
		t.Errorf("compact header %q, want stripped workflow name", header)
	}
	if strings.Contains(header, "ship.star") {
		t.Errorf("compact header keeps .star: %q", header)
	}
	if strings.Contains(header, "slots") {
		t.Errorf("compact header shows slots on a finished run: %q", header)
	}
	if strings.Contains(header, "drover ") {
		t.Errorf("compact header keeps the drover prefix: %q", header)
	}

	// Running run with no queued calls: slots gloss is hidden.
	running := &snapshot{
		RunID: "run0002", Script: "wave.star", Status: "running", hasMeta: true,
		SlotsUsed: 2, SlotsCap: 4, ElapsedS: 10,
	}
	out = renderText(running, renderOpts{Compact: true}, now)
	header = strings.SplitN(out, "\n", 2)[0]
	if strings.Contains(header, "slots") {
		t.Errorf("compact header %q, want no slots gloss when nothing is queued", header)
	}

	// Running run with queued calls: running/queued gloss appears instead.
	queued := &snapshot{
		RunID: "run0003", Script: "wave.star", Status: "running", hasMeta: true,
		SlotsUsed: 2, SlotsCap: 8, ElapsedS: 10,
		Counts: countsView{Running: 2, Queued: 3},
	}
	out = renderText(queued, renderOpts{Compact: true}, now)
	header = strings.SplitN(out, "\n", 2)[0]
	if !strings.Contains(header, "2 running (3 queued)") {
		t.Errorf("compact header %q, want 2 running (3 queued) on a running run with queued calls", header)
	}

	// Non-compact (legacy) header is byte-identical to the old format.
	legacy := renderText(finished, renderOpts{}, now)
	legacyHeader := strings.SplitN(legacy, "\n", 2)[0]
	if !strings.Contains(legacyHeader, "drover run0001") || !strings.Contains(legacyHeader, "ship.star") {
		t.Errorf("legacy header %q, want drover prefix and .star suffix", legacyHeader)
	}
	if !strings.Contains(legacyHeader, "0/4 slots") {
		t.Errorf("legacy header %q, want 0/4 slots (legacy always shows slots)", legacyHeader)
	}
}

// TestCompactFooterHidesWatchHint: the compact TTY footer hides the routine
// watch:/json: hint line but keeps actionable recovery hints.
func TestCompactFooterHidesWatchHint(t *testing.T) {
	t.Parallel()

	now := time.Now()
	// A live, healthy run: the only footer would be the watch:/json: hint.
	live := &snapshot{
		RunID: "run0001", Script: "ship.star", Status: "running", Alive: true, hasMeta: true,
		SlotsCap: 4,
	}
	compact := renderText(live, renderOpts{Compact: true}, now)
	if strings.Contains(compact, "watch: drover status") {
		t.Errorf("compact footer keeps the watch hint:\n%s", compact)
	}
	if strings.Contains(compact, "json: drover status") {
		t.Errorf("compact footer keeps the json hint:\n%s", compact)
	}
	// Non-compact keeps the hint.
	legacy := renderText(live, renderOpts{}, now)
	if !strings.Contains(legacy, "watch: drover status") {
		t.Errorf("legacy footer lost the watch hint:\n%s", legacy)
	}
}

// TestCompactActiveGloss: in-flight compact rows show "active <age> ago"
// instead of the legacy activity gloss, and hide the raw herder run ID.
func TestCompactActiveGloss(t *testing.T) {
	t.Parallel()

	now := time.Now()
	c := &callView{
		Path: "main/agent0", Key: "k1", Label: "review", State: stRunning,
		Attempt: 1, HerderRunID: "h1", ElapsedS: 30,
		reqID:      "drover:run0001:k1:1",
		activityAt: now.Add(-5 * time.Second),
	}
	s := &snapshot{
		RunID: "run0001", Script: "ship.star", Status: "running", hasMeta: true,
		Calls:  []*callView{c},
		Phases: []*phaseView{{Name: "(default)", Done: 0, Seen: 1}},
	}
	out := renderText(s, renderOpts{Compact: true}, now)
	if !strings.Contains(out, "active 5s ago") {
		t.Errorf("compact row missing active gloss:\n%s", out)
	}
	if strings.Contains(out, "herder run h1") {
		t.Errorf("compact row leaks herder run ID:\n%s", out)
	}
	if strings.Contains(out, "drover:run0001:k1:1") {
		t.Errorf("compact routine row leaks request ID:\n%s", out)
	}
	// Non-compact keeps the full diagnostics.
	legacy := renderText(s, renderOpts{}, now)
	if !strings.Contains(legacy, "herder run h1") {
		t.Errorf("legacy row lost herder run ID:\n%s", legacy)
	}
	if !strings.Contains(legacy, "drover:run0001:k1:1") {
		t.Errorf("legacy row lost request ID:\n%s", legacy)
	}
}

// TestVerboseRestoresFullDiagnostics: -v/--verbose on a TTY restores the full
// legacy output (routes wall, herder run IDs, request IDs, watch hint).
func TestVerboseRestoresFullDiagnostics(t *testing.T) {
	t.Parallel()

	now := time.Now()
	tok := int64(1500)
	c := &callView{
		Path: "main/agent0", Key: "k1", Label: "review", State: stOK,
		Attempt: 1, HerderRunID: "h1", ElapsedS: 12, Tokens: &tok,
	}
	s := &snapshot{
		RunID: "run0001", Script: "ship.star", Status: "ok", hasMeta: true,
		Routes: []string{"m=vibe:m1"},
		Calls:  []*callView{c},
		Phases: []*phaseView{{Name: "(default)", Done: 1, Seen: 1, Complete: true, WallS: 12}},
	}
	// Compact hides routes and herder run ID.
	compact := renderText(s, renderOpts{Compact: true}, now)
	if strings.Contains(compact, "routes:") {
		t.Errorf("compact output carries routes wall:\n%s", compact)
	}
	if strings.Contains(compact, "herder run h1") {
		t.Errorf("compact output carries herder run ID:\n%s", compact)
	}
	// Non-compact (what -v produces on a TTY) shows everything.
	legacy := renderText(s, renderOpts{}, now)
	if !strings.Contains(legacy, "routes: m=vibe:m1") {
		t.Errorf("legacy output lost routes wall:\n%s", legacy)
	}
	if !strings.Contains(legacy, "herder run h1") {
		t.Errorf("legacy output lost herder run ID:\n%s", legacy)
	}
	if !strings.Contains(legacy, "ship.star") {
		t.Errorf("legacy output lost .star suffix:\n%s", legacy)
	}
}

// TestLSStripsStarInTextTable: drover ls text table strips .star from the
// WORKFLOW column; --json keeps the exact script filename.
func TestLSStripsStarInTextTable(t *testing.T) {
	t.Parallel()

	e := newCLIEnv(t, herdertest.Scenario{})
	now := time.Now().UTC()
	craftRun(t, e, "run-star", &meta{Status: "ok", ScriptName: "ship.star", Repo: "/other/repo", Started: now.Add(-time.Minute).UTC().Format(time.RFC3339Nano)})

	stdout, _, code := e.run("ls")
	if code != 0 {
		t.Fatalf("ls exit %d", code)
	}
	line := lsRow(stdout, "run-star")
	if strings.Contains(line, "ship.star") {
		t.Errorf("ls text table keeps .star: %q", line)
	}
	if !strings.Contains(line, "ship") {
		t.Errorf("ls text table missing stripped name: %q", line)
	}

	// --json keeps the exact script filename.
	jsonOut, _, code := e.run("ls", "--json")
	if code != 0 {
		t.Fatalf("ls --json exit %d", code)
	}
	if !strings.Contains(jsonOut, "ship.star") {
		t.Errorf("ls --json lost the exact script filename: %s", jsonOut)
	}
}

// TestKongShortFlagDuplicateDetection: a short alias repeated in any mix of
// short and long forms is the legacy usage error (exit 2, "given more than
// once"), not kong's silent last-value-wins. Covers repeated -v, mixed
// -w/--watch=false, and combined shorthands.
func TestKongShortFlagDuplicateDetection(t *testing.T) {
	t.Parallel()

	e := newCLIEnv(t, herdertest.Scenario{})
	for _, args := range [][]string{
		{"status", "-v", "-v"},
		{"status", "-v", "--verbose"},
		{"status", "--verbose", "-v"},
		{"status", "-w", "-w"},
		{"status", "-w", "--watch"},
		{"status", "--watch", "-w"},
		{"status", "-w", "--watch=false"},
		{"status", "--watch=false", "-w"},
		{"status", "-ww"},
		{"status", "--watch", "--watch=false"},
	} {
		_, stderr, code := e.run(args...)
		if code != 2 {
			t.Errorf("%v: exit %d, want 2 (stderr %q)", args, code, stderr)
		}
		if !strings.Contains(stderr, "given more than once") {
			t.Errorf("%v: stderr %q, want the duplicate-flag usage error", args, stderr)
		}
	}
	// Distinct flags and single uses parse cleanly: no duplicate error.
	// -w is tested with an explicit (nonexistent) run ID so it refuses
	// immediately instead of entering the multi-run watch.
	for _, args := range [][]string{
		{"status", "-v"},
		{"status", "-w", "nonexistent-run"},
		{"status", "-wv", "nonexistent-run"},
		{"status", "--watch=false"},
	} {
		_, stderr, _ := e.run(args...)
		if strings.Contains(stderr, "given more than once") {
			t.Errorf("%v: unexpected duplicate-flag error %q", args, stderr)
		}
	}
}

// TestStatusFallbackKeepsExactScriptName: with no live runs, the no-arg
// status fallback lists recent runs with the exact script filename (the
// legacy byte-identical path for piped and --verbose output); only the
// drover ls table strips .star.
func TestStatusFallbackKeepsExactScriptName(t *testing.T) {
	t.Parallel()

	e := newCLIEnv(t, herdertest.Scenario{})
	craftRun(t, e, "run-fin", &meta{
		Status: "ok", ScriptName: "ship.star", Repo: "/other/repo",
		Started: time.Now().UTC().Add(-time.Minute).Format(time.RFC3339Nano),
	})
	for _, args := range [][]string{{"status"}, {"status", "-v"}} {
		stdout, _, code := e.run(args...)
		if code != 0 {
			t.Fatalf("%v: exit %d, want 0", args, code)
		}
		if !strings.Contains(stdout, "no live runs") {
			t.Errorf("%v: missing fallback header:\n%s", args, stdout)
		}
		line := lsRow(stdout, "run-fin")
		if !strings.Contains(line, "ship.star") {
			t.Errorf("%v: fallback row lost the exact script filename: %q", args, line)
		}
	}
	// Contrast: the same fixture in drover ls strips the suffix.
	stdout, _, code := e.run("ls")
	if code != 0 {
		t.Fatalf("ls exit %d", code)
	}
	if line := lsRow(stdout, "run-fin"); strings.Contains(line, "ship.star") {
		t.Errorf("ls text table keeps .star: %q", line)
	}
}

// TestKongShortValueFlag: a short value flag (-m = --message) goes through
// the same pipeline as its long spelling: empty and repeated values (in any
// mix of short and long forms) are exit-2 usage errors, attached and = forms
// bind the value, and a dash-prefixed or --help value is consumed as text
// rather than triggering help or kong's short-flag errors.
func TestKongShortValueFlag(t *testing.T) {
	t.Parallel()

	e := newCLIEnv(t, herdertest.Scenario{})
	for _, args := range [][]string{
		{"land", "r1", "-m", ""},
		{"land", "r1", "-m="},
		{"land", "r1", "-m", "a", "-m", "b"},
		{"land", "r1", "-m", "a", "--message", "b"},
		{"land", "r1", "--message", "a", "-m", "b"},
		{"land", "r1", "-ma", "-m", "b"},
	} {
		_, stderr, code := e.run(args...)
		if code != 2 {
			t.Errorf("%v: exit %d, want 2 (stderr %q)", args, code, stderr)
			continue
		}
		want := "needs a non-empty value"
		if len(args) > 4 {
			want = "given more than once"
		}
		if !strings.Contains(stderr, want) {
			t.Errorf("%v: stderr %q, want %q", args, stderr, want)
		}
	}
	// A dash-prefixed or --help value is the message, not a flag or help:
	// the token reaches cmdLand's own --message validation instead.
	for _, args := range [][]string{
		{"land", "r1", "-m", "-dash", "--dry-run"},
		{"land", "r1", "-m", "--help", "--dry-run"},
		{"land", "r1", "-m=--help", "--dry-run"},
		{"land", "r1", "-m-dash", "--dry-run"},
	} {
		stdout, stderr, code := e.run(args...)
		if code == 0 && strings.Contains(stdout, "Usage:") {
			t.Errorf("%v: printed help instead of consuming the value\n%s", args, stdout)
		}
		if !strings.Contains(stderr, "--message requires --commit or --squash") {
			t.Errorf("%v: stderr %q, want the consumed value to reach land's own validation", args, stderr)
		}
	}
	// Boolean short flag bundles keep working untouched.
	if _, stderr, code := e.run("run", e.writeScript("one.star", "def main():\n    return 1\n"),
		"--repo", e.repo, "-qw"); code == 0 {
		t.Errorf("run -qw succeeded, want a non-zero exit")
	} else if strings.Contains(stderr, "unknown short flag") {
		t.Errorf("boolean short flag bundle broke: %q", stderr)
	}
}

// TestKongNewErgonomicFlags: the new grammar bits are documented in --help
// (land -m/--message, run --plain/-q/--quiet, workflows [<name>]) and a
// repeated short/long alias stays the exit-2 duplicate-flag error.
func TestKongNewErgonomicFlags(t *testing.T) {
	t.Parallel()

	e := newCLIEnv(t, herdertest.Scenario{})
	script := e.writeScript("one.star", `def main():
    return 1
`)
	for _, tc := range []struct{ cmd, want string }{
		{"land", "-m, --message"},
		{"run", "-q, --quiet"},
		{"run", "--plain"},
		{"workflows", "[<name>]"},
	} {
		stdout, _, code := e.run(tc.cmd, "--help")
		if code != 0 || !strings.Contains(stdout, tc.want) {
			t.Errorf("%s --help: exit %d missing %q\n%s", tc.cmd, code, tc.want, stdout)
		}
	}
	for _, args := range [][]string{
		{"run", script, "--repo", e.repo, "-q", "--quiet"},
		{"land", "r1", "--message", "a", "--message", "b"},
	} {
		if _, stderr, code := e.run(args...); code != 2 || !strings.Contains(stderr, "given more than once") {
			t.Errorf("%v: exit %d stderr %q, want the duplicate-flag usage error", args, code, stderr)
		}
	}
	if _, _, code := e.run("workflows", "nope", "--repo", e.repo); code != 2 {
		t.Errorf("workflows nope: exit %d, want 2", code)
	}
}

// TestKongLimitsCommandAndSchedulingFlags: root help lists the limits
// command, run and resume help carry --no-global-cap, resume help carries
// --deadline, and the new flags parse without touching any other command.
func TestKongLimitsCommandAndSchedulingFlags(t *testing.T) {
	t.Parallel()

	e := newCLIEnv(t, herdertest.Scenario{})
	stdout, stderr, code := e.run("--help")
	if code != 0 {
		t.Fatalf("--help exit %d, stderr %q", code, stderr)
	}
	if !strings.Contains(stdout, "limits") {
		t.Errorf("root help missing the limits command\n%s", stdout)
	}
	if strings.Contains(stdout, "--no-global-cap") || strings.Contains(stdout, "--refresh") {
		t.Errorf("root help dumps subcommand flags\n%s", stdout)
	}
	limitsHelp, stderr, code := e.run("limits", "--help")
	if code != 0 {
		t.Fatalf("limits --help exit %d, stderr %q", code, stderr)
	}
	for _, want := range []string{"--refresh", "--json"} {
		if !strings.Contains(limitsHelp, want) {
			t.Errorf("limits --help missing %q\n%s", want, limitsHelp)
		}
	}
	resumeHelp, _, code := e.run("resume", "--help")
	if code != 0 {
		t.Fatalf("resume --help exit %d", code)
	}
	for _, want := range []string{"--deadline", "--no-global-cap"} {
		if !strings.Contains(resumeHelp, want) {
			t.Errorf("resume --help missing %q\n%s", want, resumeHelp)
		}
	}
}

// TestKongRoutesCommand: root help lists the routes command, and routes
// help carries --route and --json.
func TestKongRoutesCommand(t *testing.T) {
	t.Parallel()

	e := newCLIEnv(t, herdertest.Scenario{})
	stdout, stderr, code := e.run("--help")
	if code != 0 {
		t.Fatalf("--help exit %d, stderr %q", code, stderr)
	}
	if !strings.Contains(stdout, "routes") {
		t.Errorf("root help missing the routes command\n%s", stdout)
	}
	routesHelp, stderr, code := e.run("routes", "--help")
	if code != 0 {
		t.Fatalf("routes --help exit %d, stderr %q", code, stderr)
	}
	for _, want := range []string{"--route", "--json"} {
		if !strings.Contains(routesHelp, want) {
			t.Errorf("routes --help missing %q\n%s", want, routesHelp)
		}
	}
	// run help carries the new --check and --json flags.
	runHelp, _, code := e.run("run", "--help")
	if code != 0 {
		t.Fatalf("run --help exit %d", code)
	}
	for _, want := range []string{"--check", "--json"} {
		if !strings.Contains(runHelp, want) {
			t.Errorf("run --help missing %q\n%s", want, runHelp)
		}
	}
	// status help carries --compact.
	statusHelp, _, code := e.run("status", "--help")
	if code != 0 {
		t.Fatalf("status --help exit %d", code)
	}
	if !strings.Contains(statusHelp, "--compact") {
		t.Errorf("status --help missing --compact\n%s", statusHelp)
	}
}
