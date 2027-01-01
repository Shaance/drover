# Ship workflow: implement -> cross-family review -> one bounded fix round -> scoped recheck.
# Each packet is implemented in its own worktree, reviewed read-only by every review member, and
# lands in "ready" only when its final receipt is ok and either every review member answered
# consistently with zero blocking findings on record, or the fix passed and every raising
# reviewer approved the recheck with nothing left unresolved and no reviewer missing; anything
# else lands in "blocked" (fail closed). review.artifact_dir must be git-ignored or excluded
# (drover's checkout pin counts untracked files that are not ignored); reviews save as
# <dir>/<packet>-<label>.md.
# args: packets: non-empty [{id, prompt, model?, effort?, paths, checks (required), ignore_globs?}] with unique
# ids and pairwise-disjoint paths (the id "*" is reserved: it is a cross-packet finding attribution);
# a flat single-packet one-liner may omit packets:
# prompt (required), paths (required), checks (required), ignore_globs, model, effort, commit_message and id
# (default "packet") are normalized into one packets entry before any dispatch, and flat keys never
# mix with packets. default_model, default_effort: optional defaults for packets and
# the fix pass; review: required {members: [{model, effort?, role?, label?}], contract?, artifact_dir?}
# with non-empty members and unique models and labels (label defaults to model);
# review.scope: optional "per_packet" (the default) or "integrated"; max_fix_rounds:
# optional 0 or 1 (default 1); fix_model, fix_effort: optional fix implement() overrides.
# review.threat_model: optional string rendered into every review, peer-check and recheck prompt
# (never read from disk: the workflow takes it as an argument). review.deferred: optional list of
# already-adjudicated non-blocking {cid?, severity?, location, summary, reason?} items reviewers
# must not re-raise as blocking. review.check_mode: optional "off" | "disputed" | "all", DEFAULTING
# TO "off" when neither check_mode nor check is set, so a manifest that names neither dispatches
# exactly the calls it always did; review.check is the boolean shorthand (true -> "disputed",
# false -> "off", refused when it contradicts an explicit check_mode), review.check_batch_size
# (default 5) and review.check_all_p1 (default false) are the remaining peer-check options.
#
# A peer check runs once per packet in its own fixed parallel() slot, so a packet that missed
# its review or failed its implement() never spends a checker and never shifts a sibling's slot:
# what a packet did not check stays blocked with block_reason "reviewer_failed" (fail closed).
#
# Peer checking uses the same calibrated adjudication as @drover/council (workflows/lib/council.star):
# a P0 needs two distinct peer families to refute it, a lone dissenter's blocking P1 under
# "disputed" is double-checked by two peer families, an "unverifiable" peer fails closed on the
# author's blocking flag, and a check that never came back leaves its finding unchecked and the
# gate incomplete. A refuted or downgraded finding never blocks, so it neither triggers a fix
# round nor invokes a recheck; an incomplete gate blocks with block_reason "reviewer_failed".
# Each surviving finding keeps its "packet" attribution under review.scope "integrated".
#
# review.scope "per_packet" (the default) reviews every packet on its own worktree and never calls
# compose_tree() or passes a base= keyword, so an opt-in review.check_mode "off" (the default)
# reproduces the pre-check v1 dispatch, call paths and journal lines exactly.
# review.scope "integrated" composes
# every passing packet into ONE tree with compose_tree() and reviews that tree ONCE per review
# member (not n * len(members)); each finding names the packet id it belongs to, or "*" for a
# cross-packet finding. A fix round runs only when every reviewer answered consistently AND at
# least one blocking finding was raised; each targeted packet's fix is cut from the composed
# commit, the passing fixes are recomposed on top of it, and the raising reviewers recheck the
# recomposed tree. Batch readiness is all-or-nothing: a base=composed fix carries its sibling
# packets' changes, so the batch clears whole or blocks whole (a clean sibling of a peer whose
# fix failed or never ran blocks with block_reason "integrated_blocked").
# The JSON schemas are NOT rendered into prompts (PD3): the herder backend's brief contract
# (internal/herder/brief.go renderBrief) appends them on every agent(..., schema=...) call, so
# REVIEW_SCHEMA and RECHECK_SCHEMA are the single source of truth. A finding blocks iff
# severity == "P0" or (severity == "P1" and blocking == True); P2/P3 and non-blocking P1
# findings are backlog and never trigger a fix round. REVIEW_RUBRIC (from
# @drover/lib) is rendered into every review prompt; consistent_review() (from @drover/council)
# rejects contradictory verdict-vs-findings replies (fail closed).
# Every stage runs as ONE parallel() over a fixed slot per packet (a no-op thunk when the packet
# has no call in that stage), so call-tree paths and journaled keys stay stable across resume;
# each stage's own frame keeps implement() path reservations disjoint from every other stage's.
# Output: {"packets": [{"id", "status", "initial_receipt", "final_receipt", "reviews", "blocking_findings",
# "backlog_findings", "fixed", "rechecks", "missing_members", "inconsistent_members", "review_gate",
# "block_reason"}], "ready": [id], "blocked": [id], "overlaps": [{"packets": [a, b], "files": [...]}]},
# plus, under review.scope "integrated" only, "review_scope": "integrated", "review_gate" and
# "composition": the composed tree the batch landed on (null when no packet passed implement()).
# review_gate is {"status": "pass"|"block"|"incomplete", "blocking", "backlog", "refuted",
# "unchecked"}, the cid lists the adjudication produced; each finding carries its own "cid",
# "gate", "survives" and "checks". Under review.scope "per_packet" each packet's own gate is
# reported on its packet entry; under review.scope "integrated" the composed tree is ONE review,
# so its batch gate is reported at the top level and the packet entries carry none.
# block_reason is null when status == "ready"; otherwise "implement_failed" (initial receipt not
# ok), "reviewer_failed" (a reviewer missed, contradicted itself, or the peer-check gate stayed
# incomplete), "blocking_findings" (consistent reviews raised blocking findings and no fix ran or
# passed), or "recheck_unresolved" (the fix passed but the recheck still had missing/inconsistent
# reviewers or blocking findings).
# Under review.scope "integrated", "integrated_blocked" is a fifth cause: the packet itself raised
# nothing blocking, but a sibling in the same composed batch blocked it.
#
# Example args:
# {"default_model": "model-a", "packets": [{"id": "p1", "prompt": "Implement the feature.", "paths": ["src/"], "checks": ["make test"]}], "review": {"members": [{"model": "model-b"}, {"model": "model-c"}]}}
load("@drover/lib", "check_path", "check_name", "overlap", "overlap_pairs", "resolve_flat", "model_entries", "REVIEW_RUBRIC", "with_family")
load("@drover/council", "APPROVE_WHEN_CLEAN", "calibration_blocks", "consistent_review", "adjudicate_findings", "peer_check_thunks", "collect_peer_checks", "validate_check_opts", "validate_deferred", "validate_threat_model")

# Ship-specific rubric addition (Astra C21): alongside the shared
# REVIEW_RUBRIC, a ship review with only non-blocking findings must approve.
SHIP_RUBRIC = REVIEW_RUBRIC + "\n" + APPROVE_WHEN_CLEAN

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
# _integrated_schema is REVIEW_SCHEMA plus the per-finding attribution the composed
# review needs: every finding names the packet id it belongs to, or "*" for a
# cross-packet finding. Built per run so the enum lists exactly the composed
# packets' ids; the enum is what keeps an unknown attribution from slipping through.
def _integrated_schema(ok_ids):
    items = {"type": "object", "properties": {
        "id": {"type": "string"}, "severity": {"type": "string", "enum": ["P0", "P1", "P2", "P3"]},
        "blocking": {"type": "boolean"}, "location": {"type": "string"}, "summary": {"type": "string"},
        "packet": {"type": "string", "enum": ok_ids + ["*"]}},
        "required": ["id", "severity", "blocking", "location", "summary", "packet"]}
    return {"type": "object", "properties": {
        "verdict": {"type": "string", "enum": ["approve", "changes_requested", "block"]},
        "findings": {"type": "array", "items": items}},
        "required": ["verdict", "findings"]}
def _ctx(title, r, wt_label):
    return "\n".join([title, wt_label + ": " + r["worktree"], "Base SHA: " + r["base_sha"],
        "Changed files: " + ", ".join(r["changed_files"]), "Checks: " + str(r["checks"])])
# _rubric_prompt appends the shared review bar (the rubric, then the threat model
# and the deferred list when the manifest sets them) to a review or recheck
# prompt. Both blocks are absent by default, so a manifest that names neither
# renders byte-identical prompts.
def _rubric_prompt(prompt, rubrics):
    for block in rubrics:
        prompt += "\n" + block
    return prompt
# _resolve_packets normalizes ship's flat single-packet one-liner (Friction #2)
# into the 1-element packets list the manifest form takes, before any dispatch.
# prompt and paths are required; id defaults to "packet".
def _resolve_packets():
    return resolve_flat("ship", args, "packets", ["checks", "ignore_globs", "model", "effort", "commit_message"])

def _validate():
    packets, review = _resolve_packets(), args.get("review")
    if not packets: fail("ship: args needs a non-empty packets list")
    if review == None or not review.get("members"): fail("ship: args needs a review with a non-empty members list")
    scope = review.get("scope")
    if scope == None: scope = "per_packet"
    if type(scope) != "string" or scope not in ["per_packet", "integrated"]:
        fail("ship: review.scope must be \"per_packet\" or \"integrated\"")
    mfr = args.get("max_fix_rounds")
    if mfr == None: mfr = 1
    if mfr != 0 and mfr != 1: fail("ship: max_fix_rounds must be 0 or 1")
    validate_threat_model("ship: args.review", review.get("threat_model"))
    validate_deferred("ship: args.review", review.get("deferred"))
    # Peer checking is opt-in: an omitted check_mode and check resolve to "off",
    # so every manifest written before it existed dispatches the same calls.
    opts = validate_check_opts("ship: args.review", review, "off", "disputed", ["off", "disputed", "all"], 5)
    check = {"mode": opts["mode"], "batch_size": opts["batch_size"], "all_p1": opts["all_p1"],
        "threat_model": review.get("threat_model") or "", "deferred": review.get("deferred") or []}
    default_model, default_effort = args.get("default_model"), args.get("default_effort") or ""
    seen, reserved, resolved = {}, [], []
    for p in packets:
        pid = p.get("id")
        if not pid: fail("ship: every packet needs an id")
        check_name("ship", "packet id", pid)
        if pid == "*": fail('ship: packet id "*" is reserved')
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
        if m.get("family") != None and type(m["family"]) != "string":
            fail("ship: review member family must be a string")
        member = {"model": m["model"], "label": label,
            "role": m.get("role") or "Reviewer", "effort": m.get("effort") or default_effort}
        if m.get("family"):
            member["family"] = m["family"]
        # with_family fills in the family a peer checker must not share with the
        # member that raised the finding.
        members.append(with_family(member))
    return resolved, members, review, mfr, check

# _collect_models returns every (model, effort) pair the validated args will
# dispatch: each packet's resolved model/effort, every review member's, and —
# only when max_fix_rounds allows a fix pass — the fix pass's pair per packet
# (fix_model or the packet model, fix_effort or the packet effort),
# deduplicated in first-seen order. An unused fix_model (max_fix_rounds == 0)
# is never dispatched, so it is never resolved; an effort-only fix_effort
# override IS paired with each packet's model, so a bad effort still fails
# the check. Peer checkers are drawn from the review members, so no separate
# pair is needed for them.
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
    packets, members, review, mfr, check = _validate()
    summary = "ship: " + str(len(packets)) + " packet(s), " + str(len(members)) + " reviewer(s) valid"
    if (review.get("scope") or "per_packet") == "integrated":
        summary += " (integrated review)"
    if check["mode"] != "off":
        summary += " (" + check["mode"] + " peer checks)"
    return {"models": model_entries(_collect_models(packets, members, mfr)), "summary": summary}
# _impl_slot and _agent_slot build one fixed parallel slot per packet and stage: a packet with no
# call in the stage gets a no-op thunk, so every packet keeps its call-tree position (and its
# journaled keys) when a sibling recovers on resume. Captured inputs are built fresh and never
# mutated afterwards, so parallel()'s freeze is safe. Workhorse implement() calls opt into
# allow_fallback; review/recheck agent() calls never do. base= is passed ONLY when it is non-empty:
# an explicit base= keyword is composition syntax a pre-v8 run refuses, so the per_packet path
# (base "") must keep its calls, keys and journal lines exactly as they were.
def _impl_slot(spec, base):
    if spec == None:
        return lambda: None
    if base:
        return lambda: implement(spec[0], model=spec[1], effort=spec[2], paths=spec[3],
            checks=spec[4], ignore_globs=spec[5], label=spec[6], allow_fallback=True, base=base)
    return lambda: implement(spec[0], model=spec[1], effort=spec[2], paths=spec[3],
        checks=spec[4], ignore_globs=spec[5], label=spec[6], allow_fallback=True)
# _check_slot builds one fixed parallel slot per packet for the check stage: the
# thunks peer_check_thunks planned for THAT packet, run in their own frame so a
# packet that skipped its review never shifts a sibling checker's call-tree
# slot. A packet with nothing to check gets a no-op thunk.
def _check_slot(plan):
    if plan == None:
        return lambda: None
    return lambda: parallel(plan["thunks"])
def _agent_slot(slot, schema):
    if slot == None:
        return lambda: None
    base = slot.get("base") or ""
    return lambda: parallel([_agent_thunk(m[0], m[1], m[2], schema, m[3], m[4], base) for m in slot["mins"]])
def _agent_thunk(prompt, model, effort, schema, label, artifact, base):
    if base:
        return lambda: agent(prompt, model=model, effort=effort, schema=schema, label=label, artifact=artifact, base=base)
    return lambda: agent(prompt, model=model, effort=effort, schema=schema, label=label, artifact=artifact)
# _check_thunk is the dispatch_fn peer_check_thunks calls to build each checker
# batch: artifact-free, and pinned to `base` only when the caller passes one
# (integrated scope pins every checker to the composed commit).
def _check_thunk(base):
    def dispatch(prompt, model, effort, schema, label):
        return _agent_thunk(prompt, model, effort, schema, label, "", base)
    return dispatch
# _dissenters names the models that asked for changes in one review round:
# under check_mode "disputed" they decide how much checking the round needs.
def _dissenters(members, values):
    return [members[j]["model"] for j in range(len(members))
        if values[j] != None and values[j]["verdict"] in ("changes_requested", "block")]

# _check_round shapes one review round's peer-check input: the prompt's target
# context, the findings to check, the batch-label prefix (the packet id in
# per_packet scope so `drover logs --call` stays unambiguous) and the dissenters
# "disputed" needs. None when there is nothing to check.
def _check_round(header, findings, label, members, values):
    if len(findings) == 0:
        return None
    dissent = _dissenters(members, values)
    return {"header": header, "findings": findings, "label": label, "dissenters": dissent,
        "lone_author": dissent[0] if len(dissent) == 1 else None}

def _finding(cid, m, f, packet):
    # One finding record, shaped for @drover/council's adjudication: `author`
    # is the roster model whose family decides which checkers are eligible,
    # `reviewer` is the member label the fix and recheck prompts name, and
    # `packet` is the integrated-scope attribution (absent in per_packet).
    e = {"cid": cid, "reviewer": m["label"], "author": m["model"], "id": f["id"], "severity": f["severity"],
        "blocking": f["blocking"], "location": f["location"], "summary": f["summary"],
        "checks": [], "check": None, "survives": True, "gate": ""}
    if packet != None:
        e["packet"] = packet
    return e

def main():
    packets, members, review, mfr, check = _validate()
    if (review.get("scope") or "per_packet") == "integrated":
        return _main_integrated(packets, members, review, mfr, check)
    return _main_per_packet(packets, members, review, mfr, check)

def _main_per_packet(packets, members, review, mfr, check):
    contract = review.get("contract") or ""
    artifact_dir = review.get("artifact_dir") or ""
    fix_model, fix_effort = args.get("fix_model") or "", args.get("fix_effort") or ""
    rubrics = calibration_blocks(review.get("threat_model"), review.get("deferred"))
    n = len(packets)
    plan(["implement", "review", "check?", "fix?", "recheck?"])
    phase("implement")
    receipts = parallel([_impl_slot([p["prompt"], p["model"], p["effort"], p["paths"], p["checks"], p["ignore_globs"], p["id"]], "") for p in packets])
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
        prompt = _rubric_prompt(prompt + "\n" + SHIP_RUBRIC, rubrics)
        mins = []
        for m in members:
            artifact = artifact_dir + "/" + pid + "-" + m["label"] + ".md" if artifact_dir else ""
            mins.append([prompt + "\n\nYou are the " + m["role"] + ".", m["model"], m["effort"], "review-" + pid + "-" + m["label"], artifact])
        rinputs.append({"mins": mins})
    rvalues = parallel([_agent_slot(s, REVIEW_SCHEMA) for s in rinputs])
    reviews, findings = [[] for _ in range(n)], [[] for _ in range(n)]
    missing, inconsistent = [[] for _ in range(n)], [[] for _ in range(n)]
    for i in range(n):
        if rinputs[i] == None: continue
        for j in range(len(members)):
            m, v = members[j], rvalues[i][j]
            reviews[i].append({"model": m["model"], "role": m["role"], "value": v})
            if v == None:
                missing[i].append(m["label"])
                continue
            if not consistent_review(v):
                inconsistent[i].append(m["label"])
            for f in v["findings"]:
                # The cid names the packet: one check wave spans every packet, so
                # its cids must stay unique across rounds.
                findings[i].append(_finding(packets[i]["id"] + "-C" + str(len(findings[i]) + 1), m, f, None))
    # Peer check stage: one cross-family wave per packet, in its own fixed parallel()
    # slot. A packet whose review is untrustworthy (a missed or self-contradicting
    # reviewer already blocks it) or whose implement() never settled spends no
    # checker: its finding stays unchecked and its gate incomplete, so a packet
    # that recovers on resume fills its own slot instead of shifting a sibling's.
    trusted = [len(missing[i]) == 0 and len(inconsistent[i]) == 0 for i in range(n)]
    expected, required, checks_by_cid = {}, {}, {}
    if check["mode"] != "off":
        rounds = []
        for i in range(n):
            if rinputs[i] == None or not trusted[i]:
                rounds.append(None)
                continue
            rounds.append(_check_round(_ctx("Checking findings raised by the review of packet " + packets[i]["id"] + ".", receipts[i], "Worktree"),
                findings[i], packets[i]["id"], members, rvalues[i]))
        plans = [peer_check_thunks(rd, members, check, _check_thunk("")) if rd != None else None for rd in rounds]
        if any([pl != None and len(pl["thunks"]) > 0 for pl in plans]):
            phase("check")
        cvalues = parallel([_check_slot(pl) for pl in plans])
        for i in range(n):
            if plans[i] == None:
                continue
            collected = collect_peer_checks(cvalues[i], plans[i], findings[i])
            expected.update(collected["expected"])
            required.update(collected["required"])
            checks_by_cid.update(collected["checks"])
    gates = [adjudicate_findings(findings[i], expected, required, checks_by_cid, rinputs[i] == None or not trusted[i]) for i in range(n)]
    blocking = [[e for e in findings[i] if e["gate"] == "block"] for i in range(n)]
    backlog = [[e for e in findings[i] if e["gate"] == "backlog"] for i in range(n)]
    raising = [{} for _ in range(n)]
    for i in range(n):
        for e in blocking[i]:
            raising[i][e["reviewer"]] = True
    # Fix stage: one fixed slot per packet; only packets with blocking findings on an ok
    # initial receipt get a real fix call.
    fixes = [None] * n
    fixable = [mfr == 1 and receipts[i]["status"] == "ok" and len(missing[i]) == 0 and len(inconsistent[i]) == 0 and gates[i]["status"] != "incomplete" and len(blocking[i]) > 0 for i in range(n)]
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
        fvalues = parallel([_impl_slot(spec, "") for spec in finputs])
        for i in range(n):
            if finputs[i] != None: fixes[i] = fvalues[i]
    # Recheck stage: one fixed slot per packet; only packets whose fix passed get real
    # recheck calls, scoped to the reviewers whose blocking findings survived the gate.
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
            prompt = _rubric_prompt(prompt, rubrics)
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
    # no contradictory verdict-vs-findings) and the adjudicated gate must not be incomplete; then
    # either zero finding survived blocking (clean clearance) or the fix passed and every raising
    # reviewer approved the recheck with nothing unresolved and no recheck reviewer missing.
    entries, ready, blocked, changed = [], [], [], []
    for i in range(n):
        pid = packets[i]["id"]
        final = fixes[i] if fixes[i] != None else receipts[i]
        r1_ok = len(missing[i]) == 0 and len(inconsistent[i]) == 0 and gates[i]["status"] != "incomplete"
        clean = r1_ok and len(blocking[i]) == 0
        approves = [c for c in rechecks[i] if c["value"] != None and c["value"]["verdict"] == "approve" and len(c["value"]["unresolved"]) == 0]
        recheck_ok = (r1_ok and fixes[i] != None and fixes[i]["status"] == "ok" and len(rechecks[i]) > 0
            and len(recheck_missing[i]) == 0 and len(approves) == len(rechecks[i]))
        cleared = clean or recheck_ok
        status = "ready" if final["status"] == "ok" and cleared else "blocked"
        (ready if status == "ready" else blocked).append(pid)
        if final["status"] == "ok": changed.append([pid, final["changed_files"]])
        # block_reason names why a blocked packet did not land, in priority
        # order: the implement itself failed, a reviewer missed, contradicted
        # itself or left the gate incomplete, the fix passed but the recheck
        # stayed unresolved, or blocking findings stood with no fix
        # (max_fix_rounds == 0) or a failed fix.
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
            "review_gate": gates[i], "block_reason": block_reason})
    # Overlaps reflect the final receipts, after any fix round.
    overlaps = overlap_pairs(changed)
    return {"packets": entries, "ready": ready, "blocked": blocked, "overlaps": overlaps}

# ---- review.scope "integrated" ---------------------------------------------------------------
# The integrated flow composes every passing packet into ONE tree and reviews that tree once per
# review member, attributing each finding to a packet id or "*". Slots stay fixed per packet in the
# fix stage, so a resume replays settled calls instead of re-dispatching them.
def _integrated_prompt(packets, receipts, ok_indices, composed, contract, rubrics):
    lines = ["Read-only review of the composed tree of " + str(len(ok_indices)) + " packet(s): edit no files.",
        "Composed commit: " + composed["commit"], "Base commit: " + composed["base"],
        "This worktree is a detached checkout of the composed commit: one commit on top of the base carrying every packet's changes below."]
    for i in ok_indices:
        r = receipts[i]
        lines.append("Packet " + packets[i]["id"] + ": worktree " + r["worktree"] + ", changed files: "
            + ", ".join(r["changed_files"]) + ", checks: " + str(r["checks"]))
    if contract:
        lines.append(contract)
    lines.append(SHIP_RUBRIC)
    lines += rubrics
    lines.append("Attribute every finding to the packet it belongs to: put that packet's id in the finding's \"packet\" field, or \"*\" when the finding is cross-packet or shared (a boundary between packets, a duplicated helper, a glue change no single packet owns).")
    return "\n".join(lines)

def _integrated_fix_prompt(p, composed, findings):
    lines = ["You are fixing packet " + p["id"] + " after the integrated review of the composed tree. Resolve ONLY the blocking findings listed below, inside your authorized paths (" + ", ".join(p["paths"]) + ").",
        "Your worktree ALREADY starts from the composed tree " + composed["commit"] + " (base " + composed["base"] + "), which carries every passing packet's changes: keep those sibling changes intact. Original task: " + p["prompt"],
        "Blocking findings to resolve:"]
    return "\n".join(lines + ["- [" + f["severity"] + "] " + f["location"] + ": " + f["summary"] + " (raised by " + f["reviewer"] + ")" for f in findings])

def _integrated_recheck_prompt(ok_indices, blocking, composed, recomposed, targeted, fixes, rubrics):
    files = []
    for i in targeted:
        files += fixes[i]["changed_files"]
    lines = ["Read-only recheck of the integrated fix round: edit no files.",
        "Recomposed tree: " + recomposed["commit"] + " (this worktree).",
        "Prior composed tree: " + composed["commit"] + ".",
        "Both are commits in this repository, so the exact delta the fix rounds introduced is: git diff " + composed["commit"] + " " + recomposed["commit"],
        "Fix round changed files: " + ", ".join(files),
        "Verify every blocking finding below is closed in the recomposed tree; answer approve only if every one is closed:"]
    # A cross-packet ("*") finding is attached to every composed packet, so
    # rendering it per packet would list the same finding once per batch member.
    # Deduplicating the rendered line (which names the finding's own packet, not
    # the packet being iterated) keeps one line per finding.
    seen = {}
    for i in ok_indices:
        for f in blocking[i]:
            line = "- [" + f["severity"] + "] packet " + f["packet"] + " " + f["location"] + ": " + f["summary"]
            if line in seen:
                continue
            seen[line] = True
            lines.append(line)
    lines += ["Also inspect the full enclosing function around each modified hunk for new regressions introduced by the fix.",
        "Do NOT re-audit untouched files. Do NOT re-run the full test suite: herder verify already passed on each fix and its receipt is attached; only <5s probes and targeted single-test repros are acceptable.",
        "This workflow owns packet readiness (ready/blocked) only; it never stamps PR merges."]
    return "\n".join(lines + rubrics)

# _integrated_check_header is the checker prompt's target context for the composed tree: the
# composed commit and base, plus each composed packet's worktree, so a checker can open the code
# the finding cites.
def _integrated_check_header(packets, receipts, ok_indices, composed):
    lines = ["Composed commit: " + composed["commit"], "Base commit: " + composed["base"],
        "This tree is a detached checkout of the composed commit: one commit on top of the base carrying every packet's changes below."]
    for i in ok_indices:
        r = receipts[i]
        lines.append("Packet " + packets[i]["id"] + ": worktree " + r["worktree"] + ", changed files: "
            + ", ".join(r["changed_files"]) + ", checks: " + str(r["checks"]))
    return "\n".join(lines)

def _main_integrated(packets, members, review, mfr, check):
    contract = review.get("contract") or ""
    artifact_dir = review.get("artifact_dir") or ""
    fix_model, fix_effort = args.get("fix_model") or "", args.get("fix_effort") or ""
    rubrics = calibration_blocks(review.get("threat_model"), review.get("deferred"))
    n = len(packets)
    plan(["implement", "review", "check?", "fix?", "recheck?"])
    phase("implement")
    receipts = parallel([_impl_slot([p["prompt"], p["model"], p["effort"], p["paths"], p["checks"], p["ignore_globs"], p["id"]], "") for p in packets])
    ok_indices = [i for i in range(n) if receipts[i]["status"] == "ok"]
    reviews, blocking, backlog = [[] for _ in range(n)], [[] for _ in range(n)], [[] for _ in range(n)]
    missing, inconsistent = [[] for _ in range(n)], [[] for _ in range(n)]
    records, targets_of = [], {}
    expected, required, checks_by_cid = {}, {}, {}
    raising_all, composed = {}, None
    trusted = False
    if len(ok_indices) > 0:
        phase("review")
        composed = compose_tree([receipts[i] for i in ok_indices])
        schema = _integrated_schema([packets[i]["id"] for i in ok_indices])
        prompt = _integrated_prompt(packets, receipts, ok_indices, composed, contract, rubrics)
        mins = []
        for m in members:
            artifact = artifact_dir + "/integrated-" + m["label"] + ".md" if artifact_dir else ""
            mins.append([prompt + "\n\nYou are the " + m["role"] + ".", m["model"], m["effort"], "review-integrated-" + m["label"], artifact])
        rvalues = parallel([_agent_thunk(m[0], m[1], m[2], schema, m[3], m[4], composed["commit"]) for m in mins])
        for j in range(len(members)):
            m, v = members[j], rvalues[j]
            for i in ok_indices:
                reviews[i].append({"model": m["model"], "role": m["role"], "value": v})
                if v == None:
                    missing[i].append(m["label"])
                elif not consistent_review(v):
                    inconsistent[i].append(m["label"])
            if v == None:
                continue
            for f in v["findings"]:
                targets = ok_indices if f["packet"] == "*" else [i for i in ok_indices if packets[i]["id"] == f["packet"]]
                cid = "C" + str(len(records) + 1)
                records.append(_finding(cid, m, f, f["packet"]))
                targets_of[cid] = targets
        # Fail closed on the batch: one missing or contradictory reviewer blocks every composed
        # packet, exactly as one blocked packet blocks its clean siblings below.
        trusted = len(missing[ok_indices[0]]) == 0 and len(inconsistent[ok_indices[0]]) == 0
        # Peer check stage: one round over the composed commit, so every checker is pinned to the
        # same tree the reviewers read and a finding is checked ONCE however many packets share it.
        if check["mode"] != "off":
            rd = None
            if trusted:
                rd = _check_round(_integrated_check_header(packets, receipts, ok_indices, composed),
                    records, "", members, rvalues)
            cplan = peer_check_thunks(rd, members, check, _check_thunk(composed["commit"])) if rd != None else None
            if cplan != None and len(cplan["thunks"]) > 0:
                phase("check")
            results = parallel(cplan["thunks"]) if cplan != None else parallel([])
            if cplan != None:
                collected = collect_peer_checks(results, cplan, records)
                expected, required, checks_by_cid = collected["expected"], collected["required"], collected["checks"]
    # The composed tree is one review, so it has ONE adjudicated gate; each packet's own view is
    # the slice of it over the findings attributed to that packet.
    batch_gates = adjudicate_findings(records, expected, required, checks_by_cid, not trusted)
    for e in records:
        for i in targets_of[e["cid"]]:
            if e["gate"] == "block":
                blocking[i].append(e)
                raising_all[e["reviewer"]] = True
            elif e["gate"] == "backlog":
                backlog[i].append(e)
    r1_ok = trusted and batch_gates["status"] != "incomplete"
    any_blocking = len([i for i in ok_indices if len(blocking[i]) > 0]) > 0
    # Fix stage: only when the R1 review is trustworthy and raised something blocking; one fixed
    # slot per packet, each cut from the composed commit so the fix carries its siblings.
    targeted = [i for i in ok_indices if len(blocking[i]) > 0]
    fixes = [None] * n
    if mfr == 1 and r1_ok and any_blocking:
        phase("fix")
        finputs = []
        for i in range(n):
            if i not in targeted:
                finputs.append(None)
                continue
            p = packets[i]
            finputs.append([_integrated_fix_prompt(p, composed, blocking[i]), fix_model or p["model"],
                fix_effort or p["effort"], p["paths"], p["checks"], p["ignore_globs"], "fix-" + p["id"]])
        fvalues = parallel([_impl_slot(spec, composed["commit"]) for spec in finputs])
        for i in range(n):
            if finputs[i] != None:
                fixes[i] = fvalues[i]
    # Recheck stage: all-or-nothing. A batch rechecks only when EVERY targeted fix passed, because
    # the passing fixes are recomposed into one tree and a partial batch could not be trusted.
    rechecks, recheck_missing = [[] for _ in range(n)], [[] for _ in range(n)]
    int_rechecks, int_recheck_missing, recomposed = [], [], None
    all_fixes_ok = any_blocking and all([fixes[i] != None and fixes[i]["status"] == "ok" for i in targeted])
    if all_fixes_ok:
        phase("recheck")
        recomposed = compose_tree([fixes[i] for i in targeted])
        raisers = [m for m in members if m["label"] in raising_all]
        prompt = _integrated_recheck_prompt(ok_indices, blocking, composed, recomposed, targeted, fixes, rubrics)
        mins = [[prompt + "\n\nYou are the " + m["role"] + ".", m["model"], m["effort"], "recheck-integrated-" + m["label"], ""] for m in raisers]
        cvalues = parallel([_agent_thunk(m[0], m[1], m[2], RECHECK_SCHEMA, m[3], m[4], recomposed["commit"]) for m in mins])
        for j in range(len(raisers)):
            m = raisers[j]
            int_rechecks.append({"model": m["model"], "value": cvalues[j]})
            if cvalues[j] == None:
                int_recheck_missing.append(m["label"])
            for i in ok_indices:
                rechecks[i].append({"model": m["model"], "value": cvalues[j]})
                if cvalues[j] == None:
                    recheck_missing[i].append(m["label"])
    # Landing: batch readiness is all-or-nothing. One packet of the composed tree cannot land on its
    # own, so the batch either clears whole (clean R1, or every targeted fix passed and every
    # raising reviewer approved the recomposed tree) or blocks whole.
    approves = [c for c in int_rechecks if c["value"] != None and c["value"]["verdict"] == "approve" and len(c["value"]["unresolved"]) == 0]
    clean = r1_ok and not any_blocking
    recheck_ok = (r1_ok and any_blocking and all_fixes_ok and len(int_rechecks) > 0
        and len(int_recheck_missing) == 0 and len(approves) == len(int_rechecks))
    batch_cleared = clean or recheck_ok
    entries, ready, blocked, changed = [], [], [], []
    for i in range(n):
        pid = packets[i]["id"]
        final = fixes[i] if fixes[i] != None else receipts[i]
        status = "ready" if i in ok_indices and batch_cleared else "blocked"
        (ready if status == "ready" else blocked).append(pid)
        if final["status"] == "ok":
            changed.append([pid, final["changed_files"]])
        if status == "ready":
            block_reason = None
        elif i not in ok_indices:
            block_reason = "implement_failed"
        elif not r1_ok:
            block_reason = "reviewer_failed"
        elif len(blocking[i]) > 0 and all_fixes_ok:
            block_reason = "recheck_unresolved"
        elif len(blocking[i]) > 0:
            block_reason = "blocking_findings"
        else:
            block_reason = "integrated_blocked"
        # The composed tree is ONE review, so its adjudicated gate is reported once at the top
        # level; each packet's entry keeps its own blocking/backlog slice of that gate.
        entries.append({"id": pid, "status": status, "initial_receipt": receipts[i], "final_receipt": final,
            "reviews": reviews[i], "blocking_findings": blocking[i], "backlog_findings": backlog[i],
            "fixed": fixes[i] != None, "rechecks": rechecks[i],
            "missing_members": missing[i] + recheck_missing[i], "inconsistent_members": inconsistent[i],
            "block_reason": block_reason})
    overlaps = overlap_pairs(changed)
    return {"packets": entries, "ready": ready, "blocked": blocked, "overlaps": overlaps,
        "review_scope": "integrated", "review_gate": batch_gates,
        "composition": recomposed if recomposed != None else composed}
