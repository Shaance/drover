package engine

import (
	"errors"
	"fmt"

	"go.starlark.net/starlark"
)

// activeFrames snapshots the script function frames on t's stack, keyed by
// declaration position: a frame's identity is its function's Position (the
// def or lambda keyword), not its current instruction, so a second flow site
// inside one function still counts as the same function. Frames are read
// through the debugger API while the flow builtin is active on t, or
// suspended inside it when a parent is snapshotted by its children; the
// identities are copied out and no frame is retained. Builtin frames are
// skipped by type, never by filename, so a script file named "<builtin>"
// still tracks its own functions.
func activeFrames(t *starlark.Thread) map[string]string {
	out := map[string]string{}
	for depth := 0; depth < t.CallStackDepth(); depth++ {
		fr := t.DebugFrame(depth)
		if fn, ok := fr.Callable().(*starlark.Function); ok {
			out[fn.Position().String()] = fn.Name()
		}
	}
	return out
}

// flowRecursion returns the name and declaration position of a function on
// t's stack that is also active on an ancestor branch, if any.
func flowRecursion(t *starlark.Thread) (name, pos string) {
	for id, n := range activeFrames(t) {
		if _, ok := ts(t).ancestors[id]; ok {
			return n, id
		}
	}
	return "", ""
}

// callSiteError attaches a suspended parent's flow call site to a child
// error that carries no script frame of its own (a builtin invoked as the
// thunk), so the run error still names a script file:line.
type callSiteError struct {
	site string
	err  error
}

func (e *callSiteError) Error() string { return e.site + ": " + e.err.Error() }
func (e *callSiteError) Unwrap() error { return e.err }

// callSite returns the innermost script frame on t's stack — where a
// suspended parent is stopped inside its flow builtin — as file:line:col in
// name, or "" when the stack has no script frame.
func callSite(t *starlark.Thread) string {
	for depth := 0; depth < t.CallStackDepth(); depth++ {
		fr := t.DebugFrame(depth)
		if fn, ok := fr.Callable().(*starlark.Function); ok {
			return fmt.Sprintf("%s in %s", fr.Position(), fn.Name())
		}
	}
	return ""
}

// withCallSite attaches the parent's flow call site to a child error that
// carries no script frame of its own. Child traces that already name a
// script position are kept as they are: a captured backtrace frame sits at a
// real line, while builtin frames sit at 0:0.
func withCallSite(parent *starlark.Thread, err error) error {
	var cs *callSiteError
	if errors.As(err, &cs) {
		return err
	}
	var ee *starlark.EvalError
	if errors.As(err, &ee) {
		for _, fr := range ee.CallStack {
			if fr.Pos.Line > 0 {
				return err
			}
		}
	}
	if site := callSite(parent); site != "" {
		return &callSiteError{site: site, err: err}
	}
	return err
}
