package engine

import (
	"bytes"
	"encoding/json"
	"fmt"
	"strings"

	"go.starlark.net/starlark"
	"go.starlark.net/syntax"
)

// maxSteps bounds each Starlark thread so a runaway loop ends the workflow
// with an error naming the limit.
const maxSteps = 1 << 20

// host is the Starlark side of the engine: predeclared builtins, per-thread
// call-tree paths and the module load / main() invocation.
type host struct {
	r *runner
	// loading counts the module bodies currently executing (root script plus
	// any nested load() init): >0 means no fanout exists yet, so every flow
	// builtin (agent, implement, parallel, pipeline, phase, plan) fails.
	// Only ever touched on the single goroutine running prog.Init, so no
	// synchronization is needed.
	loading int
	args    json.RawMessage
	// planDeclared latches the first plan() call: a resume replays the script
	// and would call plan() again, but the first declaration wins.
	planDeclared bool

	// Module loading state, set by run() from Config.Modules before the root
	// program initializes. modules maps a canonical module ID
	// ("@drover/lib" or "./helpers/a.star") to its source; programs holds the
	// compiled module programs; cache memoizes each module's init result so
	// repeated loads return the same frozen globals or the same error;
	// loadingSet tracks modules whose Init is currently executing, so a
	// cyclic pre-populated Config.Modules fails with a clean cycle error
	// instead of stack-overflowing.
	modules    map[string][]byte
	programs   map[string]*starlark.Program
	cache      map[string]*moduleEntry
	loadingSet map[string]bool
}

// moduleEntry is one loaded module's memoized init result.
type moduleEntry struct {
	globals starlark.StringDict
	err     error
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
	// pipelineItemOwner is the path-reservation owner of the enclosing
	// pipeline() item thread: the item's call-tree path, unique per item and
	// stable across resume. Stage threads inherit it, so one item's
	// sequential stages reserve under a single owner and may touch the same
	// paths, while different items (different owners) still conflict.
	// parallel() clears it on its children: siblings inside a parallel()
	// frame are concurrent and reserve by call key even inside a pipeline
	// item. Empty outside a pipeline() item.
	pipelineItemOwner string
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
	t.Load = h.loadModule
	ancestors := map[string]string{}
	var phase string
	var scope *pathScope
	var itemOwner string
	var inFanout bool
	if parent != nil {
		t.Print = parent.Print
		ps := ts(parent)
		phase = ps.phase
		scope = ps.scope
		itemOwner = ps.pipelineItemOwner
		inFanout = ps.inFanout
		for k, v := range ps.ancestors {
			ancestors[k] = v
		}
		for k, v := range activeFrames(parent) {
			ancestors[k] = v
		}
	}
	t.SetLocal("state", &threadState{path: path, phase: phase, counts: map[string]int{}, ancestors: ancestors, scope: scope, pipelineItemOwner: itemOwner, inFanout: inFanout})
	t.SetMaxExecutionSteps(maxSteps)
	t.OnMaxSteps = func(th *starlark.Thread) {
		th.Cancel(fmt.Sprintf("step limit of %d exceeded", maxSteps))
	}
	return t
}

// newModuleThread creates the thread a loaded module's top-level code runs
// on. It carries the module's canonical ID so the Load callback can resolve
// nested relative specifiers against the importing module's directory.
func (h *host) newModuleThread(canonID string) *starlark.Thread {
	t := h.newThread(nil, "load "+canonID)
	t.SetLocal("canonID", canonID)
	t.Print = func(_ *starlark.Thread, msg string) { h.r.prog.Printf("print: %s\n", msg) }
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
	if h.loading > 0 {
		return nil, h.r.fail(fmt.Errorf("phase() called while the module is loading; call it from main()"))
	}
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

// modulePredeclared returns the predeclared globals for a loaded module's
// top-level pass. Unlike the root script's predeclared, modules get no
// "args" (their exports take explicit config dicts) and no "plan" (only
// main() declares the pipeline tree). The flow builtins are present but
// fail at call time while h.loading > 0, so a module that calls agent() or
// parallel() at its top level fails closed.
func (h *host) modulePredeclared() starlark.StringDict {
	return starlark.StringDict{
		"agent":     starlark.NewBuiltin("agent", h.agent),
		"implement": starlark.NewBuiltin("implement", h.implement),
		"parallel":  starlark.NewBuiltin("parallel", h.parallel),
		"pipeline":  starlark.NewBuiltin("pipeline", h.pipeline),
		"phase":     starlark.NewBuiltin("phase", h.phase),
		"log":       starlark.NewBuiltin("log", h.log),
	}
}

// isModulePredeclared reports the module surface names to the resolver: the
// root script's predeclared minus "args" and "plan".
func isModulePredeclared(name string) bool {
	switch name {
	case "agent", "implement", "parallel", "pipeline", "phase", "log":
		return true
	}
	return false
}

// loadModule is the starlark.Thread.Load callback. It resolves the raw
// specifier against the importing module's canonical ID (carried as a
// thread local), then returns the memoized init result for the canonical
// module. Module init runs a pure top-level pass: no args, no plan,
// h.loading incremented so every flow builtin fails, maxSteps enforced,
// staticChecks with requireMain=false, and every exported global frozen via
// freezeForSharing before caching.
func (h *host) loadModule(thread *starlark.Thread, spec string) (starlark.StringDict, error) {
	if h.modules == nil {
		return nil, fmt.Errorf("load %q: no modules configured on Config.Modules", spec)
	}
	// The importer's canonical ID: the root script's main thread carries
	// "" (rootModuleID); module threads carry their own canonical ID.
	importer, _ := thread.Local("canonID").(string)
	canonID, err := resolveLoadSpecifier(spec, importer)
	if err != nil {
		return nil, err
	}
	if entry, ok := h.cache[canonID]; ok {
		return entry.globals, entry.err
	}
	if h.loadingSet[canonID] {
		return nil, fmt.Errorf("load %q: cycle detected: module %q is already loading", spec, canonID)
	}
	src, ok := h.modules[canonID]
	if !ok {
		return nil, fmt.Errorf("load %q: module %q was not pre-resolved by ResolveModules", spec, canonID)
	}
	// Compile the module. Parse and resolve errors fail here, before any
	// execution.
	prog, ok := h.programs[canonID]
	if !ok {
		file, p, err := starlark.SourceProgramOptions(&syntax.FileOptions{}, canonID, src, isModulePredeclared)
		if err != nil {
			h.cache[canonID] = &moduleEntry{err: err}
			return nil, err
		}
		if err := staticChecks(h.r.cfg, file, false); err != nil {
			h.cache[canonID] = &moduleEntry{err: err}
			return nil, err
		}
		prog = p
		if h.programs == nil {
			h.programs = make(map[string]*starlark.Program)
		}
		h.programs[canonID] = prog
	}
	// Execute the module's top-level code on its own thread, with h.loading
	// incremented so every flow builtin fails closed.
	mt := h.newModuleThread(canonID)
	h.loading++
	h.loadingSet[canonID] = true
	globals, err := prog.Init(mt, h.modulePredeclared())
	delete(h.loadingSet, canonID)
	h.loading--
	if err != nil {
		err = fmt.Errorf("load %q: %s", spec, errText(err))
		h.cache[canonID] = &moduleEntry{err: err}
		return nil, err
	}
	// Freeze every exported global before caching: module globals are
	// shared with every script thread that loads this module.
	for _, v := range globals {
		if err := freezeForSharing(v); err != nil {
			h.cache[canonID] = &moduleEntry{err: err}
			return nil, fmt.Errorf("load %q: %w", spec, err)
		}
	}
	h.cache[canonID] = &moduleEntry{globals: globals}
	return globals, nil
}

// run executes the compiled module (with the dispatching builtins disabled
// while it loads), then calls main() and encodes its return value as JSON.
func (h *host) run(prog *starlark.Program, modules map[string][]byte) (json.RawMessage, error) {
	h.modules = modules
	if modules != nil {
		h.cache = make(map[string]*moduleEntry)
		h.programs = make(map[string]*starlark.Program)
		h.loadingSet = make(map[string]bool)
	}
	pre, err := h.predeclared()
	if err != nil {
		return nil, err
	}
	main := h.newThread(nil, "main")
	main.SetLocal("canonID", rootModuleID)
	main.Print = func(_ *starlark.Thread, msg string) { h.r.prog.Printf("print: %s\n", msg) }
	h.loading++
	globals, err := prog.Init(main, pre)
	h.loading--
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
