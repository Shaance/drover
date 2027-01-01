# Drover

Deterministic, resumable Starlark workflow runner for coding agents.

Drover runs a workflow script and sends each agent call to Vibe, Codex or Claude through
[Herder](https://github.com/Shaance/herder). The script decides which agents run, in what order,
on which model, and what each must return. Drover validates each reply, saves report files, and
journals every call so an interrupted run resumes without redoing finished work.

No daemon and no database: a run is a directory of plain JSONL and atomically written JSON files.

## Requirements

- Go 1.27 or newer (`go.mod` declares `go 1.27`).
- The `herder` binary on `PATH`. Drover shells out to it for every agent call.
- Routes, merged per model with later layers winning: `~/.ai-skills/skills/council/references/presets.json`,
  then `~/.config/drover/routes.toml`, then `drover run --route <model>=<executor>:<executor model>`.

## Build

```bash
go build -o ~/.local/bin/drover ./cmd/drover
```

## Commands

Matches `drover --help`.

| Command | Description |
| --- | --- |
| `run` | Run a workflow script. `--check` validates the script, args and routes without creating a run. |
| `workflows` | List available workflows. |
| `ls` | List runs. |
| `resume` | Resume a run. |
| `status` | Show run status. |
| `result` | Print a finished run's result. |
| `logs` | Show a call's output. |
| `land` | Land verified packets. |
| `reverify` | Re-run `herder verify` on a failed packet's worktree. |
| `limits` | Show per-model concurrency limits and live slots. |
| `routes` | Show the resolved routing table offline. |
| `rm` | Remove finished run directories. |
| `gc` | Prune old finished run directories. |
| `web` | Serve the read-only localhost dashboard. |

`status -w` follows runs live, and with no run ID it watches every live run. `status`, `ls`,
`workflows`, `land` and `reverify` take `--json` for the machine contract; `status -v` and piped
output stay lossless. Run `drover <command> --help` for the full flag list.

`drover run --from-dirty` snapshots an uncommitted working tree into the Git object database and
uses that snapshot as the base for `implement()` calls, so a run can review and land work that is
not committed yet. `drover reverify` re-runs a failed packet's verification after a fix and writes a
sidecar receipt that `drover land` reads, with the ship review verdict still deciding whether the
packet may auto-land.

## Built-in workflows

`drover workflows` lists these, each runnable by bare name with no script file on disk:

| Workflow | What it does |
| --- | --- |
| `ab_eval` | Paired blind A/B evaluation. Control and treatment answers are scored by a blinded judge, then unblinded against your recorded decision. |
| `council` | Multi-model review council, then cross-family checkers for blocking findings. |
| `debate` | Two-round blind debate with an optional synthesizer. |
| `panel` | Generic structured multi-model panel for any prompt or brief. |
| `race` | Best-of-N implementation race in isolated worktrees, judged blind on the diffs. |
| `ship` | Implement, cross-family review, one bounded fix round, scoped recheck. `review.scope: "integrated"` reviews one composed tree and `review.check_mode` adds calibrated peer checks. |
| `swarm` | Read-only parallel fan-out over independent tasks, optional synthesizer. |
| `wave` | Manifest-driven parallel implementation wave with an optional review stage. |

A bare name resolves `.drover/workflows/<name>.star` in the repo first, then
`$XDG_CONFIG_HOME/drover/workflows/`, then built-ins. An argument with a `/` or a `.star` suffix is
an explicit file path and never falls back to a built-in.

## Custom workflows

Scripts are Starlark with `agent()`, `implement()`, `parallel()`, `pipeline()` and `plan()`.
Shared code comes from the embedded library or from files next to your script:

```python
load("@drover/lib", "check_path")
load("@drover/council", "run_council")
load("./helpers/report.star", "summarize")

def main():
    plan(["review", "summarize?"])
    check_path("wf", "target", args["target"])
    return summarize(run_council(args))
```

`@drover/` specifiers resolve only from embedded modules (`@drover/lib`, `@drover/council`,
`@drover/debate`, `@drover/race`, `@drover/wave`), so a repo or user override can never hijack
them. `./` specifiers resolve inside the script's own directory. Arguments come from
`.drover/defaults.toml` in the repo, then `--args <file.json|.toml|->`, then `--arg k=v` and
`--arg-json k=<json>`.

`@drover/council` exports both the runnable `run_council` and the calibrated adjudication helpers
(`consistent_review`, `validate_check_opts`, `peer_check_thunks`, `collect_peer_checks`, `adjudicate_findings`, the
`threat_model` / `deferred` validation and prompt blocks) that `ship` shares, so both workflows
judge findings against the same bar: verdict-vs-findings consistency, two cross-family peers for a
P0 and for a lone dissenter's blocking P1 under `check_mode: "disputed"`, and a fail-closed
incomplete gate when a checker never answers. `load("@drover/council", "run_council")` composes the
whole council into your own script; `@drover/lib` holds the shared path, naming and rubric helpers.

## Quickstart

```bash
# Run a built-in workflow with an args file (JSON or TOML; - reads stdin).
drover run council --repo . --args council-args.json

# Override a route for this run only.
drover run panel --repo . --args panel-args.json --route 'opus=vibe:opus'

# List workflows and runs.
drover workflows
drover ls

# Watch every live run, then inspect one run.
drover status -w
drover status <run-id>

# Read the finished result, or one call's output, report or diff.
drover result <run-id>
drover logs <run-id> --call <label> --tail 80
drover logs <run-id> --call <label> --report

# Open the read-only dashboard.
drover web
drover web --port 8787 --no-open

# Land verified packets, then resume a paused run.
drover land <run-id> --into main --commit
drover resume <run-id>
```

State lives in `$DROVER_STATE_DIR`, defaulting to `~/.local/state/drover`. A run directory holds
`meta.json`, `args.json`, `script`, `journal.jsonl` (replay truth), `progress.jsonl` (live view),
`reports/`, `briefs/` once herder calls run, and `result.json` when the script returns.

## Contracts you should know

**`implement()` paths are literal prefixes, not globs.** Each path is relative with no empty, `.`
or `..` segment and no glob metacharacters (`*`, `?`, `[`). A path names a file or a directory
prefix, and herder matches it literally, so `cmd/drover/` addresses everything under that directory
while `cmd/drover/*_test.go` is rejected upfront before dispatch. Sibling `implement()` calls in one `parallel()` must use disjoint
paths unless you pass `allow_overlap=True`, which is how `race` runs its arms.

**Exit codes.**

| Code | Meaning |
| --- | --- |
| `0` | The run finished cleanly. |
| `1` | Runtime or workflow error, including a call that settled `unresolved`. |
| `2` | Usage or validation error: bad flags, unknown workflow, invalid run ID. |
| `3` | The run completed, but a call failed or is terminally blocked: it settled `failed` during this run, or holds a terminal `verify_failed`. |
| `130` | Interrupted. The run is paused, and `drover resume` collects the in-flight calls. |

Exit `3` still writes `result.json` and records `status: ok`; `drover resume` retries the failed
calls. A `verify_failed` call is terminal and is not retried.

**`drover web` is read-only and loopback only.** It binds `127.0.0.1`, accepts only `localhost`,
`127.0.0.1` or `[::1]` Host headers, and serves GET and HEAD only, so it cannot mutate a run.

**Read-only steps stay side-effect-free.** `status`, `ls` and `logs --diff` never touch your
checkout or run repo-controlled programs. `drover land` composes inside Git's object database with
`merge-tree --write-tree`, and when combined verification is needed or requested, verifies in an
ephemeral detached worktree before touching HEAD, index or working tree.

**Composed trees are addressable commits.** `compose_tree()` composes settled `implement()` packets
into one tree under a commit in the run's repository, recorded in the run's sidecar and restorable on
resume; `implement(..., base=<commit>)` and `agent(..., base=<commit>)` pin a call to it. This is
what `ship`'s `review.scope: "integrated"` reviews and what `drover land` lands as one batch.

**Every review bar is calibrated, never guessed.** `council` and `ship` render the same severity
rubric into every review and peer-check prompt, and the run's `threat_model` (never read from disk:
pass it in args) and `deferred` list into every review, peer-check and recheck prompt. `council`'s
`mode: "recheck"` confines a Round-2+ reviewer to the delta, its enclosing functions and its affected
callers; `check_mode: "disputed"` spends checkers only where the round is uncertain, and any
assigned checker that never answered keeps the gate incomplete (fail closed). A two-peer blocking
P1 whose roster could not supply two distinct peer families is not settled by the one peer it got:
it stays `gate.status = "block"` on its author's blocking flag.

**CI runs the same gates you do.** `gofmt -l`, `go vet`, `go build`, `go test -race -shuffle=on`, and
`golangci-lint run --new-from-rev=<base>` (`.golangci.yml`, Stage-2 complexity lints) run on pushes
to `master` and on every pull request.

**Artifacts must be git-ignored.** A run pins the checkout's tracked and untracked files, so an
`artifact_dir` written inside the reviewed repo has to be ignored (for example `.vibe-council/` in
`.git/info/exclude`) or the run's pin check will stop it.

## More

- `DESIGN.md`: architecture, decisions and the guarantee table.
- `AGENTS.md`: the five core contracts and pointers to `internal/engine/REVIEW.md`,
  `internal/checkout/REVIEW.md` and `workflows/REVIEW.md`.
- License: dual MIT (`LICENSE-MIT`) and Apache-2.0 (`LICENSE-APACHE`); use either.
