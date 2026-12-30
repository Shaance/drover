package engine

import (
	"fmt"
	"strings"
	"sync"

	"go.starlark.net/starlark"
)

// asSequence accepts only a list or a tuple as parallel thunks or pipeline
// items; strings and other indexables are rejected.
func asSequence(v starlark.Value) (starlark.Indexable, bool) {
	switch v := v.(type) {
	case *starlark.List:
		return v, true
	case starlark.Tuple:
		return v, true
	}
	return nil, false
}

func checkCallable(seq starlark.Indexable, what string) error {
	for i := 0; i < seq.Len(); i++ {
		if _, ok := seq.Index(i).(starlark.Callable); !ok {
			return fmt.Errorf("%s %d is not callable (got %s)", what, i, seq.Index(i).Type())
		}
	}
	return nil
}

// flowGuard fails the workflow when the calling thread's stack shares a
// function with an ancestor branch: recursion through the host builtins,
// which resets the interpreter's per-thread recursion check and step budget.
func (h *host) flowGuard(t *starlark.Thread, what string) error {
	if name, pos := flowRecursion(t); name != "" {
		return h.r.fail(fmt.Errorf("%s: recursion through host builtins: function %s at %s is already active on an ancestor branch", what, name, pos))
	}
	return nil
}

// fanout runs fn(i, thread) for i in [0,n) on its own goroutine and thread,
// each with the call-tree path base[i], and returns results in input order.
// Results are frozen before crossing back to the parent thread.
func (h *host) fanout(parent *starlark.Thread, base string, n int, fn func(i int, ct *starlark.Thread) (starlark.Value, error)) ([]starlark.Value, error) {
	res := make([]starlark.Value, n)
	errs := make([]error, n)
	var wg sync.WaitGroup
	for i := 0; i < n; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			ct := h.newThread(parent, fmt.Sprintf("%s[%d]", base, i))
			ts(ct).inFanout = true
			v, err := fn(i, ct)
			if err == nil && v != nil {
				err = freezeForSharing(v)
			}
			if err != nil {
				err = withCallSite(parent, err)
				h.r.stop(err)
			}
			res[i], errs[i] = v, err
		}(i)
	}
	wg.Wait()
	for _, err := range errs {
		if err != nil {
			return nil, err
		}
	}
	return res, nil
}

func (h *host) parallel(t *starlark.Thread, b *starlark.Builtin, args starlark.Tuple, kwargs []starlark.Tuple) (starlark.Value, error) {
	if h.loading > 0 {
		return nil, h.r.fail(fmt.Errorf("parallel() called while the module is loading; call it from main()"))
	}
	if len(kwargs) > 0 || len(args) != 1 {
		return nil, h.r.fail(fmt.Errorf("parallel: want parallel(thunks)"))
	}
	thunks, ok := asSequence(args[0])
	if !ok {
		return nil, h.r.fail(fmt.Errorf("parallel: thunks must be a list or tuple, got %s", args[0].Type()))
	}
	if err := checkCallable(thunks, "parallel: thunk"); err != nil {
		return nil, h.r.fail(err)
	}
	if err := h.flowGuard(t, "parallel"); err != nil {
		return nil, err
	}
	if err := freezeForSharing(args[0]); err != nil {
		return nil, h.r.fail(err)
	}
	base := ts(t).next("parallel")
	// Each parallel() frame gets its own path-reservation scope, bound to the
	// enclosing branch's binding so a nested frame checks and registers across
	// the whole enclosing chain — nesting can then neither bypass the guard
	// nor self-conflict with the enclosing pipeline() item's own reservation,
	// because the enclosing frame's owner is carried per level. Siblings
	// reserve under their branch call-tree path: two thunks inside one frame
	// are concurrent and must not share a single reservation. Child threads
	// inherit their parent's binding everywhere else (pipeline stages, nested
	// flows), so the guard follows the frame.
	scope := newPathScope()
	res, err := h.fanout(t, base, thunks.Len(), func(i int, ct *starlark.Thread) (starlark.Value, error) {
		ts(ct).scope = &scopeBinding{parent: ts(t).scope, scope: scope, owner: ts(ct).path}
		return starlark.Call(ct, thunks.Index(i), nil, nil)
	})
	if err != nil {
		return nil, err
	}
	return starlark.NewList(res), nil
}

func (h *host) pipeline(t *starlark.Thread, b *starlark.Builtin, args starlark.Tuple, kwargs []starlark.Tuple) (starlark.Value, error) {
	if h.loading > 0 {
		return nil, h.r.fail(fmt.Errorf("pipeline() called while the module is loading; call it from main()"))
	}
	if len(kwargs) > 0 || len(args) < 2 {
		return nil, h.r.fail(fmt.Errorf("pipeline: want pipeline(items, stage1, stage2, ...)"))
	}
	items, ok := asSequence(args[0])
	if !ok {
		return nil, h.r.fail(fmt.Errorf("pipeline: items must be a list or tuple, got %s", args[0].Type()))
	}
	stages := starlark.Tuple(args[1:])
	if err := checkCallable(stages, "pipeline: stage"); err != nil {
		return nil, h.r.fail(err)
	}
	if err := h.flowGuard(t, "pipeline"); err != nil {
		return nil, err
	}
	for _, a := range args {
		if err := freezeForSharing(a); err != nil {
			return nil, h.r.fail(err)
		}
	}
	base := ts(t).next("pipeline")
	// Each pipeline() frame gets its own path-reservation scope, bound to the
	// enclosing branch's binding: different items run concurrently and must
	// keep disjoint paths unless one passes allow_overlap, exactly like
	// parallel() siblings. Each item thread reserves under its own owner —
	// its call-tree path, unique per item and stable across resume — which
	// its sequential stage threads inherit, so the stages of ONE item may
	// call implement() on the same paths without self-conflicting while
	// different items still refuse overlapping paths. Child threads inherit
	// their parent's binding everywhere else (nested flows), so the guard
	// follows the frame.
	scope := newPathScope()
	res, err := h.fanout(t, base, items.Len(), func(i int, ct *starlark.Thread) (starlark.Value, error) {
		ts(ct).scope = &scopeBinding{parent: ts(t).scope, scope: scope, owner: ts(ct).path}
		item, idx := items.Index(i), starlark.MakeInt(i)
		v, err := h.runStage(ct, stages[0], starlark.Tuple{item, idx}, 0)
		if err != nil {
			return nil, err
		}
		for j, s := range stages[1:] {
			// every stage runs, even when the previous result is None
			v, err = h.runStage(ct, s, starlark.Tuple{v, item, idx}, j+1)
			if err != nil {
				return nil, err
			}
		}
		return v, nil
	})
	if err != nil {
		return nil, err
	}
	return starlark.NewList(res), nil
}

// runStage invokes one pipeline stage on its own sub-thread, so the call tree
// path names the stage and the stage gets its own per-builtin counters. The
// result is frozen before the next stage (another thread) receives it.
func (h *host) runStage(itemThread *starlark.Thread, stage starlark.Value, args starlark.Tuple, j int) (starlark.Value, error) {
	st := h.newThread(itemThread, fmt.Sprintf("%s/stage%d", ts(itemThread).path, j))
	v, err := starlark.Call(st, stage, args, nil)
	if err != nil {
		return nil, err
	}
	if v != nil {
		if err := freezeForSharing(v); err != nil {
			return nil, err
		}
	}
	return v, nil
}

// plan declares the workflow's upfront pipeline tree: a non-empty list of
// stage names, where a trailing "?" marks an optional stage (rendered "if
// needed" until a later stage starts). It is callable only from main(),
// outside any parallel()/pipeline() fanout and never during module load. The
// declaration is emitted once to progress.jsonl as a "plan" event (never to
// journal.jsonl, which fails closed on unknown line types); the first call
// wins, so a resume replaying the script re-emits nothing.
func (h *host) plan(t *starlark.Thread, b *starlark.Builtin, args starlark.Tuple, kwargs []starlark.Tuple) (starlark.Value, error) {
	if h.loading > 0 {
		return nil, h.r.fail(fmt.Errorf("plan() called while the module is loading; call it from main()"))
	}
	if ts(t).inFanout {
		return nil, h.r.fail(fmt.Errorf("plan() called inside a parallel()/pipeline() branch; call it from main() before any fanout"))
	}
	if h.planDeclared {
		return starlark.None, nil // first call wins on replay
	}
	if len(kwargs) > 0 || len(args) != 1 {
		return nil, h.r.fail(fmt.Errorf("plan: want plan(stages)"))
	}
	seq, ok := asSequence(args[0])
	if !ok {
		return nil, h.r.fail(fmt.Errorf("plan: stages must be a list or tuple, got %s", args[0].Type()))
	}
	if seq.Len() == 0 {
		return nil, h.r.fail(fmt.Errorf("plan: stages must be a non-empty list"))
	}
	stages := make([]PlanStage, 0, seq.Len())
	seen := map[string]bool{}
	for i := 0; i < seq.Len(); i++ {
		s, ok := seq.Index(i).(starlark.String)
		if !ok {
			return nil, h.r.fail(fmt.Errorf("plan: stage %d is not a string (got %s)", i, seq.Index(i).Type()))
		}
		name := string(s)
		optional := false
		if strings.HasSuffix(name, "?") {
			name = strings.TrimSuffix(name, "?")
			optional = true
		}
		if name == "" {
			return nil, h.r.fail(fmt.Errorf("plan: stage %d has an empty name", i))
		}
		if seen[name] {
			return nil, h.r.fail(fmt.Errorf("plan: duplicate stage name %q", name))
		}
		seen[name] = true
		stages = append(stages, PlanStage{Name: name, Optional: optional})
	}
	h.planDeclared = true
	h.r.telemetry.emitPlan(stages)
	return starlark.None, nil
}
