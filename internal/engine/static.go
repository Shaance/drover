package engine

import (
	"errors"
	"fmt"

	"go.starlark.net/resolve"
	"go.starlark.net/syntax"
)

// staticChecks validates the resolved script before anything is created in
// RunDir: a top-level def main() with no parameters, and every literal
// agent(...) or implement(...) call that resolves to the predeclared builtin
// (arity, no *args/**kwargs, allowed options, model present, literal
// model/effort resolvable). Calls to a local or parameter named agent or
// implement are left to the call-time checks.
func staticChecks(cfg Config, f *syntax.File) error {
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
	if !haveMain {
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
		switch flowBuiltin(ident) {
		case "agent":
			if err := checkLiteralAgent(cfg, call); err != nil {
				errs = append(errs, err)
			}
		case "implement":
			if err := checkLiteralImplement(cfg, call); err != nil {
				errs = append(errs, err)
			}
		}
		return true
	})
	return errors.Join(errs...)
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

// checkLiteralAgent applies the option rules to one literal agent(...) call.
func checkLiteralAgent(cfg Config, call *syntax.CallExpr) error {
	positional, kwargs, err := scanCallArgs("agent", call)
	if err != nil {
		return err
	}
	if positional != 1 {
		return fmt.Errorf("%s: agent() takes exactly one positional argument (prompt), got %d", call.Lparen, positional)
	}
	for name := range kwargs {
		if err := checkOptionName(name); err != nil {
			return fmt.Errorf("%s: agent: %w", call.Lparen, err)
		}
	}
	return checkLiteralModel(cfg, "agent", call, kwargs)
}

// checkLiteralImplement applies the option rules to one literal
// implement(...) call.
func checkLiteralImplement(cfg Config, call *syntax.CallExpr) error {
	positional, kwargs, err := scanCallArgs("implement", call)
	if err != nil {
		return err
	}
	if positional != 1 {
		return fmt.Errorf("%s: implement() takes exactly one positional argument (prompt), got %d", call.Lparen, positional)
	}
	for name := range kwargs {
		if err := checkImplementOptionName(name); err != nil {
			return fmt.Errorf("%s: implement: %w", call.Lparen, err)
		}
	}
	return checkLiteralModel(cfg, "implement", call, kwargs)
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
