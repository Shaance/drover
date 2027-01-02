package engine

import (
	"bytes"
	"encoding/json"
	"fmt"
	"slices"

	"go.starlark.net/starlark"
	"go.starlark.net/syntax"
)

// CheckSummary is the structured result of a preflight check: whether the
// script, modules, args and routes are valid, which models the script
// references, and the validate() hook's summary when one ran.
type CheckSummary struct {
	OK      bool     `json:"ok"`
	Script  string   `json:"script"`
	Models  []string `json:"models,omitempty"`
	Summary string   `json:"summary,omitempty"`
	Error   string   `json:"error,omitempty"`
}

// Check performs a pre-reservation preflight: it compiles the root script
// and every resolved module with the full static checks, then — when the
// script defines a top-level validate() function — executes validate() with
// every side-effecting builtin (agent, implement, parallel, pipeline, phase,
// plan) refused and the global args bound to the decoded args JSON. Model
// names referenced by literal agent()/implement() calls are resolved through
// cfg.Routes; a validate() return dict's optional "models" list is resolved
// too. It creates no run directory and dispatches nothing: the summary is
// the only output.
func Check(cfg Config, filename string, script []byte, modules map[string][]byte, args json.RawMessage) CheckSummary {
	s := CheckSummary{Script: filename}
	prog, err := ValidateScript(cfg, filename, script, modules)
	if err != nil {
		s.Error = err.Error()
		return s
	}
	// Collect literal model references from the static AST walk: every
	// agent()/implement() call with a literal model keyword resolves through
	// the router here, so an unresolvable model fails the check even when
	// validate() is absent.
	models, err := literalModels(cfg, filename, script, modules)
	if err != nil {
		s.Error = err.Error()
		return s
	}
	// Execute the top-level code and, when present, validate(), with every
	// flow builtin refused: a validate() that dispatches is a bug the check
	// must catch, not silently perform.
	summary, hookModels, err := runValidateHook(cfg, prog, modules, args)
	if err != nil {
		s.Error = err.Error()
		return s
	}
	models = append(models, hookModels...)
	s.Models = dedupeSorted(models)
	s.Summary = summary
	s.OK = true
	return s
}

// literalModels resolves every literal model/effort pair in agent() and
// implement() calls across the root script and its modules, returning the
// sorted unique model names. Dynamic (non-literal) model expressions are
// left to call time, exactly like the static checks.
func literalModels(cfg Config, filename string, script []byte, modules map[string][]byte) ([]string, error) {
	var models []string
	collect := func(src []byte, name string, predeclared func(string) bool) error {
		file, _, err := starlark.SourceProgramOptions(&syntax.FileOptions{}, name, src, predeclared)
		if err != nil {
			return err
		}
		var walkErr error
		syntax.Walk(file, func(n syntax.Node) bool {
			call, ok := n.(*syntax.CallExpr)
			if !ok {
				return true
			}
			ident, ok := unparen(call.Fn).(*syntax.Ident)
			if !ok {
				return true
			}
			what := flowBuiltin(ident)
			if what == "" {
				return true
			}
			_, kwargs, err := scanCallArgs(what, call)
			if err != nil {
				walkErr = err
				return false
			}
			modelExpr, ok := kwargs["model"]
			if !ok {
				return true
			}
			model, ok := stringLiteral(modelExpr)
			if !ok {
				return true // dynamic model: resolved at call time
			}
			effort := ""
			if e, ok := kwargs["effort"]; ok {
				if s, lit := stringLiteral(e); lit {
					effort = s
				}
			}
			if _, err := cfg.Routes.Resolve(model, effort); err != nil {
				walkErr = fmt.Errorf("%s: %s: cannot resolve model %q effort %q: %w", call.Lparen, what, model, effort, err)
				return false
			}
			models = append(models, model)
			return true
		})
		return walkErr
	}
	if err := collect(script, filename, isPredeclared); err != nil {
		return nil, err
	}
	for canonID, src := range modules {
		if err := collect(src, canonID, isModulePredeclared); err != nil {
			return nil, fmt.Errorf("module %s: %w", canonID, err)
		}
	}
	return models, nil
}

// runValidateHook executes the script's top-level code and, when a
// top-level validate() function exists, calls it. Every flow builtin is
// replaced with one that refuses: validate() is a pure preflight hook, and
// a validate() that calls agent() or implement() must fail the check rather
// than dispatch. The global args is the decoded args JSON, so validate()
// runs the same argument validation main() would. It returns the validate()
// dict's optional "summary" string and the resolved model names from its
// optional "models" list (bare names or {model, effort?} dicts).
func runValidateHook(cfg Config, prog *starlark.Program, modules map[string][]byte, argsJSON json.RawMessage) (summary string, models []string, err error) {
	if len(bytes.TrimSpace(argsJSON)) == 0 {
		argsJSON = json.RawMessage("{}")
	}
	checkThread := &starlark.Thread{Name: "check-args"}
	argsVal, err := decodeJSON(checkThread, argsJSON)
	if err != nil {
		return "", nil, fmt.Errorf("args: %w", err)
	}
	argsVal.Freeze()
	pre := starlark.StringDict{
		"agent":        refuseValidateBuiltin("agent"),
		"implement":    refuseValidateBuiltin("implement"),
		"compose_tree": refuseValidateBuiltin("compose_tree"),
		"parallel":     refuseValidateBuiltin("parallel"),
		"pipeline":     refuseValidateBuiltin("pipeline"),
		"phase":        refuseValidateBuiltin("phase"),
		"plan":         refuseValidateBuiltin("plan"),
		"log": starlark.NewBuiltin("log", func(t *starlark.Thread, b *starlark.Builtin, args starlark.Tuple, kwargs []starlark.Tuple) (starlark.Value, error) {
			return starlark.None, nil
		}),
		"args": argsVal,
	}
	thread := &starlark.Thread{Name: "check"}
	// print() is a no-op during preflight: a workflow's diagnostic prints
	// must never leak to the process stderr of `drover run --check`.
	thread.Print = func(*starlark.Thread, string) {}
	thread.SetLocal("canonID", rootModuleID)
	thread.SetMaxExecutionSteps(maxSteps)
	thread.OnMaxSteps = func(th *starlark.Thread) {
		th.Cancel(fmt.Sprintf("step limit of %d exceeded", maxSteps))
	}
	thread.Load = validateModuleLoader(modules, pre, thread)
	globals, err := prog.Init(thread, pre)
	if err != nil {
		return "", nil, fmt.Errorf("%s", errText(err))
	}
	// Freeze every global with the same bounded walk host.run uses: the
	// globals are shared with every thread validate() may start, and a
	// cyclic or oversized one must fail the check cleanly rather than
	// bypassing the sharing bound.
	for _, v := range globals {
		if err := freezeForSharing(v); err != nil {
			return "", nil, err
		}
	}
	validate, ok := globals["validate"]
	if !ok {
		return "", nil, nil // no validate() hook: the static checks are the whole preflight
	}
	fn, ok := validate.(*starlark.Function)
	if !ok {
		return "", nil, fmt.Errorf("validate is not a function (got %s)", validate.Type())
	}
	if fn.NumParams() != 0 {
		return "", nil, fmt.Errorf("validate() must take no parameters")
	}
	result, err := starlark.Call(thread, fn, nil, nil)
	if err != nil {
		return "", nil, fmt.Errorf("validate(): %s", errText(err))
	}
	return validateHookResult(cfg, result)
}

// refuseValidateBuiltin builds the validate() replacement for one flow builtin:
// a pure preflight hook must be side-effect free, so a validate() that calls it
// fails the check rather than dispatching.
func refuseValidateBuiltin(name string) starlark.Callable {
	return starlark.NewBuiltin(name, func(t *starlark.Thread, b *starlark.Builtin, args starlark.Tuple, kwargs []starlark.Tuple) (starlark.Value, error) {
		return nil, fmt.Errorf("%s() is refused inside validate(): the preflight hook must be side-effect free", name)
	})
}

// validateModuleLoader builds validate()'s load() hook. It mirrors
// host.loadModule: the importer's canonical ID rides on the thread (the root
// script carries rootModuleID, each module thread its own), so a nested
// relative specifier resolves against the importing module's directory;
// initialized modules are cached by canonical ID (a repeated load returns the
// same frozen globals or the same error, and module top-level code runs at most
// once); and every loaded module's globals are frozen, so validate() cannot
// mutate them. Flow builtins are refused on module threads too. The loading set
// tracks each canonical ID separately, so a module that loads a sibling
// resolves; only a true cycle (a module loading itself, directly or
// transitively) is refused.
func validateModuleLoader(modules map[string][]byte, pre starlark.StringDict, thread *starlark.Thread) func(*starlark.Thread, string) (starlark.StringDict, error) {
	cache := map[string]*moduleEntry{}
	loading := map[string]bool{}
	var load func(*starlark.Thread, string) (starlark.StringDict, error)
	load = func(th *starlark.Thread, spec string) (starlark.StringDict, error) {
		importer, _ := th.Local("canonID").(string)
		canonID, err := resolveLoadSpecifier(spec, importer)
		if err != nil {
			return nil, err
		}
		if entry, ok := cache[canonID]; ok {
			return entry.globals, entry.err
		}
		if loading[canonID] {
			return nil, fmt.Errorf("load %q: cyclic load inside validate()", spec)
		}
		src, ok := modules[canonID]
		if !ok {
			return nil, fmt.Errorf("load %q: module %q was not pre-resolved", spec, canonID)
		}
		loading[canonID] = true
		defer delete(loading, canonID)
		modulePre := starlark.StringDict{
			"agent":        refuseValidateBuiltin("agent"),
			"implement":    refuseValidateBuiltin("implement"),
			"compose_tree": refuseValidateBuiltin("compose_tree"),
			"parallel":     refuseValidateBuiltin("parallel"),
			"pipeline":     refuseValidateBuiltin("pipeline"),
			"phase":        refuseValidateBuiltin("phase"),
			"log":          pre["log"],
		}
		_, moduleProg, err := starlark.SourceProgramOptions(&syntax.FileOptions{}, canonID, src, isModulePredeclared)
		if err != nil {
			err = fmt.Errorf("module %s: %w", canonID, err)
			cache[canonID] = &moduleEntry{err: err}
			return nil, err
		}
		// The module's top-level code runs on its own thread carrying its
		// canonical ID, so its own load() statements resolve relative
		// specifiers against its directory.
		mt := &starlark.Thread{Name: "load " + canonID}
		mt.SetLocal("canonID", canonID)
		mt.Print = thread.Print
		mt.Load = load
		mt.SetMaxExecutionSteps(maxSteps)
		mt.OnMaxSteps = thread.OnMaxSteps
		globals, err := moduleProg.Init(mt, modulePre)
		if err != nil {
			err = fmt.Errorf("module %s: %s", canonID, errText(err))
			cache[canonID] = &moduleEntry{err: err}
			return nil, err
		}
		// Freeze every exported global before caching: module globals are
		// shared with the script, and validate() must not mutate them. The
		// bounded walk matches host.loadModule, so a cyclic or oversized
		// global fails the check cleanly instead of bypassing the bound.
		for _, v := range globals {
			if err := freezeForSharing(v); err != nil {
				err = fmt.Errorf("module %s: %w", canonID, err)
				cache[canonID] = &moduleEntry{err: err}
				return nil, err
			}
		}
		cache[canonID] = &moduleEntry{globals: globals}
		return globals, nil
	}
	return load
}

// validateHookResult decodes a validate() return dict: its optional "summary"
// string, and the resolved model names from its optional "models" list (bare
// names or {model, effort?} dicts).
func validateHookResult(cfg Config, result starlark.Value) (string, []string, error) {
	dict, ok := result.(*starlark.Dict)
	if !ok {
		return "", nil, nil
	}
	var summary string
	if v, found, _ := dict.Get(starlark.String("summary")); found {
		if s, ok := starlark.AsString(v); ok {
			summary = s
		}
	}
	var models []string
	if v, found, _ := dict.Get(starlark.String("models")); found {
		resolved, err := validateHookModels(cfg, v)
		if err != nil {
			return "", nil, err
		}
		models = resolved
	}
	return summary, models, nil
}

// validateHookModels resolves the validate() return dict's "models" list: each
// entry is a bare model name (effort "") or a {model, effort?} dict, and every
// (model, effort) pair must resolve through cfg.Routes.
func validateHookModels(cfg Config, v starlark.Value) ([]string, error) {
	seq, ok := asSequence(v)
	if !ok {
		return nil, fmt.Errorf("validate(): \"models\" must be a list of model names or {model, effort?} dicts, got %s", v.Type())
	}
	var models []string
	for i := 0; i < seq.Len(); i++ {
		model, effort, err := modelEffortEntry(seq.Index(i))
		if err != nil {
			return nil, fmt.Errorf("validate(): \"models\"[%d]: %w", i, err)
		}
		if err := resolveValidateModel(cfg, model, effort); err != nil {
			return nil, err
		}
		models = append(models, model)
	}
	return models, nil
}

// resolveValidateModel validates one validate() model reference through the
// router, naming the effort only when the hook declared one.
func resolveValidateModel(cfg Config, model, effort string) error {
	if _, err := cfg.Routes.Resolve(model, effort); err != nil {
		if effort == "" {
			return fmt.Errorf("validate(): cannot resolve model %q: %w", model, err)
		}
		return fmt.Errorf("validate(): cannot resolve model %q effort %q: %w", model, effort, err)
	}
	return nil
}

// modelEffortEntry decodes one validate() "models" list entry: a bare model
// name string (effort "") or a {"model": m, "effort": e?} dict.
func modelEffortEntry(v starlark.Value) (model, effort string, err error) {
	switch v := v.(type) {
	case starlark.String:
		return string(v), "", nil
	case *starlark.Dict:
		mv, found, _ := v.Get(starlark.String("model"))
		if !found {
			return "", "", fmt.Errorf("dict entry needs a \"model\" key")
		}
		model, ok := starlark.AsString(mv)
		if !ok || model == "" {
			return "", "", fmt.Errorf("\"model\" must be a non-empty string, got %s", mv.Type())
		}
		if ev, found, _ := v.Get(starlark.String("effort")); found && ev != starlark.None {
			effort, ok = starlark.AsString(ev)
			if !ok {
				return "", "", fmt.Errorf("\"effort\" must be a string, got %s", ev.Type())
			}
		}
		return model, effort, nil
	default:
		return "", "", fmt.Errorf("must be a model name string or a {model, effort?} dict, got %s", v.Type())
	}
}

// dedupeSorted returns the sorted unique strings of in.
func dedupeSorted(in []string) []string {
	seen := make(map[string]bool, len(in))
	var out []string
	for _, s := range in {
		if !seen[s] {
			seen[s] = true
			out = append(out, s)
		}
	}
	slices.Sort(out)
	return out
}
