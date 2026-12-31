package engine

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"

	starjson "go.starlark.net/lib/json"
	"go.starlark.net/starlark"
)

// callKey is the hex sha256 over the canonical JSON of the call's path,
// prompt, requested model and effort, canonicalized schema and resolved
// route. Label, phase and artifact are deliberately excluded. The path names
// the call's position in the call tree, so the key is timing-independent.
// BaseSHA is the opt-in base= commit: omitempty keeps every call without
// base= (the whole v1-v7 surface) byte-identical to the key it always had.
func callKey(path, prompt string, o Options, route Route) (string, error) {
	schema := json.RawMessage("null")
	if o.Schema != nil {
		canon, err := canonicalJSON(o.Schema)
		if err != nil {
			return "", fmt.Errorf("schema is not valid JSON: %w", err)
		}
		schema = canon
	}
	material := struct {
		Path    string          `json:"path"`
		Prompt  string          `json:"prompt"`
		Model   string          `json:"model"`
		Effort  string          `json:"effort"`
		Schema  json.RawMessage `json:"schema"`
		Route   routeJSON       `json:"route"`
		BaseSHA string          `json:"base_sha,omitempty"`
	}{path, prompt, o.Model, o.Effort, schema, routeOf(route), o.BaseSHA}
	b, err := json.Marshal(material)
	if err != nil {
		return "", err
	}
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:]), nil
}

// directCallKey is the call key for an implement() call: the hex sha256 over
// the canonical JSON of the kind, call-tree path, prompt, resolved route,
// pinned base SHA and the direct spec's paths, checks and ignore globs.
// Label, phase and allow_overlap are deliberately excluded. The review
// callKey above is untouched, so v0 keys stay byte-identical.
func directCallKey(path, prompt string, route Route, d DirectSpec) (string, error) {
	material := struct {
		Kind        CallKind  `json:"kind"`
		Path        string    `json:"path"`
		Prompt      string    `json:"prompt"`
		Route       routeJSON `json:"route"`
		BaseSHA     string    `json:"base_sha"`
		Paths       []string  `json:"paths"`
		Checks      []string  `json:"checks"`
		IgnoreGlobs []string  `json:"ignore_globs,omitempty"`
	}{CallKindDirect, path, prompt, routeOf(route), d.BaseSHA(), d.Paths(), d.Checks(), d.IgnoreGlobs()}
	b, err := json.Marshal(material)
	if err != nil {
		return "", err
	}
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:]), nil
}

// canonicalJSON re-encodes raw with sorted object keys and preserved number
// literals, so equal schemas produce equal keys.
func canonicalJSON(raw json.RawMessage) (json.RawMessage, error) {
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	var v any
	if err := dec.Decode(&v); err != nil {
		return nil, err
	}
	return json.Marshal(v)
}

// encodeJSON converts a Starlark value (dict with string keys, list, tuple,
// string, int, float, bool, None) to JSON. The encoder sorts object keys, so
// the output is deterministic.
func encodeJSON(t *starlark.Thread, v starlark.Value) (json.RawMessage, error) {
	s, err := starlark.Call(t, starjson.Module.Members["encode"], starlark.Tuple{v}, nil)
	if err != nil {
		return nil, err
	}
	return json.RawMessage(string(s.(starlark.String))), nil
}

func decodeJSON(t *starlark.Thread, raw json.RawMessage) (starlark.Value, error) {
	return starlark.Call(t, starjson.Module.Members["decode"], starlark.Tuple{starlark.String(string(raw))}, nil)
}

// scriptDecode checks a value the way the script will read it: through
// Starlark's json.decode on a scratch thread.
func scriptDecode(raw json.RawMessage) error {
	_, err := decodeJSON(&starlark.Thread{Name: "decode"}, raw)
	return err
}

// display renders a value for log(): strings unquoted, others as Starlark
// prints them.
func display(v starlark.Value) string {
	if s, ok := starlark.AsString(v); ok {
		return s
	}
	return v.String()
}

const maxShareSize = 1 << 20

// tupleKey keys a non-empty tuple by first-element address and length: a
// prefix slice shares the backing array.
type tupleKey struct {
	first *starlark.Value
	n     int
}

// freezeForSharing validates a value graph, then freezes every deferred
// root. Native List and Dict Freeze set a frozen flag before descending, so
// cycles through them terminate; Tuple, Function, cell and bound-builtin
// Freeze carry no flag, so a cycle of only those edges would recurse without
// end, and their per-path expansion is what maxShareSize bounds. Lists and
// dicts are cuts: the walk defers their elements as roots and rejects any
// back edge between unguarded nodes. Freezing each deferred root re-freezes
// captures behind containers frozen by an earlier share.
func freezeForSharing(root starlark.Value) error {
	roots := []starlark.Value{root}
	recorded := map[starlark.Value]bool{}
	sizes := map[any]int64{}
	active := map[any]bool{}
	var walk func(starlark.Value) (int64, error)
	walk = func(v starlark.Value) (int64, error) {
		if v == nil {
			return 0, nil
		}
		var key any
		var kids []starlark.Value
		var extra int64
		switch v := v.(type) {
		case *starlark.List:
			if !recorded[v] {
				recorded[v] = true
				for i := 0; i < v.Len(); i++ {
					roots = append(roots, v.Index(i))
				}
			}
			return 1, nil
		case *starlark.Dict:
			if !recorded[v] {
				recorded[v] = true
				for _, item := range v.Items() {
					roots = append(roots, item[0], item[1])
				}
			}
			return 1, nil
		case starlark.Tuple:
			if len(v) == 0 {
				return 1, nil
			}
			key = tupleKey{&v[0], len(v)}
			kids = v
		case *starlark.Function:
			key = v
			// Consult a completed function's memoized size before enumerating its parameters.
			if sz, ok := sizes[key]; ok {
				return sz, nil
			}
			for i := 0; i < v.NumFreeVars(); i++ {
				if _, fv := v.FreeVar(i); fv != nil {
					kids = append(kids, fv)
				}
			}
			// The keyword-only range sits between the positional parameters
			// and the *args/**kwargs slots; a nil default there is a required
			// slot's mandatory placeholder, charged once (real defaults walk).
			kwStart := v.NumParams() - v.NumKwonlyParams()
			if v.HasVarargs() {
				kwStart--
			}
			if v.HasKwargs() {
				kwStart--
			}
			for i := 0; i < v.NumParams(); i++ {
				if d := v.ParamDefault(i); d != nil {
					kids = append(kids, d)
				} else if i >= kwStart && i < kwStart+v.NumKwonlyParams() {
					extra++
				}
			}
		case *starlark.Builtin:
			if v.Receiver() == nil {
				return 1, nil
			}
			key = v
			kids = []starlark.Value{v.Receiver()}
		default:
			return 1, nil
		}
		if sz, ok := sizes[key]; ok {
			return sz, nil
		}
		if active[key] {
			return 0, fmt.Errorf("cannot freeze %s for sharing: it reaches itself without passing through a list or dict", shareNodeName(v))
		}
		active[key] = true
		defer delete(active, key)
		total := int64(1) + extra
		for _, k := range kids {
			sz, err := walk(k)
			if err != nil {
				return 0, err
			}
			total += sz
			if total > maxShareSize {
				return 0, fmt.Errorf("value graph too large to freeze for sharing: over %d expanded values", maxShareSize)
			}
		}
		sizes[key] = total
		return total, nil
	}
	var total int64
	for i := 0; i < len(roots); i++ {
		sz, err := walk(roots[i])
		if err != nil {
			return err
		}
		total += sz
		if total > maxShareSize {
			return fmt.Errorf("value graph too large to freeze for sharing: over %d expanded values", maxShareSize)
		}
	}
	for _, r := range roots {
		r.Freeze()
	}
	return nil
}

func shareNodeName(v starlark.Value) string {
	if f, ok := v.(*starlark.Function); ok {
		return fmt.Sprintf("function %s at %s", f.Name(), f.Position())
	}
	return v.Type()
}
