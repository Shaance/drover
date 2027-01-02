package routes

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/Shaance/drover/internal/atomicfile"
	"github.com/Shaance/drover/internal/engine"
)

// GatewayConfig is the [gateway] table: the optional generic LiteLLM gateway
// whose GET <root>/model/info endpoint advertises per-model RPM/TPM limits.
// The gateway is optional; without it, [limits.<model>] still applies and
// every other model is unlimited.
type GatewayConfig struct {
	BaseURL   string        // [gateway] base_url; $LITELLM_BASE_URL is the fallback (ResolvedBaseURL)
	APIKeyEnv string        // env var holding the bearer key (default LITELLM_API_KEY)
	CacheTTL  time.Duration // gateway-limits.json validity (default 1h)
	Executors []string      // executors routed through the gateway (default ["vibe"])
}

// ResolvedBaseURL returns the gateway root: [gateway] base_url, falling back
// to $LITELLM_BASE_URL. Load stays pure and never reads the environment, so
// the fallback is applied here, at every use. It is only consulted when the
// table opts into the gateway (Table.HasScheduling).
func (g GatewayConfig) ResolvedBaseURL() string {
	if s := strings.TrimSpace(g.BaseURL); s != "" {
		return s
	}
	return strings.TrimSpace(os.Getenv("LITELLM_BASE_URL"))
}

// ModelLimit is one [limits.<model>] table: explicit scheduling limits for a
// model name. It lives outside [models.<name>] so a presets.json model can be
// tuned without duplicating its route, and so scheduling never enters
// engine.Route, Table.Snapshot, call keys or metaVersion.
type ModelLimit struct {
	MaxConcurrent    int
	RPMLimit         int
	LaunchIntervalMs int
	GatewayModel     string
}

// GatewayModelInfo is one gateway model's advertised limits.
type GatewayModelInfo struct {
	RPMLimit int `json:"rpm_limit"`
	TPMLimit int `json:"tpm_limit"`
}

// GatewayLimitsCache is <stateDir>/gateway-limits.json: the last successful
// /model/info snapshot. It never carries any API key material.
type GatewayLimitsCache struct {
	FetchedAt string                      `json:"fetched_at,omitempty"`
	BaseURL   string                      `json:"base_url,omitempty"`
	Models    map[string]GatewayModelInfo `json:"models"`
}

// EffectiveLimit is one model's resolved scheduling limit, ready for the slot
// pool and for display.
type EffectiveLimit struct {
	Alias            string
	Executor         string
	Model            string
	MaxConcurrent    int
	RPMLimit         int
	LaunchIntervalMs int
	// Source names where the limit came from: "routes" (explicit)
	// [limits.<model>]), "gateway", "gateway (min)" (a suffix match shared by
	// gateway models with different RPMs: the conservative minimum won), or
	// "unlimited" (nothing matched: MaxConcurrent 0 means no global cap, the
	// run's own --cap still applies).
	Source string
	// SlotKey is the canonical cross-run slot pool key: the sanitized matched
	// gateway model_name when known, else "<executor>:<model>", plus a short
	// content hash.
	SlotKey string
}

// gatewayFromTOML decodes [gateway] and applies its defaults.
func gatewayFromTOML(routesPath string, doc tomlGateway) (GatewayConfig, error) {
	gw := GatewayConfig{BaseURL: strings.TrimSpace(doc.BaseURL), APIKeyEnv: doc.APIKeyEnv, CacheTTL: time.Hour, Executors: doc.Executors}
	if gw.APIKeyEnv == "" {
		gw.APIKeyEnv = "LITELLM_API_KEY"
	}
	if doc.CacheTTL != "" {
		d, err := time.ParseDuration(doc.CacheTTL)
		if err != nil {
			return GatewayConfig{}, &FileError{Path: routesPath, Err: fmt.Errorf("gateway.cache_ttl %q: %w", doc.CacheTTL, err)}
		}
		if d < 0 {
			return GatewayConfig{}, &FileError{Path: routesPath, Err: fmt.Errorf("gateway.cache_ttl %q: must not be negative", doc.CacheTTL)}
		}
		gw.CacheTTL = d
	}
	if gw.Executors == nil {
		gw.Executors = []string{"vibe"}
	}
	return gw, nil
}

// Gateway returns the table's [gateway] settings.
func (t *Table) Gateway() GatewayConfig { return t.gateway }

// LimitRows resolves every configured model's effective limit, sorted by
// model name. Both drover limits and GET /api/limits read this one projection.
func (t *Table) LimitRows(gw GatewayLimitsCache) []EffectiveLimit {
	out := make([]EffectiveLimit, 0, len(t.byModel))
	for _, name := range slices.Sorted(maps.Keys(t.byModel)) {
		e := t.byModel[name]
		out = append(out, t.ResolveLimit(name, engine.Route{Executor: e.executor, Model: e.model, Profile: e.profile}, gw))
	}
	return out
}

// ResolveLimit resolves the effective scheduling limit for one route, in
// precedence order: an explicit [limits.<alias>] or [limits.<route.Model>]
// entry; else the gateway /model/info table (only for an executor routed
// through the gateway); else unlimited.
func (t *Table) ResolveLimit(alias string, route engine.Route, gw GatewayLimitsCache) EffectiveLimit {
	eff := EffectiveLimit{Alias: alias, Executor: route.Executor, Model: route.Model}
	lim, explicit := t.limits[alias]
	if !explicit {
		lim, explicit = t.limits[route.Model]
	}
	gwName := lim.GatewayModel
	// The [gateway] table is the opt-in switch and its executors list is
	// authoritative: a table with no [gateway] (gatewaySet false, nil
	// Executors) has opted out of the gateway entirely, and gateway limits
	// never apply to an executor the table did not list.
	gwApplies := t.gatewaySet && slices.Contains(t.gateway.Executors, route.Executor)
	if explicit {
		eff.Source = "routes"
		eff.MaxConcurrent, eff.RPMLimit, eff.LaunchIntervalMs = lim.MaxConcurrent, lim.RPMLimit, lim.LaunchIntervalMs
		// An explicit entry that names no rpm_limit still inherits the
		// gateway's advertised RPM for its upstream model.
		if eff.RPMLimit == 0 && gwApplies {
			if name, info, _, ok := matchGateway(gw.Models, lim.GatewayModel, route.Model, alias); ok {
				eff.RPMLimit = info.RPMLimit
				if gwName == "" {
					gwName = name
				}
			}
		}
	} else if gwApplies {
		if name, info, conservative, ok := matchGateway(gw.Models, "", route.Model, alias); ok && info.RPMLimit > 0 {
			eff.Source, gwName = "gateway", name
			if conservative {
				eff.Source = "gateway (min)"
			}
			eff.RPMLimit = info.RPMLimit
		}
	}
	if eff.Source == "" {
		// Unmatched: unlimited globally; the per-run --cap still applies.
		eff.Source = "unlimited"
	}
	if eff.MaxConcurrent == 0 && eff.RPMLimit > 0 {
		eff.MaxConcurrent = clampInt(eff.RPMLimit/10, 1, 32)
	}
	if eff.LaunchIntervalMs == 0 && eff.RPMLimit > 0 {
		eff.LaunchIntervalMs = max(200, min(2000, 60000/eff.RPMLimit))
	}
	canonical := gwName
	if canonical == "" {
		canonical = route.Executor + ":" + route.Model
	}
	eff.SlotKey = SlotKey(canonical)
	return eff
}

// matchGateway resolves a route against the gateway's advertised models:
// exact gateway_model, then exact route.Model, then exact alias, then the
// suffix after the last '/' of data[].model_name. A suffix shared by models
// with different RPMs takes the conservative minimum RPM and is reported so
// the caller can mark the source "gateway (min)".
func matchGateway(models map[string]GatewayModelInfo, gatewayModel, routeModel, alias string) (name string, info GatewayModelInfo, conservative, ok bool) {
	for _, key := range []string{gatewayModel, routeModel, alias} {
		if key == "" {
			continue
		}
		if m, found := models[key]; found {
			return key, m, false, true
		}
	}
	for _, key := range []string{routeModel, alias} {
		if key == "" {
			continue
		}
		// Suffix match: the segment after the last '/' of each gateway
		// model_name. A key with a '/' is not a bare suffix.
		if strings.ContainsRune(key, '/') {
			continue
		}
		best, minRPM := "", 0
		distinct := map[int]bool{}
		for _, gwName := range slices.Sorted(maps.Keys(models)) {
			last := strings.LastIndexByte(gwName, '/')
			if gwName[last+1:] != key {
				continue
			}
			rpm := models[gwName].RPMLimit
			if rpm <= 0 {
				continue
			}
			distinct[rpm] = true
			if best == "" || rpm < minRPM {
				best, minRPM = gwName, rpm
			}
		}
		if best != "" {
			return best, models[best], len(distinct) > 1, true
		}
	}
	return "", GatewayModelInfo{}, false, false
}

// SlotKey returns the canonical slot pool key for one upstream model name: a
// sanitized path-safe prefix capped at 40 characters plus "-" and the first
// 12 hex characters of the SHA-256 of canonical, so two distinct names never
// collide and a hostile model name cannot traverse directories.
func SlotKey(canonical string) string {
	var b strings.Builder
	for _, r := range strings.ToLower(canonical) {
		switch {
		case r >= 'a' && r <= 'z', r >= '0' && r <= '9', r == '.', r == '_', r == '-':
			b.WriteRune(r)
		default:
			b.WriteByte('-')
		}
	}
	prefix := strings.Trim(b.String(), "-.")
	if len(prefix) > 40 {
		prefix = prefix[:40]
	}
	if prefix == "" {
		prefix = "model"
	}
	sum := sha256.Sum256([]byte(canonical))
	return prefix + "-" + hex.EncodeToString(sum[:])[:12]
}

// GatewayLimitsPath is <stateDir>/gateway-limits.json.
func GatewayLimitsPath(stateDir string) string { return filepath.Join(stateDir, "gateway-limits.json") }

// ReadGatewayLimitsCache reads the cached gateway limits without creating or
// modifying anything. A missing or unreadable file is an empty cache.
func ReadGatewayLimitsCache(stateDir string) GatewayLimitsCache {
	var c GatewayLimitsCache
	data, err := os.ReadFile(GatewayLimitsPath(stateDir))
	if err != nil {
		return GatewayLimitsCache{}
	}
	if err := json.Unmarshal(data, &c); err != nil {
		return GatewayLimitsCache{}
	}
	if c.Models == nil {
		c.Models = map[string]GatewayModelInfo{}
	}
	return c
}

// gatewayModelInfoEntry is one data[] entry of GET <root>/model/info.
// Standard LiteLLM proxies report per-key limits under litellm_params
// (default_api_key_rpm_limit / rpm); custom proxies may also place rpm_limit
// at the top level or under model_info.
type gatewayModelInfoEntry struct {
	ModelName     string `json:"model_name"`
	RPMLimit      int    `json:"rpm_limit"`
	TPMLimit      int    `json:"tpm_limit"`
	LiteLLMParams struct {
		DefaultAPIKeyRPM int `json:"default_api_key_rpm_limit"`
		DefaultAPIKeyTPM int `json:"default_api_key_tpm_limit"`
		RPM              int `json:"rpm"`
		TPM              int `json:"tpm"`
	} `json:"litellm_params"`
	ModelInfo struct {
		RPMLimit int `json:"rpm_limit"`
		TPMLimit int `json:"tpm_limit"`
		RPM      int `json:"rpm"`
		TPM      int `json:"tpm"`
	} `json:"model_info"`
}

func (e gatewayModelInfoEntry) effectiveLimits() GatewayModelInfo {
	// Per-key limit is the caller's actual ceiling; fall back to model-level
	// limits when no per-key limit is advertised.
	rpm := e.LiteLLMParams.DefaultAPIKeyRPM
	if rpm <= 0 {
		rpm = firstPositive(e.RPMLimit, e.ModelInfo.RPMLimit, e.LiteLLMParams.RPM, e.ModelInfo.RPM)
	}
	tpm := e.LiteLLMParams.DefaultAPIKeyTPM
	if tpm <= 0 {
		tpm = firstPositive(e.TPMLimit, e.ModelInfo.TPMLimit, e.LiteLLMParams.TPM, e.ModelInfo.TPM)
	}
	return GatewayModelInfo{RPMLimit: rpm, TPMLimit: tpm}
}

func firstPositive(vals ...int) int {
	for _, v := range vals {
		if v > 0 {
			return v
		}
	}
	return 0
}

func mergeGatewayInfo(prev, next GatewayModelInfo) GatewayModelInfo {
	return GatewayModelInfo{
		RPMLimit: minPositive(prev.RPMLimit, next.RPMLimit),
		TPMLimit: minPositive(prev.TPMLimit, next.TPMLimit),
	}
}

func minPositive(a, b int) int {
	if a <= 0 {
		return b
	}
	if b <= 0 {
		return a
	}
	return min(a, b)
}

// DiscoverGatewayLimits returns the gateway's advertised per-model limits,
// fetching GET <root>/model/info unless a cache naming the same base_url is
// younger than cache_ttl and refresh is false. It fails open: a network, TLS,
// HTTP or malformed-reply failure returns the still-valid cache (or an empty
// cache) plus a diagnostic string, so drover run logs one warning and keeps
// going while drover limits shows the error.
func DiscoverGatewayLimits(ctx context.Context, gw GatewayConfig, stateDir string, refresh bool) (GatewayLimitsCache, string) {
	base := gw.ResolvedBaseURL()
	if base == "" {
		if refresh {
			// An explicit refresh with no gateway to reach is a usage error,
			// never a silent success: the caller asked for fresh limits and
			// would otherwise report "ok" nothing happened.
			return GatewayLimitsCache{Models: map[string]GatewayModelInfo{}}, "no gateway base_url configured: set [gateway] base_url in routes.toml or $LITELLM_BASE_URL"
		}
		return GatewayLimitsCache{Models: map[string]GatewayModelInfo{}}, ""
	}
	cached := ReadGatewayLimitsCache(stateDir)
	if cached.BaseURL != base {
		cached = GatewayLimitsCache{BaseURL: base, Models: map[string]GatewayModelInfo{}}
	}
	if !refresh && cached.FetchedAt != "" && cacheFresh(cached.FetchedAt, gw.CacheTTL) {
		return cached, ""
	}
	root, err := gatewayRoot(base)
	if err != nil {
		return cached, err.Error()
	}
	models, err := fetchGatewayModels(ctx, root, gw.APIKeyEnv)
	if err != nil {
		return cached, err.Error()
	}
	next := GatewayLimitsCache{FetchedAt: time.Now().UTC().Format(time.RFC3339Nano), BaseURL: base, Models: models}
	if data, err := json.Marshal(next); err == nil {
		if err := os.MkdirAll(stateDir, 0o755); err == nil {
			_ = atomicfile.Write(GatewayLimitsPath(stateDir), data, 0o600)
		}
	}
	return next, ""
}

// cacheFresh reports whether fetchedAt is younger than ttl.
func cacheFresh(fetchedAt string, ttl time.Duration) bool {
	t, err := time.Parse(time.RFC3339Nano, fetchedAt)
	if err != nil {
		return false
	}
	age := time.Since(t)
	return age >= 0 && age < ttl
}

// gatewayRoot validates the base URL's scheme and returns the gateway root
// with any trailing "/" and trailing "/v1" stripped.
func gatewayRoot(baseURL string) (string, error) {
	u, err := url.Parse(baseURL)
	if err != nil {
		return "", fmt.Errorf("gateway base_url %q: %w", baseURL, err)
	}
	if u.Scheme != "http" && u.Scheme != "https" {
		return "", fmt.Errorf("gateway base_url %q: scheme must be http or https", baseURL)
	}
	if u.Host == "" {
		return "", fmt.Errorf("gateway base_url %q: missing host", baseURL)
	}
	p := strings.TrimRight(u.Path, "/")
	p = strings.TrimSuffix(p, "/v1")
	u.Path, u.RawQuery, u.Fragment = strings.TrimRight(p, "/"), "", ""
	return u.String(), nil
}

// fetchGatewayModels performs GET <root>/model/info with a 5s timeout, the
// optional bearer key from apiKeyEnv, and no cross-host redirects.
func fetchGatewayModels(ctx context.Context, root, apiKeyEnv string) (map[string]GatewayModelInfo, error) {
	reqCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(reqCtx, http.MethodGet, root+"/model/info", nil)
	if err != nil {
		return nil, fmt.Errorf("gateway model/info: %w", err)
	}
	req.Header.Set("Accept", "application/json")
	if apiKeyEnv == "" {
		apiKeyEnv = "LITELLM_API_KEY"
	}
	if key := os.Getenv(apiKeyEnv); key != "" {
		req.Header.Set("Authorization", "Bearer "+key)
	}
	client := &http.Client{
		CheckRedirect: func(next *http.Request, via []*http.Request) error {
			if len(via) > 0 && !strings.EqualFold(next.URL.Host, via[0].URL.Host) {
				return fmt.Errorf("refused cross-host redirect to %s", next.URL.Host)
			}
			if len(via) >= 3 {
				return errors.New("too many redirects")
			}
			return nil
		},
	}
	resp, err := client.Do(req)
	if err != nil {
		return nil, fmt.Errorf("gateway model/info: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("gateway model/info: HTTP %d", resp.StatusCode)
	}
	var body struct {
		Data []gatewayModelInfoEntry `json:"data"`
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, 8<<20)).Decode(&body); err != nil {
		return nil, fmt.Errorf("gateway model/info: unreadable reply: %w", err)
	}
	models := make(map[string]GatewayModelInfo, len(body.Data))
	for _, e := range body.Data {
		if e.ModelName == "" {
			continue
		}
		info := e.effectiveLimits()
		if prev, exists := models[e.ModelName]; exists {
			info = mergeGatewayInfo(prev, info)
		}
		models[e.ModelName] = info
	}
	return models, nil
}

func clampInt(v, lo, hi int) int {
	if v < lo {
		return lo
	}
	if v > hi {
		return hi
	}
	return v
}

// HasScheduling reports whether routes.toml configures any per-model
// scheduling: a [gateway] table, at least one [limits.<model>] entry, or at
// least one model with a fallback chain (fallback spillover arbitrates
// through the same slot pool). Without any of these, drover run installs no
// slot limiter at all and every model stays unlimited; an ambient
// $LITELLM_BASE_URL alone never opts a run into gateway traffic.
func (t *Table) HasScheduling() bool { return t.gatewaySet || len(t.limits) > 0 || t.HasFallbacks() }

// GatewayConfigured reports whether routes.toml carries a [gateway] table
// and the gateway therefore has a usable base_url (from the table or
// $LITELLM_BASE_URL).
func (t *Table) GatewayConfigured() bool { return t.gatewaySet && t.gateway.ResolvedBaseURL() != "" }
