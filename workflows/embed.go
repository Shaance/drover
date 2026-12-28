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
func BuiltinNames() []string {
	entries, err := Builtin.ReadDir(".")
	if err != nil {
		return nil
	}
	var names []string
	for _, e := range entries {
		if n := e.Name(); strings.HasSuffix(n, ".star") {
			names = append(names, strings.TrimSuffix(n, ".star"))
		}
	}
	sort.Strings(names)
	return names
}
