package main

import (
	"fmt"
	"slices"
	"strings"
	"time"
)

type renderOpts struct {
	All      bool          // expand completed phases that Watch folds
	Watch    bool          // live repaint: fold completed phases, cap rows
	Run      bool          // the run/resume own stderr view (run footer)
	Compact  bool          // TTY human view: label-led rows, no routes wall
	Interval time.Duration // watch footer
	Width    int           // truncate lines to this many cells, 0 = unbounded
	InFlight []string      // run view: live herder run IDs for the footer
}

func secs(f float64) time.Duration { return time.Duration(f * float64(time.Second)) }

// workflowDisplayName strips the .star suffix for human display: the ls table
// and the compact status header show "ship", not "ship.star". The exact
// script filename is preserved in --json and legacy/non-TTY output.
func workflowDisplayName(script string) string {
	return strings.TrimSuffix(script, ".star")
}

// renderText renders one frame. Every line a test or a script ever parsed is
// preserved verbatim inside the new layout: the routes: line, the per-path
// headlines with their attempt/run-ref/request-ID text, the superseded
// diagnostics, the stalled: line and the no-calls line.
func renderText(s *snapshot, o renderOpts, now time.Time) string {
	var b strings.Builder
	b.WriteString(headerLine(s, o.Compact) + "\n")
	if !o.Compact && len(s.Routes) > 0 {
		b.WriteString("routes: " + strings.Join(s.Routes, " ") + "\n")
	}
	if len(s.Calls) == 0 {
		b.WriteString(s.RunID + ": no calls journaled\n")
	} else {
		renderPhases(&b, s, o, now)
	}
	if s.Stalled {
		fmt.Fprintf(&b, "stalled: run is live (lock held by pid %d) but no call has settled for %s\n",
			s.PID, ageString(now.Sub(s.stallFrom)))
	}
	for _, ln := range footerLines(s, o) {
		b.WriteString(ln + "\n")
	}
	out := b.String()
	if o.Width > 0 {
		out = truncateLines(out, o.Width)
	}
	return out
}

// headerLine is the one-line run summary; showing meta.status here is what
// fixes PD7 (status was recorded but never printed). In compact mode the
// header drops the "drover " prefix, strips .star from the workflow name, and
// shows slots only while the run is running; the legacy format is preserved
// byte-identically for non-TTY and -v output.
func headerLine(s *snapshot, compact bool) string {
	if !s.hasMeta {
		if compact {
			return fmt.Sprintf("%s · no meta.json", s.RunID)
		}
		return fmt.Sprintf("drover %s · no meta.json", s.RunID)
	}
	var parts []string
	if compact {
		parts = []string{workflowDisplayName(s.Script), s.RunID, s.Status, ageString(secs(s.ElapsedS))}
		if s.Status == "running" && s.SlotsCap > 0 {
			parts = append(parts, fmt.Sprintf("%d/%d slots", s.SlotsUsed, s.SlotsCap))
		}
	} else {
		parts = []string{"drover " + s.RunID, s.Script, s.Status, ageString(secs(s.ElapsedS))}
		if s.SlotsCap > 0 {
			parts = append(parts, fmt.Sprintf("%d/%d slots", s.SlotsUsed, s.SlotsCap))
		}
	}
	line := strings.Join(parts, " · ")
	if s.TotalTokens != nil || s.TotalCostUSD != nil {
		line += usageTotalsGloss(s)
	}
	if s.Counts.Failed > 0 {
		line += fmt.Sprintf(" · %d failed", s.Counts.Failed)
	}
	if s.Counts.VerifyFailed > 0 {
		line += fmt.Sprintf(" · %d verify failed", s.Counts.VerifyFailed)
	}
	if s.Counts.Unresolved > 0 {
		line += fmt.Sprintf(" · %d need check", s.Counts.Unresolved)
	}
	if s.isOrphaned() {
		line += fmt.Sprintf(" · orphaned (drover exited; run: drover resume %s)", s.RunID)
	}
	return line
}

// usageTotalsGloss renders the header's compact spend totals, e.g.
// " · 1.4M tok · $12.25"; + marks the dimension whose total is only a lower
// bound, tracked per dimension so an exact figure never carries one.
func usageTotalsGloss(s *snapshot) string {
	var parts []string
	if s.TotalTokens != nil {
		plus := ""
		if s.TokensPartial {
			plus = "+"
		}
		parts = append(parts, compactTokens(*s.TotalTokens)+plus+" tok")
	}
	if s.TotalCostUSD != nil {
		plus := ""
		if s.CostPartial {
			plus = "+"
		}
		parts = append(parts, fmt.Sprintf("$%.2f%s", *s.TotalCostUSD, plus))
	}
	return " · " + strings.Join(parts, " · ")
}

// compactTokens renders a token count compactly: 950, 1.5k, 12.5k, 1.4M.
func compactTokens(n int64) string {
	switch {
	case n >= 1_000_000:
		return fmt.Sprintf("%.1fM", float64(n)/1_000_000)
	case n >= 1_000:
		return fmt.Sprintf("%.1fk", float64(n)/1_000)
	default:
		return fmt.Sprintf("%d", n)
	}
}

// callUsageGloss renders one settled row's compact spend or unknown-usage
// note; empty when the settle carried no usage, keeping old rows identical.
func callUsageGloss(c *callView) string {
	var parts []string
	if c.Tokens != nil {
		parts = append(parts, compactTokens(*c.Tokens)+" tok")
	}
	if c.CostUSD != nil {
		parts = append(parts, fmt.Sprintf("$%.2f", *c.CostUSD))
	}
	if c.UsageUnknown != "" {
		parts = append(parts, "usage unknown: "+oneLine(c.UsageUnknown, 60))
	}
	if len(parts) == 0 {
		return ""
	}
	return " · " + strings.Join(parts, " · ")
}

func renderPhases(b *strings.Builder, s *snapshot, o renderOpts, now time.Time) {
	diags := map[string][]*callView{}
	byPhase := map[string][]*callView{}
	for _, c := range s.Calls {
		if c.Superseded {
			diags[c.Path] = append(diags[c.Path], c)
			continue
		}
		name := c.Phase
		if name == "" {
			name = "(default)"
		}
		byPhase[name] = append(byPhase[name], c)
	}
	for _, p := range s.Phases {
		if p.Complete {
			fmt.Fprintf(b, "✓ %s  %d/%d · %s\n", p.Name, p.Done, p.Seen, ageString(secs(p.WallS)))
		} else {
			line := fmt.Sprintf("▸ %s  %d/%d", p.Name, p.Done, p.Seen)
			if p.Failed > 0 {
				line += fmt.Sprintf(" · %d failed", p.Failed)
			}
			if p.Queued > 0 {
				line += fmt.Sprintf(" · %d queued", p.Queued)
			}
			b.WriteString(line + "\n")
		}
		if o.Watch && !o.All && p.Complete {
			continue // folded to its summary line in the live repaint
		}
		renderRows(b, s, byPhase[p.Name], diags, o, now)
	}
}

// maxRowsPerPhase caps a phase's rows in the live repaint; urgent rows
// (rank < 4) always show, the rest collapse into one summary line.
const maxRowsPerPhase = 12

func renderRows(b *strings.Builder, s *snapshot, calls []*callView, diags map[string][]*callView, o renderOpts, now time.Time) {
	slices.SortStableFunc(calls, func(a, b *callView) int {
		if ra, rb := a.State.rank(), b.State.rank(); ra != rb {
			return ra - rb
		}
		if a.State == stRunning && b.State == stRunning {
			return a.startedAt.Compare(b.startedAt)
		}
		return strings.Compare(a.Path, b.Path)
	})
	// Compact rows lead with the label; two non-superseded calls in one phase
	// sharing a label get their path appended so the collision is obvious.
	dup := map[string]bool{}
	if o.Compact {
		seen := map[string]int{}
		for _, c := range calls {
			if c.Label != "" {
				seen[c.Label]++
			}
		}
		for l, n := range seen {
			dup[l] = n > 1
		}
	}
	row := func(c *callView) string {
		if o.Compact {
			return "  " + renderCallCompact(c, now, dup[c.Label])
		}
		return renderCall(s, c, now)
	}
	emitted := 0
	var overflow []*callView
	for _, c := range calls {
		if o.Watch && emitted >= maxRowsPerPhase && c.State.rank() >= 4 {
			overflow = append(overflow, c)
			continue
		}
		b.WriteString(row(c) + "\n")
		emitted++
		for _, d := range diags[c.Path] {
			b.WriteString(row(d) + "\n")
			emitted++
		}
	}
	if len(overflow) > 0 {
		b.WriteString(summarizeOverflow(overflow) + "\n")
	}
}

// renderCall renders one call row. The journaled rows keep the exact text
// status has always printed (path, attempt, herder run ref, request ID,
// superseded diagnostics); the gloss after it is the plain-English state and
// live activity. schema_null renders as "null after retry" for humans; the
// canonical enum stays in --json.
func renderCall(s *snapshot, c *callView, now time.Time) string {
	switch {
	case c.Superseded && c.State == stUnresolved:
		return fmt.Sprintf("%s: unresolved (attempt %d, request ID %s, superseded by attempt %d)",
			c.Path, c.Attempt, c.reqID, c.supersededBy)
	case c.Superseded:
		return fmt.Sprintf("%s: open attempt %d (request ID %s, superseded by attempt %d)",
			c.Path, c.Attempt, c.reqID, c.supersededBy)
	case c.State == stQueued:
		line := c.Path + ": queued"
		if c.Label != "" {
			line += " · " + c.Label
		}
		return line + " · waiting for a slot"
	case c.State == stOK:
		return fmt.Sprintf("%s: ok (attempt %d, herder run %s) · %s",
			c.Path, c.Attempt, c.HerderRunID, ageString(secs(c.ElapsedS))) + callUsageGloss(c)
	case c.State == stSchemaNull:
		return fmt.Sprintf("%s: null after retry (attempt %d, herder run %s) · %s",
			c.Path, c.Attempt, c.HerderRunID, ageString(secs(c.ElapsedS))) + callUsageGloss(c)
	case c.State == stFailed:
		line := fmt.Sprintf("%s: failed (attempt %d, herder run %s) · %s",
			c.Path, c.Attempt, c.HerderRunID, ageString(secs(c.ElapsedS)))
		if c.Error != "" {
			line += " · " + oneLine(c.Error, 100)
		}
		return line + callUsageGloss(c)
	case c.State == stVerifyFailed:
		line := fmt.Sprintf("✗ %s: verify failed (terminal) (attempt %d, herder run %s) · %s",
			c.Path, c.Attempt, c.HerderRunID, ageString(secs(c.ElapsedS)))
		if c.Worktree != "" {
			line += " · worktree " + c.Worktree
		}
		if c.Error != "" {
			line += " · " + oneLine(c.Error, 100)
		}
		return line + callUsageGloss(c)
	case c.State == stUnresolved:
		return fmt.Sprintf("%s: unresolved (attempt %d, request ID %s) · needs check (interrupted launch); not auto-retried on resume",
			c.Path, c.Attempt, c.reqID)
	case c.State.isInFlight(): // running or correcting: an open attempt
		line := fmt.Sprintf("%s: open attempt %d (dispatched %s ago, request ID %s)",
			c.Path, c.Attempt, ageString(now.Sub(c.startedAt)), c.reqID)
		if c.State == stCorrecting {
			line += " · correcting (schema fix)"
		} else {
			line += " · running"
		}
		if act := activityGloss(c, now); act != "" {
			line += " · " + act
		}
		if c.HerderRunID != "" {
			line += " · herder run " + c.HerderRunID
		}
		return line
	}
	return "" // unreachable: every callState has an explicit case above
}

// activityGloss is the live-activity column: the last event kind and its age,
// an explicit silence warning past 3m, and an honest label for executors that
// record no event stream.
func activityGloss(c *callView, now time.Time) string {
	if c.noStream {
		return "live stream unavailable"
	}
	if c.HerderRunID == "" {
		return ""
	}
	if c.activityAt.IsZero() {
		return "no output yet"
	}
	age := now.Sub(c.activityAt)
	if age >= 3*time.Minute {
		return "no output for " + ageString(age)
	}
	if c.LastActivity != "" {
		return c.LastActivity + " · " + ageString(age) + " ago"
	}
	return "output " + ageString(age) + " ago"
}

// compactGlyphs maps each call state to its width-1 status glyph.
var compactGlyphs = map[callState]string{
	stRunning: "●", stCorrecting: "◐", stOK: "✓", stSchemaNull: "◌",
	stFailed: "✗", stVerifyFailed: "✗", stUnresolved: "!", stQueued: "…",
}

// renderCallCompact renders one row of the compact TTY view: the label (or
// path) leads, a width-1 glyph carries the state, and the request ID is
// hidden on routine rows but always preserved on unresolved and superseded
// rows, which carry no herder run ID. The raw herder run ID is hidden on
// compact TTY (it stays in -v and non-TTY output); in-flight rows show
// "active <age> ago" as the plain-English live-activity gloss.
func renderCallCompact(c *callView, now time.Time, dup bool) string {
	name := c.Label
	if name == "" {
		name = c.Path
	} else if dup {
		p := c.Path
		if r := []rune(p); len(r) > 48 {
			p = "…" + string(r[len(r)-47:])
		}
		name += " (" + p + ")"
	}
	g := compactGlyphs[c.State]
	if c.Superseded {
		return fmt.Sprintf("%s %s  superseded (attempt %d, by attempt %d) · request ID %s", g, name, c.Attempt, c.supersededBy, c.reqID)
	}
	if c.State == stUnresolved {
		return fmt.Sprintf("%s %s  %s · attempt %d · request ID %s", g, name, c.State.label(), c.Attempt, c.reqID)
	}
	line := fmt.Sprintf("%s %s  %s · %s", g, name, c.State.label(), ageString(secs(c.ElapsedS)))
	if c.State == stVerifyFailed && c.Worktree != "" {
		line += " · worktree " + oneLine(c.Worktree, 60)
	}
	if (c.State == stFailed || c.State == stVerifyFailed) && c.Error != "" {
		line += " · " + oneLine(c.Error, 60)
	}
	if c.State.isInFlight() {
		if act := compactActivityGloss(c, now); act != "" {
			line += " · " + act
		}
	}
	line += callUsageGloss(c)
	return line
}

// compactActivityGloss is the compact TTY live-activity column: plain-English
// "active <age> ago" for a streaming call, an explicit silence warning past
// 3m, and an honest label for executors that record no event stream.
func compactActivityGloss(c *callView, now time.Time) string {
	if c.noStream {
		return "live stream unavailable"
	}
	if c.HerderRunID == "" {
		return ""
	}
	if c.activityAt.IsZero() {
		return "no output yet"
	}
	age := now.Sub(c.activityAt)
	if age >= 3*time.Minute {
		return "no output for " + ageString(age)
	}
	return "active " + ageString(age) + " ago"
}
