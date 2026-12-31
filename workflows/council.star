# Council workflow: run a multi-model review council, then have members of
# other families cross-check the blocking findings in balanced batches.
#
# This is the thin runnable entrypoint. The implementation lives in the
# composable library module @drover/council (workflows/lib/council.star);
# composing workflows load("@drover/council", "run_council") directly and
# declare their own plan().
#
# args: target, contract, identity (non-empty); members (non-empty list of
# {model, effort, role, family?}; family inferred from the model prefix when
# omitted). mode: optional "review"|"recheck", default "review"; "recheck"
# runs a scoped Round-2+ pass over recheck{r1_identity, r1_head, findings
# [{cid, severity, location, summary}], delta_ref?} that verifies the prior
# blocking findings and reads only the delta, its enclosing functions and its
# affected callers. threat_model: optional string rendered into every prompt.
# deferred: optional list of already-adjudicated non-blocking
# {cid?, severity?, location, summary, reason?} items that reviewers must not
# re-raise as blocking. check: optional bool, default true. check_mode:
# optional "all"|"p0_only"|"off"|"disputed", default "all" when check is true;
# "disputed" spends checkers where the round is actually uncertain (P0s always
# double-checked; a lone dissenter's blocking P1s double-checked by two peers;
# two or more dissenters check P0s only). artifact_dir: optional.
# check_batch_size: optional positive int <= 1000, default 6. check_all_p1:
# optional bool.
# Full documentation: workflows/lib/council.star and DESIGN.md.
#
# Example args:
# {"target": "src/", "contract": "Review the retry policy.", "identity": "0123456789abcdef0123456789abcdef01234567", "members": [{"model": "model-a", "effort": "high", "role": "Reviewer"}, {"model": "model-b", "effort": "high", "role": "Skeptic"}]}
load("@drover/council", "run_council", "validate_council")

def validate():
    return validate_council(args)

def main():
    plan(["review", "check?"])
    return run_council(args)
