# Debate workflow: a two-round blind debate with an optional synthesizer.
# Round 1 collects every member's independent position in parallel; Round 2
# (cross-examination) gives each member only the OTHER members' Round 1
# positions to challenge; an optional synthesizer then reads both rounds and
# produces the final synthesis.
#
# artifact_dir must be ignored or excluded from git (for example
# .vibe-council/ in .git/info/exclude): drover's checkout pin counts
# untracked files that are not ignored, so artifacts written inside the
# reviewed checkout would change the pin and stop the run. When set, drover
# saves <dir>/r1-<label>.md and <dir>/r2-<label>.md per member and
# <dir>/synthesis.md for the synthesizer.
#
# args: prompt (inline brief text) or brief_path (repo-relative path each
# member reads in the checkout); at least one required, both may be given.
# default_effort: optional effort inherited by every member and the
# synthesizer that omits effort. members: list of at least 2 {model, effort?,
# role, label?}; label defaults to model and must be unique. synthesizer:
# optional {model, effort?, role?, contract?, label?}. artifact_dir:
# optional. contract: optional shared read-only instructions appended to
# every prompt. schema: optional JSON schema passed to the synthesizer
# agent() call only; the backend's brief contract renders it into the
# prompt, so this script never duplicates it (PD3).
#
# Output: {"round1": [{"model", "label", "status", "artifact", "value"}],
# "round2": [...], "synthesis": {"model", "label", "status", "artifact",
# "value"} or None}. status is "ok", or "incomplete" when the call returned
# no value; artifact is null when artifact_dir is omitted.
DEFAULT_CONTRACT = "Read-only: do not edit any file. Put the full position in your final message; drover saves it as your artifact."

def brief_section():
    parts = []
    if args.get("prompt"):
        parts.append(args["prompt"])
    if args.get("brief_path"):
        parts.append("Read the brief at " + args["brief_path"] + " in the checkout before answering.")
    if not parts:
        fail("debate: args needs prompt or brief_path")
    return "\n\n".join(parts)

def entry(model, label, artifact, value):
    return {
        "model": model,
        "label": label,
        "status": "ok" if value != None else "incomplete",
        "artifact": artifact or None,
        "value": value,
    }

# _check_name keeps labels out of artifact paths: filepath.Join cleans "/",
# "\\", ".." and NUL away, so distinct raw labels could otherwise normalize to
# the same destination file and overwrite review evidence.
def _check_name(label):
    for bad in ["/", "\\", "..", "\x00"]:
        if bad in label:
            fail("debate: member label " + label + " contains a forbidden path character")

def thunk(prompt, model, effort, schema, label, artifact):
    return lambda: agent(prompt, model=model, effort=effort, schema=schema, label=label, artifact=artifact)

def main():
    plan(["round-1", "round-2", "synthesis?"])
    phase("round-1")
    brief = brief_section()
    members = args.get("members")
    if not members or len(members) < 2:
        fail("debate: args needs at least 2 members")
    default_effort = args.get("default_effort") or ""
    contract = args.get("contract") or DEFAULT_CONTRACT
    artifact_dir = args.get("artifact_dir") or ""
    syn = args.get("synthesizer")
    labels = {}
    seen_artifacts = {}
    meta = []
    for m in members:
        if not m.get("model") or not m.get("role"):
            fail("debate: every member needs model and role")
        label = m.get("label") or m["model"]
        _check_name(label)
        if label in labels:
            fail("debate: duplicate member label " + label)
        labels[label] = True
        a1 = artifact_dir + "/r1-" + label + ".md" if artifact_dir else ""
        a2 = artifact_dir + "/r2-" + label + ".md" if artifact_dir else ""
        for a in [a1, a2]:
            if a:
                if a in seen_artifacts:
                    fail("debate: duplicate artifact path " + a)
                seen_artifacts[a] = True
        meta.append([m, label, a1, a2, m.get("effort") or default_effort])
    syn_meta = None
    if syn != None:
        if not syn.get("model"):
            fail("debate: synthesizer needs a non-empty model")
        syn_label = syn.get("label") or syn["model"]
        syn_artifact = ""
        if artifact_dir:
            if syn_label in labels:
                fail("debate: synthesizer label " + syn_label + " collides with a member label")
            syn_artifact = artifact_dir + "/synthesis.md"
            if syn_artifact in seen_artifacts:
                fail("debate: duplicate artifact path " + syn_artifact)
            seen_artifacts[syn_artifact] = True
        syn_meta = [syn, syn_label, syn_artifact, syn.get("effort") or default_effort]
    # Round 1: blind independent positions.
    thunks = []
    for m, label, a1, a2, effort in meta:
        prompt = "\n\n".join([
            "You are a member of a structured two-round debate.",
            "Role: " + m["role"],
            brief,
            contract,
            "Round 1: state your independent position on the brief. You cannot see the other members' positions yet.",
        ])
        thunks.append(thunk(prompt, m["model"], effort, None, "r1-" + label, a1))
    r1 = parallel(thunks)
    # Round 2: cross-examination on the OTHER members' positions only.
    phase("round-2")
    thunks = []
    for i in range(len(meta)):
        m, label, a1, a2, effort = meta[i]
        blocks = [
            "You are a member of a structured two-round debate.",
            "Role: " + m["role"],
            brief,
            contract,
            "Round 2 (cross-examination): below are the OTHER members' Round 1 positions. Challenge the weakest assumptions, concede the stronger counterpoints, and state your updated recommendation.",
        ]
        for j in range(len(meta)):
            if j == i:
                continue
            om, olabel = meta[j][0], meta[j][1]
            if r1[j] == None:
                blocks.append(olabel + " (" + om["role"] + "): no position (Round 1 incomplete)")
            else:
                blocks.append(olabel + " (" + om["role"] + "):\n" + str(r1[j]))
        thunks.append(thunk("\n\n".join(blocks), m["model"], effort, None, "r2-" + label, a2))
    r2 = parallel(thunks)
    synthesis = None
    if syn_meta != None:
        syn, syn_label, syn_artifact, syn_effort = syn_meta
        phase("synthesis")
        blocks = [
            "You are the synthesizer of a structured two-round debate.",
            brief,
            syn.get("contract") or contract,
            "Below are every member's Round 1 position and Round 2 cross-examination. Produce the final synthesis.",
        ]
        if syn.get("role"):
            blocks.append("Role: " + syn["role"])
        for i in range(len(meta)):
            m, label = meta[i][0], meta[i][1]
            blocks.append("Round 1, " + label + " (" + m["role"] + "): " + (str(r1[i]) if r1[i] != None else "no position (incomplete)"))
            blocks.append("Round 2, " + label + " (" + m["role"] + "): " + (str(r2[i]) if r2[i] != None else "no position (incomplete)"))
        value = agent("\n\n".join(blocks), model=syn["model"], effort=syn_effort,
            schema=args.get("schema"), label=syn_label, artifact=syn_artifact)
        synthesis = entry(syn["model"], syn_label, syn_artifact, value)
    round1 = [entry(meta[i][0]["model"], meta[i][1], meta[i][2], r1[i]) for i in range(len(meta))]
    round2 = [entry(meta[i][0]["model"], meta[i][1], meta[i][3], r2[i]) for i in range(len(meta))]
    return {"round1": round1, "round2": round2, "synthesis": synthesis}
