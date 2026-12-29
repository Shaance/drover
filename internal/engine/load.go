package engine

import (
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"

	"go.starlark.net/syntax"
)

// ModuleLookup resolves a "@drover/<name>" load specifier to its source
// bytes and canonical module ID. It reads only embedded or otherwise pinned
// sources: repo and user workflow overrides can never hijack a @drover/
// specifier, because this lookup never consults the filesystem override
// directories.
type ModuleLookup func(name string) (src []byte, moduleID string, ok bool)

// ResolveModules pre-resolves the full transitive load graph of a script
// into a canonical map keyed by resolved module ID, before any execution.
//
// Two specifier forms are supported:
//
//   - "@drover/<name>": resolved strictly through lookup (embedded
//     built-ins and the shared library). The canonical ID is the specifier
//     itself, e.g. "@drover/lib".
//   - "./rel.star": resolved relative to the importing module's directory,
//     strictly contained within scriptRootDir via os.OpenRoot (no ".."
//     escape, no symlink escape, no absolute paths). The canonical ID is
//     the clean root-relative path with a "./" prefix, e.g.
//     "./helpers/a.star".
//
// Import cycles are detected via a 3-state memo table (loading/loaded)
// keyed by canonical ID. The returned map does not include the root script
// itself; it contains only modules reachable through load() statements.
//
// rootRelPath is the root script's path relative to scriptRootDir (e.g.
// "main.star"); when non-empty, its canonical module ID ("./"+rootRelPath)
// is marked as loading so a module that loads the root script back is
// refused as a cycle. Empty for embedded built-ins with no filesystem root.
func ResolveModules(scriptSrc []byte, scriptRootDir, rootRelPath string, lookup ModuleLookup) (map[string][]byte, error) {
	modules := make(map[string][]byte)
	state := make(map[string]int) // 0=unvisited, 1=loading, 2=loaded
	// The root script is the entry point, not a loadable module; mark its
	// sentinel ID as loading so a relative specifier that resolves back to
	// the root file is refused as a cycle rather than silently re-read.
	state[rootModuleID] = 1
	if rootRelPath != "" {
		state["./"+filepath.ToSlash(filepath.Clean(rootRelPath))] = 1
	}
	if err := resolveInto(scriptSrc, "", scriptRootDir, lookup, modules, state); err != nil {
		return nil, err
	}
	return modules, nil
}

// rootModuleID is the sentinel canonical ID of the root script (the entry
// point, never stored in the modules map). It is concrete and non-empty so
// the root thread's canonID is distinguishable from an unset thread local.
const rootModuleID = "@root"

// resolveInto parses src for load() statements and recursively resolves
// each specifier. dir is the importing module's root-relative directory
// ("" for the root script and for @drover/ modules, which resolve relative
// specifiers against the script root).
func resolveInto(src []byte, dir, rootDir string, lookup ModuleLookup, modules map[string][]byte, state map[string]int) error {
	specs, err := findLoadSpecs(src)
	if err != nil {
		return err
	}
	for _, spec := range specs {
		canonID, modSrc, modDir, err := resolveSpecifier(spec, dir, rootDir, lookup)
		if err != nil {
			return err
		}
		switch state[canonID] {
		case 1:
			return fmt.Errorf("load cycle detected: %s loads %s, which is already loading", dirDisplay(dir), canonID)
		case 2:
			continue
		}
		state[canonID] = 1
		if err := resolveInto(modSrc, modDir, rootDir, lookup, modules, state); err != nil {
			return err
		}
		state[canonID] = 2
		modules[canonID] = modSrc
	}
	return nil
}

// findLoadSpecs parses src and returns every load() statement's module
// specifier, in source order. Load statements are only legal at the top
// level (the resolver enforces this), so a plain Walk over the file
// statements suffices.
func findLoadSpecs(src []byte) ([]string, error) {
	f, err := syntax.Parse("", src, 0)
	if err != nil {
		return nil, err
	}
	var specs []string
	for _, stmt := range f.Stmts {
		if ld, ok := stmt.(*syntax.LoadStmt); ok {
			specs = append(specs, ld.ModuleName())
		}
	}
	return specs, nil
}

// resolveSpecifier resolves one load() specifier to its canonical module
// ID, source bytes, and root-relative directory for nested resolution.
func resolveSpecifier(spec, dir, rootDir string, lookup ModuleLookup) (canonID string, src []byte, modDir string, err error) {
	if strings.HasPrefix(spec, "@drover/") {
		name := strings.TrimPrefix(spec, "@drover/")
		if name == "" || strings.ContainsRune(name, '/') || strings.ContainsRune(name, '\\') {
			return "", nil, "", fmt.Errorf("load: invalid @drover/ module name %q", spec)
		}
		if lookup == nil {
			return "", nil, "", fmt.Errorf("load: %s requires a ModuleLookup on Config", spec)
		}
		src, canonID, ok := lookup(name)
		if !ok {
			return "", nil, "", fmt.Errorf("load: unknown @drover/ module %q", spec)
		}
		// @drover/ modules are embedded: relative loads from them resolve
		// against the script root.
		return canonID, src, "", nil
	}
	if strings.HasPrefix(spec, "./") {
		return resolveRelative(spec, dir, rootDir)
	}
	return "", nil, "", fmt.Errorf("load: unsupported specifier %q: want \"@drover/<name>\" or \"./relative.star\"", spec)
}

// resolveRelative resolves a "./rel.star" specifier against the importing
// module's root-relative directory, strictly contained within rootDir.
// The canonical ID is the clean root-relative path with a "./" prefix.
func resolveRelative(spec, dir, rootDir string) (canonID string, src []byte, modDir string, err error) {
	rel := strings.TrimPrefix(spec, "./")
	if rel == "" {
		return "", nil, "", fmt.Errorf("load: empty relative specifier %q", spec)
	}
	if strings.HasPrefix(rel, "/") || filepath.IsAbs(rel) {
		return "", nil, "", fmt.Errorf("load: absolute path %q is not allowed", spec)
	}
	// Join with the importer's directory and clean: ".." elements are
	// resolved lexically first so the containment check below sees the
	// true target.
	joined := filepath.Join(dir, rel)
	clean := filepath.Clean(joined)
	if clean == ".." || strings.HasPrefix(clean, "../") || filepath.IsAbs(clean) {
		return "", nil, "", fmt.Errorf("load: %q escapes the script root", spec)
	}
	// Read through os.OpenRoot so symlink escapes are refused too, not
	// just lexical ".." escapes.
	root, err := os.OpenRoot(rootDir)
	if err != nil {
		return "", nil, "", fmt.Errorf("load: opening script root %s: %w", rootDir, err)
	}
	defer root.Close()
	f, err := root.Open(clean)
	if err != nil {
		return "", nil, "", fmt.Errorf("load: reading %q: %w", spec, err)
	}
	data, err := io.ReadAll(f)
	f.Close()
	if err != nil {
		return "", nil, "", fmt.Errorf("load: reading %q: %w", spec, err)
	}
	canonID = "./" + filepath.ToSlash(clean)
	modDir = filepath.Dir(clean)
	if modDir == "." {
		modDir = ""
	}
	return canonID, data, modDir, nil
}

// dirDisplay renders a root-relative directory for error messages.
func dirDisplay(dir string) string {
	if dir == "" {
		return "the root script"
	}
	return "./" + filepath.ToSlash(dir)
}

// resolveLoadSpecifier maps a raw load() specifier to its canonical module
// ID at execution time, given the importing module's canonical ID. It
// mirrors the resolution ResolveModules performs, so the Thread.Load
// callback can find the pre-resolved source for any specifier a script
// writes. importerCanonID is the canonical ID of the module whose top-level
// code is executing ("" for the root script).
func resolveLoadSpecifier(spec, importerCanonID string) (string, error) {
	if strings.HasPrefix(spec, "@drover/") {
		name := strings.TrimPrefix(spec, "@drover/")
		if name == "" || strings.ContainsRune(name, '/') || strings.ContainsRune(name, '\\') {
			return "", fmt.Errorf("load: invalid @drover/ module name %q", spec)
		}
		return "@drover/" + name, nil
	}
	if strings.HasPrefix(spec, "./") {
		rel := strings.TrimPrefix(spec, "./")
		if rel == "" || strings.HasPrefix(rel, "/") || filepath.IsAbs(rel) {
			return "", fmt.Errorf("load: invalid relative specifier %q", spec)
		}
		// The importer's directory is the directory part of its canonical
		// ID: "./helpers/a.star" imports from "helpers".
		var dir string
		if strings.HasPrefix(importerCanonID, "./") {
			d := filepath.Dir(filepath.FromSlash(strings.TrimPrefix(importerCanonID, "./")))
			if d != "." {
				dir = d
			}
		}
		clean := filepath.Clean(filepath.Join(dir, rel))
		if clean == ".." || strings.HasPrefix(clean, "../") || filepath.IsAbs(clean) {
			return "", fmt.Errorf("load: %q escapes the script root", spec)
		}
		return "./" + filepath.ToSlash(clean), nil
	}
	return "", fmt.Errorf("load: unsupported specifier %q: want \"@drover/<name>\" or \"./relative.star\"", spec)
}
