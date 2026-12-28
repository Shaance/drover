package herder

import "testing"

// TestProcessClassExactPrefix: orphan matching recognizes only the exact
// binary prefix or drover's exact sh wrapper; a shell that merely mentions
// the binary is not hers, and an op outside the op list is NoClass.
func TestProcessClassExactPrefix(t *testing.T) {
	t.Parallel()

	bin := "/usr/local/bin/herder"
	for _, tc := range []struct {
		name string
		args []string
		want Class
	}{
		{"direct observer", []string{bin, "--json", "wait", "stub-0001", "--repo", "/r"}, Observer},
		{"direct mutator", []string{bin, "--json", "stop", "stub-0001"}, Mutator},
		{"resume mutator", []string{bin, "--json", "resume", "stub-0001", "--brief", "/b", "--request-id", "r:1/fix"}, Mutator},
		{"status observer", []string{bin, "--json", "status", "stub-0001", "--repo", "/r"}, Observer},
		{"report observer", []string{bin, "--json", "report", "stub-0001", "--repo", "/r"}, Observer},
		{"wrapper", []string{"/bin/sh", "-c", shieldScript, bin, "--json", "dispatch", "--repo", "/r"}, Mutator},
		{"verify gate wrapper", []string{"/bin/sh", "-c", verifyGateScript, bin, "--json", "verify", "stub-0001", "--path", "src/"}, Observer},
		{"verify gate wrapper bad op", []string{"/bin/sh", "-c", verifyGateScript, bin, "--json", "frobnicate"}, NoClass},
		{"unknown op", []string{bin, "--json", "frobnicate"}, NoClass},
		{"shell mentioning the binary", []string{"/bin/sh", "-c", "read ignored", bin, "--json", "wait"}, NoClass},
		{"wrong shield bytes", []string{"/bin/sh", "-c", `trap '' INT; exec "$0" "$@"`, bin, "--json", "wait"}, NoClass},
		{"binary without --json", []string{bin, "wait"}, NoClass},
		{"other binary", []string{"/bin/other", "--json", "wait"}, NoClass},
		{"empty", nil, NoClass},
	} {
		if got := ProcessClass(tc.args, bin); got != tc.want {
			t.Errorf("%s: ProcessClass(%q) = %d, want %d", tc.name, tc.args, got, tc.want)
		}
	}
}
