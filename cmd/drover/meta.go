package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"time"

	"github.com/Shaance/drover/internal/atomicfile"
	"github.com/Shaance/drover/internal/checkout"
	"github.com/Shaance/drover/internal/proc"
	"golang.org/x/sys/unix"
)

// metaVersion is the meta.json format version this drover writes and
// understands. readMeta fails closed on anything newer; an absent version
// decodes as 0 (a v0 run) and stays resumable. Version 2 marks runs carrying
// F1 budgets, so a pre-F1 drover (version 1) refuses to resume them instead
// of silently stripping the limits. Version 3 marks runs carrying load()
// module snapshots, so a pre-module drover refuses to resume them instead of
// silently running without the pinned modules. Version 4 marks runs whose
// script calls implement(), carrying the one-turn verify-repair lifecycle: a
// v3 drover resuming one would settle the repaired attempt on its stale
// turn-1 verification and skip the repair, so it refuses them instead.
// Version 5 marks runs carrying the engine-layer bounded infra retry: their
// attempts can span several herder turns (/retry<k> resumes) with turn-keyed
// cumulative turn_usage lines, replay and budget semantics a pre-v5 drover
// would mis-execute, so it refuses them instead. Version 6 marks runs
// carrying fallback spillover: their dispatch lines can carry a chosen_alias
// and a route that differs from the call key's primary route, replay
// semantics a pre-v6 drover would mis-execute, so it refuses them instead.
// Version 7 marks a dirty-base run (base_commit). Version 8 marks a run
// using the composition surface: compose_tree() and the opt-in base= option
// (base-pinned implement()/agent() calls re-key, base-pinned reviews run in
// temporary worktrees and compositions persist in compositions.json), all
// semantics a pre-v8 drover would silently mis-execute, so it refuses them.
// Version 9 marks a run whose script passes the per-call deadline= option:
// a pre-v9 binary rejects it as an unknown option, so it must refuse the run
// at readMeta rather than unlink result.json before rejecting the call.
const metaVersion = 9

// metaVersionDirectRepair is the version that introduced the one-turn
// verify-repair lifecycle. Kept independent of metaVersion so a later bump
// never changes which resumed runs may repair.
const metaVersionDirectRepair = 4

// metaVersionInfraRetry is the version that introduced the engine-layer
// bounded infra retry, turn-keyed turn_usage, and @<effort> --route grammar.
// Kept independent of metaVersion so a later bump (v6+) never changes which
// resumed runs may retry or misclassifies v5 saved @effort flags as legacy.
const metaVersionInfraRetry = 5

// metaVersionRouteEffort is the version that introduced @<effort> in --route.
const metaVersionRouteEffort = 5

// metaVersionFallback is the version that introduced fallback spillover:
// dispatch lines carrying chosen_alias and a chosen route that differs from
// the call key's primary route. Kept independent of metaVersion so a later
// bump never changes which resumed runs may spill.
const metaVersionFallback = 6

// metaVersionFromDirty is the version that introduced a dirty-base run: the
// checkout's uncommitted working tree is snapshotted into the object database
// as BaseCommit, the base every implement() call is cut from. A pre-v7 binary
// would silently ignore base_commit and cut its worktrees from Pin.Head,
// dropping the user's dirty work from every packet, so it refuses the run at
// readMeta instead. Kept independent of metaVersion so a later bump never
// changes which resumed runs keep a dirty base.
const metaVersionFromDirty = 7

// metaVersionComposed is the version that introduced compose_tree() and the
// opt-in base= option: composed commits persisted in <runDir>/compositions.json
// with their packs, base-pinned calls and review worktrees. A pre-v8 binary
// would reject compose_tree and base as unknown, and would mis-execute a
// v8 journal, so it refuses the run at readMeta instead. Kept independent of
// metaVersion so a later bump never changes which resumed runs may compose.
const metaVersionComposed = 8

// metaVersionDeadline is the version that introduced the per-call deadline=
// keyword option on agent() and implement(). A pre-v9 binary rejects the
// option as unknown at the call, after unlinking result.json and replaying
// the journal, so a v9 run refuses to resume there at readMeta.
//
// The tier is derived at run creation only (ScriptUsesDeadline in `drover
// run`); a resume never re-derives it, because upgrading a pre-v9 run to v9
// would switch off that run's own gates (DisableFallbacks, DisableComposition,
// the pre-v5 route grammar, the land_dag v8 checks). A pre-v9 run resumed
// under this binary keeps its version and refuses deadline= through the
// engine's DisableDeadline gate, so an indirect **kwargs call the static scan
// cannot see still fails closed. Kept independent of metaVersion so a later
// bump never changes which resumed runs may bound calls per call.
const metaVersionDeadline = 9

// metaVersionFor returns the version a run writes: 8 when the script uses the
// composition surface (compose_tree() or base=), 7 for a dirty-base run (its
// base_commit is a snapshot commit a pre-v7 binary would ignore), 6 when the
// script uses the allow_fallback= keyword syntax at all (a pre-v6 binary
// rejects the option as unknown, so it must refuse the run at readMeta
// instead of mis-executing fallback dispatch lines), 5 when the
// engine-layer infra retry is enabled (multi-turn attempts with /retry<k>
// resumes and turn-keyed cumulative turn_usage lines), 4 when the script
// calls implement() (one-turn verify repair), 3 when it loads modules
// (snapshotted under <runDir>/modules/ with ModuleHashes pinning them), 2
// when F1 budgets are set, 1 — byte-identical to pre-F1 — when none applies.
// --no-retry passes infraRetry=false and preserves the lower tiers. Resume
// never passes infraRetry=true: a legacy run never upgrades into the retry
// lifecycle mid-run.
//
// The per-call deadline= tier (v9) is applied at the call site, the same way
// a persisted @effort route bumps a run to v5: a script without deadline= must
// keep its exact lower tier, so the bump belongs to the one place that knows
// whether the script uses the option at all.
func metaVersionFor(maxTokens int64, maxUSD float64, hasModules, hasDirectRepair, infraRetry, hasFallback, fromDirty, hasComposition bool) int {
	switch {
	case hasComposition:
		return metaVersionComposed
	case fromDirty:
		return metaVersionFromDirty
	case hasFallback:
		return metaVersionFallback
	case infraRetry:
		return metaVersionInfraRetry
	case hasDirectRepair:
		return metaVersionDirectRepair
	case hasModules:
		return 3
	case maxTokens > 0 || maxUSD > 0:
		return 2
	}
	return 1
}

// meta is meta.json, the run's record: everything resume and status need.
type meta struct {
	Version int          `json:"version,omitempty"`
	RunID   string       `json:"run_id"`
	Repo    string       `json:"repo"`
	Pin     checkout.Pin `json:"pin"`
	// BaseCommit is the deterministic snapshot commit of the checkout's dirty
	// working tree (`drover run --from-dirty`), the base every implement()
	// call of the run is cut from and the base a dirty landing applies its
	// delta onto. Omitted (empty) for a clean run, whose meta.json stays
	// byte-identical.
	BaseCommit     string          `json:"base_commit,omitempty"`
	ScriptName     string          `json:"script_name"`
	ScriptSHA256   string          `json:"script_sha256"`
	HerderBin      string          `json:"herder_bin"`
	HerderStateDir string          `json:"herder_state_dir"`
	Routes         json.RawMessage `json:"routes"`
	RouteFlags     []string        `json:"route_flags"`
	MaxCalls       int             `json:"max_calls"`
	MaxTokens      int64           `json:"max_tokens,omitempty"`
	MaxUSD         float64         `json:"max_usd,omitempty"`
	// NoRetry and NoDirectRepair decouple version-bump protection (persisted
	// @effort overrides that pre-v5 binaries would mis-parse, and the
	// allow_fallback syntax that pre-v6 binaries reject) from retry and
	// verify-repair eligibility: a --no-retry run, or a legacy run resumed
	// into a higher version, sets these flags so its original lifecycle
	// semantics stay unchanged across the bump.
	NoRetry        bool `json:"no_retry,omitempty"`
	NoDirectRepair bool `json:"no_direct_repair,omitempty"`
	// ModuleHashes pins every loaded module's SHA256 by canonical module ID
	// ("@drover/lib" or "./helpers/a.star"). The module bytes are snapshotted
	// at <runDir>/modules/<sha256>.star; resume reloads and re-verifies each
	// one, failing closed on a missing or tampered snapshot. Empty (omitted)
	// for runs whose script has no load() statements: those stay v1/v2
	// byte-compatible.
	ModuleHashes   map[string]string `json:"module_hashes,omitempty"`
	Cap            int               `json:"cap"`
	Deadline       string            `json:"deadline"`
	VerifyCap      int               `json:"verify_cap,omitempty"`
	VerifyDeadline string            `json:"verify_deadline,omitempty"`
	PGID           int               `json:"pgid"`
	BootID         string            `json:"boot_id"`
	Started        string            `json:"started"`
	Status         string            `json:"status"`
	// Terminal display summary for ls, stamped at the final status write,
	// cleared on resume; additive, so pre-upgrade meta.json still shows "-".
	Finished    string `json:"finished,omitempty"`
	CallsDone   *int   `json:"calls_done,omitempty"`
	CallsSeen   *int   `json:"calls_seen,omitempty"`
	CallsFailed *int   `json:"calls_failed,omitempty"`
	// Title is the human run title shown by ls and the compact status
	// header. Additive display field (omitempty): it changes no replay,
	// budget or module-loading semantics, so metaVersion does not bump.
	Title string `json:"title,omitempty"`
	// Phases is the terminal per-phase rollup (done/seen/failed per phase
	// name), stamped at the final status write and cleared on resume. It is
	// additive display metadata for tier-1 readers (ls, the web overview),
	// so metaVersion does not bump.
	Phases []metaPhase `json:"phases,omitempty"`
}

// metaPhase is one phase's terminal rollup on meta.json: the phase's
// headline call counts, in earliest-dispatch order.
type metaPhase struct {
	Name     string `json:"name"`
	Done     int    `json:"done"`
	Seen     int    `json:"seen"`
	Failed   int    `json:"failed"`
	Complete bool   `json:"complete"`
}

// isDirtyBase reports whether the run's base is a dirty-tree snapshot commit
// distinct from the checkout's HEAD.
func (m *meta) isDirtyBase() bool { return m.BaseCommit != "" && m.BaseCommit != m.Pin.Head }

// baseSHA is the commit the run's implement() calls and landing base on: the
// dirty snapshot commit when there is one, else the pinned HEAD.
func (m *meta) baseSHA() string {
	if m.BaseCommit != "" {
		return m.BaseCommit
	}
	return m.Pin.Head
}

// snapshotPackPath is where the run keeps the packfile holding its snapshot
// commit against `git gc --prune=now`.
func snapshotPackPath(runDir string) string { return filepath.Join(runDir, "snapshot.pack") }

// pendingLandPackPath is where a dirty-delta landing keeps the composed
// commit it is about to apply, so a `git gc --prune=now` between the crash and
// the reconciliation cannot take the unreferenced composed tree the landing's
// postcondition is checked against.
func pendingLandPackPath(runDir string) string { return filepath.Join(runDir, "pending-land.pack") }

// removePendingLandPack drops the pending landing's packfile, ignoring a
// missing one: nothing is left to reconcile once the landing resolved.
func removePendingLandPack(runDir string) {
	if err := os.Remove(pendingLandPackPath(runDir)); err != nil && !os.IsNotExist(err) {
		fmt.Fprintf(os.Stderr, "drover: removing %s: %v\n", pendingLandPackPath(runDir), err)
	}
}

func metaPath(runDir string) string { return filepath.Join(runDir, "meta.json") }

// The run-directory layout: <stateDir>/runs/<runID> and its lock file.
func runsDir(stateDir string) string           { return filepath.Join(stateDir, "runs") }
func runDirPath(stateDir, runID string) string { return filepath.Join(runsDir(stateDir), runID) }
func lockPath(runDir string) string            { return filepath.Join(runDir, "lock") }

func readMeta(runDir string) (*meta, error) {
	data, err := os.ReadFile(metaPath(runDir))
	if err != nil {
		return nil, err
	}
	var m meta
	if err := json.Unmarshal(data, &m); err != nil {
		return nil, fmt.Errorf("meta.json: %w", err)
	}
	// The stored max_usd literal is validated as written, not only as
	// decoded: a hand-edited nonzero literal that underflows to zero (or a
	// negative zero) would silently mean "unlimited" on resume.
	var raw struct {
		MaxUSD json.RawMessage `json:"max_usd"`
	}
	if err := json.Unmarshal(data, &raw); err != nil {
		return nil, fmt.Errorf("meta.json: %w", err)
	}
	if len(raw.MaxUSD) > 0 && string(raw.MaxUSD) != "null" {
		if _, ok := parseUSDLiteral(string(raw.MaxUSD)); !ok {
			return nil, fmt.Errorf("meta.json: bad max_usd %s: must be a non-negative finite number within the supported range, and a nonzero literal must not underflow to zero", raw.MaxUSD)
		}
	}
	if m.Version > metaVersion {
		return nil, fmt.Errorf("meta.json: version %d is newer than this drover understands (%d)", m.Version, metaVersion)
	}
	return &m, nil
}

func writeMeta(runDir string, m *meta) error {
	data, err := json.MarshalIndent(m, "", "  ")
	if err != nil {
		return err
	}
	return atomicfile.Write(metaPath(runDir), data, 0o644)
}

// setStatus updates the in-memory record and persists it. A write failure is
// returned so the caller can report it; the journal stays authoritative and a
// retry regenerates the final files without relaunching.
func setStatus(runDir string, m *meta, status string) error {
	m.Status = status
	return writeMeta(runDir, m)
}

// leadGroup makes drover lead its process group when it does not already, so
// resume can find the herder children a killed drover started. Limit: when
// setpgid moves drover out of the terminal's foreground group (a parent
// without job control, like a shell script or make), Ctrl-C reaches the
// parent and not drover, so the interrupt pause does not happen.
func leadGroup() int {
	// EPERM means drover is a session leader and already leads its group.
	if err := unix.Setpgid(0, 0); err != nil && !errors.Is(err, unix.EPERM) {
		fmt.Fprintf(os.Stderr, "drover: setpgid: %v\n", err)
	}
	pgid, err := unix.Getpgid(0)
	if err != nil {
		return os.Getpid()
	}
	return pgid
}

// recordProcess stamps the process group, boot ID and start time into m
// before the first dispatch, so a later resume can find and wait for the
// herder processes a killed drover leaves behind.
func recordProcess(m *meta) error {
	m.PGID = leadGroup()
	boot, err := proc.BootID()
	if err != nil {
		return err
	}
	m.BootID = boot
	start, err := proc.StartTime(os.Getpid())
	if err != nil {
		return err
	}
	m.Started = start.UTC().Format(time.RFC3339Nano)
	return nil
}

// reserveRunDir exclusively creates the run directory, retrying with a fresh
// ID on collision, and returns the reserved run ID and directory. An existing
// directory is never accepted: it could be an older unlocked run whose stored
// inputs a second run would overwrite.
func reserveRunDir(runsDir string, newID func() string) (string, string, error) {
	if err := os.MkdirAll(runsDir, 0o755); err != nil {
		return "", "", err
	}
	for attempts := 0; attempts < 100; attempts++ {
		id := newID()
		dir := filepath.Join(runsDir, id)
		if err := os.Mkdir(dir, 0o755); err == nil {
			return id, dir, nil
		} else if !os.IsExist(err) {
			return "", "", err
		}
	}
	return "", "", fmt.Errorf("run ID collision: no fresh run directory after 100 attempts")
}
