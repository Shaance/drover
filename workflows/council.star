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
# omitted). check: optional bool, default true. check_mode: optional
# "all"|"p0_only"|"off". artifact_dir: optional. check_batch_size: optional
# positive int <= 1000, default 6. check_all_p1: optional bool.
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
