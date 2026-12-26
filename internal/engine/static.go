package engine

import (
	"errors"
	"fmt"

	"go.starlark.net/resolve"
	"go.starlark.net/syntax"
)

// staticChecks validates the resolved script before anything is created in
// RunDir: a top-level def main() with no parameters, and every literal
// agent(...) call that resolves to the predeclared builtin (arity, no
// *args/**kwargs, allowed options, model present, literal model/effort
// resolvable). Calls to a local or parameter named agent are left to the
// call-time checks.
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
		if !ok || !isPredeclaredAgent(ident) {
			return true
		}
		if err := checkLiteralAgent(cfg, call); err != nil {
			errs = append(errs, err)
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

// isPredeclaredAgent reports whether ident resolves to the predeclared agent
// builtin, not to a local, parameter or module global with the same name.
func isPredeclaredAgent(ident *syntax.Ident) bool {
	if ident.Name != "agent" {
		return false
	}
	b, ok := ident.Binding.(*resolve.Binding)
	return ok && b.Scope == resolve.Predeclared
}

// checkLiteralAgent applies the option rules to one literal agent(...) call.
func checkLiteralAgent(cfg Config, call *syntax.CallExpr) error {
	pos := call.Lparen
	var positional int
	kwargs := map[string]syntax.Expr{}
	for _, a := range call.Args {
		switch a := a.(type) {
		case *syntax.UnaryExpr:
			if a.Op == syntax.STAR || a.Op == syntax.STARSTAR {
				return fmt.Errorf("%s: agent() does not accept *args or **kwargs", pos)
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
	if positional != 1 {
		return fmt.Errorf("%s: agent() takes exactly one positional argument (prompt), got %d", pos, positional)
	}
	for name := range kwargs {
		if err := checkOptionName(name); err != nil {
			return fmt.Errorf("%s: agent: %w", pos, err)
		}
	}
	modelExpr, ok := kwargs["model"]
	if !ok {
		return fmt.Errorf("%s: agent() requires a model keyword", pos)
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
		return fmt.Errorf("%s: agent: cannot resolve model %q effort %q: %w", pos, model, effort, err)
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
