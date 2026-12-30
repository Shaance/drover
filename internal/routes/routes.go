// Package routes loads drover's model routing table from three layers —
// presets.json, routes.toml, then --route flags, later winning per model —
// and resolves (model, effort) to engine.Route.
package routes

import (
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"unicode"

	"github.com/BurntSushi/toml"
	"github.com/Shaance/drover/internal/engine"
)

// Sources are the three routing layers, in increasing precedence.
type Sources struct {
	PresetsPath string   // ai-skills presets.json; a missing file is an empty layer
	RoutesPath  string   // the user's routes.toml; a missing file is an empty layer
	LegacyFlags []string // pre-v5 saved --route flags where '@' is literal in model names
	Flags       []string // values of repeated --route flags, in command-line order
}

// FlagError is a malformed --route value.
type FlagError struct {
	Flag string
	Err  error
}

func (e *FlagError) Error() string { return fmt.Sprintf("invalid --route value %q: %v", e.Flag, e.Err) }
func (e *FlagError) Unwrap() error { return e.Err }

// FileError is an unreadable or malformed presets.json or routes.toml.
type FileError struct {
	Path string
	Err  error
}

func (e *FileError) Error() string { return fmt.Sprintf("%s: %v", e.Path, e.Err) }
func (e *FileError) Unwrap() error { return e.Err }

// entry is one model's effective route plus the effort rule of its layer.
type entry struct {
	source         string // "presets", "routes" or "flag"
	executor       string
	model          string
	profile        string
	efforts        []string          // presets: the allowed efforts
	effortMap      map[string]string // routes.toml: requested -> executor effort; nil passes through
	effortOverride string            // --route m=exec:model@effort: pins the effort for this model
	fallback       []string          // routes.toml: opt-in 1-hop fallback alias chain
}

// validate checks a routes.toml or --route entry; flag entries never carry a
// profile, so the profile rule only bites file entries.
func (e *entry) validate() error {
	switch e.executor {
	case "vibe", "codex", "claude":
	case "":
		return errors.New("executor is required (vibe, codex or claude)")
	default:
		return fmt.Errorf("unknown executor %q (vibe, codex or claude)", e.executor)
	}
	if e.model == "" {
		return errors.New("model is required")
	}
	if e.profile != "" && e.executor != "claude" {
		return fmt.Errorf("profile is only valid for the claude executor, not %q", e.executor)
	}
	return nil
}

// Table is the effective routing table once all layers are applied; Resolve
// only reads it, so it is safe for concurrent use. The gateway settings and
// the [limits.<model>] scheduling table ride alongside byModel and never reach
// engine.Route, Snapshot, call keys or metaVersion: limits are scheduling
// policy, not routing.
type Table struct {
	byModel    map[string]entry
	gateway    GatewayConfig
	gatewaySet bool // routes.toml carries a [gateway] table
	limits     map[string]ModelLimit
}

var _ engine.Resolver = (*Table)(nil)
var _ engine.FallbackResolver = (*Table)(nil)

// Load merges the layers: presets.json, then routes.toml, then the --route
// flags; a later layer replaces an earlier one for the same model. Load stays
// offline: gateway limits are discovered separately by DiscoverGatewayLimits.
func Load(src Sources) (*Table, error) {
	t := &Table{byModel: map[string]entry{}, limits: map[string]ModelLimit{}}
	if err := t.loadPresets(src.PresetsPath); err != nil {
		return nil, err
	}
	if err := t.loadRoutes(src.RoutesPath); err != nil {
		return nil, err
	}
	for _, flag := range src.LegacyFlags {
		if err := t.applyFlag(flag, false); err != nil {
			return nil, err
		}
	}
	for _, flag := range src.Flags {
		if err := t.applyFlag(flag, true); err != nil {
			return nil, err
		}
	}
	if err := t.validateFallbacks(src.RoutesPath); err != nil {
		return nil, err
	}
	return t, nil
}

// validateFallbacks enforces the 1-hop flat fallback contract across the
// merged table: no self-reference, no duplicate entries in one list, every
// target alias must exist in the merged table, and no target may itself
// define a fallback (2-hop chaining is refused). Sorted names keep the
// reported error deterministic.
func (t *Table) validateFallbacks(routesPath string) error {
	for _, name := range slices.Sorted(maps.Keys(t.byModel)) {
		fb := t.byModel[name].fallback
		if len(fb) == 0 {
			continue
		}
		seen := map[string]bool{}
		for _, target := range fb {
			if target == name {
				return &FileError{Path: routesPath, Err: fmt.Errorf("models.%s: fallback lists itself", name)}
			}
			if seen[target] {
				return &FileError{Path: routesPath, Err: fmt.Errorf("models.%s: duplicate fallback target %q", name, target)}
			}
			seen[target] = true
			te, ok := t.byModel[target]
			if !ok {
				return &FileError{Path: routesPath, Err: fmt.Errorf("models.%s: fallback target %q has no route in the merged table", name, target)}
			}
			if len(te.fallback) > 0 {
				return &FileError{Path: routesPath, Err: fmt.Errorf("models.%s: fallback target %q itself defines fallback (2-hop chaining is not allowed)", name, target)}
			}
		}
	}
	return nil
}

// Fallbacks returns a copy of the alias's configured fallback chain, or nil
// when the alias defines none.
func (t *Table) Fallbacks(alias string) []string {
	e, ok := t.byModel[alias]
	if !ok || len(e.fallback) == 0 {
		return nil
	}
	return slices.Clone(e.fallback)
}

// HasFallbacks reports whether any model in the merged table defines a
// fallback chain.
func (t *Table) HasFallbacks() bool {
	for _, e := range t.byModel {
		if len(e.fallback) > 0 {
			return true
		}
	}
	return false
}

// RouteRows returns every model's routing entry sorted by alias, for offline
// display (drover routes). Each row carries the alias, source layer, executor,
// executor-side model, profile, the layer's effort rule, and the fallback
// chain.
type RouteRow struct {
	Alias    string
	Source   string
	Executor string
	Model    string
	Profile  string
	Efforts  string // raw JSON per layer shape, "" when absent
	Effort   string // @effort pin from a --route flag
	Fallback []string
}

// Rows projects the merged table into display rows sorted by alias.
func (t *Table) Rows() []RouteRow {
	out := make([]RouteRow, 0, len(t.byModel))
	for _, name := range slices.Sorted(maps.Keys(t.byModel)) {
		e := t.byModel[name]
		r := RouteRow{
			Alias: name, Source: e.source, Executor: e.executor, Model: e.model,
			Profile: e.profile, Effort: e.effortOverride, Fallback: slices.Clone(e.fallback),
		}
		switch e.source {
		case "presets":
			if b, err := json.Marshal(e.efforts); err == nil {
				r.Efforts = string(b)
			}
		case "routes":
			if e.effortMap != nil {
				if b, err := json.Marshal(e.effortMap); err == nil {
					r.Efforts = string(b)
				}
			}
		}
		out = append(out, r)
	}
	return out
}

// loadPresets applies layer 1: every model in the presets.json models object
// runs on vibe under its own name with its listed efforts; other top-level
// keys are ignored.
func (t *Table) loadPresets(path string) error {
	data, err := os.ReadFile(path)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return nil
		}
		return &FileError{Path: path, Err: err}
	}
	var doc struct {
		Models map[string][]string `json:"models"`
	}
	if err := json.Unmarshal(data, &doc); err != nil {
		return &FileError{Path: path, Err: err}
	}
	for name, efforts := range doc.Models {
		t.byModel[name] = entry{source: "presets", executor: "vibe", model: name, efforts: efforts}
	}
	return nil
}

// tomlDoc is the routes.toml shape; keys outside it are rejected through
// MetaData.Undecoded. [gateway] and [limits.<model>] are separate top-level
// tables: scheduling limits never live on [models.<name>], so a user tunes
// concurrency for a presets.json model without duplicating its route.
type tomlDoc struct {
	Models  map[string]tomlModel `toml:"models"`
	Gateway tomlGateway          `toml:"gateway"`
	Limits  map[string]tomlLimit `toml:"limits"`
}

type tomlModel struct {
	Executor string            `toml:"executor"`
	Model    string            `toml:"model"`
	Profile  string            `toml:"profile"`
	Efforts  map[string]string `toml:"efforts"`
	Fallback []string          `toml:"fallback"`
}

type tomlGateway struct {
	BaseURL   string   `toml:"base_url"`
	APIKeyEnv string   `toml:"api_key_env"`
	CacheTTL  string   `toml:"cache_ttl"`
	Executors []string `toml:"executors"`
}

type tomlLimit struct {
	MaxConcurrent    int    `toml:"max_concurrent"`
	RPMLimit         int    `toml:"rpm_limit"`
	LaunchIntervalMs int    `toml:"launch_interval_ms"`
	GatewayModel     string `toml:"gateway_model"`
}

// loadRoutes applies layer 2: a routes.toml entry replaces the layer-1 route
// for that model entirely.
func (t *Table) loadRoutes(path string) error {
	var doc tomlDoc
	md, err := toml.DecodeFile(path, &doc)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return nil
		}
		return &FileError{Path: path, Err: err}
	}
	if keys := md.Undecoded(); len(keys) > 0 {
		names := make([]string, len(keys))
		for i, k := range keys {
			names[i] = k.String()
		}
		return &FileError{Path: path, Err: fmt.Errorf("unknown keys: %s", strings.Join(names, ", "))}
	}
	// Sorted names keep the reported error deterministic.
	for _, name := range slices.Sorted(maps.Keys(doc.Models)) {
		m := doc.Models[name]
		e := entry{source: "routes", executor: m.Executor, model: m.Model, profile: m.Profile, effortMap: m.Efforts, fallback: m.Fallback}
		if e.profile != "" && !filepath.IsAbs(e.profile) {
			if strings.HasPrefix(e.profile, "~") {
				return &FileError{Path: path, Err: fmt.Errorf("models.%s: profile %q: tilde expansion is not supported; use an absolute path or a path relative to routes.toml", name, e.profile)}
			}
			// A relative profile resolves against the routes.toml directory, so
			// key, snapshot and herder argv carry one absolute path from any cwd.
			abs, err := resolveProfile(path, e.profile)
			if err != nil {
				return &FileError{Path: path, Err: err}
			}
			e.profile = abs
		}
		if err := e.validate(); err != nil {
			return &FileError{Path: path, Err: fmt.Errorf("models.%s: %w", name, err)}
		}
		t.byModel[name] = e
	}
	if err := t.loadGatewayAndLimits(path, doc, md.IsDefined("gateway")); err != nil {
		return err
	}
	return nil
}

// loadGatewayAndLimits decodes the two scheduling tables: [gateway] with its
// defaults, and [limits.<model>] validated non-negative. Neither table ever
// touches t.byModel. The [gateway] table is the opt-in switch: base_url may
// be omitted (falling back to $LITELLM_BASE_URL at use time), but an absent
// table means gateway discovery stays off whatever the ambient environment
// says, so t.gateway is left zero-valued (nil Executors) rather than taking
// the defaults that would make every vibe route look gateway-routed.
func (t *Table) loadGatewayAndLimits(routesPath string, doc tomlDoc, gatewaySet bool) error {
	t.gatewaySet = gatewaySet
	if gatewaySet {
		gw, err := gatewayFromTOML(routesPath, doc.Gateway)
		if err != nil {
			return err
		}
		t.gateway = gw
	}
	// Sorted names keep the reported error deterministic.
	for _, name := range slices.Sorted(maps.Keys(doc.Limits)) {
		l := doc.Limits[name]
		if l.MaxConcurrent < 0 {
			return &FileError{Path: routesPath, Err: fmt.Errorf("limits.%s: max_concurrent %d must be non-negative", name, l.MaxConcurrent)}
		}
		if l.RPMLimit < 0 {
			return &FileError{Path: routesPath, Err: fmt.Errorf("limits.%s: rpm_limit %d must be non-negative", name, l.RPMLimit)}
		}
		if l.LaunchIntervalMs < 0 {
			return &FileError{Path: routesPath, Err: fmt.Errorf("limits.%s: launch_interval_ms %d must be non-negative", name, l.LaunchIntervalMs)}
		}
		t.limits[name] = ModelLimit{
			MaxConcurrent: l.MaxConcurrent, RPMLimit: l.RPMLimit,
			LaunchIntervalMs: l.LaunchIntervalMs, GatewayModel: l.GatewayModel,
		}
	}
	return nil
}

// resolveProfile makes a relative profile absolute against the routes.toml
// directory without lexical cleaning: filepath.Join and filepath.Abs clean
// the result, and cleaning a symlink followed by .. selects a different
// directory than the kernel resolves. The directory is taken with
// filepath.Split, not filepath.Dir, because Dir cleans routesPath itself.
// A profile without ".." keeps the lexical absolute spelling — the form
// earlier versions recorded in run journals; physically resolving it would
// rewrite spellings like /var to /private/var on macOS and change every
// call key. Only a profile containing .. is evaluated physically, because
// the kernel resolves .. against the symlink target while lexical cleaning
// resolves it against the wrong parent; a path that does not exist yet
// keeps the non-cleaned absolute join so the kernel still resolves it the
// same way when the profile is used.
func resolveProfile(routesPath, profile string) (string, error) {
	dir, _ := filepath.Split(routesPath)
	joined := dir + profile
	if !filepath.IsAbs(joined) {
		cwd, err := os.Getwd()
		if err != nil {
			return "", err
		}
		joined = cwd + "/" + joined
	}
	if !strings.Contains(profile, "..") {
		return joined, nil
	}
	if resolved, err := filepath.EvalSymlinks(joined); err == nil {
		return resolved, nil
	}
	return joined, nil
}

// applyFlag applies layer 3: <model>=<executor>:<executor model>[@<effort>].
// When parseEffort is true (v5+ grammar), an @<effort> suffix pins the effort
// for that model and overrides the requested one; when false (pre-v5 saved
// flags), '@' stays a literal character of the executor model so legacy runs
// replay under their original call keys. No profile; a later flag wins.
func (t *Table) applyFlag(flag string, parseEffort bool) error {
	model, rest, ok1 := strings.Cut(flag, "=")
	executor, exModel, ok2 := strings.Cut(rest, ":")
	if !ok1 || !ok2 || model == "" || exModel == "" {
		return &FlagError{Flag: flag, Err: errors.New("want <model>=<executor>:<executor model>[@<effort>]")}
	}
	effortOverride := ""
	if parseEffort {
		if i := strings.LastIndexByte(exModel, '@'); i >= 0 {
			exModel, effortOverride = exModel[:i], exModel[i+1:]
			if exModel == "" {
				return &FlagError{Flag: flag, Err: errors.New("@<effort> needs a model before it")}
			}
			if err := checkEffort(effortOverride); err != nil {
				return &FlagError{Flag: flag, Err: err}
			}
		}
	}
	e := entry{source: "flag", executor: executor, model: exModel, effortOverride: effortOverride}
	if err := e.validate(); err != nil {
		return &FlagError{Flag: flag, Err: err}
	}
	t.byModel[model] = e
	return nil
}

// HasPinnedEffort reports whether any --route flag carries an @<effort> suffix
// (v5 route grammar that pre-v5 binaries would treat as part of the model name).
func HasPinnedEffort(flags []string) bool {
	for _, flag := range flags {
		if _, rest, ok := strings.Cut(flag, "="); ok {
			if _, exModel, ok := strings.Cut(rest, ":"); ok && strings.LastIndexByte(exModel, '@') >= 0 {
				return true
			}
		}
	}
	return false
}

// checkEffort accepts a non-empty @<effort> suffix with no whitespace or
// control characters, the same shape herder's ArmSpec::parse takes.
func checkEffort(effort string) error {
	if effort == "" {
		return errors.New("missing effort after '@'")
	}
	for _, r := range effort {
		if unicode.IsSpace(r) || unicode.IsControl(r) {
			return fmt.Errorf("effort %q contains whitespace or control characters", effort)
		}
	}
	return nil
}

// Resolve maps a requested model and effort to the effective route.
func (t *Table) Resolve(model, effort string) (engine.Route, error) {
	e, ok := t.byModel[model]
	if !ok {
		return engine.Route{}, fmt.Errorf("no route for model %s; add it to routes.toml or pass --route", model)
	}
	r := engine.Route{Executor: e.executor, Model: e.model, Profile: e.profile}
	// A --route @effort override wins over any requested effort, empty or
	// not: it is a per-run reroute, not a default.
	if e.effortOverride != "" {
		r.Effort = e.effortOverride
		return r, nil
	}
	// An empty requested effort resolves with an empty Effort in every
	// layer; a non-empty effort follows the layer's rule.
	switch e.source {
	case "presets":
		if effort != "" && !slices.Contains(e.efforts, effort) {
			return engine.Route{}, fmt.Errorf("model %s: effort %q not allowed (allowed: %s)",
				model, effort, strings.Join(e.efforts, ", "))
		}
		r.Effort = effort
	case "routes":
		if effort != "" && e.effortMap != nil {
			mapped, ok := e.effortMap[effort]
			if !ok {
				return engine.Route{}, fmt.Errorf("model %s: effort %q not in efforts table (allowed: %s)",
					model, effort, strings.Join(slices.Sorted(maps.Keys(e.effortMap)), ", "))
			}
			r.Effort = mapped
		} else {
			r.Effort = effort
		}
	default: // "flag": the requested effort passes through unchanged.
		r.Effort = effort
	}
	return r, nil
}

// SnapshotEntry is one model's route as recorded in a snapshot: the layer
// that set it, the executor and executor-side model, and the layer's effort
// rule (profile, efforts as raw JSON per layer shape, and the @effort a
// --route flag pinned). Fallback is the opt-in 1-hop fallback alias chain.
type SnapshotEntry struct {
	Source   string          `json:"source"`
	Executor string          `json:"executor"`
	Model    string          `json:"model"`
	Profile  string          `json:"profile,omitempty"`
	Efforts  json.RawMessage `json:"efforts,omitempty"`
	Effort   string          `json:"effort,omitempty"`
	Fallback []string        `json:"fallback,omitempty"`
}

// ReadSnapshot decodes the bytes Snapshot writes. It stays lenient — unknown
// fields ignored, missing fields allowed, no validation — so a reader such
// as drover status accepts snapshots written by any drover version.
func ReadSnapshot(data []byte) (map[string]SnapshotEntry, error) {
	var snap struct {
		Models map[string]SnapshotEntry `json:"models"`
	}
	if err := json.Unmarshal(data, &snap); err != nil {
		return nil, err
	}
	return snap.Models, nil
}

// Snapshot returns the effective table as deterministic JSON: sorted map
// keys, fixed field order, byte-identical across calls and processes.
func (t *Table) Snapshot() json.RawMessage {
	models := make(map[string]SnapshotEntry, len(t.byModel))
	for name, e := range t.byModel {
		s := SnapshotEntry{Source: e.source, Executor: e.executor, Model: e.model, Profile: e.profile, Effort: e.effortOverride, Fallback: slices.Clone(e.fallback)}
		switch e.source {
		case "presets":
			s.Efforts, _ = json.Marshal(e.efforts)
		case "routes":
			if e.effortMap != nil {
				s.Efforts, _ = json.Marshal(e.effortMap)
			}
		}
		models[name] = s
	}
	// Strings and string maps never fail to marshal.
	out, _ := json.Marshal(struct {
		Models map[string]SnapshotEntry `json:"models"`
	}{Models: models})
	return out
}
