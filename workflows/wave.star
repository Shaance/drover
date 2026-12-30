# Wave workflow: a manifest-driven parallel implementation wave. Each packet
# is one worktree-isolated implement() call verified through herder verify;
# packets run in one parallel() fan-out, and an optional read-only cross-model
# review stage runs on every passing packet's worktree afterwards.
#
# This is the thin runnable entrypoint. The implementation lives in the
# composable library module @drover/wave (workflows/lib/wave.star); composing
# workflows load("@drover/wave", "run_wave") directly and declare their own
# plan().
#
# args: packets (non-empty list of {id, prompt, model?, effort?, paths,
# checks?, ignore_globs?, allow_overlap?}), default_model, default_effort,
# default_checks, default_ignore_globs, phase, review: optional.
# Flat single-packet one-liner: when packets is omitted, pass
# prompt (required), paths (required), and optionally checks, ignore_globs,
# model, effort, commit_message, id (default "packet"); it is normalized into
# a 1-element packets list before any dispatch. Flat keys never mix with
# packets.
# Full documentation: workflows/lib/wave.star and DESIGN.md.
#
# Example args:
# {"default_model": "model-a", "packets": [{"id": "p1", "prompt": "Implement the feature.", "paths": ["src/"], "checks": ["make test"]}]}
load("@drover/wave", "run_wave", "validate_wave")

def validate():
    return validate_wave(args)

def main():
    p = args.get("phase") or "implement"
    if not p.endswith("?"):
        plan([p] if p == "review" else [p, "review?"])
    return run_wave(args)
