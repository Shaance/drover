// Command drover runs Starlark workflow scripts against Vibe, Codex and
// Claude through herder, with a crash-safe journal for resume.
package main

import (
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"

	"github.com/Shaance/drover/internal/checkout"
	"github.com/Shaance/drover/internal/routes"
)

func main() { os.Exit(run(os.Args[1:], os.Stdin, os.Stdout, os.Stderr)) }

func run(args []string, stdin io.Reader, stdout, stderr io.Writer) int {
	if len(args) == 0 {
		usage(stderr)
		return 2
	}
	switch args[0] {
	case "-h", "--help":
		usage(stdout)
		return 0
	case "run":
		return cmdRun(args[1:], stdin, stdout, stderr)
	case "workflows":
		return cmdWorkflows(args[1:], stdout, stderr)
	case "resume":
		return cmdResume(args[1:], stdout, stderr)
	case "status":
		return cmdStatus(args[1:], stdout, stderr)
	case "ls":
		return cmdLS(args[1:], stdout, stderr)
	case "result":
		return cmdResult(args[1:], stdout, stderr)
	case "logs":
		return cmdLogs(args[1:], stdout, stderr)
	case "land":
		return cmdLand(args[1:], stdout, stderr)
	default:
		fmt.Fprintf(stderr, "drover: unknown command %q\n", args[0])
		usage(stderr)
		return 2
	}
}

// helpRequested reports whether args ask for usage: -h or --help anywhere
// except as another flag's value (`--route --help` passes --help to --route,
// it does not ask for help). Each subcommand checks this before flag parsing,
// so --help wins over every other error and exits 0 with the usage on stdout.
// valueFlags names the flags that consume the next argument.
func helpRequested(args []string, valueFlags []string) bool {
	takes := make(map[string]bool, len(valueFlags))
	for _, f := range valueFlags {
		takes[f] = true
	}
	for i := 0; i < len(args); i++ {
		a := args[i]
		if a == "-h" || a == "--help" {
			return true
		}
		if name, _, hasValue := strings.Cut(strings.TrimPrefix(a, "--"), "="); strings.HasPrefix(a, "--") && !hasValue && takes[name] {
			i++ // the next argument is this flag's value, not a help request
		}
	}
	return false
}

func usage(w io.Writer) {
	fmt.Fprint(w, `usage:
  drover run <script|name> [--args <file>|--args -] [--arg k=v] [--arg-json k=<json>]
      [--repo <dir>] [--route <model>=<executor>:<model>]...
      [--max-calls N] [--max-tokens N] [--max-usd F] [--cap N] [--deadline <duration>]
      [--verify-cap N] [--verify-deadline <duration>]
  drover workflows [--repo <dir>] [--json]
  drover ls [--running] [--repo <dir>] [--limit N | --all] [--json]
  drover resume <run> [--route ...]... [--max-calls N]
  drover status [run] [--watch] [--all] [--json] [--interval <duration>] [-v]
  drover result [run]
  drover logs [run] --call <id-or-label> [--tail N | --report | --diff]
  drover land <run> [--packet <id>]... [--commit | --squash] [--into <branch>]
      [--create-branch] [--verify | --no-verify] [--clean] [--dry-run]
      [--allow-drift] [--json]
  drover -h | --help | <command> --help

notes:
  <script|name> is a .star path, or a bare built-in name (council, debate,
      panel, race, ship, swarm, wave) resolved against <repo>/.drover/workflows,
      then ~/.config/drover/workflows, then the embedded built-ins.
  --args reads a JSON or TOML object (by extension, or sniffed for stdin/-);
      --arg k=v sets a literal string, --arg-json k=<json> a typed value; both
      override --args, which overrides <repo>/.drover/defaults.toml when present.
  --max-calls N caps dispatches across resumes (default 200; 0 means unlimited).
  --max-tokens N stops new dispatches once N tokens are spent (0: unlimited);
      fails closed when a settle reports no token usage.
  --max-usd F stops new dispatches once $F is spent (0: unlimited); fails
      closed when a settle reports no cost.
  --cap N runs at most N calls at once (1..16, default 4); further calls wait queued.
  --verify-cap N runs at most N herder verify processes at once (default 1).
  --verify-deadline <duration> bounds each herder verify (default 10m).
  Ctrl-C pauses the run (workers keep running); a second Ctrl-C exits at once.
  drover status <run> --watch follows a live run; --json prints a machine-readable snapshot.
`)
}

func usageRun(w io.Writer) {
	fmt.Fprint(w, `usage:
  drover run <script|name> [--args <file>|--args -] [--arg k=v] [--arg-json k=<json>]
      [--repo <dir>] [--route <model>=<executor>:<model>]...
      [--max-calls N] [--max-tokens N] [--max-usd F] [--cap N] [--deadline <duration>]
      [--verify-cap N] [--verify-deadline <duration>]

notes:
  <script|name> is a .star path (read strictly from the filesystem), or a bare
      built-in name resolved against <repo>/.drover/workflows/<name>.star, then
      ~/.config/drover/workflows/<name>.star, then the embedded built-ins; an
      override prints a notice to stderr. drover workflows lists them all.
  --args reads a JSON or TOML object: .json/.toml extensions parse strictly,
      --args - (or any other extension) sniffs the first non-whitespace byte
      ('{' means JSON, else TOML). A non-object top level is refused.
  --arg k=v sets the literal string v (never coerced); --arg-json k=<json>
      parses v as JSON. Both repeat, reject duplicate keys, and override --args,
      which overrides <repo>/.drover/defaults.toml when that file exists.
  --max-calls N caps dispatches across resumes (default 200; 0 means unlimited).
  --max-tokens N stops new dispatches once N tokens are spent across resumes
      (0: unlimited); fails closed when a settle reports no token usage.
  --max-usd F stops new dispatches once $F is spent across resumes (0: unlimited);
      fails closed when a settle reports no cost. Both budgets are recorded in
      meta.json and replayed on resume.
  --cap N runs at most N calls at once (1..16, default 4); further calls wait queued.
  --deadline <duration> bounds each call (default 30m).
  --verify-cap N runs at most N herder verify processes at once (default 1).
  --verify-deadline <duration> bounds each herder verify (default 10m); a timeout
      settles the call verify_failed, which is terminal and not retried on resume.
  Ctrl-C pauses the run (workers keep running); a second Ctrl-C exits at once.
  drover status <run> --watch follows the run live; --json prints a snapshot.
`)
}

func usageResume(w io.Writer) {
	fmt.Fprint(w, `usage:
  drover resume <run> [--route ...]... [--max-calls N] [--max-tokens N] [--max-usd F]

notes:
  --max-calls N caps dispatches across resumes (default: the run's recorded value; 0 means unlimited).
  --max-tokens N and --max-usd F override the run's recorded budgets (default: the recorded values;
      0 means unlimited); the override persists in meta.json.
  Resume replays settled calls and re-attaches open attempts; failed calls retry once.
  Ctrl-C pauses the run (workers keep running); a second Ctrl-C exits at once.
`)
}

func usageStatus(w io.Writer) {
	fmt.Fprint(w, `usage:
  drover status [run] [--watch] [--all] [--json] [--interval <duration>] [-v|--verbose]

notes:
  Prints the run's status, phases and per-call state, read-only. [run] may be
  omitted when exactly one run is live (in this repo, else globally, shown in
  the header); with none live, a plain status lists the most recent runs.
  --watch (-w) repaints every --interval (default 2s) until the run finishes or Ctrl-C.
  --all expands completed phases that --watch folds to one line.
  --json prints one self-describing snapshot (NDJSON, one per tick, with --watch).
  On a TTY the compact human view renders; -v/--verbose keeps the full legacy
  output (routes, paths, request IDs).
`)
}

// parseFlags parses interspersed --flag value and --flag=value pairs and
// positionals. valueFlags names the flags taking a value; repeatable names
// those that may repeat; boolFlags names the flags that take no value
// (--flag means true, --flag=true|false also accepted). Unknown flags,
// missing or empty values, and repeated single-valued flags are usage errors.
func parseFlags(argv []string, valueFlags, repeatable, boolFlags []string) (pos []string, vals map[string][]string, err error) {
	takes := map[string]bool{}
	for _, f := range valueFlags {
		takes[f] = true
	}
	bools := map[string]bool{}
	for _, f := range boolFlags {
		bools[f] = true
	}
	again := map[string]bool{}
	for _, f := range repeatable {
		again[f] = true
	}
	vals = map[string][]string{}
	for i := 0; i < len(argv); i++ {
		a := argv[i]
		if !strings.HasPrefix(a, "--") {
			pos = append(pos, a)
			continue
		}
		name, value, hasValue := strings.Cut(strings.TrimPrefix(a, "--"), "=")
		if bools[name] {
			if !hasValue {
				value = "true"
			}
			if value != "true" && value != "false" {
				return nil, nil, fmt.Errorf("flag --%s wants true or false", name)
			}
			if len(vals[name]) > 0 && !again[name] {
				return nil, nil, fmt.Errorf("flag --%s given more than once", name)
			}
			vals[name] = append(vals[name], value)
			continue
		}
		if !takes[name] {
			return nil, nil, fmt.Errorf("unknown flag --%s", name)
		}
		if !hasValue {
			if i+1 >= len(argv) {
				return nil, nil, fmt.Errorf("flag --%s needs a value", name)
			}
			i++
			value = argv[i]
		}
		if value == "" {
			return nil, nil, fmt.Errorf("flag --%s needs a non-empty value", name)
		}
		if len(vals[name]) > 0 && !again[name] {
			return nil, nil, fmt.Errorf("flag --%s given more than once", name)
		}
		vals[name] = append(vals[name], value)
	}
	return pos, vals, nil
}

// exitCode maps an error to the process exit code with errors.As and
// errors.Is, never by message text: 2 for usage and environment errors,
// 1 for workflow and refusal errors.
func exitCode(err error) int {
	var fe *routes.FlagError
	var fileE *routes.FileError
	switch {
	case errors.As(err, &fe), errors.As(err, &fileE):
		return 2
	case errors.Is(err, checkout.ErrNotWorkTree):
		return 2
	}
	return 1
}

// stateRoot returns the physical state root for one store: $envVar when set,
// else $HOME/.local/state/<name>, resolved so every use names the same directory.
func stateRoot(envVar, name string) (string, error) {
	d := os.Getenv(envVar)
	if d == "" {
		home, err := os.UserHomeDir()
		if err != nil {
			return "", err
		}
		// Join textually, never with filepath.Join: Join cleans lexically,
		// which would resolve a ".." inside $HOME against the wrong parent
		// before physicalRoot can evaluate the symlinks (D5).
		sep := string(os.PathSeparator)
		d = home + sep + ".local" + sep + "state" + sep + name
	}
	return physicalRoot(d)
}

// stateDir returns $DROVER_STATE_DIR or the default ~/.local/state/drover,
// resolved to a physical path so every use names the same directory.
func stateDir() (string, error) { return stateRoot("DROVER_STATE_DIR", "drover") }

// absNoClean returns path absolute, joining a relative path to the working
// directory without lexical cleaning: filepath.Abs cleans, misresolving a
// symlink followed by ".." (the kernel resolves ".." against the target).
func absNoClean(path string) (string, error) {
	if filepath.IsAbs(path) {
		return path, nil
	}
	cwd, err := os.Getwd()
	if err != nil {
		return "", err
	}
	return cwd + string(os.PathSeparator) + path, nil
}

// physicalRoot resolves path to a physical absolute path: the longest
// existing prefix with symlinks evaluated, then the not-yet-created suffix
// appended, so a root recorded now keeps naming the same store if a symlink
// in its spelling is later retargeted.
func physicalRoot(path string) (string, error) {
	path, err := absNoClean(path)
	if err != nil {
		return "", err
	}
	prefix := path
	var suffix []string
	for {
		if _, err := os.Lstat(prefix); err == nil {
			break
		} else if !os.IsNotExist(err) {
			return "", err
		}
		i := strings.LastIndex(prefix, string(os.PathSeparator))
		if i < 0 {
			return "", fmt.Errorf("no existing prefix of %q", path)
		}
		suffix = append([]string{prefix[i+1:]}, suffix...)
		if i == 0 {
			prefix = string(os.PathSeparator)
		} else {
			prefix = prefix[:i]
		}
	}
	resolved, err := filepath.EvalSymlinks(prefix)
	if err != nil {
		return "", err
	}
	for _, elem := range suffix {
		// A ".." in the not-yet-created suffix would be resolved by the
		// kernel against the symlink target at use time, so retargeting a
		// symlink between a crash and a resume could move the root to a
		// second store and publish twice (D5). Refuse it here, before any
		// caller reserves a run directory.
		if elem == ".." {
			return "", fmt.Errorf("path %q has \"..\" in its unresolved suffix", path)
		}
		resolved += string(os.PathSeparator) + elem
	}
	return resolved, nil
}

// routeSources returns the three routing layers' paths: the ai-skills
// presets.json, the user's routes.toml, and the --route flags.
func routeSources(flags []string) (routes.Sources, error) {
	home, err := os.UserHomeDir()
	if err != nil {
		return routes.Sources{}, err
	}
	return routes.Sources{
		PresetsPath: filepath.Join(home, ".ai-skills", "skills", "council", "references", "presets.json"),
		RoutesPath:  filepath.Join(home, ".config", "drover", "routes.toml"),
		Flags:       flags,
	}, nil
}

// resolveHerder finds the herder binary once: LookPath plus Abs, without
// resolving symlinks, so a Homebrew upgrade keeps working. A relative PATH
// entry (Go's ErrDot) is refused.
func resolveHerder() (string, error) {
	path, err := exec.LookPath("herder")
	if err != nil {
		return "", fmt.Errorf("cannot find the herder binary on PATH: %w", err)
	}
	abs, err := filepath.Abs(path)
	if err != nil {
		return "", err
	}
	return abs, nil
}

// newRunID returns a run ID in herder's shape: UTC timestamp plus two random
// bytes, e.g. 20261226-183000-a3f7.
func newRunID() string {
	var b [2]byte
	if _, err := rand.Read(b[:]); err != nil {
		panic(err)
	}
	return time.Now().UTC().Format("20060102-150405") + "-" + hex.EncodeToString(b[:])
}
