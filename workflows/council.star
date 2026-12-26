# Council workflow: run a multi-model review council, then have a member of
# another family check each P0/P1 finding. Reviewers return their full report
# as the final message (D9); drover writes the artifact file.
# artifact_dir must be ignored or excluded from git (for example
# .vibe-council/ in .git/info/exclude): drover's checkout pin counts
# untracked files that are not ignored, so artifacts written inside the
# reviewed checkout would change the pin and stop the run.
REVIEW = {
    "type": "object",
    "properties": {
        "verdict": {"type": "string", "enum": ["approve", "changes_requested", "block", "review_incomplete"]},
        "counts": {
            "type": "object",
            "properties": {"p0": {"type": "integer", "minimum": 0}, "p1": {"type": "integer", "minimum": 0}, "p2": {"type": "integer", "minimum": 0}},
            "required": ["p0", "p1", "p2"],
        },
        "findings": {
            "type": "array",
            "items": {
                "type": "object",
                "properties": {"id": {"type": "string"}, "severity": {"type": "string", "enum": ["P0", "P1", "P2", "P3"]}, "location": {"type": "string"}, "summary": {"type": "string"}},
                "required": ["id", "location", "severity", "summary"],
            },
        },
    },
    "required": ["counts", "findings", "verdict"],
}
CHECK = {
    "type": "object",
    "properties": {"verdict": {"type": "string", "enum": ["upheld", "refuted", "unverifiable"]}, "evidence": {"type": "string"}},
    "required": ["evidence", "verdict"],
}
# render_json encodes a value as compact JSON with sorted object keys, so the
# schema text substituted into the prompt always matches the schema option.
# The engine forbids recursion and while loops, so the traversal is an
# explicit worklist; schema strings are plain ASCII, so only " and \ escape.
def render_json(root):
    out = []
    stack = [("val", root)]
    for _ in range(10000):
        if not stack:
            break
        kind, v = stack.pop()
        if kind == "emit":
            out.append(v)
            continue
        t = type(v)
        if t == "NoneType":
            out.append("null")
        elif t == "bool":
            out.append("true" if v else "false")
        elif t == "int":
            out.append(str(v))
        elif t == "string":
            out.append("\"" + v.replace("\\", "\\\\").replace("\"", "\\\"") + "\"")
        elif t == "list" or t == "tuple":
            out.append("[")
            stack.append(("emit", "]"))
            for i in range(len(v) - 1, -1, -1):
                stack.append(("val", v[i]))
                if i > 0:
                    stack.append(("emit", ","))
        elif t == "dict":
            out.append("{")
            stack.append(("emit", "}"))
            keys = sorted(v.keys())
            for i in range(len(keys) - 1, -1, -1):
                stack.append(("val", v[keys[i]]))
                stack.append(("emit", ":"))
                stack.append(("val", keys[i]))
                if i > 0:
                    stack.append(("emit", ","))
        else:
            fail("render_json: unsupported type " + t)
    if stack:
        fail("render_json: value too large")
    return "".join(out)
def output_rule():
    return "\n".join([
        "Drover saves your final message as your review artifact, so do not write any file. Your final message is the complete review. Its first three lines are exactly:",
        "Identity: " + args["identity"],
        "Verdict: <approve|changes_requested|block|review_incomplete>",
        "Counts: P0=<n>, P1=<n>, P2=<n>",
        "End it with one fenced json block that matches this schema:",
        render_json(REVIEW),
    ])
def review_prompt(m):
    return "\n\n".join([
        "You are a member of a multi-model review council.",
        "Role: " + m["role"],
        "Target: " + args["target"],
        args["contract"],
        output_rule(),
    ])
def check_prompt(f):
    return "\n\n".join([
        "You are checking one finding from a multi-model review council.",
        "Target: " + args["target"],
        "Finding (" + f["severity"] + " at " + f["location"] + "): " + f["summary"],
        "Confirm or refute this finding from the code: open the cited location and the code paths that reach it, and do not edit any file. Answer upheld only if the code shows the claimed problem, refuted if the code contradicts it, and unverifiable if you cannot decide from the code. Give file:line evidence for your verdict.",
    ])
def review_thunk(prompt, model, effort, artifact):
    return lambda: agent(prompt, model=model, effort=effort, schema=REVIEW, label=model, artifact=artifact)
def check_thunk(prompt, model, effort, label):
    return lambda: agent(prompt, model=model, effort=effort, schema=CHECK, label=label)
def main():
    phase("review")
    members = args["members"]
    thunks = []
    artifacts = []
    for m in members:
        artifact = args["artifact_dir"] + "/" + m["model"] + ".md"
        artifacts.append(artifact)
        thunks.append(review_thunk(review_prompt(m), m["model"], m["effort"], artifact))
    reviews = parallel(thunks)
    member_entries = []
    findings = []
    pending = []
    for i, m in enumerate(members):
        r = reviews[i]
        if r == None:
            member_entries.append({"model": m["model"], "status": "review_incomplete", "artifact": artifacts[i]})
            continue
        member_entries.append({"model": m["model"], "status": "ok", "verdict": r["verdict"], "counts": r["counts"], "artifact": artifacts[i]})
        for f in r["findings"]:
            entry = {"author": m["model"], "id": f["id"], "severity": f["severity"], "location": f["location"], "summary": f["summary"], "check": None, "survives": True}
            findings.append(entry)
            if args["check"] and (f["severity"] == "P0" or f["severity"] == "P1"):
                pending.append([entry, m, f])
    if args["check"]:
        phase("check")
        check_thunks = []
        check_meta = []
        rotation = 0
        for p in pending:
            entry, author, f = p[0], p[1], p[2]
            eligible = [m for m in members if m["family"] != author["family"]]
            if len(eligible) == 0:
                continue  # no member of another family: the finding stays unchecked
            checker = eligible[rotation % len(eligible)]
            rotation += 1
            check_thunks.append(check_thunk(check_prompt(f), checker["model"], checker["effort"], "check:" + author["model"] + ":" + f["id"]))
            check_meta.append([entry, checker])
        results = parallel(check_thunks)
        for j, res in enumerate(results):
            if res == None:
                continue  # the checker returned no value: no verdict, the finding survives
            entry = check_meta[j][0]
            entry["check"] = {"by": check_meta[j][1]["model"], "verdict": res["verdict"], "evidence": res["evidence"]}
            if res["verdict"] == "refuted":
                entry["survives"] = False
    return {"members": member_entries, "findings": findings}
