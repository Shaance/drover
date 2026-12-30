# Engine Review Invariants

Invariants for `internal/engine/`. Every change must preserve all of these.

## Single-lock admission, settle, stop latching
- [ ] `r.mu` alone guards stop state, dispatch admission, budget tally, and
  in-flight slots; lock order is always `r.mu` then `journal.mu`.
- [ ] `gate` holds `r.mu` across stop check, budget check, and dispatch append
  so no dispatch starts after a stop latches.
- [ ] `appendSettle` holds `r.mu` across the settle append and slot release;
  a persistence failure latches stop under the same hold.
- [ ] Stop is monotonic: once `r.stopped` is set it is never cleared.

## Exact integer nano-dollar USD
- [ ] All USD is exact `int64` nano-dollars via `usdToNanos`; no float compare.
- [ ] `MaxUSDCeiling` (1e6) enforced at every conversion; larger fails closed.
- [ ] `reserveAdd` returns false on int64 overflow; overflow fails closed.
- [ ] Sub-nano positive amounts round up to 1 nano, never silent zero.

## Reservation lifecycle
- [ ] Every admission (fresh, re-attached, corrective) charges exactly one
  in-flight slot, inc/dec under `r.mu` once per slot (`reserved` flag).
- [ ] Re-attached open attempts write no new dispatch line, not re-charged.
- [ ] Corrective turns of slotted attempts reuse the slot, no double-count.

## Journal replay dedup
- [ ] Replay keyed by `(key, attempt)`; settled keys replay with zero calls.
- [ ] `turn_usage` dedup: lines are keyed by `(key, attempt, turn)` and carry
  the CUMULATIVE spend through their turn; the tally counts only each
  attempt's highest-turn line, and a settle line replaces every turn's
  placeholder for the same `(key, attempt)`, so spend is never
  double-counted. Turn 1 omits the field (v1–v4 byte compatibility).
- [ ] Duplicate dispatch for an already-dispatched `(key, attempt)` is a no-op.

## Bounded in-session infra retry
- [ ] A retry turn is admitted only under `r.mu` through the same stop and
  budget gate as a corrective turn, after the failed turn's cumulative spend
  is durable; a refusal stops the workflow and leaves the attempt open.
- [ ] Both the run semaphore and the per-model slot are released BEFORE the
  backoff sleep (which watches `r.ctx` and the stop latch) and re-acquired
  through `acquireSlots`, so a backing-off model never starves a healthy one.
- [ ] The retry bound counts turns already reserved before a crash (recovered
  from the outcome's turn number), so a resume never exceeds
  `MaxInfraRetries` or re-sends an existing `/retry<k>` request ID.

## metaVersion gating (cmd/drover/meta.go boundary)
- [ ] `readMeta` fails closed on `version` newer than `metaVersion`.
- [ ] Stored `max_usd` literal is validated as written, not only decoded.
