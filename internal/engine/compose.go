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

// isSHA256Hex reports whether s is exactly 64 lowercase hex characters, the
// shape ComposeKey produces. A composition key names a packfile under the run
// directory, so anything else — a traversal, an uppercase hex string, a short
// prefix — is refused before it becomes a path.
func isSHA256Hex(s string) bool {
	if len(s) != 64 {
		return false
	}
	for _, c := range s {
		if (c < '0' || c > '9') && (c < 'a' || c > 'f') {
			return false
		}
	}
	return true
}

// ComposedPackPath is one composition's packfile: the commit, its trees and
// its blobs, packed beside the run so `git gc --prune=now` cannot take the
// unreferenced composed commit. cmd/drover reads the same path to restore or
// read a composed base for `drover reverify` and the read-only diff views.
//
// key must be a full sha256 hex digest: the key is the only untrusted input
// that reaches a filesystem path here, so a record carrying anything else is
// refused instead of resolving a packfile outside the run directory.
func ComposedPackPath(runDir, key string) (string, error) {
	if !isSHA256Hex(key) {
		return "", fmt.Errorf("composition key %q is not a 64-char lowercase hex digest", key)
	}
	return filepath.Join(runDir, "composed", key[:16]+".pack"), nil
}

// ReadCompositions reads the run's composition sidecar through
// os.OpenRoot(runDir), so a symlinked compositions.json (or a symlink on any
// path component) can never redirect the read outside the run directory: an
// escape fails closed instead of loading a record the run never wrote. A
// missing run directory or sidecar reads as an empty list; malformed JSON
// fails closed so a reader never composes or lands from a corrupt record.
// Every record's key and OIDs are validated here, the one door every reader
// (compose replay, the landing guard, reverify, the diff views) goes through,
// so a record edited by hand can name neither a packfile outside the run
// directory nor a non-SHA commit.
func ReadCompositions(runDir string) ([]ComposedTree, error) {
	root, err := os.OpenRoot(runDir)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, nil
		}
		return nil, err
	}
	defer root.Close()
	// The sidecar must be a regular file: os.OpenRoot refuses a link that
	// leaves runDir, and Lstat refuses one that stays inside it.
	fi, err := root.Lstat("compositions.json")
	if err != nil {
		if os.IsNotExist(err) {
			return nil, nil
		}
		return nil, err
	}
	if fi.Mode()&os.ModeSymlink != 0 || !fi.Mode().IsRegular() {
		return nil, fmt.Errorf("compositions.json is not a regular file (%s); refusing", fi.Mode())
	}
	data, err := root.ReadFile("compositions.json")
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
	for i, rec := range recs {
		switch {
		case !isSHA256Hex(rec.Key):
			return nil, fmt.Errorf("compositions.json record %d: key %q is not a 64-char lowercase hex digest", i, rec.Key)
		case !isPinnedSHA(rec.CommitOID):
			return nil, fmt.Errorf("compositions.json record %d: commit_oid %q is not a pinned 40-char commit", i, rec.CommitOID)
		case !isPinnedSHA(rec.TreeOID):
			return nil, fmt.Errorf("compositions.json record %d: tree_oid %q is not a pinned 40-char tree", i, rec.TreeOID)
		case rec.BaseSHA != "" && !isPinnedSHA(rec.BaseSHA):
			return nil, fmt.Errorf("compositions.json record %d: base_sha %q is not a pinned 40-char commit", i, rec.BaseSHA)
		}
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

// ComposedCommitMessage is the one deterministic commit message of a
// composition: it names the call-tree path AND the composition key, so a
// composed commit's OID is bound to the exact journal-derived source identity
// the key hashes (path, base_sha and the ordered (call_key, attempt, tree_oid)
// triples). The composer writes this message and every reader re-derives the
// commit from it, so swapping a record's CommitOID, TreeOID or packfile for
// another composition — even one sharing the same path and base — fails the
// deterministic-identity check instead of authorizing a commit this run never
// produced.
func ComposedCommitMessage(path, key string) string {
	return "drover: compose " + path + " " + key
}

// ComposeKey is the deterministic identity of one compose_tree() result: the
// hex sha256 over the canonical JSON of the call-tree path, the shared base
// commit and the ordered sources' (call_key, attempt, tree_oid) triples. It
// names the run's sidecar entry and its packfile, so a resume recomputes the
// same key without reading any worktree.
//
// Exported so cmd/drover can recompute a sidecar record's key from the record's
// own path, base and sources before trusting it: a hand-edited record whose
// fields disagree with the key it claims fails that check instead of
// authorizing a composed commit as a landing base.
func ComposeKey(path, baseSHA string, sources []ComposeSource) string {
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
