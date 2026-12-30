# A/B Eval workflow: a generalized paired blind A/B evaluation. Every case
# runs the same prompt through a control and a treatment model in one
# parallel() fan-out, then a blinded judge scores the two solutions as X/Y
# (never knowing which is control or treatment). The script deterministically
# unblinds the results into per-row scores and a summary with totals, delta,
# win counts, ties and regressions against the owner's recorded decision.
#
# args: cases: non-empty list of {id, prompt, owner_decision, owner_rationale,
# project_intro?, swap?, split?}. id and prompt are non-empty; owner_decision
# and owner_rationale record the owner's ground-truth call for regression
# detection. swap: optional bool; when omitted, auto-balances to i % 2 == 1
# (alternating) so position bias cancels across the case list. split: optional
# bool recorded per row for callers that partition cases. control: required
# {model, effort?, prefix?}; treatment: required {model, effort?, prefix?};
# prefix is prepended to the case prompt for that arm's solve call. judge:
# required {model, effort?, rubric?}; rubric overrides the default comparative
# judging instructions. solve_contract: optional shared instruction appended
# to every solve prompt.
#
# The JSON schemas are NOT rendered into prompts (PD3): the herder backend's
# brief contract appends them on every agent(..., schema=...) call, so
# SOLVE_SCHEMA and JUDGE_SCHEMA below are the single source of truth.
#
# Blinding: for each case the judge sees two solutions labelled X and Y. When
# swap is false, X is the control solution and Y is the treatment; when swap
# is true the mapping is reversed. The judge never sees the words "control"
# or "treatment". Unblinding is a pure function of the case's swap flag, so
# replay on resume reproduces identical rows.
#
# Judge consistency (fail closed): the judge's winner must reconcile with its
# scores. "X" requires x_score > y_score; "Y" requires y_score > x_score;
# "tie_both_match" requires x_score == 2 and y_score == 2; "tie_both_partial"
# requires x_score == 1 and y_score == 1; "tie_both_miss" requires x_score == 0
# and y_score == 0. Any contradiction records outcome "incomplete", null
# scores and consistent: false for the row; the judge's winner is never
# trusted over its own scores.
#
# Fixed-slot replay stability: both the solve stage and the judge stage run
# as ONE parallel() call over a fixed slot per case (two slots per case for
# solve: control then treatment; one slot per case for judge). A case whose
# solve call returns None still occupies its slots with no-op thunks on
# resume, so no downstream replay key ever shifts.
#
# Output: {"summary": {"cases", "control_total", "treatment_total",
# "max_score", "delta", "treatment_wins", "control_wins", "ties",
# "regressions"}, "rows": [{"id", "swap", "split", "outcome", "consistent",
# "reason", "control": {"decision", "rationale", "score"}, "treatment": {...},
# "winner", "regression"}]}. winner is "control", "treatment" or "tie".
# regression is true when the treatment's decision differs from the case's
# owner_decision. A case whose solve or judge call returned no value, or whose
# judge returned contradictory winner-vs-scores, records outcome "incomplete",
# null scores and consistent: false (fail closed).
#
# Example args:
# {"cases": [{"id": "c1", "prompt": "Ship it?", "owner_decision": "ship", "owner_rationale": "It works."}], "control": {"model": "model-a"}, "treatment": {"model": "model-b"}, "judge": {"model": "model-c"}}
load("@drover/lib", "check_name")

SOLVE_SCHEMA = {
    "type": "object",
    "properties": {
        "decision": {"type": "string"},
        "rationale": {"type": "string"},
    },
    "required": ["decision", "rationale"],
}

JUDGE_SCHEMA = {
    "type": "object",
    "properties": {
        "x_score": {"type": "integer", "minimum": 0, "maximum": 2},
        "y_score": {"type": "integer", "minimum": 0, "maximum": 2},
        "winner": {"type": "string", "enum": ["X", "Y", "tie_both_match", "tie_both_partial", "tie_both_miss"]},
        "reason": {"type": "string"},
    },
    "required": ["x_score", "y_score", "winner", "reason"],
}

DEFAULT_JUDGE_RUBRIC = """You are the blind judge of a paired A/B evaluation. Two solutions to the same prompt are labelled X and Y. Score each from 0 to 2: 0 = miss (wrong or missing the mark), 1 = partial (partially correct), 2 = match (fully correct). Pick the winner: X, Y, tie_both_match (both score 2), tie_both_partial (both score 1), or tie_both_miss (both score 0). Your winner must be consistent with your scores. Give a one-sentence reason. You cannot see which model produced which solution; judge only the text in front of you."""

def _validate(cfg):
    cases = cfg.get("cases")
    if not cases:
        fail("ab_eval: args needs a non-empty cases list")
    control = cfg.get("control")
    if control == None or not control.get("model"):
        fail("ab_eval: args needs a control with a non-empty model")
    treatment = cfg.get("treatment")
    if treatment == None or not treatment.get("model"):
        fail("ab_eval: args needs a treatment with a non-empty model")
    judge = cfg.get("judge")
    if judge == None or not judge.get("model"):
        fail("ab_eval: args needs a judge with a non-empty model")
    seen = {}
    for i in range(len(cases)):
        c = cases[i]
        cid = c.get("id")
        if not cid:
            fail("ab_eval: every case needs an id")
        check_name("ab_eval", "case id", cid)
        if cid in seen:
            fail("ab_eval: duplicate case id " + cid)
        seen[cid] = True
        if not c.get("prompt"):
            fail("ab_eval: case " + cid + " needs a non-empty prompt")
        if not c.get("owner_decision"):
            fail("ab_eval: case " + cid + " needs a non-empty owner_decision")
        if not c.get("owner_rationale"):
            fail("ab_eval: case " + cid + " needs a non-empty owner_rationale")
        if c.get("swap") != None and type(c["swap"]) != "bool":
            fail("ab_eval: case " + cid + " swap must be a boolean")
        if c.get("split") != None and type(c["split"]) != "bool":
            fail("ab_eval: case " + cid + " split must be a boolean")

def _solve_prompt(cfg, c, prefix):
    parts = []
    if prefix:
        parts.append(prefix)
    if c.get("project_intro"):
        parts.append(c["project_intro"])
    parts.append(c["prompt"])
    if cfg.get("solve_contract"):
        parts.append(cfg["solve_contract"])
    parts.append("Reply with your decision and the rationale behind it.")
    return "\n\n".join(parts)

def _judge_prompt(cfg, c, x_text, y_text):
    judge = cfg["judge"]
    blocks = [
        judge.get("rubric") or DEFAULT_JUDGE_RUBRIC,
        "The prompt both solutions answered:\n\n" + c["prompt"],
        "Owner rationale:\n" + c["owner_rationale"],
        "Solution X:\n\n" + x_text,
        "Solution Y:\n\n" + y_text,
    ]
    return "\n\n".join(blocks)

def _winner_consistent(winner, x_score, y_score):
    # The judge's winner must reconcile with its own scores; a contradictory
    # reply can never pass (fail closed).
    if winner == "X":
        return x_score > y_score
    if winner == "Y":
        return y_score > x_score
    if winner == "tie_both_match":
        return x_score == 2 and y_score == 2
    if winner == "tie_both_partial":
        return x_score == 1 and y_score == 1
    if winner == "tie_both_miss":
        return x_score == 0 and y_score == 0
    return False

def _solve_thunk(prompt, model, effort, label):
    return lambda: agent(prompt, model=model, effort=effort, schema=SOLVE_SCHEMA, label=label)

def _judge_thunk(prompt, model, effort, label):
    return lambda: agent(prompt, model=model, effort=effort, schema=JUDGE_SCHEMA, label=label)

def main():
    _validate(args)
    cases = args["cases"]
    control = args["control"]
    treatment = args["treatment"]
    judge = args["judge"]
    n = len(cases)
    # Resolve the swap flag per case: explicit when given, else auto-balanced
    # to i % 2 == 1 so position bias cancels across the list.
    swaps = []
    for i in range(n):
        s = cases[i].get("swap")
        swaps.append(s if s != None else (i % 2 == 1))
    plan(["solve", "judge"])
    # Solve stage: ONE parallel() over 2*n fixed slots (control then
    # treatment per case, in case order). Every case occupies both slots
    # regardless of outcomes, so replay keys never shift.
    phase("solve")
    solve_slots = []
    for i in range(n):
        c = cases[i]
        cid = c["id"]
        solve_slots.append(_solve_thunk(
            _solve_prompt(args, c, control.get("prefix") or ""),
            control["model"], control.get("effort") or "", "solve-control-" + cid))
        solve_slots.append(_solve_thunk(
            _solve_prompt(args, c, treatment.get("prefix") or ""),
            treatment["model"], treatment.get("effort") or "", "solve-treatment-" + cid))
    solve_results = parallel(solve_slots)
    # Judge stage: ONE parallel() over n fixed slots, one blinded judge call
    # per case. The X/Y assignment follows the case's swap flag; the judge
    # never sees which arm is control or treatment.
    phase("judge")
    judge_slots = []
    for i in range(n):
        c = cases[i]
        cid = c["id"]
        control_sol = solve_results[2 * i]
        treatment_sol = solve_results[2 * i + 1]
        if control_sol == None or treatment_sol == None:
            # Fail closed: a missing solve result still occupies its judge
            # slot with a no-op, keeping the call-tree position stable.
            judge_slots.append(lambda: None)
            continue
        control_text = "Decision: " + control_sol["decision"] + "\nRationale: " + control_sol["rationale"]
        treatment_text = "Decision: " + treatment_sol["decision"] + "\nRationale: " + treatment_sol["rationale"]
        if swaps[i]:
            x_text, y_text = treatment_text, control_text
        else:
            x_text, y_text = control_text, treatment_text
        judge_slots.append(_judge_thunk(
            _judge_prompt(args, c, x_text, y_text),
            judge["model"], judge.get("effort") or "", "judge-" + cid))
    judge_results = parallel(judge_slots)
    # Unblind deterministically: swap=false means X=control, Y=treatment;
    # swap=true reverses the mapping. Pure function of the swap flag. The
    # judge's winner is validated against its scores before any unblinding;
    # a contradiction fails the row closed.
    rows = []
    control_total = 0
    treatment_total = 0
    treatment_wins = 0
    control_wins = 0
    ties = 0
    regressions = 0
    for i in range(n):
        c = cases[i]
        cid = c["id"]
        control_sol = solve_results[2 * i]
        treatment_sol = solve_results[2 * i + 1]
        j = judge_results[i]
        control_score = None
        treatment_score = None
        winner = "tie"
        regression = True
        consistent = False
        reason = None
        outcome = "incomplete"
        if control_sol != None and treatment_sol != None and j != None:
            x_score = j["x_score"]
            y_score = j["y_score"]
            j_winner = j["winner"]
            reason = j["reason"]
            consistent = _winner_consistent(j_winner, x_score, y_score)
            if consistent:
                outcome = "ok"
                if swaps[i]:
                    control_score, treatment_score = y_score, x_score
                else:
                    control_score, treatment_score = x_score, y_score
                control_total += control_score
                treatment_total += treatment_score
                # Unblind the judge's winner through the swap flag.
                if j_winner == "X":
                    winner = "treatment" if swaps[i] else "control"
                elif j_winner == "Y":
                    winner = "control" if swaps[i] else "treatment"
                else:
                    winner = "tie"
                if winner == "treatment":
                    treatment_wins += 1
                elif winner == "control":
                    control_wins += 1
                else:
                    ties += 1
                regression = treatment_sol["decision"] != c["owner_decision"]
                if regression:
                    regressions += 1
            else:
                # Inconsistent judge: fail closed as a tie + regression so
                # summary never disagrees with rows.
                ties += 1
                regressions += 1
        else:
            ties += 1
            regressions += 1
        rows.append({
            "id": cid,
            "swap": swaps[i],
            "split": c.get("split") or False,
            "outcome": outcome,
            "consistent": consistent,
            "reason": reason,
            "control": {
                "decision": control_sol["decision"] if control_sol != None else None,
                "rationale": control_sol["rationale"] if control_sol != None else None,
                "score": control_score,
            },
            "treatment": {
                "decision": treatment_sol["decision"] if treatment_sol != None else None,
                "rationale": treatment_sol["rationale"] if treatment_sol != None else None,
                "score": treatment_score,
            },
            "winner": winner,
            "regression": regression,
        })
    return {
        "summary": {
            "cases": n,
            "control_total": control_total,
            "treatment_total": treatment_total,
            "max_score": 2 * n,
            "delta": treatment_total - control_total,
            "treatment_wins": treatment_wins,
            "control_wins": control_wins,
            "ties": ties,
            "regressions": regressions,
        },
        "rows": rows,
    }
