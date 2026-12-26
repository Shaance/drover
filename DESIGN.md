# Drover: one workflow runtime for Vibe, Codex and Claude

Status: Draft (2026-12-26). Script language decision open, see [Script language](#script-language-the-open-decision).

**In one sentence:** drover runs a workflow script (`agent()`, `parallel()`, `pipeline()`) and sends each agent call to Vibe, Codex or Claude through herder, so one panel or swarm definition works for every harness.

## TL;DR

- **Recommended:** a small Go CLI in its own repo. A deterministic script decides which agents run, in what order, on which model, and what each must return. Herder launches each agent. Drover validates results, journals every call for resume, enforces a token budget and a concurrency cap.
- **What changes now:** nothing in herder is required for v0. Drover uses herder 0.13.1 as it is: one keyed single-arm `dispatch` per agent call, run in parallel, plus `wait` and `report --json`. Herder later gains usage reporting (F1) and last-message recovery on kill (F4-lite).
- **What does not change:** herder's run records, envelopes, exit codes, protected-run lifecycle and its formal model; ai-skills council and swarm keep working on their current routes until drover replaces a route on evidence; chill is not involved; Claude Code ultracode keeps running its own workflows natively.
- **Open decision:** the script language. Option A runs Claude Code's workflow dialect unmodified on embedded QuickJS (cgo). Option B uses Starlark (pure Go) and needs every workflow ported. Both pass the same five runtime properties in a spike (E6, E7).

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

| Decision | Choice | Why | Impact | Status |
|---|---|---|---|---|
| D1 Runtime home | Own repo, Go | Versioned binary pinned by ai-skills like herder; Go fits subprocess and concurrency work; the boundary is herder's JSON CLI, so language parity with Rust herder is not needed | New repo `drover` | Decided (Chris, 2026-12-26) |
| D2 Script language | A: Claude Code dialect on QuickJS, or B: Starlark | See [Script language](#script-language-the-open-decision) | Determines whether one file runs in ultracode and drover | **Open** (Chris, after council round) |
| D3 Output validation | In drover, not herder | Drover already holds the schema; herder F2 would add a corrective-resume path that breaks two formal invariants for protected runs (E5) | Herder F2 dropped | Proposed |
| D4 Concurrency cap | Drover semaphore over parallel single-arm dispatches | Herder processes on one state dir are already safe; a herder `queued` state is not backward compatible (E5) | Herder F3 dropped | Proposed |
| D5 Herder changes | F1 usage + effective model; F4-lite: keep the last agent message when a run is killed | Budget needs usage; lost write-ups were the top herder failure (E4) | Two additive herder PRs | Proposed |
| D6 Chill | Out of v1 | A drover semaphore covers concurrency; chill admits builds by memory pressure | None now | Revisit if agents plus builds cause swapping |
| D7 Model routing | Drover routes file maps each script model name to executor, executor model and effort vocabulary | Scripts name models (`vertex_ai/gemini-4-neon`); herder needs an executor and that executor's alias | New config file | Proposed |

## Design

### How one agent call runs

1. The script calls `agent(prompt, {model, effort, schema, label, phase, isolation})`.
2. Drover computes the call key: the call's position in the call tree plus `sha256(prompt, options)`. If the journal holds a finished result for that key, it returns it without dispatching.
3. Otherwise drover dispatches the call through herder.
   - The routes file turns `model` into `(executor, executor_model, effort)`.
   - The brief is the prompt, plus, when `schema` is set, an instruction to end with one fenced JSON block.
   - Command: `herder --json dispatch --mode review|direct --executor <e> --model <m> --effort <x> --request-id <call key> --name <label> [--worktree]`.
4. Drover runs `herder --json wait --all --soft-deadline <s> --wrap-up <run>`, then `herder --json report <run>`.
5. With a schema, drover validates the last fenced JSON block of the report.
   - On failure it dispatches one corrective resume with the validation error (`herder resume --request-id <call key>/fix`).
   - A second failure returns `null` to the script.
6. Drover records the result, the herder run ID and usage in the journal, and returns the value to the script.

`parallel(thunks)` and `pipeline(items, stages...)` run calls concurrently under a semaphore (default 4, max 16). A failed branch becomes `null`; it never rejects the whole call.

```mermaid
flowchart LR
  S[workflow script] -->|agent call| D[drover]
  D -->|journal hit| S
  D -->|dispatch, wait, report --json| H[herder]
  H --> V[Vibe] & C[Codex] & L[Claude Code]
  D -->|validate, journal, budget| S
```

Text twin: the script calls drover; drover answers from the journal when it can, otherwise asks herder to dispatch, wait and report; herder runs Vibe, Codex or Claude Code; drover validates the output, journals it, counts its usage and returns it to the script.

### Files drover owns

| Path | Content | Consumer |
|---|---|---|
| `~/.config/drover/routes.toml` | Model name -> executor, executor model, effort map | Step 3 |
| `<state>/runs/<run>/script`, `args.json` | Exact inputs | Resume, audit |
| `<state>/runs/<run>/journal.jsonl` | One line per call: key, herder run ID, status, result or `null`, usage | Resume, budget |
| `<state>/runs/<run>/result.json` | The script's return value | Caller (Vibe root, CLI user) |

Herder keeps owning everything per agent run: run directory, report, resume identity.

### Guarantees

| Guarantee | Statement | Where enforced |
|---|---|---|
| Resume without rework | Rerunning a workflow returns journaled results and dispatches only calls without a finished result | Call key + herder `--request-id` replay |
| No duplicate launch after a crash | A dispatch interrupted after herder accepted it is recovered by the same request ID, never relaunched under a new one | Herder request receipts (E5) |
| Determinism | The script cannot read time, randomness, files or the network | Language sandbox (option A: removed built-ins; option B: by design) |
| Budget | Once recorded usage passes the run's budget, further `agent()` calls throw | Journal usage, needs herder F1 for Codex and Claude |
| Model per call | Each call runs on the routed executor and model, and the effective model is recorded | Routes file; herder F1 |

### Failure and recovery

| Failure | What the user sees | Requirement |
|---|---|---|
| Agent output fails the schema twice | The call returns `null`; the summary lists the member as `review_incomplete` | Script handles `null` (both spike ports do) |
| Agent exceeds its deadline | Herder wrap-up turn, then stop; with F4-lite, the last message becomes the report | `wait --soft-deadline` started right after dispatch |
| Drover process killed mid-run | `drover resume <run>` finishes the remaining calls; finished calls are not rerun | Journal fsync per line |
| Herder launch fails | That call returns `null` with the launch error in the journal | Never retried under a new request ID |
| Gateway or provider error | Same as launch failure; budget unaffected | Usage recorded only from completed attempts |

## Script language: the open decision

Both options passed the same spike on 2026-12-26 (E6, E7): one council panel workflow (3 reviewers, a pipelined checker per finding) with a fake 300 ms `agent()`.

| | A: Claude Code dialect on QuickJS | B: Starlark |
|---|---|---|
| Same file runs in ultracode | Yes, `council-panel.js` ran unmodified | No, ported by hand (72 -> 98 lines) |
| Parallel and pipeline | 603-608 ms for 9 calls (2.7 s serial) | 603-610 ms |
| Journal replay | 0 calls on rerun; needs results replayed in original arrival order | 0 calls; call-tree position keys are timing-independent |
| Determinism | Block-list: `Date.now`, `new Date()`, `Math.random` throw; `eval`, `WeakRef` remain unless removed | Built in: no clock, random or I/O |
| Toolchain | cgo and a C compiler; 10.8 s cold build, 9.0 MB binary | Pure Go; 2.3 s cold build, 7.1 MB |
| Crash surface | QuickJS C code; a stack limit is mandatory (recursion killed the process without it) | Go only |
| Glue code | 226 lines plus a regex loader to replace with a parser | 178 lines |

The same step in each language (excerpts from the spike):

```js
const results = await pipeline(members, reviewStage, checkStage)
```

```python
def main():
    results = pipeline(members, review_stage, check_stage)
```

- **Choose A** if the goal is one workflow file for ultracode and for Vibe and Codex. Claude Code's documented API becomes drover's spec, so there is no API to design. Cost: cgo, a hand-maintained sandbox, and ordered replay that breaks if anything but `agent()` becomes async.
- **Choose B** if drover is the only runtime that matters. Cost: every ultracode workflow is written twice and the two copies drift.
- **Revisit trigger for A:** a QuickJS crash or a sandbox escape in practice; for B: more than two workflows maintained in both languages.

## What changes vs. what stays

| Component | Change |
|---|---|
| `drover` repo | New |
| Herder | F1 usage and effective model (additive `attempt_usage` in run.json); F4-lite last-message recovery on kill. No F2, no F3, no protected-run behaviour change |
| ai-skills council and swarm | No change in v0; later a drover route next to Vibe Desktop and herder_round, chosen per round |
| Claude Code ultracode | No change; with option A it runs the same workflow files |
| Chill | No change |

## Rollout

1. **v0, drover only, on herder 0.13.1.**
   - Scope: script runtime, routes file, journal, schema validation, semaphore, `drover run|resume|status`.
   - Exit: the council panel runs on Vibe and Codex reviewers against real herder, and a killed run resumes without re-dispatching finished calls.
2. **Herder F1: usage and effective model per attempt.**
   - Exit: `report --json` shows usage for Vibe, Codex and Claude runs, and drover enforces a budget.
3. **Herder F4-lite: keep the last agent message when a run is killed.**
   - Written only after the stop intent is saved, so a killed run never reads `finished` (E5).
   - Exit: a deadline kill leaves a non-empty report.
4. **ai-skills route.**
   - Council and swarm gain a drover route.
   - The 2026-12-26 A/B harness replays one round on drover vs the current route before any default changes.

## Acceptance criteria

- `drover run council-panel` with 3 reviewers on 3 different executors finishes, and every result passes its schema or is `null`.
- Killing drover after 2 of 3 reviewers finish, then `drover resume`, dispatches exactly 1 reviewer (herder run count).
- A script calling `Date.now()` or reading a file fails before any dispatch.
- With F1, a run whose budget is 1 token stops after the first call with a budget error.

## Risks

| Risk | Likelihood | Consequence | Mitigation |
|---|---|---|---|
| Option A sandbox gap (eval, WeakRef, future built-ins) | Medium | Replay diverges | Minimal-intrinsics context; replay test in CI |
| Agents misread "end with one JSON block" | Medium | `null` results | One corrective resume; schema in the brief |
| Herder JSON contract changes before 1.0 | Low | Drover breaks | Pin herder version; contract test against `--json` |
| Claude cap ($700/30 days) hit by Opus members | Medium | Panel member fails | Routes file can swap executor or model per call |

## Open questions

1. Script language A or B (Chris, after the council round).
2. Repo name: `drover` is a working name (Chris).
3. Where the routes file's model list comes from: hand-written, or generated from ai-skills `presets.json` (Chris, before v0 exit).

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
