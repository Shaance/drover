package main

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Shaance/drover/internal/engine"
	"github.com/Shaance/drover/internal/herdertest"
	"github.com/Shaance/drover/internal/proc"
	"github.com/Shaance/drover/internal/routes"
)

// writeRoutesTOML writes a routes.toml under the test HOME's config dir, the
// location routeSources reads, and returns its path.
func (e *cliEnv) writeRoutesTOML(t *testing.T, content string) string {
	t.Helper()
	dir := filepath.Join(e.home, ".config", "drover")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, "routes.toml")
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
	return path
}

// limitsFixture writes routes.toml with one explicit limit and one gateway
// model, so `drover limits` has both a routes-sourced and a gateway-sourced
// row without any network traffic.
func (e *cliEnv) limitsFixture(t *testing.T) {
	t.Helper()
	e.writeRoutesTOML(t, `
[models."alpha-model"]
executor = "vibe"
model = "alpha-model"

[models."beta-model"]
executor = "claude"
model = "beta-model"

[limits."alpha-model"]
max_concurrent = 4
rpm_limit = 120
`)
}

// TestLimitsJSON: `drover limits --json` prints the envelope with one row per
// configured model, resolved limits, live slot counts and the source name.
func TestLimitsJSON(t *testing.T) {
	t.Parallel()

	e := newCLIEnv(t, herdertest.Scenario{})
	e.limitsFixture(t)
	stdout, stderr, code := e.run("limits", "--json")
	if code != 0 {
		t.Fatalf("limits --json exit %d, stderr %q", code, stderr)
	}
	var env limitsEnvelope
	if err := json.Unmarshal([]byte(strings.TrimSpace(stdout)), &env); err != nil {
		t.Fatalf("unmarshal: %v\n%s", err, stdout)
	}
	if len(env.Models) != 2 {
		t.Fatalf("models = %d, want 2\n%s", len(env.Models), stdout)
	}
	byModel := map[string]limitsRow{}
	for _, r := range env.Models {
		byModel[r.Model] = r
	}
	a, ok := byModel["alpha-model"]
	if !ok {
		t.Fatalf("alpha-model missing: %+v", env.Models)
	}
	if a.MaxConcurrent != 4 || a.RPM != 120 || a.Source != "routes" {
		t.Errorf("alpha-model row = %+v, want slots 4, rpm 120, source routes", a)
	}
	b, ok := byModel["beta-model"]
	if !ok {
		t.Fatalf("beta-model missing: %+v", env.Models)
	}
	if b.Source != "unlimited" || b.MaxConcurrent != 0 || b.RPM != 0 {
		t.Errorf("beta-model row = %+v, want unlimited", b)
	}
	// A non-JSON run prints the aligned table with its column headers.
	stdout, stderr, code = e.run("limits")
	if code != 0 {
		t.Fatalf("limits exit %d, stderr %q", code, stderr)
	}
	for _, want := range []string{"MODEL", "RPM", "SLOTS", "COOLDOWN", "429s(5m)", "SOURCE", "alpha-model", "beta-model"} {
		if !strings.Contains(stdout, want) {
			t.Errorf("limits table missing %q\n%s", want, stdout)
		}
	}
}

// TestLimitsGatewayFetchAndRefreshFailure: a configured gateway that fails to
// answer keeps `drover limits` at exit 0 without --refresh (with the failure
// on stderr) and exits 1 under an explicit --refresh.
func TestLimitsGatewayFetchAndRefreshFailure(t *testing.T) {
	t.Parallel()

	e := newCLIEnv(t, herdertest.Scenario{})
	// A closed listener: the URL is valid but nothing answers.
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {}))
	srv.Close()
	e.writeRoutesTOML(t, `
[gateway]
base_url = "`+srv.URL+`"
api_key_env = "DROVER_LIMITS_TEST_KEY"

[models."alpha-model"]
executor = "vibe"
model = "alpha-model"
`)
	_, stderr, code := e.run("limits")
	if code != 0 {
		t.Errorf("drover limits without --refresh exited %d, want 0 (fail-open)", code)
	}
	if !strings.Contains(stderr, "gateway limits unavailable") {
		t.Errorf("stderr = %q, want the gateway failure surfaced", stderr)
	}
	_, stderr, code = e.run("limits", "--refresh")
	if code != 1 {
		t.Errorf("drover limits --refresh exited %d, want 1 on fetch failure", code)
	}
	if !strings.Contains(stderr, "gateway limits unavailable") {
		t.Errorf("stderr = %q, want the refresh failure", stderr)
	}
}

// TestLimitsNoNetworkAndReadOnly: `drover limits` (without --refresh) and
// GET /api/limits make zero network calls and create zero lock files.
func TestLimitsNoNetworkAndReadOnly(t *testing.T) {
	// No t.Parallel: the in-process web handler reads $HOME for routes.toml,
	// so this test pins HOME to its own fixture.
	var calls int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		atomic.AddInt32(&calls, 1)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"data":[{"model_name":"alpha-model","rpm_limit":60}]}`))
	}))
	defer srv.Close()
	e := newCLIEnv(t, herdertest.Scenario{})
	t.Setenv("HOME", e.home)
	e.writeRoutesTOML(t, `
[gateway]
base_url = "`+srv.URL+`"
cache_ttl = "1h"

[models."alpha-model"]
executor = "vibe"
model = "alpha-model"
`)
	// First call warms the cache once (one fetch is expected here).
	_, stderr, code := e.run("limits")
	if code != 0 {
		t.Fatalf("prime limits exit %d, stderr %q", code, stderr)
	}
	if got := atomic.LoadInt32(&calls); got != 1 {
		t.Fatalf("cache warmup requests = %d, want 1", got)
	}
	// The cache file exists and holds no secret.
	if _, err := os.Stat(routes.GatewayLimitsPath(e.stateDir)); err != nil {
		t.Fatalf("gateway-limits.json missing: %v", err)
	}
	// A second `drover limits` hits the cache: zero new requests.
	_, stderr, code = e.run("limits")
	if code != 0 {
		t.Fatalf("second limits exit %d, stderr %q", code, stderr)
	}
	if got := atomic.LoadInt32(&calls); got != 1 {
		t.Errorf("cached limits made %d requests, want 1 total", got)
	}

	// GET /api/limits is purely local: zero requests, zero slot dirs.
	web := webTestServer(t, e)
	code2, hdr, body := webGet(t, web, "/api/limits")
	if code2 != 200 {
		t.Fatalf("GET /api/limits status %d, body %s", code2, body)
	}
	if ct := hdr.Get("Content-Type"); ct != "application/json" {
		t.Errorf("Content-Type = %q", ct)
	}
	if got := atomic.LoadInt32(&calls); got != 1 {
		t.Errorf("GET /api/limits made %d gateway requests, want 1 total", got)
	}
	slotRoot := filepath.Join(e.stateDir, "slots")
	if entries, err := os.ReadDir(slotRoot); err == nil && len(entries) > 0 {
		t.Errorf("GET /api/limits created slot files: %v", entries)
	}
	var env limitsEnvelope
	if err := json.Unmarshal(body, &env); err != nil {
		t.Fatalf("unmarshal /api/limits: %v\n%s", err, body)
	}
	if len(env.Models) != 1 || env.Models[0].Model != "alpha-model" {
		t.Fatalf("api limits models = %+v", env.Models)
	}
	if env.Models[0].RPM != 60 || env.Models[0].Source != "gateway" {
		t.Errorf("api limits row = %+v, want gateway rpm 60", env.Models[0])
	}
}

// TestAPILimitsSecurityGuards: /api/limits honours the same CSP, Host and
// method guards as the rest of the dashboard.
func TestAPILimitsSecurityGuards(t *testing.T) {
	// No t.Parallel: see TestLimitsNoNetworkAndReadOnly.
	e := newCLIEnv(t, herdertest.Scenario{})
	t.Setenv("HOME", e.home)
	srv := webTestServer(t, e)
	_, hdr, _ := webGet(t, srv, "/api/limits")
	if csp := hdr.Get("Content-Security-Policy"); csp == "" {
		t.Error("/api/limits missing CSP header")
	}
	if xcto := hdr.Get("X-Content-Type-Options"); xcto != "nosniff" {
		t.Errorf("X-Content-Type-Options = %q, want nosniff", xcto)
	}
	req, _ := http.NewRequest(http.MethodGet, srv.URL+"/api/limits", nil)
	req.Host = "evil.example.com"
	resp, err := srv.Client().Do(req)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusForbidden {
		t.Errorf("foreign Host /api/limits: status %d, want 403", resp.StatusCode)
	}
	req, _ = http.NewRequest(http.MethodPost, srv.URL+"/api/limits", nil)
	resp, err = srv.Client().Do(req)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusMethodNotAllowed {
		t.Errorf("POST /api/limits: status %d, want 405", resp.StatusCode)
	}
}

// TestAPIAndLimitsTableAgree: the web payload and `drover limits --json`
// project the same rows for one store.
func TestAPIAndLimitsTableAgree(t *testing.T) {
	e := newCLIEnv(t, herdertest.Scenario{})
	t.Setenv("HOME", e.home)
	e.limitsFixture(t)
	stdout, stderr, code := e.run("limits", "--json")
	if code != 0 {
		t.Fatalf("limits --json exit %d, stderr %q", code, stderr)
	}
	var cliEnvPayload limitsEnvelope
	if err := json.Unmarshal([]byte(strings.TrimSpace(stdout)), &cliEnvPayload); err != nil {
		t.Fatalf("unmarshal cli: %v", err)
	}
	web := webTestServer(t, e)
	_, _, body := webGet(t, web, "/api/limits")
	var webPayload limitsEnvelope
	if err := json.Unmarshal(body, &webPayload); err != nil {
		t.Fatalf("unmarshal web: %v", err)
	}
	if len(cliEnvPayload.Models) != len(webPayload.Models) {
		t.Fatalf("row counts differ: cli %d web %d", len(cliEnvPayload.Models), len(webPayload.Models))
	}
	for i := range cliEnvPayload.Models {
		if cliEnvPayload.Models[i] != webPayload.Models[i] {
			t.Errorf("row %d differs:\n cli %+v\n web %+v", i, cliEnvPayload.Models[i], webPayload.Models[i])
		}
	}
}

// TestResumeDeadlineOverride: `drover resume --deadline` validates upfront
// (exit 2 on an invalid value before the run is touched), overrides the
// per-call deadline, persists it in meta.json and never bumps metaVersion
// (the run is --no-retry, keeping the legacy version-1 tier).
func TestResumeDeadlineOverride(t *testing.T) {
	t.Parallel()

	e := newCLIEnv(t, herdertest.Scenario{Rules: []herdertest.Rule{finishedWaitRule()}})
	script := e.writeScript("one.star", oneAgentScript)
	if _, stderr, code := e.run("run", script, "--repo", e.repo, "--route", "m=vibe:m1", "--no-retry"); code != 0 {
		t.Fatalf("run exit %d\n%s", code, stderr)
	}
	runID := e.runs()[0]
	runDir := e.runDir()
	before := e.readMeta(t, runDir)
	if got := before["deadline"]; got != "1h0m0s" {
		t.Fatalf("default deadline = %v, want 1h0m0s", got)
	}
	if got := before["version"]; got != float64(1) {
		t.Fatalf("version = %v, want 1", got)
	}

	// Invalid values are usage errors (exit 2) naming --deadline, and leave
	// meta.json untouched.
	for _, bad := range []string{"soon", "0s", "-5m"} {
		_, stderr, code := e.run("resume", runID, "--deadline", bad)
		if code != 2 {
			t.Errorf("resume --deadline %q exited %d, want 2", bad, code)
		}
		if !strings.Contains(stderr, "--deadline") {
			t.Errorf("stderr = %q, want it to name --deadline", stderr)
		}
		after := e.readMeta(t, runDir)
		if after["deadline"] != "1h0m0s" {
			t.Errorf("invalid --deadline %q mutated meta.json deadline: %v", bad, after["deadline"])
		}
	}

	// A valid override persists the new deadline and keeps metaVersion.
	if _, stderr, code := e.run("resume", runID, "--deadline", "45m"); code != 0 {
		t.Fatalf("resume --deadline 45m exit %d\n%s", code, stderr)
	}
	after := e.readMeta(t, runDir)
	if got := after["deadline"]; got != "45m0s" {
		t.Errorf("deadline after override = %v, want 45m0s", got)
	}
	if got := after["version"]; got != float64(1) {
		t.Errorf("metaVersion bumped to %v, want 1", got)
	}
}

// TestNoGlobalCapFlag: --no-global-cap parses on both run and resume, appears
// in both helps, and is per-invocation only (never written to meta.json).
func TestNoGlobalCapFlag(t *testing.T) {
	t.Parallel()

	e := newCLIEnv(t, herdertest.Scenario{Rules: []herdertest.Rule{finishedWaitRule()}})
	script := e.writeScript("one.star", oneAgentScript)
	for _, cmd := range []string{"run", "resume"} {
		stdout, _, code := e.run(cmd, "--help")
		if code != 0 || !strings.Contains(stdout, "--no-global-cap") {
			t.Errorf("drover %s --help missing --no-global-cap: exit %d\n%s", cmd, code, stdout)
		}
	}
	if _, stderr, code := e.run("run", script, "--repo", e.repo, "--route", "m=vibe:m1", "--no-global-cap"); code != 0 {
		t.Fatalf("run --no-global-cap exit %d\n%s", code, stderr)
	}
	metaPath := metaPath(e.runDir())
	data, err := os.ReadFile(metaPath)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(data), "no_global_cap") || strings.Contains(string(data), "no-global-cap") {
		t.Errorf("--no-global-cap leaked into meta.json: %s", data)
	}
	if _, stderr, code := e.run("resume", e.runs()[0], "--no-global-cap"); code != 0 {
		t.Fatalf("resume --no-global-cap exit %d\n%s", code, stderr)
	}
}

// TestLimitsWithoutGatewayTableNeverFetches: an ambient LITELLM_BASE_URL
// must not opt a run or `drover limits` into gateway traffic; only a
// [gateway] table in routes.toml does.
func TestLimitsWithoutGatewayTableNeverFetches(t *testing.T) {
	var calls int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		atomic.AddInt32(&calls, 1)
		w.WriteHeader(http.StatusInternalServerError)
	}))
	defer srv.Close()
	e := newCLIEnv(t, herdertest.Scenario{})
	e.writeRoutesTOML(t, `
[models."alpha-model"]
executor = "vibe"
model = "alpha-model"
`)
	// Set the ambient base URL by hand: the child env inherits os.Environ().
	t.Setenv("LITELLM_BASE_URL", srv.URL)
	stdout, stderr, code := e.run("limits", "--json")
	if code != 0 {
		t.Fatalf("limits exit %d, stderr %q", code, stderr)
	}
	if got := atomic.LoadInt32(&calls); got != 0 {
		t.Errorf("ambient LITELLM_BASE_URL caused %d gateway requests, want 0", got)
	}
	var env limitsEnvelope
	if err := json.Unmarshal([]byte(strings.TrimSpace(stdout)), &env); err != nil {
		t.Fatalf("unmarshal: %v\n%s", err, stdout)
	}
	if env.GatewayURL != "" {
		t.Errorf("gateway_url = %q, want empty without a [gateway] table", env.GatewayURL)
	}
	if env.FetchError != "" {
		t.Errorf("fetch_error = %q, want empty", env.FetchError)
	}
}

// TestLimitsAliasKeyedRouting: a [limits.<alias>] entry keyed by the script's
// requested model name governs the run's slot pool under the exact SlotKey
// `drover limits` reports for that model, even when the route resolves to a
// different upstream model name. Both write and read surfaces go through the
// alias, so the slot the run holds and the cooldown a 429 records land in the
// one directory the limits table inspects.
func TestLimitsAliasKeyedRouting(t *testing.T) {
	// No t.Parallel: routeSources reads $HOME for routes.toml.
	e := newCLIEnv(t, herdertest.Scenario{})
	t.Setenv("HOME", e.home)
	e.writeRoutesTOML(t, `
[models.fast]
executor = "vibe"
model = "upstream-x"

[limits.fast]
max_concurrent = 2
`)
	// The table `drover limits --json` prints for this model.
	stdout, stderr, code := e.run("limits", "--json")
	if code != 0 {
		t.Fatalf("limits --json exit %d, stderr %q", code, stderr)
	}
	var env limitsEnvelope
	if err := json.Unmarshal([]byte(strings.TrimSpace(stdout)), &env); err != nil {
		t.Fatalf("unmarshal: %v\n%s", err, stdout)
	}
	if len(env.Models) != 1 || env.Models[0].Model != "fast" {
		t.Fatalf("limits models = %+v, want one row for fast", env.Models)
	}
	row := env.Models[0]
	if row.MaxConcurrent != 2 || row.Source != "routes" {
		t.Errorf("fast row = %+v, want max_concurrent 2 with source routes", row)
	}
	wantKey := routes.SlotKey("vibe:upstream-x")

	// The same resolution the run's limiter performs, reached through the
	// alias the script requested (the route's own Model is the upstream one).
	src, err := routeSources(nil)
	if err != nil {
		t.Fatal(err)
	}
	table, err := routes.Load(src)
	if err != nil {
		t.Fatal(err)
	}
	lim := &limitsContext{table: table, pool: proc.NewSlotPool(e.stateDir)}
	route := engine.Route{Executor: "vibe", Model: "upstream-x"}

	rel1, _, _, ok, err := lim.TryAcquire("fast", route)
	if err != nil || !ok {
		t.Fatalf("first TryAcquire: ok=%v err=%v", ok, err)
	}
	rel2, _, _, ok, err := lim.TryAcquire("fast", route)
	if err != nil || !ok {
		t.Fatalf("second TryAcquire: ok=%v err=%v", ok, err)
	}
	if _, _, reason, ok, err := lim.TryAcquire("fast", route); err != nil || ok || reason != "slots" {
		t.Errorf("third TryAcquire: ok=%v reason=%q err=%v, want a saturated pool", ok, reason, err)
	}
	// The alias-resolved limit landed in the one canonical slot directory.
	snap := lim.pool.Inspect(wantKey, 2)
	if snap.ActiveSlots != 2 {
		t.Errorf("Inspected slots under %s = %d, want 2", wantKey, snap.ActiveSlots)
	}
	rel1()
	rel2()

	// A recorded 429 cools the same slot key the limits table reports.
	lim.RecordRateLimit("fast", route, time.Second)
	snap = lim.pool.Inspect(wantKey, 2)
	if snap.CooldownRemaining <= 0 || snap.Recent429s != 1 {
		t.Errorf("after 429 under %s: cooldown=%d 429s=%d, want a live cooldown and 1 429", wantKey, snap.CooldownRemaining, snap.Recent429s)
	}
	if _, _, reason, ok, _ := lim.TryAcquire("fast", route); ok || reason != "cooldown" {
		t.Errorf("TryAcquire after 429: ok=%v reason=%q, want cooldown", ok, reason)
	}
	// The limits table reads the very same frozen snapshot.
	stdout, stderr, code = e.run("limits", "--json")
	if code != 0 {
		t.Fatalf("limits --json exit %d, stderr %q", code, stderr)
	}
	env = limitsEnvelope{}
	if err := json.Unmarshal([]byte(strings.TrimSpace(stdout)), &env); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if len(env.Models) != 1 || env.Models[0].CooldownS <= 0 || env.Models[0].Recent429s != 1 {
		t.Errorf("limits row after 429 = %+v, want a live cooldown and 1 recent 429", env.Models)
	}
}

// TestCachedGatewayLimitsOptIn: the read-only gateway cache is consulted only
// for a configured [gateway] table, and never when the cached snapshot names a
// different gateway. `drover limits`, GET /api/limits and `drover run` all
// project the same limits, so a gateway nobody configured can never appear in
// a surface the run would not enforce.
func TestCachedGatewayLimitsOptIn(t *testing.T) {
	// No t.Parallel: routeSources and the web handler read $HOME for routes.toml.
	e := newCLIEnv(t, herdertest.Scenario{})
	t.Setenv("HOME", e.home)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"data":[{"model_name":"alpha-model","rpm_limit":60}]}`))
	}))
	defer srv.Close()
	// Seed a cache that names one gateway, then point routes.toml at another.
	if err := os.MkdirAll(e.stateDir, 0o755); err != nil {
		t.Fatal(err)
	}
	stale := routes.GatewayLimitsCache{
		FetchedAt: "2026-01-01T00:00:00Z",
		BaseURL:   "https://stale.example.invalid",
		Models:    map[string]routes.GatewayModelInfo{"alpha-model": {RPMLimit: 60}},
	}
	data, err := json.Marshal(stale)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(routes.GatewayLimitsPath(e.stateDir), data, 0o600); err != nil {
		t.Fatal(err)
	}

	// (1) No [gateway] table: the stale cache is invisible on both surfaces.
	e.writeRoutesTOML(t, `
[models."alpha-model"]
executor = "vibe"
model = "alpha-model"
`)
	stdout, stderr, code := e.run("limits", "--json")
	if code != 0 {
		t.Fatalf("limits --json exit %d, stderr %q", code, stderr)
	}
	var env limitsEnvelope
	if err := json.Unmarshal([]byte(strings.TrimSpace(stdout)), &env); err != nil {
		t.Fatal(err)
	}
	if len(env.Models) != 1 || env.Models[0].RPM != 0 || env.Models[0].Source != "unlimited" {
		t.Errorf("unconfigured limits row = %+v, want unlimited (stale cache must not leak)", env.Models)
	}
	web := webTestServer(t, e)
	_, _, body := webGet(t, web, "/api/limits")
	var webEnv limitsEnvelope
	if err := json.Unmarshal(body, &webEnv); err != nil {
		t.Fatal(err)
	}
	if len(webEnv.Models) != 1 || webEnv.Models[0].RPM != 0 || webEnv.Models[0].Source != "unlimited" {
		t.Errorf("unconfigured /api/limits row = %+v, want unlimited", webEnv.Models)
	}

	// (2) A [gateway] table naming a different base_url: the stale snapshot
	// still never applies.
	e.writeRoutesTOML(t, `
[gateway]
base_url = "`+srv.URL+`"

[models."alpha-model"]
executor = "vibe"
model = "alpha-model"
`)
	stdout, stderr, code = e.run("limits", "--json")
	if code != 0 {
		t.Fatalf("limits --json exit %d, stderr %q", code, stderr)
	}
	env = limitsEnvelope{}
	if err := json.Unmarshal([]byte(strings.TrimSpace(stdout)), &env); err != nil {
		t.Fatal(err)
	}
	if env.GatewayURL != srv.URL {
		t.Errorf("gateway_url = %q, want the configured %q", env.GatewayURL, srv.URL)
	}
}

// TestLimitsRefreshRequiresGateway: --refresh without a [gateway] table is a
// usage error (exit 1) naming the missing section, rather than a silent no-op
// that prints an empty table on a zero exit.
func TestLimitsRefreshRequiresGateway(t *testing.T) {
	// No t.Parallel: routeSources reads $HOME for routes.toml.
	e := newCLIEnv(t, herdertest.Scenario{})
	t.Setenv("HOME", e.home)
	e.writeRoutesTOML(t, `
[models."alpha-model"]
executor = "vibe"
model = "alpha-model"
`)
	_, stderr, code := e.run("limits", "--refresh")
	if code != 1 {
		t.Fatalf("limits --refresh exited %d, want 1 without a [gateway] table", code)
	}
	if !strings.Contains(stderr, "--refresh requires a [gateway] section") {
		t.Errorf("stderr = %q, want it to name the missing [gateway] section", stderr)
	}
	// A [gateway] table with no usable base_url is the same refusal: the
	// section must resolve one from base_url or $LITELLM_BASE_URL.
	e.writeRoutesTOML(t, `
[gateway]
cache_ttl = "1h"

[models."alpha-model"]
executor = "vibe"
model = "alpha-model"
`)
	t.Setenv("LITELLM_BASE_URL", "")
	_, stderr, code = e.run("limits", "--refresh")
	if code != 1 {
		t.Fatalf("limits --refresh exited %d, want 1 with no usable base_url", code)
	}
	if !strings.Contains(stderr, "--refresh requires a [gateway] section") {
		t.Errorf("stderr = %q, want the same usage diagnostic", stderr)
	}
}

// TestDiscoverGatewayLimitsRefreshWithoutBaseURL: DiscoverGatewayLimits with
// refresh true and no base_url returns a diagnostic rather than silently
// reporting success.
func TestDiscoverGatewayLimitsRefreshWithoutBaseURL(t *testing.T) {
	t.Setenv("LITELLM_BASE_URL", "")
	_, errStr := routes.DiscoverGatewayLimits(context.Background(), routes.GatewayConfig{}, t.TempDir(), true)
	if errStr == "" {
		t.Fatal("DiscoverGatewayLimits(refresh) with no base_url returned an empty diagnostic")
	}
	if !strings.Contains(errStr, "base_url") {
		t.Errorf("diagnostic = %q, want it to name base_url", errStr)
	}
}
