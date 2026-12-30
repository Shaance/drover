package main

import (
	"encoding/json"
	"fmt"
	"io"
	"strings"

	"github.com/Shaance/drover/internal/engine"
)

// reverify_fail.go renders a reverify that did not pass: the human summary on
// stderr (out-of-scope paths, failing checks with a bounded output excerpt) or
// the structured JSON document under --json. Nothing is written to
// reverify.json on a failure.

// printReverifyFailure renders a failed reverify: the failing out-of-scope
// paths and check commands with a bounded output excerpt, as JSON under
// --json. It writes nothing to reverify.json.
func printReverifyFailure(stdout, stderr io.Writer, jsonOut bool, cs engine.CallState, worktree string, receipt engine.VerifyReceipt) int {
	if jsonOut {
		out, err := json.Marshal(map[string]any{
			"call_path": cs.Path, "call_key": cs.Key, "attempt": cs.Attempt,
			"herder_run_id": cs.RunRef, "worktree": worktree,
			"verify": receipt, "passed": false,
		})
		if err != nil {
			return fail(stderr, 1, "%v", err)
		}
		fmt.Fprintln(stdout, string(out))
		return 1
	}
	fmt.Fprintf(stderr, "drover: reverify %s failed (herder run %s)\n", packetID(cs), cs.RunRef)
	if len(receipt.OutOfScope) > 0 {
		fmt.Fprintf(stderr, "  out of scope: %s\n", strings.Join(receipt.OutOfScope, ", "))
	}
	for _, c := range receipt.Checks {
		if c.Passed {
			continue
		}
		fmt.Fprintf(stderr, "  check failed: %s (%s)\n", c.Cmd, reverifyExitText(c.ExitCode))
		if c.Output != "" {
			fmt.Fprintf(stderr, "    %s\n", strings.ReplaceAll(sanitizeTerminalText(c.Output), "\n", "\n    "))
		}
	}
	if len(receipt.OutOfScope) == 0 && allChecksPassed(receipt.Checks) {
		fmt.Fprintf(stderr, "  verdict: %s (scope ok: %v)\n", receipt.Verdict, receipt.ScopeOK)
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
