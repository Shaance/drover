# Panel workflow: a generic structured multi-model panel for decision
# councils, retrospectives, architecture spikes and Q&A across any mix of
# Vibe/Codex/Claude harnesses, with no per-use boilerplate.
#
# artifact_dir must be ignored or excluded from git (for example
# .vibe-council/ in .git/info/exclude): drover's checkout pin counts
# untracked files that are not ignored, so artifacts written inside the
# reviewed checkout would change the pin and stop the run.
#
# args: prompt (inline brief text) or brief_path (repo-relative path each
# member reads in the checkout); at least one required, both may be given.
# members: non-empty list of {model, effort, role, label?}; label defaults to
# model and names the artifact file, so two roles can share a model.
# artifact_dir: optional; when set, drover saves <label>.md per member.
# schema: optional JSON schema dict passed to every agent() call; the
# backend's brief contract renders it into the prompt, so this script never
# duplicates it. Without a schema a member's value is its final message text.
# phase: optional phase name (default "panel"). contract: optional
# instructions appended to every member prompt; defaults to read-only.
#
# Output: {"members": [{"model", "label", "status", "artifact", "value"}]}
# status is "ok", or "incomplete" when the member returned no value; artifact
# is null when artifact_dir is omitted.
#
# Example args:
# {"prompt": "Decide: ship the retry policy?", "members": [{"model": "model-a", "effort": "high", "role": "Decider"}, {"model": "model-b", "effort": "high", "role": "Critic"}]}
load("@drover/lib", "check_name")

DEFAULT_CONTRACT = "Read-only: do not edit any file. Put the full analysis in your final message; drover saves it as your artifact."

def brief_section():
    parts = []
    if args.get("prompt"):
        parts.append(args["prompt"])
    if args.get("brief_path"):
        parts.append("Read the brief at " + args["brief_path"] + " in the checkout before answering.")
    if not parts:
        fail("panel: args needs prompt or brief_path")
    return "\n\n".join(parts)

def member_prompt(m, brief):
    return "\n\n".join([
        "You are a member of a structured multi-model panel.",
        "Role: " + m["role"],
        brief,
        args.get("contract") or DEFAULT_CONTRACT,
    ])

def member_thunk(prompt, model, effort, schema, label, artifact):
    return lambda: agent(prompt, model=model, effort=effort, schema=schema, label=label, artifact=artifact)

# _validate is the single source of truth for panel argument validation,
# shared by validate() (the drover run --check preflight hook) and main().
# Returns (brief, resolved, models) where resolved is one
# [model, effort, role, label, artifact] list per member in roster order and
# models is the deduplicated [model, effort] pairs every member dispatches
# with.
def _validate():
    brief = brief_section()
    members = args.get("members")
    if not members:
        fail("panel: args needs a non-empty members list")
    artifact_dir = args.get("artifact_dir") or ""
    seen_artifacts = {}
    resolved = []
    models = []
    for m in members:
        if not m.get("model") or not m.get("effort") or not m.get("role"):
            fail("panel: every member needs model, effort and role")
        label = m.get("label") or m["model"]
        check_name("panel", "member label", label)
        artifact = artifact_dir + "/" + label + ".md" if artifact_dir else ""
        if artifact:
            if artifact in seen_artifacts:
                fail("panel: duplicate artifact path " + artifact + "; give each member a distinct label")
            seen_artifacts[artifact] = True
        pair = [m["model"], m["effort"]]
        if pair not in models:
            models.append(pair)
        resolved.append([m["model"], m["effort"], m["role"], label, artifact])
    return brief, resolved, models

# validate is the pure preflight hook for drover run --check: it runs the
# same _validate as main() and returns the (model, effort) pairs to resolve
# plus a one-line summary. No flow builtins.
def validate():
    brief, resolved, models = _validate()
    return {"models": [{"model": m, "effort": e} if e else m for m, e in models], "summary": "panel: " + str(len(resolved)) + " member(s) valid"}

def main():
    p = args.get("phase") or "panel"
    if not p.endswith("?"):
        plan([p])
    phase(p)
    brief, resolved, models = _validate()
    schema = args.get("schema")
    thunks = []
    for model, effort, role, label, artifact in resolved:
        m = {"model": model, "effort": effort, "role": role}
        thunks.append(member_thunk(member_prompt(m, brief), model, effort, schema, label, artifact))
    results = parallel(thunks)
    entries = []
    for i in range(len(resolved)):
        r = results[i]
        entries.append({
            "model": resolved[i][0],
            "label": resolved[i][3],
            "status": "ok" if r != None else "incomplete",
            "artifact": resolved[i][4] or None,
            "value": r,
        })
    return {"members": entries}
