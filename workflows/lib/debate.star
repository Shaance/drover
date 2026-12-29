# Debate library module: the composable run_debate(cfg) implementation.
# Load with: load("@drover/debate", "run_debate")
#
# Pure module: no args, no plan(), no main(). run_debate takes an explicit
# config dict (the same shape as the standalone workflow's args) and never
# reads the module global args. The runnable workflows/debate.star is a thin
# entrypoint that declares plan(["round-1", "round-2", "synthesis?"]) inside
# main() and returns run_debate(args); composing workflows load this module
# directly and declare their own plan().
#
# cfg shape: prompt, brief_path, default_effort, members, synthesizer,
# artifact_dir, contract, schema: see workflows/debate.star.
#
load("@drover/lib", "check_name")

DEFAULT_CONTRACT = "Read-only: do not edit any file. Put the full position in your final message; drover saves it as your artifact."

def _brief_section(cfg):
    parts = []
    if cfg.get("prompt"):
        parts.append(cfg["prompt"])
    if cfg.get("brief_path"):
        parts.append("Read the brief at " + cfg["brief_path"] + " in the checkout before answering.")
    if not parts:
        fail("debate: args needs prompt or brief_path")
    return "\n\n".join(parts)

def _entry(model, label, artifact, value):
    return {
        "model": model,
        "label": label,
        "status": "ok" if value != None else "incomplete",
        "artifact": artifact or None,
        "value": value,
    }

def _thunk(prompt, model, effort, schema, label, artifact):
    return lambda: agent(prompt, model=model, effort=effort, schema=schema, label=label, artifact=artifact)

def run_debate(cfg):
    phase("round-1")
    brief = _brief_section(cfg)
    members = cfg.get("members")
    if not members or len(members) < 2:
        fail("debate: args needs at least 2 members")
    default_effort = cfg.get("default_effort") or ""
    contract = cfg.get("contract") or DEFAULT_CONTRACT
    artifact_dir = cfg.get("artifact_dir") or ""
    syn = cfg.get("synthesizer")
    labels = {}
    seen_artifacts = {}
    meta = []
    for m in members:
        if not m.get("model") or not m.get("role"):
            fail("debate: every member needs model and role")
        label = m.get("label") or m["model"]
        check_name("debate", "member label", label)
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
        thunks.append(_thunk(prompt, m["model"], effort, None, "r1-" + label, a1))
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
        thunks.append(_thunk("\n\n".join(blocks), m["model"], effort, None, "r2-" + label, a2))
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
            schema=cfg.get("schema"), label=syn_label, artifact=syn_artifact)
        synthesis = _entry(syn["model"], syn_label, syn_artifact, value)
    round1 = [_entry(meta[i][0]["model"], meta[i][1], meta[i][2], r1[i]) for i in range(len(meta))]
    round2 = [_entry(meta[i][0]["model"], meta[i][1], meta[i][3], r2[i]) for i in range(len(meta))]
    return {"round1": round1, "round2": round2, "synthesis": synthesis}
