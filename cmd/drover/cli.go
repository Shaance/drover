package main

import (
	"fmt"
	"io"
	"strings"

	"github.com/alecthomas/kong"
)

// cli.go holds the kong grammar for every drover subcommand and the shared
// parsing pipeline. All value flags are stringly typed in the grammar;
// validation (integer ranges, USD literals, durations) happens after parsing
// so error messages and exit codes match the legacy behavior exactly.
//
// The pipeline per command is:
//  1. detectHelp scans args for -h/--help that is not another flag's value.
//  2. preProcessArgs rewrites `--flag value` to `--flag=value` for known
//     value flags, so kong never pops a bare token that looks like a flag
//     (this is what lets `--route --help` pass --help through as a value).
//     It also rejects repeated single-valued flags and empty values.
//  3. kong.Parse handles unknown flags, bool flags, and positional binding.
//
// Each subcommand parser is built from its own grammar struct with
// kong.Name("drover <cmd>"), so help shows the full command path.

// --- Command grammars ---

type runCLI struct {
	Script         string   `arg:"" help:"Script path or built-in name."`
	Args           string   `name:"args" help:"JSON/TOML args file, or - for stdin."`
	Arg            []string `name:"arg" sep:"none" help:"Literal string argument k=v (repeatable)."`
	ArgJSON        []string `name:"arg-json" sep:"none" help:"JSON argument k=<json> (repeatable)."`
	Title          string   `name:"title" help:"Human run title (default: derived from the args)."`
	Repo           string   `name:"repo" help:"Repository directory."`
	Route          []string `name:"route" sep:"none" help:"Route model=executor:model[@effort] (repeatable)."`
	MaxCalls       string   `name:"max-calls" help:"Maximum dispatches across resumes (default 200; 0 means unlimited)."`
	MaxTokens      string   `name:"max-tokens" help:"Maximum tokens across resumes (0: unlimited)."`
	MaxUSD         string   `name:"max-usd" help:"Maximum USD spend across resumes (0: unlimited)."`
	Cap            string   `name:"cap" help:"Concurrent call cap (1..32, default 8)."`
	Deadline       string   `name:"deadline" help:"Bounds each call (default 60m)."`
	VerifyCap      string   `name:"verify-cap" help:"Concurrent verify cap (default 1)."`
	VerifyDeadline string   `name:"verify-deadline" help:"Bounds each herder verify (default 10m)."`
	Plain          bool     `name:"plain" help:"Disable ANSI TUI redraws and emit plain line-oriented progress."`
	Quiet          bool     `name:"quiet" short:"q" help:"Suppress progress output on stderr (errors still print)."`
	NoGlobalCap    bool     `name:"no-global-cap" help:"Ignore the per-model cross-run slot pool for this invocation."`
	NoRetry        bool     `name:"no-retry" help:"Disable the bounded in-session infra retry for this run."`
	FromDirty      bool     `name:"from-dirty" help:"Snapshot an uncommitted dirty working tree into the Git object database as the base for implement() calls."`
	Check          bool     `name:"check" help:"Preflight only: validate the script, args and routes without creating a run directory."`
	JSON           bool     `name:"json" help:"JSON output (with --check: structured preflight result)."`
}

type workflowsCLI struct {
	Name *string `arg:"" optional:"" help:"Workflow name to describe (prints its header contract)."`
	Repo string  `name:"repo" help:"Repository directory."`
	JSON bool    `name:"json" help:"JSON output."`
}

type lsCLI struct {
	Running bool   `name:"running" help:"Show only live runs."`
	Repo    string `name:"repo" help:"Filter by canonical repo path."`
	Limit   string `name:"limit" help:"Max recent finished runs (default 10)."`
	All     bool   `name:"all" help:"Show every run."`
	JSON    bool   `name:"json" help:"JSON output."`
}

type resumeCLI struct {
	Run       string   `arg:"" help:"Run ID."`
	Route     []string `name:"route" sep:"none" help:"Route override (repeatable)."`
	Cap       string   `name:"cap" help:"Concurrent call cap override (1..32)."`
	MaxCalls  string   `name:"max-calls" help:"Maximum dispatches across resumes."`
	MaxTokens string   `name:"max-tokens" help:"Maximum tokens across resumes."`
	MaxUSD    string   `name:"max-usd" help:"Maximum USD spend across resumes."`
	Deadline  string   `name:"deadline" help:"Override per-call deadline for this resume (e.g. 60m)."`
	// NoGlobalCap is per-invocation only and never persisted in meta.json:
	// it disables the cross-run per-model slot pool for this resume.
	NoGlobalCap bool `name:"no-global-cap" help:"Ignore the per-model cross-run slot pool for this invocation."`
	// NoRetry is per-invocation only and never persisted in meta.json: it
	// disables the bounded in-session infra retry for this resume.
	NoRetry bool `name:"no-retry" help:"Disable the bounded in-session infra retry for this resume."`
}

type limitsCLI struct {
	Refresh bool `name:"refresh" help:"Force a fresh gateway /model/info fetch."`
	JSON    bool `name:"json" help:"JSON output."`
}

type statusCLI struct {
	Run      *string `arg:"" optional:"" help:"Run ID (omit for the multi-run live view)."`
	Watch    bool    `name:"watch" short:"w" help:"Follow the run live."`
	All      bool    `name:"all" help:"Expand completed phases in watch mode."`
	JSON     bool    `name:"json" help:"Machine-readable snapshot."`
	Interval string  `name:"interval" help:"Watch repaint interval (default 2s)."`
	Verbose  bool    `name:"verbose" short:"v" help:"Full legacy output (routes, paths, request IDs)."`
	Repo     string  `name:"repo" help:"Filter the multi-run view to one repository directory."`
	Compact  bool    `name:"compact" help:"Force compact single-line summary format even on non-TTY output."`
}

type routesCLI struct {
	Route []string `name:"route" sep:"none" help:"Route model=executor:model[@effort] preview override (repeatable)."`
	JSON  bool     `name:"json" help:"JSON output."`
}

type resultCLI struct {
	Run *string `arg:"" optional:"" help:"Run ID (omit when exactly one run is live)."`
}

type logsCLI struct {
	Run    *string `arg:"" optional:"" help:"Run ID (omit when exactly one run is live)."`
	Call   string  `name:"call" help:"Call ID, path or label (required)."`
	Tail   string  `name:"tail" help:"Number of output lines (1..1000, default 40)."`
	Report bool    `name:"report" help:"Show the settled report."`
	Diff   bool    `name:"diff" help:"Show the worktree diff."`
}

type webCLI struct {
	Port   string `name:"port" help:"Loopback port to bind (default 0: pick a free port)."`
	NoOpen bool   `name:"no-open" help:"Do not open the dashboard in a browser."`
}

type reverifyCLI struct {
	Run            string   `arg:"" help:"Run ID."`
	Packet         string   `name:"packet" help:"Packet id or path to re-verify (required)."`
	AddPath        []string `name:"add-path" sep:"none" help:"Extra allowed path prefix for the re-verify (repeatable)."`
	Check          []string `name:"check" sep:"none" help:"Override verify check command (repeatable)."`
	VerifyDeadline string   `name:"verify-deadline" help:"Bounds the herder verify (default: run's verify_deadline)."`
	JSON           bool     `name:"json" help:"JSON output."`
}

type landCLI struct {
	Run          string   `arg:"" help:"Run ID."`
	Packet       []string `name:"packet" sep:"none" help:"Packet ID (repeatable)."`
	Into         string   `name:"into" help:"Target branch."`
	Commit       bool     `name:"commit" help:"Land one commit per packet."`
	Squash       bool     `name:"squash" help:"Land one combined commit."`
	Message      string   `name:"message" short:"m" help:"Custom commit message for --squash or single-packet --commit."`
	CreateBranch bool     `name:"create-branch" help:"Create the target branch."`
	Verify       bool     `name:"verify" help:"Force combined verification."`
	NoVerify     bool     `name:"no-verify" help:"Skip combined verification."`
	Clean        bool     `name:"clean" help:"Run herder clean per landed packet."`
	DryRun       bool     `name:"dry-run" help:"Print the plan only."`
	AllowDrift   bool     `name:"allow-drift" help:"Allow target drift."`
	JSON         bool     `name:"json" help:"JSON output."`
}

// cliRoot is the unified grammar used for root help generation only.
// The Help field exists purely for display: root-level -h/--help is handled
// in run() before any kong parsing, so this flag is never populated.
type cliRoot struct {
	Help      bool         `name:"help" short:"h" help:"Show context-sensitive help."`
	Run       runCLI       `cmd:"" name:"run" help:"Run a workflow script."`
	Workflows workflowsCLI `cmd:"" name:"workflows" help:"List available workflows."`
	Ls        lsCLI        `cmd:"" name:"ls" help:"List runs."`
	Resume    resumeCLI    `cmd:"" name:"resume" help:"Resume a run."`
	Status    statusCLI    `cmd:"" name:"status" help:"Show run status."`
	Result    resultCLI    `cmd:"" name:"result" help:"Print a finished run's result."`
	Logs      logsCLI      `cmd:"" name:"logs" help:"Show a call's output."`
	Land      landCLI      `cmd:"" name:"land" help:"Land verified packets."`
	Reverify  reverifyCLI  `cmd:"" name:"reverify" help:"Re-run herder verify on a failed packet's worktree."`
	Limits    limitsCLI    `cmd:"" name:"limits" help:"Show per-model concurrency limits and live slots."`
	Routes    routesCLI    `cmd:"" name:"routes" help:"Show the resolved routing table (offline)."`
	Rm        rmCLI        `cmd:"" name:"rm" help:"Remove finished run directories."`
	Gc        gcCLI        `cmd:"" name:"gc" help:"Prune old finished run directories."`
	Web       webCLI       `cmd:"" name:"web" help:"Serve the read-only localhost dashboard."`
}

// --- Kong parser construction ---

const appDescription = "Deterministic, resumable Starlark workflow runner for coding agents"

// newKong builds a kong parser for target (a pointer to a command struct or
// cliRoot). Default help is disabled: help is detected by detectHelp before
// parsing so it wins over every other error and --help can flow through as
// another flag's value. For a subcommand parser, cmdName sets the display
// name to "drover <cmd>" so help shows the full command path.
func newKong(target any, cmdName string, stdout, stderr io.Writer) (*kong.Kong, error) {
	name := "drover"
	if cmdName != "" {
		name = "drover " + cmdName
	}
	return kong.New(target,
		kong.Name(name),
		kong.Description(appDescription),
		kong.Writers(stdout, stderr),
		kong.Exit(func(int) {}),
		kong.NoDefaultHelp(),
		kong.ConfigureHelp(kong.HelpOptions{Compact: true, Summary: true}),
	)
}

// flagMeta holds the parsing metadata derived from a kong model.
type flagMeta struct {
	valueFlags map[string]bool   // flags taking a separate value
	repeatable map[string]bool   // slice flags that may repeat
	boolFlags  map[string]bool   // bool flags (--flag, --flag=true|false)
	shortFlags map[string]string // short char -> canonical long flag name
}

// buildFlagMeta extracts parsing metadata from a kong model's root node.
// For a per-command parser the command struct IS the root, so its flags are
// directly on k.Model.Node.
func buildFlagMeta(k *kong.Kong) *flagMeta {
	m := &flagMeta{
		valueFlags: map[string]bool{},
		repeatable: map[string]bool{},
		boolFlags:  map[string]bool{},
		shortFlags: map[string]string{},
	}
	for _, f := range k.Model.Node.Flags {
		if f.Short != 0 {
			m.shortFlags[string(f.Short)] = f.Name
		}
		if f.IsBool() {
			m.boolFlags[f.Name] = true
		} else {
			m.valueFlags[f.Name] = true
			if f.IsSlice() {
				m.repeatable[f.Name] = true
			}
		}
	}
	return m
}

// --- Help detection ---

// detectHelp scans args for -h or --help that is not another flag's value.
// Value flags consume the next argument, so `--route --help` passes --help
// to --route and is not a help request.
func detectHelp(args []string, meta *flagMeta) bool {
	for i := 0; i < len(args); i++ {
		a := args[i]
		if a == "-h" || a == "--help" {
			return true
		}
		if strings.HasPrefix(a, "--") && !strings.Contains(a, "=") {
			name := strings.TrimPrefix(a, "--")
			if meta.valueFlags[name] && i+1 < len(args) {
				i++ // next arg is this flag's value, not a help request
			}
			continue
		}
		// A short value flag (-m) consumes the next argument as its value,
		// so `-m --help` is a message, not a help request. An attached value
		// (-m=... or -m<val>) consumes nothing.
		if _, ok := shortValueFlag(a, meta); ok && len(a) == 2 && i+1 < len(args) {
			i++
		}
	}
	return false
}

// shortValueFlag reports the canonical long name of a short flag token whose
// first char is a known short value flag (a short alias of a value flag).
func shortValueFlag(arg string, meta *flagMeta) (string, bool) {
	if len(arg) < 2 || arg[0] != '-' || arg[1] == '-' {
		return "", false
	}
	canon, ok := meta.shortFlags[arg[1:2]]
	if !ok || !meta.valueFlags[canon] {
		return "", false
	}
	return canon, true
}

// --- Arg pre-processing ---

// preProcessArgs rewrites `--flag value` to `--flag=value` for known value
// flags so kong never pops a bare token that looks like a flag. Short value
// flags (-m, the short alias of a value flag) go through the exact same
// pipeline: `-m value`, `-m=value` and attached `-mvalue` all rewrite to
// `--message=value`, sharing the repeat and empty-value rejections with the
// long spelling. It rejects:
//   - a value flag with no following argument (missing value)
//   - a value flag with an empty value (--flag= or --flag "")
//   - a repeated single-valued (non-slice) flag, in any mix of short and
//     long forms (-v --verbose is as much a repeat as --verbose --verbose)
//
// Boolean short flag tokens (-w, -wv) pass through for kong to parse; only
// their canonical names are recorded for the repeat check.
func preProcessArgs(args []string, meta *flagMeta) ([]string, error) {
	out := make([]string, 0, len(args))
	seen := map[string]bool{}
	for i := 0; i < len(args); i++ {
		a := args[i]
		if !strings.HasPrefix(a, "--") {
			if canon, ok := shortValueFlag(a, meta); ok {
				rewritten, consumed, err := rewriteShortValue(a, canon, args[i+1:], meta, seen)
				if err != nil {
					return nil, err
				}
				i += consumed
				out = append(out, rewritten)
				continue
			}
			if len(a) > 1 && a[0] == '-' {
				if err := trackShortFlags(a[1:], meta, seen); err != nil {
					return nil, err
				}
			}
			out = append(out, a)
			continue
		}
		name, value, hasValue := strings.Cut(strings.TrimPrefix(a, "--"), "=")
		if meta.boolFlags[name] {
			if hasValue && value != "true" && value != "false" {
				return nil, fmt.Errorf("flag --%s wants true or false", name)
			}
			if seen[name] {
				return nil, fmt.Errorf("flag --%s given more than once", name)
			}
			seen[name] = true
			out = append(out, a)
			continue
		}
		if !meta.valueFlags[name] {
			// Unknown flag: leave for kong to reject with its own error.
			out = append(out, a)
			continue
		}
		if seen[name] && !meta.repeatable[name] {
			return nil, fmt.Errorf("flag --%s given more than once", name)
		}
		seen[name] = true
		if !hasValue {
			if i+1 >= len(args) {
				return nil, fmt.Errorf("flag --%s needs a value", name)
			}
			i++
			value = args[i]
		}
		if value == "" {
			return nil, fmt.Errorf("flag --%s needs a non-empty value", name)
		}
		out = append(out, "--"+name+"="+value)
	}
	return out, nil
}

// rewriteShortValue rewrites one short value flag token (-m value, -m=value
// or attached -mvalue) into the `--<canon>=<value>` form, applying the same
// repeat and empty-value rules as the long spelling. It returns the rewritten
// token and how many following arguments it consumed.
func rewriteShortValue(a, canon string, rest []string, meta *flagMeta, seen map[string]bool) (string, int, error) {
	if seen[canon] && !meta.repeatable[canon] {
		return "", 0, fmt.Errorf("flag --%s given more than once", canon)
	}
	seen[canon] = true
	attached, consumed := a[2:], 0
	if attached == "" {
		if len(rest) == 0 {
			return "", 0, fmt.Errorf("flag --%s needs a value", canon)
		}
		attached, consumed = rest[0], 1
	} else {
		attached = strings.TrimPrefix(attached, "=")
	}
	if attached == "" {
		return "", 0, fmt.Errorf("flag --%s needs a non-empty value", canon)
	}
	return "--" + canon + "=" + attached, consumed, nil
}

// trackShortFlags records each char of a short-flag token (-w, or combined
// -wv) under its canonical long name in seen, so a repeat in any mix of
// short and long forms is rejected with the legacy usage error instead of
// falling through to kong's last-value-wins parsing. A token whose chars are
// not all known bool short flags (-z, -w=x) is left for kong to reject.
func trackShortFlags(chars string, meta *flagMeta, seen map[string]bool) error {
	canonicals := make([]string, 0, len(chars))
	for _, r := range chars {
		canon, ok := meta.shortFlags[string(r)]
		if !ok || !meta.boolFlags[canon] {
			return nil
		}
		canonicals = append(canonicals, canon)
	}
	for _, canon := range canonicals {
		if seen[canon] {
			return fmt.Errorf("flag --%s given more than once", canon)
		}
		seen[canon] = true
	}
	return nil
}

// --- Shared command parsing entry point ---

// parseCommandArgs parses args for one subcommand into target (a pointer to
// the command's kong struct). It returns -1 on success, else the exit code
// (0 for help, 2 for usage errors). Help text goes to stdout; errors to
// stderr. When helpAppender is non-nil and help is detected, it runs after
// the generic help text, letting a command append context-specific docs
// (drover run <builtin> --help appends the workflow's header contract).
func parseCommandArgs(cmdName string, args []string, target any, stdout, stderr io.Writer, helpAppender ...func(args []string, w io.Writer)) int {
	k, err := newKong(target, cmdName, stdout, stderr)
	if err != nil {
		fmt.Fprintf(stderr, "drover: %v\n", err)
		return 2
	}
	meta := buildFlagMeta(k)
	if detectHelp(args, meta) {
		printCommandHelp(k, stdout)
		if len(helpAppender) > 0 && helpAppender[0] != nil {
			helpAppender[0](args, stdout)
		}
		return 0
	}
	processed, err := preProcessArgs(args, meta)
	if err != nil {
		fmt.Fprintf(stderr, "drover: %v\n", err)
		return 2
	}
	if _, err := k.Parse(processed); err != nil {
		fmt.Fprintf(stderr, "drover: %v\n", err)
		return 2
	}
	return -1
}

// printCommandHelp prints kong-generated help for one subcommand. The parser
// was built from the command struct directly, so the root node IS the command.
func printCommandHelp(k *kong.Kong, w io.Writer) {
	ctx, err := kong.Trace(k, []string{})
	if err != nil {
		fmt.Fprintf(w, "drover: %v\n", err)
		return
	}
	_ = ctx.PrintUsage(false)
}

// printRootHelp prints kong-generated root help listing all commands.
func printRootHelp(w io.Writer) {
	cli := &cliRoot{}
	k, err := newKong(cli, "", w, w)
	if err != nil {
		fmt.Fprintf(w, "drover: %v\n", err)
		return
	}
	ctx, err := kong.Trace(k, []string{})
	if err != nil {
		fmt.Fprintf(w, "drover: %v\n", err)
		return
	}
	_ = ctx.PrintUsage(false)
}
