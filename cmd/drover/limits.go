package main

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"

	"github.com/Shaance/drover/internal/engine"
	"github.com/Shaance/drover/internal/proc"
	"github.com/Shaance/drover/internal/routes"
)

// limitsRow is one line of `drover limits` and one entry of GET /api/limits:
// the resolved scheduling limit for one configured model plus its live slot
// pool state. Both surfaces read one projection so they never disagree.
type limitsRow struct {
	Model            string `json:"model"`
	Executor         string `json:"executor"`
	UpstreamModel    string `json:"upstream_model"`
	RPM              int    `json:"rpm_limit"`
	MaxConcurrent    int    `json:"max_concurrent"`
	LaunchIntervalMs int    `json:"launch_interval_ms"`
	ActiveSlots      int    `json:"active_slots"`
	CooldownS        int    `json:"cooldown_s"`
	Recent429s       int    `json:"recent_429s"`
	Source           string `json:"source"`
}

// limitsEnvelope is the `drover limits --json` body.
type limitsEnvelope struct {
	GatewayURL string      `json:"gateway_url,omitempty"`
	FetchedAt  string      `json:"fetched_at,omitempty"`
	FetchError string      `json:"fetch_error,omitempty"`
	Models     []limitsRow `json:"models"`
}

// buildLimitRows projects every configured model's effective limit and live
// slot snapshot. Read-only: SlotPool.Inspect never creates a file.
func buildLimitRows(table *routes.Table, gw routes.GatewayLimitsCache, pool *proc.SlotPool) []limitsRow {
	effs := table.LimitRows(gw)
	rows := make([]limitsRow, 0, len(effs))
	for _, e := range effs {
		snap := pool.Inspect(e.SlotKey, e.MaxConcurrent)
		rows = append(rows, limitsRow{
			Model: e.Alias, Executor: e.Executor, UpstreamModel: e.Model,
			RPM: e.RPMLimit, MaxConcurrent: e.MaxConcurrent, LaunchIntervalMs: e.LaunchIntervalMs,
			ActiveSlots: snap.ActiveSlots, CooldownS: snap.CooldownRemaining, Recent429s: snap.Recent429s,
			Source: e.Source,
		})
	}
	return rows
}

// cmdLimits implements `drover limits [--refresh] [--json]`. It loads routes,
// resolves the cached (or freshly fetched) gateway limits and inspects the
// live slot pool. A gateway fetch failure is reported without failing the
// command, except under an explicit --refresh, which exits 1.
func cmdLimits(args []string, stdout, stderr io.Writer) int {
	var cli limitsCLI
	if code := parseCommandArgs("limits", args, &cli, stdout, stderr); code >= 0 {
		return code
	}
	src, err := routeSources(nil)
	if err != nil {
		return fail(stderr, 2, "%v", err)
	}
	table, err := routes.Load(src)
	if err != nil {
		return fail(stderr, exitCode(err), "%v", err)
	}
	stateDirPath, err := stateDir()
	if err != nil {
		return fail(stderr, 2, "%v", err)
	}
	// Gateway discovery is opt-in through a [gateway] table: without one the
	// ambient $LITELLM_BASE_URL is never contacted and no cached gateway
	// limits are consulted, so `drover limits` shows exactly what `drover run`
	// enforces. --refresh without a gateway is a usage error rather than a
	// silent no-op.
	if cli.Refresh && !table.GatewayConfigured() {
		return fail(stderr, 1, "drover limits: --refresh requires a [gateway] section in routes.toml (with base_url or $LITELLM_BASE_URL)")
	}
	var gw routes.GatewayLimitsCache
	var fetchErr string
	if table.GatewayConfigured() {
		gw, fetchErr = routes.DiscoverGatewayLimits(context.Background(), table.Gateway(), stateDirPath, cli.Refresh)
	} else {
		gw = cachedGatewayLimits(table, stateDirPath)
	}
	rows := buildLimitRows(table, gw, proc.NewSlotPool(stateDirPath))
	if cli.JSON {
		env := limitsEnvelope{GatewayURL: gwURL(table), FetchedAt: gw.FetchedAt, FetchError: fetchErr, Models: rows}
		out, _ := json.Marshal(env)
		fmt.Fprintln(stdout, string(out))
	} else {
		printLimitsTable(stdout, rows)
	}
	if fetchErr != "" {
		fmt.Fprintf(stderr, "drover limits: gateway limits unavailable: %s\n", fetchErr)
		if cli.Refresh {
			return 1
		}
	}
	return 0
}

// gwURL reports the configured gateway root, or "" when routes.toml carries
// no [gateway] table (the ambient $LITELLM_BASE_URL alone does not opt in).
func gwURL(table *routes.Table) string {
	if !table.GatewayConfigured() {
		return ""
	}
	return table.Gateway().ResolvedBaseURL()
}

// cachedGatewayLimits is the read-only gateway limits view shared by
// `drover limits` (when not fetching) and GET /api/limits: empty when
// routes.toml carries no [gateway] table, and empty when the cached snapshot
// names a different gateway than the configured one. Nothing `drover run`
// would not enforce is ever projected.
func cachedGatewayLimits(table *routes.Table, stateDir string) routes.GatewayLimitsCache {
	if !table.GatewayConfigured() {
		return routes.GatewayLimitsCache{}
	}
	cached := routes.ReadGatewayLimitsCache(stateDir)
	if cached.BaseURL != table.Gateway().ResolvedBaseURL() {
		return routes.GatewayLimitsCache{}
	}
	return cached
}

// printLimitsTable prints the aligned MODEL/RPM/SLOTS/COOLDOWN/429s(5m)/SOURCE
// table for the TTY view.
func printLimitsTable(w io.Writer, rows []limitsRow) {
	if len(rows) == 0 {
		fmt.Fprintln(w, "no configured models (add [models.<name>] or a presets.json)")
		return
	}
	modelW, sourceW := len("MODEL"), len("SOURCE")
	slots := make([]string, len(rows))
	cooldowns := make([]string, len(rows))
	for i, r := range rows {
		if len(r.Model) > modelW {
			modelW = len(r.Model)
		}
		if len(r.Source) > sourceW {
			sourceW = len(r.Source)
		}
		slots[i] = fmt.Sprintf("%d/%s", r.ActiveSlots, limitCapText(r.MaxConcurrent))
		cooldowns[i] = limitCooldownText(r.CooldownS)
	}
	fmt.Fprintf(w, "%-*s  %9s  %-8s  %-8s  %8s  %-*s\n", modelW, "MODEL", "RPM", "SLOTS", "COOLDOWN", "429s(5m)", sourceW, "SOURCE")
	for i, r := range rows {
		rpm := "unlimited"
		if r.RPM > 0 {
			rpm = fmt.Sprintf("%d", r.RPM)
		}
		fmt.Fprintf(w, "%-*s  %9s  %-8s  %-8s  %8d  %-*s\n",
			modelW, r.Model, rpm, slots[i], cooldowns[i], r.Recent429s, sourceW, r.Source)
	}
}

func limitCapText(maxConcurrent int) string {
	if maxConcurrent <= 0 {
		return "∞"
	}
	return fmt.Sprintf("%d", maxConcurrent)
}

func limitCooldownText(secs int) string {
	if secs <= 0 {
		return "-"
	}
	return fmt.Sprintf("%ds", secs)
}

// handleLimits serves GET /api/limits: a read-only, purely local projection
// of the cached gateway limits and the live slot pool. It never makes a
// network call and never creates a lock file.
func (s *webServer) handleLimits(w http.ResponseWriter, r *http.Request) {
	src, err := routeSources(nil)
	if err != nil {
		respondErr(w, 500, err.Error())
		return
	}
	table, err := routes.Load(src)
	if err != nil {
		// A malformed routes.toml is a local configuration error, not a
		// server failure: report it in the payload so the strip stays empty.
		respondJSON(w, limitsEnvelope{FetchError: err.Error(), Models: []limitsRow{}})
		return
	}
	gw := cachedGatewayLimits(table, s.stateDir)
	rows := buildLimitRows(table, gw, proc.NewSlotPool(s.stateDir))
	respondJSON(w, limitsEnvelope{GatewayURL: gwURL(table), FetchedAt: gw.FetchedAt, Models: rows})
}

// limitsContext is one invocation's resolved scheduling state: the gateway
// limits (cached or freshly fetched) and the live slot pool. The engine's
// SlotLimiter and herder's OnRateLimit both read it, and FetchErr is the one
// non-fatal warning `drover run` prints when discovery failed.
type limitsContext struct {
	table    *routes.Table
	gw       routes.GatewayLimitsCache
	pool     *proc.SlotPool
	fetchErr string
}

// newLimitsFor returns the invocation's limits context, nil when
// --no-global-cap is set or routes.toml configures no scheduling at all: then
// the engine keeps only its cap and unconfigured runs touch no slot pool.
// Gateway discovery runs at most once here, fail-open.
func newLimitsFor(table *routes.Table, stateDirPath string, disabled bool) *limitsContext {
	if disabled || !table.HasScheduling() {
		return nil
	}
	c := &limitsContext{table: table, pool: proc.NewSlotPool(stateDirPath)}
	if table.GatewayConfigured() {
		c.gw, c.fetchErr = routes.DiscoverGatewayLimits(context.Background(), table.Gateway(), stateDirPath, false)
	}
	return c
}

// TryAcquire resolves the alias's canonical slot key and effective limit and
// asks the pool for one slot; alias is the script's requested model name and
// route its resolved executor/model, so a limit may be keyed by either. An
// unlimited route (max_concurrent 0, no rpm and no stagger) still goes through
// the pool, which enforces the 429 cooldown and otherwise admits at once
// without creating any slot directory: a 429 recorded against an unlimited
// model still cools it down, and the run-level cap remains the only other
// bound.
func (c *limitsContext) TryAcquire(alias string, route engine.Route) (func(), time.Duration, string, bool, error) {
	eff := c.table.ResolveLimit(alias, route, c.gw)
	return c.pool.TryAcquire(eff.SlotKey, eff.MaxConcurrent, eff.LaunchIntervalMs)
}

// RecordRateLimit records one HTTP 429 against the alias's canonical slot key
// so the next attempt of that model cools down.
func (c *limitsContext) RecordRateLimit(alias string, route engine.Route, retryAfter time.Duration) {
	eff := c.table.ResolveLimit(alias, route, c.gw)
	c.pool.RecordRateLimit(eff.SlotKey, retryAfter)
}

// Warning is the single non-fatal gateway diagnostic for the run, empty when
// nothing failed.
func (c *limitsContext) Warning() string { return strings.TrimSpace(c.fetchErr) }
