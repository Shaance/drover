# Ship workflow: implement -> cross-family review -> one bounded fix round -> scoped recheck.
# Each packet is implemented in its own worktree, reviewed read-only by every review member, and
# lands in "ready" only when its final receipt is ok and either every review member answered
# consistently with zero blocking findings on record, or the fix passed and every raising
# reviewer approved the recheck with nothing left unresolved and no reviewer missing; anything
# else lands in "blocked" (fail closed). review.artifact_dir must be git-ignored or excluded
# (drover's checkout pin counts untracked files that are not ignored); reviews save as
# <dir>/<packet>-<label>.md.
# args: packets: non-empty [{id, prompt, model?, effort?, paths, checks (required), ignore_globs?}] with unique
# ids and pairwise-disjoint paths; a flat single-packet one-liner may omit packets:
# prompt (required), paths (required), checks (required), ignore_globs, model, effort, commit_message and id
# (default "packet") are normalized into one packets entry before any dispatch, and flat keys never
# mix with packets. default_model, default_effort: optional defaults for packets and
# the fix pass; review: required {members: [{model, effort?, role?, label?}], contract?, artifact_dir?}
# with non-empty members and unique models and labels (label defaults to model); max_fix_rounds:
# optional 0 or 1 (default 1); fix_model, fix_effort: optional fix implement() overrides.
# The JSON schemas are NOT rendered into prompts (PD3): the herder backend's brief contract
# (internal/herder/brief.go renderBrief) appends them on every agent(..., schema=...) call, so
# REVIEW_SCHEMA and RECHECK_SCHEMA are the single source of truth. A finding blocks iff
# severity == "P0" or (severity == "P1" and blocking == True); P2/P3 and non-blocking P1
# findings are backlog and never trigger a fix round. REVIEW_RUBRIC (from
# @drover/lib) is rendered into every review
# prompt; _consistent() rejects contradictory verdict-vs-findings replies (fail closed).
# Every stage runs as ONE parallel() over a fixed slot per packet (a no-op thunk when the packet
# has no call in that stage), so call-tree paths and journaled keys stay stable across resume;
# each stage's own frame keeps implement() path reservations disjoint from every other stage's.
# Output: {"packets": [{"id", "status", "initial_receipt", "final_receipt", "reviews", "blocking_findings",
# "backlog_findings", "fixed", "rechecks", "missing_members", "inconsistent_members", "block_reason"}],
# "ready": [id], "blocked": [id], "overlaps": [{"packets": [a, b], "files": [...]}]}
# block_reason is null when status == "ready"; otherwise "implement_failed" (initial receipt not
# ok), "reviewer_failed" (a reviewer missed or returned an inconsistent verdict), "blocking_findings"
# (consistent reviews raised blocking findings and no fix ran or passed), or "recheck_unresolved"
# (the fix passed but the recheck still had missing/inconsistent reviewers or blocking findings).
#
# Example args:
# {"default_model": "model-a", "packets": [{"id": "p1", "prompt": "Implement the feature.", "paths": ["src/"], "checks": ["make test"]}], "review": {"members": [{"model": "model-b"}, {"model": "model-c"}]}}
load("@drover/lib", "check_path", "check_name", "overlap", "REVIEW_RUBRIC")

# Ship-specific rubric addition (Astra C21): alongside the shared
# REVIEW_RUBRIC, a ship review with only non-blocking findings must approve.
SHIP_RUBRIC = REVIEW_RUBRIC + "\nWhen all your findings are non-blocking, your verdict must be approve."

REVIEW_SCHEMA = {
    "type": "object",
    "properties": {
        "verdict": {"type": "string", "enum": ["approve", "changes_requested", "block"]},
        "findings": {"type": "array", "items": {"type": "object", "properties": {
            "id": {"type": "string"}, "severity": {"type": "string", "enum": ["P0", "P1", "P2", "P3"]},
            "blocking": {"type": "boolean"}, "location": {"type": "string"}, "summary": {"type": "string"}},
            "required": ["id", "severity", "blocking", "location", "summary"]}}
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
def _blocking(f):
    return f["severity"] == "P0" or (f["severity"] == "P1" and f["blocking"])
def _consistent(r):
    # Verdict must reconcile with findings: approve requires zero blocking
    # findings; block/changes_requested requires at least one blocking finding.
    # A contradictory reply can never clear a packet (fail closed).
    nb = len([f for f in r["findings"] if _blocking(f)])
    return nb == 0 if r["verdict"] == "approve" else nb > 0
def _ctx(title, r, wt_label):
    return "\n".join([title, wt_label + ": " + r["worktree"], "Base SHA: " + r["base_sha"],
        "Changed files: " + ", ".join(r["changed_files"]), "Checks: " + str(r["checks"])])
FLAT_KEYS = ["prompt", "paths", "checks", "ignore_globs", "id", "model", "effort", "commit_message"]
# _resolve_packets normalizes ship's flat single-packet one-liner (Friction #2)
# into the 1-element packets list the manifest form takes, before any
# dispatch. prompt and paths are required; id defaults to "packet".
def _resolve_packets():
    flat = [k for k in FLAT_KEYS if k in args]
    if "packets" in args:
        if flat:
            fail("ship: flat keys (" + ", ".join(flat) + ") cannot be mixed with packets; pass either packets or a flat prompt")
        return args.get("packets")
    prompt = args.get("prompt")
    if type(prompt) != "string" or not prompt:
        fail("ship: args needs a non-empty packets list or a flat prompt")
    pid = args.get("id")
    if pid == None:
        pid = "packet"
    elif type(pid) != "string" or not pid:
        fail("ship: args.id must be a non-empty string")
    p = {"id": pid, "prompt": prompt, "paths": args.get("paths")}
    for k in ["checks", "ignore_globs", "model", "effort", "commit_message"]:
        if k in args:
            p[k] = args[k]
    return [p]
def _validate():
    packets, review = _resolve_packets(), args.get("review")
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
        check_name("ship", "packet id", pid)
        if pid in seen: fail("ship: duplicate packet id " + pid)
        seen[pid] = True
        if not p.get("prompt"): fail("ship: packet " + pid + " needs a prompt")
        model = p.get("model") or default_model
        if not model: fail("ship: packet " + pid + " has no model and no default_model")
        paths, checks = p.get("paths"), p.get("checks")
        if not paths: fail("ship: packet " + pid + " needs a non-empty paths list")
        if not checks: fail("ship: packet " + pid + " needs a non-empty checks list")
        for path in paths:
            check_path("ship", "packet " + pid, path)
            for rid, rpath in reserved:
                if overlap(path, rpath): fail("ship: packet " + pid + " path " + path + " overlaps packet " + rid + " path " + rpath)
            reserved.append([pid, path])
        for c in checks:
            if not c: fail("ship: packet " + pid + " has an empty check")
        globs = p.get("ignore_globs") or []
        for g in globs:
            if not g: fail("ship: packet " + pid + " has an empty ignore_globs entry")
        resolved.append({"id": pid, "prompt": p["prompt"], "model": model, "effort": p.get("effort") or default_effort,
            "paths": paths, "checks": checks, "ignore_globs": globs})
    members, models, labels = [], {}, {}
    for m in review["members"]:
        if not m.get("model"): fail("ship: every review member needs a model")
        if m["model"] in models: fail("ship: duplicate review member model " + m["model"])
        models[m["model"]] = True
        label = m.get("label") or m["model"]
        check_name("ship", "review member label", label)
        if label in labels: fail("ship: duplicate review member label " + label)
        labels[label] = True
        members.append({"model": m["model"], "label": label, "role": m.get("role") or "Reviewer", "effort": m.get("effort") or default_effort})
    return resolved, members, review, mfr

# _collect_models returns every (model, effort) pair the validated args will
# dispatch: each packet's resolved model/effort, every review member's, and —
# only when max_fix_rounds allows a fix pass — the fix pass's pair per packet
# (fix_model or the packet model, fix_effort or the packet effort),
# deduplicated in first-seen order. An unused fix_model (max_fix_rounds == 0)
# is never dispatched, so it is never resolved; an effort-only fix_effort
# override IS paired with each packet's model, so a bad effort still fails
# the check.
def _collect_models(packets, members, mfr):
    pairs = []
    def add(m, e):
        if [m, e] not in pairs:
            pairs.append([m, e])
    for p in packets:
        add(p["model"], p["effort"])
    for m in members:
        add(m["model"], m["effort"])
    fix_model = args.get("fix_model") or ""
    fix_effort = args.get("fix_effort") or ""
    if mfr > 0 and (fix_model or fix_effort):
        for p in packets:
            add(fix_model or p["model"], fix_effort or p["effort"])
    return pairs

# validate is the pure preflight hook for drover run --check: it runs the
# same _validate as main() (one source of truth) and returns the
# (model, effort) pairs to resolve plus a one-line summary. No flow builtins.
def validate():
    packets, members, review, mfr = _validate()
    return {"models": [{"model": m, "effort": e} if e else m for m, e in _collect_models(packets, members, mfr)], "summary": "ship: " + str(len(packets)) + " packet(s), " + str(len(members)) + " reviewer(s) valid"}
# _impl_slot and _agent_slot build one fixed parallel slot per packet and stage: a packet with no
# call in the stage gets a no-op thunk, so every packet keeps its call-tree position (and its
# journaled keys) when a sibling recovers on resume. Captured inputs are built fresh and never
# mutated afterwards, so parallel()'s freeze is safe. Workhorse implement() calls opt into
# allow_fallback; review/recheck agent() calls never do.
def _impl_slot(spec):
    if spec == None:
        return lambda: None
    return lambda: implement(spec[0], model=spec[1], effort=spec[2], paths=spec[3],
        checks=spec[4], ignore_globs=spec[5], label=spec[6], allow_fallback=True)
def _agent_slot(slot, schema):
    if slot == None:
        return lambda: None
    return lambda: parallel([_agent_thunk(m[0], m[1], m[2], schema, m[3], m[4]) for m in slot["mins"]])
def _agent_thunk(prompt, model, effort, schema, label, artifact):
    return lambda: agent(prompt, model=model, effort=effort, schema=schema, label=label, artifact=artifact)
def main():
    packets, members, review, mfr = _validate()
    contract = review.get("contract") or ""
    artifact_dir = review.get("artifact_dir") or ""
    fix_model, fix_effort = args.get("fix_model") or "", args.get("fix_effort") or ""
    n = len(packets)
    plan(["implement", "review", "fix?", "recheck?"])
    phase("implement")
    receipts = parallel([_impl_slot([p["prompt"], p["model"], p["effort"], p["paths"], p["checks"], p["ignore_globs"], p["id"]]) for p in packets])
    # Review stage: one fixed slot per packet, all packets reviewed concurrently.
    phase("review")
    rinputs = []
    for i in range(n):
        r = receipts[i]
        if r["status"] != "ok":
            rinputs.append(None)
            continue
        pid = packets[i]["id"]
        prompt = _ctx("Read-only review of packet " + pid + ": edit no files.", r, "Worktree")
        if contract: prompt += "\n" + contract
        prompt += "\n" + SHIP_RUBRIC
        mins = []
        for m in members:
            artifact = artifact_dir + "/" + pid + "-" + m["label"] + ".md" if artifact_dir else ""
            mins.append([prompt + "\n\nYou are the " + m["role"] + ".", m["model"], m["effort"], "review-" + pid + "-" + m["label"], artifact])
        rinputs.append({"mins": mins})
    rvalues = parallel([_agent_slot(s, REVIEW_SCHEMA) for s in rinputs])
    reviews, blocking, backlog = [[] for _ in range(n)], [[] for _ in range(n)], [[] for _ in range(n)]
    raising = [{} for _ in range(n)]
    missing, inconsistent = [[] for _ in range(n)], [[] for _ in range(n)]
    for i in range(n):
        if rinputs[i] == None: continue
        for j in range(len(members)):
            m, v = members[j], rvalues[i][j]
            reviews[i].append({"model": m["model"], "role": m["role"], "value": v})
            if v == None:
                missing[i].append(m["label"])
                continue
            if not _consistent(v):
                inconsistent[i].append(m["label"])
            for f in v["findings"]:
                e = {"reviewer": m["label"], "id": f["id"], "severity": f["severity"], "blocking": f["blocking"], "location": f["location"], "summary": f["summary"]}
                if _blocking(f): blocking[i].append(e); raising[i][m["label"]] = True
                else: backlog[i].append(e)
    # Fix stage: one fixed slot per packet; only packets with blocking findings on an ok
    # initial receipt get a real fix call.
    fixes = [None] * n
    fixable = [mfr == 1 and receipts[i]["status"] == "ok" and len(missing[i]) == 0 and len(inconsistent[i]) == 0 and len(blocking[i]) > 0 for i in range(n)]
    if any(fixable):
        phase("fix")
        finputs = []
        for i in range(n):
            if not fixable[i]:
                finputs.append(None)
                continue
            p, r = packets[i], receipts[i]
            prompt = "\n".join([
                "You are fixing packet " + p["id"] + " after review. Resolve ONLY the blocking findings listed below and carry the verified implementation forward. Original task: " + p["prompt"],
                "Start by inspecting the prior passing worktree diff: git -C " + r["worktree"] + " diff " + r["base_sha"] + " and the untracked files in its changed files: " + ", ".join(r["changed_files"]) + ". Carry that verified implementation forward into your own worktree.",
                "Blocking findings to resolve:"]
                + ["- [" + f["severity"] + "] " + f["location"] + ": " + f["summary"] + " (raised by " + f["reviewer"] + ")" for f in blocking[i]])
            finputs.append([prompt, fix_model or p["model"], fix_effort or p["effort"], p["paths"], p["checks"], p["ignore_globs"], "fix-" + p["id"]])
        fvalues = parallel([_impl_slot(spec) for spec in finputs])
        for i in range(n):
            if finputs[i] != None: fixes[i] = fvalues[i]
    # Recheck stage: one fixed slot per packet; only packets whose fix passed get real
    # recheck calls, scoped to the raising reviewers.
    rechecks = [[] for _ in range(n)]
    recheck_missing = [[] for _ in range(n)]
    ok_fix = [fixes[i] != None and fixes[i]["status"] == "ok" for i in range(n)]
    if any(ok_fix):
        phase("recheck")
        cinputs = []
        for i in range(n):
            if not ok_fix[i]:
                cinputs.append(None)
                continue
            p, r, fr = packets[i], receipts[i], fixes[i]
            prompt = "\n".join([
                "Read-only recheck of packet " + p["id"] + " after its fix: edit no files.",
                "Prior worktree: " + r["worktree"],
                "Replacement worktree: " + fr["worktree"],
                "Base: " + fr["base_sha"],
                "Checks: " + ", ".join(p["checks"]),
                "implement() worktrees hold uncommitted + untracked files, NOT commits: there is no R1_SHA..R2_SHA range to diff. Inspect the exact delta between the prior and replacement worktrees across the union of their changed files.",
                "Prior worktree changed files: " + ", ".join(r["changed_files"]),
                "Replacement worktree changed files: " + ", ".join(fr["changed_files"]),
                "A file appearing in only one list was added or dropped by the fix; inspect it too so a dropped untracked file cannot hide.",
                "Verify each blocking finding below is closed in the replacement worktree; answer approve only if every one is closed:",
            ] + ["- [" + f["severity"] + "] " + f["location"] + ": " + f["summary"] for f in blocking[i]] + [
                "Also inspect the full enclosing function around each modified hunk for new regressions introduced by the fix.",
                "Do NOT re-audit untouched files. Do NOT re-run the full test suite: herder verify already passed and its receipt is attached; only <5s probes and targeted single-test repros are acceptable.",
                "This workflow owns packet readiness (ready/blocked) only; it never stamps PR merges.",
            ])
            raisers = [m for m in members if m["label"] in raising[i]]
            mins = [[prompt + "\n\nYou are the " + m["role"] + ".", m["model"], m["effort"], "recheck-" + p["id"] + "-" + m["label"], ""] for m in raisers]
            cinputs.append({"mins": mins, "models": [m["model"] for m in raisers], "labels": [m["label"] for m in raisers]})
        cvalues = parallel([_agent_slot(s, RECHECK_SCHEMA) for s in cinputs])
        for i in range(n):
            if cinputs[i] == None: continue
            for j in range(len(cinputs[i]["models"])):
                rechecks[i].append({"model": cinputs[i]["models"][j], "value": cvalues[i][j]})
                if cvalues[i][j] == None:
                    recheck_missing[i].append(cinputs[i]["labels"][j])
    # Landing: fail closed unless the final receipt is ok and the review or the recheck clearly
    # cleared the packet. Every review member must have answered consistently in R1 (no missing,
    # no contradictory verdict-vs-findings); then either zero blocking findings (clean clearance)
    # or the fix passed and every raising reviewer approved the recheck with nothing unresolved
    # and no recheck reviewer missing.
    entries, ready, blocked, changed = [], [], [], []
    for i in range(n):
        pid = packets[i]["id"]
        final = fixes[i] if fixes[i] != None else receipts[i]
        r1_ok = len(missing[i]) == 0 and len(inconsistent[i]) == 0
        clean = r1_ok and len(blocking[i]) == 0
        approves = [c for c in rechecks[i] if c["value"] != None and c["value"]["verdict"] == "approve" and len(c["value"]["unresolved"]) == 0]
        recheck_ok = (r1_ok and fixes[i] != None and fixes[i]["status"] == "ok" and len(rechecks[i]) > 0
            and len(recheck_missing[i]) == 0 and len(approves) == len(rechecks[i]))
        cleared = clean or recheck_ok
        status = "ready" if final["status"] == "ok" and cleared else "blocked"
        (ready if status == "ready" else blocked).append(pid)
        if final["status"] == "ok": changed.append([pid, final["changed_files"]])
        # block_reason names why a blocked packet did not land, in priority
        # order: the implement itself failed, a reviewer missed or contradicted
        # itself, the fix passed but the recheck stayed unresolved, or blocking
        # findings stood with no fix (max_fix_rounds == 0) or a failed fix.
        if status == "ready":
            block_reason = None
        elif receipts[i]["status"] != "ok":
            block_reason = "implement_failed"
        elif not r1_ok:
            block_reason = "reviewer_failed"
        elif fixes[i] != None and fixes[i]["status"] == "ok":
            block_reason = "recheck_unresolved"
        else:
            block_reason = "blocking_findings"
        entries.append({"id": pid, "status": status, "initial_receipt": receipts[i], "final_receipt": final,
            "reviews": reviews[i], "blocking_findings": blocking[i], "backlog_findings": backlog[i],
            "fixed": fixes[i] != None, "rechecks": rechecks[i],
            "missing_members": missing[i] + recheck_missing[i], "inconsistent_members": inconsistent[i],
            "block_reason": block_reason})
    # Overlaps reflect the final receipts, after any fix round.
    overlaps = []
    for i in range(len(changed)):
        for j in range(i + 1, len(changed)):
            shared = [f for f in changed[i][1] if f in changed[j][1]]
            if shared: overlaps.append({"packets": [changed[i][0], changed[j][0]], "files": shared})
    return {"packets": entries, "ready": ready, "blocked": blocked, "overlaps": overlaps}
