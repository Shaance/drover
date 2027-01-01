package engine

import (
	"fmt"
	"strings"

	"go.starlark.net/starlark"
)

// implementOptions is the implement() keyword set; anything else is rejected.
var implementOptions = map[string]bool{
	"model": true, "effort": true, "paths": true, "checks": true,
	"ignore_globs": true, "label": true, "phase": true, "allow_overlap": true,
	"allow_fallback": true, "base": true, "deadline": true,
}

// checkImplementOptionName rejects an implement() option name, with a
// specific message for the agent() options implement() deliberately lacks.
// Shared by the static checks and the call-time unpacking so both enforce
// one policy.
func checkImplementOptionName(name string) error {
	if implementOptions[name] {
		return nil
	}
	switch name {
	case "schema", "artifact":
		return fmt.Errorf("option %q is not supported by implement()", name)
	case "disallowedTools", "isolation":
		return fmt.Errorf("option %q is rejected: drover cannot enforce it on every executor", name)
	default:
		return fmt.Errorf("unknown option %q", name)
	}
}

// stringList converts a Starlark list or tuple of strings, naming the
// offending element in the error.
func stringList(v starlark.Value, what string) ([]string, error) {
	if v == nil {
		return nil, fmt.Errorf("%s is required", what)
	}
	seq, ok := asSequence(v)
	if !ok {
		return nil, fmt.Errorf("%s must be a list of strings, got %s", what, v.Type())
	}
	out := make([]string, 0, seq.Len())
	for i := 0; i < seq.Len(); i++ {
		s, ok := starlark.AsString(seq.Index(i))
		if !ok {
			return nil, fmt.Errorf("%s[%d] must be a string, got %s", what, i, seq.Index(i).Type())
		}
		out = append(out, s)
	}
	return out, nil
}

// checkRelPath validates one implement() path with herder's path rules:
// relative, no leading slash, no glob metacharacter, and no empty, "." or
// ".." segment, so a writer can never escape its worktree or address an
// ambiguous path. A ".git" segment is refused too: git metadata is never an
// authorized path. A single trailing "/" on a directory path is allowed and
// normalized away by normRelPath; a doubled one still leaves an empty
// segment and is refused.
func checkRelPath(p string) error {
	if p == "" {
		return fmt.Errorf("empty path")
	}
	if strings.HasPrefix(p, "/") {
		return fmt.Errorf("path %q is absolute", p)
	}
	if strings.ContainsAny(p, "*?[") {
		return fmt.Errorf("path %q is a glob pattern: paths accepts literal file or directory prefixes (e.g. cmd/drover/), not glob patterns", p)
	}
	for _, seg := range strings.Split(normRelPath(p), "/") {
		switch seg {
		case "":
			return fmt.Errorf("path %q has an empty segment", p)
		case ".", "..":
			return fmt.Errorf("path %q contains %q", p, seg)
		case ".git":
			return fmt.Errorf("path %q addresses git metadata (%q); refusing", p, seg)
		}
	}
	return nil
}

// normRelPath strips the single trailing slash checkRelPath allows on a
// directory path, so "pkg/slug/" is stored and dispatched as "pkg/slug".
func normRelPath(p string) string {
	return strings.TrimSuffix(p, "/")
}

// NormalizeRelPath validates and normalizes one relative path prefix with
// implement()'s own rules, for callers outside the engine that must reject a
// bad path (or add one to a spec) before any executor work.
func NormalizeRelPath(p string) (string, error) {
	if err := checkRelPath(p); err != nil {
		return "", err
	}
	return normRelPath(p), nil
}

// unpackImplementArgs validates one implement() call's Starlark-level
// arguments at call time: exactly one positional prompt, only the implement
// keyword options (checked by name first so the policy messages win), then
// the value types. The direct contract itself (pinned base SHA, non-empty
// validated paths and checks, non-empty ignore globs) is validated once by
// NewDirectSpec in implement, before any journal write.
func unpackImplementArgs(args starlark.Tuple, kwargs []starlark.Tuple) (string, Options, []string, []string, []string, bool, error) {
	var opts Options
	if len(args) != 1 {
		return "", opts, nil, nil, nil, false, fmt.Errorf("implement: want exactly one positional argument (prompt), got %d", len(args))
	}
	for _, kv := range kwargs {
		if err := checkImplementOptionName(string(kv[0].(starlark.String))); err != nil {
			return "", opts, nil, nil, nil, false, fmt.Errorf("implement: %w", err)
		}
	}
	var prompt, model, effort, label, phase, base, deadline string
	var pathsV, checksV, globsV starlark.Value
	var allowOverlap, allowFallback bool
	if err := starlark.UnpackArgs("implement", args, kwargs,
		"prompt", &prompt, "model", &model, "paths", &pathsV, "checks", &checksV,
		"effort?", &effort, "ignore_globs?", &globsV,
		"label?", &label, "phase?", &phase, "allow_overlap?", &allowOverlap,
		"allow_fallback?", &allowFallback, "base?", &base, "deadline?", &deadline); err != nil {
		return "", opts, nil, nil, nil, false, err
	}
	if prompt == "" {
		return "", opts, nil, nil, nil, false, fmt.Errorf("implement: prompt must be non-empty")
	}
	if model == "" {
		return "", opts, nil, nil, nil, false, fmt.Errorf("implement: model must be non-empty")
	}
	paths, err := stringList(pathsV, "implement: paths")
	if err != nil {
		return "", opts, nil, nil, nil, false, err
	}
	checks, err := stringList(checksV, "implement: checks")
	if err != nil {
		return "", opts, nil, nil, nil, false, err
	}
	var globs []string
	if globsV != nil && globsV != starlark.None {
		if globs, err = stringList(globsV, "implement: ignore_globs"); err != nil {
			return "", opts, nil, nil, nil, false, err
		}
	}
	opts.Model, opts.Effort = model, effort
	opts.Label, opts.Phase = label, phase
	opts.Deadline, err = parseDeadlineOption(deadline)
	if err != nil {
		return "", opts, nil, nil, nil, false, fmt.Errorf("implement: %w", err)
	}
	opts.AllowFallback = allowFallback
	opts.BaseSHA = base
	return prompt, opts, paths, checks, globs, allowOverlap, nil
}

// implement is the implement() builtin: one worktree-isolated direct call
// verified through herder verify. It returns the uniform receipt dict on
// ok, verify_failed and failed; unresolved aborts the workflow (rule 4).
func (h *host) implement(t *starlark.Thread, b *starlark.Builtin, args starlark.Tuple, kwargs []starlark.Tuple) (starlark.Value, error) {
	if h.loading > 0 {
		return nil, h.r.fail(fmt.Errorf("implement() called while the module is loading; call it from main()"))
	}
	if err := h.flowGuard(t, "implement"); err != nil {
		return nil, err
	}
	prompt, opts, paths, checks, ignoreGlobs, allowOverlap, err := unpackImplementArgs(args, kwargs)
	if err != nil {
		return nil, h.r.fail(err)
	}
	if err := h.r.composeBase("implement", opts.BaseSHA, baseSet(kwargs, "base")); err != nil {
		return nil, h.r.fail(err)
	}
	if err := h.r.deadlineGate("implement", kwargs); err != nil {
		return nil, h.r.fail(err)
	}
	if opts.Phase == "" {
		// Inherit the thread's current phase() title, as agent() does.
		// Phase is not part of the call key, so this cannot change replay.
		opts.Phase = ts(t).phase
	}
	// base= replaces the run's configured base with a compose_tree() result
	// from this run; the call key hashes the spec's base SHA, so a
	// base-pinned call re-keys exactly like any other direct call.
	baseSHA := h.r.cfg.BaseSHA
	if opts.BaseSHA != "" {
		baseSHA = opts.BaseSHA
	}
	if baseSHA == "" {
		return nil, h.r.fail(fmt.Errorf("implement: no base SHA configured (engine Config.BaseSHA)"))
	}
	spec, err := NewDirectSpec(baseSHA, paths, checks, ignoreGlobs, allowOverlap)
	if err != nil {
		return nil, h.r.fail(fmt.Errorf("implement: %w", err))
	}
	route, err := h.r.cfg.Routes.Resolve(opts.Model, opts.Effort)
	if err != nil {
		return nil, h.r.fail(fmt.Errorf("implement: cannot resolve model %q effort %q: %w", opts.Model, opts.Effort, err))
	}
	path := ts(t).next("implement")
	key, err := directCallKey(path, prompt, route, spec)
	if err != nil {
		return nil, h.r.fail(fmt.Errorf("implement: %w", err))
	}
	call := DirectCall{Key: key, Path: path, Prompt: prompt, Label: opts.Label, Phase: opts.Phase, Model: opts.Model, RequestedEffort: opts.Effort, Route: route, Deadline: opts.Deadline, Direct: spec, AllowFallback: opts.AllowFallback}
	// The enclosing frame's binding carries both the scope and the owner this
	// call reserves under: the frame's own owner per level (a parallel()
	// sibling's call key, or a pipeline() item's path that its stage threads
	// inherit), nil when the call is unframed.
	value, err := h.r.answerDirect(call, ts(t).scope)
	if err != nil {
		return nil, h.r.fail(err)
	}
	v, err := decodeJSON(t, value)
	if err != nil {
		return nil, h.r.fail(fmt.Errorf("implement %s: bad journaled receipt: %w", path, err))
	}
	return v, nil
}
