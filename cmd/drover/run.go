package main

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"math"
	"math/big"
	"os"
	"os/signal"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/Shaance/drover/internal/atomicfile"
	"github.com/Shaance/drover/internal/checkout"
	"github.com/Shaance/drover/internal/engine"
	"github.com/Shaance/drover/internal/herder"
	"github.com/Shaance/drover/internal/proc"
	"github.com/Shaance/drover/internal/routes"
	"github.com/Shaance/drover/workflows"
)

// defaultCallDeadline is the per-call deadline used when neither --deadline
// nor a stored meta.json deadline is present.
const defaultCallDeadline = 60 * time.Minute

func fail(stderr io.Writer, code int, format string, args ...any) int {
	fmt.Fprintf(stderr, "drover: "+format+"\n", args...)
	return code
}

// isLowerHex64 reports whether s is exactly 64 lowercase ASCII hex
// characters, the shape of a SHA256 hex digest. Module snapshot filenames
// derive from this hash, so anything else (traversal, uppercase, wrong
// length) is refused before any filesystem read.
func isLowerHex64(s string) bool {
	if len(s) != 64 {
		return false
	}
	for _, c := range s {
		if (c < '0' || c > '9') && (c < 'a' || c > 'f') {
			return false
		}
	}
	return true
}

// intFlag parses an optional non-negative integer flag value with a default.
func intFlag(v string, name string, def int) (int, error) {
	if v == "" {
		return def, nil
	}
	n, err := strconv.Atoi(v)
	if err != nil || n < 0 {
		return 0, fmt.Errorf("bad --%s %q", name, v)
	}
	return n, nil
}

// int64Flag is intFlag for 64-bit values.
func int64Flag(v string, name string, def int64) (int64, error) {
	if v == "" {
		return def, nil
	}
	n, err := strconv.ParseInt(v, 10, 64)
	if err != nil || n < 0 {
		return 0, fmt.Errorf("bad --%s %q", name, v)
	}
	return n, nil
}

// zeroUSDLiteral matches a literal that actually denotes zero, so a nonzero
// literal that underflows to zero (1e-350) stays distinguishable from a real
// zero budget.
var zeroUSDLiteral = regexp.MustCompile(`^[+]?(0+(\.0*)?|\.0+)([eE][+-]?[0-9]+)?$`)

// parseUSDLiteral parses and validates a USD budget literal (a --max-usd
// flag value or a stored meta.json max_usd token): finite, non-negative —
// Signbit also rejects negative zero (-0, -1e-350) — within the ceiling, and
// when it parses to zero, actually denoting zero (a nonzero literal
// underflowing to zero would silently mean "unlimited"). The ceiling is also
// checked against the literal's exact decimal value, so one whose true value
// exceeds the ceiling but rounds down to it in float64 (1000000.00000000005)
// is still rejected.
func parseUSDLiteral(lit string) (float64, bool) {
	s := strings.TrimSpace(lit)
	v, err := strconv.ParseFloat(s, 64)
	if err != nil || math.IsNaN(v) || math.IsInf(v, 0) || v < 0 || math.Signbit(v) || v > engine.MaxUSDCeiling {
		return 0, false
	}
	r, ok := new(big.Rat).SetString(s)
	if !ok {
		// Not an exact decimal: only a literal denoting real zero may pass.
		return v, v == 0 && zeroUSDLiteral.MatchString(s)
	}
	if r.Sign() < 0 || r.Cmp(maxUSDCeilingRat) > 0 {
		return 0, false
	}
	if r.Sign() > 0 && v == 0 {
		return 0, false
	}
	return v, true
}

// maxUSDCeilingRat is engine.MaxUSDCeiling as an exact rational for the
// literal check in parseUSDLiteral (the constant is finite, so never nil).
var maxUSDCeilingRat = new(big.Rat).SetFloat64(engine.MaxUSDCeiling)

// usdFlag parses an optional non-negative finite dollar flag value.
func usdFlag(v string, name string, def float64) (float64, error) {
	if v == "" {
		return def, nil
	}
	f, ok := parseUSDLiteral(v)
	if !ok {
		return 0, fmt.Errorf("bad --%s %q", name, v)
	}
	return f, nil
}

// positiveDuration parses raw as a positive duration for a CLI flag or a stored
// meta.json field. An empty raw returns def; a zero def marks a required value,
// so empty then fails parsing. stored selects the meta.json wording (which names
// the parse error); the caller maps the error to exit 1 or 2.
func positiveDuration(raw, label string, def time.Duration, stored bool) (time.Duration, error) {
	if raw == "" && def > 0 {
		return def, nil
	}
	d, err := time.ParseDuration(raw)
	if err != nil {
		if stored {
			return 0, fmt.Errorf("meta.json: bad %s %q: %w", label, raw, err)
		}
		return 0, fmt.Errorf("bad %s %q", label, raw)
	}
	if d <= 0 {
		if stored {
			return 0, fmt.Errorf("meta.json: bad %s %q: must be positive", label, raw)
		}
		return 0, fmt.Errorf("bad %s %q: must be positive", label, raw)
	}
	return d, nil
}

// outPathFlag validates one caller-supplied output path (--result-out,
// --run-id-file) before the run starts: an empty value means unset, the parent
// directory must already exist and be a directory (so a typo'd parent never
// reserves a run dir or leaves meta.json orphaned "running"), and an existing
// symlink, directory or other non-regular file at the path is refused, fail
// closed. Lstat (never Stat) so the check sees the link itself.
func outPathFlag(path, name string) error {
	if path == "" {
		return nil
	}
	if err := checkParentDir(path, name); err != nil {
		return err
	}
	return checkRegularLeaf(path, name)
}

// checkParentDir requires path's parent directory to exist and be a directory.
func checkParentDir(path, name string) error {
	parent := filepath.Dir(path)
	fi, err := os.Stat(parent)
	if err != nil {
		return fmt.Errorf("--%s %q: parent directory: %w", name, path, err)
	}
	if !fi.IsDir() {
		return fmt.Errorf("--%s %q: parent %s is not a directory", name, path, parent)
	}
	return nil
}

// checkRegularLeaf refuses a leaf that already exists as anything but a regular
// file: a symlink, a directory or a device at the destination would redirect
// or break the run's own write.
func checkRegularLeaf(path, name string) error {
	fi, err := os.Lstat(path)
	switch {
	case os.IsNotExist(err):
		return nil
	case err != nil:
		return fmt.Errorf("bad --%s %q: %w", name, path, err)
	}
	if fi.Mode()&os.ModeSymlink != 0 {
		return fmt.Errorf("--%s %q: refusing a symlink", name, path)
	}
	if fi.IsDir() {
		return fmt.Errorf("--%s %q: refusing a directory", name, path)
	}
	if !fi.Mode().IsRegular() {
		return fmt.Errorf("--%s %q: refusing a non-regular file", name, path)
	}
	return nil
}

// outFlagSamePath refuses a --result-out and a --run-id-file that name the same
// destination: the run-ID file would be overwritten by the result mirror. Both
// paths are the canonical physical paths resolveCallerOutPath produced, so two
// spellings reaching the same directory (a symlinked parent, a /var alias) are
// caught too.
func outFlagSamePath(resultOut, runIDFile string) error {
	if resultOut == "" || runIDFile == "" {
		return nil
	}
	if resultOut == runIDFile {
		return fmt.Errorf("--result-out and --run-id-file must not name the same path")
	}
	return nil
}

// resolveCallerOutPath turns one caller-supplied output path into the single
// canonical physical path every later check and write uses, failing closed on
// anything that could redirect the run's own write or change drover's pin.
// Empty input returns empty (unset). repo is the canonical checkout (empty when
// the caller has not resolved one yet, in which case only the path shape is
// validated and the repo boundary is applied by a later call with repo set).
//
// The path is walked UNCLEANED: a `..` segment is never collapsed lexically
// before the component it follows is resolved, so `repo/link/../secret.json`
// refuses the symlink at `link` instead of silently collapsing to
// `repo/secret.json`.
func resolveCallerOutPath(ctx context.Context, raw, name, repo string) (string, error) {
	if raw == "" {
		return "", nil
	}
	if err := outPathFlag(raw, name); err != nil {
		return "", err
	}
	abs, err := absNoClean(raw)
	if err != nil {
		return "", fmt.Errorf("--%s %q: %w", name, raw, err)
	}
	if err := refuseSymlinkAlongPath(abs, repo, raw, name); err != nil {
		return "", err
	}
	physParent, err := filepath.EvalSymlinks(filepath.Dir(abs))
	if err != nil {
		return "", fmt.Errorf("--%s %q: parent directory: %w", name, raw, err)
	}
	canon := filepath.Join(physParent, filepath.Base(abs))
	if err := checkRegularLeaf(canon, name); err != nil {
		return "", err
	}
	if err := refuseUnignoredInRepo(ctx, repo, canon, raw, name); err != nil {
		return "", err
	}
	return canon, nil
}

// refuseSymlinkAlongPath walks abs component by component and refuses any
// symlink the checkout itself controls: a link whose containing directory
// physically sits inside repo can redirect the run's write or removal outside
// the checkout, and a `..` segment after it would otherwise collapse the path
// lexically and hide the link. An external link (its directory outside repo,
// for instance an operator's own alias) is left to the canonical containment
// check, which refuses it when its target is unignored or git metadata.
func refuseSymlinkAlongPath(abs, repo, raw, name string) error {
	if repo == "" {
		return nil
	}
	sep := string(filepath.Separator)
	cur := sep
	for _, seg := range strings.Split(strings.TrimPrefix(abs, sep), sep) {
		if seg == "" || seg == "." {
			continue
		}
		if seg == ".." {
			cur = filepath.Dir(cur)
			continue
		}
		parent := cur
		cur = filepath.Join(cur, seg)
		fi, err := os.Lstat(cur)
		if err != nil {
			if os.IsNotExist(err) {
				return nil // nothing created below yet
			}
			return fmt.Errorf("--%s %q: %w", name, raw, err)
		}
		if fi.Mode()&os.ModeSymlink != 0 && physInsideRepo(parent, repo) {
			return fmt.Errorf("--%s %q: refused: %s is a symlink inside the repository", name, raw, cur)
		}
	}
	return nil
}

// physInsideRepo reports whether p resolves (following any symlink) to repo or
// to a path inside it. An unresolvable p is not inside.
func physInsideRepo(p, repo string) bool {
	phys, err := filepath.EvalSymlinks(p)
	if err != nil {
		return false
	}
	return phys == repo || pathWithin(phys, repo)
}

// pathWithin reports whether p sits strictly inside root, comparing physical
// prefixes (both already symlink-resolved by the caller).
func pathWithin(p, root string) bool {
	return strings.HasPrefix(p, root+string(filepath.Separator))
}

// refuseUnignoredInRepo refuses a canonical path that lands inside repo when it
// addresses git metadata or is not git-ignored: an unignored file would change
// drover's checkout pin and stop the run.
func refuseUnignoredInRepo(ctx context.Context, repo, canon, raw, name string) error {
	if repo == "" || (canon != repo && !pathWithin(canon, repo)) {
		return nil // outside the checkout: the operator's own path
	}
	rel := filepath.ToSlash(strings.TrimPrefix(strings.TrimPrefix(canon, repo), string(filepath.Separator)))
	if rel == "" {
		return fmt.Errorf("--%s %q: refusing the repository root itself as an output file", name, raw)
	}
	if rel == ".git" || strings.HasPrefix(rel, ".git/") {
		return fmt.Errorf("--%s %q: refusing git metadata (%s) as an output file", name, raw, rel)
	}
	ignored, err := checkout.PathIgnored(ctx, repo, rel)
	if err != nil {
		return fmt.Errorf("--%s %q: %w", name, raw, err)
	}
	if !ignored {
		return fmt.Errorf("--%s %q is inside the repository and not git-ignored: drover's checkout pin would count it and stop the run; move the output outside the repository or add it to .git/info/exclude", name, raw)
	}
	return nil
}

// unlinkStaleOut removes a pre-existing regular file at one resolved output
// path once the run owns it, so a failed or interrupted invocation never leaves
// an earlier run's result or run ID where this one's caller will read it
// (AGENTS.md rule 2). Missing is fine; the path is the canonical one
// resolveCallerOutPath produced, re-checked at the leaf.
func unlinkStaleOut(path, name string) error {
	if path == "" {
		return nil
	}
	if err := checkRegularLeaf(path, name); err != nil {
		return err
	}
	if err := os.Remove(path); err != nil && !os.IsNotExist(err) {
		return fmt.Errorf("removing stale %s: %w", path, err)
	}
	return nil
}

// runHelpAppender appends a built-in workflow's header contract after the
// generic `drover run` help text when the script argument is a bare built-in
// name, so agents discover required args without reading .star source. The
// value flags it must skip come from the command's own kong model.
func runHelpAppender(args []string, meta *flagMeta, w io.Writer) {
	// Find the first positional argument: skip flags and their values. The
	// script arg is the first bare token that is not a flag value.
	var scriptArg string
	for i := 0; i < len(args); i++ {
		a := args[i]
		if a == "-h" || a == "--help" {
			continue
		}
		if strings.HasPrefix(a, "-") {
			// A value flag consumes the next argument; bool flags and
			// --flag=value forms consume nothing.
			if !strings.Contains(a, "=") && meta.kind(strings.TrimPrefix(a, "--")).takesValue() {
				i++ // value flag: skip its value
			}
			continue
		}
		scriptArg = a
		break
	}
	if scriptArg == "" || strings.ContainsRune(scriptArg, '/') || strings.ContainsRune(scriptArg, os.PathSeparator) || strings.HasSuffix(scriptArg, ".star") {
		return // explicit path, not a bare built-in name
	}
	src, _, ok := workflows.BuiltinSource(scriptArg)
	if !ok {
		return // not a built-in
	}
	desc := headerComment(src)
	if desc == "" {
		return
	}
	fmt.Fprintf(w, "\nWorkflow %q header contract:\n\n%s\n", scriptArg, desc)
}

// emitCheckSummary renders one preflight result through the --check output
// contract and returns the exit code: structured CheckSummary JSON on
// stdout under --json (a failure never leaves stdout empty), the plain ok
// line on stdout, or the error on stderr otherwise. A failed check exits 1.
func emitCheckSummary(jsonOut bool, stdout, stderr io.Writer, s engine.CheckSummary) int {
	if jsonOut {
		out, _ := json.Marshal(s)
		fmt.Fprintln(stdout, string(out))
	} else if s.OK {
		fmt.Fprintf(stdout, "ok: %s", sanitizeTerminalText(s.Script))
		if len(s.Models) > 0 {
			models := make([]string, len(s.Models))
			for i, m := range s.Models {
				models[i] = sanitizeTerminalText(m)
			}
			fmt.Fprintf(stdout, " (models: %s)", strings.Join(models, ", "))
		}
		if s.Summary != "" {
			fmt.Fprintf(stdout, "\n%s", sanitizeTerminalText(s.Summary))
		}
		fmt.Fprintln(stdout)
	} else {
		fmt.Fprintf(stderr, "drover: check failed: %s\n", sanitizeTerminalText(s.Error))
	}
	if !s.OK {
		return 1
	}
	return 0
}

// scriptRoot is the script root directory for ./relative.star resolution: the
// script file's own directory for file/override scripts, "" for built-ins.
func scriptRoot(raw, sourceLabel string) (dir, rel string, err error) {
	if strings.ContainsRune(raw, '/') || strings.ContainsRune(raw, os.PathSeparator) || strings.HasSuffix(raw, ".star") {
		abs, err := filepath.Abs(raw)
		if err != nil {
			return "", "", fmt.Errorf("script path: %w", err)
		}
		// Resolve symlinks BEFORE Dir/Base so a symlink followed by ".."
		// cannot select helpers outside the script's physical directory.
		abs, err = filepath.EvalSymlinks(abs)
		if err != nil {
			return "", "", fmt.Errorf("script path: %w", err)
		}
		return filepath.Dir(abs), filepath.Base(abs), nil
	}
	// Override: the label is "repo:<path>" or "user:<path>".
	i := strings.Index(sourceLabel, ":")
	if i < 0 {
		return "", "", nil
	}
	resolved, err := filepath.EvalSymlinks(sourceLabel[i+1:])
	if err != nil {
		return "", "", fmt.Errorf("script path: %w", err)
	}
	return filepath.Dir(resolved), filepath.Base(resolved), nil
}

// runLimits is the one owner of `drover run`'s numeric and duration flags and
// their validation ranges: cmdRun parses them against their defaults, cmdResume
// against the run's stored meta.
type runLimits struct {
	maxCalls       int
	maxTokens      int64
	maxUSD         float64
	capN           int
	deadline       time.Duration
	verifyCap      int
	verifyDeadline time.Duration
}

// runLimitsFromFlags parses `drover run`'s numeric/duration flags; an empty
// flag keeps def's value.
func runLimitsFromFlags(cli *runCLI, def runLimits) (runLimits, error) {
	l := def
	var err error
	if l.maxCalls, err = intFlag(cli.MaxCalls, "max-calls", def.maxCalls); err != nil {
		return l, err
	}
	if l.maxTokens, err = int64Flag(cli.MaxTokens, "max-tokens", def.maxTokens); err != nil {
		return l, err
	}
	if l.maxUSD, err = usdFlag(cli.MaxUSD, "max-usd", def.maxUSD); err != nil {
		return l, err
	}
	if l.capN, err = intFlag(cli.Cap, "cap", def.capN); err != nil {
		return l, err
	}
	if l.capN < 1 || l.capN > 32 {
		return l, fmt.Errorf("cap %d out of range 1..32", l.capN)
	}
	if l.deadline, err = positiveDuration(cli.Deadline, "--deadline", def.deadline, false); err != nil {
		return l, err
	}
	if l.verifyCap, err = intFlag(cli.VerifyCap, "verify-cap", def.verifyCap); err != nil {
		return l, err
	}
	if l.verifyCap < 1 {
		return l, fmt.Errorf("verify-cap %d out of range (must be at least 1)", l.verifyCap)
	}
	l.verifyDeadline, err = positiveDuration(cli.VerifyDeadline, "--verify-deadline", def.verifyDeadline, false)
	return l, err
}

// resumeOverrides applies `drover resume`'s budget and cap flags to the values
// the run stored: an absent flag keeps the stored value, a passed one replaces
// it and persists on the meta write. cap is in no replay key, so changing it
// cannot shift a journaled call.
func resumeOverrides(cli *resumeCLI, m *meta) (maxCalls int, maxTokens int64, maxUSD float64, capN int, err error) {
	if maxCalls, err = intFlag(cli.MaxCalls, "max-calls", m.MaxCalls); err != nil {
		return 0, 0, 0, 0, err
	}
	if maxTokens, err = int64Flag(cli.MaxTokens, "max-tokens", m.MaxTokens); err != nil {
		return 0, 0, 0, 0, err
	}
	if maxUSD, err = usdFlag(cli.MaxUSD, "max-usd", m.MaxUSD); err != nil {
		return 0, 0, 0, 0, err
	}
	capN = m.Cap
	if cli.Cap == "" {
		return maxCalls, maxTokens, maxUSD, capN, nil
	}
	if capN, err = intFlag(cli.Cap, "cap", 8); err != nil {
		return 0, 0, 0, 0, err
	}
	if capN < 1 || capN > 32 {
		return 0, 0, 0, 0, fmt.Errorf("cap %d out of range 1..32", capN)
	}
	return maxCalls, maxTokens, maxUSD, capN, nil
}

func cmdRun(args []string, stdin io.Reader, stdout, stderr io.Writer) int {
	var cli runCLI
	if code := parseCommandArgs("run", args, &cli, stdout, stderr, runHelpAppender); code >= 0 {
		return code
	}
	// A --check run routes every early failure through the --check output
	// contract: a structured CheckSummary on stdout under --json, never plain
	// stderr text with empty stdout.
	scriptName := cli.Script
	checkFail := func(code int, err error) int {
		if !cli.Check {
			return fail(stderr, code, "%v", err)
		}
		return emitCheckSummary(cli.JSON, stdout, stderr, engine.CheckSummary{Script: scriptName, Error: err.Error()})
	}
	lim, err := runLimitsFromFlags(&cli, runLimits{
		maxCalls: 200, maxTokens: 0, maxUSD: 0, capN: 8,
		deadline: defaultCallDeadline, verifyCap: 1, verifyDeadline: 10 * time.Minute,
	})
	if err != nil {
		return checkFail(2, err)
	}
	// The caller-contract output path shape is validated before any setup: a
	// --check run writes no result or run ID, so combining them is refused,
	// and a symlink or directory at either path is refused fail-closed. These
	// are usage errors (exit 2), not check failures, so they bypass the
	// --check summary path. The canonical physical paths (and the repo
	// boundary they must respect) are resolved once the checkout is known.
	if cli.Check && (cli.ResultOut != "" || cli.RunIDFile != "") {
		return fail(stderr, 2, "--result-out and --run-id-file cannot be combined with --check")
	}
	for _, out := range []struct{ path, name string }{
		{cli.ResultOut, "result-out"}, {cli.RunIDFile, "run-id-file"},
	} {
		if err := outPathFlag(out.path, out.name); err != nil {
			return fail(stderr, 2, "%v", err)
		}
	}
	repo := cli.Repo
	if repo == "" {
		if repo, err = os.Getwd(); err != nil {
			return checkFail(2, fmt.Errorf("cwd: %w", err))
		}
	}
	// The canonical checkout (absolute, symlinks resolved) is what every
	// herder call and the pin use, so a resume from another directory cannot
	// silently accept a different clone.
	if repo, err = absNoClean(repo); err != nil {
		return checkFail(2, fmt.Errorf("cwd: %w", err))
	}
	if repo, err = filepath.EvalSymlinks(repo); err != nil {
		return checkFail(2, fmt.Errorf("repo: %w", err))
	}
	// Resolve each output path ONCE to its canonical physical path, applying
	// the repo boundary (symlink-free, git-ignored, never .git). Every later
	// check and write uses these canonical paths, so the check path and the
	// use path can never diverge.
	resultOut, err := resolveCallerOutPath(context.Background(), cli.ResultOut, "result-out", repo)
	if err != nil {
		return fail(stderr, 2, "%v", err)
	}
	runIDFile, err := resolveCallerOutPath(context.Background(), cli.RunIDFile, "run-id-file", repo)
	if err != nil {
		return fail(stderr, 2, "%v", err)
	}
	if err := outFlagSamePath(resultOut, runIDFile); err != nil {
		return fail(stderr, 2, "%v", err)
	}
	// The script resolves after the repo so a bare name can find the repo's
	// .drover/workflows override; all usage validation above stays I/O-free.
	// An override notice is progress, so --quiet drops it.
	notice := stderr
	if cli.Quiet {
		notice = io.Discard
	}
	script, name, sourceLabel, err := resolveWorkflow(repo, cli.Script, cli.Builtin, notice)
	if err != nil {
		return checkFail(2, err)
	}
	scriptName = name
	scriptRootDir, rootRelPath, err := scriptRoot(cli.Script, sourceLabel)
	if err != nil {
		return checkFail(2, err)
	}
	// Resolve the full transitive module graph BEFORE creating the run
	// directory: a resolution failure (syntax error, static error, cycle,
	// missing module) leaves no run artifacts behind.
	modules, err := engine.ResolveModules(script, scriptRootDir, rootRelPath, moduleLookup())
	if err != nil {
		return checkFail(2, err)
	}
	argsJSON, err := buildArgs(runArgsVals(cli), stdin, repo, cli.Builtin)
	if err != nil {
		return checkFail(2, err)
	}
	ctx := context.Background()
	pin, err := checkout.Read(ctx, repo)
	if err != nil {
		return checkFail(exitCode(err), err)
	}
	src, err := routeSources(cli.Route)
	if err != nil {
		return checkFail(2, err)
	}
	table, err := routes.Load(src)
	if err != nil {
		return checkFail(exitCode(err), err)
	}
	// Validate the script and every resolved module BEFORE reserving the run
	// directory: a parseable-but-invalid helper module (referencing args, an
	// undefined symbol, or an unknown route) fails with exit 2 and leaves
	// zero directories in runsDir.
	if _, err := engine.ValidateScript(engine.Config{Routes: table}, scriptName, script, modules); err != nil {
		return checkFail(2, err)
	}
	// --check: preflight only. Run the full check (static validation plus the
	// optional validate() hook with side-effecting builtins refused and the
	// global args bound to the decoded args JSON), print the summary, and
	// exit without creating a run directory or resolving herder.
	if cli.Check {
		summary := engine.Check(engine.Config{Routes: table}, scriptName, script, modules, argsJSON)
		return emitCheckSummary(cli.JSON, stdout, stderr, summary)
	}
	// A script that calls implement() gets the one-turn verify-repair
	// lifecycle, which older drovers would silently skip on resume: those
	// runs are metaVersion 4.
	hasDirectRepair := engine.ScriptUsesImplement(script, modules)
	// --from-dirty snapshots the checkout's uncommitted working tree into the
	// object database and makes that snapshot commit the base of every
	// implement() call, so a dirty checkout can drive implement() work without
	// committing anything. A clean checkout snapshots to head's own tree, writes
	// no object and keeps snapCommit empty, leaving an ordinary clean run. The
	// snapshot is taken before the run directory is reserved, so a refusal
	// leaves no artifacts behind.
	var snapCommit string
	var snapshotPack []byte
	if cli.FromDirty {
		var dirty bool
		snapCommit, _, dirty, err = checkout.SnapshotDirty(ctx, repo, pin.Head)
		if err != nil {
			return checkFail(exitCode(err), err)
		}
		if dirty {
			if snapshotPack, err = checkout.PackCommitRange(ctx, repo, pin.Head, snapCommit); err != nil {
				return fail(stderr, 1, "%v", err)
			}
		} else {
			snapCommit = "" // a clean checkout writes no snapshot commit
		}
	}
	bin, err := resolveHerder()
	if err != nil {
		return fail(stderr, 2, "%v", err)
	}
	// The run records the herder store root so every herder command of the
	// run uses the same store, even when a symlink in the recorded spelling
	// is retargeted before a resume.
	herderDir, err := stateRoot("HERDER_STATE_DIR", "herder")
	if err != nil {
		return fail(stderr, 2, "%v", err)
	}
	stateDir, err := stateDir()
	if err != nil {
		return fail(stderr, 2, "%v", err)
	}
	runID, runDir, err := reserveRunDir(runsDir(stateDir), newRunID)
	if err != nil {
		return fail(stderr, 1, "run dir: %v", err)
	}
	lock, err := proc.TryLock(lockPath(runDir))
	if err != nil {
		return fail(stderr, exitCode(err), "%v", err)
	}
	defer lock.Close()
	sum := sha256.Sum256(script)
	pinnedEffort := routes.HasPinnedEffort(cli.Route)
	// v6 whenever the script uses the allow_fallback= syntax at all, even
	// when the table configures no fallback chains today: a pre-v6 binary
	// rejects the option as an unknown option, so the run must refuse to
	// resume there at readMeta instead of unlinking result.json before
	// rejecting the call. Ordinary runs without the syntax stay at v5 (or
	// the --no-retry legacy tiers).
	hasFallback := engine.ScriptUsesAllowFallback(script, modules)
	// v8 whenever the script uses compose_tree() or any base= keyword at all,
	// even when it never runs: a pre-v8 binary rejects both as unknown, so
	// the run must refuse to resume there instead of mis-executing a
	// composition journal. Ordinary runs keep their v1-v7 tier.
	hasComposition := engine.ScriptUsesComposition(script, modules)
	// v9 whenever the script passes the per-call deadline= option at all,
	// even when no call actually sets a value: a pre-v9 binary rejects the
	// option as unknown at the call, so the run must refuse to resume there
	// instead of unlinking result.json before rejecting it. Ordinary runs
	// keep their v1-v8 tier.
	hasDeadline := engine.ScriptUsesDeadline(script, modules)
	fromDirty := snapCommit != ""
	ver := metaVersionFor(lim.maxTokens, lim.maxUSD, len(modules) > 0, hasDirectRepair, !cli.NoRetry || pinnedEffort, hasFallback, fromDirty, hasComposition)
	if hasDeadline {
		ver = metaVersionDeadline
	}
	m := &meta{
		Version: ver,
		// snapCommit is empty for a clean checkout, so a clean run records no
		// base_commit and its meta.json stays byte-identical to a run without
		// --from-dirty.
		BaseCommit: snapCommit,
		NoRetry:    cli.NoRetry && ver >= metaVersionInfraRetry,
		// NoDirectRepair is deliberately NOT gated on --no-retry or @effort:
		// any v4+ run whose script never calls implement() records it, so a
		// later version bump (allow_fallback syntax, @effort) can never
		// silently enable the repair lifecycle mid-run.
		NoDirectRepair: !hasDirectRepair && ver >= metaVersionDirectRepair,
		RunID:          runID, Repo: repo, Pin: pin,
		ScriptName: scriptName, ScriptSHA256: hex.EncodeToString(sum[:]),
		Title:     deriveRunTitle(cli.Title, scriptName, argsJSON),
		HerderBin: bin, HerderStateDir: herderDir,
		Routes: table.Snapshot(), RouteFlags: cli.Route, MaxCalls: lim.maxCalls, Cap: lim.capN,
		MaxTokens: lim.maxTokens, MaxUSD: lim.maxUSD,
		Deadline:  lim.deadline.String(),
		VerifyCap: lim.verifyCap, VerifyDeadline: lim.verifyDeadline.String(),
		Status: "running",
	}
	if err := atomicfile.Write(filepath.Join(runDir, "script"), script, 0o644); err != nil {
		return fail(stderr, 1, "storing script: %v", err)
	}
	if err := atomicfile.Write(filepath.Join(runDir, "args.json"), argsJSON, 0o644); err != nil {
		return fail(stderr, 1, "storing args: %v", err)
	}
	// Snapshot every resolved module into <runDir>/modules/<sha256>.star
	// (content-addressed: the filename derives from the content hash, never
	// from the module ID, so no path traversal is possible) and record the
	// canonical-ID -> SHA256 map in meta.json for resume verification.
	if len(modules) > 0 {
		m.ModuleHashes = make(map[string]string, len(modules))
		modulesDir := filepath.Join(runDir, "modules")
		if err := os.MkdirAll(modulesDir, 0o755); err != nil {
			return fail(stderr, 1, "modules dir: %v", err)
		}
		for canonID, src := range modules {
			msum := sha256.Sum256(src)
			hash := hex.EncodeToString(msum[:])
			m.ModuleHashes[canonID] = hash
			if err := atomicfile.Write(filepath.Join(modulesDir, hash+".star"), src, 0o644); err != nil {
				return fail(stderr, 1, "storing module %s: %v", canonID, err)
			}
		}
	}
	if err := writeSnapshotPack(runDir, snapshotPack); err != nil {
		return fail(stderr, 1, "storing snapshot pack: %v", err)
	}
	if err := recordProcess(m); err != nil {
		return fail(stderr, 1, "%v", err)
	}
	if err := writeMeta(runDir, m); err != nil {
		return fail(stderr, 1, "writing meta.json: %v", err)
	}
	// The caller-contract output paths join the run's ownership here, after
	// its meta.json is durable: a stale file left by an earlier run is
	// unlinked now so a failed or interrupted invocation cannot strand it, and
	// the run ID is written before the workflow starts so a crash or SIGKILL
	// still leaves the caller the ID it needs to resume.
	if err := unlinkStaleOut(resultOut, "result-out"); err != nil {
		return fail(stderr, 1, "%v", err)
	}
	if err := unlinkStaleOut(runIDFile, "run-id-file"); err != nil {
		return fail(stderr, 1, "%v", err)
	}
	if err := writeRunIDFile(runIDFile, runID); err != nil {
		return fail(stderr, 1, "%v", err)
	}
	// The run ID is durable: print it before the script runs so an operator
	// can resume after a crash without scanning the state directory. It is
	// progress, not a result, so --quiet drops it.
	if !cli.Quiet {
		fmt.Fprintf(stderr, "drover: run %s\n", runID)
	}
	return startAndExecute(invocation{m: m, runDir: runDir, table: table, runLim: lim,
		stateDir: stateDir, noGlobalCap: cli.NoGlobalCap,
		script: script, argsJSON: argsJSON, modules: modules, scriptRootDir: scriptRootDir,
		resultOut: resultOut,
		live:      liveOpts{Plain: cli.Plain, Quiet: cli.Quiet}, noRetry: cli.NoRetry}, stdout, stderr)
}

// writeRunIDFile persists the run ID at --run-id-file before the workflow
// starts, atomically so a reader never sees a half-written ID. An empty path
// writes nothing. The leaf is re-checked so a file swapped in after the
// upfront resolution can never be replaced.
func writeRunIDFile(path, runID string) error {
	if path == "" {
		return nil
	}
	if err := checkRegularLeaf(path, "run-id-file"); err != nil {
		return err
	}
	if err := atomicfile.Write(path, []byte(runID+"\n"), 0o644); err != nil {
		return fmt.Errorf("writing --run-id-file %s: %w", path, err)
	}
	return nil
}

// writeResultOut mirrors the run's result JSON at --result-out on the exact
// terminal condition result.json is written (exit 0 or 3). An empty path
// writes nothing. A write failure is reported and upgrades a 0 exit code to 1
// but never masks a non-zero one (an exit-3 run stays 3). The leaf is
// re-checked so a file swapped in after the upfront resolution is refused.
func writeResultOut(path string, result []byte, stderr io.Writer, code int) int {
	if path == "" {
		return code
	}
	if err := checkRegularLeaf(path, "result-out"); err != nil {
		fmt.Fprintf(stderr, "drover: %v\n", err)
		if code == 0 {
			return 1
		}
		return code
	}
	if err := atomicfile.Write(path, result, 0o644); err != nil {
		fmt.Fprintf(stderr, "drover: writing --result-out %s: %v\n", path, err)
		if code == 0 {
			return 1
		}
	}
	return code
}

// writeSnapshotPack stores the run's snapshot packfile beside its meta.json so
// a `git gc --prune=now` cannot take the snapshot commit: resume, diff,
// reverify and land all restore it from here. An empty pack (a clean run)
// writes nothing. The pack holds the user's uncommitted work — including files
// their ignore rules exclude — so it is written private to its owner.
func writeSnapshotPack(runDir string, pack []byte) error {
	if len(pack) == 0 {
		return nil
	}
	return atomicfile.Write(snapshotPackPath(runDir), pack, 0o600)
}

// ensureSnapshotCommit restores a dirty-base run's snapshot commit from its
// pack when the object database no longer holds it, so every reader (resume,
// diff, reverify, land) sees the same base the run recorded. A clean run has
// no snapshot commit and pays nothing.
func ensureSnapshotCommit(ctx context.Context, m *meta, runDir string) error {
	if !m.isDirtyBase() {
		return nil
	}
	return checkout.EnsureCommit(ctx, m.Repo, runDir, m.BaseCommit, snapshotPackPath(runDir))
}

func cmdResume(args []string, stdout, stderr io.Writer) int {
	var cli resumeCLI
	if code := parseCommandArgs("resume", args, &cli, stdout, stderr); code >= 0 {
		return code
	}
	// An invalid --deadline is a usage error before anything touches the run:
	// no lock, no orphan handling, no meta write.
	overrideDeadline, err := positiveDuration(cli.Deadline, "--deadline", defaultCallDeadline, false)
	if err != nil {
		return fail(stderr, 2, "%v", err)
	}
	// The result mirror path shape is validated with the other usage errors,
	// before the run is touched, and a symlink, directory or missing parent
	// there is refused. Its canonical physical path and the repo boundary are
	// resolved once the run's repo is known (below).
	if err := outPathFlag(cli.ResultOut, "result-out"); err != nil {
		return fail(stderr, 2, "%v", err)
	}
	stateDir, err := stateDir()
	if err != nil {
		return fail(stderr, 2, "%v", err)
	}
	runDir := runDirPath(stateDir, cli.Run)
	if _, err := os.Stat(runDir); err != nil {
		return fail(stderr, 2, "no such run %s", cli.Run)
	}
	lock, err := proc.TryLock(lockPath(runDir))
	if err != nil {
		return fail(stderr, exitCode(err), "resume refused: %v", err)
	}
	defer lock.Close()
	m, err := readMeta(runDir)
	if err != nil {
		return fail(stderr, 1, "%v", err)
	}
	// The run's repo is known now: resolve the mirror to its canonical
	// physical path and apply the repo boundary (symlink-free, git-ignored,
	// never .git), before anything touches the run. Every later check and
	// write uses this canonical path.
	resultOut, err := resolveCallerOutPath(context.Background(), cli.ResultOut, "result-out", m.Repo)
	if err != nil {
		return fail(stderr, 2, "%v", err)
	}
	// The stored deadline is validated before anything else touches the run:
	// no orphan handling, no meta write, no checkout read. An explicit
	// --deadline override replaces it for this invocation and persists on the
	// meta write below; it never bumps metaVersion (deadline is not replay
	// or budget semantics).
	deadline, err := positiveDuration(m.Deadline, "deadline", 0, true)
	if err != nil {
		return fail(stderr, 1, "%v", err)
	}
	// An explicit --deadline is both the new run default (persisted below) and
	// a floor for this invocation: a call whose script asked for a larger
	// per-call budget keeps it (max(S, D)), so an override never weakens a
	// heterogeneous script's tightest-or-widest budget. Without the flag the
	// floor stays 0 and each call's own deadline= is used as written.
	deadlineFloor := time.Duration(0)
	if cli.Deadline != "" {
		deadline = overrideDeadline
		deadlineFloor = overrideDeadline
	}
	// The stored verify settings are validated with the deadline, before
	// anything else touches the run. An absent verify_deadline or verify_cap
	// is a v0 run and takes the defaults.
	verifyDeadline, err := positiveDuration(m.VerifyDeadline, "verify_deadline", 10*time.Minute, true)
	if err != nil {
		return fail(stderr, 1, "%v", err)
	}
	if m.VerifyCap < 0 {
		return fail(stderr, 1, "meta.json: bad verify_cap %d: must be at least 1", m.VerifyCap)
	}
	// The stored cap is validated with the verify settings: 0 is a legacy
	// run that takes the engine default, anything outside 1..32 is corrupt.
	if m.Cap < 0 || m.Cap > 32 {
		return fail(stderr, 1, "meta.json: bad cap %d: must be in 1..32", m.Cap)
	}
	// Stored budgets are validated before anything else touches the run; an
	// absent max_tokens / max_usd is a v0 run and decodes as 0: unlimited.
	if m.MaxTokens < 0 {
		return fail(stderr, 1, "meta.json: bad max_tokens %d: must be non-negative", m.MaxTokens)
	}
	if m.MaxUSD < 0 || math.IsNaN(m.MaxUSD) || math.IsInf(m.MaxUSD, 0) {
		return fail(stderr, 1, "meta.json: bad max_usd %v: must be a non-negative finite number", m.MaxUSD)
	}
	// The recorded store root is validated before anything else touches the
	// run: every herder command sets HERDER_STATE_DIR to it, so a run without
	// one is refused rather than silently defaulted to the ambient store.
	if m.HerderStateDir == "" {
		return fail(stderr, 1, "meta.json: missing herder_state_dir")
	}
	script, err := os.ReadFile(filepath.Join(runDir, "script"))
	if err != nil {
		return fail(stderr, 1, "reading stored script: %v", err)
	}
	sum := sha256.Sum256(script)
	if hex.EncodeToString(sum[:]) != m.ScriptSHA256 {
		return fail(stderr, 1, "resume refused: the stored script's hash differs from meta.json")
	}
	// Reload every snapshotted module and re-verify its SHA256 against
	// meta.ModuleHashes: a missing or tampered snapshot fails closed rather
	// than silently running different module code under the same replay keys.
	// Every wantHash is validated as exactly 64 lowercase hex characters
	// before any read, and all reads stay inside os.OpenRoot(modulesDir)
	// with an Lstat regular-file check, so a traversal entry or a symlink
	// snapshot can never escape the modules directory.
	var modules map[string][]byte
	if len(m.ModuleHashes) > 0 {
		modules = make(map[string][]byte, len(m.ModuleHashes))
		modulesDir := filepath.Join(runDir, "modules")
		root, err := os.OpenRoot(modulesDir)
		if err != nil {
			return fail(stderr, 1, "resume refused: opening modules dir: %v", err)
		}
		defer root.Close()
		for canonID, wantHash := range m.ModuleHashes {
			if !isLowerHex64(wantHash) {
				return fail(stderr, 1, "resume refused: module %s has invalid hash %q", canonID, wantHash)
			}
			fi, err := root.Lstat(wantHash + ".star")
			if err != nil {
				return fail(stderr, 1, "resume refused: module %s snapshot missing: %v", canonID, err)
			}
			if !fi.Mode().IsRegular() {
				return fail(stderr, 1, "resume refused: module %s snapshot is not a regular file", canonID)
			}
			f, err := root.Open(wantHash + ".star")
			if err != nil {
				return fail(stderr, 1, "resume refused: module %s snapshot missing: %v", canonID, err)
			}
			data, err := io.ReadAll(f)
			f.Close()
			if err != nil {
				return fail(stderr, 1, "resume refused: module %s snapshot unreadable: %v", canonID, err)
			}
			msum := sha256.Sum256(data)
			if hex.EncodeToString(msum[:]) != wantHash {
				return fail(stderr, 1, "resume refused: module %s snapshot hash mismatch (tampered?)", canonID)
			}
			modules[canonID] = data
		}
	}
	argsJSON, err := os.ReadFile(filepath.Join(runDir, "args.json"))
	if err != nil {
		// Stored inputs are part of the work: never substitute {} for a
		// read failure, which would run different work under the same keys.
		return fail(stderr, 1, "reading stored args: %v", err)
	}
	ctx := context.Background()
	if err := checkout.Verify(ctx, m.Repo, m.Pin); err != nil {
		return fail(stderr, exitCode(err), "resume refused: %v", err)
	}
	// A dirty-base run's snapshot commit is unreferenced, so a `git gc
	// --prune=now` between the run and this resume took it: restore it from
	// the run's own pack before anything asks git about it.
	if err := ensureSnapshotCommit(ctx, m, runDir); err != nil {
		return fail(stderr, 1, "resume refused: %v", err)
	}
	// Resume rebuilds the flag layer from the run's recorded flag routes,
	// then applies new --route flags last; the file layers reload fresh.
	// Pre-v5 saved flags treated '@' as a literal model character: keep that
	// grammar via LegacyFlags, and refuse combining legacy literal-'@' flags
	// with new v5 @<effort> overrides (RouteFlags cannot store both grammars).
	flags := append(append([]string{}, m.RouteFlags...), cli.Route...)
	legacyRouteGrammar := m.Version < metaVersionRouteEffort
	if legacyRouteGrammar && routes.HasPinnedEffort(m.RouteFlags) && routes.HasPinnedEffort(cli.Route) {
		return fail(stderr, 2, "resume refused: pre-v5 run has saved --route flags containing '@'; cannot combine with @<effort> overrides")
	}
	var src routes.Sources
	if legacyRouteGrammar {
		src, err = routeSources(cli.Route)
		src.LegacyFlags = m.RouteFlags
	} else {
		src, err = routeSources(flags)
	}
	if err != nil {
		return fail(stderr, 2, "%v", err)
	}
	table, err := routes.Load(src)
	if err != nil {
		return fail(stderr, exitCode(err), "%v", err)
	}
	maxCalls, maxTokens, maxUSD, capN, err := resumeOverrides(&cli, m)
	if err != nil {
		return fail(stderr, 2, "%v", err)
	}
	// Orphan handling (statechart rule 4): wait for the killed drover's
	// herder mutators before replaying, then end its stale observers, then
	// reap any verify process groups it left recorded (rule 5), so no
	// replayed verify ever runs concurrently with a surviving orphan.
	if err := handleOrphans(m, orphanBound, stderr); err != nil {
		return fail(stderr, 1, "resume refused: %v", err)
	}
	if err := reapOrphanVerifies(runDir, stderr); err != nil {
		return fail(stderr, 1, "resume refused: %v", err)
	}
	// A new --route flag re-keys every call of a model alias whose resolved
	// route changed: the call key hashes the route, so already-settled ok
	// calls re-run under a new key instead of replaying. Warn once the orphans
	// are reaped (the journal is quiescent) and while m still carries the
	// pre-override routes snapshot.
	if len(cli.Route) > 0 {
		routeRekeyNotice(stderr, m, table, runDir)
	}
	// The resume leads its own group and records it before the first dispatch.
	if err := recordProcess(m); err != nil {
		return fail(stderr, 1, "%v", err)
	}
	m.MaxCalls = maxCalls
	m.MaxTokens = maxTokens
	m.MaxUSD = maxUSD
	m.Cap = capN
	if cli.Deadline != "" {
		m.Deadline = deadline.String()
	}
	// The version reflects the run's current semantics without turning on
	// retry or repair mid-run: 4 when the run is repair-capable, 3 when
	// modules are pinned, 2 when budgets are set, 1 otherwise. A resume keeps
	// the fallback lifecycle the run already recorded: a v6 run stays v6, and
	// a pre-v6 run stays pre-v6 — allow_fallback= syntax on a resumed script
	// never upgrades the run, because the run's version is what the runtime
	// fallback gate reads (engineFor sets DisableFallbacks for every pre-v6
	// run), and a resume is not a new run. Persisting an @effort --route
	// override on a pre-v5 run bumps Version to 5 so older binaries refuse to
	// mis-parse the effort suffix. Crossing a lifecycle threshold never
	// silently enables that lifecycle mid-run: NoRetry / NoDirectRepair
	// preserve the run's original semantics across the bump. (The pre-v5
	// literal-'@' saved-flag refusal happens early, above, before any bump
	// path can persist a corrupted grammar: the only bump left for a pre-v5
	// run is the @effort override, which that refusal rejects.)
	resumeHasFallback := m.Version >= metaVersionFallback
	// A dirty-base run keeps its v7 semantics on resume: its base_commit is the
	// snapshot commit every implement() call and the landing base on, and a
	// pre-v7 binary would drop it. A pre-v7 run never upgrades into a dirty
	// base, because resume takes no new snapshot.
	resumeFromDirty := m.Version >= metaVersionFromDirty || m.isDirtyBase()
	// A v8 run keeps its composition semantics on resume: the version is what
	// the engine's composition gate (DisableComposition) reads, and a resume
	// is not a new run, so a pre-v8 run never upgrades into composition even
	// when the script uses compose_tree() -- the engine refuses it at runtime.
	resumeComposed := m.Version >= metaVersionComposed
	want := metaVersionFor(maxTokens, maxUSD, len(m.ModuleHashes) > 0, m.Version >= metaVersionDirectRepair && !m.NoDirectRepair, false, resumeHasFallback, resumeFromDirty, resumeComposed)
	// The per-call deadline= tier is NOT re-scanned on resume: a genuine v9
	// run already recorded version 9 (which `want > m.Version` preserves), and
	// re-deriving it from the stored script would upgrade a pre-v9 run (v3-v8)
	// straight to v9 and silently switch off the older run's own gates
	// (DisableFallbacks, DisableComposition, the pre-v5 route grammar and the
	// land_dag v8 checks). A pre-v9 run resumed by this binary keeps its
	// version and refuses deadline= at call time through the engine's
	// DisableDeadline gate instead.
	if routes.HasPinnedEffort(cli.Route) && want < metaVersionRouteEffort {
		want = metaVersionRouteEffort
	}
	if want > m.Version {
		if m.Version < metaVersionDirectRepair && want >= metaVersionDirectRepair {
			m.NoDirectRepair = true
		}
		if m.Version < metaVersionInfraRetry && want >= metaVersionInfraRetry {
			m.NoRetry = true
		}
		m.Version = want
	}
	m.RouteFlags = flags
	m.Routes = table.Snapshot()
	// The caller's --result-out mirror joins the run's ownership first, so if
	// its cleanup fails the resume exits before touching the canonical
	// <runDir>/result.json: a previously "ok" run must never lose its own
	// result to a refused caller path.
	if err := unlinkStaleOut(resultOut, "result-out"); err != nil {
		return fail(stderr, 1, "%v", err)
	}
	// Unlink any prior result.json (ENOENT ignored) before marking the run
	// running: a failed or interrupted resume must not leave a stale result.
	if err := os.Remove(filepath.Join(runDir, "result.json")); err != nil && !os.IsNotExist(err) {
		return fail(stderr, 1, "removing stale result.json: %v", err)
	}
	// Clear the terminal display summary: a resumed run must not show the
	// prior invocation's counts or elapsed while running or orphaned.
	m.Finished = ""
	m.CallsDone = nil
	m.CallsSeen = nil
	m.CallsFailed = nil
	m.Phases = nil
	m.Status = "running"
	if err := writeMeta(runDir, m); err != nil {
		return fail(stderr, 1, "writing meta.json: %v", err)
	}
	return startAndExecute(invocation{m: m, runDir: runDir, table: table,
		runLim:        runLimits{deadline: deadline, verifyDeadline: verifyDeadline},
		deadlineFloor: deadlineFloor,
		resultOut:     resultOut,
		stateDir:      stateDir, noGlobalCap: cli.NoGlobalCap,
		script: script, argsJSON: argsJSON, modules: modules, noRetry: cli.NoRetry}, stdout, stderr)
}

// routeTarget is the executor/model/profile a call resolves to: two snapshot
// entries name the same target when these three match, whatever their effort
// rule.
type routeTarget struct{ executor, model, profile string }

func entryTarget(e routes.SnapshotEntry) routeTarget {
	return routeTarget{e.Executor, e.Model, e.Profile}
}

func callTarget(r engine.Route) routeTarget {
	return routeTarget{r.Executor, r.Model, r.Profile}
}

// sameRoute reports whether two snapshot entries resolve a call identically:
// the same target and the same effort rule.
func sameRoute(a, b routes.SnapshotEntry) bool {
	return entryTarget(a) == entryTarget(b) && a.Effort == b.Effort && string(a.Efforts) == string(b.Efforts)
}

// passThroughEfforts reports whether a snapshot entry's efforts rule passes
// the requested effort through unchanged: absent (flag entries, routes
// without a map) or a presets list. An efforts map (a JSON object) may remap
// the request to a different executor effort.
func passThroughEfforts(raw json.RawMessage) bool {
	trimmed := strings.TrimSpace(string(raw))
	return trimmed == "" || strings.HasPrefix(trimmed, "[")
}

// routeRekeyNotice warns on stderr when new --route flags changed the
// resolved route of a model alias that already has terminally settled calls:
// the call key hashes the route (executor, model, profile, effort), so those
// calls re-run under a new key instead of replaying. Best-effort only: an
// unreadable snapshot or journal stays silent, and aliases are visited in
// sorted order so the output is deterministic. The caller holds the run lock
// and m still carries the pre-override snapshot.
func routeRekeyNotice(stderr io.Writer, m *meta, table *routes.Table, runDir string) {
	oldSnap, err := routes.ReadSnapshot(m.Routes)
	if err != nil || len(oldSnap) == 0 {
		return
	}
	newSnap, err := routes.ReadSnapshot(table.Snapshot())
	if err != nil {
		return
	}
	states, err := engine.ReadState(runDir)
	if err != nil {
		return
	}
	for _, alias := range slices.Sorted(maps.Keys(oldSnap)) {
		o := oldSnap[alias]
		n, ok := newSnap[alias]
		if !ok || sameRoute(o, n) {
			continue
		}
		count, ambiguous := rekeyCount(states, alias, o, n)
		if count == 0 {
			continue
		}
		verb := "will re-run"
		if ambiguous || sharedRouteTarget(oldSnap, alias, o) {
			verb = "may re-run"
		}
		fmt.Fprintf(stderr, "drover: --route override changes key for %d settled call(s) on %s; they %s\n", count, alias, verb)
	}
}

// rekeyCount counts the settled calls that resolved through the old entry o and
// re-key under the alias's new entry n, and reports whether the count is only
// potential: the journal records a call's resolved route, never the requested
// alias or effort, so unpinning an effort rule and counting a spilled call both
// make the rerun a maybe.
func rekeyCount(states []engine.CallState, alias string, o, n routes.SnapshotEntry) (count int, ambiguous bool) {
	// A call whose resolved route already matches the new entry — effective
	// effort included — keeps its key and replays, so it is skipped: a new
	// @effort pin re-keys unless it equals the resolved effort, while an
	// unpinned new entry passes the requested effort through, which equals the
	// resolved effort exactly when the old rule did too (no pin, no efforts
	// map). An old efforts map may have remapped the request.
	newTarget, oldTarget := entryTarget(n), entryTarget(o)
	effortKnown := o.Effort != "" || !passThroughEfforts(o.Efforts)
	ambiguous = oldTarget == newTarget && n.Effort == "" && effortKnown
	rekeys := func(cs engine.Route) bool {
		if callTarget(cs) != newTarget {
			return true
		}
		if n.Effort != "" {
			return cs.Effort != n.Effort
		}
		return effortKnown
	}
	for _, cs := range states {
		switch cs.Status {
		case engine.StatusOK, engine.StatusSchemaNull, engine.StatusVerifyFailed:
		case engine.StatusFailed, engine.StatusUnresolved:
			continue
		default:
			continue
		}
		if callTarget(cs.Route) != oldTarget {
			continue
		}
		if o.Effort != "" && cs.Route.Effort != o.Effort {
			continue
		}
		// A spilled call's replay key hashed its PRIMARY route, not the chosen
		// fallback route the journal records: rerouting the fallback alias
		// itself never re-keys the call, so it is not counted against that
		// alias's notice.
		if cs.ChosenAlias == alias {
			continue
		}
		if !rekeys(cs.Route) {
			continue
		}
		// A spilled call counted against a different alias is ambiguous: the
		// journal never records which alias's route its key hashed.
		if cs.ChosenAlias != "" {
			ambiguous = true
		}
		count++
	}
	return count, ambiguous
}

// sharedRouteTarget reports whether another alias in the old snapshot resolved
// to the same target as o, making the settled-call count for this alias
// ambiguous.
func sharedRouteTarget(snap map[string]routes.SnapshotEntry, alias string, o routes.SnapshotEntry) bool {
	for other, e := range snap {
		if other != alias && entryTarget(e) == entryTarget(o) {
			return true
		}
	}
	return false
}

// invocation is one accepted run or resume, ready to execute: both commands
// build one value, so the engine setup, the live view and the run loop read one
// owner instead of a ten-parameter call.
type invocation struct {
	m             *meta
	runDir        string
	table         *routes.Table
	runLim        runLimits
	script        []byte
	argsJSON      []byte
	modules       map[string][]byte
	scriptRootDir string
	stateDir      string
	noGlobalCap   bool
	live          liveOpts
	noRetry       bool
	// resultOut is --result-out: the caller's atomic result mirror, written on
	// the same terminal condition as <runDir>/result.json. Empty writes
	// nothing.
	resultOut string
	// deadlineFloor is the explicit `drover resume --deadline D` override: it
	// raises every call's effective deadline to at least D for this invocation
	// without weakening a call whose script asked for a larger budget. Zero
	// for every `drover run` and for a resume that passed no flag.
	deadlineFloor time.Duration
	pool          *limitsContext // built by startAndExecute, which owns its warning
}

// engineFor builds the herder backend and the engine config. startAndExecute
// installs the live view into engCfg.Progress once the view exists. lim is the
// optional per-model slot pool (nil when scheduling is unconfigured or
// --no-global-cap disabled it): it feeds engine.Config.Limiter and herder's
// OnRateLimit cooldown callback. noRetry disables the bounded in-session
// infra retry for this invocation (--no-retry); the retry is otherwise
// enabled only for runs whose version carries it (v5+), so a legacy v1-v4
// resume keeps its exact semantics.
func engineFor(inv invocation) (*herder.Backend, engine.Config) {
	m, runDir, table, runLim, lim := inv.m, inv.runDir, inv.table, inv.runLim, inv.pool
	verifyCap := m.VerifyCap
	if verifyCap <= 0 {
		verifyCap = 1
	}
	hcfg := herder.Config{
		Bin: m.HerderBin, Repo: m.Repo, StateDir: m.HerderStateDir, RunID: m.RunID, RunDir: runDir,
		ExpectedHead: m.Pin.Head, Deadline: runLim.deadline,
		VerifyDeadline: runLim.verifyDeadline, VerifyCap: verifyCap, BootID: m.BootID,
	}
	if lim != nil {
		hcfg.OnRateLimit = lim.RecordRateLimit
	}
	backend := herder.New(hcfg, func(ctx context.Context) error { return checkout.Verify(ctx, m.Repo, m.Pin) })
	cfg := engine.Config{
		RunDir: runDir, WorkDir: m.Repo, Cap: m.Cap, MaxCalls: m.MaxCalls,
		MaxTokens: m.MaxTokens, MaxUSD: m.MaxUSD,
		// BaseSHA is the commit every implement() call's worktree is cut from:
		// the dirty snapshot commit for a --from-dirty run, else the pinned
		// HEAD. herder still receives Pin.Head as --expected-head, so it
		// proves the checkout itself has not moved while the packet builds on
		// the snapshot.
		BaseSHA: m.baseSHA(),
		// CleanTracks refuses a dirty tracked main checkout, but only when a
		// direct implement() call actually dispatches: review-only runs and
		// fully replayed resumes keep allowing dirty working trees. A
		// dirty-base run is dirty by construction, so it opts out: its own
		// pin (Verify, still wired below) is what keeps the checkout honest.
		CleanTracks: directCleanTracks(m),
		Exec:        backend, Routes: table,
		Modules: inv.modules,
		// DirectRepair is the v4 lifecycle: only a v4+ run whose script calls
		// implement() (and was not bumped solely for v5 @effort grammar) may
		// repair a failed verification, so legacy v1/v2/v3 resumes keep
		// settling verify_failed the way they always did.
		DirectRepair: m.Version >= metaVersionDirectRepair && !m.NoDirectRepair,
		// Fallback spillover is v6 semantics: a pre-v6 run must never write a
		// chosen_alias dispatch line into its journal, even when a call
		// reaches allow_fallback through an indirect **kwargs splat the
		// static gate cannot see.
		DisableFallbacks: m.Version < metaVersionFallback,
		// CallDeadline lets the engine check the remaining-deadline floor
		// before launching an infra retry; it is the same value the backend
		// counts its waits from. A call with its own deadline= overrides it,
		// and CallDeadlineFloor (`drover resume --deadline D`) raises both.
		CallDeadline:      runLim.deadline,
		CallDeadlineFloor: inv.deadlineFloor,
		// Composition is v8 semantics: a pre-v8 run refuses compose_tree()
		// and base= at runtime, so an indirect call can never compose into a
		// run an older binary would then read.
		DisableComposition: m.Version < metaVersionComposed,
		// The per-call deadline= option is v9 semantics: a pre-v9 run refuses
		// it at runtime, so a resumed legacy run can never accept a deadline=
		// through an indirect **kwargs call the static gate cannot see.
		DisableDeadline: m.Version < metaVersionDeadline,
		Compose:         composeTree(m),
		EnsureComposed: func(ctx context.Context, rec engine.ComposedTree, packPath string) error {
			return ensureComposedInRepo(ctx, m.Repo, runDir, rec, packPath)
		},
	}
	if m.Version >= metaVersionInfraRetry && !m.NoRetry && !inv.noRetry {
		cfg.MaxInfraRetries = 2
	}
	if lim != nil {
		cfg.Limiter = lim
	}
	if inv.modules != nil {
		// Module-bearing runs resolve @drover/ specifiers through the
		// embedded lookup and ./relative.star specifiers against the
		// script's root directory. On resume the modules come from verified
		// snapshots, so the lookup is a harmless fallback.
		cfg.ModuleLookup = moduleLookup()
		cfg.ScriptRootDir = inv.scriptRootDir
	}
	return backend, cfg
}

// directCleanTracks returns the engine's CleanTracks gate: RequireCleanTracked
// for a clean-base run, nil for a dirty-base one whose checkout is dirty by
// construction (its pin still decides whether the checkout moved).
func directCleanTracks(m *meta) func(context.Context) error {
	if m.isDirtyBase() {
		return nil
	}
	return func(ctx context.Context) error { return checkout.RequireCleanTracked(ctx, m.Repo) }
}

// startAndExecute builds the backend, starts the live stderr view, and executes.
// The backend comes first so its InFlight callback is installed before the
// view's goroutine starts; the deferred Close is a no-op safety net because
// execute closes the view itself before any final output.
func startAndExecute(inv invocation, stdout, stderr io.Writer) int {
	// A failed gateway limit fetch is one non-fatal warning, never a stop: the
	// invocation keeps going with whatever [limits.<model>] entries apply.
	// --no-global-cap disables the cross-run slot pool for it alone.
	pool := newLimitsFor(inv.table, inv.stateDir, inv.noGlobalCap)
	if pool != nil && pool.Warning() != "" && !inv.live.Quiet {
		fmt.Fprintf(stderr, "drover: warning: gateway limits unavailable: %s\n", pool.Warning())
	}
	inv.pool = pool
	backend, engCfg := engineFor(inv)
	view := newLiveView(stderr, inv.runDir, inv.m.RunID, backend.InFlight, inv.live)
	defer view.Close()
	engCfg.Progress = view
	return execute(inv, backend, engCfg, stdout, view)
}

// execute runs the engine with signal handling: 0 with the result JSON on
// stdout and in result.json, 3 when the workflow finished but calls settled
// failed during this invocation, 1 on a workflow error, 130 on interrupt
// after printing the in-flight herder runs. The live view is closed as soon
// as the engine returns, before any final output: on a shared TTY the
// deferred lift would otherwise erase the result printed below the block,
// and in plain mode the flushed transitions must precede the drover: exit
// summary. A closed view passes writes through to the underlying writer.
// Every write here is an error or exit summary, so it goes through the
// view's error writer and prints even under --quiet.
func execute(inv invocation, backend *herder.Backend, engCfg engine.Config, stdout io.Writer, view *liveView) int {
	stderr := view.errWriter()
	runDir, m := inv.runDir, inv.m
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	sig := make(chan os.Signal, 2)
	signal.Notify(sig, syscall.SIGINT)
	defer signal.Stop(sig)
	// done closes when execute returns, so the watcher goroutine can never
	// outlive the run: without it, signal.Stop leaves the goroutine blocked on
	// <-sig forever (a leak per run). The first wait also watches ctx.Done():
	// the run's own cancel (a workflow error or a finished run) ends the watcher
	// too. The second wait does NOT watch ctx.Done() — the first SIGINT cancels
	// ctx itself, and a second signal must still exit 130 at once.
	done := make(chan struct{})
	defer close(done)
	go func() {
		select {
		case <-sig:
			cancel() // first SIGINT: a pause; running workers continue
		case <-ctx.Done():
			return
		case <-done:
			return
		}
		select {
		case <-sig:
			os.Exit(130) // second SIGINT: exit at once
		case <-done:
		}
	}()
	// finish persists the final status and returns the exit code: a meta write
	// failure is reported and upgrades 0 to 1 but never masks a non-zero code.
	finish := func(status string, code int) int {
		stampTerminalSummary(runDir, m)
		if err := setStatus(runDir, m, status); err != nil {
			fmt.Fprintf(stderr, "drover: writing meta.json: %v\n", err)
			if code == 0 {
				return 1
			}
		}
		return code
	}
	interrupted := func() int {
		ids := backend.InFlight()
		for _, id := range ids {
			fmt.Fprintf(stderr, "drover: herder run %s still in flight\n", id)
		}
		fmt.Fprintf(stderr, "drover: interrupted; drover resume %s collects them; herder stop <id> ends them\n", m.RunID)
		return finish("interrupted", 130)
	}
	// The per-key journal view before the run, under the run lock the caller
	// holds: exit 3 counts only keys that settle failed during this invocation.
	before, err := engine.ReadState(runDir)
	if err != nil {
		return fail(stderr, 1, "reading journal: %v", err)
	}
	result, err := engine.Run(ctx, engCfg, inv.script, m.ScriptName, inv.argsJSON)
	// Close the live view before any final output (see the doc comment).
	view.Close()
	if err != nil {
		if ctx.Err() != nil {
			// An interrupt landing after a real workflow error keeps its
			// cause: print it before the pause guidance.
			if !errors.Is(err, context.Canceled) {
				fmt.Fprintf(stderr, "drover: %s\n", err)
			}
			return interrupted()
		}
		fmt.Fprintf(stderr, "drover: %s\n", err)
		return finish("error", 1)
	}
	// A cancellation observed when the engine returns successfully still
	// exits 130: script-only work after the last call never checks the
	// context, so the engine can finish normally under a cancelled one.
	if ctx.Err() != nil {
		return interrupted()
	}
	if err := atomicfile.Write(filepath.Join(runDir, "result.json"), result, 0o644); err != nil {
		fmt.Fprintf(stderr, "drover: writing result.json: %v\n", err)
		return finish("error", 1)
	}
	fmt.Fprintln(stdout, string(result))
	after, err := engine.ReadState(runDir)
	if err != nil {
		return fail(stderr, 1, "reading journal: %v", err)
	}
	// Exit 3: the workflow finished but a key settled failed during this
	// invocation — a new key, an advanced attempt, or an attempt open at
	// start — or holds a terminal verify_failed, which counts even when it
	// settled in an earlier invocation and this run only replayed it. A key
	// failed in an earlier invocation (a route change re-dispatches under a
	// new key) is not retried and does not count.
	failed, verifyFailed := exitFailures(before, after)
	code := 0
	if len(failed) > 0 || len(verifyFailed) > 0 {
		for _, p := range failed {
			fmt.Fprintf(stderr, "drover: %s settled failed; drover resume %s retries them\n", p, m.RunID)
		}
		for _, p := range verifyFailed {
			fmt.Fprintf(stderr, "drover: %s settled verify_failed: terminal verification failure; inspect the worktree and run drover status %s (not retried on resume)\n", p, m.RunID)
		}
		code = 3
	}
	// The caller's --result-out mirror is written on exactly this terminal
	// condition (never on an error, a usage refusal or an interrupt). Its own
	// write failure upgrades a 0 to 1 and never masks the 3.
	code = writeResultOut(inv.resultOut, result, stderr, code)
	return finish("ok", code)
}

// stampTerminalSummary records the terminal display summary in m before the
// final meta.json write: finish time plus the CALLS rollup, so ls shows real
// counts and elapsed without opening the journal. Best-effort: a journal read
// failure still records Finished and leaves the counts unset.
func stampTerminalSummary(runDir string, m *meta) {
	m.Finished = time.Now().UTC().Format(time.RFC3339Nano)
	states, err := engine.ReadState(runDir)
	if err != nil {
		return
	}
	done, seen, failed := rollupCalls(states)
	m.CallsDone, m.CallsSeen, m.CallsFailed = &done, &seen, &failed
	m.Phases = rollupPhases(states)
}

// rollupPhases projects the per-phase terminal rollup from the per-key
// states: one headline attempt per path, grouped by phase name ("" renders as
// "(default)"), ordered by each phase's earliest dispatch so the list follows
// the run the way a reader saw it. Complete means every headline call in the
// phase settled ok or schema_null: at least one call, none failed, none open.
func rollupPhases(states []engine.CallState) []metaPhase {
	headline := headlineCalls(states)
	// Walk the headline states in dispatch order (path as the tie-break) so
	// phases appear in earliest-dispatch order and equal timestamps order
	// deterministically.
	heads := slices.Collect(maps.Values(headline))
	slices.SortFunc(heads, func(a, b engine.CallState) int {
		if c := a.Dispatched.Compare(b.Dispatched); c != 0 {
			return c
		}
		if c := strings.Compare(a.Path, b.Path); c != 0 {
			return c
		}
		return strings.Compare(a.Key, b.Key)
	})
	// byName stores the slice index, never a pointer into out: appending a new
	// phase reallocates out, which would leave earlier phases' pointers aimed
	// at the old backing array and drop their counts.
	byName := map[string]int{}
	var out []metaPhase
	for _, cs := range heads {
		name := cs.Phase
		if name == "" {
			name = "(default)"
		}
		i, ok := byName[name]
		if !ok {
			out = append(out, metaPhase{Name: name})
			i = len(out) - 1
			byName[name] = i
		}
		p := &out[i]
		p.Seen++
		switch settleOutcomeOf(cs.Status) {
		case settleSuccess:
			p.Done++
		case settleBad:
			p.Failed++
		case settleNone:
		}
	}
	for i := range out {
		out[i].Complete = out[i].Seen > 0 && out[i].Done == out[i].Seen && out[i].Failed == 0
	}
	return out
}

// settleOutcome buckets one settled status for the count rollups: ok and
// schema_null succeeded, failed/verify_failed/unresolved are bad news, an open
// attempt counts in neither.
type settleOutcome uint8

const (
	settleNone settleOutcome = iota
	settleSuccess
	settleBad
)

// settleOutcomeOf classifies one per-key status, so the phase rollup and the
// CALLS summary can never disagree about which statuses are failures.
func settleOutcomeOf(st engine.Status) settleOutcome {
	switch st {
	case engine.StatusOK, engine.StatusSchemaNull:
		return settleSuccess
	case engine.StatusFailed, engine.StatusVerifyFailed, engine.StatusUnresolved:
		return settleBad
	}
	return settleNone
}

// rollupCalls projects the CALLS summary from the per-key states: one headline
// attempt per path, seen counting every headline, done the ok/schema_null
// settles, failed the failed/verify_failed/unresolved ones.
func rollupCalls(states []engine.CallState) (done, seen, failed int) {
	for _, cs := range headlineCalls(states) {
		seen++
		switch settleOutcomeOf(cs.Status) {
		case settleSuccess:
			done++
		case settleBad:
			failed++
		case settleNone:
		}
	}
	return done, seen, failed
}

// headlineCalls reduces the per-key states to one headline attempt per path,
// the latest as laterAttempt orders them.
func headlineCalls(states []engine.CallState) map[string]engine.CallState {
	headline := make(map[string]engine.CallState, len(states))
	for _, cs := range states {
		if h, ok := headline[cs.Path]; !ok || laterAttempt(cs, h) {
			headline[cs.Path] = cs
		}
	}
	return headline
}

// failedDuring returns the sorted paths whose key settled failed during this
// invocation, comparing the per-key views read before and after the run under
// the run lock. schema_null is not a failure.
func failedDuring(before, after []engine.CallState) []string {
	prior := make(map[string]engine.CallState, len(before))
	for _, cs := range before {
		prior[cs.Key] = cs
	}
	var out []string
	for _, cs := range after {
		if cs.Status != engine.StatusFailed {
			continue
		}
		if b, ok := prior[cs.Key]; ok && b.Attempt == cs.Attempt && b.Status != "" {
			continue // already settled before this invocation
		}
		out = append(out, cs.Path)
	}
	slices.Sort(out)
	return out
}

// exitFailures splits the finished run's per-key states into the paths that
// settled failed during this invocation (a resume retries them) and the
// paths whose headline (latest) attempt holds a terminal verify_failed, which
// counts even when it settled in an earlier invocation and this run only
// replayed their receipts. A superseded verify_failed key — an older attempt
// of a path whose latest attempt settled ok after a reroute — does not count:
// status hides it, and the exit code must follow the headline like status does.
func exitFailures(before, after []engine.CallState) (failed, verifyFailed []string) {
	failed = failedDuring(before, after)
	headline := map[string]engine.CallState{}
	for _, cs := range after {
		h, ok := headline[cs.Path]
		if !ok || laterAttempt(cs, h) {
			headline[cs.Path] = cs
		}
	}
	for _, cs := range headline {
		if cs.Status == engine.StatusVerifyFailed {
			verifyFailed = append(verifyFailed, cs.Path)
		}
	}
	slices.Sort(verifyFailed)
	return failed, verifyFailed
}

// runArgsVals converts the parsed runCLI to the map shape buildArgs expects.
func runArgsVals(cli runCLI) map[string][]string {
	vals := map[string][]string{}
	if cli.Args != "" {
		vals["args"] = []string{cli.Args}
	}
	if len(cli.Arg) > 0 {
		vals["arg"] = cli.Arg
	}
	if len(cli.ArgJSON) > 0 {
		vals["arg-json"] = cli.ArgJSON
	}
	return vals
}

// stripControls removes nonprinting control characters (C0, DEL, C1) from s.
// Titles derive from repository-controlled args, so this boundary keeps a
// supplied ESC or BEL from reaching a terminal as an escape sequence in
// status and run history; JSON output escapes controls anyway.
func stripControls(s string) string {
	return strings.Map(func(r rune) rune {
		if unicode.IsControl(r) {
			return -1
		}
		return r
	}, s)
}

// stripTerminalEscapes neutralizes terminal control sequences in s: ANSI CSI
// sequences (ESC [ ... final byte) and OSC sequences (ESC ] ... terminated by
// BEL or ESC \) are removed whole, a bare ESC is dropped, and every remaining
// C0/DEL/C1 control character is deleted. Check output captured from a
// subprocess is repository-controlled text, so this boundary keeps a supplied
// escape sequence from reaching the terminal through status output; printable
// text, including UTF-8, passes through unchanged. An unterminated sequence at
// the end of the string drops the rest of it (fail closed).
func stripTerminalEscapes(s string) string {
	var b strings.Builder
	b.Grow(len(s))
	for i := 0; i < len(s); {
		if s[i] == 0x1b {
			switch {
			case i+1 < len(s) && s[i+1] == '[':
				// CSI: skip to the final byte (0x40-0x7e).
				i += 2
				for i < len(s) {
					c := s[i]
					i++
					if c >= 0x40 && c <= 0x7e {
						break
					}
				}
			case i+1 < len(s) && s[i+1] == ']':
				// OSC: skip to BEL or the ST terminator (ESC \).
				i += 2
				for i < len(s) {
					if s[i] == 0x07 {
						i++
						break
					}
					if s[i] == 0x1b && i+1 < len(s) && s[i+1] == '\\' {
						i += 2
						break
					}
					i++
				}
			default:
				i++ // bare ESC: drop it
			}
			continue
		}
		r, size := utf8.DecodeRuneInString(s[i:])
		if unicode.IsControl(r) {
			i += size
			continue
		}
		b.WriteRune(r)
		i += size
	}
	return b.String()
}

// sanitizeTerminalText neutralizes terminal escape sequences in one
// human-readable check output field while keeping its intentional line
// breaks: stripTerminalEscapes deletes every control character including
// '\n', so it runs per line and the newlines are restored between them.
func sanitizeTerminalText(s string) string {
	lines := strings.Split(s, "\n")
	for i, ln := range lines {
		lines[i] = stripTerminalEscapes(ln)
	}
	return strings.Join(lines, "\n")
}

// titleLine sanitizes one raw title candidate for storage and terminal
// display: whitespace flattens to single spaces first (a newline becomes a
// space, not a deletion), then the remaining nonprinting controls are
// stripped so no terminal escape sequence survives, then the result is
// capped at max runes with an ellipsis.
func titleLine(s string, max int) string {
	return oneLine(stripControls(strings.Join(strings.Fields(s), " ")), max)
}

// deriveRunTitle picks the run's human title, first match wins:
//  1. the explicit --title (trimmed, single-line, capped at 80 runes)
//  2. args["title"], a non-empty string (same treatment as --title)
//  3. args["target"]: its first line, cut to the clause before any "(" or ":",
//     capped at 72 runes
//  4. args["packets"]: the workflow display name plus the comma-joined packet
//     ids, capped at 72 runes
//  5. args["id"], a flat non-empty string (capped at 72 runes)
//  6. args["prompt"]: its sanitized first line (capped at 72 runes)
//  7. "" — the UI then shows the bare workflow name
//
// The title is additive display metadata: it never gates execution, so a
// malformed args document simply yields no derived title.
func deriveRunTitle(flag, scriptName string, argsJSON []byte) string {
	if t := titleLine(flag, 80); t != "" {
		return t
	}
	var args map[string]any
	if err := json.Unmarshal(argsJSON, &args); err != nil {
		return ""
	}
	if s, ok := args["title"].(string); ok {
		if t := titleLine(s, 80); t != "" {
			return t
		}
	}
	if s, ok := args["target"].(string); ok && s != "" {
		line := s
		if i := strings.IndexByte(line, '\n'); i >= 0 {
			line = line[:i]
		}
		cut := len(line)
		for _, c := range []byte{'(', ':'} {
			if i := strings.IndexByte(line, c); i >= 0 && i < cut {
				cut = i
			}
		}
		if t := titleLine(line[:cut], 72); t != "" {
			return t
		}
	}
	if list, ok := args["packets"].([]any); ok && len(list) > 0 {
		var ids []string
		for _, el := range list {
			switch v := el.(type) {
			case string:
				ids = append(ids, v)
			case map[string]any:
				if id, ok := v["id"].(string); ok && id != "" {
					ids = append(ids, id)
				}
			}
		}
		if len(ids) > 0 {
			return titleLine(workflowDisplayName(scriptName)+": "+strings.Join(ids, ", "), 72)
		}
	}
	if s, ok := args["id"].(string); ok && s != "" {
		if t := titleLine(s, 72); t != "" {
			return t
		}
	}
	if s, ok := args["prompt"].(string); ok && s != "" {
		line := s
		if i := strings.IndexByte(line, '\n'); i >= 0 {
			line = line[:i]
		}
		if t := titleLine(line, 72); t != "" {
			return t
		}
	}
	return ""
}
