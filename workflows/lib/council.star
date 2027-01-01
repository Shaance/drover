# Council library module: the composable run_council(cfg) implementation plus the
# calibrated adjudication helpers that workflows/ship.star shares.
# Load with: load("@drover/council", "run_council")
#
# Pure module: no args, no plan(), no main(). run_council takes an explicit
# config dict (the same shape as the standalone workflow's args) and never
# reads the module global args. The runnable workflows/council.star is a thin
# entrypoint that declares plan(["review", "check?"]) inside main() and
# returns run_council(args); composing workflows load this module directly
# and declare their own plan().
#
# Composition-neutral on purpose: ScriptUsesComposition walks every loaded
# module, so a compose_tree() reference or a base keyword argument here would
# bump a standalone council run from metaVersion 5 to 8. This module stays pure
# review and adjudication logic; composing trees belongs to the workflow that
# composes them (workflows/ship.star).
#
# args (cfg) shape: target, contract, identity (non-empty); members
# (non-empty list of {model, effort, role, family?}); mode ("review"|
# "recheck"), recheck, threat_model, deferred, check, check_mode,
# artifact_dir, check_batch_size, check_all_p1: see workflows/council.star.
#
# Shared surface loaded by workflows/ship.star as well: REVIEW,
# consistent_review, validate_threat_model, validate_deferred,
# deferred_block, calibration_blocks, validate_check_opts, peer_check_thunks,
# collect_peer_checks, adjudicate_findings, alongside run_council and
# validate_council.
load("@drover/lib", "REVIEW_RUBRIC", "model_entries", "with_family")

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
    parts += calibration_blocks(cfg.get("threat_model"), cfg.get("deferred"))
    parts.append(NO_SUITE_RERUN)
    parts.append(APPROVE_WHEN_CLEAN)
    parts.append(_header_rule(cfg))
    return "\n\n".join(parts)
# Verdict discipline shared by the review and recheck prompts: a member that
# found nothing blocking must approve, so a split vote means a real dispute
# rather than a hedged verdict.
APPROVE_WHEN_CLEAN = "When all your findings are non-blocking, your verdict must be approve."
NO_SUITE_RERUN = "Do not re-run the full test suite when a verification receipt is attached; only <5s probes and targeted single-test repros are acceptable."

# consistent_review is the single owner of verdict-vs-findings consistency
# (workflows/REVIEW.md): blocking findings are P0 (always) plus P1 with
# blocking=true, so approve requires zero blocking findings and block /
# changes_requested requires at least one. `check_counts` reconciles a reported
# `counts` object with the findings; it stays opt-in because only council's
# REVIEW schema constrains that object, and a workflow whose schema does not
# (ship's REVIEW_SCHEMA and _integrated_schema) would otherwise index an
# unconstrained reply value.
def consistent_review(r, check_counts=False):
    nb = len([f for f in r["findings"] if f["severity"] == "P0" or (f["severity"] == "P1" and f["blocking"])])
    c = r.get("counts") if check_counts else None
    if c != None:
        p0 = len([f for f in r["findings"] if f["severity"] == "P0"])
        p1 = len([f for f in r["findings"] if f["severity"] == "P1"])
        p2 = len([f for f in r["findings"] if f["severity"] == "P2"])
        if c["p0"] != p0 or c["p1"] != p1 or c["p2"] != p2:
            return False
    if r["verdict"] in ("block", "changes_requested") and nb == 0:
        return False
    return not (r["verdict"] == "approve" and nb > 0)

# deferred_block lists already-adjudicated non-blocking items so a reviewer
# does not re-raise them as blocking unless the change made them reachable.
def deferred_block(deferred):
    lines = ["Already adjudicated non-blocking items (deferred; do NOT re-raise these as blocking unless a new regression makes them reachable or worse):"]
    for d in deferred:
        tag = (d["cid"] + " " if d.get("cid") else "") + (d["severity"] + " " if d.get("severity") else "")
        lines.append("- " + tag + "at " + d["location"] + ": " + d["summary"] + (" (reason: " + d["reason"] + ")" if d.get("reason") else ""))
    return "\n".join(lines)

# calibration_blocks renders the optional review-bar blocks every reviewer and
# checker prompt carries: the threat model that decides whether an observation
# is blocking, then the deferred list. Both are absent by default, so a run
# that never sets them renders no extra prompt text.
def calibration_blocks(threat_model, deferred):
    out = []
    if threat_model:
        out.append("Threat model:\n" + threat_model)
    if deferred:
        out.append(deferred_block(deferred))
    return out

# validate_threat_model refuses a non-string threat model before any dispatch;
# `prefix` names the args path in the error. Never read from disk: the workflow
# takes it as an argument.
def validate_threat_model(prefix, value):
    if value != None and type(value) != "string":
        fail(prefix + ".threat_model must be a string")

# validate_deferred refuses a malformed deferred list before any dispatch.
# Every entry needs a non-empty location and summary; cid, severity and reason
# are optional strings.
def validate_deferred(prefix, deferred):
    if deferred == None:
        return
    if type(deferred) != "list":
        fail(prefix + ".deferred must be a list")
    for d in deferred:
        if type(d) != "dict":
            fail(prefix + ".deferred entry must be a dict")
        if type(d.get("location")) != "string" or not d["location"] or type(d.get("summary")) != "string" or not d["summary"]:
            fail(prefix + ".deferred entry needs a non-empty location and summary")
        for key in ["cid", "severity", "reason"]:
            if d.get(key) != None and type(d[key]) != "string":
                fail(prefix + ".deferred entry " + key + " must be a string")

# validate_check_opts resolves the checker options shared by council and ship:
# check_mode (one of `modes`), the optional boolean check shorthand (true ->
# check_true_mode, false -> "off", refused when it contradicts an explicit
# check_mode in EITHER direction), check_batch_size and check_all_p1. `prefix`
# names the args path in errors; `default_mode` is what an omitted check and
# check_mode resolve to, which is how a workflow keeps peer checking opt-in.
# Returns {"mode", "batch_size", "all_p1"}.
def validate_check_opts(prefix, cfg, default_mode, check_true_mode, modes, default_batch):
    check = cfg.get("check")
    if check != None and type(check) != "bool":
        fail(prefix + ".check must be a boolean")
    if "check_mode" in cfg:
        mode = cfg["check_mode"]
        if type(mode) != "string" or mode not in modes:
            fail(prefix + '.check_mode must be one of "' + '", "'.join(modes) + '"')
        if check == False and mode != "off":
            fail(prefix + '.check=false conflicts with check_mode="' + mode + '"')
        if check == True and mode == "off":
            fail(prefix + '.check=true conflicts with check_mode="off"')
    elif check == None:
        mode = default_mode
    else:
        mode = check_true_mode if check else "off"
    batch_size = cfg.get("check_batch_size")
    if batch_size == None:
        batch_size = default_batch
    elif type(batch_size) != "int" or batch_size < 1 or batch_size > 1000:
        fail(prefix + ".check_batch_size must be a positive integer <= 1000")
    all_p1 = cfg.get("check_all_p1")
    if all_p1 != None and type(all_p1) != "bool":
        fail(prefix + ".check_all_p1 must be a boolean")
    return {"mode": mode, "batch_size": batch_size, "all_p1": all_p1 == True}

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
    parts += calibration_blocks(cfg.get("threat_model"), cfg.get("deferred"))
    parts.append("Prior blocking findings to verify closed:\n" + "\n".join(findings))
    parts.append(NO_SUITE_RERUN)
    parts.append(APPROVE_WHEN_CLEAN)
    parts.append(_header_rule(cfg))
    return "\n\n".join(parts)

# _batch_prompt is the checker prompt for one batch of findings: the caller
# supplies the target context header (council's "Target: <target>", ship's
# packet worktree or composed commit), and `check` carries the threat model and
# deferred list so the checker adjudicates against the same bar as the review.
def _batch_prompt(header, check, chunk):
    lines = ["- " + e["cid"] + " (" + e["severity"] + " at " + e["location"] + "): " + e["summary"] for e in chunk]
    parts = [
        "You are checking findings from a multi-model review council.",
        header,
        "For each finding below, open the cited location and the code paths that reach it, and do not edit any file. Answer upheld only if the code shows the claimed problem, refuted if the code contradicts it, and unverifiable if you cannot decide from the code. Give file:line evidence for your verdict, and set blocking to whether the finding should still block moving forward. Reply with exactly one result per finding id.",
        REVIEW_RUBRIC,
    ]
    parts += calibration_blocks(check["threat_model"], check["deferred"])
    parts.append("Set blocking=true ONLY when the finding meets P0 or P1 blocking=true under the rubric and threat model, naming the production caller and real-world consequence; set blocking=false for rare/speculative/defensive hardening outside the threat model even if the observation is factually accurate.")
    parts.append("Findings:\n" + "\n".join(lines))
    return "\n\n".join(parts)

def _batch_check_schema(cids):
    return {"type": "object", "properties": {"results": {"type": "array", "minItems": len(cids), "maxItems": len(cids), "items": {"type": "object", "properties": {"id": {"type": "string", "enum": cids}, "verdict": {"type": "string", "enum": ["upheld", "refuted", "unverifiable"]}, "blocking": {"type": "boolean"}, "evidence": {"type": "string"}}, "required": ["blocking", "evidence", "id", "verdict"]}}}, "required": ["results"]}

def _review_thunk(prompt, model, effort, artifact):
    if artifact:
        return lambda: agent(prompt, model=model, effort=effort, schema=REVIEW, label=model, artifact=artifact)
    return lambda: agent(prompt, model=model, effort=effort, schema=REVIEW, label=model)

# _batch_thunk is council's dispatch_fn for peer_check_thunks: one
# artifact-free checker call per batch.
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

# _chunk_queue splits one checker's ordered queue into batches, keeping the
# findings' order and capping each batch at check_batch_size.
def _chunk_queue(queue, batch_size):
    return [queue[i:i + batch_size] for i in range(0, len(queue), batch_size)]

# peer_check_thunks plans ONE cross-family check wave and returns the call
# thunks to dispatch, the batch metadata collect_peer_checks reads back, and the
# peers each finding asked for. It is pure: no parallel() and no mutation of any
# captured value, so a caller can run the thunks inside its own fixed parallel()
# slot (ship runs one slot per packet). Every finding must carry cid, severity,
# blocking, location, summary and author (a roster model, whose family decides
# which checkers are eligible); any other field the caller keeps on it (ship's
# reviewer and packet attribution) is never read or written here.
#
# A round is {header, findings, dissenters, lone_author, label}: `header` is the
# prompt's target context, `label` prefixes the batch labels (empty, or the
# packet id so `drover logs --call` stays unambiguous), `dissenters` are the
# author models that asked for changes, `lone_author` names the single dissenter
# whose blocking P1 is double-checked. `check` carries mode, batch_size, all_p1,
# threat_model and deferred. dispatch_fn(prompt, model, effort, schema, label)
# returns the call thunk.
#
# `required` records HOW MANY distinct peer families each finding asked for,
# separate from how many the roster could actually assign: a finding that
# wanted two families but only got one must not be settled by that lone peer.
def peer_check_thunks(round, roster, check, dispatch_fn):
    families = {m["model"]: m["family"] for m in roster}
    queues = {m["model"]: 0 for m in roster}
    batches = {}
    required = {}
    for e in round["findings"]:
        want_peers = _peers_for(check["mode"], e, round["dissenters"], round["lone_author"], check["all_p1"])
        if want_peers == 0:
            continue
        required[e["cid"]] = want_peers
        fam = families.get(e["author"], e["author"])
        first = _pick_checker(roster, queues, fam, None)
        if first == None:
            continue
        second = _pick_checker(roster, queues, fam, first["family"]) if want_peers >= 2 else None
        for t in [t for t in [first, second] if t != None]:
            queues[t["model"]] += 1
            batches.setdefault(t["model"], []).append(e)
    thunks, meta = [], []
    for m in roster:
        for bidx, chunk in enumerate(_chunk_queue(batches.get(m["model"]) or [], check["batch_size"])):
            cids = [e["cid"] for e in chunk]
            label = "check:" + (round["label"] + ":" if round["label"] else "") + m["model"] + ":b" + str(bidx + 1)
            thunks.append(dispatch_fn(_batch_prompt(round["header"], check, chunk), m["model"], m["effort"], _batch_check_schema(cids), label))
            # The metadata carries cids, never the findings themselves: a caller
            # runs the thunks inside parallel(), which freezes everything its
            # thunks capture, and a finding must stay mutable for adjudication.
            meta.append([m["model"], cids])
    return {"thunks": thunks, "meta": meta, "required": required}

# collect_peer_checks folds the settled checker replies into what
# adjudicate_findings needs: the peer count expected per finding cid, the check
# record per cid, and the peer count each finding asked for, gathered by mutating
# none of the caller's findings. A checker that names the same id twice is
# ambiguous, so it decides nothing; an id no assigned peer asked about is
# ignored.
def collect_peer_checks(results, plan, findings):
    meta = plan["meta"]
    by_cid = {}
    for e in findings:
        by_cid[e["cid"]] = True
    expected = {}
    checks = {}
    for model, cids in meta:
        for cid in cids:
            expected[cid] = expected.get(cid, 0) + 1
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
                checks.setdefault(cid, []).append({"by": meta[j][0], "verdict": item["verdict"], "blocking": item["blocking"], "evidence": item["evidence"]})
    return {"expected": expected, "checks": checks, "required": plan["required"]}

# adjudicate_findings folds the collected checker replies into the gate: it
# copies `checks_by_cid` onto each finding (its "checks" list, plus the
# backwards-compatible single "check" record), sets "survives" and "gate", and
# returns the gate dict {status, blocking, backlog, refuted, unchecked} as cid
# lists. `expected` is the peer count per cid collect_peer_checks assigned,
# `required` the count each finding ASKED for (both {} when no checker ran) and
# `base_incomplete` the caller's own round-level failure (a reviewer that never
# answered, contradicted itself, or a check wave that was skipped).
#
# The rules are fail-closed on purpose: retiring a P0 needs two distinct peer
# families to refute it, an unverifiable peer keeps the author's blocking flag, a
# two-peer P1 blocks only when every assigned peer upholds with blocking=true,
# and a finding whose peers fell short of what it asked for is never settled by
# the peers it did get. ANY assigned checker that missed makes the gate
# incomplete: with check_all_p1 a retried checker could promote a non-blocking
# P1 the round already cleared on its author's flag.
def adjudicate_findings(findings, expected, required, checks_by_cid, base_incomplete):
    blocking, backlog, refuted, unchecked = [], [], [], []
    incomplete = base_incomplete
    for e in findings:
        checks = checks_by_cid.get(e["cid"]) or []
        e["checks"] = checks
        exp = expected.get(e["cid"], 0)
        req = required.get(e["cid"], 0)
        # A finding that asked for more distinct peer families than the roster
        # could supply is decided by its author's flag alone, exactly as a P0
        # that only one peer could ever check is.
        short = req > 0 and exp < req
        survives = True
        eff = False
        if e["severity"] == "P0":
            all_refuted = not short and exp >= 2 and len(checks) == exp and all([c["verdict"] == "refuted" for c in checks])
            survives = not all_refuted
            eff = survives
        elif e["severity"] == "P1":
            eff = e["blocking"]
            if short:
                survives = True
                eff = e["blocking"]
            elif exp >= 2:
                if len(checks) < exp:
                    survives = True
                    eff = e["blocking"]
                elif all([c["verdict"] == "refuted" for c in checks]):
                    survives = False
                    eff = False
                elif any([c["verdict"] == "unverifiable" for c in checks]):
                    survives = True
                    eff = e["blocking"]
                else:
                    survives = True
                    eff = all([c["verdict"] == "upheld" and c["blocking"] for c in checks])
            elif checks and checks[0]["verdict"] == "refuted":
                survives = False
                eff = False
            elif checks and checks[0]["verdict"] == "upheld":
                eff = checks[0]["blocking"]
        e["survives"] = survives
        e["gate"] = "refuted" if not survives else ("block" if eff else "backlog")
        e["check"] = checks[0] if len(checks) == 1 else None
        {"block": blocking, "backlog": backlog, "refuted": refuted}[e["gate"]].append(e["cid"])
        if exp > 0 and len(checks) < exp:
            unchecked.append(e["cid"])
            incomplete = True
    status = "incomplete" if incomplete else ("block" if blocking else "pass")
    return {"status": status, "blocking": blocking, "backlog": backlog, "refuted": refuted, "unchecked": unchecked}

def _validate(cfg):
    # Single source of truth for council argument validation, shared by
    # run_council and validate_council. Returns (roster, check, artifact_dir,
    # mode); `check` is the peer-check option dict.
    opts = validate_check_opts("council: args", cfg, "all", "all", ["all", "p0_only", "off", "disputed"], 6)
    # mode defaults to "review" only when absent: an explicit null, "" or
    # non-string is a caller error, not a silent fallback.
    mode = cfg["mode"] if "mode" in cfg else "review"
    if type(mode) != "string" or mode not in ("review", "recheck"):
        fail("council: args.mode must be one of \"review\", \"recheck\"")
    for key in ["target", "contract", "identity"]:
        if not cfg.get(key):
            fail("council: args needs a non-empty " + key)
    validate_threat_model("council: args", cfg.get("threat_model"))
    validate_deferred("council: args", cfg.get("deferred"))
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
    check = {"mode": opts["mode"], "batch_size": opts["batch_size"], "all_p1": opts["all_p1"],
        "threat_model": cfg.get("threat_model") or "", "deferred": cfg.get("deferred") or []}
    return roster, check, cfg.get("artifact_dir") or "", mode

# validate_council is the public preflight hook for the thin
# workflows/council.star entrypoint: it runs the same _validate as
# run_council (one source of truth) and returns the member (model, effort)
# pairs to resolve plus a one-line summary. Pure: no flow builtins.
def validate_council(cfg):
    roster, check, artifact_dir, mode = _validate(cfg)
    models = model_entries([(m["model"], m["effort"]) for m in roster])
    return {"models": models, "summary": "council: " + str(len(roster)) + " member(s) valid"}

def run_council(cfg):
    roster, check, artifact_dir, mode = _validate(cfg)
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
    for i, m in enumerate(roster):
        r = reviews[i]
        if r == None:
            member_entries.append({"model": m["model"], "status": "review_incomplete", "consistent": False, "artifact": artifacts[i] or None})
            continue
        member_entries.append({"model": m["model"], "status": "ok", "verdict": r["verdict"], "counts": r["counts"], "consistent": consistent_review(r, True), "artifact": artifacts[i] or None})
        for f in r["findings"]:
            findings.append({"author": m["model"], "id": f["id"], "cid": "C" + str(len(findings) + 1), "severity": f["severity"], "location": f["location"], "summary": f["summary"], "blocking": f["blocking"]})
    expected, required, checks_by_cid = {}, {}, {}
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
    if check["mode"] != "off" and review_incomplete:
        parallel([])
    if check["mode"] != "off" and not review_incomplete:
        phase("check")
        rd = {"header": "Target: " + cfg["target"], "findings": findings, "label": "",
            "dissenters": [me["model"] for me in dissenters], "lone_author": lone_author}
        plan = peer_check_thunks(rd, roster, check, _batch_thunk)
        collected = collect_peer_checks(parallel(plan["thunks"]), plan, findings)
        expected, required, checks_by_cid = collected["expected"], collected["required"], collected["checks"]
    incomplete = any([me["status"] != "ok" or me.get("verdict") == "review_incomplete" or not me["consistent"] for me in member_entries])
    return {"members": member_entries, "findings": findings,
        "gate": adjudicate_findings(findings, expected, required, checks_by_cid, incomplete)}
