# Swarm workflow: read-only parallel fan-out over independent tasks (codebase
# audits, track reviews, multi-arm investigations) with an optional
# synthesizer that runs after the fan-out on every task's structured result.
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
    phase(args.get("phase") or "swarm")
    tasks = args.get("tasks")
    if not tasks:
        fail("swarm: args needs a non-empty tasks list")
    default_model = args.get("default_model")
    default_effort = args.get("default_effort") or ""
    default_schema = args.get("default_schema")
    artifact_dir = args.get("artifact_dir") or ""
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
        thunks.append(task_thunk(task_prompt(t), model, t.get("effort") or default_effort, t.get("schema") or default_schema, label, artifact))
        meta.append([t["id"], label, artifact])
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
    syn = args.get("synthesizer")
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
