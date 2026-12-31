package engine

import (
	"fmt"

	"go.starlark.net/starlark"
)

// allowedOptions is the agent() option set; anything else is rejected.
var allowedOptions = map[string]bool{
	"model": true, "effort": true, "schema": true, "label": true, "phase": true, "artifact": true,
	"allow_fallback": true, "base": true,
}

// checkOptionName rejects an option name, with a specific message for the
// options drover cannot enforce on every executor. Shared by the static
// checks and the call-time unpacking so both enforce one policy.
func checkOptionName(name string) error {
	if allowedOptions[name] {
		return nil
	}
	switch name {
	case "disallowedTools", "isolation":
		return fmt.Errorf("option %q is rejected: drover cannot enforce it on every executor", name)
	default:
		return fmt.Errorf("unknown option %q", name)
	}
}

// unpackAgentArgs validates one agent() call at call time: exactly one
// positional prompt, only allowed keyword options (checked by name first so
// the policy messages win), then the values in one UnpackArgs call. The "??"
// schema pair treats None as absent, exactly like no schema.
func unpackAgentArgs(args starlark.Tuple, kwargs []starlark.Tuple, t *starlark.Thread) (string, Options, error) {
	var opts Options
	if len(args) != 1 {
		return "", opts, fmt.Errorf("agent: want exactly one positional argument (prompt), got %d", len(args))
	}
	for _, kv := range kwargs {
		if err := checkOptionName(string(kv[0].(starlark.String))); err != nil {
			return "", opts, fmt.Errorf("agent: %w", err)
		}
	}
	var prompt, model, effort, label, phase, artifact, base string
	var schema starlark.Value
	var allowFallback bool
	if err := starlark.UnpackArgs("agent", args, kwargs,
		"prompt", &prompt, "model", &model, "effort?", &effort,
		"schema??", &schema, "label?", &label, "phase?", &phase, "artifact?", &artifact,
		"allow_fallback?", &allowFallback, "base?", &base); err != nil {
		return "", opts, err
	}
	if schema != nil {
		raw, err := encodeJSON(t, schema)
		if err != nil {
			return "", opts, fmt.Errorf("agent: schema: %w", err)
		}
		opts.Schema = raw
	}
	opts.Model, opts.Effort = model, effort
	opts.Label, opts.Phase, opts.Artifact = label, phase, artifact
	opts.AllowFallback = allowFallback
	opts.BaseSHA = base
	return prompt, opts, nil
}

func (h *host) agent(t *starlark.Thread, b *starlark.Builtin, args starlark.Tuple, kwargs []starlark.Tuple) (starlark.Value, error) {
	if h.loading > 0 {
		return nil, h.r.fail(fmt.Errorf("agent() called while the module is loading; call it from main()"))
	}
	if err := h.flowGuard(t, "agent"); err != nil {
		return nil, err
	}
	prompt, opts, err := unpackAgentArgs(args, kwargs, t)
	if err != nil {
		return nil, h.r.fail(err)
	}
	if err := h.r.composeBase("agent", opts.BaseSHA, baseSet(kwargs, "base")); err != nil {
		return nil, h.r.fail(err)
	}
	if opts.Phase == "" {
		// Inherit the thread's current phase() title, so a script that
		// calls phase("review") once groups every agent under it. Phase is
		// not part of the call key, so this cannot change replay.
		opts.Phase = ts(t).phase
	}
	route, err := h.r.cfg.Routes.Resolve(opts.Model, opts.Effort)
	if err != nil {
		return nil, h.r.fail(fmt.Errorf("agent: cannot resolve model %q effort %q: %w", opts.Model, opts.Effort, err))
	}
	path := ts(t).next("agent")
	key, err := callKey(path, prompt, opts, route)
	if err != nil {
		return nil, h.r.fail(fmt.Errorf("agent: %w", err))
	}
	call := Call{Key: key, Path: path, Prompt: prompt, Options: opts, Route: route}
	value, none, err := h.r.answer(call)
	if err != nil {
		return nil, h.r.fail(err)
	}
	if none {
		return starlark.None, nil
	}
	v, err := decodeJSON(t, value)
	if err != nil {
		return nil, h.r.fail(fmt.Errorf("agent %s: bad journaled value: %w", path, err))
	}
	return v, nil
}
