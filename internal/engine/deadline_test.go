package engine

import (
	"strings"
	"testing"
	"time"
)

// TestDeadlineOptionReachesExecutor: a call's deadline= option becomes the
// effective per-call Deadline the executor sees, an unset option takes
// Config.CallDeadline, and the invocation floor (resume --deadline D) raises
// both without lowering a script's larger budget. Catches a mutation that
// drops the plumbing between the Starlark option and Call.Deadline, and one
// that applies max() the wrong way round.
func TestDeadlineOptionReachesExecutor(t *testing.T) {
	t.Parallel()

	script := `def main():
    a = agent("one", model="m", label="script16m", deadline="16m")
    b = agent("two", model="m", label="default")
    return [a, b]
`
	for _, tc := range []struct {
		name      string
		deadline  time.Duration
		floor     time.Duration
		wantLabel map[string]time.Duration
	}{
		{
			name:     "script deadline wins over the run default",
			deadline: time.Hour,
			wantLabel: map[string]time.Duration{
				"script16m": 16 * time.Minute,
				"default":   time.Hour,
			},
		},
		{
			name:     "invocation floor raises both",
			deadline: 10 * time.Minute,
			floor:    30 * time.Minute,
			wantLabel: map[string]time.Duration{
				"script16m": 30 * time.Minute,
				"default":   30 * time.Minute,
			},
		},
		{
			name:     "a floor below the script budget never weakens it",
			deadline: 30 * time.Minute,
			floor:    5 * time.Minute,
			wantLabel: map[string]time.Duration{
				"script16m": 16 * time.Minute,
				"default":   30 * time.Minute,
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			exec := &fakeExec{}
			cfg := testConfig(t, exec, fakeResolver{})
			cfg.CallDeadline = tc.deadline
			cfg.CallDeadlineFloor = tc.floor
			if _, err := runScript(t, cfg, script, ""); err != nil {
				t.Fatalf("run: %v", err)
			}
			calls := exec.calls
			if len(calls) != 2 {
				t.Fatalf("got %d calls, want 2", len(calls))
			}
			for _, c := range calls {
				want := tc.wantLabel[c.Options.Label]
				if c.Deadline != want {
					t.Errorf("call %s Deadline = %v, want %v", c.Options.Label, c.Deadline, want)
				}
			}
		})
	}
}

// TestDeadlineOptionInvalidFailsClosed: a deadline= that does not parse or is
// not positive fails the workflow before any dispatch, naming the bad value.
// The bad value is passed through args["d"] (not a string literal), so the
// static check in ValidateScript leaves it alone and the RUNTIME unpackers are
// what must refuse it — a literal would be caught earlier and prove nothing
// about the call-time path. Catches a mutation that falls back to the run
// default on a bad option, or that only checks literals.
func TestDeadlineOptionInvalidFailsClosed(t *testing.T) {
	t.Parallel()

	for _, bad := range []string{"soon", "0s", "-5m", "30"} {
		t.Run(bad, func(t *testing.T) {
			t.Parallel()

			args := `{"d":"` + bad + `"}`
			exec := &fakeExec{}
			cfg := testConfig(t, exec, fakeResolver{})
			script := `def main():
    return agent("one", model="m", label="a", deadline=args["d"])
`
			_, err := runScript(t, cfg, script, args)
			if err == nil {
				t.Fatalf("deadline %q: want an error, got nil", bad)
			}
			// It must be the deadline parser's refusal, not an
			// unknown-option error: the option is accepted, its value is not.
			if !strings.Contains(err.Error(), "is not a duration") && !strings.Contains(err.Error(), "must be positive") {
				t.Errorf("error %q is not the deadline parse refusal", err)
			}
			if n := exec.numCalls(); n != 0 {
				t.Errorf("dispatched %d calls despite the invalid deadline, want 0", n)
			}
		})
	}
	// implement() enforces the same option policy at call time.
	exec := &fakeDirect{}
	cfg := directConfig(t, exec, fakeResolver{})
	script := `def main():
    return implement("do it", model="m", paths=["a"], checks=["true"], deadline=args["d"])
`
	if _, err := runScript(t, cfg, script, `{"d":"soon"}`); err == nil || !strings.Contains(err.Error(), "is not a duration") {
		t.Errorf("implement deadline error = %v, want the deadline parse refusal", err)
	}
	if n := exec.numDirects(); n != 0 {
		t.Errorf("dispatched %d direct calls despite the invalid deadline, want 0", n)
	}
}

// TestDeadlineDisabledForLegacyRun: Config.DisableDeadline (a pre-v9 run)
// refuses an explicit deadline= at call time, including through an indirect
// **kwargs call the static scan cannot see, so a resumed legacy run can never
// accept an option a pre-v9 binary would reject. A call with no deadline, or a
// v9 run, passes untouched.
func TestDeadlineDisabledForLegacyRun(t *testing.T) {
	t.Parallel()

	t.Run("direct deadline refused on a legacy run", func(t *testing.T) {
		t.Parallel()

		exec := &fakeExec{}
		cfg := testConfig(t, exec, fakeResolver{})
		cfg.CallDeadline = time.Hour
		cfg.DisableDeadline = true
		script := `def main():
    return agent("one", model="m", label="a", deadline="5m")
`
		_, err := runScript(t, cfg, script, "")
		if err == nil || !strings.Contains(err.Error(), "deadline= is disabled") {
			t.Errorf("err = %v, want the pre-v9 deadline refusal", err)
		}
		if n := exec.numCalls(); n != 0 {
			t.Errorf("dispatched %d calls despite DisableDeadline, want 0", n)
		}
	})
	t.Run("indirect kwargs splat refused on a legacy run", func(t *testing.T) {
		t.Parallel()

		exec := &fakeExec{}
		cfg := testConfig(t, exec, fakeResolver{})
		cfg.CallDeadline = time.Hour
		cfg.DisableDeadline = true
		script := `def main():
    fn = agent
    return fn("one", model="m", label="a", **{"deadline": "5m"})
`
		_, err := runScript(t, cfg, script, "")
		if err == nil || !strings.Contains(err.Error(), "deadline= is disabled") {
			t.Errorf("err = %v, want the pre-v9 deadline refusal, not an unknown option", err)
		}
		if n := exec.numCalls(); n != 0 {
			t.Errorf("dispatched %d calls despite DisableDeadline, want 0", n)
		}
	})
	t.Run("implement indirect splat refused on a legacy run", func(t *testing.T) {
		t.Parallel()

		exec := &fakeDirect{}
		cfg := directConfig(t, exec, fakeResolver{})
		cfg.DisableDeadline = true
		script := `def main():
    fn = implement
    return fn("do", model="m", paths=["a"], checks=["true"], **{"deadline": "5m"})
`
		_, err := runScript(t, cfg, script, "")
		if err == nil || !strings.Contains(err.Error(), "deadline= is disabled") {
			t.Errorf("err = %v, want the pre-v9 deadline refusal", err)
		}
	})
	t.Run("no deadline still runs on a legacy run", func(t *testing.T) {
		t.Parallel()

		exec := &fakeExec{}
		cfg := testConfig(t, exec, fakeResolver{})
		cfg.CallDeadline = time.Hour
		cfg.DisableDeadline = true
		if _, err := runScript(t, cfg, oneAgentLabelScript, ""); err != nil {
			t.Fatalf("a call with no deadline must still run on a legacy run: %v", err)
		}
		if n := exec.numCalls(); n != 1 {
			t.Errorf("dispatched %d calls, want 1", n)
		}
	})
	t.Run("explicit empty deadline refused on a legacy run", func(t *testing.T) {
		t.Parallel()

		// The gate is the keyword's PRESENCE, not a non-empty value: a pre-v9
		// binary rejects deadline= as unknown even when its value is empty.
		exec := &fakeExec{}
		cfg := testConfig(t, exec, fakeResolver{})
		cfg.CallDeadline = time.Hour
		cfg.DisableDeadline = true
		script := `def main():
    return agent("one", model="m", label="a", deadline="")
`
		_, err := runScript(t, cfg, script, "")
		if err == nil || !strings.Contains(err.Error(), "deadline= is disabled") {
			t.Errorf("err = %v, want the pre-v9 deadline refusal for an explicit empty deadline=", err)
		}
		if n := exec.numCalls(); n != 0 {
			t.Errorf("dispatched %d calls despite DisableDeadline, want 0", n)
		}
	})
}

// TestCheckRejectsLiteralBadDeadline: `drover run --check` catches a malformed
// or non-positive literal deadline= upfront through the same parser the
// call-time check uses, so a bad literal never reaches a dispatch. A dynamic
// deadline expression is left to call time.
func TestCheckRejectsLiteralBadDeadline(t *testing.T) {
	t.Parallel()

	for _, bad := range []string{"soon", "0s", "-5m"} {
		t.Run(bad, func(t *testing.T) {
			t.Parallel()

			script := []byte(`def main():
    return agent("one", model="m", deadline="` + bad + `")
`)
			_, err := ValidateScript(Config{Routes: fakeResolver{}}, "test.star", script, nil)
			if err == nil || !strings.Contains(err.Error(), "must be positive") && !strings.Contains(err.Error(), "is not a duration") {
				t.Errorf("ValidateScript err = %v, want the deadline parse refusal", err)
			}
		})
	}
	// A valid literal and a dynamic expression both validate cleanly.
	for _, ok := range []string{`deadline="5m"`, `deadline=DURATION`} {
		script := []byte("DURATION = \"5m\"\n\ndef main():\n    return agent(\"one\", model=\"m\", " + ok + ")\n")
		if _, err := ValidateScript(Config{Routes: fakeResolver{}}, "test.star", script, nil); err != nil {
			t.Errorf("ValidateScript with %s: %v, want it accepted", ok, err)
		}
	}
}

// TestDeadlineNotInCallKey: deadline= is a per-invocation budget, not part of
// the call's identity, so a run whose script only widens the deadline replays
// the settled call with zero dispatches. Catches a mutation that folds the
// option into callKey or directCallKey.
func TestDeadlineNotInCallKey(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	exec := &fakeExec{}
	cfg := Config{RunDir: dir, WorkDir: dir, Exec: exec, Routes: fakeResolver{}, CallDeadline: time.Hour}
	first := `def main():
    return agent("one", model="m", label="a", deadline="16m")
`
	if _, err := runScript(t, cfg, first, ""); err != nil {
		t.Fatalf("first run: %v", err)
	}
	if n := exec.numCalls(); n != 1 {
		t.Fatalf("first run dispatched %d calls, want 1", n)
	}
	second := `def main():
    return agent("one", model="m", label="a", deadline="99m")
`
	if _, err := runScript(t, cfg, second, ""); err != nil {
		t.Fatalf("second run: %v", err)
	}
	if n := exec.numCalls(); n != 1 {
		t.Errorf("widening deadline re-dispatched: %d calls, want the 1 already settled", n)
	}
}

// TestImplementDeadlineReachesExecutor: implement()'s deadline= reaches the
// direct executor's DirectCall.Deadline, the same option agent() carries.
func TestImplementDeadlineReachesExecutor(t *testing.T) {
	t.Parallel()

	exec := &fakeDirect{}
	cfg := directConfig(t, exec, fakeResolver{})
	cfg.CallDeadline = time.Hour
	script := `def main():
    return implement("do it", model="m", paths=["a"], checks=["true"], deadline="12m")
`
	if _, err := runScript(t, cfg, script, ""); err != nil {
		t.Fatalf("run: %v", err)
	}
	if len(exec.directs) != 1 {
		t.Fatalf("got %d direct calls, want 1", len(exec.directs))
	}
	if got := exec.directs[0].Deadline; got != 12*time.Minute {
		t.Errorf("direct call Deadline = %v, want 12m", got)
	}
}

// TestScriptUsesDeadline: the v9 metaVersion gate fires on a deadline= passed
// to agent()/implement() (direct, aliased or through a module), and never on a
// deadline= passed to a user def or a non-flow builtin, so an ordinary script
// keeps its lower tier. Catches a mutation that drops the callee filter or the
// module scan.
func TestScriptUsesDeadline(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name string
		src  string
		want bool
	}{
		{"agent with deadline", "def main():\n    return agent(\"p\", model=\"m\", deadline=\"1m\")\n", true},
		{"implement with deadline", "def main():\n    return implement(\"p\", model=\"m\", paths=[\"a\"], checks=[\"c\"], deadline=\"1m\")\n", true},
		{"aliased agent", "def main():\n    fn = agent\n    return fn(\"p\", model=\"m\", deadline=\"1m\")\n", true},
		{"no deadline", "def main():\n    return agent(\"p\", model=\"m\")\n", false},
		{"user def takes deadline", "def f(x, deadline=\"1m\"):\n    return x\n\ndef main():\n    return f(1, deadline=\"2m\")\n", false},
		{"other builtin takes deadline", "def main():\n    return print(deadline=\"1m\")\n", false},
		// A literal agent(**...) is rejected by the static checks anyway, so
		// its version tier is irrelevant and it stays unflagged.
		{"literal agent kwargs splat", "def main():\n    return agent(\"p\", model=\"m\", **{\"deadline\": \"1m\"})\n", false},
		// A ** splat on a non-literal callee can alias a flow builtin and
		// carry deadline= invisibly: it must stamp v9.
		{"aliased kwargs splat", "def main():\n    fn = agent\n    return fn(\"p\", model=\"m\", **{\"deadline\": \"1m\"})\n", true},
		{"dynamic callee kwargs splat", "def main():\n    return (agent if args else print)(\"p\", model=\"m\", **{\"deadline\": \"1m\"})\n", true},
		// A computed dict key can name the option invisibly: it must stamp v9.
		{"aliased computed key splat", "def main():\n    fn = agent\n    k = \"dead\" + \"line\"\n    return fn(\"p\", model=\"m\", **{k: \"1m\"})\n", true},
		{"aliased opaque dict splat", "def main():\n    fn = agent\n    d = {\"deadline\": \"1m\"}\n    return fn(\"p\", model=\"m\", **d)\n", true},
		// An aliased splat naming only another option keeps the lower tier.
		{"aliased other-option splat", "def main():\n    fn = agent\n    return fn(\"p\", model=\"m\", **{\"allow_fallback\": True})\n", false},
		// A user def helper splatted with kwargs keeps the lower tier.
		{"user def kwargs splat", "def f(x, **kw):\n    return x\n\ndef main():\n    return f(1, **{\"deadline\": \"1m\"})\n", false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			if got := ScriptUsesDeadline([]byte(tc.src), nil); got != tc.want {
				t.Errorf("ScriptUsesDeadline = %v, want %v", got, tc.want)
			}
		})
	}
	// A module that passes deadline= stamps the run too.
	mod := []byte("def review(p):\n    return agent(p, model=\"m\", deadline=\"1m\")\n")
	if !ScriptUsesDeadline([]byte("def main():\n    return 1\n"), map[string][]byte{"@drover/lib": mod}) {
		t.Error("a module using deadline= was not detected")
	}
}

// TestInfraRetryHonorsPerCallDeadline: the engine's retry floor counts from
// the call's own deadline when the script set one, so a call whose per-call
// deadline is already spent never launches a retry even though the run default
// still has time. Catches a mutation that keeps reading cfg.CallDeadline.
func TestInfraRetryHonorsPerCallDeadline(t *testing.T) {
	t.Parallel()

	exec := &infraFake{
		runScript: map[string][]Outcome{"a": {retryableFail("a", 1, nil)}},
	}
	cfg := infraConfig(t, exec, fakeResolver{})
	cfg.InfraRetryMinDeadline = time.Minute
	script := `def main():
    return agent("one", model="m", label="a", deadline="1ns")
`
	if _, err := runScript(t, cfg, script, ""); err != nil {
		t.Fatalf("run: %v", err)
	}
	if n := len(exec.runCalls); n != 1 {
		t.Errorf("dispatched %d turns, want 1: the call's own 1ns deadline leaves no retry budget", n)
	}
	if n := exec.numRetryCalls(); n != 0 {
		t.Errorf("ran %d infra retries, want 0", n)
	}
	// The same scenario with no per-call deadline does retry: the run default
	// (1h) still covers the floor, proving the 0 above is the call's budget.
	exec2 := &infraFake{
		runScript: map[string][]Outcome{"a": {retryableFail("a", 1, nil)}},
	}
	cfg2 := infraConfig(t, exec2, fakeResolver{})
	cfg2.InfraRetryMinDeadline = time.Minute
	if _, err := runScript(t, cfg2, oneAgentLabelScript, ""); err != nil {
		t.Fatalf("run: %v", err)
	}
	if n := exec2.numRetryCalls(); n != 1 {
		t.Errorf("default-deadline run retried %d times, want 1", n)
	}
}
