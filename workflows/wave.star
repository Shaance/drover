# Wave workflow: a manifest-driven parallel implementation wave. Each packet
# is one worktree-isolated implement() call verified through herder verify;
# packets run in one parallel() fan-out, and an optional read-only cross-model
# review stage runs on every passing packet's worktree afterwards.
#
# args: packets: non-empty list of {id, prompt, model?, effort?, paths,
# checks?, ignore_globs?, allow_overlap?}. Omitted model/effort inherit the
# top-level default_model/default_effort; omitted checks/ignore_globs inherit
# the top-level default_checks/default_ignore_globs (default_checks must be a
# non-empty list of non-empty strings when given). phase: optional fan-out phase name
# (default "implement"). review: optional {members: [{model, effort?, role?}],
# contract?, artifact_dir?}; after the wave, each passing packet gets a
# "review" phase parallel() of read-only agent() calls, one per member, with
# the packet's worktree path, changed files and check results in the prompt.
# artifact_dir, when set, saves each review as <dir>/<packet>-<model>.md (it
# must be ignored or excluded from git: drover's checkout pin counts untracked
# files that are not ignored).
#
# Upfront validation (before any implement() dispatch): non-empty packets,
# unique ids, non-empty paths and checks per packet, and pairwise-disjoint
# paths across every packet that does not pass allow_overlap=True (those
# packets race and are exempt, enabling best-of-N races).
#
# Output: {"packets": [{"id", "receipt"}], "passed": [id], "failed": [id],
# "overlaps": [{"packets": [a, b], "files": [...]}], "reviews": [...]}
# receipt is implement()'s uniform dict; overlaps is the pure-Starlark
# changed_files intersection across passing packets (writers leave
# uncommitted edits on detached worktrees, so scripts intersect the reported
# files directly: zero git calls in Starlark).

def _norm(p):
    return p.rstrip("/")

def _overlap(a, b):
    a = _norm(a)
    b = _norm(b)
    return a == b or b.startswith(a + "/") or a.startswith(b + "/")

# _check_path mirrors the engine's checkRelPath exactly so an invalid manifest
# fails here, before any launch: relative, no leading slash, no empty, "." or
# ".." segment. A single trailing "/" on a directory path is allowed (the
# engine normalizes it away); a doubled one still leaves an empty segment.
def _check_path(pid, p):
    if not p:
        fail("wave: packet " + pid + " has an empty path")
    if p.startswith("/"):
        fail("wave: packet " + pid + " path " + p + " is absolute")
    q = p[:-1] if p.endswith("/") else p
    for seg in q.split("/"):
        if seg == "" or seg == "." or seg == "..":
            fail("wave: packet " + pid + " path " + p + " has a bad segment " + seg)

def _validate(packets, review, default_checks, default_globs):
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
        if pid in seen:
            fail("wave: duplicate packet id " + pid)
        seen[pid] = True
        if not p.get("prompt"):
            fail("wave: packet " + pid + " needs a prompt")
        if not p.get("paths"):
            fail("wave: packet " + pid + " needs a non-empty paths list")
        checks = p.get("checks") or default_checks
        if not checks:
            fail("wave: packet " + pid + " needs a non-empty checks list")
        for path in p["paths"]:
            _check_path(pid, path)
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
                if _overlap(path, rpath):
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
            if m["model"] in models:
                fail("wave: duplicate review member model " + m["model"])
            models[m["model"]] = True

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

def main():
    p = args.get("phase") or "implement"
    if not p.endswith("?"):
        plan([p] if p == "review" else [p, "review?"])
    phase(p)
    packets = args.get("packets")
    review = args.get("review")
    default_checks = args.get("default_checks")
    default_globs = args.get("default_ignore_globs") or []
    _validate(packets, review, default_checks, default_globs)
    default_model = args.get("default_model")
    default_effort = args.get("default_effort") or ""
    thunks = []
    for p in packets:
        model = p.get("model") or default_model
        if not model:
            fail("wave: packet " + p["id"] + " has no model and no default_model")
        thunks.append(_implement_thunk(p, model, p.get("effort") or default_effort,
            p.get("checks") or default_checks, p.get("ignore_globs") or default_globs))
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
