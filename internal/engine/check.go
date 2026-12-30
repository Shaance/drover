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
	summary, hookModels, err := runValidateHook(cfg, prog, filename, script, modules, args)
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
// optional "models" list.
func runValidateHook(cfg Config, prog *starlark.Program, filename string, script []byte, modules map[string][]byte, argsJSON json.RawMessage) (summary string, models []string, err error) {
	refuse := func(name string) starlark.Callable {
		return starlark.NewBuiltin(name, func(t *starlark.Thread, b *starlark.Builtin, args starlark.Tuple, kwargs []starlark.Tuple) (starlark.Value, error) {
			return nil, fmt.Errorf("%s() is refused inside validate(): the preflight hook must be side-effect free", name)
		})
	}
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
		"agent":     refuse("agent"),
		"implement": refuse("implement"),
		"parallel":  refuse("parallel"),
		"pipeline":  refuse("pipeline"),
		"phase":     refuse("phase"),
		"plan":      refuse("plan"),
		"log": starlark.NewBuiltin("log", func(t *starlark.Thread, b *starlark.Builtin, args starlark.Tuple, kwargs []starlark.Tuple) (starlark.Value, error) {
			return starlark.None, nil
		}),
		"args": argsVal,
	}
	thread := &starlark.Thread{Name: "check"}
	thread.SetMaxExecutionSteps(maxSteps)
	thread.OnMaxSteps = func(th *starlark.Thread) {
		th.Cancel(fmt.Sprintf("step limit of %d exceeded", maxSteps))
	}
	// Module loading inside validate() resolves through the same pre-resolved
	// module graph, with flow builtins refused on module threads too. The
	// cyclic-load guard tracks each canonical module ID separately so a
	// module that loads a sibling (wave.star -> @drover/wave -> @drover/lib)
	// resolves; only a true cycle (a module loading itself, directly or
	// transitively) is refused.
	loading := map[string]bool{}
	thread.Load = func(th *starlark.Thread, spec string) (starlark.StringDict, error) {
		canonID, err := resolveLoadSpecifier(spec, "")
		if err != nil {
			return nil, err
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
			"agent":     refuse("agent"),
			"implement": refuse("implement"),
			"parallel":  refuse("parallel"),
			"pipeline":  refuse("pipeline"),
			"phase":     refuse("phase"),
			"log":       pre["log"],
		}
		_, moduleProg, err := starlark.SourceProgramOptions(&syntax.FileOptions{}, canonID, src, isModulePredeclared)
		if err != nil {
			return nil, fmt.Errorf("module %s: %w", canonID, err)
		}
		return moduleProg.Init(th, modulePre)
	}
	globals, err := prog.Init(thread, pre)
	if err != nil {
		return "", nil, fmt.Errorf("%s", errText(err))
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
	// A validate() return dict may carry "summary" (a string) and "models"
	// (a list of model names to resolve).
	if dict, ok := result.(*starlark.Dict); ok {
		if v, found, _ := dict.Get(starlark.String("summary")); found {
			if s, ok := starlark.AsString(v); ok {
				summary = s
			}
		}
		if v, found, _ := dict.Get(starlark.String("models")); found {
			seq, ok := asSequence(v)
			if !ok {
				return "", nil, fmt.Errorf("validate(): \"models\" must be a list of strings, got %s", v.Type())
			}
			for i := 0; i < seq.Len(); i++ {
				m, ok := starlark.AsString(seq.Index(i))
				if !ok {
					return "", nil, fmt.Errorf("validate(): \"models\"[%d] must be a string, got %s", i, seq.Index(i).Type())
				}
				if _, err := cfg.Routes.Resolve(m, ""); err != nil {
					return "", nil, fmt.Errorf("validate(): cannot resolve model %q: %w", m, err)
				}
				models = append(models, m)
			}
		}
	}
	return summary, models, nil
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
