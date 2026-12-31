# Review Guide

Start here, then read the subsystem guide for the code you are touching:

- `internal/checkout/REVIEW.md` — git invocation safety, symlink boundaries, pin/land ref safety.
- `internal/engine/REVIEW.md` — single-lock admission, exact nano-dollar accounting, journal replay, retry bounds.
- `workflows/REVIEW.md` — fixed-slot `parallel()`, upfront validation, verdict-vs-findings consistency.

Every review also judges findings against the threat model below: a factually
true observation outside it is backlog, not a blocking finding.

## Threat model

Drover is a single-UID local developer CLI. The trust boundary is the repo
being inspected, not the person running drover: the operator already controls
the machine, so their own `$HOME`, `$XDG_CONFIG_HOME`, and
`~/.local/state/drover` contents are trusted inputs.

**Always P0/P1 blocking:**

- Untrusted repo contents executing code: `core.hooksPath`, `filter.*`,
  `merge.*.driver`, `textconv`, or a repo-supplied `.drover/workflows/` script
  that drover loads or runs.
- Checkout or index mutation during a read-only or planning operation (`pin`,
  `status`, `ls`, `logs --diff`, `land`'s pre-flight), including a stale
  `.git/index` refresh.
- Silent data loss or clobbered uncommitted edits: worktree writes, `land`
  landing over a dirty tree, `--from-dirty` snapshot gaps.
- Journal/replay nondeterminism or cross-run state corruption: a shifted
  `parallel()` slot, a replay key that re-sends a settled call, a budget or
  concurrency counter that double-counts across resume.
- Symlink escapes across an explicitly guarded boundary, where `os.OpenRoot` /
  `os.Lstat` contracts in `AGENTS.md` are the stated defense.

**Backlog (`P1 blocking=false` or `P2`):**

- An adversarial same-UID attacker who already owns `$HOME`,
  `$XDG_CONFIG_HOME`, or `~/.local/state/drover` directly, with no
  repo-controlled input crossing the boundary.
- Esoteric non-default host git configs that do not affect a standard local
  repo (exotic transports, legacy path/quote settings, unusual index versions).
