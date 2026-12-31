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
# (non-empty list of {model, effort, role, family?}); mode ("review"|
# "recheck"), recheck, threat_model, deferred, check, check_mode,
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
    parts = [
        "You are a member of a multi-model review council.",
        "Role: " + m["role"],
        target,
        cfg["contract"],
        REVIEW_RUBRIC,
    ]
    if cfg.get("threat_model"):
        parts.append("Threat model:\n" + cfg["threat_model"])
    if cfg.get("deferred"):
        parts.append(_deferred_block(cfg["deferred"]))
    parts.append(NO_SUITE_RERUN)
    parts.append(APPROVE_WHEN_CLEAN)
    parts.append(_header_rule(cfg))
    return "\n\n".join(parts)
# Verdict discipline shared by the review and recheck prompts: a member that
# found nothing blocking must approve, so a split vote means a real dispute
# rather than a hedged verdict.
APPROVE_WHEN_CLEAN = "When all your findings are non-blocking, your verdict must be approve."
NO_SUITE_RERUN = "Do not re-run the full test suite when a verification receipt is attached; only <5s probes and targeted single-test repros are acceptable."

# _deferred_block lists already-adjudicated non-blocking items so a reviewer
# does not re-raise them as blocking unless the change made them reachable.
def _deferred_block(deferred):
    lines = ["Already adjudicated non-blocking items (deferred; do NOT re-raise these as blocking unless a new regression makes them reachable or worse):"]
    for d in deferred:
        tag = (d["cid"] + " " if d.get("cid") else "") + (d["severity"] + " " if d.get("severity") else "")
        lines.append("- " + tag + "at " + d["location"] + ": " + d["summary"] + (" (reason: " + d["reason"] + ")" if d.get("reason") else ""))
    return "\n".join(lines)

# _header_rule is the N1 three-line artifact header contract shared by the
# review and recheck prompts.
def _header_rule(cfg):
    return "Drover saves your final message as your review artifact, so do not write any file. Your final message is the complete review. Its first three lines are exactly:\nIdentity: " + cfg["identity"] + "\nVerdict: <approve|changes_requested|block|review_incomplete>\nCounts: P0=<n>, P1=<n>, P2=<n>"

# _recheck_prompt scopes a Round-2+ reviewer to the delta since the prior
# council round: verify the prior blocking findings closed, read the full
# enclosing functions and affected callers, and leave the rest of the tree
# alone (re-auditing untouched files is what makes recheck rounds unbounded).
def _recheck_prompt(cfg, m):
    rc = cfg["recheck"]
    delta = rc.get("delta_ref") or (rc["r1_head"] + "..HEAD")
    findings = ["- " + f["cid"] + " (" + f["severity"] + " at " + f["location"] + "): " + f["summary"] for f in rc["findings"]]
    target = "Target: " + cfg["target"] + ("\nBase: " + cfg["base"] if cfg.get("base") else "") + ("\nPreset: " + cfg["preset"] if cfg.get("preset") else "")
    parts = [
        "You are a member of a multi-model review council performing a scoped Round-2+ recheck of a prior council round.",
        "Role: " + m["role"],
        target,
        "Prior council round: identity " + rc["r1_identity"] + ", head " + rc["r1_head"] + ".",
        "Recheck delta: git diff " + delta + " (or the working tree against " + rc["r1_head"] + "). Inspect that delta, the full enclosing functions around each modified hunk, and any affected callers or dependencies of the changed code.",
        "Do NOT re-audit untouched files outside the delta and its affected callers/dependencies. Report a finding only when the delta introduced it, left a prior blocking finding unfixed, or made a deferred item reachable/worse.",
        cfg["contract"],
        REVIEW_RUBRIC,
    ]
    if cfg.get("threat_model"):
        parts.append("Threat model:\n" + cfg["threat_model"])
    if cfg.get("deferred"):
        parts.append(_deferred_block(cfg["deferred"]))
    parts.append("Prior blocking findings to verify closed:\n" + "\n".join(findings))
    parts.append(NO_SUITE_RERUN)
    parts.append(APPROVE_WHEN_CLEAN)
    parts.append(_header_rule(cfg))
    return "\n\n".join(parts)

def _batch_prompt(cfg, chunk):
    lines = ["- " + e["cid"] + " (" + e["severity"] + " at " + e["location"] + "): " + e["summary"] for e in chunk]
    parts = [
        "You are checking findings from a multi-model review council.",
        "Target: " + cfg["target"],
        "For each finding below, open the cited location and the code paths that reach it, and do not edit any file. Answer upheld only if the code shows the claimed problem, refuted if the code contradicts it, and unverifiable if you cannot decide from the code. Give file:line evidence for your verdict, and set blocking to whether the finding should still block moving forward. Reply with exactly one result per finding id.",
        REVIEW_RUBRIC,
    ]
    if cfg.get("threat_model"):
        parts.append("Threat model:\n" + cfg["threat_model"])
    parts.append("Set blocking=true ONLY when the finding meets P0 or P1 blocking=true under the rubric and threat model, naming the production caller and real-world consequence; set blocking=false for rare/speculative/defensive hardening outside the threat model even if the observation is factually accurate.")
    parts.append("Findings:\n" + "\n".join(lines))
    return "\n\n".join(parts)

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

# _peers_for returns how many distinct peer families must check finding e
# under check_mode: 0 skips the check wave. P0s are always double-checked. A
# blocking P1 gets one peer under "all", but TWO under check_mode="disputed"
# with a single dissenter: that lone peer verdict would otherwise decide the
# gate, so the checker assignment would oscillate between rounds (which family
# got picked last round). With two or more dissenters the round already blocks
# on the majority and refuting one P1 cannot pass it, so only P0s are checked.
def _peers_for(check_mode, e, dissenters, lone_author, check_all_p1):
    p0 = e["severity"] == "P0"
    p1 = e["severity"] == "P1"
    if check_mode == "p0_only":
        return 2 if p0 else 0
    if not p0 and not (p1 and (e["blocking"] or check_all_p1)):
        return 0
    if check_mode != "disputed":
        return 2 if p0 else 1
    if len(dissenters) >= 2:
        return 2 if p0 else 0
    if p0:
        return 2
    if len(dissenters) == 1:
        # Only the lone dissenter's own BLOCKING P1 earns the two-peer
        # treatment; a non-blocking P1 stays on the check_all_p1 path so the
        # disputed budget is not spent on findings nobody blocks on.
        if e["blocking"] and e["author"] == lone_author:
            return 2
    return 1 if check_all_p1 else 0

def _consistent(r):
    # A member's reported verdict and counts must reconcile with its actual
    # findings; contradictory review output can never pass the gate (C1).
    # Blocking findings are P0 (always) plus P1 with blocking=true, exactly
    # as the rubric and workflows/REVIEW.md define them: an approve may carry
    # backlogged P1s, a changes_requested/block may not carry zero blocking.
    p0 = len([f for f in r["findings"] if f["severity"] == "P0"])
    p1 = len([f for f in r["findings"] if f["severity"] == "P1"])
    p2 = len([f for f in r["findings"] if f["severity"] == "P2"])
    nb = len([f for f in r["findings"] if f["severity"] == "P0" or (f["severity"] == "P1" and f["blocking"])])
    c = r["counts"]
    if c["p0"] != p0 or c["p1"] != p1 or c["p2"] != p2:
        return False
    if r["verdict"] in ("block", "changes_requested") and nb == 0:
        return False
    return not (r["verdict"] == "approve" and nb > 0)

def _validate(cfg):
    # Single source of truth for council argument validation, shared by
    # run_council and validate_council. Returns (roster, check, check_mode,
    # batch_size, artifact_dir, check_all_p1, mode).
    check = True if cfg.get("check") == None else cfg["check"]
    if type(check) != "bool":
        fail("council: args.check must be a boolean")
    if "check_mode" in cfg:
        check_mode = cfg["check_mode"]
        if check_mode not in ("all", "p0_only", "off", "disputed"):
            fail("council: args.check_mode must be one of \"all\", \"p0_only\", \"off\", \"disputed\"")
        if not check and check_mode != "off":
            fail("council: args.check=false conflicts with check_mode=\"" + check_mode + "\"")
    else:
        check_mode = "all" if check else "off"
    # mode defaults to "review" only when absent: an explicit null, "" or
    # non-string is a caller error, not a silent fallback.
    mode = cfg["mode"] if "mode" in cfg else "review"
    if type(mode) != "string" or mode not in ("review", "recheck"):
        fail("council: args.mode must be one of \"review\", \"recheck\"")
    batch_size = cfg.get("check_batch_size")
    if batch_size == None:
        batch_size = 6
    elif type(batch_size) != "int" or batch_size < 1 or batch_size > 1000:
        fail("council: args.check_batch_size must be a positive integer <= 1000")
    for key in ["target", "contract", "identity"]:
        if not cfg.get(key):
            fail("council: args needs a non-empty " + key)
    if cfg.get("threat_model") != None and type(cfg["threat_model"]) != "string":
        fail("council: args.threat_model must be a string")
    if cfg.get("deferred") != None:
        if type(cfg["deferred"]) != "list":
            fail("council: args.deferred must be a list")
        for d in cfg["deferred"]:
            if type(d) != "dict":
                fail("council: every args.deferred entry must be a dict")
            if type(d.get("location")) != "string" or not d["location"] or type(d.get("summary")) != "string" or not d["summary"]:
                fail("council: every args.deferred entry needs a non-empty location and summary")
            for key in ["cid", "severity", "reason"]:
                if d.get(key) != None and type(d[key]) != "string":
                    fail("council: args.deferred entry " + key + " must be a string")
    if mode == "recheck":
        rc = cfg.get("recheck")
        if type(rc) != "dict":
            fail("council: args.mode=\"recheck\" needs a recheck dict")
        for key in ["r1_identity", "r1_head"]:
            if type(rc.get(key)) != "string" or not rc[key]:
                fail("council: args.recheck needs a non-empty " + key)
        if type(rc.get("findings")) != "list" or not rc["findings"]:
            fail("council: args.recheck needs a non-empty findings list")
        for f in rc["findings"]:
            if type(f) != "dict":
                fail("council: every args.recheck.findings entry must be a dict")
            for key in ["cid", "severity", "location", "summary"]:
                if type(f.get(key)) != "string" or not f[key]:
                    fail("council: every args.recheck.findings entry needs a non-empty " + key)
        if "delta_ref" in rc and (type(rc["delta_ref"]) != "string" or not rc["delta_ref"]):
            fail("council: args.recheck.delta_ref must be a non-empty string")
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
    return roster, check, check_mode, batch_size, artifact_dir, check_all_p1, mode

# validate_council is the public preflight hook for the thin
# workflows/council.star entrypoint: it runs the same _validate as
# run_council (one source of truth) and returns the member (model, effort)
# pairs to resolve plus a one-line summary. Pure: no flow builtins.
def validate_council(cfg):
    roster, check, check_mode, batch_size, artifact_dir, check_all_p1, mode = _validate(cfg)
    models = [{"model": m["model"], "effort": m["effort"]} if m["effort"] else m["model"] for m in roster]
    return {"models": models, "summary": "council: " + str(len(roster)) + " member(s) valid"}

def run_council(cfg):
    roster, check, check_mode, batch_size, artifact_dir, check_all_p1, mode = _validate(cfg)
    prompt_for = _recheck_prompt if mode == "recheck" else _review_prompt
    phase("review")
    thunks = []
    artifacts = []
    for m in roster:
        artifact = artifact_dir + "/" + m["model"] + ".md" if artifact_dir else ""
        artifacts.append(artifact)
        thunks.append(_review_thunk(prompt_for(cfg, m), m["model"], m["effort"], artifact))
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
    # Dissenters are the members that actually asked for changes; under
    # check_mode="disputed" they decide how much checking the round needs.
    dissenters = [me for me in member_entries if me["status"] == "ok" and me.get("verdict") in ("changes_requested", "block")]
    lone_author = dissenters[0]["model"] if len(dissenters) == 1 else None
    if check_mode != "off" and review_incomplete:
        parallel([])
    if check_mode != "off" and not review_incomplete:
        phase("check")
        queues = {m["model"]: 0 for m in roster}
        batches = {}
        for i in range(len(findings)):
            e = findings[i]
            want_peers = _peers_for(check_mode, e, dissenters, lone_author, check_all_p1)
            if want_peers == 0:
                continue
            first = _pick_checker(roster, queues, fams[i], None)
            if first == None:
                continue
            second = _pick_checker(roster, queues, fams[i], first["family"]) if want_peers >= 2 else None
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
            # Retiring a P0 needs TWO distinct peer families to refute it: a
            # lone peer never clears a critical finding (fail closed).
            all_refuted = exp >= 2 and len(checks) == exp and all([c["verdict"] == "refuted" for c in checks])
            e["survives"] = not all_refuted
            eff = e["survives"]
        elif e["severity"] == "P1":
            eff = e["blocking"]
            if exp >= 2:
                # Two-peer P1 (check_mode="disputed" single-dissenter split):
                # unanimous refutation retires it, an unverifiable peer fails
                # closed on the author's blocking flag, and otherwise both
                # peers must concur on upheld && blocking=true to keep it
                # blocking.
                if len(checks) < exp:
                    e["survives"] = True
                    eff = e["blocking"]
                elif all([c["verdict"] == "refuted" for c in checks]):
                    e["survives"] = False
                    eff = False
                elif any([c["verdict"] == "unverifiable" for c in checks]):
                    e["survives"] = True
                    eff = e["blocking"]
                else:
                    e["survives"] = True
                    eff = all([c["verdict"] == "upheld" and c["blocking"] for c in checks])
            elif checks and checks[0]["verdict"] == "refuted":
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
