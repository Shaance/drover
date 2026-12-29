# Swarm workflow: read-only parallel fan-out over independent tasks (codebase
# audits, track reviews, multi-arm investigations) with an optional
# synthesizer that runs after the fan-out on every task's structured result.
#
# artifact_dir must be ignored or excluded from git (for example
# .vibe-council/ in .git/info/exclude): drover's checkout pin counts
# untracked files that are not ignored, so artifacts written inside the
# reviewed checkout would change the pin and stop the run.
#
# args: tasks: non-empty list of {id, prompt, model?, effort?, label?,
# schema?, artifact?}. Omitted, null or empty fields inherit the top-level
# default_model, default_effort, default_schema and artifact_dir (artifact
# becomes artifact_dir + "/" + id + ".md"). contract: optional shared
# instruction appended to every task prompt. phase: optional fan-out phase
# name (default "swarm"). synthesizer: optional {model, effort, prompt,
# schema?, artifact?, label?}; after the fan-out a "synthesize" phase agent()
# call receives every task's result as compact text (str(); scripts have no
# json.encode), so the caller's context stays tiny.
#
# Output: {"tasks": [{"id", "status", "artifact", "value"}],
#          "synthesis": <value or None>}
# status is "ok", or "incomplete" when the task returned no value; artifact
# is null when no artifact was configured.

def task_prompt(t):
    prompt = t["prompt"]
    if args.get("contract"):
        prompt += "\n\n" + args["contract"]
    return prompt

def task_thunk(prompt, model, effort, schema, label, artifact):
    return lambda: agent(prompt, model=model, effort=effort, schema=schema, label=label, artifact=artifact)

def main():
    p = args.get("phase") or "swarm"
    if not p.endswith("?"):
        plan([p] if p == "synthesize" else [p, "synthesize?"])
    phase(p)
    tasks = args.get("tasks")
    if not tasks:
        fail("swarm: args needs a non-empty tasks list")
    default_model = args.get("default_model")
    default_effort = args.get("default_effort") or ""
    default_schema = args.get("default_schema")
    artifact_dir = args.get("artifact_dir") or ""
    syn = args.get("synthesizer")
    seen_artifacts = {}
    thunks = []
    meta = []
    for t in tasks:
        if not t.get("id") or not t.get("prompt"):
            fail("swarm: every task needs id and prompt")
        model = t.get("model") or default_model
        if not model:
            fail("swarm: task " + t["id"] + " has no model and no default_model")
        label = t.get("label") or t["id"]
        artifact = t.get("artifact") or ""
        if not artifact and artifact_dir:
            artifact = artifact_dir + "/" + t["id"] + ".md"
        if artifact:
            if artifact in seen_artifacts:
                fail("swarm: duplicate artifact path " + artifact + " (task " + t["id"] + "); give each task a distinct id or artifact")
            seen_artifacts[artifact] = True
        thunks.append(task_thunk(task_prompt(t), model, t.get("effort") or default_effort, t.get("schema") or default_schema, label, artifact))
        meta.append([t["id"], label, artifact])
    # The synthesizer's destination is validated upfront too: it must not
    # overlap a task's artifact, or parallel publication and replay would
    # race on the same file.
    if syn != None and syn.get("artifact"):
        if syn["artifact"] in seen_artifacts:
            fail("swarm: synthesizer artifact " + syn["artifact"] + " collides with a task artifact")
        seen_artifacts[syn["artifact"]] = True
    results = parallel(thunks)
    entries = []
    for i in range(len(tasks)):
        r = results[i]
        entries.append({
            "id": meta[i][0],
            "status": "ok" if r != None else "incomplete",
            "artifact": meta[i][2] or None,
            "value": r,
        })
    synthesis = None
    if syn != None:
        if not syn.get("model") or not syn.get("effort") or not syn.get("prompt"):
            fail("swarm: synthesizer needs model, effort and prompt")
        phase("synthesize")
        blocks = [syn["prompt"]]
        for i in range(len(tasks)):
            if results[i] == None:
                blocks.append("Task " + meta[i][0] + " (" + meta[i][1] + "): incomplete, no result")
            else:
                blocks.append("Task " + meta[i][0] + " (" + meta[i][1] + "):\n" + str(results[i]))
        synthesis = agent("\n\n".join(blocks), model=syn["model"], effort=syn["effort"], schema=syn.get("schema"), label=syn.get("label") or "synthesize", artifact=syn.get("artifact") or "")
    return {"tasks": entries, "synthesis": synthesis}
