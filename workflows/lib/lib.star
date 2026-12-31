# Shared library for drover built-in workflows. Load with:
#   load("@drover/lib", "check_path", "check_name", "overlap", "REVIEW_RUBRIC", "with_family")
#
# All exported names are PUBLIC (no leading underscore): the Starlark
# resolver rejects load() of names with leading underscores.
#
# This module is pure: no args, no plan, no agent/implement/parallel calls
# at the top level. Every export is a frozen value or a pure function.

# check_path mirrors the engine's checkRelPath exactly so an invalid path
# fails before any launch: relative, no leading slash, no glob metacharacter,
# and no empty, "." or ".." segment. A bare ".git" segment is refused too, so
# a path prefix can never authorize a write into git metadata. A single
# trailing "/" on a directory path is allowed (the engine normalizes it
# away); a doubled one still leaves an empty segment. `source` names the
# calling workflow in error messages; `pid` names the packet/arm/case the
# path belongs to.
def check_path(source, pid, p):
    if not p:
        fail(source + ": " + pid + " has an empty path")
    if p.startswith("/"):
        fail(source + ": " + pid + " path " + p + " is absolute")
    for glob_char in ["*", "?", "["]:
        if glob_char in p:
            fail(source + ": " + pid + " path " + p + " is a glob pattern: paths accepts literal file or directory prefixes (e.g. cmd/drover/), not glob patterns")
    q = p[:-1] if p.endswith("/") else p
    for seg in q.split("/"):
        if seg == "" or seg == "." or seg == "..":
            fail(source + ": " + pid + " path " + p + " has a bad segment " + seg)
        if seg == ".git":
            fail(source + ": " + pid + " path " + p + " addresses git metadata (.git); refusing")

# check_name keeps ids and labels out of artifact paths and call labels:
# filepath.Join cleans "/", "\\", ".." and NUL away, so distinct raw names
# could otherwise normalize to the same destination file and overwrite
# review evidence. `source` names the calling workflow; `kind` names what
# the value is (e.g. "arm id", "packet id", "member label").
def check_name(source, kind, name):
    for bad in ["/", "\\", "..", "\x00"]:
        if bad in name:
            fail(source + ": " + kind + " " + name + " contains a forbidden path character")

# overlap reports whether two repo-relative paths overlap: equal after
# stripping trailing slashes, or one is a directory prefix of the other.
def overlap(a, b):
    a = a.rstrip("/")
    b = b.rstrip("/")
    return a == b or b.startswith(a + "/") or a.startswith(b + "/")

# REVIEW_RUBRIC is the shared severity/blocking rubric rendered into review
# prompts. The JSON schema is never rendered into prompt prose (PD3): the
# herder backend's brief contract appends it on every agent(..., schema=...)
# call, so each workflow's schema constant is the single source of truth.
REVIEW_RUBRIC = """Severity and blocking rubric (set blocking on every finding):
P0: always blocking (critical correctness, security, data loss, core break).
P1 blocking=true: real correctness bug, security/isolation hole, data loss/corruption, race/deadlock, or broken external/persisted contract reachable from a production caller.
P1 blocking=false: rare/defensive edge case or non-critical polish; logged to backlog, does not block moving forward.
P2/P3: always blocking=false (backlog only, never checked)."""

# with_family returns a copy of member dict m with a "family" field: the
# explicit family when present, else inferred from the model prefix
# (claude->anthropic, gpt->openai, gemini->google, mistral->mistral,
# deepseek->deepseek, else the model string itself).
def with_family(m):
    if m.get("family"):
        return m
    family = m["model"]
    for prefix, fam in [("claude", "anthropic"), ("gpt", "openai"), ("gemini", "google"), ("mistral", "mistral"), ("deepseek", "deepseek")]:
        if m["model"].startswith(prefix):
            family = fam
    m2 = dict(m)
    m2["family"] = family
    return m2
