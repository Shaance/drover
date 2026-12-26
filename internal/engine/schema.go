package engine

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"strings"
	"sync"

	"github.com/santhosh-tekuri/jsonschema/v6"
)

// lastJSONBlock returns the content of the last complete fenced json block:
// an opening line that is exactly ```json (surrounding whitespace allowed,
// not ```jsonl), a closing line that is only ```, and every line between as
// data, so backticks inside JSON strings stay data. Text ending inside an
// open json fence (truncated output) has no complete block, even when an
// earlier one closed, so the one correction runs instead of settling an
// echoed example.
func lastJSONBlock(text string) (string, bool) {
	var block, last []string
	found := false
	inBlock := false
	for _, ln := range strings.Split(text, "\n") {
		trim := strings.TrimSpace(ln)
		switch {
		case !inBlock && trim == "```json":
			inBlock = true
			block = nil
		case inBlock && trim == "```":
			inBlock = false
			last = block
			found = true
		case inBlock:
			block = append(block, ln)
		}
	}
	if inBlock || !found {
		return "", false
	}
	return strings.Join(last, "\n"), true
}

func oneLine(s string) string { return strings.Join(strings.Fields(s), " ") }

// validator compiles and caches JSON schemas by content hash.
type validator struct {
	mu    sync.Mutex
	cache map[string]*jsonschema.Schema
}

func (v *validator) compile(schema json.RawMessage) (*jsonschema.Schema, error) {
	sum := sha256.Sum256(schema)
	key := hex.EncodeToString(sum[:])
	v.mu.Lock()
	defer v.mu.Unlock()
	if s, ok := v.cache[key]; ok {
		return s, nil
	}
	doc, err := jsonschema.UnmarshalJSON(bytes.NewReader(schema))
	if err != nil {
		return nil, err
	}
	c := jsonschema.NewCompiler()
	// No ambient loader: a $ref to a file or URL fails instead of reading
	// local state; in-document references (#/$defs/...) still resolve.
	c.UseLoader(nil)
	url := "https://drover.invalid/schema/" + key + ".json"
	if err := c.AddResource(url, doc); err != nil {
		return nil, err
	}
	s, err := c.Compile(url)
	if err != nil {
		return nil, err
	}
	if v.cache == nil {
		v.cache = map[string]*jsonschema.Schema{}
	}
	v.cache[key] = s
	return s, nil
}

// validateReport extracts the last fenced json block from report and
// validates it against schema. It returns the block's JSON and a problem
// description, empty when the block is valid.
func (v *validator) validateReport(schema json.RawMessage, report string) (json.RawMessage, string) {
	block, ok := lastJSONBlock(report)
	if !ok {
		return nil, "report contains no complete fenced ```json block"
	}
	inst, err := jsonschema.UnmarshalJSON(strings.NewReader(block))
	if err != nil {
		return nil, fmt.Sprintf("fenced json block is not valid JSON: %s", oneLine(err.Error()))
	}
	sch, err := v.compile(schema)
	if err != nil {
		return nil, fmt.Sprintf("schema does not compile: %s", oneLine(err.Error()))
	}
	if err := sch.Validate(inst); err != nil {
		return nil, fmt.Sprintf("output does not match schema: %s", oneLine(err.Error()))
	}
	// A decoded JSON value always re-encodes; UseNumber keeps number literals.
	value, _ := json.Marshal(inst)
	return value, ""
}
