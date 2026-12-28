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
// relative, no leading slash, and no empty, "." or ".." segment, so a
// writer can never escape its worktree or address an ambiguous path. A
// single trailing "/" on a directory path is allowed and normalized away by
// normRelPath; a doubled one still leaves an empty segment and is refused.
func checkRelPath(p string) error {
	if p == "" {
		return fmt.Errorf("empty path")
	}
	if strings.HasPrefix(p, "/") {
		return fmt.Errorf("path %q is absolute", p)
	}
	for _, seg := range strings.Split(normRelPath(p), "/") {
		switch seg {
		case "":
			return fmt.Errorf("path %q has an empty segment", p)
		case ".", "..":
			return fmt.Errorf("path %q contains %q", p, seg)
		}
	}
	return nil
}

// normRelPath strips the single trailing slash checkRelPath allows on a
// directory path, so "pkg/slug/" is stored and dispatched as "pkg/slug".
func normRelPath(p string) string {
	return strings.TrimSuffix(p, "/")
}

// unpackImplementArgs validates one implement() call at call time: exactly
// one positional prompt, only the implement keyword options (checked by name
// first so the policy messages win), then the values with herder's path
// rules and non-empty checks.
func unpackImplementArgs(args starlark.Tuple, kwargs []starlark.Tuple) (string, Options, *DirectSpec, error) {
	var opts Options
	spec := &DirectSpec{}
	if len(args) != 1 {
		return "", opts, nil, fmt.Errorf("implement: want exactly one positional argument (prompt), got %d", len(args))
	}
	for _, kv := range kwargs {
		if err := checkImplementOptionName(string(kv[0].(starlark.String))); err != nil {
			return "", opts, nil, fmt.Errorf("implement: %w", err)
		}
	}
	var prompt, model, effort, label, phase string
	var pathsV, checksV, globsV starlark.Value
	var allowOverlap bool
	if err := starlark.UnpackArgs("implement", args, kwargs,
		"prompt", &prompt, "model", &model, "paths", &pathsV, "checks", &checksV,
		"effort?", &effort, "ignore_globs?", &globsV,
		"label?", &label, "phase?", &phase, "allow_overlap?", &allowOverlap); err != nil {
		return "", opts, nil, err
	}
	if prompt == "" {
		return "", opts, nil, fmt.Errorf("implement: prompt must be non-empty")
	}
	if model == "" {
		return "", opts, nil, fmt.Errorf("implement: model must be non-empty")
	}
	paths, err := stringList(pathsV, "implement: paths")
	if err != nil {
		return "", opts, nil, err
	}
	if len(paths) == 0 {
		return "", opts, nil, fmt.Errorf("implement: paths must be a non-empty list")
	}
	for i, p := range paths {
		if err := checkRelPath(p); err != nil {
			return "", opts, nil, fmt.Errorf("implement: %w", err)
		}
		paths[i] = normRelPath(p)
	}
	checks, err := stringList(checksV, "implement: checks")
	if err != nil {
		return "", opts, nil, err
	}
	if len(checks) == 0 {
		return "", opts, nil, fmt.Errorf("implement: checks must be a non-empty list")
	}
	for i, c := range checks {
		if c == "" {
			return "", opts, nil, fmt.Errorf("implement: checks[%d] must be non-empty", i)
		}
	}
	var globs []string
	if globsV != nil && globsV != starlark.None {
		if globs, err = stringList(globsV, "implement: ignore_globs"); err != nil {
			return "", opts, nil, err
		}
		for i, g := range globs {
			if g == "" {
				return "", opts, nil, fmt.Errorf("implement: ignore_globs[%d] must be non-empty", i)
			}
		}
	}
	opts.Model, opts.Effort = model, effort
	opts.Label, opts.Phase = label, phase
	spec.Paths, spec.Checks, spec.IgnoreGlobs = paths, checks, globs
	spec.AllowOverlap = allowOverlap
	return prompt, opts, spec, nil
}

// implement is the implement() builtin: one worktree-isolated direct call
// verified through herder verify. It returns the uniform receipt dict on
// ok, verify_failed and failed; unresolved aborts the workflow (rule 4).
func (h *host) implement(t *starlark.Thread, b *starlark.Builtin, args starlark.Tuple, kwargs []starlark.Tuple) (starlark.Value, error) {
	if h.loading {
		return nil, h.r.fail(fmt.Errorf("implement() called while the module is loading; call it from main()"))
	}
	if err := h.flowGuard(t, "implement"); err != nil {
		return nil, err
	}
	prompt, opts, spec, err := unpackImplementArgs(args, kwargs)
	if err != nil {
		return nil, h.r.fail(err)
	}
	if opts.Phase == "" {
		// Inherit the thread's current phase() title, as agent() does.
		// Phase is not part of the call key, so this cannot change replay.
		opts.Phase = ts(t).phase
	}
	if h.r.cfg.BaseSHA == "" {
		return nil, h.r.fail(fmt.Errorf("implement: no base SHA configured (engine Config.BaseSHA)"))
	}
	spec.BaseSHA = h.r.cfg.BaseSHA
	route, err := h.r.cfg.Routes.Resolve(opts.Model, opts.Effort)
	if err != nil {
		return nil, h.r.fail(fmt.Errorf("implement: cannot resolve model %q effort %q: %w", opts.Model, opts.Effort, err))
	}
	path := ts(t).next("implement")
	key, err := directCallKey(path, prompt, route, spec)
	if err != nil {
		return nil, h.r.fail(fmt.Errorf("implement: %w", err))
	}
	call := Call{Key: key, Path: path, Kind: CallKindDirect, Prompt: prompt, Options: opts, Direct: spec, Route: route}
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
