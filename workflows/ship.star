# Ship workflow: implement -> cross-family review -> one bounded fix round -> scoped recheck.
# Each packet is implemented in its own worktree, reviewed read-only by every
# review member, and lands in "ready" only when its final receipt is ok and
# either no reviewer raised a blocking finding (with at least one reviewer
# returning a value) or every raising reviewer approved the fix on recheck;
# anything else lands in "blocked" (fail closed). review.artifact_dir must be
# git-ignored or excluded (drover's checkout pin counts untracked files that
# are not ignored); reviews save as <dir>/<packet>-<model>.md.
# args: packets: non-empty [{id, prompt, model?, effort?, paths, checks, ignore_globs?}] with unique
# ids and pairwise-disjoint paths; default_model, default_effort: optional defaults for packets and
# the fix pass; review: required {members: [{model, effort?, role?, family?}], contract?, artifact_dir?}
# with non-empty members; max_fix_rounds: optional 0 or 1 (default 1); fix_model, fix_effort: optional
# overrides for the fix implement() call, defaulting to the packet's model/effort.
# The JSON schemas are NOT rendered into prompts (PD3): the herder backend's brief contract
# (internal/herder/brief.go renderBrief) appends them whenever agent() is called with schema=...,
# so REVIEW_SCHEMA and RECHECK_SCHEMA are the single source of truth. A finding blocks iff
# severity == "P0" or (severity == "P1" and blocking == True); P2/P3 and non-blocking P1 findings
# are backlog and never trigger a fix round.
# Output: {"packets": [{"id", "status", "initial_receipt", "final_receipt", "reviews", "blocking_findings",
# "backlog_findings", "fixed", "rechecks"}], "ready": [id], "blocked": [id], "overlaps": [{"packets": [a, b], "files": [...]}]}
REVIEW_SCHEMA = {
    "type": "object",
    "properties": {
        "verdict": {"type": "string", "enum": ["approve", "changes_requested", "block"]},
        "findings": {"type": "array", "items": {
            "type": "object",
            "properties": {
                "id": {"type": "string"}, "severity": {"type": "string", "enum": ["P0", "P1", "P2", "P3"]},
                "blocking": {"type": "boolean"}, "location": {"type": "string"}, "summary": {"type": "string"}},
            "required": ["id", "severity", "blocking", "location", "summary"]}},
    },
    "required": ["verdict", "findings"],
}
RECHECK_SCHEMA = {
    "type": "object",
    "properties": {
        "verdict": {"type": "string", "enum": ["approve", "changes_requested"]},
        "unresolved": {"type": "array", "items": {"type": "string"}}, "summary": {"type": "string"}},
    "required": ["verdict", "unresolved", "summary"],
}

def _overlap(a, b):
    a, b = a.rstrip("/"), b.rstrip("/")
    return a == b or b.startswith(a + "/") or a.startswith(b + "/")

def _blocking(f):
    return f["severity"] == "P0" or (f["severity"] == "P1" and f["blocking"])

def _ctx(title, r, wt_label):
    return "\n".join([title, wt_label + ": " + r["worktree"], "Base SHA: " + r["base_sha"],
        "Changed files: " + ", ".join(r["changed_files"]), "Checks: " + str(r["checks"])])

def _validate():
    packets, review = args.get("packets"), args.get("review")
    if not packets: fail("ship: args needs a non-empty packets list")
    if review == None or not review.get("members"): fail("ship: args needs a review with a non-empty members list")
    mfr = args.get("max_fix_rounds")
    if mfr == None: mfr = 1
    if mfr != 0 and mfr != 1: fail("ship: max_fix_rounds must be 0 or 1")
    default_model, default_effort = args.get("default_model"), args.get("default_effort") or ""
    seen, reserved, resolved = {}, [], []
    for p in packets:
        pid = p.get("id")
        if not pid: fail("ship: every packet needs an id")
        if pid in seen: fail("ship: duplicate packet id " + pid)
        seen[pid] = True
        if not p.get("prompt"): fail("ship: packet " + pid + " needs a prompt")
        model = p.get("model") or default_model
        if not model: fail("ship: packet " + pid + " has no model and no default_model")
        paths, checks = p.get("paths"), p.get("checks")
        if not paths: fail("ship: packet " + pid + " needs a non-empty paths list")
        if not checks: fail("ship: packet " + pid + " needs a non-empty checks list")
        for path in paths:
            for rid, rpath in reserved:
                if _overlap(path, rpath): fail("ship: packet " + pid + " path " + path + " overlaps packet " + rid + " path " + rpath)
            reserved.append([pid, path])
        resolved.append({"id": pid, "prompt": p["prompt"], "model": model, "effort": p.get("effort") or default_effort,
            "paths": paths, "checks": checks, "ignore_globs": p.get("ignore_globs") or []})
    for m in review["members"]:
        if not m.get("model"): fail("ship: every review member needs a model")
    return resolved, review, mfr, default_effort

def _impl_thunk(prompt, model, effort, paths, checks, globs, label):
    return lambda: implement(prompt, model=model, effort=effort, paths=paths,
        checks=checks, ignore_globs=globs, label=label)

def _agent_thunk(prompt, model, effort, schema, label, artifact):
    return lambda: agent(prompt, model=model, effort=effort, schema=schema, label=label, artifact=artifact)

def main():
    packets, review, mfr, default_effort = _validate()
    members, contract = review["members"], review.get("contract") or ""
    artifact_dir, fix_model = review.get("artifact_dir") or "", args.get("fix_model") or ""
    fix_effort = args.get("fix_effort") or ""
    n = len(packets)
    phase("implement")
    receipts = parallel([_impl_thunk(p["prompt"], p["model"], p["effort"], p["paths"], p["checks"], p["ignore_globs"], p["id"]) for p in packets])
    # Review every passing packet with every member, classifying findings.
    phase("review")
    reviews, blocking, backlog = [[] for _ in range(n)], [[] for _ in range(n)], [[] for _ in range(n)]
    raising, answered = [{} for _ in range(n)], [False] * n
    for i in range(n):
        r = receipts[i]
        if r["status"] != "ok": continue
        pid = packets[i]["id"]
        prompt = _ctx("Read-only review of packet " + pid + ": edit no files.", r, "Worktree")
        if contract: prompt += "\n" + contract
        thunks = []
        for m in members:
            artifact = artifact_dir + "/" + pid + "-" + m["model"] + ".md" if artifact_dir else ""
            thunks.append(_agent_thunk(prompt + "\n\nYou are the " + (m.get("role") or "Reviewer") + ".", m["model"], m.get("effort") or default_effort, REVIEW_SCHEMA, "review-" + pid + "-" + m["model"], artifact))
        values = parallel(thunks)
        for j in range(len(members)):
            m, v = members[j], values[j]
            reviews[i].append({"model": m["model"], "role": m.get("role") or "Reviewer", "value": v})
            if v == None: continue
            answered[i] = True
            for f in v["findings"]:
                e = {"reviewer": m["model"], "id": f["id"], "severity": f["severity"], "blocking": f["blocking"], "location": f["location"], "summary": f["summary"]}
                if _blocking(f): blocking[i].append(e); raising[i][m["model"]] = True
                else: backlog[i].append(e)
    # Bounded fix round: only packets with blocking findings, only if allowed.
    fixes, rechecks = [None] * n, [[] for _ in range(n)]
    fixable = [i for i in range(n) if mfr == 1 and receipts[i]["status"] == "ok" and len(blocking[i]) > 0]
    if fixable:
        phase("fix")
        thunks = []
        for i in fixable:
            p, r = packets[i], receipts[i]
            prompt = "\n".join([
                "You are fixing packet " + p["id"] + " after review. Resolve ONLY the blocking findings listed below and carry the verified implementation forward. Original task: " + p["prompt"],
                "Start by inspecting the prior passing worktree diff: git -C " + r["worktree"] + " diff " + r["base_sha"] + " and the untracked files in its changed files: " + ", ".join(r["changed_files"]) + ". Carry that verified implementation forward into your own worktree.",
                "Blocking findings to resolve:"]
                + ["- [" + f["severity"] + "] " + f["location"] + ": " + f["summary"] + " (raised by " + f["reviewer"] + ")" for f in blocking[i]])
            thunks.append(_impl_thunk(prompt, fix_model or p["model"], fix_effort or p["effort"], p["paths"], p["checks"], p["ignore_globs"], "fix-" + p["id"]))
        results = parallel(thunks)
        for k in range(len(fixable)): fixes[fixable[k]] = results[k]
        ok_fix = [k for k in range(len(fixable)) if results[k]["status"] == "ok"]
        if ok_fix:
            phase("recheck")
            for k in ok_fix:
                i = fixable[k]
                p, fr = packets[i], results[k]
                prompt = _ctx("Read-only recheck of packet " + p["id"] + " after its fix: edit no files.", fr, "Replacement worktree") + "\n" + "\n".join(
                    ["Verify each blocking finding below is closed in the replacement worktree; answer approve only if every one is closed:"]
                    + ["- [" + f["severity"] + "] " + f["location"] + ": " + f["summary"] for f in blocking[i]])
                raisers = [m for m in members if m["model"] in raising[i]]
                thunks = [_agent_thunk(prompt + "\n\nYou are the " + (m.get("role") or "Reviewer") + ".", m["model"], m.get("effort") or default_effort, RECHECK_SCHEMA, "recheck-" + p["id"] + "-" + m["model"], "") for m in raisers]
                values = parallel(thunks)
                for j in range(len(raisers)): rechecks[i].append({"model": raisers[j]["model"], "value": values[j]})
    # Landing: fail closed unless the final receipt is ok and the review or
    # the recheck clearly cleared the packet.
    entries, ready, blocked, changed = [], [], [], []
    for i in range(n):
        pid = packets[i]["id"]
        final = fixes[i] if fixes[i] != None else receipts[i]
        approves = [c for c in rechecks[i] if c["value"] != None and c["value"]["verdict"] == "approve"]
        cleared = (len(blocking[i]) == 0 and answered[i]) or (fixes[i] != None and fixes[i]["status"] == "ok" and len(rechecks[i]) > 0 and len(approves) == len(rechecks[i]))
        status = "ready" if final["status"] == "ok" and cleared else "blocked"
        (ready if status == "ready" else blocked).append(pid)
        if receipts[i]["status"] == "ok": changed.append([pid, receipts[i]["changed_files"]])
        entries.append({"id": pid, "status": status, "initial_receipt": receipts[i], "final_receipt": final,
            "reviews": reviews[i], "blocking_findings": blocking[i], "backlog_findings": backlog[i],
            "fixed": fixes[i] != None, "rechecks": rechecks[i]})
    overlaps = []
    for i in range(len(changed)):
        for j in range(i + 1, len(changed)):
            shared = [f for f in changed[i][1] if f in changed[j][1]]
            if shared: overlaps.append({"packets": [changed[i][0], changed[j][0]], "files": shared})
    return {"packets": entries, "ready": ready, "blocked": blocked, "overlaps": overlaps}
