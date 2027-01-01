# Workflow Review Invariants

Invariants for `workflows/*.star`. Every change must preserve all of these.

## Fixed-slot parallel() for resume-stable call paths
- [ ] Every stage runs as ONE `parallel()` over a fixed slot per packet (or
  per packet-member pair); a slot with no call gets a `lambda: None` no-op
  thunk so call-tree paths and journaled keys never shift across resume.
- [ ] Captured inputs are built fresh before the `parallel()` call and never
  mutated afterwards, so parallel()'s freeze is safe (no frozen-closure
  mutation).

## Upfront validation
- [ ] All path, id, and label validation happens in `_validate()` before any
  `implement()` or `agent()` dispatch; an invalid manifest dispatches zero
  calls.
- [ ] Packet ids and review member labels reject `/`, `\`, `..`, and NUL so
  artifact paths cannot be escaped or normalized to collide.
- [ ] Packet paths are relative, have no empty/`.`/`..` segments, and are
  pairwise disjoint (prefix overlap fails upfront).
- [ ] Review member models and labels are unique across the roster.

## Verdict-vs-findings consistency
- [ ] `consistent_review(r)` (the `_consistent` contract, owned once in
  `workflows/lib/council.star`) checks that a review's verdict reconciles with
  its findings: `approve` requires zero blocking findings; `block` /
  `changes_requested` requires at least one blocking finding. A blocking
  finding is a P0, or a P1 with `blocking=true`; a backlogged P1 does not
  block and therefore does not make an `approve` inconsistent.
- [ ] An inconsistent review can never clear a packet (fail closed).

## Disputed findings and scoped rechecks
- [ ] `check_mode="disputed"` spends checkers where the round is uncertain: a
  P0 is always double-checked, a lone dissenter's blocking P1 is double-checked
  by two distinct peer families (so the gate cannot oscillate with the checker
  pick), and two or more dissenters check P0s only.
- [ ] A two-peer P1 blocks only when every assigned peer upholds with
  `blocking=true`; an assigned peer that misses leaves it unchecked and the
  gate incomplete (fail closed).
- [ ] The two-peer rule needs two DISTINCT peer families. When the roster holds
  fewer than the finding asked for (a two-member panel, say), that short roster
  never settles the finding: `adjudicate_findings` compares the peers each
  finding REQUIRED (`required`) against the ones actually assigned (`expected`)
  and keeps the finding on its author's blocking flag, like a P0 only one peer
  can ever check.
- [ ] ANY assigned checker that missed (`exp > 0 and len(checks) < exp`) makes
  the gate incomplete, not only one checking a P0 or a blocking P1: with
  `check_all_p1` a retry of that checker can later promote an originally
  non-blocking P1 to `blocking=true`, so a round it missed must not read as
  settled.
- [ ] `mode="recheck"` validates its `recheck{r1_identity, r1_head, findings}`
  manifest upfront and confines the reviewer to the delta, its enclosing
  functions, and its affected callers.

## One calibrated adjudication, shared by council and ship
- [ ] `workflows/lib/council.star` is the single owner of `consistent_review`
  (the `_consistent` contract above), `validate_threat_model`,
  `validate_deferred`, `deferred_block`, `calibration_blocks`,
  `validate_check_opts`, `peer_check_thunks`, `collect_peer_checks` and
  `adjudicate_findings`; no workflow keeps a second copy (`workflows/ship.star`
  loads them).
- [ ] `consistent_review` reconciles a reply's `counts` object only when its
  caller passes `check_counts=True`: council does (its REVIEW schema defines that
  object), ship does not (its schemas constrain verdict and findings only, so
  indexing `counts` there would crash on an unconstrained reply).
- [ ] `peer_check_thunks`/`collect_peer_checks` are parameterized by the caller's
  dispatch thunk, and the caller owns `parallel()` and `phase()`, so ship's
  `check` phase and its per-packet worktree or `base=composed` target never move
  into the library.
- [ ] `workflows/lib/council.star` NEVER spells a `base=` keyword argument or a
  `compose_tree()` reference: `ScriptUsesComposition` walks every loaded module,
  so either one would bump a standalone `council.star` run from metaVersion 5 to
  8. A guard test asserts `ScriptUsesComposition` is false over
  `workflows/council.star` plus its resolved `@drover/*` modules.
- [ ] Under `ship`'s `review.scope "per_packet"` the check stage is one fixed
  `parallel()` slot per packet, and a packet whose review is untrustworthy (a
  member that never answered, a self-contradicting reply, or an `implement()` that
  never settled) spends no checker: its findings stay unchecked and its own gate
  incomplete, never a sibling's. A packet that recovers on resume therefore fills
  its own slot instead of shifting a settled sibling's. `review.scope "integrated"`
  reviews ONE composed tree, so its check wave is a single round — one slot, no
  per-packet split to shift.
- [ ] `peer_check_thunks` is pure and its batch metadata carries cids only: a caller
  runs its thunks inside `parallel()`, which freezes everything the thunks capture,
  so the findings must stay mutable for `adjudicate_findings`.
- [ ] `ship` peer checking is opt-in and backward compatible: `review.check_mode`
  and `review.check` omitted resolve to `"off"`, so a manifest that names neither
  dispatches exactly the calls (and journal keys) it always did.
- [ ] Under either scope, a refuted or peer-downgraded finding never triggers a
  fix round and never invokes a recheck; an incomplete gate fails closed to
  `status="blocked"` with `block_reason="reviewer_failed"`, never `"ready"`.
- [ ] A surviving blocking finding keeps its `packet` attribution into the fix
  selection (`"*"` included), so an attributed fix targets only that packet.

## PD3 schema single source of truth
- [ ] JSON schemas are NEVER rendered into prompt prose; the herder backend's
  brief contract appends them on every `agent(..., schema=...)` call.
- [ ] Each schema constant (REVIEW_SCHEMA, RECHECK_SCHEMA, REVIEW) is the
  single source of truth for its shape.

## Every required member must answer
- [ ] A review member returning `None` (failed call, invalid schema) during
  R1 or recheck blocks the packet; silence is never consent.
- [ ] Clean clearance requires every configured member to have answered
  consistently with zero blocking findings.
