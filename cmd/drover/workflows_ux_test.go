package main

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"github.com/Shaance/drover/internal/herdertest"
	"github.com/Shaance/drover/workflows"
)

// writeDeep writes content to path, creating parent directories.
func writeDeep(t *testing.T, path, content string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	mustWrite(t, path, []byte(content))
}

// ---- resolveWorkflow precedence ----

// TestResolveWorkflowExplicitPath: an explicit path reads strictly from the
// filesystem and never falls back to a built-in on a typo.
func TestResolveWorkflowExplicitPath(t *testing.T) {
	t.Parallel()

	repo := t.TempDir()
	var stderr bytes.Buffer
	// ./panel.star does not exist on disk, but panel is a built-in: the
	// explicit path must fail, not silently load the built-in.
	if _, _, _, err := resolveWorkflow(repo, "./panel.star", false, &stderr); err == nil {
		t.Errorf("./panel.star: want a filesystem error, got none (silent built-in fallback?)")
	}
	if _, _, _, err := resolveWorkflow(repo, "councill.star", false, &stderr); err == nil {
		t.Errorf("councill.star: want a filesystem error for the typo, got none")
	}
	path := filepath.Join(repo, "custom.star")
	mustWrite(t, path, []byte("def main():\n    return 1\n"))
	src, name, label, err := resolveWorkflow(repo, path, false, &stderr)
	if err != nil {
		t.Fatalf("explicit path: %v", err)
	}
	if name != "custom.star" || label != "file" || !strings.Contains(string(src), "return 1") {
		t.Errorf("got name=%q label=%q src=%q", name, label, src)
	}
}

// TestResolveWorkflowBareName: a bare name resolves repo override, then user
// override, then the embedded built-in, printing a notice for overrides.
func TestResolveWorkflowBareName(t *testing.T) {
	repo := t.TempDir()
	xdg := t.TempDir()
	t.Setenv("XDG_CONFIG_HOME", xdg)
	var stderr bytes.Buffer

	// Built-in with no overrides.
	src, name, label, err := resolveWorkflow(repo, "panel", false, &stderr)
	if err != nil {
		t.Fatalf("builtin panel: %v", err)
	}
	if label != "builtin" || name != "panel.star" || !strings.Contains(string(src), "structured multi-model panel") {
		t.Errorf("builtin: label=%q name=%q", label, name)
	}
	if stderr.Len() != 0 {
		t.Errorf("builtin printed a notice: %q", stderr.String())
	}

	// User override wins over the built-in and prints a notice.
	userPath := filepath.Join(xdg, "drover", "workflows", "panel.star")
	writeDeep(t, userPath, "# user panel\n")
	stderr.Reset()
	_, _, label, err = resolveWorkflow(repo, "panel", false, &stderr)
	if err != nil {
		t.Fatalf("user panel: %v", err)
	}
	if label != "user:"+userPath {
		t.Errorf("user label %q, want user:%s", label, userPath)
	}
	if !strings.Contains(stderr.String(), "drover: using workflow override "+userPath) {
		t.Errorf("user override notice missing: %q", stderr.String())
	}

	// Repo override wins over user and built-in, with its own notice.
	repoPath := filepath.Join(repo, ".drover", "workflows", "panel.star")
	writeDeep(t, repoPath, "# repo panel\n")
	stderr.Reset()
	src, _, label, err = resolveWorkflow(repo, "panel", false, &stderr)
	if err != nil {
		t.Fatalf("repo panel: %v", err)
	}
	if label != "repo:"+repoPath || string(src) != "# repo panel\n" {
		t.Errorf("repo: label=%q src=%q", label, src)
	}
	if !strings.Contains(stderr.String(), "drover: using workflow override "+repoPath) {
		t.Errorf("repo override notice missing: %q", stderr.String())
	}

	// Unknown and malformed bare names are refused; the error lists built-ins.
	if _, _, _, err := resolveWorkflow(repo, "nope", false, &stderr); err == nil ||
		!strings.Contains(err.Error(), "council") || !strings.Contains(err.Error(), "wave") {
		t.Errorf("unknown name err=%v, want it to list the built-ins", err)
	}
	for _, bad := range []string{"", "..", `a\b`} {
		if _, _, _, err := resolveWorkflow(repo, bad, false, &stderr); err == nil {
			t.Errorf("bad name %q accepted", bad)
		}
	}
}

// ---- drover workflows ----

// TestCmdWorkflows: the listing shows all eight built-ins and reports override
// sources, in text and --json form. The shared library (lib/) is NOT listed.
func TestCmdWorkflows(t *testing.T) {
	repo := t.TempDir()
	xdg := t.TempDir()
	t.Setenv("XDG_CONFIG_HOME", xdg)
	writeDeep(t, filepath.Join(xdg, "drover", "workflows", "panel.star"), "# user\n")
	writeDeep(t, filepath.Join(repo, ".drover", "workflows", "wave.star"), "# repo\n")
	writeDeep(t, filepath.Join(repo, ".drover", "workflows", "extra.star"), "# extra\n")

	var stdout, stderr bytes.Buffer
	if code := cmdWorkflows([]string{"--repo", repo}, &stdout, &stderr); code != 0 {
		t.Fatalf("text: exit %d, stderr %q", code, stderr.String())
	}
	lines := strings.Split(strings.TrimSpace(stdout.String()), "\n")
	if len(lines) != 9 { // 8 built-ins + the extra script
		t.Fatalf("text listed %d rows, want 9:\n%s", len(lines), stdout.String())
	}
	got := map[string]string{}
	for _, ln := range lines {
		f := strings.Split(ln, "\t")
		got[f[0]] = f[1]
	}
	for _, name := range []string{"ab_eval", "council", "debate", "race", "ship", "swarm"} {
		if got[name] != "builtin" {
			t.Errorf("%s source %q, want builtin", name, got[name])
		}
	}
	if got["lib"] != "" {
		t.Errorf("lib listed as a runnable workflow: %q", got["lib"])
	}
	if got["panel"] != "user" || got["wave"] != "repo" || got["extra"] != "repo" {
		t.Errorf("override sources: panel=%q wave=%q extra=%q", got["panel"], got["wave"], got["extra"])
	}

	stdout.Reset()
	if code := cmdWorkflows([]string{"--repo", repo, "--json"}, &stdout, &stderr); code != 0 {
		t.Fatalf("json: exit %d, stderr %q", code, stderr.String())
	}
	var rows []struct {
		Name   string `json:"name"`
		Source string `json:"source"`
		Path   string `json:"path"`
	}
	if err := json.Unmarshal(stdout.Bytes(), &rows); err != nil {
		t.Fatalf("json output: %v\n%s", err, stdout.String())
	}
	if len(rows) != 9 {
		t.Fatalf("json listed %d rows, want 9", len(rows))
	}
	for _, r := range rows {
		if r.Name == "lib" {
			t.Errorf("json lists lib as a runnable workflow: %+v", r)
		}
		if r.Name == "panel" && (r.Source != "user" || r.Path == "") {
			t.Errorf("json panel row %+v, want user with a path", r)
		}
		if r.Name == "council" && (r.Source != "builtin" || r.Path != "") {
			t.Errorf("json council row %+v, want builtin without a path", r)
		}
	}

	stdout.Reset()
	if code := cmdWorkflows([]string{"--help"}, &stdout, &stderr); code != 0 || !strings.Contains(stdout.String(), "Usage:") {
		t.Errorf("--help: exit %d stdout %q", code, stdout.String())
	}
}

// ---- buildArgs layers ----

// argsOf runs buildArgs and decodes the canonical result.
func argsOf(t *testing.T, vals map[string][]string, stdin string, repo string) map[string]any {
	t.Helper()
	raw, err := buildArgs(vals, strings.NewReader(stdin), repo, false)
	if err != nil {
		t.Fatalf("buildArgs: %v", err)
	}
	var m map[string]any
	if err := json.Unmarshal(raw, &m); err != nil {
		t.Fatalf("args.json %s: %v", raw, err)
	}
	return m
}

func TestBuildArgsStdin(t *testing.T) {
	t.Parallel()

	repo := t.TempDir()
	// --args - sniffs JSON...
	m := argsOf(t, map[string][]string{"args": {"-"}}, `{"a": 1, "b": "x"}`, repo)
	if m["a"] != float64(1) || m["b"] != "x" {
		t.Errorf("json stdin: %v", m)
	}
	// ...and TOML.
	m = argsOf(t, map[string][]string{"args": {"-"}}, "a = 1\nb = \"x\"\n", repo)
	if m["a"] != float64(1) || m["b"] != "x" {
		t.Errorf("toml stdin: %v", m)
	}
	// No args at all is the empty object.
	if m := argsOf(t, map[string][]string{}, "", repo); len(m) != 0 {
		t.Errorf("empty: %v", m)
	}
}

func TestBuildArgsFiles(t *testing.T) {
	t.Parallel()

	repo := t.TempDir()
	// A .toml file with a triple-quoted prompt.
	tomlPath := filepath.Join(repo, "args.toml")
	mustWrite(t, tomlPath, []byte("prompt = \"\"\"line one\nline two\"\"\"\nchecks = [\"make a\"]\n"))
	m := argsOf(t, map[string][]string{"args": {tomlPath}}, "", repo)
	if m["prompt"] != "line one\nline two" || m["checks"].([]any)[0] != "make a" {
		t.Errorf("toml file: %v", m)
	}
	// A .json file parses strictly as JSON even when it looks like TOML.
	jsonPath := filepath.Join(repo, "args.json")
	mustWrite(t, jsonPath, []byte("{\"a\": \"x\"}"))
	m = argsOf(t, map[string][]string{"args": {jsonPath}}, "", repo)
	if m["a"] != "x" {
		t.Errorf("json file: %v", m)
	}
	// A non-object top level is refused.
	arrPath := filepath.Join(repo, "arr.json")
	mustWrite(t, arrPath, []byte("[1, 2]"))
	if _, err := buildArgs(map[string][]string{"args": {arrPath}}, strings.NewReader(""), repo, false); err == nil {
		t.Errorf("non-object --args accepted")
	}
	if _, err := buildArgs(map[string][]string{"args": {"-"}}, strings.NewReader("[1, 2]"), repo, false); err == nil {
		t.Errorf("non-object stdin accepted")
	}
}

func TestBuildArgsFlags(t *testing.T) {
	t.Parallel()

	repo := t.TempDir()
	// --arg keeps the literal string, never coerced; --arg-json types it.
	m := argsOf(t, map[string][]string{
		"arg":      {"id=01234", "flag=true"},
		"arg-json": {"check=false", `paths=["src/"]`},
	}, "", repo)
	if m["id"] != "01234" {
		t.Errorf("id %v (%T), want the string 01234", m["id"], m["id"])
	}
	if m["flag"] != "true" {
		t.Errorf("flag %v (%T), want the literal string true, never coerced", m["flag"], m["flag"])
	}
	if m["check"] != false {
		t.Errorf("check %v (%T), want boolean false", m["check"], m["check"])
	}
	if m["paths"].([]any)[0] != "src/" {
		t.Errorf("paths %v", m["paths"])
	}
	// Duplicate keys across --arg/--arg-json, missing '=', empty keys and bad
	// JSON are all refused.
	for _, vals := range []map[string][]string{
		{"arg": {"a=1", "a=2"}},
		{"arg": {"a=1"}, "arg-json": {"a=2"}},
		{"arg": {"noequals"}},
		{"arg": {"=v"}},
		{"arg-json": {"a=not json"}},
	} {
		if _, err := buildArgs(vals, strings.NewReader(""), repo, false); err == nil {
			t.Errorf("vals %v accepted", vals)
		}
	}
}

// TestBuildArgsDefaultsToml: .drover/defaults.toml merges as the lowest
// precedence layer, under --args and under --arg/--arg-json.
func TestBuildArgsDefaultsToml(t *testing.T) {
	t.Parallel()

	repo := t.TempDir()
	writeDeep(t, filepath.Join(repo, ".drover", "defaults.toml"),
		"default_model = \"opus\"\ndefault_checks = [\"make test\"]\nshared = \"default\"\n")
	argsPath := filepath.Join(repo, "args.json")
	mustWrite(t, argsPath, []byte("{\"shared\": \"args\", \"from_args\": 1}"))
	m := argsOf(t, map[string][]string{
		"args": {argsPath},
		"arg":  {"shared=flag"},
	}, "", repo)
	if m["default_model"] != "opus" || m["default_checks"].([]any)[0] != "make test" {
		t.Errorf("defaults lost: %v", m)
	}
	if m["shared"] != "flag" {
		t.Errorf("shared %v, want the --arg value to win over --args and defaults", m["shared"])
	}
	if m["from_args"] != float64(1) {
		t.Errorf("from_args %v, want the --args value to survive", m["from_args"])
	}
	// --args alone still overrides defaults.
	m = argsOf(t, map[string][]string{"args": {argsPath}}, "", repo)
	if m["shared"] != "args" {
		t.Errorf("shared %v, want the --args value to win over defaults", m["shared"])
	}
}

// ---- prompt_file pinning ----

// promptFileArgs writes an args.json under a temp dir (never the cwd), with a
// prompt files directory beside it, and returns the args path and that dir.
func promptFileArgs(t *testing.T, argsJSON string) (argsPath, dir string) {
	t.Helper()
	dir = t.TempDir()
	argsPath = filepath.Join(dir, "args.json")
	mustWrite(t, argsPath, []byte(argsJSON))
	return argsPath, dir
}

// TestBuildArgsPromptFileExpansion: every supported prompt_file location pins
// its file's bytes into the matching field and drops the reference key.
func TestBuildArgsPromptFileExpansion(t *testing.T) {
	t.Parallel()

	repo := t.TempDir()
	argsPath, dir := promptFileArgs(t, `{
		"prompt_file": "top.md",
		"synthesizer": {"prompt_file": "syn.md"},
		"tasks": [{"id": "t1", "prompt_file": "task.md"}],
		"packets": [{"id": "p1", "prompt_file": "packet.md"}],
		"cases": [{"id": "c1", "prompt_file": "case.md"}],
		"arms": [{"id": "a1", "prompt_suffix_file": "suffix.md"}]
	}`)
	for name, text := range map[string]string{
		"top.md": "Top prompt.\n", "syn.md": "Synth prompt.\n", "task.md": "Task prompt.\n",
		"packet.md": "Packet prompt.\n", "case.md": "Case prompt.\n", "suffix.md": "Prefer table tests.\n",
	} {
		mustWrite(t, filepath.Join(dir, name), []byte(text))
	}
	m := argsOf(t, map[string][]string{"args": {argsPath}}, "", repo)
	checks := []struct {
		what string
		got  any
		want string
	}{
		{"top-level prompt", m["prompt"], "Top prompt.\n"},
		{"synthesizer prompt", m["synthesizer"].(map[string]any)["prompt"], "Synth prompt.\n"},
		{"tasks prompt", m["tasks"].([]any)[0].(map[string]any)["prompt"], "Task prompt.\n"},
		{"packets prompt", m["packets"].([]any)[0].(map[string]any)["prompt"], "Packet prompt.\n"},
		{"cases prompt", m["cases"].([]any)[0].(map[string]any)["prompt"], "Case prompt.\n"},
		{"arms prompt_suffix", m["arms"].([]any)[0].(map[string]any)["prompt_suffix"], "Prefer table tests.\n"},
	}
	for _, c := range checks {
		if c.got != c.want {
			t.Errorf("%s = %v, want %q", c.what, c.got, c.want)
		}
	}
	// No reference key survives into the canonical args.
	var walk func(v any, where string)
	walk = func(v any, where string) {
		switch x := v.(type) {
		case map[string]any:
			for _, k := range []string{"prompt_file", "prompt_suffix_file"} {
				if _, ok := x[k]; ok {
					t.Errorf("%s still carries %s", where, k)
				}
			}
			for k, child := range x {
				walk(child, where+"."+k)
			}
		case []any:
			for i, child := range x {
				walk(child, where+"["+strconv.Itoa(i)+"]")
			}
		}
	}
	walk(m, "args")
}

// TestBuildArgsPromptFileRelativeToArgsDir: a relative prompt_file resolves
// against the --args file's own directory, not the process working directory.
func TestBuildArgsPromptFileRelativeToArgsDir(t *testing.T) {
	repo := t.TempDir()
	argsPath, dir := promptFileArgs(t, `{"prompt_file": "nested/prompt.md"}`)
	writeDeep(t, filepath.Join(dir, "nested", "prompt.md"), "From the args directory.\n")
	// Run from a different working directory that holds a decoy of the same
	// name: the args file's directory must win.
	other := t.TempDir()
	writeDeep(t, filepath.Join(other, "nested", "prompt.md"), "Decoy.\n")
	cwd, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Chdir(other); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = os.Chdir(cwd) }()

	m := argsOf(t, map[string][]string{"args": {argsPath}}, "", repo)
	if m["prompt"] != "From the args directory.\n" {
		t.Errorf("prompt = %v, want the args-dir file, never the cwd decoy", m["prompt"])
	}
}

// TestBuildArgsPromptFileStdinAndArgJSON: --args - and --arg-json resolve
// relative paths against the working directory and pin the text.
func TestBuildArgsPromptFileStdinAndArgJSON(t *testing.T) {
	repo := t.TempDir()
	dir := t.TempDir()
	writeDeep(t, filepath.Join(dir, "cwd.md"), "From stdin.\n")
	writeDeep(t, filepath.Join(dir, "flag.md"), "From arg-json.\n")
	cwd, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Chdir(dir); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = os.Chdir(cwd) }()

	m := argsOf(t, map[string][]string{"args": {"-"}}, `{"prompt_file": "cwd.md"}`, repo)
	if m["prompt"] != "From stdin.\n" {
		t.Errorf("stdin prompt = %v, want the cwd file", m["prompt"])
	}
	m = argsOf(t, map[string][]string{"arg-json": {`prompt_file="flag.md"`}}, "", repo)
	if m["prompt"] != "From arg-json.\n" {
		t.Errorf("--arg-json prompt = %v, want the cwd file", m["prompt"])
	}
	m = argsOf(t, map[string][]string{"arg-json": {`arms=[{"id":"a1","prompt_suffix_file":"flag.md"}]`}}, "", repo)
	if got := m["arms"].([]any)[0].(map[string]any)["prompt_suffix"]; got != "From arg-json.\n" {
		t.Errorf("--arg-json arm suffix = %v, want the cwd file", got)
	}
}

// TestBuildArgsPromptFileFlagCollision: a --arg-json prompt_file expands into
// prompt, which must not silently overwrite an explicit --arg-json prompt.
func TestBuildArgsPromptFileFlagCollision(t *testing.T) {
	repo := t.TempDir()
	dir := t.TempDir()
	mustWrite(t, filepath.Join(dir, "both.md"), []byte("From file.\n"))
	cwd, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Chdir(dir); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = os.Chdir(cwd) }()
	for _, vals := range []map[string][]string{
		{"arg-json": {`prompt_file="both.md"`, `prompt="inline"`}},
		{"arg-json": {`prompt="inline"`, `prompt_file="both.md"`}},
	} {
		if _, err := buildArgs(vals, strings.NewReader(""), repo, false); err == nil {
			t.Errorf("vals %v: prompt_file silently overwrote the explicit prompt", vals)
		}
	}
}

// TestBuildArgsPromptFilePinsBytes: the stored args.json holds the prompt text
// and no reference, so editing the source file afterwards cannot change it.
func TestBuildArgsPromptFilePinsBytes(t *testing.T) {
	t.Parallel()

	repo := t.TempDir()
	argsPath, dir := promptFileArgs(t, `{"prompt_file": "prompt.md", "tasks": [{"id": "t1", "prompt_file": "p.md"}]}`)
	src := filepath.Join(dir, "prompt.md")
	mustWrite(t, src, []byte("Original.\n"))
	mustWrite(t, filepath.Join(dir, "p.md"), []byte("Original task.\n"))
	raw, err := buildArgs(map[string][]string{"args": {argsPath}}, strings.NewReader(""), repo, false)
	if err != nil {
		t.Fatalf("buildArgs: %v", err)
	}
	if strings.Contains(string(raw), "prompt_file") {
		t.Errorf("args.json %s kept a prompt_file reference", raw)
	}
	mustWrite(t, src, []byte("EDITED LATER.\n"))
	var stored map[string]any
	if err := json.Unmarshal(raw, &stored); err != nil {
		t.Fatal(err)
	}
	if stored["prompt"] != "Original.\n" {
		t.Errorf("stored prompt = %v, want the pinned bytes Original.", stored["prompt"])
	}
	if got := stored["tasks"].([]any)[0].(map[string]any)["prompt"]; got != "Original task.\n" {
		t.Errorf("stored task prompt = %v, want the pinned bytes", got)
	}
}

// TestBuildArgsPromptFileRefusedInDefaultsToml: a repository default carrying
// prompt_file is refused outright, so an untrusted repo cannot exfiltrate
// local files into a run's arguments.
func TestBuildArgsPromptFileRefusedInDefaultsToml(t *testing.T) {
	for _, tc := range []struct{ name, toml, want string }{
		{"top-level", "prompt_file = \"/etc/hostname\"\n", "defaults.toml: prompt_file is not allowed in repository defaults"},
		{"nested task", "tasks = [{id = \"t1\", prompt_file = \"/etc/hostname\"}]\n", "defaults.toml: prompt_file is not allowed in repository defaults"},
		{"nested arm suffix", "arms = [{id = \"a1\", prompt_suffix_file = \"/etc/hostname\"}]\n", "defaults.toml: prompt_suffix_file is not allowed in repository defaults"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			repo := t.TempDir()
			writeDeep(t, filepath.Join(repo, ".drover", "defaults.toml"), tc.toml)
			if _, err := buildArgs(map[string][]string{}, strings.NewReader(""), repo, false); err == nil ||
				!strings.Contains(err.Error(), tc.want) {
				t.Errorf("err = %v, want it to contain %q", err, tc.want)
			}
		})
	}
}

// TestBuildArgsPromptFileRefusals: every malformed prompt_file reference fails
// closed, naming the offending reference.
func TestBuildArgsPromptFileRefusals(t *testing.T) {
	t.Parallel()

	repo := t.TempDir()
	dir := t.TempDir()
	mustWrite(t, filepath.Join(dir, "good.md"), []byte("ok."))
	mustWrite(t, filepath.Join(dir, "blank.md"), []byte("  \n\t \n"))
	mustWrite(t, filepath.Join(dir, "badutf8.md"), []byte{0xff, 0xfe, 0x00})
	mustWrite(t, filepath.Join(dir, "big.md"), bytes.Repeat([]byte("x"), maxPromptFileBytes+1))
	herdertest.Mkfifo(t, dir, "prompt.fifo")
	if err := os.MkdirAll(filepath.Join(dir, "adir"), 0o755); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct{ name, args, want string }{
		{"both keys", `{"prompt": "inline", "prompt_file": "good.md"}`, "prompt and prompt_file are mutually exclusive"},
		{"both keys on an arm", `{"arms":[{"id":"a1","prompt_suffix":"x","prompt_suffix_file":"good.md"}]}`, "prompt_suffix and prompt_suffix_file are mutually exclusive"},
		{"missing file", `{"prompt_file": "nope.md"}`, "no such file"},
		{"directory", `{"prompt_file": "adir"}`, "not a regular file"},
		{"fifo", `{"prompt_file": "prompt.fifo"}`, "not a regular file"},
		{"oversize", `{"prompt_file": "big.md"}`, "exceeds the"},
		{"blank contents", `{"prompt_file": "blank.md"}`, "empty prompt text"},
		{"invalid utf-8", `{"prompt_file": "badutf8.md"}`, "not valid UTF-8"},
		{"empty path", `{"prompt_file": ""}`, "must be a non-empty file path"},
		{"non-string path", `{"prompt_file": 7}`, "must be a non-empty file path"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			argsPath := filepath.Join(dir, "case.json")
			mustWrite(t, argsPath, []byte(tc.args))
			_, err := buildArgs(map[string][]string{"args": {argsPath}}, strings.NewReader(""), repo, false)
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Errorf("buildArgs = %v, want an error containing %q", err, tc.want)
			}
		})
	}
}

// ---- exit codes and end-to-end ----

// TestCLIArgUsageErrors: bad --arg/--arg-json/--args values exit 2 before any
// run directory is created.
func TestCLIArgUsageErrors(t *testing.T) {
	t.Parallel()

	e := newCLIEnv(t, herdertest.Scenario{})
	script := e.writeScript("one.star", "def main():\n    return 1\n")
	for _, args := range [][]string{
		{"run", script, "--repo", e.repo, "--arg", "a=1", "--arg", "a=2"},
		{"run", script, "--repo", e.repo, "--arg-json", "a=notjson"},
		{"run", script, "--repo", e.repo, "--arg", "noequals"},
		{"run", "nope", "--repo", e.repo},
	} {
		if _, _, code := e.run(args...); code != 2 {
			t.Errorf("%v: exit %d, want 2", args, code)
		}
	}
	if runs := e.runs(); len(runs) != 0 {
		t.Errorf("runs %v created before the usage error", runs)
	}
}

// TestCLIRunBuiltinPanel: drover run panel with --arg/--arg-json and no
// script path and no args file runs the embedded built-in end to end.
func TestCLIRunBuiltinPanel(t *testing.T) {
	t.Parallel()

	e := newCLIEnv(t, herdertest.Scenario{Rules: []herdertest.Rule{finishedWaitRule()}})
	stdout, stderr, code := e.run("run", "panel", "--repo", e.repo,
		"--arg", "prompt=Decide: ship the retry policy?",
		"--arg-json", `members=[{"model":"rev1","effort":"high","role":"Decider"}]`,
		"--route", "rev1=vibe:m1")
	if code != 0 {
		t.Fatalf("exit %d, stderr:\n%s", code, stderr)
	}
	if !strings.Contains(stdout, `"model":"rev1"`) || !strings.Contains(stdout, `"status":"ok"`) {
		t.Errorf("stdout %q, want the rev1 member ok", stdout)
	}
	runDir := e.runDir()
	m := e.readMeta(t, runDir)
	if m["script_name"] != "panel.star" {
		t.Errorf("meta script_name %v, want panel.star (the resolved built-in)", m["script_name"])
	}
	data, err := os.ReadFile(filepath.Join(runDir, "args.json"))
	if err != nil {
		t.Fatal(err)
	}
	var args map[string]any
	if err := json.Unmarshal(data, &args); err != nil {
		t.Fatalf("args.json %s: %v", data, err)
	}
	if args["prompt"] != "Decide: ship the retry policy?" {
		t.Errorf("args.json prompt %v", args["prompt"])
	}
	if members, ok := args["members"].([]any); !ok || len(members) != 1 {
		t.Errorf("args.json members %v", args["members"])
	}
	// The stored script is the embedded built-in's bytes.
	stored, err := os.ReadFile(filepath.Join(runDir, "script"))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(stored), "structured multi-model panel") {
		t.Errorf("stored script is not the embedded panel.star")
	}
}

// ---- Built-in workflows with load("@drover/...") modules, end to end ----

// councilReviewReport is a stub report validating against the council
// REVIEW schema: approve with zero findings.
const councilReviewReport = "Review done.\n\n```json\n" +
	`{"verdict":"approve","counts":{"p0":0,"p1":0,"p2":0},"findings":[]}` +
	"\n```\n"

// TestCLIRunBuiltinCouncilModules: drover run council executes the embedded
// built-in end to end through the CLI binary. The thin entrypoint loads
// @drover/council (the pure library), which loads @drover/lib; the run
// snapshots every resolved module under metaVersion 3 with ModuleHashes
// (--no-retry keeps the legacy module tier).
func TestCLIRunBuiltinCouncilModules(t *testing.T) {
	t.Parallel()

	e := newCLIEnv(t, herdertest.Scenario{Rules: []herdertest.Rule{
		{Cmd: "dispatch", CreateRun: true, SetState: "finished", SetReport: councilReviewReport},
	}})
	stdout, stderr, code := e.run("run", "council", "--repo", e.repo,
		"--arg", "target=src/",
		"--arg", "contract=Review the retry policy.",
		"--arg", "identity=0123456789abcdef0123456789abcdef01234567",
		"--arg-json", `members=[{"model":"rev1","effort":"high","role":"Reviewer"}]`,
		"--arg-json", `check=false`,
		"--route", "rev1=vibe:m1", "--no-retry")
	if code != 0 {
		t.Fatalf("exit %d, stderr:\n%s", code, stderr)
	}
	if !strings.Contains(stdout, `"status":"pass"`) {
		t.Errorf("stdout %q, want gate status pass", stdout)
	}
	runDir := e.runDir()
	m := e.readMeta(t, runDir)
	if m["version"] != float64(3) {
		t.Errorf("meta version %v, want 3 (module-bearing run)", m["version"])
	}
	hashes, ok := m["module_hashes"].(map[string]any)
	if !ok || len(hashes) == 0 {
		t.Fatalf("meta module_hashes %v, want non-empty (council loads @drover/council + @drover/lib)", m["module_hashes"])
	}
	if _, ok := hashes["@drover/council"]; !ok {
		t.Errorf("module_hashes missing @drover/council: %v", hashes)
	}
	if _, ok := hashes["@drover/lib"]; !ok {
		t.Errorf("module_hashes missing @drover/lib: %v", hashes)
	}
	// Every recorded module snapshot exists under <runDir>/modules/<sha>.star.
	for id, h := range hashes {
		hash, ok := h.(string)
		if !ok {
			t.Fatalf("module_hashes[%q] = %v, want a string", id, h)
		}
		if _, err := os.Stat(filepath.Join(runDir, "modules", hash+".star")); err != nil {
			t.Errorf("module snapshot for %s missing: %v", id, err)
		}
	}
}

// abSolveReport and abJudgeReport are stub reports validating against
// ab_eval's SOLVE_SCHEMA and JUDGE_SCHEMA.
const abSolveReport = "Solution.\n\n```json\n" +
	`{"decision":"ship","rationale":"looks good"}` +
	"\n```\n"

const abJudgeReportX = "Judgment.\n\n```json\n" +
	`{"x_score":2,"y_score":1,"winner":"X","reason":"X is more complete"}` +
	"\n```\n"

// TestCLIRunBuiltinABEvalModules: drover run ab_eval executes the embedded
// built-in end to end through the CLI binary, resolving load("@drover/lib")
// and snapshotting modules under metaVersion 3 (--no-retry keeps the legacy tier).
func TestCLIRunBuiltinABEvalModules(t *testing.T) {
	t.Parallel()

	e := newCLIEnv(t, herdertest.Scenario{Rules: []herdertest.Rule{
		{Cmd: "dispatch", Match: map[string]string{"executor": "vibe"}, CreateRun: true, SetState: "finished", SetReport: abSolveReport},
		{Cmd: "dispatch", Match: map[string]string{"executor": "codex"}, CreateRun: true, SetState: "finished", SetReport: abSolveReport},
		{Cmd: "dispatch", Match: map[string]string{"executor": "claude"}, CreateRun: true, SetState: "finished", SetReport: abJudgeReportX},
	}})
	argsPath := filepath.Join(t.TempDir(), "args.json")
	mustWrite(t, argsPath, []byte(`{
		"cases": [{"id": "c0", "prompt": "Ship it?", "owner_decision": "ship", "owner_rationale": "It works.", "swap": false}],
		"control": {"model": "ctrl"},
		"treatment": {"model": "treat"},
		"judge": {"model": "judge"}
	}`))
	stdout, stderr, code := e.run("run", "ab_eval", "--repo", e.repo, "--args", argsPath,
		"--route", "ctrl=vibe:m1", "--route", "treat=codex:m2", "--route", "judge=claude:m3", "--no-retry")
	if code != 0 {
		t.Fatalf("exit %d, stderr:\n%s", code, stderr)
	}
	if !strings.Contains(stdout, `"winner":"control"`) {
		t.Errorf("stdout %q, want winner control (X=control when swap=false, x_score 2 > y_score 1)", stdout)
	}
	runDir := e.runDir()
	m := e.readMeta(t, runDir)
	if m["version"] != float64(3) {
		t.Errorf("meta version %v, want 3 (module-bearing run)", m["version"])
	}
	if hashes, ok := m["module_hashes"].(map[string]any); !ok || len(hashes) == 0 {
		t.Errorf("meta module_hashes %v, want non-empty (ab_eval loads @drover/lib)", m["module_hashes"])
	}
}

// TestCLIRunRelativeModuleSnapshotAndTamper: drover run on a script using
// ./helper.star snapshots the module under metaVersion 3 (--no-retry keeps the
// legacy tier); drover resume
// fails closed when the snapshot is tampered with.
func TestCLIRunRelativeModuleSnapshotAndTamper(t *testing.T) {
	t.Parallel()

	e := newCLIEnv(t, herdertest.Scenario{Rules: []herdertest.Rule{finishedWaitRule()}})
	// A script directory with a relative helper module.
	scriptDir := t.TempDir()
	mustWrite(t, filepath.Join(scriptDir, "helper.star"), []byte("def triple(x):\n    return x * 3\n"))
	scriptPath := filepath.Join(scriptDir, "main.star")
	mustWrite(t, scriptPath, []byte(`load("./helper.star", "triple")
def main():
    return triple(7)
`))
	stdout, stderr, code := e.run("run", scriptPath, "--repo", e.repo, "--no-retry")
	if code != 0 {
		t.Fatalf("exit %d, stderr:\n%s", code, stderr)
	}
	if strings.TrimSpace(stdout) != "21" {
		t.Errorf("stdout %q, want 21", stdout)
	}
	runDir := e.runDir()
	m := e.readMeta(t, runDir)
	if m["version"] != float64(3) {
		t.Errorf("meta version %v, want 3 (module-bearing run)", m["version"])
	}
	hashes, ok := m["module_hashes"].(map[string]any)
	if !ok || len(hashes) != 1 {
		t.Fatalf("meta module_hashes %v, want exactly 1 entry", m["module_hashes"])
	}
	hash, ok := hashes["./helper.star"].(string)
	if !ok {
		t.Fatalf("module_hashes[./helper.star] = %v, want a string", hashes["./helper.star"])
	}
	snapPath := filepath.Join(runDir, "modules", hash+".star")
	snap, err := os.ReadFile(snapPath)
	if err != nil {
		t.Fatalf("reading module snapshot: %v", err)
	}
	if !strings.Contains(string(snap), "triple") {
		t.Errorf("snapshot content %q, want the helper module source", snap)
	}
	// A clean resume replays with zero new calls and exits 0.
	if _, stderr, code := e.run("resume", e.runs()[0]); code != 0 {
		t.Fatalf("clean resume exit %d, want 0\n%s", code, stderr)
	}
	// Tamper with the snapshot: resume must fail closed.
	mustWrite(t, snapPath, []byte("def triple(x):\n    return x * 99\n"))
	_, stderr, code = e.run("resume", e.runs()[0])
	if code != 1 || !strings.Contains(stderr, "hash mismatch") {
		t.Errorf("tampered resume: exit %d stderr %q, want exit 1 naming hash mismatch", code, stderr)
	}
	// Restore the snapshot: resume succeeds again.
	mustWrite(t, snapPath, snap)
	if _, stderr, code := e.run("resume", e.runs()[0]); code != 0 {
		t.Errorf("restored resume: exit %d, want 0\n%s", code, stderr)
	}
	// A missing snapshot also fails closed.
	if err := os.Remove(snapPath); err != nil {
		t.Fatal(err)
	}
	_, stderr, code = e.run("resume", e.runs()[0])
	if code != 1 || !strings.Contains(stderr, "snapshot missing") {
		t.Errorf("missing snapshot resume: exit %d stderr %q, want exit 1 naming snapshot missing", code, stderr)
	}
}

// TestCLIInvalidModuleFailsBeforeRunDir: a parseable script loading a helper
// module that references `args` (not in the module predeclared surface) fails
// with exit 2 BEFORE reserveRunDir, leaving zero directories in runs/.
func TestCLIInvalidModuleFailsBeforeRunDir(t *testing.T) {
	t.Parallel()

	e := newCLIEnv(t, herdertest.Scenario{Rules: []herdertest.Rule{finishedWaitRule()}})
	scriptDir := t.TempDir()
	// The helper parses fine but references `args`, which modules cannot see.
	mustWrite(t, filepath.Join(scriptDir, "helper.star"), []byte("value = args[\"key\"]\n"))
	scriptPath := filepath.Join(scriptDir, "main.star")
	mustWrite(t, scriptPath, []byte(`load("./helper.star", "value")
def main():
    return value
`))
	_, stderr, code := e.run("run", scriptPath, "--repo", e.repo)
	if code != 2 {
		t.Errorf("exit %d, want 2 (invalid module fails as usage error)\nstderr: %s", code, stderr)
	}
	if runs := e.runs(); len(runs) != 0 {
		t.Errorf("runs %v created before the module validation error, want 0", runs)
	}
}

// TestCLIResumeRejectsBadModuleHash: cmdResume refuses a module_hashes entry
// that is not exactly 64 lowercase hex characters (e.g. a traversal string),
// before any filesystem read.
func TestCLIResumeRejectsBadModuleHash(t *testing.T) {
	t.Parallel()

	e := newCLIEnv(t, herdertest.Scenario{Rules: []herdertest.Rule{finishedWaitRule()}})
	scriptDir := t.TempDir()
	mustWrite(t, filepath.Join(scriptDir, "helper.star"), []byte("def triple(x):\n    return x * 3\n"))
	scriptPath := filepath.Join(scriptDir, "main.star")
	mustWrite(t, scriptPath, []byte(`load("./helper.star", "triple")
def main():
    return triple(7)
`))
	if _, stderr, code := e.run("run", scriptPath, "--repo", e.repo); code != 0 {
		t.Fatalf("setup run: exit %d\n%s", code, stderr)
	}
	runDir := e.runDir()
	runID := e.runs()[0]

	// Inject a traversal entry into module_hashes.
	m := e.readMeta(t, runDir)
	hashes, ok := m["module_hashes"].(map[string]any)
	if !ok {
		t.Fatalf("module_hashes missing: %v", m["module_hashes"])
	}
	hashes["./evil.star"] = "../../escape"
	data, err := json.Marshal(m)
	if err != nil {
		t.Fatal(err)
	}
	mustWrite(t, filepath.Join(runDir, "meta.json"), data)

	_, stderr, code := e.run("resume", runID)
	if code != 1 || !strings.Contains(stderr, "invalid hash") {
		t.Errorf("resume with traversal hash: exit %d stderr %q, want exit 1 naming invalid hash", code, stderr)
	}
}

// TestCLIResumeRejectsSymlinkModuleSnapshot: cmdResume refuses a module
// snapshot that is a symlink (not a regular file) inside <runDir>/modules/.
func TestCLIResumeRejectsSymlinkModuleSnapshot(t *testing.T) {
	t.Parallel()

	e := newCLIEnv(t, herdertest.Scenario{Rules: []herdertest.Rule{finishedWaitRule()}})
	scriptDir := t.TempDir()
	mustWrite(t, filepath.Join(scriptDir, "helper.star"), []byte("def triple(x):\n    return x * 3\n"))
	scriptPath := filepath.Join(scriptDir, "main.star")
	mustWrite(t, scriptPath, []byte(`load("./helper.star", "triple")
def main():
    return triple(7)
`))
	if _, stderr, code := e.run("run", scriptPath, "--repo", e.repo); code != 0 {
		t.Fatalf("setup run: exit %d\n%s", code, stderr)
	}
	runDir := e.runDir()
	runID := e.runs()[0]

	m := e.readMeta(t, runDir)
	hashes := m["module_hashes"].(map[string]any)
	hash := hashes["./helper.star"].(string)
	snapPath := filepath.Join(runDir, "modules", hash+".star")

	// Replace the snapshot with a symlink pointing outside the modules dir.
	outside := filepath.Join(t.TempDir(), "evil.star")
	mustWrite(t, outside, []byte("def triple(x):\n    return x * 99\n"))
	if err := os.Remove(snapPath); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, snapPath); err != nil {
		t.Skipf("symlinks not available: %v", err)
	}

	_, stderr, code := e.run("resume", runID)
	if code != 1 || !strings.Contains(stderr, "not a regular file") {
		t.Errorf("resume with symlink snapshot: exit %d stderr %q, want exit 1 naming not a regular file", code, stderr)
	}
}

// TestCLISymlinkedScriptResolvesRealDir: an explicit script path that is a
// symlink resolves ./helper.star from the symlink target's physical directory,
// not from the directory containing the symlink.
func TestCLISymlinkedScriptResolvesRealDir(t *testing.T) {
	t.Parallel()

	e := newCLIEnv(t, herdertest.Scenario{Rules: []herdertest.Rule{finishedWaitRule()}})
	// Real directory with the script and its helper.
	realDir := t.TempDir()
	mustWrite(t, filepath.Join(realDir, "helper.star"), []byte("def triple(x):\n    return x * 3\n"))
	realScript := filepath.Join(realDir, "main.star")
	mustWrite(t, realScript, []byte(`load("./helper.star", "triple")
def main():
    return triple(7)
`))
	// A different directory containing ONLY a symlink to the real script.
	// No helper.star here: if resolution used the symlink's dir, it would fail.
	linkDir := t.TempDir()
	linkPath := filepath.Join(linkDir, "main.star")
	if err := os.Symlink(realScript, linkPath); err != nil {
		t.Skipf("symlinks not available: %v", err)
	}

	stdout, stderr, code := e.run("run", linkPath, "--repo", e.repo)
	if code != 0 {
		t.Fatalf("exit %d, stderr:\n%s", code, stderr)
	}
	if strings.TrimSpace(stdout) != "21" {
		t.Errorf("stdout %q, want 21 (helper resolved from the real target's directory)", stdout)
	}
}

// TestCmdWorkflowsDescribe: `drover workflows <name>` resolves the workflow
// the way drover run does (repo override wins) and prints its leading header
// contract in text and --json. Every built-in carries one, so all eight print
// real args docs; an unknown name exits 2 and the no-arg listing stays intact.
func TestCmdWorkflowsDescribe(t *testing.T) {
	repo := t.TempDir()
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	for _, name := range []string{"ab_eval", "council", "debate", "panel", "race", "ship", "swarm", "wave"} {
		var stdout, stderr bytes.Buffer
		if code := cmdWorkflows([]string{name, "--repo", repo}, &stdout, &stderr); code != 0 {
			t.Fatalf("%s describe exit %d, stderr %q", name, code, stderr.String())
		}
		desc := stdout.String()
		if strings.Contains(desc, "#") || !strings.Contains(desc, "args:") {
			t.Errorf("%s description leaked comment markers or misses the args contract:\n%s", name, desc)
		}
		stdout.Reset()
		if code := cmdWorkflows([]string{name, "--repo", repo, "--json"}, &stdout, &stderr); code != 0 {
			t.Fatalf("%s describe --json exit %d, stderr %q", name, code, stderr.String())
		}
		var got struct {
			Name        string `json:"name"`
			Source      string `json:"source"`
			Description string `json:"description"`
		}
		if err := json.Unmarshal(stdout.Bytes(), &got); err != nil {
			t.Fatalf("%s describe --json not JSON: %v\n%s", name, err, stdout.String())
		}
		if got.Name != name || got.Source != "builtin" || got.Description != strings.TrimSuffix(desc, "\n") {
			t.Errorf("%s json describe = %+v, want name/source=builtin and the same description", name, got)
		}
	}

	writeDeep(t, filepath.Join(repo, ".drover", "workflows", "panel.star"), "# Repo panel: overridden\n#\n# args: prompt\n")
	var stdout, stderr bytes.Buffer
	if code := cmdWorkflows([]string{"panel", "--repo", repo}, &stdout, &stderr); code != 0 {
		t.Fatalf("override describe exit %d, stderr %q", code, stderr.String())
	}
	if stdout.String() != "Repo panel: overridden\n\nargs: prompt\n" {
		t.Errorf("override description = %q", stdout.String())
	}
	if !strings.Contains(stderr.String(), "using workflow override") {
		t.Errorf("override notice missing from stderr: %q", stderr.String())
	}
	stderr.Reset()
	if code := cmdWorkflows([]string{"nope", "--repo", repo}, &stdout, &stderr); code != 2 || !strings.Contains(stderr.String(), "unknown workflow") {
		t.Errorf("unknown workflow: exit %d stderr %q, want exit 2 naming it", code, stderr.String())
	}
}

// TestWorkflowsDescribeFlatOneLiner: `drover workflows <name>` documents the
// flat single-task / single-packet one-liner on every workflow that accepts
// one, so a user can discover the shorthand from the CLI.
func TestWorkflowsDescribeFlatOneLiner(t *testing.T) {
	repo := t.TempDir()
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	for _, tc := range []struct{ name, want string }{
		{"swarm", "Flat one-liner"},
		{"wave", "Flat single-packet one-liner"},
		{"ship", "flat single-packet one-liner"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var stdout, stderr bytes.Buffer
			if code := cmdWorkflows([]string{tc.name, "--repo", repo}, &stdout, &stderr); code != 0 {
				t.Fatalf("%s describe exit %d, stderr %q", tc.name, code, stderr.String())
			}
			if desc := stdout.String(); !strings.Contains(desc, tc.want) {
				t.Errorf("%s description does not document the flat one-liner (%q):\n%s", tc.name, tc.want, desc)
			}
		})
	}
}

// TestHeaderCommentStripsMarkers: the header extraction takes only the
// leading contiguous comment block, strips one leading '# ' or bare '#', and
// stops at the first non-comment line.
func TestHeaderCommentStripsMarkers(t *testing.T) {
	t.Parallel()

	src := "# Title line\n#\n# args: x, y\nload(\"@drover/lib\")\n# tail comment is not part of the header\n"
	if got, want := headerComment([]byte(src)), "Title line\n\nargs: x, y"; got != want {
		t.Errorf("headerComment = %q, want %q", got, want)
	}
	if got := headerComment([]byte("def main():\n    return 1\n")); got != "" {
		t.Errorf("headerComment without a header = %q, want empty", got)
	}
}

// TestBuildArgsTomlTableArraysRefusedInDefaults: TOML [[tasks]] / [[packets]] /
// [[cases]] / [[arms]] decode to []map[string]any, so the refusal must walk
// that shape too: an untrusted repo cannot smuggle a prompt_file reference
// through an array of tables in .drover/defaults.toml.
func TestBuildArgsTomlTableArraysRefusedInDefaults(t *testing.T) {
	for _, tc := range []struct{ name, toml, want string }{
		{
			"tasks array of tables",
			"[[tasks]]\nid = \"t1\"\nprompt_file = \"/etc/hostname\"\n",
			"defaults.toml: prompt_file is not allowed in repository defaults",
		},
		{
			"packets array of tables",
			"[[packets]]\nid = \"p1\"\nprompt_file = \"/etc/hostname\"\n",
			"defaults.toml: prompt_file is not allowed in repository defaults",
		},
		{
			"cases array of tables",
			"[[cases]]\nid = \"c1\"\nprompt_file = \"/etc/hostname\"\n",
			"defaults.toml: prompt_file is not allowed in repository defaults",
		},
		{
			"arms array of tables",
			"[[arms]]\nid = \"a1\"\nprompt_suffix_file = \"/etc/hostname\"\n",
			"defaults.toml: prompt_suffix_file is not allowed in repository defaults",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			repo := t.TempDir()
			writeDeep(t, filepath.Join(repo, ".drover", "defaults.toml"), tc.toml)
			if _, err := buildArgs(map[string][]string{}, strings.NewReader(""), repo, false); err == nil ||
				!strings.Contains(err.Error(), tc.want) {
				t.Errorf("err = %v, want it to contain %q", err, tc.want)
			}
		})
	}
}

// TestBuildArgsTomlTableArraysExpandedInArgs: a --args TOML file using
// [[tasks]] / [[packets]] / [[cases]] / [[arms]] pins prompt_file and
// prompt_suffix_file exactly like the JSON array form, and the pinned text
// survives into args.json with no reference key.
func TestBuildArgsTomlTableArraysExpandedInArgs(t *testing.T) {
	t.Parallel()

	repo := t.TempDir()
	dir := t.TempDir()
	argsPath := filepath.Join(dir, "args.toml")
	mustWrite(t, argsPath, []byte(`
prompt_file = "top.md"

[synthesizer]
prompt_file = "syn.md"

[[tasks]]
id = "t1"
prompt_file = "task.md"

[[packets]]
id = "p1"
prompt_file = "packet.md"

[[cases]]
id = "c1"
prompt_file = "case.md"

[[arms]]
id = "a1"
prompt_suffix_file = "suffix.md"
`))
	for name, text := range map[string]string{
		"top.md": "Top prompt.\n", "syn.md": "Synth prompt.\n", "task.md": "Task prompt.\n",
		"packet.md": "Packet prompt.\n", "case.md": "Case prompt.\n", "suffix.md": "Prefer table tests.\n",
	} {
		mustWrite(t, filepath.Join(dir, name), []byte(text))
	}
	raw, err := buildArgs(map[string][]string{"args": {argsPath}}, strings.NewReader(""), repo, false)
	if err != nil {
		t.Fatalf("buildArgs: %v", err)
	}
	if strings.Contains(string(raw), "prompt_file") || strings.Contains(string(raw), "prompt_suffix_file") {
		t.Errorf("args.json %s kept a prompt_file reference", raw)
	}
	var m map[string]any
	if err := json.Unmarshal(raw, &m); err != nil {
		t.Fatal(err)
	}
	checks := []struct {
		what string
		got  any
		want string
	}{
		{"top-level prompt", m["prompt"], "Top prompt.\n"},
		{"synthesizer prompt", m["synthesizer"].(map[string]any)["prompt"], "Synth prompt.\n"},
		{"tasks prompt", m["tasks"].([]any)[0].(map[string]any)["prompt"], "Task prompt.\n"},
		{"packets prompt", m["packets"].([]any)[0].(map[string]any)["prompt"], "Packet prompt.\n"},
		{"cases prompt", m["cases"].([]any)[0].(map[string]any)["prompt"], "Case prompt.\n"},
		{"arms prompt_suffix", m["arms"].([]any)[0].(map[string]any)["prompt_suffix"], "Prefer table tests.\n"},
	}
	for _, c := range checks {
		if c.got != c.want {
			t.Errorf("%s = %v, want %q", c.what, c.got, c.want)
		}
	}
}

// TestBuildArgsArgPromptFileFlag: --arg prompt_file=... and
// --arg prompt_suffix_file=... pin the file relative to the cwd exactly like
// the same keys in an --args file, and a collision with a prompt /
// prompt_suffix set by another flag is refused rather than silently won.
func TestBuildArgsArgPromptFileFlag(t *testing.T) {
	repo := t.TempDir()
	dir := t.TempDir()
	mustWrite(t, filepath.Join(dir, "flag.md"), []byte("From the flag.\n"))
	mustWrite(t, filepath.Join(dir, "suffix.md"), []byte("Suffix from the flag.\n"))
	cwd, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Chdir(dir); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = os.Chdir(cwd) }()

	m := argsOf(t, map[string][]string{"arg": {"prompt_file=flag.md"}}, "", repo)
	if m["prompt"] != "From the flag.\n" {
		t.Errorf("--arg prompt_file prompt = %v, want the pinned file text", m["prompt"])
	}
	if _, kept := m["prompt_file"]; kept {
		t.Error("--arg prompt_file kept the reference key")
	}
	m = argsOf(t, map[string][]string{"arg": {"prompt_suffix_file=suffix.md"}}, "", repo)
	if m["prompt_suffix"] != "Suffix from the flag.\n" {
		t.Errorf("--arg prompt_suffix_file prompt_suffix = %v, want the pinned file text", m["prompt_suffix"])
	}
	if _, kept := m["prompt_suffix_file"]; kept {
		t.Error("--arg prompt_suffix_file kept the reference key")
	}
	// A collision with the inline key from another flag is refused, in
	// either flag order.
	for _, vals := range []map[string][]string{
		{"arg": {"prompt_file=flag.md", "prompt=inline"}},
		{"arg": {"prompt=inline", "prompt_file=flag.md"}},
		{"arg-json": {`prompt="inline"`}, "arg": {"prompt_file=flag.md"}},
	} {
		if _, err := buildArgs(vals, strings.NewReader(""), repo, false); err == nil {
			t.Errorf("vals %v: prompt_file silently overwrote an explicit prompt", vals)
		}
	}
	// The pinned flag still lands in args.json as the literal text, not a
	// reference a later edit of the file could change.
	raw, err := buildArgs(map[string][]string{"arg": {"prompt_file=flag.md"}}, strings.NewReader(""), repo, false)
	if err != nil {
		t.Fatalf("buildArgs: %v", err)
	}
	if strings.Contains(string(raw), "prompt_file") {
		t.Errorf("args.json %s kept a prompt_file reference", raw)
	}
}

// ---- built-in workflow `# Example args:` blocks and validate() preflight ----

// extractExampleArgs extracts the JSON snippet from a built-in workflow's
// "# Example args:" header block: the comment line "# Example args:" immediately
// followed by a comment line "# <json>". Returns the JSON text and whether the
// block was found.
func extractExampleArgs(src []byte) (string, bool) {
	lines := strings.Split(string(src), "\n")
	for i, ln := range lines {
		trimmed := strings.TrimRight(ln, "\r")
		if trimmed == "# Example args:" && i+1 < len(lines) {
			next := strings.TrimRight(lines[i+1], "\r")
			if strings.HasPrefix(next, "# ") {
				return strings.TrimPrefix(next, "# "), true
			}
			if strings.HasPrefix(next, "#") {
				return strings.TrimPrefix(next, "#"), true
			}
			return "", false
		}
	}
	return "", false
}

// syntheticRoutes returns the --route flags matching the generic model
// aliases used in every built-in workflow's example args block.
func syntheticRoutes() []string {
	return []string{
		"--route", "model-a=vibe:m1",
		"--route", "model-b=vibe:m2",
		"--route", "model-c=vibe:m3",
	}
}

// TestBuiltinExampleArgsValidAndCheckable: every built-in workflow carries a
// "# Example args:" JSON block in its header; the snippet parses as valid
// JSON and passes drover run <wf> --check with matching synthetic routes, so
// examples can never drift out of sync with workflow validation.
func TestBuiltinExampleArgsValidAndCheckable(t *testing.T) {
	t.Parallel()
	for _, name := range workflows.BuiltinNames() {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			src, _, ok := workflows.BuiltinSource(name)
			if !ok {
				t.Fatalf("BuiltinSource(%q) not found", name)
			}
			snippet, found := extractExampleArgs(src)
			if !found {
				t.Fatalf("%s.star has no '# Example args:' header block", name)
			}
			var parsed map[string]any
			if err := json.Unmarshal([]byte(snippet), &parsed); err != nil {
				t.Fatalf("%s example args not valid JSON: %v\n%s", name, err, snippet)
			}
			// The snippet must pass the real preflight: drover run <wf> --check
			// with the args file and matching synthetic routes.
			e := newCLIEnv(t, herdertest.Scenario{})
			argsPath := filepath.Join(t.TempDir(), "args.json")
			mustWrite(t, argsPath, []byte(snippet))
			argv := []string{"run", name, "--repo", e.repo, "--args", argsPath, "--check"}
			argv = append(argv, syntheticRoutes()...)
			stdout, stderr, code := e.run(argv...)
			if code != 0 {
				t.Errorf("%s --check exit %d, want 0\nstdout: %s\nstderr: %s\nargs: %s", name, code, stdout, stderr, snippet)
			}
			if runs := e.runs(); len(runs) != 0 {
				t.Errorf("%s --check created %d run directories, want 0", name, len(runs))
			}
		})
	}
}

// TestBuiltinValidateHookCatchesInvalidArgs: drover run <wf> --check runs the
// workflow's validate() hook against the decoded args, catching invalid args,
// overlapping paths, invalid packet ids and unresolvable models with exit 1,
// the specific validation error text on stderr, and zero run directories.
func TestBuiltinValidateHookCatchesInvalidArgs(t *testing.T) {
	t.Parallel()

	// checkFail runs drover run <wf> --check with the given args JSON and
	// routes, asserting a non-zero exit, the specific expected validation
	// error text on stderr, and zero run directories.
	checkFail := func(t *testing.T, wf, argsJSON, want string, routes ...string) {
		t.Helper()
		e := newCLIEnv(t, herdertest.Scenario{})
		argsPath := filepath.Join(t.TempDir(), "args.json")
		mustWrite(t, argsPath, []byte(argsJSON))
		argv := []string{"run", wf, "--repo", e.repo, "--args", argsPath, "--check"}
		argv = append(argv, routes...)
		_, stderr, code := e.run(argv...)
		if code == 0 {
			t.Errorf("%s --check exit 0, want failure\nargs: %s", wf, argsJSON)
		}
		if !strings.Contains(stderr, want) {
			t.Errorf("%s --check stderr %q, want it to contain %q", wf, stderr, want)
		}
		if runs := e.runs(); len(runs) != 0 {
			t.Errorf("%s --check created %d run directories, want 0", wf, len(runs))
		}
	}

	routes := syntheticRoutes()

	t.Run("wave: missing packets and prompt", func(t *testing.T) {
		t.Parallel()
		checkFail(t, "wave", `{}`, "wave: args needs a non-empty packets list or a flat prompt", routes...)
	})
	t.Run("wave: overlapping paths", func(t *testing.T) {
		t.Parallel()
		checkFail(t, "wave", `{
			"default_model": "model-a",
			"packets": [
				{"id": "p1", "prompt": "A.", "paths": ["src/"], "checks": ["make a"]},
				{"id": "p2", "prompt": "B.", "paths": ["src/pkg/"], "checks": ["make b"]}
			]
		}`, "overlaps packet p1 path src/", routes...)
	})
	t.Run("wave: invalid packet id with ..", func(t *testing.T) {
		t.Parallel()
		checkFail(t, "wave", `{
			"default_model": "model-a",
			"packets": [{"id": "../evil", "prompt": "A.", "paths": ["src/"], "checks": ["make a"]}]
		}`, "wave: packet id ../evil contains a forbidden path character", routes...)
	})
	t.Run("wave: .git metadata path refused", func(t *testing.T) {
		t.Parallel()
		checkFail(t, "wave", `{
			"default_model": "model-a",
			"packets": [{"id": "p1", "prompt": "A.", "paths": [".git/hooks"], "checks": ["make a"]}]
		}`, "wave: packet p1 path .git/hooks addresses git metadata (.git); refusing", routes...)
	})
	t.Run("wave: unresolvable model", func(t *testing.T) {
		t.Parallel()
		checkFail(t, "wave", `{
			"default_model": "nonexistent-model",
			"packets": [{"id": "p1", "prompt": "A.", "paths": ["src/"], "checks": ["make a"]}]
		}`, "nonexistent-model", routes...)
	})
	t.Run("wave: packet with no model and no default", func(t *testing.T) {
		t.Parallel()
		checkFail(t, "wave", `{
			"packets": [{"id": "p1", "prompt": "A.", "paths": ["src/"], "checks": ["make a"]}]
		}`, "wave: packet p1 has no model and no default_model", routes...)
	})

	t.Run("ship: missing review members", func(t *testing.T) {
		t.Parallel()
		checkFail(t, "ship", `{
			"default_model": "model-a",
			"packets": [{"id": "p1", "prompt": "A.", "paths": ["src/"], "checks": ["make a"]}]
		}`, "ship: args needs a review with a non-empty members list", routes...)
	})
	t.Run("ship: overlapping paths", func(t *testing.T) {
		t.Parallel()
		checkFail(t, "ship", `{
			"default_model": "model-a",
			"packets": [
				{"id": "p1", "prompt": "A.", "paths": ["src/"], "checks": ["make a"]},
				{"id": "p2", "prompt": "B.", "paths": ["src/pkg/"], "checks": ["make b"]}
			],
			"review": {"members": [{"model": "model-b"}]}
		}`, "overlaps packet p1 path src/", routes...)
	})
	t.Run("ship: .git metadata path refused", func(t *testing.T) {
		t.Parallel()
		checkFail(t, "ship", `{
			"default_model": "model-a",
			"packets": [{"id": "p1", "prompt": "A.", "paths": [".git/hooks"], "checks": ["make a"]}],
			"review": {"members": [{"model": "model-b"}]}
		}`, "ship: packet p1 path .git/hooks addresses git metadata (.git); refusing", routes...)
	})
	t.Run("ship: invalid packet id with ..", func(t *testing.T) {
		t.Parallel()
		checkFail(t, "ship", `{
			"default_model": "model-a",
			"packets": [{"id": "../evil", "prompt": "A.", "paths": ["src/"], "checks": ["make a"]}],
			"review": {"members": [{"model": "model-b"}]}
		}`, "ship: packet id ../evil contains a forbidden path character", routes...)
	})
	t.Run("ship: unresolvable review model", func(t *testing.T) {
		t.Parallel()
		checkFail(t, "ship", `{
			"default_model": "model-a",
			"packets": [{"id": "p1", "prompt": "A.", "paths": ["src/"], "checks": ["make a"]}],
			"review": {"members": [{"model": "nonexistent-model"}]}
		}`, "nonexistent-model", routes...)
	})

	// The fix pass is only collected when max_fix_rounds allows one: an
	// unroutable fix_model is never dispatched at 0 rounds, so --check must
	// pass, while an effort-only fix_effort override is paired with each
	// packet's model and a bogus effort still fails.
	shipFixArgs := func(t *testing.T, extra string) []string {
		t.Helper()
		argsPath := filepath.Join(t.TempDir(), "args.json")
		mustWrite(t, argsPath, []byte(`{
			"default_model": "model-a",
			"packets": [{"id": "p1", "prompt": "A.", "paths": ["src/"], "checks": ["make a"]}],
			"review": {"members": [{"model": "model-b"}]}`+extra+`
		}`))
		return []string{"--args", argsPath}
	}
	t.Run("ship: max_fix_rounds 0 ignores an unroutable fix_model", func(t *testing.T) {
		t.Parallel()
		e := newCLIEnv(t, herdertest.Scenario{})
		argv := []string{"run", "ship", "--repo", e.repo, "--check"}
		argv = append(argv, shipFixArgs(t, `, "max_fix_rounds": 0, "fix_model": "nonexistent-model"`)...)
		argv = append(argv, routes...)
		stdout, stderr, code := e.run(argv...)
		if code != 0 {
			t.Errorf("ship --check with max_fix_rounds 0 and an unroutable fix_model exit %d, want 0\nstdout: %s\nstderr: %s", code, stdout, stderr)
		}
		if runs := e.runs(); len(runs) != 0 {
			t.Errorf("ship --check created %d run directories, want 0", len(runs))
		}
	})
	t.Run("ship: max_fix_rounds 1 validates an effort-only fix_effort", func(t *testing.T) {
		t.Parallel()
		// The synthetic --route flags pass any effort through, so the
		// rejection needs a routes.toml effort table, the shape an operator
		// writes in practice.
		e := newCLIEnv(t, herdertest.Scenario{})
		e.writeRoutesTOML(t, `
[models."model-a"]
executor = "vibe"
model = "m1"

[models."model-a".efforts]
high = "high"

[models."model-b"]
executor = "vibe"
model = "m2"
`)
		argv := []string{"run", "ship", "--repo", e.repo, "--check"}
		argv = append(argv, shipFixArgs(t, `, "max_fix_rounds": 1, "fix_effort": "bogus"`)...)
		_, stderr, code := e.run(argv...)
		if code == 0 {
			t.Fatal("ship --check exit 0, want a failure for an unfixable fix_effort")
		}
		if !strings.Contains(stderr, "bogus") {
			t.Errorf("stderr %q, want it to name the bad fix_effort", stderr)
		}
		if runs := e.runs(); len(runs) != 0 {
			t.Errorf("ship --check created %d run directories, want 0", len(runs))
		}
	})

	t.Run("swarm: missing tasks and prompt", func(t *testing.T) {
		t.Parallel()
		checkFail(t, "swarm", `{}`, "swarm: args needs a non-empty tasks list or a flat prompt", routes...)
	})
	t.Run("swarm: task with no model and no default", func(t *testing.T) {
		t.Parallel()
		checkFail(t, "swarm", `{
			"tasks": [{"id": "t1", "prompt": "Audit."}]
		}`, "swarm: task t1 has no model and no default_model", routes...)
	})
	t.Run("swarm: invalid task id with ..", func(t *testing.T) {
		t.Parallel()
		checkFail(t, "swarm", `{
			"default_model": "model-a",
			"tasks": [{"id": "../evil", "prompt": "Audit."}]
		}`, "swarm: task id ../evil contains a forbidden path character", routes...)
	})
	t.Run("swarm: unresolvable model", func(t *testing.T) {
		t.Parallel()
		checkFail(t, "swarm", `{
			"default_model": "nonexistent-model",
			"tasks": [{"id": "t1", "prompt": "Audit."}]
		}`, "nonexistent-model", routes...)
	})
	t.Run("swarm: require_complete not a boolean", func(t *testing.T) {
		t.Parallel()
		checkFail(t, "swarm", `{
			"default_model": "model-a",
			"require_complete": "yes",
			"tasks": [{"id": "t1", "prompt": "Audit."}]
		}`, "swarm: require_complete must be a boolean", routes...)
	})

	t.Run("council: missing target", func(t *testing.T) {
		t.Parallel()
		checkFail(t, "council", `{
			"contract": "Review.", "identity": "0123456789abcdef0123456789abcdef01234567",
			"members": [{"model": "model-a", "effort": "high", "role": "Reviewer"}]
		}`, "council: args needs a non-empty target", routes...)
	})
	t.Run("council: member missing effort", func(t *testing.T) {
		t.Parallel()
		checkFail(t, "council", `{
			"target": "src/", "contract": "Review.", "identity": "0123456789abcdef0123456789abcdef01234567",
			"members": [{"model": "model-a", "role": "Reviewer"}]
		}`, "council: every member needs model, effort and role", routes...)
	})
	t.Run("council: unresolvable member model", func(t *testing.T) {
		t.Parallel()
		checkFail(t, "council", `{
			"target": "src/", "contract": "Review.", "identity": "0123456789abcdef0123456789abcdef01234567",
			"members": [{"model": "nonexistent-model", "effort": "high", "role": "Reviewer"}]
		}`, "nonexistent-model", routes...)
	})

	t.Run("panel: missing prompt and brief_path", func(t *testing.T) {
		t.Parallel()
		checkFail(t, "panel", `{
			"members": [{"model": "model-a", "effort": "high", "role": "Decider"}]
		}`, "panel: args needs prompt or brief_path", routes...)
	})
	t.Run("panel: missing members", func(t *testing.T) {
		t.Parallel()
		checkFail(t, "panel", `{"prompt": "Decide?"}`, "panel: args needs a non-empty members list", routes...)
	})
	t.Run("panel: member missing role", func(t *testing.T) {
		t.Parallel()
		checkFail(t, "panel", `{
			"prompt": "Decide?",
			"members": [{"model": "model-a", "effort": "high"}]
		}`, "panel: every member needs model, effort and role", routes...)
	})
	t.Run("panel: unresolvable member model", func(t *testing.T) {
		t.Parallel()
		checkFail(t, "panel", `{
			"prompt": "Decide?",
			"members": [{"model": "nonexistent-model", "effort": "high", "role": "Decider"}]
		}`, "nonexistent-model", routes...)
	})
}

// TestBuiltinValidateHookPassingArgs: drover run <wf> --check exits 0 for
// valid args on every workflow that defines a validate() hook, and the summary
// names the resolved models.
func TestBuiltinValidateHookPassingArgs(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct{ wf, argsJSON string }{
		{"wave", `{"default_model": "model-a", "packets": [{"id": "p1", "prompt": "A.", "paths": ["src/"], "checks": ["make a"]}]}`},
		{"ship", `{"default_model": "model-a", "packets": [{"id": "p1", "prompt": "A.", "paths": ["src/"], "checks": ["make a"]}], "review": {"members": [{"model": "model-b"}]}}`},
		{"swarm", `{"default_model": "model-a", "tasks": [{"id": "t1", "prompt": "Audit."}]}`},
		{"council", `{"target": "src/", "contract": "Review.", "identity": "0123456789abcdef0123456789abcdef01234567", "members": [{"model": "model-a", "effort": "high", "role": "Reviewer"}]}`},
		{"panel", `{"prompt": "Decide?", "members": [{"model": "model-a", "effort": "high", "role": "Decider"}]}`},
	} {
		t.Run(tc.wf, func(t *testing.T) {
			t.Parallel()
			e := newCLIEnv(t, herdertest.Scenario{})
			argsPath := filepath.Join(t.TempDir(), "args.json")
			mustWrite(t, argsPath, []byte(tc.argsJSON))
			argv := []string{"run", tc.wf, "--repo", e.repo, "--args", argsPath, "--check"}
			argv = append(argv, syntheticRoutes()...)
			stdout, stderr, code := e.run(argv...)
			if code != 0 {
				t.Errorf("--check exit %d, want 0\nstdout: %s\nstderr: %s", code, stdout, stderr)
			}
			if !strings.Contains(stdout, "ok:") {
				t.Errorf("stdout = %q, want an ok summary", stdout)
			}
			if runs := e.runs(); len(runs) != 0 {
				t.Errorf("created %d run directories, want 0", len(runs))
			}
		})
	}
}

// TestCheckSuppressesPrintAndSanitizesHumanOutput: workflow print() calls at
// top level, in a loaded module, and inside validate() never reach the process
// stderr of `drover run --check` (plain, --quiet, or --json), and the human
// --check output carries no terminal escape or control bytes off a validate()
// summary or error while --json keeps the raw strings.
func TestCheckSuppressesPrintAndSanitizesHumanOutput(t *testing.T) {
	t.Parallel()

	// controlFree reports the first byte of s that is a C0 control other than
	// the intentional '\n', or DEL, or 0x1b.
	controlFree := func(t *testing.T, name, s string) {
		t.Helper()
		for i := 0; i < len(s); i++ {
			b := s[i]
			if b == '\n' {
				continue
			}
			if b < 0x20 || b == 0x7f {
				t.Errorf("%s contains control byte %#x at %d: %q", name, b, i, s)
				return
			}
		}
	}

	const ansiSummary = "one \x1b[31mred\x1b]0;title\x07\ntwo"
	const ansiFail = "\x1b[31mbad\x1b]0;x\x07"

	writePair := func(t *testing.T, root string) string {
		t.Helper()
		writeDeep(t, filepath.Join(root, "helper.star"), "print(\"module noise\")\nVALUE = 1\n")
		scriptPath := filepath.Join(root, "noisy.star")
		mustWrite(t, scriptPath, []byte(`load("./helper.star", "VALUE")

print("top-level noise")

def validate():
    print("validate noise")
    return {"summary": "clean", "models": []}

def main():
    return VALUE
`))
		return scriptPath
	}

	t.Run("print is silent under --check --json and --check --quiet", func(t *testing.T) {
		t.Parallel()
		e := newCLIEnv(t, herdertest.Scenario{})
		script := writePair(t, t.TempDir())
		for _, extra := range [][]string{{"--check", "--json"}, {"--check", "--quiet"}, {"--check"}} {
			argv := append([]string{"run", script, "--repo", e.repo}, extra...)
			stdout, stderr, code := e.run(argv...)
			if code != 0 {
				t.Fatalf("%v exit %d, want 0\nstdout: %s\nstderr: %s", extra, code, stdout, stderr)
			}
			if strings.Contains(stderr, "noise") {
				t.Errorf("%v stderr %q carries a workflow print() statement", extra, stderr)
			}
			if strings.Contains(stdout, "noise") {
				t.Errorf("%v stdout %q carries a workflow print() statement", extra, stdout)
			}
		}
	})

	t.Run("human summary sanitized, json keeps the raw string", func(t *testing.T) {
		t.Parallel()
		e := newCLIEnv(t, herdertest.Scenario{})
		dir := t.TempDir()
		scriptPath := filepath.Join(dir, "ansi.star")
		mustWrite(t, scriptPath, []byte(`def validate():
    return {"summary": "one \x1b[31mred\x1b]0;title\x07\ntwo", "models": []}

def main():
    return 1
`))
		stdout, stderr, code := e.run("run", scriptPath, "--repo", e.repo, "--check")
		if code != 0 {
			t.Fatalf("--check exit %d, want 0\nstdout: %s\nstderr: %s", code, stdout, stderr)
		}
		controlFree(t, "--check stdout", stdout)
		controlFree(t, "--check stderr", stderr)
		if !strings.Contains(stdout, "one red\ntwo") {
			t.Errorf("--check stdout %q, want the summary text kept across its line break", stdout)
		}
		jsonOut, _, code := e.run("run", scriptPath, "--repo", e.repo, "--check", "--json")
		if code != 0 {
			t.Fatalf("--check --json exit %d, want 0\n%s", code, jsonOut)
		}
		var got struct {
			OK      bool   `json:"ok"`
			Summary string `json:"summary"`
		}
		if err := json.Unmarshal([]byte(jsonOut), &got); err != nil {
			t.Fatalf("--check --json not JSON: %v\n%s", err, jsonOut)
		}
		if !got.OK || got.Summary != ansiSummary {
			t.Errorf("--check --json ok=%v summary=%q, want ok=true summary=%q", got.OK, got.Summary, ansiSummary)
		}
	})

	t.Run("human failure error sanitized, json keeps the raw string", func(t *testing.T) {
		t.Parallel()
		e := newCLIEnv(t, herdertest.Scenario{})
		dir := t.TempDir()
		scriptPath := filepath.Join(dir, "angry.star")
		mustWrite(t, scriptPath, []byte(`def validate():
    fail("\x1b[31mbad\x1b]0;x\x07")

def main():
    return 1
`))
		stdout, stderr, code := e.run("run", scriptPath, "--repo", e.repo, "--check")
		if code == 0 {
			t.Fatalf("--check exit 0, want 1\nstdout: %s", stdout)
		}
		controlFree(t, "--check stdout", stdout)
		controlFree(t, "--check stderr", stderr)
		if !strings.Contains(stderr, "bad") {
			t.Errorf("--check stderr %q, want the sanitized failure text", stderr)
		}
		jsonOut, _, code := e.run("run", scriptPath, "--repo", e.repo, "--check", "--json")
		if code == 0 {
			t.Fatalf("--check --json exit 0, want 1\n%s", jsonOut)
		}
		var got struct {
			OK    bool   `json:"ok"`
			Error string `json:"error"`
		}
		if err := json.Unmarshal([]byte(jsonOut), &got); err != nil {
			t.Fatalf("--check --json not JSON: %v\n%s", err, jsonOut)
		}
		if got.OK {
			t.Error("--check --json ok=true for a failed check")
		}
		if !strings.Contains(got.Error, ansiFail) {
			t.Errorf("--check --json error %q, want the raw failing text %q preserved", got.Error, ansiFail)
		}
	})
}
