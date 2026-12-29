# Race workflow: a best-of-N implementation race with a blind frontier judge.
# Every arm runs the same brief in its own isolated worktree (implement()
# with allow_overlap=True, so arms may share paths), then one read-only judge
# inspects every passing arm's actual diff and picks the winner.
#
# artifact_dir must be ignored or excluded from git (for example
# .vibe-council/ in .git/info/exclude): drover's checkout pin counts
# untracked files that are not ignored, so artifacts written inside the
# reviewed checkout would change the pin and stop the run. When set, the
# judge's report is saved as <artifact_dir>/judge.md.
#
# args: prompt (required shared implementation brief). paths, checks,
# ignore_globs: optional top-level defaults every arm inherits. default_model,
# default_effort: optional defaults for the arms and the judge. arms:
# non-empty list of {id, model?, effort?, prompt_suffix?, paths?, checks?,
# ignore_globs?}; ids are unique and non-empty, and every arm must resolve to
# a non-empty model, paths and checks. judge: required {model, effort?,
# role?, contract?}; effort inherits default_effort when omitted.
# artifact_dir: optional; saves <dir>/judge.md.
#
# The JSON schema is deliberately NOT rendered into the prompt (PD3): the
# herder backend's brief contract (internal/herder/brief.go renderBrief)
# appends it whenever agent() is called with schema=..., so JUDGE_SCHEMA
# below is the single source of truth and goes straight to agent().
#
# Output: {"arms": [{"id", "receipt"}], "passed": [id], "failed": [id],
# "winner": id or None, "judge": value or None, "judge_artifact": path or
# None}. winner is None when no arm passed, when the judge returned no value,
# or when the judge picked an arm that did not pass, so downstream landing
# fails closed.
JUDGE_SCHEMA = {
    "type": "object",
    "properties": {
        "winner": {"type": "string"}, "ranking": {"type": "array", "items": {"type": "string"}},
        "summary": {"type": "string"}, "reasons": {"type": "object"},
    },
    "required": ["winner", "ranking", "summary"],
}

# _check_path mirrors the engine's checkRelPath exactly so an invalid arm
# fails here, before any launch (same rule as wave.star).
def _check_path(pid, p):
    if not p:
        fail("race: arm " + pid + " has an empty path")
    if p.startswith("/"):
        fail("race: arm " + pid + " path " + p + " is absolute")
    q = p[:-1] if p.endswith("/") else p
    for seg in q.split("/"):
        if seg == "" or seg == "." or seg == "..":
            fail("race: arm " + pid + " path " + p + " has a bad segment " + seg)

# _check_name keeps arm ids out of artifact paths and call labels: filepath.Join
# cleans "/", "\\", ".." and NUL away, so distinct raw ids could otherwise
# normalize to the same destination.
def _check_name(aid):
    for bad in ["/", "\\", "..", "\x00"]:
        if bad in aid:
            fail("race: arm id " + aid + " contains a forbidden path character")

def _resolve_arms():
    prompt = args.get("prompt")
    if not prompt:
        fail("race: args needs a non-empty prompt")
    arms = args.get("arms")
    if not arms:
        fail("race: args needs a non-empty arms list")
    judge = args.get("judge")
    if judge == None or not judge.get("model"):
        fail("race: args needs a judge with a non-empty model")
    default_model = args.get("default_model")
    default_effort = args.get("default_effort") or ""
    seen = {}
    resolved = []
    for a in arms:
        aid = a.get("id")
        if not aid:
            fail("race: every arm needs an id")
        _check_name(aid)
        if aid in seen:
            fail("race: duplicate arm id " + aid)
        seen[aid] = True
        model = a.get("model") or default_model
        if not model:
            fail("race: arm " + aid + " has no model and no default_model")
        paths = a.get("paths") or args.get("paths")
        if not paths:
            fail("race: arm " + aid + " needs a non-empty paths list")
        checks = a.get("checks") or args.get("checks")
        if not checks:
            fail("race: arm " + aid + " needs a non-empty checks list")
        for p in paths:
            _check_path(aid, p)
        for c in checks:
            if not c:
                fail("race: arm " + aid + " has an empty check")
        globs = a.get("ignore_globs") or args.get("ignore_globs") or []
        for g in globs:
            if not g:
                fail("race: arm " + aid + " has an empty ignore_globs entry")
        suffix = a.get("prompt_suffix") or ""
        resolved.append({
            "id": aid,
            "model": model,
            "effort": a.get("effort") or default_effort,
            "prompt": prompt + ("\n\n" + suffix if suffix else ""),
            "paths": paths,
            "checks": checks,
            "ignore_globs": globs,
        })
    return resolved, judge, default_effort

def _arm_thunk(a):
    return lambda: implement(a["prompt"], model=a["model"], effort=a["effort"],
        paths=a["paths"], checks=a["checks"], ignore_globs=a["ignore_globs"],
        label=a["id"], allow_overlap=True)

def main():
    arms, judge, default_effort = _resolve_arms()
    plan(["race", "judge?"])
    phase("race")
    receipts = parallel([_arm_thunk(a) for a in arms])
    entries = []
    passed = []
    failed = []
    for i in range(len(arms)):
        r = receipts[i]
        entries.append({"id": arms[i]["id"], "receipt": r})
        if r["status"] == "ok":
            passed.append(arms[i]["id"])
        else:
            failed.append(arms[i]["id"])
    winner = None
    judge_val = None
    judge_artifact = None
    if len(passed) > 0:
        phase("judge")
        artifact_dir = args.get("artifact_dir") or ""
        artifact = artifact_dir + "/judge.md" if artifact_dir else ""
        judge_artifact = artifact or None
        blocks = [
            "You are the blind judge of an implementation race. Read-only: edit no file in any worktree.",
            "The shared task brief was:\n\n" + args["prompt"],
            "Inspect the actual diff of every passing arm in its own worktree (git -C <worktree> diff <base_sha>, plus the untracked files listed under Changed files), compare correctness, simplicity and test quality, and pick the best arm. Your winner must be the id of one of the passing arms listed below.",
        ]
        if judge.get("role"):
            blocks.append("You are the " + judge["role"] + ".")
        if judge.get("contract"):
            blocks.append(judge["contract"])
        for i in range(len(arms)):
            r = receipts[i]
            if r["status"] != "ok":
                continue
            blocks.append("\n".join([
                "Arm " + arms[i]["id"] + ":",
                "Worktree: " + r["worktree"],
                "Base SHA: " + r["base_sha"],
                "Changed files: " + ", ".join(r["changed_files"]),
                "Checks: " + str(r["checks"]),
            ]))
        judge_val = agent("\n\n".join(blocks), model=judge["model"],
            effort=judge.get("effort") or default_effort, schema=JUDGE_SCHEMA,
            label="judge", artifact=artifact)
        if judge_val != None:
            w = judge_val.get("winner")
            if w != None and w in passed:
                winner = w
    return {
        "arms": entries,
        "passed": passed,
        "failed": failed,
        "winner": winner,
        "judge": judge_val,
        "judge_artifact": judge_artifact,
    }
