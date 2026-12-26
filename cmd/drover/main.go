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

func main() { os.Exit(run(os.Args[1:], os.Stdout, os.Stderr)) }

func run(args []string, stdout, stderr io.Writer) int {
	if len(args) == 0 {
		usage(stderr)
		return 2
	}
	switch args[0] {
	case "run":
		return cmdRun(args[1:], stdout, stderr)
	case "resume":
		return cmdResume(args[1:], stdout, stderr)
	case "status":
		return cmdStatus(args[1:], stdout, stderr)
	default:
		fmt.Fprintf(stderr, "drover: unknown command %q\n", args[0])
		usage(stderr)
		return 2
	}
}

func usage(w io.Writer) {
	fmt.Fprint(w, `usage:
  drover run <script> [--args <json file>] [--repo <dir>] [--route <model>=<executor>:<model>]...
      [--max-calls N] [--cap N] [--deadline <duration>]
  drover resume <run> [--route ...]... [--max-calls N]
  drover status <run>
`)
}

// parseFlags parses interspersed --flag value and --flag=value pairs and
// positionals. valueFlags names the flags taking a value; repeatable names
// those that may repeat. Unknown flags, missing or empty values, and repeated
// single-valued flags are usage errors.
func parseFlags(argv []string, valueFlags, repeatable []string) (pos []string, vals map[string][]string, err error) {
	takes := map[string]bool{}
	for _, f := range valueFlags {
		takes[f] = true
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

// stateDir returns $DROVER_STATE_DIR or the default ~/.local/state/drover,
// resolved to a physical path so every use names the same directory.
func stateDir() (string, error) {
	d := os.Getenv("DROVER_STATE_DIR")
	if d == "" {
		home, err := os.UserHomeDir()
		if err != nil {
			return "", err
		}
		d = filepath.Join(home, ".local", "state", "drover")
	}
	return physicalRoot(d)
}

// herderStateDir returns the physical herder state root: HERDER_STATE_DIR
// resolved, or $HOME/.local/state/herder when unset. The run records it so
// every herder command of the run uses the same store, even when a symlink
// in the recorded spelling is retargeted before a resume.
func herderStateDir() (string, error) {
	d := os.Getenv("HERDER_STATE_DIR")
	if d == "" {
		home, err := os.UserHomeDir()
		if err != nil {
			return "", err
		}
		d = filepath.Join(home, ".local", "state", "herder")
	}
	return physicalRoot(d)
}

// physicalRoot resolves path to a physical absolute path: the longest
// existing prefix with symlinks evaluated, then the not-yet-created suffix
// appended. Nothing is lexically cleaned before resolution, so a symlink
// followed by ".." follows the link's target (the kernel resolves ".."
// against the target, not the link's parent), and a root recorded now keeps
// naming the same store if a symlink in its spelling is later retargeted.
func physicalRoot(path string) (string, error) {
	if !filepath.IsAbs(path) {
		cwd, err := os.Getwd()
		if err != nil {
			return "", err
		}
		path = cwd + string(os.PathSeparator) + path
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
