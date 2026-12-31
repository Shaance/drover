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
- [ ] `_consistent(r)` checks that a review's verdict reconciles with its
  findings: `approve` requires zero blocking findings; `block` /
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
- [ ] `mode="recheck"` validates its `recheck{r1_identity, r1_head, findings}`
  manifest upfront and confines the reviewer to the delta, its enclosing
  functions, and its affected callers.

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
