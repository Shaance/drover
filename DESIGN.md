# Drover: one workflow runtime for Vibe, Codex and Claude

Status: Draft r8 (2026-12-31). r2 addressed council design round 1 (E8); r3 recorded Chris's decisions on the script language (Starlark), routes, Claude on isolated checkouts, publishing and dogfooding; r4 applies the lifecycle model check (E10): settle `failed` only from herder's run state, wait for a killed drover's herder processes before resuming, and treat an executor error as an unknown outcome; it also records the build-vs-adopt decision after a prior-art survey (D14). r5 applies lessons from the prior-art code (E12): pin the reviewed code, keep the first report after a correction, cap calls until F1, treat Ctrl-C as a pause (D15), lock the run, and default a per-call deadline with a wrap-up turn; the CLIs' structured-output flags are deferred. r6 applies the packets design council (E13): `herder wait` stays read-only, the wrap-up turn is deferred, the first report is saved before a correction so a crash cannot lose it, mutating herder commands are never killed, deadlines are per run, and implementation waves become the milestone after v0 (D16). r7 records decisions from the M2b blind reviews: exit code 3 when calls failed, the herder store recorded per run, and a pin that never runs git filters. r8 (2026-12-31) refreshes the document against what has shipped since v0: `reverify`, `--from-dirty`, `compose_tree()` with `base=`, `ship`'s integrated review scope, council's calibrated adjudication and scoped recheck, the shared `@drover/council` helpers, and the golangci-lint CI gate. The repo name and license stay open.

**In one sentence:** drover runs a workflow script (`agent()`, `parallel()`, `pipeline()`) and sends each agent call to Vibe, Codex or Claude through herder, so one panel or swarm definition works for every harness.

## TL;DR

- **Recommended:** a small Go CLI in its own repo. A deterministic script decides which agents run, in what order, on which model, and what each must return. Herder launches each agent in review mode. Drover wraps each prompt in herder's brief contract, validates results, writes report files, journals every call for resume, and enforces a call cap (a token budget once herder reports usage) and a concurrency cap.
- **What changes now:** herder first gets F0, which lets Claude work on an isolated checkout only through a gateway URL listed in the agent-report config (D11). Otherwise drover uses herder 0.13.1 as it is: one keyed single-arm `dispatch --mode review` per agent call, run in parallel, plus `wait`, `report` and `stop`. Herder later gains usage reporting (F1) and last-message recovery on kill (F4-lite).
- **What does not change:** herder's run records, envelopes, exit codes, protected-run lifecycle and formal model; ai-skills council and swarm keep their current routes until drover replaces one on evidence; chill is not involved; Claude Code ultracode keeps running its own workflows natively.
- **Script language:** Starlark on the pure-Go interpreter (D2). Ultracode workflows are ported by hand; the comparison with QuickJS is in the [appendix](#appendix-script-language-comparison).

## Problem and evidence

Multi-model panels and swarms are written today as skill prose plus coordinator labour, and run through Vibe Desktop sessions or herder. Claude Code ultracode showed what a scripted runtime gives: a fixed order of steps, a model and output format per agent, parallel and pipeline primitives, a journal and a budget (E1). But ultracode only runs Claude Code agents, cannot host Codex, and loads skills that can override the contract (E2).

| Observation | Evidence |
|---|---|
| A council run took 9.6 min / $4.35 on Vibe sessions and 12.5 min / $5.09 as an ultracode workflow with a checker step; neither arm found more than 1 of 3 known defects outright | E2, 2026-12-26, 3 reviewers at `high`, one target file |
| In ultracode, the Astra reviewer skipped its artifact after loading 6 skills on its own | E2 |
| A read-only swarm took 317 s and 2.8M input tokens with Vibe `explore` workers (no shell) and 94 s / $0.90 as an ultracode workflow with Opus workers | E3 |
| 6 of 20 herder swarm runs were hard-killed at 300 s, leaving 69-219 byte reports | E4 |
| Herder records neither usage nor the model that actually ran, and does not validate worker output | E5 |

## Decision register

| Decision | Choice | Why | Status |
|---|---|---|---|
| D1 Runtime home | Own repo, Go | Versioned binary pinned by ai-skills like herder; the boundary is herder's JSON CLI | Decided (Chris) |
| D2 Script language | Starlark (`go.starlark.net`) | Deterministic and sandboxed by design, so resume replays by call-tree path; pure Go. Revisit if more than two workflows must be kept in both ultracode and drover ([appendix](#appendix-script-language-comparison)) | Decided (Chris); council unanimous (E8) |
| D3 Output validation | In drover, not herder | Herder F2's corrective resume on protected runs breaks two formal invariants (E5) | Proposed, council keep |
| D4 Concurrency cap | Drover semaphore; a slot is held until the herder run settles | Herder processes on one state dir are already safe; a herder `queued` state is not backward compatible (E5) | Proposed, council keep |
| D5 Herder changes | F1 usage + effective model; F4-lite last message on kill | Budget needs usage; lost write-ups were the top herder failure (E4) | Proposed, council keep with fixes below |
| D6 Chill | Out of v1 | The semaphore covers concurrency | Revisit if agents plus builds cause swapping |
| D7 Model routing | A route maps a model name to an executor, executor model, effort map and optional Claude profile. Three layers, later wins: ai-skills `presets.json` (each listed model runs on Vibe under its own name, with its allowed efforts), the user's `routes.toml`, then `drover run --route <model>=<executor>:<executor model>` | One source for model names and efforts, and the user can reroute per run | Decided (Chris) |
| D8 Request namespace | Herder request ID = `drover:<run id>:<call key>:<attempt>`; the call key already hashes the resolved route | Herder scopes receipts by repo and key only, so unscoped keys replay old runs into new ones (E8) | Proposed |
| D9 Report files | Reviewers return their full report in the final message; drover writes files | Codex review mode is read-only, so a reviewer cannot write its own artifact (E8) | Proposed |
| D10 v0 scope | Review mode only, no `isolation: 'worktree'` | Direct mode needs an 8-block brief contract and worktree cleanup; neither is needed for panels and swarms | Proposed |
| D11 Claude on isolated checkouts | Herder F0: on a checkout the agent-report config isolates, every `ANTHROPIC_BASE_URL` set in the environment or the Claude profile's settings must be listed in that config, and no provider or transport switch may be set | Drover calls herder directly, so the ai-skills shell hook never sees its Claude dispatches, and herder 0.13.1 accepts any non-empty base URL (E9) | Decided (Chris) |
| D12 Publishing | Open source after sustained personal use, rewriting what needs it then; v0 takes no open-source constraints. Herder is already public, so F0 keeps employer values in user config | Avoids designing for users who do not exist yet | Decided (Chris); license open |
| D13 Dogfooding | From the first working v0, drover runs the council reviews of its own later milestones, with a Vibe-session council as control; drover becomes the default council and swarm route once the A/B replay shows it at least as good | The build is the first real workload | Decided (Chris) |
| D14 Build vs. adopt | Build drover, borrowing from prior art (see [Prior art](#prior-art)) | Open-source clones of Claude Code's workflow model exist, but none combines Vibe workers, employer isolation through herder's gateway pin, and exact crash-safe resume | Decided (Chris); revisit if a maintained tool gains all three |
| D15 Ctrl-C | A pause: drover stops dispatching and exits, running workers continue, and `drover resume` collects their results | Reuses the verified open-attempt path (E10). Stopping workers instead would need a new call state, and a resume would relaunch them from scratch | Proposed; revisit after dogfooding |
| D16 Implementation waves | After v0, drover runs implementation packets: one keyed herder dispatch per packet in direct mode inside a managed worktree, then `herder verify` with the coordinator's checks. One drover run per wave; drover never commits, merges or cleans worktrees; a failed verification settles `failed` with no automatic fix loop until that lifecycle is model-checked | Writing in parallel shortens the write, and the packet protocol is already in use through Vibe sessions; herder rejects `--check` with `--request-id` and `--accept-with` with `--worktree`, so verification is a separate step. Whether waves use a fixed `drover implement` command or new `agent()` options is decided with the M3 design | Proposed (E13) |

## Design

### How one agent call runs

1. The script calls `agent(prompt, {model, effort, schema, label, phase})`. Unsupported options fail the run before dispatch (see [Option compatibility](#option-compatibility)).
2. Drover computes the call key and checks the run's journal.
   - Key: the call's call-tree path, `sha256(prompt, options)` and the resolved route.
   - A journaled `ok` or `schema_null` result returns at once; `failed` calls are retried with an attempt suffix recorded before dispatch.
3. Drover renders the brief and dispatches.
   - The brief wraps the prompt in herder's review contract: `<task>` (prompt), `<action_safety>` (read-only), `<default_follow_through_policy>`, `<structured_output_contract>` (full report, then one fenced JSON block matching the schema).
   - The brief file lives in the drover run directory, outside the reviewed repo.
   - Command: `herder --json dispatch --mode review --repo <repo> --brief <file> --executor <e> --model <m> [--effort <x>] --request-id drover:<run>:<key>:<attempt> --expected-head <sha> --name <label>`. A replay sends byte-identical arguments and brief bytes, or herder answers `request_conflict`.
   - The reviewed code is pinned. At run start drover records the checkout's HEAD and a hash of its uncommitted changes (the diff against HEAD plus untracked files, read without writing to the repo or running repo-configured programs such as git filters; a tracked path that uses a configured git filter makes the pin fail, because its unfiltered content is not a stable fingerprint) in meta.json. Every dispatch passes `--expected-head`, and drover rechecks the hash before each dispatch and after each settle, which also catches a reviewer that edits the checkout (Vibe runs auto-approve).
   - A dispatch that exits 1 with a run ID (a launch gate failed after the worker started) goes on to step 4. A dispatch error without a run ID is retried under the same request ID, which herder either replays or launches for the first time.
4. Drover waits for the run to settle and checks its state.
   - It calls `herder --json wait <run> --repo <repo> --timeout <remaining>`, where `remaining` counts from the journaled dispatch time and is clamped at 0. The deadline defaults to 60 minutes per call and is set per run (`--deadline`). `--repo` makes a missing run read `not_found`.
   - `wait` stays a read-only observer: drover never passes `--soft-deadline` or `--wrap-up`, because with them `wait` stops the worker and starts an unkeyed resume that a cancelled wait would interrupt. A wait that times out is followed by a stop and a fresh read, as below.
   - It reads the JSON envelope, not the exit code (`wait` exits 1 on stopped, failed and timed-out runs).
   - Only `finished` for the current attempt counts as a result. Drover settles an attempt `failed` only when herder reports its run `stopped` or `failed`; `stopped` output is kept as partial evidence, never as a result.
   - `blocked` (for example Claude waiting for permission), a wait that times out and a run that reads `unknown` are all followed by `herder stop`.
   - After any stop, including one that fails, drover reads the run's state again. A run that finished before the stop landed goes on to step 5, so a blocked run that someone answered settles from its own result.
5. Drover reads `herder --json report <run>`, writes the full report to the workflow's artifact path when one is set, and validates the last fenced JSON block.
   - On failure it sends one corrective `herder --json resume <run> --brief <delta> --request-id drover:<run>:<key>:<attempt>/fix` that asks only for the corrected JSON block, and repeats step 4 to 5. The delta is written once per call attempt under `briefs/` and resent byte-identical on replay. Each attempt is its own herder run and herder scopes resume request IDs per run, so the ID needs no attempt number.
   - The saved report keeps the first turn's report and appends the correction's reply; the value comes from the correction's own block.
   - Before sending the correction, drover saves the first turn's report under the run directory. `herder report` returns only the latest turn, so a drover resumed after the correction finished uses the saved copy for the first turn.
   - A second failure records `schema_null` and returns `null` to the script.
6. Drover appends the outcome, herder run ID and usage to the journal, then releases the slot.

`parallel(thunks)` and `pipeline(items, stages...)` run calls concurrently under the semaphore (default 4, max 16). A failed call becomes `null`. A budget, call-cap, changed-code or determinism violation is not a call failure: it stops new dispatches and ends the workflow with an error after in-flight calls settle.

```mermaid
flowchart LR
  S[workflow script] -->|agent call| D[drover]
  D -->|journal hit| S
  D -->|dispatch, wait, stop, report --json| H[herder]
  H --> V[Vibe] & C[Codex] & L[Claude Code]
  D -->|validate, write report, journal, budget| S
```

Text twin: the script calls drover; drover answers from the journal when it can, otherwise asks herder to dispatch, wait, stop if blocked, and report; herder runs Vibe, Codex or Claude Code in review mode; drover validates the output, writes the report file, journals the outcome, counts its usage and returns the value to the script.

### Option compatibility

Drover accepts an option only where it can enforce it on every executor the route allows, and rejects the rest before dispatch.

| Option | Herder mapping | Vibe | Codex | Claude |
|---|---|---|---|---|
| `model`, `effort` | `--model`, `--effort` via the routes effort map | Yes | Yes | Yes |
| `schema` | Brief contract + drover validation | Yes | Yes | Yes |
| `label`, `phase` | `--name`; drover progress only | Yes | Yes | Yes |
| `artifact` | None: drover writes the full report to this path | Yes | Yes | Yes |
| `allow_fallback` | None: drover spills to the route's fallback chain when its primary route is saturated | Yes | Yes | Yes |
| `base` | Pin the call's worktree to a recorded composed commit (v8 runs only) | Yes | Yes | Yes |
| `disallowedTools` | None: review mode is read-only for Codex only | Rejected | No-op (already read-only) | Rejected |
| `isolation: 'worktree'` | `--worktree` | Out of v0 (D10) | Out of v0 | Out of v0 |

### Files drover owns

| Path | Content | Consumer |
|---|---|---|
| `~/.config/drover/routes.toml` | The user's routes; an entry replaces the `presets.json` default for that model (D7) | Step 3 |
| `$DROVER_STATE_DIR/runs/<run>/meta.json` | Canonical repo path, herder state root (every herder command of the run uses it, so a resume cannot reach a different receipt store), pinned HEAD and uncommitted-change hash, script hash, herder state dir, routes snapshot, budget and call cap, deadline, concurrency cap, process group with boot ID and start time, status | `drover resume`, `drover status` |
| `.../script`, `args.json`, `briefs/` | Exact inputs and rendered briefs | Resume, audit |
| `.../journal.jsonl` | Append-only, fsync per line: key, request ID, herder run ID, status `ok, schema_null, failed, unresolved`, result, usage | Resume, budget |
| `.../result.json` | The script's return value | Caller |
| `.../compositions.json` | The run's `compose_tree()` records: composed commit, tree, base and the source runs. `base=` and `drover reverify` resolve a composed commit from it | Resume, `drover land`, `drover reverify` |
| `.../reverify.json` | The sidecar `drover reverify` writes for a failed packet it re-verified; `drover land` promotes the packet only through it, and only when ship's own verdict allows | `drover land` |
| `.../landed.json` | Crash-safe landing intents and their finalized rows, with the target ref, tree OID and (for a dirty-base land) the delta flag | `drover land` |

`$DROVER_STATE_DIR` defaults to `~/.local/state/drover`. Herder keeps owning everything per agent run.

### Guarantees

| Guarantee | Statement | Where enforced |
|---|---|---|
| Resume without rework | `drover resume <run>` returns journaled results and dispatches only unfinished calls of that run | Journal + run-scoped request IDs |
| No cross-run reuse | A new `drover run` never receives another run's herder results | D8 |
| At most one launch per call attempt | A dispatch interrupted after herder accepted it is recovered under the same request ID. A call is `unresolved` only when, after the killed drover's herder processes have exited, herder holds a receipt whose run was never published; it needs a human decision, never a silent relaunch | Herder receipts (E5); orphan wait on resume (E10) |
| Determinism | The script receives no time, randomness, file or network value. Statically invalid scripts fail before any dispatch; a runtime violation stops further dispatch and keeps the recorded prefix | Starlark has none of these built-ins, and drover adds none |
| Budget | v0: a run stops before dispatching more than `max_calls` attempts (default 200), counted from the journal across resumes. With F1: before each dispatch, completed usage plus a fixed reservation per in-flight call must fit the budget, counting every turn including corrective and wrap-up ones; usage a CLI does not report counts as unknown and stops new dispatches | v0: journal dispatch lines; F1: journal usage |

### Shipped capabilities

The sections above describe the v0 core. These capabilities shipped on top of it, each additive to the journal, the replay keys and the result shapes described above rather than a change to them.

| Capability | What it does | Envelope it moves |
|---|---|---|
| `drover reverify` | Re-runs `herder verify` on a failed packet's worktree after a fix and writes `reverify.json`. `drover land` reads that sidecar to promote a re-verified packet, while the ship review verdict still gates auto-landing: a fresh verify receipt never substitutes for a review. | Sidecar only; the journal is never mutated |
| `drover run --from-dirty` (v7) | Snapshots an uncommitted working tree into the Git object database and uses the snapshot commit as the base for `implement()`, so reviewed work need not be committed first. The landing applies the delta to the working tree without touching the index. | `metaVersion` 7 |
| `compose_tree()` and `base=` (v8) | Composes settled `implement()` packets into one tree under a commit in the run's repo, recorded in `compositions.json` and restorable on resume. `implement(..., base=)` and `agent(..., base=)` pin a call to it. `ship`'s `review.scope: "integrated"` reviews that tree; `drover land` lands the batch as one. | `metaVersion` 8 |
| `ship` integrated scope | Composes every passing packet and reviews the composed tree ONCE per member instead of once per packet, attributing each finding to a packet id or `"*"`. Batch readiness is all-or-nothing. | Additive `review_scope`, `review_gate`, `composition` in `result.json` |
| Council calibration | `consistent_review` counts blocking findings (P0 plus P1 `blocking=true`); `check_mode: "disputed"` spends checkers where the round is uncertain; `threat_model` and `deferred` carry the review bar into every prompt; `mode: "recheck"` confines a Round-2+ reviewer to the delta, its enclosing functions and its callers. | Additive args and result fields |
| `ship` calibrated review | `review.check_mode` (`"off"` by default, `"disputed"`, `"all"`), `review.check`, `review.check_batch_size`, `review.check_all_p1`, `review.threat_model` and `review.deferred` give every ship review the same peer-check and gate rules as council. A refuted or peer-downgraded finding never triggers a fix, and any assigned checker that never answered keeps the gate incomplete (fail closed) and blocks with `block_reason: "reviewer_failed"`. | Additive `review_gate` in `result.json` |
| Shared `@drover/council` helpers | `ship` loads the same adjudication (`consistent_review`, `validate_check_opts`, `peer_check_thunks`, `collect_peer_checks`, `adjudicate_findings`) instead of keeping its own copy, so both workflows judge findings against one bar. The library stays composition-free so a standalone council run keeps `metaVersion` 5. | Library only |
| CI gates | `gofmt`, `go vet`, `go build`, `go test -race -shuffle=on` and `golangci-lint run --new-from-rev=<base>` (`.golangci.yml`: Stage-2 complexity lints depguard, errorlint, exhaustive, gocognit, nestif, nilerr, nolintlint, unparam, unused) run on pushes to `master` and on every pull request. | None |

### Failure and recovery

| Failure | What the user sees | Requirement |
|---|---|---|
| Output fails the schema twice | `null`; the summary lists the member as `review_incomplete` | Script handles `null` |
| Finished worker with no or empty report | Schema call: corrected like invalid output, then `null`; no schema: the call is `failed` and retried once on resume | Never leave the attempt open |
| Worker blocked (e.g. Claude permission prompt) | Drover stops it; the call is `failed` and retried once on resume, unless the run finished before the stop landed | Never count `blocked` as settled; read the state again after the stop |
| Deadline reached | Drover stops the run; the call is `failed`, with the stopped output kept as evidence. A wrap-up turn that asks for the findings so far is deferred past v0 (it must be keyed and model-checked first) | Deadline counted from dispatch, also on resume |
| Drover killed mid-run | `drover resume <run>` waits for the herder dispatch, resume and stop processes the killed drover started, ends its stale `wait` processes, then finishes the remaining calls | Drover leads its own process group and records it in meta.json before the first dispatch; the wait is bounded. Before signalling a recorded process, drover checks the boot ID and that the process is a herder process started after the run began, so a reused PID is never signalled |
| Ctrl-C (D15) | Drover stops dispatching, exits, and prints the running workers' herder run IDs. It never kills a herder dispatch, resume or stop: those finish, and only waits are cancelled. `drover resume` collects their results; `herder stop` ends them, and a call stopped that way is `failed` on the next resume and retried on the one after | Same path as an executor error with an unknown outcome: the attempts stay open |
| Two drovers on one run | The second `drover resume` is refused while the first is alive | An exclusive lock on the run directory, released by the kernel when drover exits |
| Code changed under a run | The workflow stops with an error naming the change, and `drover resume` refuses the run; a new run reviews the new code | Pinned HEAD and uncommitted-change hash (step 3) |
| Provider-wide failure (quota, login, unknown model) | Every call on that route is `failed`; drover lists the failed calls, exits 3, and resume retries them once the cause is fixed | Drover does not parse failure text; herder should report a structured failure cause (follow-up) |
| Route changed on resume (file or `--route`) | Calls on that route re-dispatch under a new key; calls on other routes return from the journal | D7, D8 |
| Launch or provider error | That call is `failed` when herder reports the run failed or no run started; resume retries it once under a new attempt suffix | Attempt suffix journaled before dispatch |
| Executor error with an unknown outcome (herder unreachable, unreadable output, drover cancelled) | The workflow ends with that error; the attempt stays open and the next resume replays it under the same request ID | The engine settles only from an executor outcome, never from a Go error |

## Prior art

A survey on 2026-12-26 (E11) found the same script model in Claude Code's dynamic workflows (proprietary) and in several MIT clones. None runs Vibe, isolates employer checkouts, or recovers a half-finished call exactly.

| Project | Overlap | What drover does differently |
|---|---|---|
| open-dynamic-workflow, codex-dynamic-workflows | `agent` / `parallel` / `pipeline` over Claude Code, Codex or Gemini CLIs; model per call, schema retries, budget, worktrees, resume | Hermetic Starlark instead of JavaScript; call-position keys and an fsynced journal instead of best-effort replay; Vibe; herder isolation |
| Claw Orchestrator | Cross-engine council (a refuter on another engine per finding), schema retry, spend caps | A script instead of a JSON node graph; exactly-once per attempt instead of at-least-once |
| Archon | YAML graphs over Claude Code and Codex, database-backed resume, an explicit "outcome unknown" state | A script language and a correction turn; drover's open attempt plays the role of "outcome unknown" |
| Zeron #712, Coder #31189 | Starlark plus a journal keyed by call site | Both were closed unmerged; drover ships the idea |

Borrowed: Claude Code's primitive names, so scripts stay portable; a hash of the script recorded per run, so a resume notices a changed script; and the lessons from reading their code (E12): pinning the reviewed code, keeping the first report after a correction, a call cap, the run lock, verified process signalling, and a per-call deadline.

Deferred: the CLIs' own structured-output flags (`--json-schema`, `--output-schema`). They reduce the final message to JSON, which breaks the full-report contract (D9), and herder passes neither (Codex extras are limited to `--image` and `-p`, and F0 refuses extras on isolated Claude).

## What changes vs. what stays

| Component | Change |
|---|---|
| `drover` repo | New |
| Herder | F0: Claude on isolated checkouts needs a listed gateway URL and no provider switch (D11); F1: additive `attempt_usage{N}` (input, output, cached tokens, `cost_usd`, effective model) in run.json, recorded per attempt as a delta with a partial or unknown flag, charging stopped and killed attempts, keeping cache reads separate, and deriving `cost_usd` from tokens where the CLI reports none (resumed sessions misreport usage in known ways, E12); F4-lite: last message written only after `Intent::Stopped` is saved, so a killed Codex run never reads `finished`. No F2, no F3, no protected-run change |
| ai-skills council and swarm | No change in v0; drover reads `presets.json` as it is. A drover route is added later and becomes the default after the A/B replay (D13); the council host keeps writing `.vibe-council` files and stamping |
| Claude Code ultracode | No change |
| Chill | No change |

## Rollout

1. **Herder F0: a listed gateway for Claude on isolated checkouts.**
   - Exit: on an isolated checkout, a Claude dispatch is refused when `ANTHROPIC_BASE_URL` is unset or unlisted or a provider switch is set; a listed gateway passes; other checkouts behave as in 0.13.1.
2. **v0, drover on herder with F0, review mode.**
   - Scope: Starlark runtime, the three route layers, journal, brief contract, schema validation, report files, semaphore, call cap, code pin, run lock, `drover run|resume|status`.
   - Exit: the acceptance criteria below pass against real herder with one reviewer per executor.
3. **Herder F1: usage and effective model per attempt.**
   - Exit: `report --json` shows usage for Vibe, Codex and Claude runs; drover enforces a budget.
4. **Herder F4-lite: keep the last agent message on kill.**
   - Exit: a deadline kill leaves a non-empty partial report and the run still reads `stopped`.
5. **Implementation waves (D16).**
   - Exit: two parallel packets on a scratch repo against the stub herder, then one real wave; a writer that edits the main checkout stops the run through the pin; a kill during verification and a resume re-run the verification without a second launch.
6. **ai-skills route.**
   - Council and swarm gain a drover route; the 2026-12-26 A/B harness replays one round on drover vs the current route, and drover becomes the default when it is at least as good (D13).

## Acceptance criteria

- A 3-reviewer panel on Vibe, Codex and Claude returns a non-null, schema-valid result from each executor, and each report file exists.
- Every rendered brief passes herder's `check_brief.sh` in review mode (contract test).
- Two identical `drover run` invocations produce distinct herder run IDs.
- With the third reviewer held back, killing drover after two reviewers finish and resuming dispatches exactly one new reviewer run; killing after all three were accepted dispatches zero.
- A serial two-call workflow with a budget below one call's usage stops before the second dispatch with a budget error (needs F1). In v0, a workflow with `max_calls` set to 1 stops before its second dispatch with a call-cap error.
- Resuming after a commit or an uncommitted edit to the reviewed checkout is refused, and an edit made while a run is live stops it before its next dispatch.
- After Ctrl-C during a panel, `drover resume` returns the running reviewers' results without dispatching them again.
- A script that names an unknown global or a rejected option fails before any dispatch.
- A `--route` flag overrides `routes.toml`, which overrides the `presets.json` defaults; resuming with one route changed re-dispatches only that route's calls.
- On an isolated checkout, a Claude-routed call is refused before launch unless herder sees a listed gateway URL and no provider switch (F0).

## Risks

| Risk | Likelihood | Consequence | Mitigation |
|---|---|---|---|
| Reviewers skip the final JSON block | Medium | `schema_null` | One corrective resume; schema in the brief contract |
| Herder JSON contract changes before 1.0 | Low | Drover breaks | Pin herder version; contract test against `--json` |
| Claude cap ($700/30 days) hit by Opus members | Medium | Member fails | Route change re-dispatches under a new key (D8) |
| Unresolved receipt after a herder crash | Low | A call needs a manual decision | `drover status` lists it with its request ID. v0 has no command to settle it: start a new run. Add `drover resolve <run> <path> --relaunch\|--fail` if it ever happens |

## Open questions

1. Repo name: `drover` is a working name; check for clashes with existing projects before publishing (Chris).
2. License, before publishing: Apache-2.0 OR MIT as in herder, unless Chris prefers another (Chris).

## Evidence index

| ID | Source | Date | Supports |
|---|---|---|---|
| E1 | Claude Code 2.1.352 workflow docs and binary strings; mixed-model probe (4 models, one workflow, 5.7 s) | 2026-12-26 | Ultracode feature set |
| E2 | Council A/B, `/tmp/abtest` (scoring rules, both arms, blind scorer) | 2026-12-26 | Council numbers, skill override |
| E3 | Swarm A/B, `/tmp/abtest/swarm` | 2026-12-26 | Swarm numbers |
| E4 | Herder run audit of `~/.local/state/herder/runs` (64 runs, 2026-12-08..15) | 2026-12-25 | Hard kills |
| E5 | Herder source scan at 5f66d59 (dispatch.rs, domain.rs, runs.rs, wait.rs, verify-herder skill) | 2026-12-26 | Envelope, idempotency, F1-F4 impact |
| E6 | Spike A, `/tmp/drover-spike.lZZq/out-a.txt` | 2026-12-26 | QuickJS results |
| E7 | Spike B, `/tmp/drover-spike.lZZq/out-b.txt` | 2026-12-26 | Starlark results |
| E8 | Council design round 1, `/tmp/vibe-council/05da76e3/drover-design-1/` (Opus, Neon, Astra; all changes_requested, 2 P0 and 15 P1 combined, all addressed in r2) | 2026-12-26 | r2 changes, D2 recommendation |
| E9 | Herder `src/isolation.rs` at 5f66d59 (`claude_gateway` accepts any non-empty `ANTHROPIC_BASE_URL`); ai-skills `herder_round.py` allows only Vibe and Codex reviewers; no herder MCP server in the Vibe, Claude or Codex configs | 2026-12-26 | D11 |
| E10 | Lifecycle model check, `.vibe-council/statechart-1/report.md` (TLA+, one call, 2 attempts; 7,377,372 states with the fixes, all six rules hold; two rules broke without them) | 2026-12-26 | Steps 3-5, unresolved rule, orphan wait, executor errors |
| E11 | Prior-art survey (subagent with web search; two closest projects spot-checked), saved in the session scratchpad | 2026-12-26 | D14, Prior art |
| E12 | Prior-art code reading (subagent; source of open-dynamic-workflow, codex-dynamic-workflows, Claw Orchestrator, Archon and Zeron #712 at pinned commits; 12 lessons, each checked against drover and herder code before adoption), saved in the session scratchpad | 2026-12-26 | r5 changes, D15 |
| E13 | Packets design council, `.vibe-council/packets-design-1/` (Opus max, Neon xhigh, Astra xhigh; 2 P0 and 16 P1 combined, verified against drover, herder 0.14.0 and implementer-core). M2a timing from the writer's session logs: first write 14 of 266 minutes to the stamp, fix turns 96, review and triage 155 | 2026-12-26 | r6 changes, D16 |

## Appendix: script language comparison

Chris chose B on 2026-12-26 (D2). Both options passed the same spike (E6, E7): one council panel workflow (3 reviewers, a pipelined checker per finding) against a fake 300 ms `agent()` that ignores options.

| | A: Claude Code syntax on QuickJS | B: Starlark |
|---|---|---|
| Ultracode file reuse | Same syntax; ran after a loader rewrote `export` and wrapped the top-level `return`. Options still need the compatibility table, so semantics are not identical | No reuse; ported by hand (72 -> 98 lines) |
| Parallel and pipeline | 603-608 ms for 9 calls (2.7 s serial) | 603-610 ms |
| Journal replay | 0 calls on rerun, only with results replayed in original arrival order | 0 calls; call-tree keys are timing-independent |
| Determinism | Block-list (`Date.now`, `new Date()`, `Math.random` throw); `eval`, `WeakRef` remain unless removed | No clock, random or I/O by design |
| Toolchain | cgo and a C compiler; 10.8 s cold build, 9.0 MB | Pure Go; 2.3 s cold build, 7.1 MB |
| Crash surface | QuickJS C code; a stack limit is mandatory | Go only |
| Kill and resume | Not tested in the spike | Not tested in the spike |

- **Council position (E8):** all three members recommended B for v0. Under A the advantage shrinks to shared syntax, while cgo, the C crash surface and order-dependent replay remain.
- **When A would win:** one source file for ultracode and drover as a binding requirement.
