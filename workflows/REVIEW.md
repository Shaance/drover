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
  `changes_requested` requires at least one blocking finding.
- [ ] An inconsistent review can never clear a packet (fail closed).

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
