# Starlark port of council-panel.js. Host builtins: agent, parallel, pipeline, phase, log, args.
# Differences forced by Starlark: no top-level `return` (host calls main()), no Promises
# (parallel/pipeline block and return values), stages must accept every argument the host passes,
# closures are built by a factory (check_one) instead of a lambda inside a comprehension.
meta = {
    "name": "council-panel",
    "description": "Run a council_ctl-rendered review panel in parallel, then have a different model check each P0/P1 finding",
    "phases": [
        {"title": "Review", "detail": "Each member reviews the target and writes its artifact"},
        {"title": "Check", "detail": "A different panel model checks each P0/P1 finding against the code"},
    ],
}

REPLY = {
    "type": "object",
    "properties": {
        "artifact": {"type": "string"},
        "verdict": {"type": "string", "enum": ["approve", "changes_requested", "block", "review_incomplete"]},
        "p0": {"type": "integer"},
        "p1": {"type": "integer"},
        "p2": {"type": "integer"},
        "not_exercised": {"type": "string"},
        "findings": {
            "type": "array",
            "items": {
                "type": "object",
                "properties": {
                    "severity": {"type": "string", "enum": ["P0", "P1"]},
                    "location": {"type": "string"},
                    "claim": {"type": "string"},
                },
                "required": ["severity", "location", "claim"],
            },
        },
    },
    "required": ["artifact", "verdict", "p0", "p1", "p2", "findings"],
}

CHECK = {
    "type": "object",
    "properties": {
        "status": {"type": "string", "enum": ["confirmed", "refuted", "unverifiable"]},
        "quote": {"type": "string"},
        "reason": {"type": "string"},
    },
    "required": ["status", "reason"],
}

members = args["members"]
target = args["target"]

def review_stage(m, i):
    return agent(
        m["prompt"] + "\n\nWhen the artifact is written, return the same content as your 15-line reply through the structured output: findings = every P0/P1 finding (max 6), each with an exact file:line location.",
        label = "review:" + m["label"],
        phase = "Review",
        model = m["model"],
        effort = m["effort"],
        schema = REPLY,
    )

def check_one(f, m, checker):
    return lambda: agent(
        "You check one code-review finding. Target file: " + target + ".\n" +
        "Finding (" + f["severity"] + " at " + f["location"] + "): " + f["claim"] + "\n" +
        "Open the cited lines and the code paths that reach them. Do not edit files. Answer confirmed only if the code shows the claimed consequence, refuted if the code contradicts it (quote the contradicting line), unverifiable if you cannot decide from the code.",
        label = "check:" + m["label"] + "->" + checker["label"],
        phase = "Check",
        model = checker["model"],
        effort = "medium",
        schema = CHECK,
    )

def check_stage(reply, m, i):
    if not reply:
        return None
    checker = members[(i + 1) % len(members)]
    checks = parallel([check_one(f, m, checker) for f in reply["findings"]])
    return {"reply": reply, "checks": checks}

def summarize(m, r):
    if not r:
        return {"member": m["label"], "model": m["model"], "verdict": "review_incomplete", "note": "agent returned null"}
    rep = r["reply"]
    return {
        "member": m["label"],
        "model": m["model"],
        "artifact": rep["artifact"],
        "verdict": rep["verdict"],
        "counts": {"P0": rep["p0"], "P1": rep["p1"], "P2": rep["p2"]},
        "not_exercised": rep.get("not_exercised"),
        "findings": [dict(f, check = r["checks"][j]) for j, f in enumerate(rep["findings"])],
    }

def main():
    results = pipeline(members, review_stage, check_stage)
    return [summarize(m, results[i]) for i, m in enumerate(members)]
