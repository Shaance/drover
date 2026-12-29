// Package workflows embeds the built-in workflow scripts so drover runs them
// by bare name with no script file on disk.
package workflows

import (
	"embed"
	"sort"
	"strings"
)

// Builtin holds every built-in workflow script.
//
//go:embed *.star
var Builtin embed.FS

// Lib holds the shared library modules loaded via load("@drover/lib", ...).
// It is a SEPARATE embed FS so BuiltinNames() and `drover workflows` never
// list "lib" as a runnable workflow.
//
//go:embed lib/*.star
var Lib embed.FS

// BuiltinSource returns the source of the built-in workflow name (a bare name
// without .star), its file name, and whether that built-in exists.
func BuiltinSource(name string) (src []byte, filename string, ok bool) {
	filename = name + ".star"
	src, err := Builtin.ReadFile(filename)
	if err != nil {
		return nil, "", false
	}
	return src, filename, true
}

// BuiltinNames returns the sorted bare names of every embedded workflow.
// The shared library directory (lib/) is deliberately excluded: it is
// loadable via load("@drover/lib", ...) but never runnable as a workflow.
func BuiltinNames() []string {
	entries, err := Builtin.ReadDir(".")
	if err != nil {
		return nil
	}
	var names []string
	for _, e := range entries {
		if e.IsDir() {
			continue
		}
		if n := e.Name(); strings.HasSuffix(n, ".star") {
			names = append(names, strings.TrimSuffix(n, ".star"))
		}
	}
	sort.Strings(names)
	return names
}

// ModuleSource returns the source of a load("@drover/<name>") module.
// "lib", "council", "wave", "debate" and "race" serve the pure library
// modules from Lib (workflows/lib/*.star) — never the runnable entrypoints,
// which reference args and main() and would fail inside a module. The
// remaining built-in names (ab_eval, panel, ship, swarm) serve from Builtin.
// It returns the source bytes, the canonical module ID ("@drover/<name>"),
// and whether the module exists. Repo and user workflow overrides can NEVER
// hijack a @drover/ specifier: this lookup reads only the embedded
// filesystems.
func ModuleSource(name string) (src []byte, moduleID string, ok bool) {
	moduleID = "@drover/" + name
	if name == "lib" || name == "council" || name == "wave" || name == "debate" || name == "race" {
		src, err := Lib.ReadFile("lib/" + name + ".star")
		if err != nil {
			return nil, "", false
		}
		return src, moduleID, true
	}
	src, _, ok = BuiltinSource(name)
	if !ok {
		return nil, "", false
	}
	return src, moduleID, true
}
