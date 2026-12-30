# Debate workflow: a two-round blind debate with an optional synthesizer.
# Round 1 collects every member's independent position in parallel; Round 2
# (cross-examination) gives each member only the OTHER members' Round 1
# positions to challenge; an optional synthesizer then reads both rounds and
# produces the final synthesis.
#
# This is the thin runnable entrypoint. The implementation lives in the
# composable library module @drover/debate (workflows/lib/debate.star);
# composing workflows load("@drover/debate", "run_debate") directly and
# declare their own plan().
#
# args: prompt or brief_path (at least one); default_effort, members (>=2),
# synthesizer, artifact_dir, contract, schema: optional.
# Full documentation: workflows/lib/debate.star and DESIGN.md.
#
# Example args:
# {"prompt": "Should we adopt the retry policy?", "members": [{"model": "model-a", "role": "Proposer"}, {"model": "model-b", "role": "Critic"}]}
load("@drover/debate", "run_debate")

def main():
    plan(["round-1", "round-2", "synthesis?"])
    return run_debate(args)
