package main

import (
	"encoding/json"
	"fmt"
	"io"
	"strings"

	"github.com/Shaance/drover/internal/routes"
)

// routesRow is one line of `drover routes`: the alias, its resolved target,
// the layer's effort rule, the fallback chain, and the source layer.
type routesRow struct {
	Model    string   `json:"model"`
	Target   string   `json:"target"`
	Efforts  string   `json:"efforts,omitempty"`
	Fallback []string `json:"fallback,omitempty"`
	Source   string   `json:"source"`
}

// cmdRoutes implements `drover routes [--route ...] [--json]`. It loads the
// routing table strictly offline (no gateway HTTP) and prints the resolved
// table: MODEL, TARGET, EFFORTS, FALLBACK, SOURCE.
func cmdRoutes(args []string, stdout, stderr io.Writer) int {
	var cli routesCLI
	if code := parseCommandArgs("routes", args, &cli, stdout, stderr); code >= 0 {
		return code
	}
	src, err := routeSources(cli.Route)
	if err != nil {
		return fail(stderr, 2, "%v", err)
	}
	table, err := routes.Load(src)
	if err != nil {
		return fail(stderr, exitCode(err), "%v", err)
	}
	rows := buildRoutesRows(table)
	if cli.JSON {
		out, _ := json.Marshal(rows)
		fmt.Fprintln(stdout, string(out))
		return 0
	}
	printRoutesTable(stdout, rows)
	return 0
}

// buildRoutesRows projects the merged table into display rows.
func buildRoutesRows(table *routes.Table) []routesRow {
	entries := table.Rows()
	rows := make([]routesRow, 0, len(entries))
	for _, e := range entries {
		target := e.Executor + ":" + e.Model
		if e.Profile != "" {
			target += " (profile " + e.Profile + ")"
		}
		if e.Effort != "" {
			target += "@" + e.Effort
		}
		rows = append(rows, routesRow{
			Model: e.Alias, Target: target, Efforts: e.Efforts,
			Fallback: e.Fallback, Source: e.Source,
		})
	}
	return rows
}

// printRoutesTable prints the aligned MODEL/TARGET/EFFORTS/FALLBACK/SOURCE
// table for the TTY view.
func printRoutesTable(w io.Writer, rows []routesRow) {
	if len(rows) == 0 {
		fmt.Fprintln(w, "no configured models (add [models.<name>] or a presets.json)")
		return
	}
	modelW, targetW, effortsW, fbW, sourceW := len("MODEL"), len("TARGET"), len("EFFORTS"), len("FALLBACK"), len("SOURCE")
	fbs := make([]string, len(rows))
	for i, r := range rows {
		if len(r.Model) > modelW {
			modelW = len(r.Model)
		}
		if len(r.Target) > targetW {
			targetW = len(r.Target)
		}
		if len(r.Efforts) > effortsW {
			effortsW = len(r.Efforts)
		}
		fbs[i] = strings.Join(r.Fallback, ",")
		if len(fbs[i]) > fbW {
			fbW = len(fbs[i])
		}
		if len(r.Source) > sourceW {
			sourceW = len(r.Source)
		}
	}
	fmt.Fprintf(w, "%-*s  %-*s  %-*s  %-*s  %-*s\n", modelW, "MODEL", targetW, "TARGET", effortsW, "EFFORTS", fbW, "FALLBACK", sourceW, "SOURCE")
	for i, r := range rows {
		efforts := r.Efforts
		if efforts == "" {
			efforts = "-"
		}
		fb := fbs[i]
		if fb == "" {
			fb = "-"
		}
		fmt.Fprintf(w, "%-*s  %-*s  %-*s  %-*s  %-*s\n",
			modelW, r.Model, targetW, r.Target, effortsW, efforts, fbW, fb, sourceW, r.Source)
	}
}
