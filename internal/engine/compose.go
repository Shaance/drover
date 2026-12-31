package engine

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"

	"github.com/Shaance/drover/internal/atomicfile"
)

// compose.go holds compose_tree(), the deterministic composition builtin: it
// resolves the settled implement() receipts a script passes it strictly from
// the engine's own journal, shelling the compose work out to cfg.Compose (so
// this package stays decoupled from internal/checkout), and persists the
// result beside the run so a resume replays the same commit without touching
// any packet worktree again.

// ComposeSource is one settled, verified direct implement() call resolved
// strictly from the engine's own journal (never trusted from Starlark dicts).
type ComposeSource struct {
	CallPath     string   `json:"call_path"`
	CallKey      string   `json:"call_key"`
	Attempt      int      `json:"attempt"`
	HerderRunID  string   `json:"herder_run_id"`
	BaseSHA      string   `json:"base_sha"`
	Worktree     string   `json:"worktree"`
	TreeOID      string   `json:"tree_oid"`
	ChangedFiles []string `json:"changed_files"`
	Checks       []string `json:"checks"`
}

// ComposedTree is one deterministic, persisted compose_tree() result in
// <runDir>/compositions.json.
type ComposedTree struct {
	Key       string          `json:"key"`
	Path      string          `json:"path"`
	BaseSHA   string          `json:"base_sha"`
	CommitOID string          `json:"commit_oid"`
	TreeOID   string          `json:"tree_oid"`
	Sources   []ComposeSource `json:"sources"`
}

// compositionsPath is the run's composition sidecar.
func compositionsPath(runDir string) string { return filepath.Join(runDir, "compositions.json") }

// ComposedPackPath is one composition's packfile: the commit, its trees and
// its blobs, packed beside the run so `git gc --prune=now` cannot take the
// unreferenced composed commit. cmd/drover reads the same path to restore or
// read a composed base for `drover reverify` and the read-only diff views.
func ComposedPackPath(runDir, key string) string {
	short := key
	if len(short) > 16 {
		short = short[:16]
	}
	return filepath.Join(runDir, "composed", short+".pack")
}

// ReadCompositions reads the run's composition sidecar. A missing file reads
// as an empty list; malformed JSON fails closed so a reader never composes or
// lands from a corrupt record.
func ReadCompositions(runDir string) ([]ComposedTree, error) {
	data, err := os.ReadFile(compositionsPath(runDir))
	if err != nil {
		if os.IsNotExist(err) {
			return nil, nil
		}
		return nil, err
	}
	var recs []ComposedTree
	if err := json.Unmarshal(data, &recs); err != nil {
		return nil, fmt.Errorf("compositions.json: %w", err)
	}
	return recs, nil
}

// writeCompositions persists the composition sidecar atomically.
func writeCompositions(runDir string, recs []ComposedTree) error {
	data, err := json.MarshalIndent(recs, "", "  ")
	if err != nil {
		return err
	}
	return atomicfile.Write(compositionsPath(runDir), append(data, '\n'), 0o644)
}

// composeKey is the deterministic identity of one compose_tree() result: the
// hex sha256 over the canonical JSON of the call-tree path, the shared base
// commit and the ordered sources' (call_key, attempt, tree_oid) triples. It
// names the run's sidecar entry and its packfile, so a resume recomputes the
// same key without reading any worktree.
func composeKey(path, baseSHA string, sources []ComposeSource) string {
	type source struct {
		CallKey string `json:"call_key"`
		Attempt int    `json:"attempt"`
		TreeOID string `json:"tree_oid"`
	}
	material := struct {
		Path    string   `json:"path"`
		BaseSHA string   `json:"base_sha"`
		Sources []source `json:"sources"`
	}{path, baseSHA, make([]source, 0, len(sources))}
	for _, s := range sources {
		material.Sources = append(material.Sources, source{s.CallKey, s.Attempt, s.TreeOID})
	}
	b, _ := json.Marshal(material)
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:])
}
