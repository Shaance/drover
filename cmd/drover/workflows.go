package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"unicode/utf8"

	"github.com/BurntSushi/toml"
	"github.com/Shaance/drover/internal/engine"
	"github.com/Shaance/drover/workflows"
)

// wfDir is one override directory; slices run in increasing precedence
// (repo wins over user, user over built-in).
type wfDir struct{ label, dir string }

// workflowDirs returns the override directories in increasing precedence
// (repo wins over user, user over built-in): $XDG_CONFIG_HOME, else
// $HOME/.config — the convention routeSources uses for routes.toml, not
// os.UserConfigDir, which ignores XDG_CONFIG_HOME on Darwin — then the repo.
func workflowDirs(repo string) []wfDir {
	d := os.Getenv("XDG_CONFIG_HOME")
	if d == "" {
		if home, err := os.UserHomeDir(); err == nil {
			d = filepath.Join(home, ".config")
		}
	}
	var dirs []wfDir
	if d != "" {
		dirs = append(dirs, wfDir{"user", filepath.Join(d, "drover", "workflows")})
	}
	return append(dirs, wfDir{"repo", filepath.Join(repo, ".drover", "workflows")})
}

// resolveWorkflow resolves a run's script argument to its source bytes, the
// script name meta.json records, and a source label ("file", "repo:<path>",
// "user:<path>" or "builtin"). A slash or .star suffix is an explicit path,
// read strictly from the filesystem, never a built-in fallback on a typo; a
// bare name resolves repo, then user override, then built-ins, with a
// stderr notice for any override.
func resolveWorkflow(repo, scriptArg string, stderr io.Writer) (src []byte, scriptName, sourceLabel string, err error) {
	if strings.ContainsRune(scriptArg, '/') || strings.ContainsRune(scriptArg, os.PathSeparator) || strings.HasSuffix(scriptArg, ".star") {
		data, err := os.ReadFile(scriptArg)
		if err != nil {
			return nil, "", "", fmt.Errorf("reading script %s: %w", scriptArg, err)
		}
		return data, filepath.Base(scriptArg), "file", nil
	}
	if scriptArg == "" || scriptArg == ".." || strings.ContainsRune(scriptArg, '\\') {
		return nil, "", "", fmt.Errorf("bad workflow name %q", scriptArg)
	}
	dirs := workflowDirs(repo)
	for i := len(dirs) - 1; i >= 0; i-- {
		path := filepath.Join(dirs[i].dir, scriptArg+".star")
		data, err := os.ReadFile(path)
		if err == nil {
			fmt.Fprintf(stderr, "drover: using workflow override %s\n", path)
			return data, scriptArg + ".star", dirs[i].label + ":" + path, nil
		}
		if !os.IsNotExist(err) {
			return nil, "", "", fmt.Errorf("reading workflow override %s: %w", path, err)
		}
	}
	if data, filename, ok := workflows.BuiltinSource(scriptArg); ok {
		return data, filename, "builtin", nil
	}
	return nil, "", "", fmt.Errorf("unknown workflow %q; built-ins: %s", scriptArg, strings.Join(workflows.BuiltinNames(), ", "))
}

// moduleLookup returns an engine.ModuleLookup backed by the embedded
// workflows.ModuleSource, so load("@drover/<name>") resolves strictly from
// embedded built-ins and the shared library (workflows/lib/) — never from
// repo or user override directories, which can never hijack a @drover/
// specifier. run.go wires this into engine.Config.ModuleLookup so built-in
// workflows that load("@drover/lib", ...) work immediately; the same lookup
// feeds ResolveModules for metaVersion = 3 module snapshotting.
func moduleLookup() engine.ModuleLookup {
	return func(name string) ([]byte, string, bool) {
		return workflows.ModuleSource(name)
	}
}

// decodeArgsInto decodes one JSON or TOML args document into dst's keys. The
// format is strict by extension; anything else (including --args -) sniffs
// the first non-whitespace byte ('{' = JSON, else TOML). Non-objects refuse.
func decodeArgsInto(data []byte, name string, dst map[string]any) error {
	var v any
	jsonFormat := strings.HasSuffix(name, ".json")
	if !jsonFormat && !strings.HasSuffix(name, ".toml") {
		trimmed := bytes.TrimLeft(data, " \t\r\n")
		jsonFormat = len(trimmed) > 0 && trimmed[0] == '{'
	}
	if jsonFormat {
		if err := json.Unmarshal(data, &v); err != nil {
			return err
		}
	} else if _, err := toml.Decode(string(data), &v); err != nil {
		return err
	}
	m, ok := v.(map[string]any)
	if !ok {
		return fmt.Errorf("top-level value must be an object")
	}
	for k, val := range m {
		dst[k] = val
	}
	return nil
}

// readArgsSource reads one --args value: stdin for -, else the file.
func readArgsSource(f string, stdin io.Reader) ([]byte, error) {
	if f == "-" {
		return io.ReadAll(stdin)
	}
	return os.ReadFile(f)
}

// maxPromptFileBytes bounds one pinned prompt_file, so a pinned args.json
// stays a reviewable size instead of absorbing an arbitrary file.
const maxPromptFileBytes = 4 << 20

// refusePromptFileKeys fails closed on any prompt_file reference inside
// repository defaults: an untrusted repository must never be able to read
// local files into a run's arguments.
func refusePromptFileKeys(v any) error {
	switch t := v.(type) {
	case map[string]any:
		for _, k := range []string{"prompt_file", "prompt_suffix_file"} {
			if _, ok := t[k]; ok {
				return fmt.Errorf("defaults.toml: %s is not allowed in repository defaults", k)
			}
		}
		for _, child := range t {
			if err := refusePromptFileKeys(child); err != nil {
				return err
			}
		}
	case []any:
		for _, child := range t {
			if err := refusePromptFileKeys(child); err != nil {
				return err
			}
		}
	case []map[string]any:
		// TOML [[tasks]] / [[packets]] / [[cases]] / [[arms]] decode to
		// []map[string]any, which a []any-only walk would skip entirely.
		for _, child := range t {
			if err := refusePromptFileKeys(child); err != nil {
				return err
			}
		}
	}
	return nil
}

// expandPromptFiles pins every prompt_file / prompt_suffix_file reference in
// one user-supplied args layer into its literal prompt / prompt_suffix value
// and deletes the reference, so the stored args.json is self-contained: a
// later edit of the source file cannot change what a resume replays.
func expandPromptFiles(doc map[string]any, baseDir, label string) error {
	if err := pinPromptFile(doc, "prompt", baseDir, label); err != nil {
		return err
	}
	if err := pinPromptFile(doc, "prompt_suffix", baseDir, label); err != nil {
		return err
	}
	if syn, ok := doc["synthesizer"].(map[string]any); ok {
		if err := pinPromptFile(syn, "prompt", baseDir, label+".synthesizer"); err != nil {
			return err
		}
	}
	for _, list := range []string{"tasks", "packets", "cases"} {
		if err := pinPromptFileItems(doc[list], "prompt", list, baseDir, label); err != nil {
			return err
		}
	}
	return pinPromptFileItems(doc["arms"], "prompt_suffix", "arms", baseDir, label)
}

// pinPromptFileItems expands <field>_file on each object of a list field.
// Both list shapes the two args decoders produce are walked: JSON's []any and
// TOML's []map[string]any, so a [[tasks]] table pins exactly like a JSON
// array of objects.
func pinPromptFileItems(raw any, field, list, baseDir, label string) error {
	for i, it := range promptFileObjects(raw) {
		if err := pinPromptFile(it, field, baseDir, fmt.Sprintf("%s: %s[%d]", label, list, i)); err != nil {
			return err
		}
	}
	return nil
}

// promptFileObjects returns the object elements of a decoded list, in order,
// skipping non-objects and handling both []any (JSON) and []map[string]any
// (TOML array of tables).
func promptFileObjects(raw any) []map[string]any {
	switch items := raw.(type) {
	case []any:
		out := make([]map[string]any, 0, len(items))
		for _, it := range items {
			if obj, ok := it.(map[string]any); ok {
				out = append(out, obj)
			}
		}
		return out
	case []map[string]any:
		return items
	}
	return nil
}

// pinPromptFile expands one object's <field>_file key into <field>. Both keys
// on the same object are refused: the pinned text would silently win over an
// explicit inline field, or the reverse.
func pinPromptFile(obj map[string]any, field, baseDir, where string) error {
	refKey := field + "_file"
	raw, ok := obj[refKey]
	if !ok {
		return nil
	}
	if _, both := obj[field]; both {
		return fmt.Errorf("%s: %s and %s are mutually exclusive", where, field, refKey)
	}
	ref, ok := raw.(string)
	if !ok || strings.TrimSpace(ref) == "" {
		return fmt.Errorf("%s: %s must be a non-empty file path", where, refKey)
	}
	path := ref
	if !filepath.IsAbs(path) && baseDir != "" {
		path = filepath.Join(baseDir, path)
	}
	text, err := readPromptFile(path)
	if err != nil {
		return fmt.Errorf("%s: %s %q: %w", where, refKey, ref, err)
	}
	obj[field] = text
	delete(obj, refKey)
	return nil
}

// readPromptFile reads one pinned prompt file: a regular file of at most
// maxPromptFileBytes holding non-blank valid UTF-8. The path is stated before
// it is opened so a FIFO or device is refused without blocking on it, and the
// opened descriptor is re-checked so a swap between the two is caught.
func readPromptFile(path string) (string, error) {
	fi, err := os.Stat(path)
	if err != nil {
		return "", err
	}
	if !fi.Mode().IsRegular() {
		return "", fmt.Errorf("not a regular file")
	}
	if fi.Size() > maxPromptFileBytes {
		return "", fmt.Errorf("%d bytes exceeds the %d byte limit", fi.Size(), maxPromptFileBytes)
	}
	f, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer f.Close()
	ofi, err := f.Stat()
	if err != nil {
		return "", err
	}
	if !ofi.Mode().IsRegular() {
		return "", fmt.Errorf("not a regular file")
	}
	data, err := io.ReadAll(io.LimitReader(f, maxPromptFileBytes+1))
	if err != nil {
		return "", err
	}
	if len(data) > maxPromptFileBytes {
		return "", fmt.Errorf("exceeds the %d byte limit", maxPromptFileBytes)
	}
	if !utf8.Valid(data) {
		return "", fmt.Errorf("not valid UTF-8")
	}
	if strings.TrimSpace(string(data)) == "" {
		return "", fmt.Errorf("empty prompt text")
	}
	return string(data), nil
}

// buildArgs merges the argument layers into the canonical args.json bytes,
// lowest precedence first: <repo>/.drover/defaults.toml when it exists, then
// --args (JSON or TOML file, or - for stdin), then repeatable --arg k=v
// (literal string, never coerced) and --arg-json k=<json>. Duplicate flag
// keys are refused, so explicit flags never lose to a default.
//
// prompt_file references in the user-supplied layers are pinned here: their
// file bytes land in args.json as literal prompt text, so a resume replays
// exactly what the run was given. Only those layers are expanded —
// repository defaults carrying a prompt_file reference are refused outright.
func buildArgs(vals map[string][]string, stdin io.Reader, repo string) (json.RawMessage, error) {
	merged := map[string]any{}
	if data, err := os.ReadFile(filepath.Join(repo, ".drover", "defaults.toml")); err == nil {
		if err := decodeArgsInto(data, "defaults.toml", merged); err != nil {
			return nil, fmt.Errorf("defaults.toml: %w", err)
		}
		if err := refusePromptFileKeys(merged); err != nil {
			return nil, err
		}
	} else if !os.IsNotExist(err) {
		return nil, fmt.Errorf("reading defaults.toml: %w", err)
	}
	if argsVals := vals["args"]; len(argsVals) > 0 {
		f := argsVals[0]
		data, err := readArgsSource(f, stdin)
		if err != nil {
			return nil, fmt.Errorf("reading --args: %w", err)
		}
		layer := map[string]any{}
		if err := decodeArgsInto(data, f, layer); err != nil {
			return nil, fmt.Errorf("--args %s: %w", f, err)
		}
		// Relative prompt_file references resolve against the args file's own
		// directory; --args - has none, so they resolve against the cwd.
		baseDir := ""
		if f != "-" {
			baseDir = filepath.Dir(f)
		}
		if err := expandPromptFiles(layer, baseDir, "--args "+f); err != nil {
			return nil, err
		}
		for k, v := range layer {
			merged[k] = v
		}
	}
	seen := map[string]bool{}
	for _, flag := range []string{"arg", "arg-json"} {
		for _, kv := range vals[flag] {
			k, v, ok := strings.Cut(kv, "=")
			if !ok || k == "" {
				return nil, fmt.Errorf("--%s wants k=value, got %q", flag, kv)
			}
			if seen[k] {
				return nil, fmt.Errorf("duplicate arg key %q", k)
			}
			seen[k] = true
			if flag == "arg" {
				// A prompt_file / prompt_suffix_file flag is pinned like the
				// same key in an --args file: the file's bytes land under
				// prompt / prompt_suffix and the reference key is dropped,
				// relative to the cwd. A collision with a prompt /
				// prompt_suffix set by another flag is refused.
				if k == "prompt_file" || k == "prompt_suffix_file" {
					wrapper := map[string]any{k: v}
					if err := expandPromptFiles(wrapper, "", "--arg "+k); err != nil {
						return nil, err
					}
					for wk, wv := range wrapper {
						if wk != k && seen[wk] {
							return nil, fmt.Errorf("--arg %s: %s is already set by another flag", k, wk)
						}
						seen[wk] = true
						merged[wk] = wv
					}
					continue
				}
				merged[k] = v
				continue
			}
			var j any
			if err := json.Unmarshal([]byte(v), &j); err != nil {
				return nil, fmt.Errorf("--arg-json %s: %w", k, err)
			}
			// The value is expanded in a wrapper doc under its own key, so a
			// --arg-json prompt_file, synthesizer, tasks[] or arms[] reference
			// resolves exactly as the same shape in an --args file would. A
			// prompt_file flag lands under prompt, which must not silently
			// overwrite an explicit prompt flag.
			wrapper := map[string]any{k: j}
			if err := expandPromptFiles(wrapper, "", "--arg-json "+k); err != nil {
				return nil, err
			}
			for wk, wv := range wrapper {
				if wk != k && seen[wk] {
					return nil, fmt.Errorf("--arg-json %s: %s is already set by another flag", k, wk)
				}
				seen[wk] = true
				merged[wk] = wv
			}
		}
	}
	out, err := json.Marshal(merged)
	if err != nil {
		return nil, fmt.Errorf("encoding args: %w", err)
	}
	return json.RawMessage(out), nil
}

// cmdWorkflows lists every workflow name with its active source, or describes
// one named workflow's header contract when a name is given.
func cmdWorkflows(args []string, stdout, stderr io.Writer) int {
	var cli workflowsCLI
	if code := parseCommandArgs("workflows", args, &cli, stdout, stderr); code >= 0 {
		return code
	}
	repo := cli.Repo
	if repo == "" {
		var err error
		if repo, err = os.Getwd(); err != nil {
			return fail(stderr, 2, "cwd: %v", err)
		}
	}
	if cli.Name != nil && *cli.Name != "" {
		return describeWorkflow(repo, *cli.Name, cli.JSON, stdout, stderr)
	}
	type row struct {
		Name   string `json:"name"`
		Source string `json:"source"`
		Path   string `json:"path,omitempty"`
	}
	byName := map[string]row{}
	for _, name := range workflows.BuiltinNames() {
		byName[name] = row{Name: name, Source: "builtin"}
	}
	for _, d := range workflowDirs(repo) {
		entries, err := os.ReadDir(d.dir)
		if err != nil {
			continue
		}
		for _, e := range entries {
			if e.IsDir() {
				continue
			}
			if name := strings.TrimSuffix(e.Name(), ".star"); name != e.Name() && name != "" {
				byName[name] = row{Name: name, Source: d.label, Path: filepath.Join(d.dir, e.Name())}
			}
		}
	}
	rows := slices.SortedFunc(maps.Values(byName), func(a, b row) int { return strings.Compare(a.Name, b.Name) })
	if cli.JSON {
		out, _ := json.Marshal(rows) // string-only rows cannot fail to marshal
		fmt.Fprintln(stdout, string(out))
		return 0
	}
	for _, r := range rows {
		fmt.Fprintf(stdout, "%s\t%s\t%s\n", r.Name, r.Source, r.Path)
	}
	return 0
}

// describeWorkflow resolves one workflow by name (repo override, then user
// override, then built-in — the exact lookup drover run uses) and prints its
// leading header contract comment. An unknown name exits 2.
func describeWorkflow(repo, name string, jsonOut bool, stdout, stderr io.Writer) int {
	src, scriptName, sourceLabel, err := resolveWorkflow(repo, name, stderr)
	if err != nil {
		return fail(stderr, 2, "%v", err)
	}
	desc := headerComment(src)
	if jsonOut {
		out := struct {
			Name        string `json:"name"`
			Source      string `json:"source"`
			Description string `json:"description"`
		}{workflowDisplayName(scriptName), sourceLabel, desc}
		data, err := json.Marshal(out)
		if err != nil {
			return fail(stderr, 1, "%v", err)
		}
		fmt.Fprintln(stdout, string(data))
		return 0
	}
	if desc == "" {
		fmt.Fprintf(stdout, "%s: no header description (%s)\n", workflowDisplayName(scriptName), sourceLabel)
		return 0
	}
	fmt.Fprintln(stdout, desc)
	return 0
}

// headerComment extracts the leading contiguous '#' comment block at the top
// of a .star script, with each line's leading '# ' (or bare '#') stripped.
func headerComment(src []byte) string {
	var lines []string
	for _, raw := range strings.Split(string(src), "\n") {
		line := strings.TrimRight(raw, "\r")
		if !strings.HasPrefix(line, "#") {
			break
		}
		lines = append(lines, strings.TrimPrefix(strings.TrimPrefix(line, "#"), " "))
	}
	return strings.TrimRight(strings.Join(lines, "\n"), "\n")
}
