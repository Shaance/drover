# Council library module: the composable run_council(cfg) implementation.
# Load with: load("@drover/council", "run_council")
#
# Pure module: no args, no plan(), no main(). run_council takes an explicit
# config dict (the same shape as the standalone workflow's args) and never
# reads the module global args. The runnable workflows/council.star is a thin
# entrypoint that declares plan(["review", "check?"]) inside main() and
# returns run_council(args); composing workflows load this module directly
# and declare their own plan().
#
# args (cfg) shape: target, contract, identity (non-empty); members
# (non-empty list of {model, effort, role, family?}); check, check_mode,
# artifact_dir, check_batch_size, check_all_p1: see workflows/council.star.
#
load("@drover/lib", "REVIEW_RUBRIC", "with_family")

REVIEW = {
    "type": "object",
    "properties": {
        "verdict": {"type": "string", "enum": ["approve", "changes_requested", "block", "review_incomplete"]},
        "counts": {"type": "object", "properties": {"p0": {"type": "integer", "minimum": 0}, "p1": {"type": "integer", "minimum": 0}, "p2": {"type": "integer", "minimum": 0}}, "required": ["p0", "p1", "p2"]},
        "findings": {"type": "array", "items": {"type": "object", "properties": {"id": {"type": "string"}, "severity": {"type": "string", "enum": ["P0", "P1", "P2", "P3"]}, "location": {"type": "string"}, "summary": {"type": "string"}, "blocking": {"type": "boolean"}}, "required": ["blocking", "id", "location", "severity", "summary"]}},
    },
    "required": ["counts", "findings", "verdict"],
}

def _review_prompt(cfg, m):
    target = "Target: " + cfg["target"] + ("\nBase: " + cfg["base"] if cfg.get("base") else "") + ("\nPreset: " + cfg["preset"] if cfg.get("preset") else "")
    return "\n\n".join([
        "You are a member of a multi-model review council.",
        "Role: " + m["role"],
        target,
        cfg["contract"],
        REVIEW_RUBRIC,
        "Do not re-run the full test suite when a verification receipt is attached; only <5s probes and targeted single-test repros are acceptable.",
        "Drover saves your final message as your review artifact, so do not write any file. Your final message is the complete review. Its first three lines are exactly:\nIdentity: " + cfg["identity"] + "\nVerdict: <approve|changes_requested|block|review_incomplete>\nCounts: P0=<n>, P1=<n>, P2=<n>",
    ])

def _batch_prompt(cfg, chunk):
    lines = ["- " + e["cid"] + " (" + e["severity"] + " at " + e["location"] + "): " + e["summary"] for e in chunk]
    return "\n\n".join([
        "You are checking findings from a multi-model review council.",
        "Target: " + cfg["target"],
        "For each finding below, open the cited location and the code paths that reach it, and do not edit any file. Answer upheld only if the code shows the claimed problem, refuted if the code contradicts it, and unverifiable if you cannot decide from the code. Give file:line evidence for your verdict, and set blocking to whether the finding should still block moving forward. Reply with exactly one result per finding id.",
        "Findings:\n" + "\n".join(lines),
    ])

def _batch_check_schema(cids):
    return {"type": "object", "properties": {"results": {"type": "array", "minItems": len(cids), "maxItems": len(cids), "items": {"type": "object", "properties": {"id": {"type": "string", "enum": cids}, "verdict": {"type": "string", "enum": ["upheld", "refuted", "unverifiable"]}, "blocking": {"type": "boolean"}, "evidence": {"type": "string"}}, "required": ["blocking", "evidence", "id", "verdict"]}}}, "required": ["results"]}

def _review_thunk(prompt, model, effort, artifact):
    if artifact:
        return lambda: agent(prompt, model=model, effort=effort, schema=REVIEW, label=model, artifact=artifact)
    return lambda: agent(prompt, model=model, effort=effort, schema=REVIEW, label=model)

def _batch_thunk(prompt, model, effort, schema, label):
    return lambda: agent(prompt, model=model, effort=effort, schema=schema, label=label)

def _pick_checker(roster, queues, author_family, exclude_family):
    best = None
    for m in roster:
        if m["family"] == author_family or (exclude_family != None and m["family"] == exclude_family):
            continue
        if best == None or queues[m["model"]] < queues[best["model"]]:
            best = m
    return best

def _consistent(r):
    # A member's reported verdict and counts must reconcile with its actual
    # findings; contradictory review output can never pass the gate (C1).
    p0 = len([f for f in r["findings"] if f["severity"] == "P0"])
    p1 = len([f for f in r["findings"] if f["severity"] == "P1"])
    p2 = len([f for f in r["findings"] if f["severity"] == "P2"])
    c = r["counts"]
    if c["p0"] != p0 or c["p1"] != p1 or c["p2"] != p2:
        return False
    if r["verdict"] in ("block", "changes_requested") and p0 + p1 == 0:
        return False
    return not (r["verdict"] == "approve" and p0 > 0)

def _validate(cfg):
    # Single source of truth for council argument validation, shared by
    # run_council and validate_council. Returns (roster, check, check_mode,
    # batch_size, artifact_dir, check_all_p1).
    check = True if cfg.get("check") == None else cfg["check"]
    if type(check) != "bool":
        fail("council: args.check must be a boolean")
    if "check_mode" in cfg:
        check_mode = cfg["check_mode"]
        if check_mode not in ("all", "p0_only", "off"):
            fail("council: args.check_mode must be one of \"all\", \"p0_only\", \"off\"")
        if not check and check_mode != "off":
            fail("council: args.check=false conflicts with check_mode=\"" + check_mode + "\"")
    else:
        check_mode = "all" if check else "off"
    batch_size = cfg.get("check_batch_size")
    if batch_size == None:
        batch_size = 6
    elif type(batch_size) != "int" or batch_size < 1 or batch_size > 1000:
        fail("council: args.check_batch_size must be a positive integer <= 1000")
    for key in ["target", "contract", "identity"]:
        if not cfg.get(key):
            fail("council: args needs a non-empty " + key)
    if type(cfg.get("members")) != "list" or not cfg["members"]:
        fail("council: args needs a non-empty members list")
    roster = []
    seen = {}
    for m in cfg["members"]:
        if not m.get("model") or not m.get("effort") or not m.get("role"):
            fail("council: every member needs model, effort and role")
        if m["model"] in seen:
            fail("council: duplicate member model " + m["model"])
        seen[m["model"]] = True
        roster.append(with_family(m))
    artifact_dir = cfg.get("artifact_dir") or ""
    check_all_p1 = cfg.get("check_all_p1") == True
    return roster, check, check_mode, batch_size, artifact_dir, check_all_p1

# validate_council is the public preflight hook for the thin
# workflows/council.star entrypoint: it runs the same _validate as
# run_council (one source of truth) and returns the member (model, effort)
# pairs to resolve plus a one-line summary. Pure: no flow builtins.
def validate_council(cfg):
    roster, check, check_mode, batch_size, artifact_dir, check_all_p1 = _validate(cfg)
    models = [{"model": m["model"], "effort": m["effort"]} if m["effort"] else m["model"] for m in roster]
    return {"models": models, "summary": "council: " + str(len(roster)) + " member(s) valid"}

def run_council(cfg):
    roster, check, check_mode, batch_size, artifact_dir, check_all_p1 = _validate(cfg)
    phase("review")
    thunks = []
    artifacts = []
    for m in roster:
        artifact = artifact_dir + "/" + m["model"] + ".md" if artifact_dir else ""
        artifacts.append(artifact)
        thunks.append(_review_thunk(_review_prompt(cfg, m), m["model"], m["effort"], artifact))
    reviews = parallel(thunks)
    member_entries = []
    findings = []
    fams = []
    for i, m in enumerate(roster):
        r = reviews[i]
        if r == None:
            member_entries.append({"model": m["model"], "status": "review_incomplete", "consistent": False, "artifact": artifacts[i] or None})
            continue
        member_entries.append({"model": m["model"], "status": "ok", "verdict": r["verdict"], "counts": r["counts"], "consistent": _consistent(r), "artifact": artifacts[i] or None})
        for f in r["findings"]:
            findings.append({"author": m["model"], "id": f["id"], "cid": "C" + str(len(findings) + 1), "severity": f["severity"], "location": f["location"], "summary": f["summary"], "blocking": f["blocking"], "checks": [], "check": None, "survives": True, "gate": ""})
            fams.append(m["family"])
    expected = {}
    # A reviewer that returned None (failed call or invalid schema) leaves the
    # review incomplete: reserve the check stage's empty parallel() slot
    # without dispatching checkers so any downstream parallel() in a composing
    # workflow keeps identical replay keys before and after a failed reviewer
    # recovers on resume. Members that answered but settled review_incomplete
    # or inconsistent stay terminal: they are never retried, and the gate
    # stays incomplete (fail closed).
    review_incomplete = any([r == None for r in reviews])
    if check_mode != "off" and review_incomplete:
        parallel([])
    if check_mode != "off" and not review_incomplete:
        phase("check")
        queues = {m["model"]: 0 for m in roster}
        batches = {}
        for i in range(len(findings)):
            e = findings[i]
            if check_mode == "p0_only":
                if e["severity"] != "P0":
                    continue
            elif e["severity"] != "P0" and not (e["severity"] == "P1" and (e["blocking"] or check_all_p1)):
                continue
            first = _pick_checker(roster, queues, fams[i], None)
            if first == None:
                continue
            second = _pick_checker(roster, queues, fams[i], first["family"]) if e["severity"] == "P0" else None
            for t in [t for t in [first, second] if t != None]:
                queues[t["model"]] += 1
                batches.setdefault(t["model"], []).append(e)
                expected[e["cid"]] = expected.get(e["cid"], 0) + 1
        check_thunks = []
        batch_meta = []
        for m in roster:
            queue = batches.get(m["model"]) or []
            for bidx, start in enumerate(range(0, len(queue), batch_size)):
                chunk = queue[start:start + batch_size]
                cids = [e["cid"] for e in chunk]
                label = "check:" + m["model"] + ":b" + str(bidx + 1)
                check_thunks.append(_batch_thunk(_batch_prompt(cfg, chunk), m["model"], m["effort"], _batch_check_schema(cids), label))
                batch_meta.append([m["model"], chunk])
        results = parallel(check_thunks)
        by_cid = {e["cid"]: e for e in findings}
        for j, res in enumerate(results):
            if res == None:
                continue
            seen_ids = {}
            dups = {}
            for item in res.get("results") or []:
                cid = item["id"]
                if cid in seen_ids:
                    dups[cid] = True
                seen_ids[cid] = item
            for cid, item in seen_ids.items():
                if cid not in dups and cid in by_cid:
                    by_cid[cid]["checks"].append({"by": batch_meta[j][0], "verdict": item["verdict"], "blocking": item["blocking"], "evidence": item["evidence"]})
    blocking, backlog, refuted, unchecked = [], [], [], []
    incomplete = any([me["status"] != "ok" or me.get("verdict") == "review_incomplete" or not me["consistent"] for me in member_entries])
    for e in findings:
        checks = e["checks"]
        exp = expected.get(e["cid"], 0)
        eff = False
        if e["severity"] == "P0":
            all_refuted = exp > 0 and len(checks) == exp and all([c["verdict"] == "refuted" for c in checks])
            e["survives"] = not all_refuted
            eff = e["survives"]
        elif e["severity"] == "P1":
            eff = e["blocking"]
            if checks and checks[0]["verdict"] == "refuted":
                e["survives"] = False
                eff = False
            elif checks and checks[0]["verdict"] == "upheld":
                eff = checks[0]["blocking"]
        e["gate"] = "refuted" if not e["survives"] else ("block" if eff else "backlog")
        e["check"] = checks[0] if len(checks) == 1 else None
        {"block": blocking, "backlog": backlog, "refuted": refuted}[e["gate"]].append(e["cid"])
        if exp > 0 and len(checks) < exp:
            unchecked.append(e["cid"])
            if e["severity"] == "P0" or (e["severity"] == "P1" and e["blocking"]):
                incomplete = True
    status = "incomplete" if incomplete else ("block" if blocking else "pass")
    return {"members": member_entries, "findings": findings, "gate": {"status": status, "blocking": blocking, "backlog": backlog, "refuted": refuted, "unchecked": unchecked}}
