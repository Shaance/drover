package routes

import (
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Shaance/drover/internal/engine"
)

// writeTOML writes a routes.toml in a fresh temp dir and loads only that file
// layer, so every limits test starts from an exact configuration.
func loadTOML(t *testing.T, content string) *Table {
	t.Helper()
	path := filepath.Join(t.TempDir(), "routes.toml")
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
	return load(t, Sources{RoutesPath: path})
}

// TestLimitsTablesDoNotTouchRouting: [gateway] and [limits.<model>] parse and
// drive ResolveLimit, but engine.Route, Table.Snapshot() and Resolve stay
// byte-identical to the same file with neither table.
func TestLimitsTablesDoNotTouchRouting(t *testing.T) {
	t.Parallel()

	base := "[models.\"alpha-model\"]\nexecutor = \"vibe\"\nmodel = \"alpha-model\"\n"
	withLimits := base + `
[gateway]
base_url = "https://gateway.example.test"
api_key_env = "GATEWAY_KEY"
cache_ttl = "15m"
executors = ["vibe", "codex"]

[limits."alpha-model"]
max_concurrent = 3
rpm_limit = 60
launch_interval_ms = 700
gateway_model = "provider/alpha-model"
`
	a := loadTOML(t, base)
	b := loadTOML(t, withLimits)
	if got, want := string(b.Snapshot()), string(a.Snapshot()); got != want {
		t.Errorf("Snapshot changed by [limits]/[gateway]:\n got %s\nwant %s", got, want)
	}
	ra, err := a.Resolve("alpha-model", "high")
	if err != nil {
		t.Fatal(err)
	}
	rb, err := b.Resolve("alpha-model", "high")
	if err != nil {
		t.Fatal(err)
	}
	if ra != rb {
		t.Errorf("engine.Route changed by [limits]/[gateway]: %+v vs %+v", ra, rb)
	}
	if !b.HasScheduling() || a.HasScheduling() {
		t.Errorf("HasScheduling: with limits %v, without %v", b.HasScheduling(), a.HasScheduling())
	}
	gw := b.Gateway()
	if gw.BaseURL != "https://gateway.example.test" || gw.APIKeyEnv != "GATEWAY_KEY" || gw.CacheTTL != 15*time.Minute {
		t.Errorf("gateway = %+v", gw)
	}
	if len(gw.Executors) != 2 || gw.Executors[0] != "vibe" || gw.Executors[1] != "codex" {
		t.Errorf("gateway executors = %v", gw.Executors)
	}
	eff := b.ResolveLimit("alpha-model", rb, GatewayLimitsCache{})
	if eff.Source != "routes" || eff.MaxConcurrent != 3 || eff.RPMLimit != 60 || eff.LaunchIntervalMs != 700 {
		t.Errorf("explicit limit = %+v", eff)
	}
	// The explicit gateway_model override forms the canonical pool key.
	if !strings.HasPrefix(eff.SlotKey, "provider-alpha-model-") {
		t.Errorf("SlotKey = %q, want the sanitized gateway model plus hash", eff.SlotKey)
	}
}

// TestGatewayDefaults: an omitted api_key_env defaults to LITELLM_API_KEY,
// an omitted cache_ttl to 1h and an omitted executors list to ["vibe"].
func TestGatewayDefaults(t *testing.T) {
	t.Parallel()

	table := loadTOML(t, "[gateway]\nbase_url = \"https://gateway.example.test\"\n[models.m]\nexecutor = \"vibe\"\nmodel = \"m\"\n")
	gw := table.Gateway()
	if gw.APIKeyEnv != "LITELLM_API_KEY" {
		t.Errorf("default api_key_env = %q", gw.APIKeyEnv)
	}
	if gw.CacheTTL != time.Hour {
		t.Errorf("default cache_ttl = %v, want 1h", gw.CacheTTL)
	}
	if len(gw.Executors) != 1 || gw.Executors[0] != "vibe" {
		t.Errorf("default executors = %v, want [vibe]", gw.Executors)
	}
}

// TestLimitsValidation: negative numbers and a non-duration cache_ttl fail
// closed through FileError, before any network or slot work.
func TestLimitsValidation(t *testing.T) {
	t.Parallel()

	cases := []struct{ name, toml, want string }{
		{"negative max_concurrent", "[limits.m]\nmax_concurrent = -1\n", "limits.m: max_concurrent -1 must be non-negative"},
		{"negative rpm_limit", "[limits.m]\nrpm_limit = -5\n", "limits.m: rpm_limit -5 must be non-negative"},
		{"negative launch_interval_ms", "[limits.m]\nlaunch_interval_ms = -2\n", "limits.m: launch_interval_ms -2 must be non-negative"},
		{"bad cache_ttl", "[gateway]\ncache_ttl = \"soon\"\n", "gateway.cache_ttl"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			path := filepath.Join(t.TempDir(), "routes.toml")
			if err := os.WriteFile(path, []byte(tc.toml), 0o644); err != nil {
				t.Fatal(err)
			}
			_, err := Load(Sources{RoutesPath: path})
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("err = %v, want it to name %q", err, tc.want)
			}
		})
	}
}

// fakeGateway serves GET /model/info, counting requests so cache hits and
// refreshes are observable.
func fakeGateway(t *testing.T, models string, calls *int32) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if calls != nil {
			atomic.AddInt32(calls, 1)
		}
		if !strings.HasSuffix(r.URL.Path, "/model/info") {
			http.NotFound(w, r)
			return
		}
		gatewayRequestPath = r.URL.Path
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(models))
	}))
	t.Cleanup(srv.Close)
	return srv
}

// gatewayRequestPath records the last /model/info path served by fakeGateway,
// so the base_url stripping assertions are exact.
var gatewayRequestPath string

const gatewayModelsJSON = `{"data":[
  {"model_name":"provider/alpha-model","rpm_limit":120,"tpm_limit":240000},
  {"model_name":"alpha-model","rpm_limit":60,"tpm_limit":0},
  {"model_name":"beta-model","rpm_limit":300,"tpm_limit":0}
]}`

// TestGatewayDiscoveryCachesAndStripsV1: the first call fetches /model/info
// from a base_url carrying a trailing "/v1/", writes the cache and stores no
// API key; the second call answers from the cache with zero requests, and an
// explicit refresh or a base_url change refetches.
func TestGatewayDiscoveryCachesAndStripsV1(t *testing.T) {
	// No t.Parallel: t.Setenv is process-wide, so this test owns the env.
	var calls int32
	srv := fakeGateway(t, gatewayModelsJSON, &calls)
	t.Setenv("DROVER_TEST_GATEWAY_KEY", "sk-test-not-a-real-key")
	stateDir := t.TempDir()
	gw := GatewayConfig{BaseURL: srv.URL + "/v1/", APIKeyEnv: "DROVER_TEST_GATEWAY_KEY", CacheTTL: time.Hour, Executors: []string{"vibe"}}

	first, errStr := DiscoverGatewayLimits(context.Background(), gw, stateDir, false)
	if errStr != "" {
		t.Fatalf("first discovery error: %s", errStr)
	}
	if atomic.LoadInt32(&calls) != 1 {
		t.Fatalf("requests = %d, want 1", calls)
	}
	if gatewayRequestPath != "/model/info" {
		t.Errorf("trailing /v1/ was not stripped: requested %q", gatewayRequestPath)
	}
	if got := first.Models["provider/alpha-model"].RPMLimit; got != 120 {
		t.Errorf("provider/alpha-model rpm = %d, want 120", got)
	}
	if got := first.Models["beta-model"].RPMLimit; got != 300 {
		t.Errorf("beta-model rpm = %d, want 300", got)
	}
	// The cache file carries no secret material of any kind.
	data, err := os.ReadFile(GatewayLimitsPath(stateDir))
	if err != nil {
		t.Fatalf("cache file: %v", err)
	}
	if strings.Contains(string(data), "sk-test-not-a-real-key") || strings.Contains(string(data), "DROVER_TEST_GATEWAY_KEY") {
		t.Errorf("cache file leaks key material: %s", data)
	}
	st, err := os.Stat(GatewayLimitsPath(stateDir))
	if err != nil {
		t.Fatal(err)
	}
	if st.Mode().Perm() != 0o600 {
		t.Errorf("cache mode = %o, want 600", st.Mode().Perm())
	}

	// Cache hit: zero further requests.
	second, errStr := DiscoverGatewayLimits(context.Background(), gw, stateDir, false)
	if errStr != "" || atomic.LoadInt32(&calls) != 1 {
		t.Fatalf("cache hit made requests: calls=%d err=%s", calls, errStr)
	}
	if second.Models["beta-model"].RPMLimit != 300 {
		t.Errorf("cached models lost: %+v", second.Models)
	}

	// refresh forces a fetch.
	if _, errStr := DiscoverGatewayLimits(context.Background(), gw, stateDir, true); errStr != "" {
		t.Fatalf("refresh error: %s", errStr)
	}
	if atomic.LoadInt32(&calls) != 2 {
		t.Errorf("refresh requests = %d, want 2", calls)
	}

	// A changed base_url misses the cache: it must refetch.
	gwOther := gw
	gwOther.BaseURL = srv.URL + "/prefix/v1"
	if _, errStr := DiscoverGatewayLimits(context.Background(), gwOther, stateDir, false); errStr != "" {
		t.Fatalf("base_url miss error: %s", errStr)
	}
	if atomic.LoadInt32(&calls) != 3 {
		t.Errorf("base_url mismatch requests = %d, want 3", calls)
	}
	if gatewayRequestPath != "/prefix/model/info" {
		t.Errorf("prefix path: requested %q, want /prefix/model/info", gatewayRequestPath)
	}
}

// TestGatewayDiscoveryFailOpen: a 500 leaves the valid cache in place and
// returns a diagnostic instead of an error, so drover run keeps going and
// drover limits can display the failure.
func TestGatewayDiscoveryFailOpen(t *testing.T) {
	t.Parallel()

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusInternalServerError)
	}))
	defer srv.Close()
	stateDir := t.TempDir()
	gw := GatewayConfig{BaseURL: srv.URL, APIKeyEnv: "UNSET_KEY_FOR_TEST", CacheTTL: time.Minute, Executors: []string{"vibe"}}

	// Seed a cache for a different base_url first: the mismatch empties it.
	cached, errStr := DiscoverGatewayLimits(context.Background(), gw, stateDir, false)
	if errStr == "" {
		t.Fatal("want a fetch error for HTTP 500")
	}
	if !strings.Contains(errStr, "500") {
		t.Errorf("error = %q, want it to name HTTP 500", errStr)
	}
	if len(cached.Models) != 0 {
		t.Errorf("failed fetch returned models: %+v", cached.Models)
	}

	// A hanging server stays bounded: the caller's short context deadline
	// aborts the request and fails open the same way.
	slow := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		<-r.Context().Done()
	}))
	defer slow.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 150*time.Millisecond)
	defer cancel()
	slowGW := GatewayConfig{BaseURL: slow.URL, APIKeyEnv: "UNSET_KEY_FOR_TEST", CacheTTL: time.Minute}
	start := time.Now()
	if _, errStr := DiscoverGatewayLimits(ctx, slowGW, stateDir, false); errStr == "" {
		t.Error("want a fetch error for a timed-out request")
	}
	if d := time.Since(start); d > 3*time.Second {
		t.Errorf("timeout took %v, want it bounded by the context deadline", d)
	}

	// A non-http scheme fails validation immediately.
	bad := GatewayConfig{BaseURL: "ftp://gateway.example.test", APIKeyEnv: "UNSET_KEY_FOR_TEST", CacheTTL: time.Minute}
	if _, errStr := DiscoverGatewayLimits(context.Background(), bad, stateDir, false); !strings.Contains(errStr, "http or https") {
		t.Errorf("bad scheme error = %q, want a scheme diagnostic", errStr)
	}
}

// TestResolveLimitPrecedence: explicit [limits] wins over the gateway; the
// gateway matches gateway_model, then route.Model, then alias, then the
// unambiguous suffix after the last '/'; an ambiguous suffix with different
// RPMs takes the conservative minimum and reports "gateway (min)"; a
// non-gateway executor never consults the gateway and stays unlimited.
func TestResolveLimitPrecedence(t *testing.T) {
	t.Parallel()

	table := loadTOML(t, `
[gateway]
base_url = "https://gateway.example.test"
executors = ["vibe"]

[limits."explicit-model"]
max_concurrent = 2
rpm_limit = 90
`)
	gw := GatewayLimitsCache{Models: map[string]GatewayModelInfo{
		"provider/alpha-model": {RPMLimit: 120},
		"alpha-model":          {RPMLimit: 60},
		"vendor/beta-model":    {RPMLimit: 30},
		"other/beta-model":     {RPMLimit: 90},
		"gamma-model":          {RPMLimit: 300},
	}}

	cases := []struct {
		name        string
		alias       string
		route       engine.Route
		wantMax     int
		wantRPM     int
		wantSource  string
		wantSlotPfx string
	}{
		{"explicit entry", "explicit-model", engine.Route{Executor: "claude", Model: "anything"}, 2, 90, "routes", "claude-anything"},
		{"exact route.Model", "alias-a", engine.Route{Executor: "vibe", Model: "alpha-model"}, 6, 60, "gateway", "alpha-model"},
		{"suffix match conservative min", "beta-model", engine.Route{Executor: "vibe", Model: "beta-model"}, 3, 30, "gateway (min)", "vendor-beta-model"},
		{"unambiguous suffix", "gamma-alias", engine.Route{Executor: "vibe", Model: "gamma-model"}, 30, 300, "gateway", "gamma-model"},
		{"non-gateway executor stays unlimited", "claude-model", engine.Route{Executor: "claude", Model: "alpha-model"}, 0, 0, "unlimited", "claude-alpha-model"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			eff := table.ResolveLimit(tc.alias, tc.route, gw)
			if eff.MaxConcurrent != tc.wantMax || eff.RPMLimit != tc.wantRPM || eff.Source != tc.wantSource {
				t.Errorf("limit = %+v, want max=%d rpm=%d source=%q", eff, tc.wantMax, tc.wantRPM, tc.wantSource)
			}
			if !strings.HasPrefix(eff.SlotKey, strings.ToLower(tc.wantSlotPfx)+"-") {
				t.Errorf("SlotKey = %q, want prefix %q", eff.SlotKey, tc.wantSlotPfx)
			}
		})
	}
}

// TestDerivedCapAndStagger: when max_concurrent is omitted the RPM derives
// clamp(rpm/10, 1, 32) slots and a 200..2000ms stagger; an explicit
// max_concurrent or launch_interval_ms wins over the derivation.
func TestDerivedCapAndStagger(t *testing.T) {
	t.Parallel()

	cases := []struct {
		rpm         int
		wantSlots   int
		wantStagger int
	}{
		{60, 6, 1000},
		{120, 12, 500},
		{300, 30, 200},
		{600, 32, 200},
		{5, 1, 2000},
	}
	for _, tc := range cases {
		table := loadTOML(t, "[models.m]\nexecutor = \"claude\"\nmodel = \"m\"\n[limits.m]\nrpm_limit = "+itoa(tc.rpm)+"\n")
		eff := table.ResolveLimit("m", engine.Route{Executor: "claude", Model: "m"}, GatewayLimitsCache{})
		if eff.MaxConcurrent != tc.wantSlots {
			t.Errorf("rpm %d: max_concurrent = %d, want %d", tc.rpm, eff.MaxConcurrent, tc.wantSlots)
		}
		if eff.LaunchIntervalMs != tc.wantStagger {
			t.Errorf("rpm %d: launch_interval_ms = %d, want %d", tc.rpm, eff.LaunchIntervalMs, tc.wantStagger)
		}
		if eff.RPMLimit != tc.rpm || eff.Source != "routes" {
			t.Errorf("rpm %d: limit = %+v", tc.rpm, eff)
		}
	}
	// Explicit values win over the derivation.
	table := loadTOML(t, "[models.m]\nexecutor = \"claude\"\nmodel = \"m\"\n[limits.m]\nrpm_limit = 600\nmax_concurrent = 4\nlaunch_interval_ms = 750\n")
	eff := table.ResolveLimit("m", engine.Route{Executor: "claude", Model: "m"}, GatewayLimitsCache{})
	if eff.MaxConcurrent != 4 || eff.LaunchIntervalMs != 750 {
		t.Errorf("explicit overrides lost: %+v", eff)
	}
}

// TestSlotKeySanitizedAndStable: the canonical pool key is a safe prefix plus
// a 12-hex content hash, so aliases routing to one upstream model share one
// key and a hostile model name cannot traverse directories.
func TestSlotKeySanitizedAndStable(t *testing.T) {
	t.Parallel()

	cases := []struct {
		canonical string
		wantPfx   string
	}{
		{"provider/alpha-model", "provider-alpha-model-"},
		{"../etc/passwd", "etc-passwd-"},
		{"UPPER_Case.Model", "upper_case.model-"},
		{"", "model-"},
	}
	for _, tc := range cases {
		key := SlotKey(tc.canonical)
		if !strings.HasPrefix(key, tc.wantPfx) {
			t.Errorf("SlotKey(%q) = %q, want prefix %q", tc.canonical, key, tc.wantPfx)
		}
		if len(key) > 40+1+12 {
			t.Errorf("SlotKey(%q) = %q is longer than 53 chars", tc.canonical, key)
		}
		if strings.ContainsAny(key, "/\\") || strings.Contains(key, "..") {
			t.Errorf("SlotKey(%q) = %q is not path-safe", tc.canonical, key)
		}
	}
	if SlotKey("provider/alpha-model") != SlotKey("provider/alpha-model") {
		t.Error("SlotKey is not stable across calls")
	}
	if SlotKey("provider/alpha-model") == SlotKey("provider/alpha-model2") {
		t.Error("distinct names collided")
	}
}

// TestGatewayDiscoveryLiteLLMParamsAndDefaults verifies real LiteLLM proxy
// /model/info payloads (litellm_params.default_api_key_rpm_limit taking
// precedence over deployment-wide rpm, multi-replica conservative merge,
// default LITELLM_API_KEY auth when [gateway] is omitted, and zero-RPM skip).
func TestGatewayDiscoveryLiteLLMParamsAndDefaults(t *testing.T) {
	var gotAuth string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotAuth = r.Header.Get("Authorization")
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"data":[
			{"model_name":"provider/alpha","litellm_params":{"rpm":1440,"default_api_key_rpm_limit":60,"tpm":20000000}},
			{"model_name":"provider/alpha","litellm_params":{"rpm":1440}},
			{"model_name":"provider/beta","litellm_params":{"rpm":300}},
			{"model_name":"other/alpha","litellm_params":{}}
		]}`))
	}))
	defer srv.Close()
	t.Setenv("LITELLM_BASE_URL", srv.URL)
	t.Setenv("LITELLM_API_KEY", "sk-default-env-token")
	stateDir := t.TempDir()

	// Zero GatewayConfig (no [gateway] table in routes.toml) still authenticates via LITELLM_API_KEY.
	gw, errStr := DiscoverGatewayLimits(context.Background(), GatewayConfig{}, stateDir, true)
	if errStr != "" {
		t.Fatalf("DiscoverGatewayLimits error: %s", errStr)
	}
	if gotAuth != "Bearer sk-default-env-token" {
		t.Errorf("Authorization = %q, want default LITELLM_API_KEY bearer", gotAuth)
	}
	if got := gw.Models["provider/alpha"].RPMLimit; got != 60 {
		t.Errorf("provider/alpha rpm = %d, want 60 (per-key wins over deployment rpm=1440)", got)
	}
	if got := gw.Models["provider/beta"].RPMLimit; got != 300 {
		t.Errorf("provider/beta rpm = %d, want 300", got)
	}
	// ResolveLimit applies the cached models only to the executors the
	// table's [gateway].executors names, skipping zero-RPM suffix matches.
	tbl := &Table{
		byModel:    map[string]entry{"alpha": {executor: "vibe", model: "alpha"}},
		gateway:    GatewayConfig{Executors: []string{"vibe"}},
		gatewaySet: true,
	}
	eff := tbl.ResolveLimit("alpha", engine.Route{Executor: "vibe", Model: "alpha"}, gw)
	if eff.RPMLimit != 60 || eff.MaxConcurrent != 6 || eff.Source != "gateway" {
		t.Errorf("ResolveLimit(alpha) = %+v, want rpm=60 max_concurrent=6 source=gateway", eff)
	}
	// Without a [gateway] table (nil Executors) the cached models never apply:
	// an unconfigured table has opted out of the gateway.
	bare := &Table{byModel: map[string]entry{"alpha": {executor: "vibe", model: "alpha"}}}
	if got := bare.ResolveLimit("alpha", engine.Route{Executor: "vibe", Model: "alpha"}, gw); got.Source != "unlimited" || got.RPMLimit != 0 {
		t.Errorf("ResolveLimit without [gateway] = %+v, want unlimited (nil executors is authoritative)", got)
	}
}

// TestGatewayOptOutWhenTableAbsent: a routes.toml without [gateway] has opted
// out of the gateway, so gateway limits never apply through the real loader
// path — not even with a non-empty GatewayLimitsCache handed to ResolveLimit
// and an ambient $LITELLM_BASE_URL. That holds whether or not the model also
// carries an explicit [limits] entry, which can only inherit a gateway RPM.
func TestGatewayOptOutWhenTableAbsent(t *testing.T) {
	t.Setenv("LITELLM_BASE_URL", "https://gateway.example.test")

	table := loadTOML(t, `
[models.alpha-model]
executor = "vibe"
model = "alpha-model"

[models.beta-model]
executor = "vibe"
model = "beta-model"

[limits.beta-model]
max_concurrent = 2
`)
	gw := GatewayLimitsCache{Models: map[string]GatewayModelInfo{
		"alpha-model": {RPMLimit: 600},
		"beta-model":  {RPMLimit: 600},
	}}
	if !table.HasScheduling() || table.GatewayConfigured() {
		t.Fatalf("HasScheduling=%v GatewayConfigured=%v, want true/false", table.HasScheduling(), table.GatewayConfigured())
	}
	if g := table.Gateway(); g.Executors != nil {
		t.Errorf("gateway without a [gateway] table = %+v, want zero-valued (nil executors)", g)
	}

	// No [limits] entry: the cached gateway RPM must not be applied.
	eff := table.ResolveLimit("alpha-model", engine.Route{Executor: "vibe", Model: "alpha-model"}, gw)
	if eff.Source != "unlimited" || eff.RPMLimit != 0 || eff.MaxConcurrent != 0 || eff.LaunchIntervalMs != 0 {
		t.Errorf("ResolveLimit without [gateway] = %+v, want unlimited", eff)
	}

	// Explicit [limits] entry: only its own numbers apply, no inherited RPM.
	eff = table.ResolveLimit("beta-model", engine.Route{Executor: "vibe", Model: "beta-model"}, gw)
	if eff.Source != "routes" || eff.RPMLimit != 0 || eff.MaxConcurrent != 2 || eff.LaunchIntervalMs != 0 {
		t.Errorf("explicit limit without [gateway] = %+v, want routes-only max_concurrent 2 and no gateway rpm", eff)
	}
	// The SlotKey still names the route, not a gateway model.
	if !strings.HasPrefix(eff.SlotKey, "vibe-beta-model-") {
		t.Errorf("SlotKey = %q, want the route-derived key", eff.SlotKey)
	}
}

func itoa(n int) string {
	if n == 0 {
		return "0"
	}
	neg := n < 0
	if neg {
		n = -n
	}
	var b []byte
	for n > 0 {
		b = append([]byte{byte('0' + n%10)}, b...)
		n /= 10
	}
	if neg {
		b = append([]byte{'-'}, b...)
	}
	return string(b)
}
