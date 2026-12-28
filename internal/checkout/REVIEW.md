# Checkout Review Invariants

Invariants for `internal/checkout/` (pinning a work tree's reviewed state).
Every change must preserve all of these.

## Git invocation safety

- [ ] Every git call uses `--literal-pathspecs` so path arguments are never
  interpreted as glob patterns or magic pathspecs.
- [ ] All path listings (`ls-files`, `diff --name-only`) use `-z` NUL-delimited
  output and are split on NUL without trimming, so filenames with spaces,
  newlines, or quoting-triggering bytes survive verbatim.
- [ ] Worktree creation uses `--no-overwrite-ignore --no-squash` so existing
  files are never silently overwritten and merge commits are never created.
- [ ] Every git call passes `-c core.hooksPath=/dev/null` so no repo-configured
  hook (pre-commit, post-checkout, fsmonitor) ever executes.
- [ ] Ambient `GIT_*` environment variables (GIT_DIR, GIT_INDEX_FILE,
  GIT_CONFIG_COUNT, etc.) are stripped or overridden before every git call;
  only explicitly constructed env entries are added.
- [ ] `GIT_OPTIONAL_LOCKS=0` is set so read-only commands never take locks.

## Filesystem boundary safety

- [ ] `os.Lstat` (never `os.Stat`) is used at the symlink boundary so a
  symlink's own metadata is inspected, not its target's.
- [ ] Untracked entry hashing reads symlink link text via `os.Readlink`, never
  follows the link.
- [ ] The repo path is validated as the work tree root via `os.SameFile`
  against `git rev-parse --show-toplevel`, refusing subdirectory pins.

## TOCTOU and ref safety

- [ ] The target ref (HEAD) is revalidated immediately before any ref update
  or pin comparison, closing the time-of-check/time-of-use window.
- [ ] `Verify` re-reads the full pin (HEAD + changes hash) and compares both
  components; a mismatch on either returns `ChangedError`.
- [ ] The scratch index (`GIT_INDEX_FILE` copy) ensures `git diff` never writes
  the repo's real index, even when refreshing the stat cache.
