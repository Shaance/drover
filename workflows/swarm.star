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
# becomes artifact_dir + "/" + id + ".md"). Flat one-liner:
# when tasks is omitted, give prompt (required non-empty string), optional id
# (default "task"), optional model / effort, or an explicit models list
# (e.g. --arg-json models='["m1","m2"]') that broadcasts the one prompt
# across every listed model as deterministic tasks with unique check_name-safe
# ids (a model name is sanitized to [A-Za-z0-9._-], and duplicates get -2,
# -3 suffixes). Flat keys refuse to mix with tasks, and model refuses to mix
# with models. default_models: optional weighted model pool, mutually
# exclusive with default_model, striped over the tasks that omit model in the
# order given by Nginx smooth weighted round-robin (deterministic, no cycle
# list); each entry is "model-name" (weight 1, effort "") or {model, effort?,
# weight?} with weight an integer 1..100 (default 1). A task with an explicit
# model does not advance the stripe counter and never inherits a slot's
# effort; a flat prompt without model/models is one unpinned task, so the
# pool picks it one model as usual. contract: optional shared instruction
# appended to every task prompt. phase: optional fan-out phase name (default
# "swarm"). synthesizer: optional {model, effort, prompt, schema?, artifact?,
# label?}; after the fan-out a "synthesize" phase agent() call receives every
# task's result as compact text (str(); scripts have no json.encode), so the
# caller's context stays tiny.
#
# Output: {"tasks": [{"id", "status", "artifact", "value"}],
#          "synthesis": <value or None>,
#          "complete": <bool>, "incomplete_ids": [<id>]}
# status is "ok", or "incomplete" when the task returned no value; artifact
# is null when no artifact was configured. complete is true iff every task
# settled ok; incomplete_ids lists the tasks that did not. require_complete:
# optional bool (default false); when true and the fan-out is incomplete the
# synthesizer is skipped and synthesis is null.
#
# Example args:
# {"default_model": "model-a", "tasks": [{"id": "t1", "prompt": "Audit the auth module."}, {"id": "t2", "prompt": "Audit the billing module."}]}
load("@drover/lib", "check_name", "flat_key_mix", "model_entries")

def task_prompt(t):
    prompt = t["prompt"]
    if args.get("contract"):
        prompt += "\n\n" + args["contract"]
    return prompt

def task_thunk(prompt, model, effort, schema, label, artifact):
    return lambda: agent(prompt, model=model, effort=effort, schema=schema, label=label, artifact=artifact, allow_fallback=True)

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

# SWARM_FLAT_KEYS is swarm's own flat one-liner surface: unlike a packets
# workflow it broadcasts one prompt across a model list, so it is not lib's
# FLAT_KEYS.
SWARM_FLAT_KEYS = ["prompt", "id", "model", "models", "effort"]

# _slugify turns a model name into a task id that is safe for check_name and
# artifact paths: anything outside [A-Za-z0-9._-] becomes "-", ".." collapses
# so two distinct model names can never normalize onto one artifact file.
def _slugify(name):
    out = ""
    for i in range(len(name)):
        ch = name[i]
        if ("a" <= ch and ch <= "z") or ("A" <= ch and ch <= "Z") or ("0" <= ch and ch <= "9") or ch == "." or ch == "-" or ch == "_":
            out += ch
        else:
            out += "-"
    # check_name rejects "..", and a run of dots is only ever one separator:
    # collapse every dot run so two distinct names cannot normalize alike.
    for _ in range(len(out)):
        if ".." in out:
            out = out.replace("..", ".")
    if out == "" or out == ".":
        return "model"
    return out

# _flat_tasks resolves the single-task / single-prompt-broadcast one-liner
# (Friction #2) into the same task list the multi-task manifest produces, so
# every downstream validation and dispatch path is shared.
def _flat_tasks():
    prompt = args.get("prompt")
    if type(prompt) != "string" or not prompt:
        fail("swarm: args needs a non-empty tasks list or a flat prompt")
    label = args.get("id")
    if label == None:
        label = "task"
    elif type(label) != "string" or not label:
        fail("swarm: args.id must be a non-empty string")
    model = args.get("model")
    models = args.get("models")
    effort = args.get("effort")
    if effort != None and type(effort) != "string":
        fail("swarm: args.effort must be a string")
    if model != None and models != None:
        fail("swarm: specify either model or models, not both")
    if models != None:
        if label != "task" or "id" in args:
            fail("swarm: args.id cannot be used with models; each task id derives from its model name")
        if type(models) != "list" or not models:
            fail("swarm: models must be a non-empty list of model names")
        out = []
        taken = {}
        for i in range(len(models)):
            m = models[i]
            if type(m) != "string" or not m:
                fail("swarm: models[" + str(i) + "] must be a non-empty model name string")
            base = _slugify(m)
            tid = base
            if tid in taken:
                for n in range(2, len(models) + 2):
                    if base + "-" + str(n) not in taken:
                        tid = base + "-" + str(n)
                        break
            taken[tid] = True
            t = {"id": tid, "prompt": prompt, "model": m}
            if effort != None:
                t["effort"] = effort
            out.append(t)
        return out
    if model != None and (type(model) != "string" or not model):
        fail("swarm: args.model must be a non-empty model name string")
    t = {"id": label, "prompt": prompt}
    if model != None:
        t["model"] = model
    if effort != None:
        t["effort"] = effort
    return [t]

def _resolve_tasks():
    flat_key_mix("swarm", args, SWARM_FLAT_KEYS, "tasks")
    if "tasks" in args:
        tasks = args.get("tasks")
        if not tasks:
            fail("swarm: args needs a non-empty tasks list")
        return tasks
    return _flat_tasks()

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

# _validate is the single source of truth for swarm argument validation,
# shared by validate() (the drover run --check preflight hook) and main().
# It resolves the task list (flat one-liner or manifest), assigns each task's
# model (explicit, default_model, or the default_models SWRR pool),
# validates ids, names, artifact uniqueness, the synthesizer contract and
# require_complete, and returns (resolved, syn, require_complete, models)
# where resolved is one [id, prompt, model, effort, schema, label, artifact]
# list per task in task order and models is the deduplicated [model, effort]
# pairs every dispatch will use. Pure: no flow builtins.
def _validate():
    tasks = _resolve_tasks()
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
    require_complete = args.get("require_complete")
    if require_complete == None:
        require_complete = False
    elif type(require_complete) != "bool":
        fail("swarm: require_complete must be a boolean")
    seen_artifacts = {}
    resolved = []
    models = []
    for t in tasks:
        if not t.get("id") or not t.get("prompt"):
            fail("swarm: every task needs id and prompt")
        check_name("swarm", "task id", t["id"])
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
        pair = [model, effort]
        if pair not in models:
            models.append(pair)
        label = t.get("label") or t["id"]
        artifact = t.get("artifact") or ""
        if not artifact and artifact_dir:
            artifact = artifact_dir + "/" + t["id"] + ".md"
        if artifact:
            if artifact in seen_artifacts:
                fail("swarm: duplicate artifact path " + artifact + " (task " + t["id"] + "); give each task a distinct id or artifact")
            seen_artifacts[artifact] = True
        resolved.append([t["id"], task_prompt(t), model, effort, t.get("schema") or default_schema, label, artifact])
    # The synthesizer's contract and destination are validated upfront too:
    # its artifact must not overlap a task's artifact, or parallel publication
    # and replay would race on the same file.
    if syn != None:
        if not syn.get("model") or not syn.get("effort") or not syn.get("prompt"):
            fail("swarm: synthesizer needs model, effort and prompt")
        if syn.get("artifact"):
            if syn["artifact"] in seen_artifacts:
                fail("swarm: synthesizer artifact " + syn["artifact"] + " collides with a task artifact")
            seen_artifacts[syn["artifact"]] = True
        pair = [syn["model"], syn["effort"]]
        if pair not in models:
            models.append(pair)
    return resolved, syn, require_complete, models

# validate is the pure preflight hook for drover run --check: it runs the
# same _validate as main() and returns the (model, effort) pairs to resolve
# plus a one-line summary. No flow builtins.
def validate():
    resolved, syn, require_complete, models = _validate()
    return {"models": model_entries(models), "summary": "swarm: " + str(len(resolved)) + " task(s) valid"}

def main():
    p = args.get("phase") or "swarm"
    if not p.endswith("?"):
        plan([p] if p == "synthesize" else [p, "synthesize?"])
    phase(p)
    resolved, syn, require_complete, models = _validate()
    thunks = [task_thunk(r[1], r[2], r[3], r[4], r[5], r[6]) for r in resolved]
    results = parallel(thunks)
    entries = []
    incomplete_ids = []
    for i in range(len(resolved)):
        r = results[i]
        status = "ok" if r != None else "incomplete"
        if status != "ok":
            incomplete_ids.append(resolved[i][0])
        entries.append({
            "id": resolved[i][0],
            "status": status,
            "artifact": resolved[i][6] or None,
            "value": r,
        })
    complete = len(incomplete_ids) == 0
    # The synthesizer is skipped when require_complete is set and the fan-out
    # is incomplete: a partial synthesis would present missing input as a
    # complete picture. The skip is a pure function of the journaled task
    # results, so it is stable across resume.
    synthesis = None
    if syn != None and (complete or not require_complete):
        phase("synthesize")
        blocks = [syn["prompt"]]
        for i in range(len(resolved)):
            if results[i] == None:
                blocks.append("Task " + resolved[i][0] + " (" + resolved[i][5] + "): incomplete, no result")
            else:
                blocks.append("Task " + resolved[i][0] + " (" + resolved[i][5] + "):\n" + str(results[i]))
        synthesis = agent("\n\n".join(blocks), model=syn["model"], effort=syn["effort"], schema=syn.get("schema"), label=syn.get("label") or "synthesize", artifact=syn.get("artifact") or "")
    return {"tasks": entries, "synthesis": synthesis, "complete": complete, "incomplete_ids": incomplete_ids}
