# Council workflow: run a multi-model review council, then have members of
# other families cross-check the blocking findings in balanced batches.
# Reviewers return their full report as the final message (D9); drover writes
# the artifact file when artifact_dir is set. artifact_dir must be git-ignored
# or excluded (e.g. .vibe-council/ in .git/info/exclude): drover's checkout
# pin counts untracked files, so artifacts inside the reviewed checkout would
# change the pin and stop the run.
#
# N1 (council_ctl.py verify --stamp): each member's final message must open
# with exactly these three lines before any prose or json echo, because
# parse_header locks the FIRST occurrence of each field word in the first 60
# lines (skipping template lines containing "<approve|" or "p0=<n>"):
#   Identity: <args["identity"]>
#   Verdict: <approve|changes_requested|block|review_incomplete>
#   Counts: P0=<n>, P1=<n>, P2=<n>
# Identity parses as "none" or 40 lowercase hex; for --stamp pass
# workflow_gate.patch_identity(repo, base) (verify recomputes the patch-id; a
# commit SHA mismatches). Optional args["base"]/args["preset"] add prompt context lines.
#
# PD3: the JSON schema is never rendered into prompt prose; the herder
# backend's brief contract appends it on every agent(..., schema=...) call,
# so REVIEW and the per-batch check schema are the single source of truth.
#
# args: target, contract, identity (non-empty); members (non-empty list of
# {model, effort, role, family?}; family inferred from the model prefix when
# omitted: claude->anthropic, gpt->openai, gemini->google, mistral->mistral,
# deepseek->deepseek, else the model string). check: optional bool, default
# true; a non-bool fails upfront. check_mode: optional "all"|"p0_only"|"off";
# when omitted, check=False maps to "off" and check=True (or omitted) maps to
# "all" (full backwards compatibility); when supplied, an unknown value fails
# upfront, as does check=False combined with check_mode != "off". Under
# "p0_only" only P0 findings get cross-family checked; blocking P1s stay
# blocking without a check wave. artifact_dir: optional; when set, drover
# saves <artifact_dir>/<model>.md per member, else no artifact option is
# passed and entries record artifact: null. check_batch_size: optional
# positive int <= 1000, default 6. check_all_p1: optional bool; when true, P1
# findings with blocking=false are checked too (P2/P3 never are).
#
# Findings get workflow keys cid ("C1", "C2", ... in roster order); the
# author's id is preserved next to it. When check is true, every P0 and
# blocking P1 is cross-checked by other-family members: a P0 gets up to 2
# checkers from distinct other families, a blocking P1 gets one, picked
# balanced (smallest queue, roster order breaks ties). Queues are chunked at
# check_batch_size; all chunks launch in ONE parallel call labelled
# check:<model>:b<n> with a per-batch schema enum-ing the chunk's cids.
# Duplicate or missing cids in a batch reply fail closed (the finding stays
# unchecked). A P0 is refuted only when every assigned checker returned
# "refuted"; any "upheld", "unverifiable" or missing check keeps it blocking.
# Output: per-finding checks[] (plus the old "check": checks[0] when exactly
# one, else null), survives, gate ("block"/"backlog"/"refuted"), and a
# top-level gate {status, blocking, backlog, refuted, unchecked} of cids.
# Each member entry records consistent: whether its reported verdict and
# counts reconcile with its actual findings (a block or changes_requested
# verdict with no P0/P1 finding, an approve with a P0 finding, or any count
# mismatch records consistent: false). status is "incomplete" when a member
# review is missing, contradictory, or a blocking check failed, else "block"
# when any finding blocks, else "pass".
REVIEW = {
    "type": "object",
    "properties": {
        "verdict": {"type": "string", "enum": ["approve", "changes_requested", "block", "review_incomplete"]},
        "counts": {"type": "object", "properties": {"p0": {"type": "integer", "minimum": 0}, "p1": {"type": "integer", "minimum": 0}, "p2": {"type": "integer", "minimum": 0}}, "required": ["p0", "p1", "p2"]},
        "findings": {"type": "array", "items": {"type": "object", "properties": {"id": {"type": "string"}, "severity": {"type": "string", "enum": ["P0", "P1", "P2", "P3"]}, "location": {"type": "string"}, "summary": {"type": "string"}, "blocking": {"type": "boolean"}}, "required": ["blocking", "id", "location", "severity", "summary"]}},
    },
    "required": ["counts", "findings", "verdict"],
}
RUBRIC = """Severity and blocking rubric (set blocking on every finding):
P0: always blocking (critical correctness, security, data loss, core break).
P1 blocking=true: real correctness bug, security/isolation hole, data loss/corruption, race/deadlock, or broken external/persisted contract reachable from a production caller.
P1 blocking=false: rare/defensive edge case or non-critical polish; logged to backlog, does not block moving forward.
P2/P3: always blocking=false (backlog only, never checked)."""
def review_prompt(m):
    target = "Target: " + args["target"] + ("\nBase: " + args["base"] if args.get("base") else "") + ("\nPreset: " + args["preset"] if args.get("preset") else "")
    return "\n\n".join([
        "You are a member of a multi-model review council.",
        "Role: " + m["role"],
        target,
        args["contract"],
        RUBRIC,
        "Do not re-run the full test suite when a verification receipt is attached; only <5s probes and targeted single-test repros are acceptable.",
        "Drover saves your final message as your review artifact, so do not write any file. Your final message is the complete review. Its first three lines are exactly:\nIdentity: " + args["identity"] + "\nVerdict: <approve|changes_requested|block|review_incomplete>\nCounts: P0=<n>, P1=<n>, P2=<n>",
    ])
def batch_prompt(chunk):
    lines = ["- " + e["cid"] + " (" + e["severity"] + " at " + e["location"] + "): " + e["summary"] for e in chunk]
    return "\n\n".join([
        "You are checking findings from a multi-model review council.",
        "Target: " + args["target"],
        "For each finding below, open the cited location and the code paths that reach it, and do not edit any file. Answer upheld only if the code shows the claimed problem, refuted if the code contradicts it, and unverifiable if you cannot decide from the code. Give file:line evidence for your verdict, and set blocking to whether the finding should still block moving forward. Reply with exactly one result per finding id.",
        "Findings:\n" + "\n".join(lines),
    ])
def batch_check_schema(cids):
    return {"type": "object", "properties": {"results": {"type": "array", "minItems": len(cids), "maxItems": len(cids), "items": {"type": "object", "properties": {"id": {"type": "string", "enum": cids}, "verdict": {"type": "string", "enum": ["upheld", "refuted", "unverifiable"]}, "blocking": {"type": "boolean"}, "evidence": {"type": "string"}}, "required": ["blocking", "evidence", "id", "verdict"]}}}, "required": ["results"]}
def review_thunk(prompt, model, effort, artifact):
    if artifact:
        return lambda: agent(prompt, model=model, effort=effort, schema=REVIEW, label=model, artifact=artifact)
    return lambda: agent(prompt, model=model, effort=effort, schema=REVIEW, label=model)
def batch_thunk(prompt, model, effort, schema, label):
    return lambda: agent(prompt, model=model, effort=effort, schema=schema, label=label)
def with_family(m):
    if m.get("family"):
        return m
    family = m["model"]
    for prefix, fam in [("claude", "anthropic"), ("gpt", "openai"), ("gemini", "google"), ("mistral", "mistral"), ("deepseek", "deepseek")]:
        if m["model"].startswith(prefix):
            family = fam
    m2 = dict(m)
    m2["family"] = family
    return m2
def pick_checker(roster, queues, author_family, exclude_family):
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
def main():
    check = True if args.get("check") == None else args["check"]
    if type(check) != "bool":
        fail("council: args.check must be a boolean")
    if "check_mode" in args:
        check_mode = args["check_mode"]
        if check_mode not in ("all", "p0_only", "off"):
            fail("council: args.check_mode must be one of \"all\", \"p0_only\", \"off\"")
        if not check and check_mode != "off":
            fail("council: args.check=false conflicts with check_mode=\"" + check_mode + "\"")
    else:
        check_mode = "all" if check else "off"
    batch_size = args.get("check_batch_size")
    if batch_size == None:
        batch_size = 6
    elif type(batch_size) != "int" or batch_size < 1 or batch_size > 1000:
        fail("council: args.check_batch_size must be a positive integer <= 1000")
    for key in ["target", "contract", "identity"]:
        if not args.get(key):
            fail("council: args needs a non-empty " + key)
    if type(args.get("members")) != "list" or not args["members"]:
        fail("council: args needs a non-empty members list")
    roster = []
    seen = {}
    for m in args["members"]:
        if not m.get("model") or not m.get("effort") or not m.get("role"):
            fail("council: every member needs model, effort and role")
        if m["model"] in seen:
            fail("council: duplicate member model " + m["model"])
        seen[m["model"]] = True
        roster.append(with_family(m))
    artifact_dir = args.get("artifact_dir") or ""
    check_all_p1 = args.get("check_all_p1") == True
    plan(["review", "check?"])
    phase("review")
    thunks = []
    artifacts = []
    for m in roster:
        artifact = artifact_dir + "/" + m["model"] + ".md" if artifact_dir else ""
        artifacts.append(artifact)
        thunks.append(review_thunk(review_prompt(m), m["model"], m["effort"], artifact))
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
    if check_mode != "off":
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
            first = pick_checker(roster, queues, fams[i], None)
            if first == None:
                continue
            second = pick_checker(roster, queues, fams[i], first["family"]) if e["severity"] == "P0" else None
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
                check_thunks.append(batch_thunk(batch_prompt(chunk), m["model"], m["effort"], batch_check_schema(cids), label))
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
