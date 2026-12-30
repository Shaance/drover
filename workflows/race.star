# Race workflow: a best-of-N implementation race with a blind frontier judge.
# Every arm runs the same brief in its own isolated worktree (implement()
# with allow_overlap=True, so arms may share paths), then one read-only judge
# inspects every passing arm's actual diff and picks the winner.
#
# This is the thin runnable entrypoint. The implementation lives in the
# composable library module @drover/race (workflows/lib/race.star); composing
# workflows load("@drover/race", "run_race") directly and declare their own
# plan().
#
# args: prompt (required); paths, checks, ignore_globs, default_model,
# default_effort: optional defaults; arms (non-empty), judge (required),
# artifact_dir: optional.
# Full documentation: workflows/lib/race.star and DESIGN.md.
#
# Example args:
# {"prompt": "Implement the feature.", "paths": ["src/"], "checks": ["make test"], "arms": [{"id": "a1", "model": "model-a"}, {"id": "a2", "model": "model-b"}], "judge": {"model": "model-c"}}
load("@drover/race", "run_race")

def main():
    plan(["race", "judge?"])
    return run_race(args)
