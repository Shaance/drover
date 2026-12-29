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
# becomes artifact_dir + "/" + id + ".md"). default_models: optional weighted
# model pool, mutually exclusive with default_model, striped over the tasks
# that omit model in the order given by Nginx smooth weighted round-robin
# (deterministic, no cycle list); each entry is "model-name" (weight 1,
# effort "") or {model, effort?, weight?} with weight an integer 1..100
# (default 1). A task with an explicit model does not advance the stripe
# counter and never inherits a slot's effort. contract: optional shared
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

def _default_pool(raw):
    if type(raw) != "list" or not raw:
        fail("swarm: default_models must be a non-empty list")
    pool = []
    for i in range(len(raw)):
        e = raw[i]
        if type(e) == "string":
            if not e:
                fail("swarm: default_models[" + str(i) + "] is an empty model name")
            pool.append([e, "", 1])
            continue
        if type(e) != "dict":
            fail("swarm: default_models[" + str(i) + "] must be a model name string or a {model, effort?, weight?} dict")
        for k in e:
            if k not in ("model", "effort", "weight"):
                fail("swarm: default_models[" + str(i) + "] has unknown key " + k)
        if type(e.get("model")) != "string" or not e["model"]:
            fail("swarm: default_models[" + str(i) + "] needs a non-empty model string")
        effort = e.get("effort")
        if effort == None:
            effort = ""
        elif type(effort) != "string":
            fail("swarm: default_models[" + str(i) + "] effort must be a string")
        weight = e.get("weight")
        if weight == None:
            weight = 1
        elif type(weight) != "int" or weight < 1 or weight > 100:
            fail("swarm: default_models[" + str(i) + "] weight must be an integer 1..100")
        pool.append([e["model"], effort, weight])
    return pool

def _swrr_step(cur, pool, total):
    # Nginx smooth weighted round-robin: O(M) state, no cycle list, so the
    # allocation is identical on every fresh run and every resume.
    best = 0
    for j in range(len(pool)):
        cur[j] += pool[j][2]
        if cur[j] > cur[best]:
            best = j
    cur[best] -= total
    return best

def main():
    p = args.get("phase") or "swarm"
    if not p.endswith("?"):
        plan([p] if p == "synthesize" else [p, "synthesize?"])
    phase(p)
    tasks = args.get("tasks")
    if not tasks:
        fail("swarm: args needs a non-empty tasks list")
    default_model = args.get("default_model")
    raw_models = args.get("default_models")
    if default_model != None and raw_models != None:
        fail("swarm: specify either default_model or default_models, not both")
    pool = _default_pool(raw_models) if raw_models != None else None
    total = 0
    cur = []
    if pool != None:
        for j in range(len(pool)):
            cur.append(0)
            total += pool[j][2]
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
        if t.get("model"):
            model = t["model"]
            effort = t.get("effort") or default_effort
        elif pool != None:
            best = _swrr_step(cur, pool, total)
            model = pool[best][0]
            effort = t.get("effort") or pool[best][1] or default_effort
        else:
            model = default_model
            effort = t.get("effort") or default_effort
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
        thunks.append(task_thunk(task_prompt(t), model, effort, t.get("schema") or default_schema, label, artifact))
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
