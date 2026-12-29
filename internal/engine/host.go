package engine

import (
	"bytes"
	"encoding/json"
	"fmt"
	"strings"

	"go.starlark.net/starlark"
)

// maxSteps bounds each Starlark thread so a runaway loop ends the workflow
// with an error naming the limit.
const maxSteps = 1 << 20

// host is the Starlark side of the engine: predeclared builtins, per-thread
// call-tree paths and the module load / main() invocation.
type host struct {
	r       *runner
	loading bool // true while the module body executes; no fanout exists yet
	args    json.RawMessage
	// planDeclared latches the first plan() call: a resume replays the script
	// and would call plan() again, but the first declaration wins.
	planDeclared bool
}

// threadState is a thread's position in the call tree, its per-builtin call
// counters, the latest phase() title it inherits from its parent thread, and
// the function frames active on its ancestor branches (used to detect
// recursion through the flow builtins, which the interpreter's per-thread
// recursion check cannot see).
type threadState struct {
	path      string
	phase     string // latest phase() title on this thread; child threads inherit it
	counts    map[string]int
	ancestors map[string]string // frame identity -> function name
	// scope is the path-reservation scope of the enclosing parallel() frame,
	// nil outside one; child threads inherit it, and each parallel() call
	// gives its own children a fresh scope (see flow.go).
	scope *pathScope
	// inFanout marks a thread created by parallel()/pipeline() fanout;
	// plan() refuses to run on one (it declares the tree upfront, from
	// main() only).
	inFanout bool
}

func newHost(r *runner, args json.RawMessage) *host {
	if len(bytes.TrimSpace(args)) == 0 {
		args = json.RawMessage("{}")
	}
	return &host{r: r, args: args}
}

func (h *host) newThread(parent *starlark.Thread, path string) *starlark.Thread {
	t := &starlark.Thread{Name: path}
	ancestors := map[string]string{}
	var phase string
	var scope *pathScope
	var inFanout bool
	if parent != nil {
		t.Print = parent.Print
		ps := ts(parent)
		phase = ps.phase
		scope = ps.scope
		inFanout = ps.inFanout
		for k, v := range ps.ancestors {
			ancestors[k] = v
		}
		for k, v := range activeFrames(parent) {
			ancestors[k] = v
		}
	}
	t.SetLocal("state", &threadState{path: path, phase: phase, counts: map[string]int{}, ancestors: ancestors, scope: scope, inFanout: inFanout})
	t.SetMaxExecutionSteps(maxSteps)
	t.OnMaxSteps = func(th *starlark.Thread) {
		th.Cancel(fmt.Sprintf("step limit of %d exceeded", maxSteps))
	}
	return t
}

func ts(t *starlark.Thread) *threadState { return t.Local("state").(*threadState) }

// next returns the call-tree path for one more builtin invocation of kind
// (agent, parallel, pipeline) on this thread.
func (s *threadState) next(kind string) string {
	n := s.counts[kind]
	s.counts[kind] = n + 1
	return fmt.Sprintf("%s/%s%d", s.path, kind, n)
}

func (h *host) phase(t *starlark.Thread, b *starlark.Builtin, args starlark.Tuple, kwargs []starlark.Tuple) (starlark.Value, error) {
	var title string
	if err := starlark.UnpackPositionalArgs(b.Name(), args, kwargs, 1, &title); err != nil {
		return nil, h.r.fail(err)
	}
	ts(t).phase = title
	h.r.prog.Printf("phase: %s\n", title)
	h.r.telemetry.emitPhase(title)
	return starlark.None, nil
}

func (h *host) log(t *starlark.Thread, b *starlark.Builtin, args starlark.Tuple, kwargs []starlark.Tuple) (starlark.Value, error) {
	if len(kwargs) > 0 {
		return nil, h.r.fail(fmt.Errorf("log: no keyword arguments accepted"))
	}
	parts := make([]string, len(args))
	for i, a := range args {
		parts[i] = display(a)
	}
	h.r.prog.Printf("log: %s\n", strings.Join(parts, " "))
	return starlark.None, nil
}

func (h *host) predeclared() (starlark.StringDict, error) {
	argsVal, err := decodeJSON(h.newThread(nil, "args"), h.args)
	if err != nil {
		return nil, fmt.Errorf("args: %w", err)
	}
	argsVal.Freeze() // shared with every script thread
	return starlark.StringDict{
		"agent":     starlark.NewBuiltin("agent", h.agent),
		"implement": starlark.NewBuiltin("implement", h.implement),
		"parallel":  starlark.NewBuiltin("parallel", h.parallel),
		"pipeline":  starlark.NewBuiltin("pipeline", h.pipeline),
		"phase":     starlark.NewBuiltin("phase", h.phase),
		"log":       starlark.NewBuiltin("log", h.log),
		"plan":      starlark.NewBuiltin("plan", h.plan),
		"args":      argsVal,
	}, nil
}

// run executes the compiled module (with the dispatching builtins disabled
// while it loads), then calls main() and encodes its return value as JSON.
func (h *host) run(prog *starlark.Program) (json.RawMessage, error) {
	pre, err := h.predeclared()
	if err != nil {
		return nil, err
	}
	main := h.newThread(nil, "main")
	main.Print = func(_ *starlark.Thread, msg string) { h.r.prog.Printf("print: %s\n", msg) }
	h.loading = true
	globals, err := prog.Init(main, pre)
	h.loading = false
	if err != nil {
		return nil, fmt.Errorf("%s", errText(err))
	}
	// staticChecks guarantees a top-level def main() with no parameters and
	// the resolver forbids rebinding globals, so globals["main"] is that
	// function. Globals are shared with every script thread, so each is
	// checked and frozen for sharing before main() starts.
	for _, v := range globals {
		if err := freezeForSharing(v); err != nil {
			return nil, err
		}
	}
	result, err := starlark.Call(main, globals["main"].(*starlark.Function), nil, nil)
	if err != nil {
		h.r.stop(err)
		if werr := h.r.stateErr(); werr != nil {
			return nil, werr
		}
		return nil, fmt.Errorf("%s", errText(err))
	}
	out, err := encodeJSON(main, result)
	if err != nil {
		return nil, h.r.fail(fmt.Errorf("encoding main() result: %w", err))
	}
	return out, nil
}
