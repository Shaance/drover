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
		printRootHelp(stderr)
		return 2
	}
	switch args[0] {
	case "-h", "--help":
		printRootHelp(stdout)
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
	case "reverify":
		return cmdReverify(args[1:], stdout, stderr)
	case "limits":
		return cmdLimits(args[1:], stdout, stderr)
	case "routes":
		return cmdRoutes(args[1:], stdout, stderr)
	case "rm":
		return cmdRm(args[1:], stdout, stderr)
	case "gc":
		return cmdGC(args[1:], stdout, stderr)
	case "web":
		return cmdWeb(args[1:], stdout, stderr)
	default:
		fmt.Fprintf(stderr, "drover: unknown command %q\n", args[0])
		printRootHelp(stderr)
		return 2
	}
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
