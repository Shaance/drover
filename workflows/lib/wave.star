# Wave library module: the composable run_wave(cfg) implementation.
# Load with: load("@drover/wave", "run_wave")
#
# Pure module: no args, no plan(), no main(). run_wave takes an explicit
# config dict (the same shape as the standalone workflow's args) and never
# reads the module global args. The runnable workflows/wave.star is a thin
# entrypoint that declares plan(...) inside main() and returns
# run_wave(args); composing workflows load this module directly and declare
# their own plan().
#
# cfg shape: packets, default_model, default_effort, default_checks,
# default_ignore_globs, phase, review: see workflows/wave.star. The flat
# single-packet one-liner is accepted here too: prompt and paths
# (required), plus optional checks, ignore_globs, model, effort,
# commit_message and id (default "packet"), normalized into a 1-element
# packets list at the top of _validate before any implement() dispatch. Flat
# keys never mix with packets.
#
load("@drover/lib", "check_path", "check_name", "overlap")

FLAT_KEYS = ["prompt", "paths", "checks", "ignore_globs", "id", "model", "effort", "commit_message"]

# _flat_packets resolves `run_wave`'s flat single-packet one-liner (Friction
# #2) into the 1-element packets list the manifest form takes, so every
# validation and dispatch path is shared. prompt and paths are required;
# id defaults to "packet" and the rest fall through to the top-level
# defaults exactly as a packets entry's omitted fields do.
def _flat_packets(cfg):
    prompt = cfg.get("prompt")
    if type(prompt) != "string" or not prompt:
        fail("wave: args needs a non-empty packets list or a flat prompt")
    pid = cfg.get("id")
    if pid == None:
        pid = "packet"
    elif type(pid) != "string" or not pid:
        fail("wave: args.id must be a non-empty string")
    p = {"id": pid, "prompt": prompt, "paths": cfg.get("paths")}
    for k in ["checks", "ignore_globs", "model", "effort", "commit_message"]:
        if k in cfg:
            p[k] = cfg[k]
    return [p]

def _resolve_packets(cfg):
    flat = [k for k in FLAT_KEYS if k in cfg]
    if "packets" in cfg:
        if flat:
            fail("wave: flat keys (" + ", ".join(flat) + ") cannot be mixed with packets; pass either packets or a flat prompt")
        return cfg.get("packets")
    return _flat_packets(cfg)

def _validate(cfg):
    # The flat one-liner is normalized into a 1-element packets list here,
    # before any implement() dispatch, so both shapes share one validation
    # and dispatch path. Returns the normalized packets so run_wave never
    # resolves them twice. Each packet's model is resolved here too (packet
    # model or default_model), so validate() and run_wave share one source
    # of truth for the "no model" failure.
    packets = _resolve_packets(cfg)
    review = cfg.get("review")
    default_checks = cfg.get("default_checks")
    default_globs = cfg.get("default_ignore_globs") or []
    default_model = cfg.get("default_model")
    if default_checks != None:
        if not default_checks:
            fail("wave: default_checks must be a non-empty list")
        for c in default_checks:
            if not c:
                fail("wave: default_checks has an empty check")
    if not packets:
        fail("wave: args needs a non-empty packets list")
    seen = {}
    for p in packets:
        pid = p.get("id")
        if not pid:
            fail("wave: every packet needs an id")
        check_name("wave", "packet id", pid)
        if pid in seen:
            fail("wave: duplicate packet id " + pid)
        seen[pid] = True
        if not p.get("prompt"):
            fail("wave: packet " + pid + " needs a prompt")
        if not p.get("paths"):
            fail("wave: packet " + pid + " needs a non-empty paths list")
        if not (p.get("model") or default_model):
            fail("wave: packet " + pid + " has no model and no default_model")
        checks = p.get("checks") or default_checks
        if not checks:
            fail("wave: packet " + pid + " needs a non-empty checks list")
        for path in p["paths"]:
            check_path("wave", "packet " + pid, path)
        for c in checks:
            if not c:
                fail("wave: packet " + pid + " has an empty check")
        for g in p.get("ignore_globs") or default_globs:
            if not g:
                fail("wave: packet " + pid + " has an empty ignore_globs entry")
    # Pairwise-disjoint paths across the packets that do not allow overlap.
    reserved = []
    for p in packets:
        if p.get("allow_overlap"):
            continue
        for path in p["paths"]:
            for rid, rpath in reserved:
                if overlap(path, rpath):
                    fail("wave: packet " + p["id"] + " path " + path + " overlaps packet " + rid + " path " + rpath + " (give each packet disjoint paths or pass allow_overlap=True to race them)")
            reserved.append([p["id"], path])
    if review != None:
        members = review.get("members")
        if not members:
            fail("wave: review needs a non-empty members list")
        models = {}
        for m in members:
            if not m.get("model"):
                fail("wave: every review member needs a model")
            check_name("wave", "review member model", m["model"])
            if m["model"] in models:
                fail("wave: duplicate review member model " + m["model"])
            models[m["model"]] = True
    return packets

# _collect_models returns every (model, effort) pair the validated cfg will
# dispatch: each packet's resolved model and effort (packet model/effort or
# the defaults) plus every review member's model and effort, deduplicated in
# first-seen order. Used by validate_wave so the checked pairs never drift
# from dispatch.
def _collect_models(cfg, packets):
    default_model = cfg.get("default_model")
    default_effort = cfg.get("default_effort") or ""
    pairs = []
    for p in packets:
        pair = [p.get("model") or default_model, p.get("effort") or default_effort]
        if pair not in pairs:
            pairs.append(pair)
    review = cfg.get("review")
    if review != None:
        for member in review.get("members") or []:
            pair = [member.get("model"), member.get("effort") or ""]
            if pair not in pairs:
                pairs.append(pair)
    return pairs

# _model_entries renders collected [model, effort] pairs for a validate()
# hook's "models" list: a {"model", "effort"} dict when an effort is
# specified, a bare model name string when it is empty, so drover run --check
# resolves the exact (model, effort) pairs the run will dispatch.
def _model_entries(pairs):
    return [{"model": m, "effort": e} if e else m for m, e in pairs]

# validate_wave is the public preflight hook for the thin workflows/wave.star
# entrypoint: it runs the same _validate as run_wave (one source of truth)
# and returns the model aliases to resolve plus a one-line summary. Pure: no
# flow builtins, safe inside drover run --check.
def validate_wave(cfg):
    packets = _validate(cfg)
    return {"models": _model_entries(_collect_models(cfg, packets)), "summary": "wave: " + str(len(packets)) + " packet(s) valid"}

def _implement_thunk(p, model, effort, checks, globs):
    return lambda: implement(
        p["prompt"],
        model = model,
        effort = effort,
        paths = p["paths"],
        checks = checks,
        ignore_globs = globs,
        label = p["id"],
        allow_overlap = p.get("allow_overlap") or False,
        allow_fallback = True,
    )

def _review_thunk(pid, prompt, member, artifact):
    label = "review-" + pid + "-" + member["model"]
    return lambda: agent(
        prompt,
        model = member["model"],
        effort = member.get("effort") or "",
        label = label,
        artifact = artifact,
    )

def run_wave(cfg):
    p = cfg.get("phase") or "implement"
    phase(p)
    packets = _validate(cfg)
    review = cfg.get("review")
    default_checks = cfg.get("default_checks")
    default_globs = cfg.get("default_ignore_globs") or []
    default_model = cfg.get("default_model")
    default_effort = cfg.get("default_effort") or ""
    thunks = []
    for pkt in packets:
        model = pkt.get("model") or default_model
        thunks.append(_implement_thunk(pkt, model, pkt.get("effort") or default_effort,
            pkt.get("checks") or default_checks, pkt.get("ignore_globs") or default_globs))
    results = parallel(thunks)
    entries = []
    passed = []
    failed = []
    changed = []
    for i in range(len(packets)):
        r = results[i]
        pid = packets[i]["id"]
        entries.append({"id": pid, "receipt": r})
        if r["status"] == "ok":
            passed.append(pid)
            changed.append([pid, r["changed_files"]])
        else:
            failed.append(pid)
    overlaps = []
    for i in range(len(changed)):
        for j in range(i + 1, len(changed)):
            shared = [f for f in changed[i][1] if f in changed[j][1]]
            if shared:
                overlaps.append({"packets": [changed[i][0], changed[j][0]], "files": shared})
    reviews = []
    if review != None:
        members = review["members"]
        contract = review.get("contract") or ""
        artifact_dir = review.get("artifact_dir") or ""
        phase("review")
        # One fixed slot per (packet, member) pair in packet order, with a
        # no-op thunk for each member of a failed packet: a single flat
        # parallel() reviews every passing packet at once and keeps each
        # review's call-tree position stable, so a packet that recovers on
        # resume fills its own slots without shifting any sibling's
        # journaled review keys (the ship.star C3 pattern).
        slots = []
        for i in range(len(packets)):
            r = results[i]
            pid = packets[i]["id"]
            if r["status"] != "ok":
                for m in members:
                    slots.append(lambda: None)
                continue
            blocks = [
                "Read-only review of packet " + pid + ": edit no files.",
                "Worktree: " + r["worktree"],
                "Base SHA: " + r["base_sha"],
                "Changed files: " + ", ".join(r["changed_files"]),
                "Checks: " + str(r["checks"]),
            ]
            if contract:
                blocks.append(contract)
            prompt = "\n".join(blocks)
            for m in members:
                role = m.get("role") or "Reviewer"
                artifact = ""
                if artifact_dir:
                    artifact = artifact_dir + "/" + pid + "-" + m["model"] + ".md"
                slots.append(_review_thunk(pid, prompt + "\n\nYou are the " + role + ".", m, artifact))
        refs = parallel(slots)
        k = 0
        for i in range(len(packets)):
            r = results[i]
            if r["status"] != "ok":
                k += len(members)
                continue
            pid = packets[i]["id"]
            reviews.append({
                "id": pid,
                "worktree": r["worktree"],
                "reviews": [
                    {"model": members[j]["model"], "role": members[j].get("role") or "Reviewer", "value": refs[k + j]}
                    for j in range(len(members))
                ],
            })
            k += len(members)
    return {
        "packets": entries,
        "passed": passed,
        "failed": failed,
        "overlaps": overlaps,
        "reviews": reviews,
    }
