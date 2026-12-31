package main

import (
	"encoding/json"
	"fmt"
	"io"
	"strings"

	"github.com/Shaance/drover/internal/engine"
)

// reverify_fail.go renders a reverify result: the human summary on stderr (or
// stdout) and the structured JSON document under --json. Both the passing and
// the failing documents come from reverifyJSON so the two shapes can never
// drift apart.

// reverifyReport is the outcome one reverify renders, shared by the passing
// and failing paths: every field is always present in the JSON document, with
// the two path/check lists serialized as [] rather than null.
type reverifyReport struct {
	BaseSHA        string
	Worktree       string
	AddedPaths     []string
	ChecksOverride []string
	Verify         engine.VerifyReceipt
	Passed         bool
}

// reverifyJSON renders the --json document for one reverify outcome: the
// call's 4-tuple identity, the base SHA, the worktree, the effective path and
// check lists (never null), the receipt and the passed flag.
func reverifyJSON(cs engine.CallState, r reverifyReport) ([]byte, error) {
	return json.Marshal(map[string]any{
		"call_path": cs.Path, "call_key": cs.Key, "attempt": cs.Attempt,
		"herder_run_id": cs.RunRef, "base_sha": r.BaseSHA, "worktree": r.Worktree,
		"added_paths": nonNilStrings(r.AddedPaths), "checks_override": nonNilStrings(r.ChecksOverride),
		"verify": r.Verify, "passed": r.Passed,
	})
}

// nonNilStrings returns s, or an empty slice when s is nil, so a JSON document
// renders [] where a caller passed no list.
func nonNilStrings(s []string) []string {
	if s == nil {
		return []string{}
	}
	return s
}

// printReverifyJSON writes one reverify outcome's JSON document and returns
// the exit code: 0 when it passed, 1 when it did not.
func printReverifyJSON(stdout, stderr io.Writer, cs engine.CallState, r reverifyReport) int {
	out, err := reverifyJSON(cs, r)
	if err != nil {
		return fail(stderr, 1, "%v", err)
	}
	fmt.Fprintln(stdout, string(out))
	if r.Passed {
		return 0
	}
	return 1
}

// printReverifyFailure renders a failed reverify: the failing out-of-scope
// paths and check commands with a bounded output excerpt, as JSON under
// --json. It writes nothing to reverify.json itself; the caller clears any
// stale record for this call before calling it.
func printReverifyFailure(stdout, stderr io.Writer, jsonOut bool, cs engine.CallState, r reverifyReport) int {
	if jsonOut {
		return printReverifyJSON(stdout, stderr, cs, r)
	}
	fmt.Fprintf(stderr, "drover: reverify %s failed (herder run %s)\n", packetID(cs), cs.RunRef)
	if len(r.Verify.OutOfScope) > 0 {
		fmt.Fprintf(stderr, "  out of scope: %s\n", strings.Join(r.Verify.OutOfScope, ", "))
	}
	for _, c := range r.Verify.Checks {
		if c.Passed {
			continue
		}
		fmt.Fprintf(stderr, "  check failed: %s (%s)\n", c.Cmd, reverifyExitText(c.ExitCode))
		if c.Output != "" {
			fmt.Fprintf(stderr, "    %s\n", strings.ReplaceAll(sanitizeTerminalText(c.Output), "\n", "\n    "))
		}
	}
	// No out-of-scope path and every check passing means the verdict itself is
	// what failed, so name it.
	if len(r.Verify.OutOfScope) == 0 && allChecksPassed(r.Verify.Checks) {
		fmt.Fprintf(stderr, "  verdict: %s (scope ok: %v)\n", r.Verify.Verdict, r.Verify.ScopeOK)
	}
	return 1
}

// reverifyExitText renders one failing check's exit status.
func reverifyExitText(code *int) string {
	if code == nil {
		return "killed"
	}
	return fmt.Sprintf("exit %d", *code)
}
