# Race workflow: a best-of-N implementation race with a blind frontier judge.
# Every arm runs the same brief in its own isolated worktree (implement()
# with allow_overlap=True, so arms may share paths), then one read-only judge
# inspects every passing arm's actual diff and picks the winner.
#
# Composable: load("@drover/race", "run_race") exports run_race(cfg), which
# takes an explicit config dict (the same shape as args) and never reads the
# module global args. main() is the thin standalone wrapper: run_race(args).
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
# Fixed-slot replay stability: the judge stage always runs as ONE parallel()
# call with exactly one slot — the judge thunk when any arm passed, a no-op
# thunk otherwise — so the judge's call-tree position (and every downstream
# call's replay key) never shifts when a failed arm recovers on resume and
# the judge stage activates. Composing run_race before run_debate is safe.
#
# Output: {"arms": [{"id", "receipt"}], "passed": [id], "failed": [id],
# "winner": id or None, "judge": value or None, "judge_artifact": path or
# None}. winner is None when no arm passed, when the judge returned no value,
# or when the judge picked an arm that did not pass, so downstream landing
# fails closed.
load("@drover/lib", "check_path", "check_name")

JUDGE_SCHEMA = {
    "type": "object",
    "properties": {
        "winner": {"type": "string"}, "ranking": {"type": "array", "items": {"type": "string"}},
        "summary": {"type": "string"}, "reasons": {"type": "object"},
    },
    "required": ["winner", "ranking", "summary"],
}

def _resolve_arms(cfg):
    prompt = cfg.get("prompt")
    if not prompt:
        fail("race: args needs a non-empty prompt")
    arms = cfg.get("arms")
    if not arms:
        fail("race: args needs a non-empty arms list")
    judge = cfg.get("judge")
    if judge == None or not judge.get("model"):
        fail("race: args needs a judge with a non-empty model")
    default_model = cfg.get("default_model")
    default_effort = cfg.get("default_effort") or ""
    seen = {}
    resolved = []
    for a in arms:
        aid = a.get("id")
        if not aid:
            fail("race: every arm needs an id")
        check_name("race", "arm id", aid)
        if aid in seen:
            fail("race: duplicate arm id " + aid)
        seen[aid] = True
        model = a.get("model") or default_model
        if not model:
            fail("race: arm " + aid + " has no model and no default_model")
        paths = a.get("paths") or cfg.get("paths")
        if not paths:
            fail("race: arm " + aid + " needs a non-empty paths list")
        checks = a.get("checks") or cfg.get("checks")
        if not checks:
            fail("race: arm " + aid + " needs a non-empty checks list")
        for p in paths:
            check_path("race", "arm " + aid, p)
        for c in checks:
            if not c:
                fail("race: arm " + aid + " has an empty check")
        globs = a.get("ignore_globs") or cfg.get("ignore_globs") or []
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

def run_race(cfg):
    arms, judge, default_effort = _resolve_arms(cfg)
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
    # Fixed-slot judge stage: ONE parallel() call site with exactly one
    # slot, always. When no arm passed the slot is a no-op thunk; when any
    # arm passed it is the judge call. The call-tree position
    # (main/parallel1) is identical either way, so a failed arm recovering
    # on resume never shifts the judge's or any downstream call's replay key.
    judge_thunk = lambda: None
    if len(passed) > 0:
        phase("judge")
        artifact_dir = cfg.get("artifact_dir") or ""
        artifact = artifact_dir + "/judge.md" if artifact_dir else ""
        judge_artifact = artifact or None
        blocks = [
            "You are the blind judge of an implementation race. Read-only: edit no file in any worktree.",
            "The shared task brief was:\n\n" + cfg["prompt"],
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
        judge_thunk = lambda: agent("\n\n".join(blocks), model=judge["model"],
            effort=judge.get("effort") or default_effort, schema=JUDGE_SCHEMA,
            label="judge", artifact=artifact)
    judge_val = parallel([judge_thunk])[0]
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

def main():
    return run_race(args)
