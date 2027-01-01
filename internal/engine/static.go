package engine

import (
	"errors"
	"fmt"

	"go.starlark.net/resolve"
	"go.starlark.net/starlark"
	"go.starlark.net/syntax"
)

// staticChecks validates the resolved script before anything is created in
// RunDir: when requireMain is true (the root workflow script), a top-level
// def main() with no parameters; and every literal agent(...) or
// implement(...) call that resolves to the predeclared builtin (arity, no
// *args/**kwargs, allowed options, model present, literal model/effort
// resolvable). Calls to a local or parameter named agent or implement are
// left to the call-time checks. Loaded modules pass requireMain=false: they
// export helpers, not a main() entry point.
func staticChecks(cfg Config, f *syntax.File, requireMain bool) error {
	var errs []error
	haveMain := false
	for _, stmt := range f.Stmts {
		if def, ok := stmt.(*syntax.DefStmt); ok && def.Name.Name == "main" {
			haveMain = true
			if len(def.Params) != 0 {
				errs = append(errs, fmt.Errorf("%s: main() must take no parameters", def.Def))
			}
		}
	}
	if requireMain && !haveMain {
		errs = append(errs, fmt.Errorf("%s: workflow must define main()", f.Path))
	}
	syntax.Walk(f, func(n syntax.Node) bool {
		call, ok := n.(*syntax.CallExpr)
		if !ok {
			return true
		}
		ident, ok := unparen(call.Fn).(*syntax.Ident)
		if !ok {
			return true
		}
		if what := flowBuiltin(ident); what != "" {
			if err := checkLiteralCall(cfg, what, call, literalOptionChecks[what]); err != nil {
				errs = append(errs, err)
			}
		}
		return true
	})
	return errors.Join(errs...)
}

// ScriptUsesImplement reports whether the root script or any resolved module
// calls the implement() builtin, so a caller can gate the v4 direct-repair
// semantics on the script's actual call surface. An unresolvable binding (a
// local named implement, a parse failure) counts as no implement(): the
// static checks report those errors on their own before anything runs.
func ScriptUsesImplement(script []byte, modules map[string][]byte) bool {
	if fileUsesImplement(script, "script", isPredeclared) {
		return true
	}
	for canonID, src := range modules {
		if fileUsesImplement(src, canonID, isModulePredeclared) {
			return true
		}
	}
	return false
}

// ScriptUsesAllowFallback reports whether the root script or any resolved
// module passes an allow_fallback= keyword argument to ANY call, or splats a
// ** expression as a call argument, so a caller can gate the v6
// fallback-spillover metaVersion on the script's actual call surface. The
// callee is deliberately not checked: an aliased (fn = agent;
// fn(..., allow_fallback=True)) or helper-wrapped call stamps the same
// version, and any use of the syntax at all must stamp v6 because a pre-v6
// binary rejects allow_fallback as an unknown option. A ** splat is counted
// because it can carry the keyword invisibly: fn("p", **{"allow_fallback":
// True}) never spells it as a keyword argument. Like ScriptUsesImplement, an
// unresolvable binding (a parse failure) counts as no: the static checks
// report those errors on their own before anything runs.
func ScriptUsesAllowFallback(script []byte, modules map[string][]byte) bool {
	if fileUsesKeyword(script, "script", isPredeclared, "allow_fallback") {
		return true
	}
	for canonID, src := range modules {
		if fileUsesKeyword(src, canonID, isModulePredeclared, "allow_fallback") {
			return true
		}
	}
	return false
}

// ScriptUsesComposition reports whether the root script or any resolved
// module uses the composition surface at all: a reference to the
// compose_tree() builtin (which resolves to Predeclared, so a local shadow
// never counts), or a base= keyword argument on a call whose callee could
// reach agent() or implement(). A caller gates the v8 composition metaVersion
// on it, so an ordinary script never bumps past its v1-v7 tier. A base= passed
// to a user `def` declared in the file, or to a builtin other than
// agent/implement, never reaches a drover option parser and does NOT stamp v8;
// a call through a variable, parameter, load() or dynamic expression does,
// because such a binding can alias agent()/implement(). A ** splat is
// deliberately NOT counted here (it is for allow_fallback): every legacy
// script using keyword splats would falsely stamp v8, and an indirect base= a
// pre-v8 binary rejects loudly rather than mis-executes.
func ScriptUsesComposition(script []byte, modules map[string][]byte) bool {
	if fileUsesComposition(script, "script", isPredeclared) {
		return true
	}
	for canonID, src := range modules {
		if fileUsesComposition(src, canonID, isModulePredeclared) {
			return true
		}
	}
	return false
}

// ScriptUsesDeadline reports whether the root script or any resolved module
// passes a deadline= keyword argument to a call that could reach agent() or
// implement(), including through an indirect call's ** splat (the dict can
// carry the keyword without spelling it). A caller gates the v9
// per-call-deadline metaVersion on it, so an ordinary script never bumps past
// its v1-v8 tier. Like ScriptUsesComposition, the callee is checked: a
// deadline= passed to a user `def` declared in the file, or to a builtin other
// than agent/implement, never reaches a drover option parser and does NOT
// stamp v9. A call through a variable, load() or other dynamic binding does,
// because such a binding can alias agent()/implement(); a pre-v9 binary
// rejects deadline= as an unknown option, so failing closed there is the
// intended behavior. The ** splat is counted only on such a non-literal callee
// (the shape that can alias a flow builtin), so an ordinary `def` helper
// called with **kwargs keeps the lower tier. A run the static gate still
// misses refuses deadline= at call time through Config.DisableDeadline.
func ScriptUsesDeadline(script []byte, modules map[string][]byte) bool {
	if fileUsesDeadline(script, "script", isPredeclared) {
		return true
	}
	for canonID, src := range modules {
		if fileUsesDeadline(src, canonID, isModulePredeclared) {
			return true
		}
	}
	return false
}

// fileUsesDeadline compiles one file with its resolver surface and walks the
// resolved AST for a deadline= keyword argument, or a ** splat on a callee
// that can alias a flow builtin, on a call that can reach a drover builtin.
func fileUsesDeadline(src []byte, filename string, predeclared func(string) bool) bool {
	return fileUsesFlowOption(src, filename, predeclared, optionGate{option: "deadline", splat: true})
}

// fileUsesComposition compiles one file with its resolver surface and walks
// the resolved AST for a compose_tree() reference or a base= keyword argument
// on a call that can reach a drover builtin.
func fileUsesComposition(src []byte, filename string, predeclared func(string) bool) bool {
	return fileUsesFlowOption(src, filename, predeclared, optionGate{option: "base", builtin: "compose_tree"})
}

// optionGate is one flow-option version gate: the keyword option it looks for
// on a call to a builtin-reachable callee, the predeclared builtin name whose
// bare reference also trips it, and whether a ** splat can carry the option.
type optionGate struct {
	option  string
	builtin string
	splat   bool
}

// fileUsesFlowOption is the one AST walk shared by the flow-option gates: it
// compiles one file with its resolver surface, records the file's own `def`
// names, and reports whether the file trips the gate — a reference to the
// gate's predeclared builtin, or a call that could reach agent()/implement()
// passing the gate's option. A ** splat counts only for a gate that sets it,
// and only on a non-literal callee (an alias or dynamic binding that can carry
// the option invisibly); a literal agent(**...) call is rejected by the static
// checks anyway, so its version tier does not matter.
func fileUsesFlowOption(src []byte, filename string, predeclared func(string) bool, gate optionGate) bool {
	file, _, err := starlark.SourceProgramOptions(&syntax.FileOptions{}, filename, src, predeclared)
	if err != nil {
		return false
	}
	defs := map[*syntax.Ident]bool{}
	syntax.Walk(file, func(n syntax.Node) bool {
		if def, ok := n.(*syntax.DefStmt); ok {
			defs[def.Name] = true
		}
		return true
	})
	found := false
	syntax.Walk(file, func(n syntax.Node) bool {
		switch n := n.(type) {
		case *syntax.Ident:
			if gate.builtin != "" && n.Name == gate.builtin && predeclaredBinding(n) {
				found = true
				return false
			}
		case *syntax.CallExpr:
			if !callAcceptsFlowOption(n.Fn, defs) {
				return true
			}
			if callUsesFlowOption(n, gate.option, gate.splat && !isLiteralFlowBuiltin(n.Fn)) {
				found = true
				return false
			}
		}
		return true
	})
	return found
}

// callUsesFlowOption reports whether one call passes option as a keyword
// argument, or (when countSplat is set) splats a ** expression that can carry
// it. A literal splatted dict is inspected for the key, so a ** splat that
// names some other option (allow_fallback) never stamps the version; an opaque
// splat (a variable, a call) can carry the key invisibly and counts.
func callUsesFlowOption(call *syntax.CallExpr, option string, countSplat bool) bool {
	for _, a := range call.Args {
		switch a := a.(type) {
		case *syntax.BinaryExpr:
			if a.Op != syntax.EQ {
				continue
			}
			if id, ok := a.X.(*syntax.Ident); ok && id.Name == option {
				return true
			}
		case *syntax.UnaryExpr:
			if countSplat && a.Op == syntax.STARSTAR && splatCarriesOption(a.X, option) {
				return true
			}
		}
	}
	return false
}

// splatCarriesOption reports whether the ** expression x can carry option as a
// key: a literal dict with literal keys is checked for that key, while any
// other expression, a non-entry item, or a computed (non-literal) key can name
// the option invisibly and counts.
func splatCarriesOption(x syntax.Expr, option string) bool {
	dict, ok := unparen(x).(*syntax.DictExpr)
	if !ok {
		return true // opaque: the dict's keys are unknown
	}
	for _, item := range dict.List {
		entry, ok := item.(*syntax.DictEntry)
		if !ok {
			return true
		}
		if _, lit := entry.Key.(*syntax.Literal); !lit {
			return true // computed key: could name the option
		}
		if k, isStr := stringLiteral(entry.Key); isStr && k == option {
			return true
		}
	}
	return false
}

// isLiteralFlowBuiltin reports whether a call's callee is the predeclared
// agent or implement builtin itself, rather than a binding that could alias
// one. A literal call's option list is checked statically, so a ** splat on
// it is a static error and needs no version stamp.
func isLiteralFlowBuiltin(fn syntax.Expr) bool {
	ident, ok := unparen(fn).(*syntax.Ident)
	if !ok {
		return false
	}
	if ident.Name != "agent" && ident.Name != "implement" {
		return false
	}
	b, ok := ident.Binding.(*resolve.Binding)
	return ok && b.Scope == resolve.Predeclared
}

// callAcceptsFlowOption reports whether an option keyword argument (base= for
// the v8 composition gate, deadline= for the v9 per-call-deadline gate) on a
// call to fn can reach a drover builtin that accepts it. A non-Ident callee (a
// call result, an index, an attribute) is dynamic, so the callee is unknown
// and counted. A plain name is excluded only when it is a user `def` declared
// in this file — the resolver points every reference at the def's own name
// ident — or a builtin other than agent/implement, whose option parser never
// accepts these options. Every other binding (a local, parameter, load() or
// module global that could still be an alias of agent/implement, `f = agent;
// f(..., base="")`) is counted: an alias would otherwise stamp a legacy
// metaVersion for a script a pre-v8/v9 binary rejects at its first option
// keyword. An explicit option on a pre-v8/v9 run also fails closed at call
// time (composeBase, deadlineGate), so a dynamic call the classifier misses
// still refuses.
func callAcceptsFlowOption(fn syntax.Expr, defs map[*syntax.Ident]bool) bool {
	ident, ok := unparen(fn).(*syntax.Ident)
	if !ok {
		return true
	}
	switch b, ok := ident.Binding.(*resolve.Binding); {
	case !ok:
		return true
	case b.Scope == resolve.Predeclared, b.Scope == resolve.Universal:
		return ident.Name == "agent" || ident.Name == "implement"
	default:
		return !defs[b.First]
	}
}

// predeclaredBinding reports whether ident resolves to a predeclared name, so
// a local shadow named compose_tree is never mistaken for the builtin.
func predeclaredBinding(ident *syntax.Ident) bool {
	b, ok := ident.Binding.(*resolve.Binding)
	return ok && b.Scope == resolve.Predeclared
}

// fileUsesKeyword compiles one file with its resolver surface and walks the
// resolved AST for any call that passes the named keyword argument, or that
// splats a ** expression (whose dict can carry that keyword invisibly),
// regardless of the callee.
func fileUsesKeyword(src []byte, filename string, predeclared func(string) bool, keyword string) bool {
	file, _, err := starlark.SourceProgramOptions(&syntax.FileOptions{}, filename, src, predeclared)
	if err != nil {
		return false
	}
	found := false
	syntax.Walk(file, func(n syntax.Node) bool {
		call, ok := n.(*syntax.CallExpr)
		if !ok {
			return true
		}
		for _, a := range call.Args {
			switch a := a.(type) {
			case *syntax.BinaryExpr:
				if a.Op == syntax.EQ {
					if id, ok := a.X.(*syntax.Ident); ok && id.Name == keyword {
						found = true
						return false
					}
				}
			case *syntax.UnaryExpr:
				// **kwargs: the splatted dict may carry the keyword without
				// ever spelling it as a keyword argument.
				if a.Op == syntax.STARSTAR {
					found = true
					return false
				}
			}
		}
		return true
	})
	return found
}

// fileUsesImplement compiles one file with its resolver surface and walks the
// resolved AST for an implement() call.
func fileUsesImplement(src []byte, filename string, predeclared func(string) bool) bool {
	file, _, err := starlark.SourceProgramOptions(&syntax.FileOptions{}, filename, src, predeclared)
	if err != nil {
		return false
	}
	return astUsesImplement(file)
}

// astUsesImplement walks the resolved file for any identifier that resolves to
// the predeclared implement builtin, not only a direct call's callee: an
// alias (`fn = implement; fn(...)`) or a load-level reference stamps the same
// v4 metaVersion, while a local shadow never resolves to Predeclared and stays
// excluded.
func astUsesImplement(f *syntax.File) bool {
	found := false
	syntax.Walk(f, func(n syntax.Node) bool {
		ident, ok := n.(*syntax.Ident)
		if !ok {
			return true
		}
		if flowBuiltin(ident) == "implement" {
			found = true
			return false
		}
		return true
	})
	return found
}

// unparen unwraps transparent parentheses around an expression.
func unparen(e syntax.Expr) syntax.Expr {
	for {
		p, ok := e.(*syntax.ParenExpr)
		if !ok {
			return e
		}
		e = p.X
	}
}

// flowBuiltin returns the builtin's name when ident resolves to a
// predeclared flow builtin whose literal calls get static checks, else "".
// Calls to a local, parameter or module global with the same name are left
// to the call-time checks.
func flowBuiltin(ident *syntax.Ident) string {
	if ident.Name != "agent" && ident.Name != "implement" {
		return ""
	}
	b, ok := ident.Binding.(*resolve.Binding)
	if !ok || b.Scope != resolve.Predeclared {
		return ""
	}
	return ident.Name
}

// scanCallArgs classifies one literal call's arguments: the positional count
// and the keyword expressions, rejecting *args and **kwargs for what.
func scanCallArgs(what string, call *syntax.CallExpr) (int, map[string]syntax.Expr, error) {
	var positional int
	kwargs := map[string]syntax.Expr{}
	for _, a := range call.Args {
		switch a := a.(type) {
		case *syntax.UnaryExpr:
			if a.Op == syntax.STAR || a.Op == syntax.STARSTAR {
				return 0, nil, fmt.Errorf("%s: %s() does not accept *args or **kwargs", call.Lparen, what)
			}
			positional++
		case *syntax.BinaryExpr:
			if a.Op == syntax.EQ {
				// the parser enforces the name=expr form of keyword arguments
				kwargs[a.X.(*syntax.Ident).Name] = a.Y
				continue
			}
			positional++
		default:
			positional++
		}
	}
	return positional, kwargs, nil
}

// checkLiteralModel resolves a literal model/effort pair when both are
// string literals; a dynamic expression is left to call time.
func checkLiteralModel(cfg Config, what string, call *syntax.CallExpr, kwargs map[string]syntax.Expr) error {
	modelExpr, ok := kwargs["model"]
	if !ok {
		return fmt.Errorf("%s: %s() requires a model keyword", call.Lparen, what)
	}
	model, ok := stringLiteral(modelExpr)
	if !ok {
		return nil // dynamic model: resolved at call time
	}
	effort := ""
	if e, ok := kwargs["effort"]; ok {
		s, lit := stringLiteral(e)
		if !lit {
			return nil // dynamic effort: resolved at call time
		}
		effort = s
	}
	if _, err := cfg.Routes.Resolve(model, effort); err != nil {
		return fmt.Errorf("%s: %s: cannot resolve model %q effort %q: %w", call.Lparen, what, model, effort, err)
	}
	return nil
}

// literalOptionChecks maps each flow builtin whose literal calls get static
// checks to its option-name policy.
var literalOptionChecks = map[string]func(string) error{
	"agent":     checkOptionName,
	"implement": checkImplementOptionName,
}

// checkLiteralCall applies the option rules to one literal agent(...) or
// implement(...) call: exactly one positional prompt, only the call kind's
// keyword options, and a resolvable literal model/effort pair.
func checkLiteralCall(cfg Config, what string, call *syntax.CallExpr, checkName func(string) error) error {
	positional, kwargs, err := scanCallArgs(what, call)
	if err != nil {
		return err
	}
	if positional != 1 {
		return fmt.Errorf("%s: %s() takes exactly one positional argument (prompt), got %d", call.Lparen, what, positional)
	}
	for name := range kwargs {
		if err := checkName(name); err != nil {
			return fmt.Errorf("%s: %s: %w", call.Lparen, what, err)
		}
	}
	if err := checkLiteralDeadline(what, call, kwargs); err != nil {
		return err
	}
	return checkLiteralModel(cfg, what, call, kwargs)
}

// checkLiteralDeadline validates a literal string deadline= option through the
// same parser the call-time check uses, so `drover run --check` catches a
// malformed or non-positive literal deadline upfront. A dynamic expression is
// left to call time.
func checkLiteralDeadline(what string, call *syntax.CallExpr, kwargs map[string]syntax.Expr) error {
	expr, ok := kwargs["deadline"]
	if !ok {
		return nil
	}
	raw, lit := stringLiteral(expr)
	if !lit {
		return nil // dynamic deadline: resolved at call time
	}
	if _, err := parseDeadlineOption(raw); err != nil {
		return fmt.Errorf("%s: %s: %w", call.Lparen, what, err)
	}
	return nil
}

// stringLiteral unwraps parentheses and returns the value of a string literal.
func stringLiteral(e syntax.Expr) (string, bool) {
	lit, ok := unparen(e).(*syntax.Literal)
	if !ok || lit.Token != syntax.STRING {
		return "", false
	}
	s, ok := lit.Value.(string)
	return s, ok
}
