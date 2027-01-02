package main

import (
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/Shaance/drover/internal/engine"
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
	if len(s.Calls) == 0 && len(s.Plan) == 0 {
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
// header drops the "drover " prefix and strips .star from the workflow name;
// a run with a human title leads with it instead of the run ID:
// "<title> · <workflow> · <status> · <elapsed>". Slots show only while the
// run is running; the legacy format is preserved byte-identically for
// non-TTY and -v output.
func headerLine(s *snapshot, compact bool) string {
	if !s.hasMeta {
		if compact {
			return fmt.Sprintf("%s · no meta.json", s.RunID)
		}
		return fmt.Sprintf("drover %s · no meta.json", s.RunID)
	}
	var parts []string
	if compact {
		if title := titleLine(s.Title, 80); title != "" {
			parts = []string{title, workflowDisplayName(s.Script), s.Status, ageString(secs(s.ElapsedS))}
		} else {
			parts = []string{workflowDisplayName(s.Script), s.RunID, s.Status, ageString(secs(s.ElapsedS))}
		}
		if s.Status == "running" && s.Counts.Queued > 0 {
			parts = append(parts, fmt.Sprintf("%d running (%d queued)", s.Counts.Running+s.Counts.Correcting, s.Counts.Queued))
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

// renderPhaseHeader writes one runtime phase's header line and reports whether
// its rows are folded away in the live repaint, so the planned and unplanned
// phase loops fold alike.
func renderPhaseHeader(b *strings.Builder, p *phaseView, o renderOpts) bool {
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
	return o.Watch && !o.All && p.Complete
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
	if len(s.Plan) > 0 {
		renderPlanTree(b, s, byPhase, diags, o, now)
		return
	}
	for _, p := range s.Phases {
		if renderPhaseHeader(b, p, o) {
			continue // folded to its summary line in the live repaint
		}
		renderRows(b, byPhase[p.Name], diags, o, now)
	}
}

// planGlyphs maps each plan stage status to its width-1 status glyph.
var planGlyphs = map[planStageStatus]string{
	planDone:    "✓",
	planFailed:  "✗",
	planActive:  "●",
	planSkipped: "–",
	planPending: "○",
}

// renderPlanTree renders the upfront plan([...]) tree: each planned stage in
// declaration order with its status glyph, padded name, right-aligned counts
// or hint, and elapsed; call rows nest under their stage. Runtime phases not
// named in the plan append after the planned stages in their existing order,
// so scripts that mix planned and unplanned phases stay readable.
func renderPlanTree(b *strings.Builder, s *snapshot, byPhase map[string][]*callView, diags map[string][]*callView, o renderOpts, now time.Time) {
	planned := map[string]bool{}
	for _, ps := range s.Plan {
		planned[ps.Name] = true
	}
	// Stage name column width: the widest planned stage name, so headers
	// align. Unplanned phase headers keep their legacy format.
	nameWidth := 0
	for _, ps := range s.Plan {
		if w := cellWidth(ps.Name); w > nameWidth {
			nameWidth = w
		}
	}
	// Stage hint column: counts for stages with calls, a word hint for the
	// rest (skipped optional stages say so explicitly). Hints pad to the
	// widest one so the elapsed column stays aligned across mixed count
	// widths like 1/1 vs 19/32.
	hints := make([]string, len(s.Plan))
	hintWidth := 0
	for i, ps := range s.Plan {
		switch ps.Status {
		case planDone, planActive, planFailed:
			hints[i] = fmt.Sprintf("%d/%d", ps.Done, ps.Seen)
		case planPending:
			if ps.Optional {
				hints[i] = "(if needed)"
			} else {
				hints[i] = "(pending)"
			}
		case planSkipped:
			hints[i] = "(skipped)"
		}
		if w := cellWidth(hints[i]); w > hintWidth {
			hintWidth = w
		}
	}
	for i, ps := range s.Plan {
		glyph := planGlyphs[ps.Status]
		hint := hints[i]
		elapsed := ""
		if ps.WallS > 0 {
			elapsed = ageString(secs(ps.WallS))
		}
		if o.Compact {
			line := fmt.Sprintf("%s %s", glyph, padRight(ps.Name, nameWidth))
			if elapsed != "" {
				line += "  " + padRight(hint, hintWidth) + "  " + elapsed
			} else {
				line += "  " + hint
			}
			b.WriteString(line + "\n")
		} else {
			line := fmt.Sprintf("%s %s  %s", glyph, ps.Name, hint)
			if elapsed != "" {
				line += " · " + elapsed
			}
			b.WriteString(line + "\n")
		}
		if o.Watch && !o.All && ps.Status == planDone {
			continue // folded to its summary line in the live repaint
		}
		renderRows(b, byPhase[ps.Name], diags, o, now)
	}
	// Unplanned phases (runtime phase() names not in the plan) append in
	// their existing order, keeping the legacy header format.
	for _, p := range s.Phases {
		if planned[p.Name] {
			continue
		}
		if renderPhaseHeader(b, p, o) {
			continue
		}
		renderRows(b, byPhase[p.Name], diags, o, now)
	}
}

// cellWidth returns the number of terminal cells a string occupies. ASCII
// and the status glyphs are width 1; East Asian wide characters are width 2.
func cellWidth(s string) int {
	w := 0
	for _, r := range s {
		switch {
		case r < 0x80:
			w++
		case r >= 0x1100 && (r <= 0x115F || r == 0x2329 || r == 0x232A ||
			(r >= 0x2E80 && r <= 0xA4CF && r != 0x303F) ||
			(r >= 0xAC00 && r <= 0xD7A3) ||
			(r >= 0xF900 && r <= 0xFAFF) ||
			(r >= 0xFE30 && r <= 0xFE6F) ||
			(r >= 0xFF00 && r <= 0xFF60) ||
			(r >= 0xFFE0 && r <= 0xFFE6) ||
			(r >= 0x20000 && r <= 0x3FFFD)):
			w += 2
		default:
			w++
		}
	}
	return w
}

// ellipsize shortens s to at most width display cells, ending with an
// ellipsis, so an over-long label cannot push the state column out of
// alignment.
func ellipsize(s string, width int) string {
	if width < 1 || cellWidth(s) <= width {
		return s
	}
	var b strings.Builder
	w := 0
	for _, r := range s {
		cw := cellWidth(string(r))
		if w+cw > width-1 {
			break
		}
		b.WriteRune(r)
		w += cw
	}
	return b.String() + "…"
}

// padRight pads s with spaces to the given display cell width.
func padRight(s string, width int) string {
	w := cellWidth(s)
	if w >= width {
		return s
	}
	return s + strings.Repeat(" ", width-w)
}

// maxRowsPerPhase caps a phase's rows in the live repaint; urgent rows
// (rank < 4) always show, the rest collapse into one summary line.
const maxRowsPerPhase = 12

// sanitizeCallLabel neutralizes a call label for display: the label is
// script- and journal-controlled text, so it is flattened to one line, with
// no escape sequence, control byte or newline reaching the terminal, and
// capped so it cannot blow out a row. Every label-rendering path (the row
// gloss, the compact name, the compact duplicate map, the queued row) goes
// through it, so no path can emit the raw label.
func sanitizeCallLabel(s string) string {
	return oneLine(stripTerminalEscapes(strings.Join(strings.Fields(s), " ")), 80)
}

// compactDisplayName returns the leading name of a compact call row: the
// label, or the path when the label is empty, with the path appended in
// parentheses when two calls in the phase share a label. The path is
// tail-truncated to 48 runes so a long path cannot blow out the column.
func compactDisplayName(c *callView, dup bool) string {
	name := sanitizeCallLabel(c.Label)
	if name == "" {
		return c.Path
	}
	if dup {
		p := c.Path
		if r := []rune(p); len(r) > 48 {
			p = "…" + string(r[len(r)-47:])
		}
		name += " (" + p + ")"
	}
	return name
}

func renderRows(b *strings.Builder, calls []*callView, diags map[string][]*callView, o renderOpts, now time.Time) {
	sortCalls(calls)
	dup := dupCallLabels(calls, o)
	row := rowRenderer(calls, o, now, dup)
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

// sortCalls orders one phase's rows worst-news-first, then by start time for
// two open attempts, then by path so the order is deterministic.
func sortCalls(calls []*callView) {
	slices.SortStableFunc(calls, func(a, b *callView) int {
		if ra, rb := a.State.rank(), b.State.rank(); ra != rb {
			return ra - rb
		}
		if a.State == stRunning && b.State == stRunning {
			return a.startedAt.Compare(b.startedAt)
		}
		return strings.Compare(a.Path, b.Path)
	})
}

// dupCallLabels marks the sanitized labels two or more calls in the phase
// share, so compact rows can append the path and disambiguate them. Empty
// outside the compact layout.
func dupCallLabels(calls []*callView, o renderOpts) map[string]bool {
	dup := map[string]bool{}
	if !o.Compact {
		return dup
	}
	seen := map[string]int{}
	for _, c := range calls {
		if lbl := sanitizeCallLabel(c.Label); lbl != "" {
			seen[lbl]++
		}
	}
	for l, n := range seen {
		dup[l] = n > 1
	}
	return dup
}

// rowRenderer binds the compact column widths and the duplicate-label set once
// for a phase, returning the one-call row renderer both layouts share. Column
// widths: the label column caps at 32 cells, the state column fits the widest
// state label in the phase, and the elapsed column right-aligns to the widest
// elapsed text.
func rowRenderer(calls []*callView, o renderOpts, now time.Time, dup map[string]bool) func(*callView) string {
	labelWidth, stateWidth, elapsedWidth := 0, 0, 0
	if o.Compact {
		for _, c := range calls {
			if w := cellWidth(compactDisplayName(c, dup[sanitizeCallLabel(c.Label)])); w > labelWidth {
				labelWidth = w
			}
			if w := cellWidth(c.State.label()); w > stateWidth {
				stateWidth = w
			}
			if w := cellWidth(ageString(secs(c.ElapsedS))); w > elapsedWidth {
				elapsedWidth = w
			}
		}
		if labelWidth > 32 {
			labelWidth = 32
		}
	}
	return func(c *callView) string {
		if o.Compact {
			return "  " + renderCallCompact(c, now, dup[sanitizeCallLabel(c.Label)], labelWidth, stateWidth, elapsedWidth)
		}
		return renderCall(c, now)
	}
}

// callLabelGloss renders the call's human label as an additive row suffix,
// " · <label>", when the label identifies the call beyond its path. Empty for
// a label-less call or a label that just repeats the path, so those rows keep
// their legacy bytes; the legacy row text always stays an exact prefix. The
// label is script- and journal-controlled text, so it is neutralized and
// flattened to one capped line first: an escape sequence, control byte or
// newline in a label can neither reach the terminal nor split the row.
func callLabelGloss(c *callView) string {
	label := sanitizeCallLabel(c.Label)
	if label == "" || label == c.Path {
		return ""
	}
	return " · " + label
}

// failingCheckExcerpt returns the bounded excerpt lines of the first failing
// verify check carrying non-empty Output, for rendering under a stVerifyFailed
// row: the last few non-empty lines of the check's captured output, each
// flattened and capped. Every line is neutralized through stripTerminalEscapes
// first — check output is subprocess-controlled text, so no ANSI escape
// sequence or control byte it carries may reach the terminal. Returns nil when
// no check failed with output, so rows without a populated CheckResult.Output
// keep their exact legacy bytes.
func failingCheckExcerpt(c *callView) []string {
	if c.Verify == nil {
		return nil
	}
	for _, ch := range c.Verify.Checks {
		if ch.Passed || ch.Output == "" {
			continue
		}
		var lines []string
		for _, ln := range strings.Split(ch.Output, "\n") {
			ln = stripTerminalEscapes(ln)
			ln = strings.TrimRight(ln, " \t\r")
			if ln != "" {
				lines = append(lines, ln)
			}
		}
		const maxExcerptLines = 3
		if len(lines) > maxExcerptLines {
			lines = lines[len(lines)-maxExcerptLines:]
		}
		for i, ln := range lines {
			lines[i] = oneLine(ln, 120)
		}
		return lines
	}
	return nil
}

// renderCall renders one call row. The journaled rows keep the exact text
// status has always printed (path, attempt, herder run ref, request ID,
// superseded diagnostics); the gloss after it is the plain-English state and
// live activity. schema_null renders as "null after retry" for humans; the
// canonical enum stays in --json. A stVerifyFailed row whose verify receipt
// carries a failed check with captured output appends a bounded excerpt of
// that output on indented lines underneath the row.
func renderCall(c *callView, now time.Time) string {
	switch {
	case c.Superseded && c.State == stUnresolved:
		return fmt.Sprintf("%s: unresolved (attempt %d, request ID %s, superseded by attempt %d)",
			c.Path, c.Attempt, c.reqID, c.supersededBy)
	case c.Superseded:
		return fmt.Sprintf("%s: open attempt %d (request ID %s, superseded by attempt %d)",
			c.Path, c.Attempt, c.reqID, c.supersededBy)
	case c.State == stQueued:
		line := c.Path + ": queued"
		if lbl := sanitizeCallLabel(c.Label); lbl != "" {
			line += " · " + lbl
		}
		return line + " · waiting for a slot" + waitReasonGloss(c.WaitReason)
	case c.State == stUnresolved:
		return fmt.Sprintf("%s: unresolved (attempt %d, request ID %s) · needs check (interrupted launch); not auto-retried on resume",
			c.Path, c.Attempt, c.reqID)
	case c.State.isInFlight(): // running or correcting: an open attempt
		return renderCallOpen(c, now)
	case c.State.isSettled(): // ok, schema_null, failed or verify failed
		return renderCallSettled(c)
	}
	return "" // unreachable: every callState has an explicit case above
}

// renderCallSettled renders one settled row: the state's label, its optional
// worktree and error, then the shared spend and label glosses. A verify failure
// with captured check output appends its bounded excerpt underneath.
func renderCallSettled(c *callView) string {
	// Only a terminal verification failure is marked with ✗ in the leading
	// position; the row's own ": <label>" carries the rest.
	lead := ""
	if c.State == stVerifyFailed {
		lead = "✗ "
	}
	line := fmt.Sprintf("%s%s: %s (attempt %d, herder run %s) · %s",
		lead, c.Path, c.State.label(), c.Attempt, c.HerderRunID, ageString(secs(c.ElapsedS)))
	if c.State == stVerifyFailed && c.Worktree != "" {
		line += " · worktree " + c.Worktree
	}
	// A schema_null row carries the validation error that made it null, but
	// the legacy row format never printed it: only a failure row does.
	if c.Error != "" && (c.State == stFailed || c.State == stVerifyFailed) {
		line += " · " + oneLine(c.Error, 100)
	}
	line += callUsageGloss(c) + callLabelGloss(c)
	if c.State == stVerifyFailed {
		for _, ex := range failingCheckExcerpt(c) {
			line += "\n    " + ex
		}
	}
	return line
}

// renderCallOpen renders one in-flight row: dispatch age and request ID, what
// the executor is doing, its live activity, and its herder run.
func renderCallOpen(c *callView, now time.Time) string {
	line := fmt.Sprintf("%s: open attempt %d (dispatched %s ago, request ID %s)",
		c.Path, c.Attempt, ageString(now.Sub(c.startedAt)), c.reqID)
	if c.State == stCorrecting {
		if c.Kind == engine.CallKindDirect {
			line += " · correcting (repairing verification)"
		} else {
			line += " · correcting (schema fix)"
		}
	} else {
		line += " · running"
	}
	if act := activityGloss(c, now); act != "" {
		line += " · " + act
	}
	if c.HerderRunID != "" {
		line += " · herder run " + c.HerderRunID
	}
	return line + callLabelGloss(c)
}

// waitReasonGloss is the queued row's per-model slot wait suffix; an empty
// reason renders nothing, keeping the legacy queued line byte-identical.
func waitReasonGloss(reason string) string {
	switch reason {
	case "cooldown":
		return " (model 429 cooldown)"
	case "pace":
		return " (model launch stagger)"
	case "slots":
		return " (model slots full)"
	}
	return ""
}

// activityGloss is the live-activity column: the last event kind and its age,
// an explicit silence warning past 3m, and an honest label for executors that
// record no event stream. The compact view says the same thing without the
// event kind, so both read one owner and only the wording differs.
func activityGloss(c *callView, now time.Time) string {
	return activityText(c, now, func(age string) string { return "output " + age + " ago" }, true)
}

// compactActivityGloss is the compact TTY live-activity column: "active <age>
// ago" for a streaming call, the same silence warning and no-stream label.
func compactActivityGloss(c *callView, now time.Time) string {
	return activityText(c, now, func(age string) string { return "active " + age + " ago" }, false)
}

// activityText is the one owner of the live-activity column; withKind names the
// last event kind for the legacy column, the compact one only says it is active.
func activityText(c *callView, now time.Time, streamingTail func(age string) string, withKind bool) string {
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
	if withKind && c.LastActivity != "" {
		return c.LastActivity + " · " + ageString(age) + " ago"
	}
	return streamingTail(ageString(age))
}

// renderCallCompact renders one row of the compact TTY view: the label (or
// path) leads, a width-1 glyph carries the state, and the request ID is
// hidden on routine rows but always preserved on unresolved and superseded
// rows, which carry no herder run ID. The raw herder run ID is hidden on
// compact TTY (it stays in -v and non-TTY output); in-flight rows show
// "active <age> ago" as the plain-English live-activity gloss. Columns are
// padded to the phase's labelWidth, stateWidth and elapsedWidth so rows
// align cleanly.
func renderCallCompact(c *callView, now time.Time, dup bool, labelWidth, stateWidth, elapsedWidth int) string {
	name := compactDisplayName(c, dup)
	if cellWidth(name) > labelWidth {
		name = ellipsize(name, labelWidth)
	}
	g := c.State.glyph()
	if c.Superseded {
		return fmt.Sprintf("%s %s  superseded (attempt %d, by attempt %d) · request ID %s", g, name, c.Attempt, c.supersededBy, c.reqID)
	}
	if c.State == stUnresolved {
		return fmt.Sprintf("%s %s  %s · attempt %d · request ID %s", g, name, c.State.label(), c.Attempt, c.reqID)
	}
	elapsed := ageString(secs(c.ElapsedS))
	// Right-align the elapsed column.
	elapsedPad := ""
	if w := cellWidth(elapsed); w < elapsedWidth {
		elapsedPad = strings.Repeat(" ", elapsedWidth-w)
	}
	line := fmt.Sprintf("%s %s  %s  %s%s", g, padRight(name, labelWidth), padRight(c.State.label(), stateWidth), elapsedPad, elapsed)
	if c.State == stVerifyFailed && c.Worktree != "" {
		line += " · worktree " + oneLine(c.Worktree, 60)
	}
	if (c.State == stFailed || c.State == stVerifyFailed) && c.Error != "" {
		line += " · " + oneLine(c.Error, 60)
	}
	if c.State == stQueued {
		line += waitReasonGloss(c.WaitReason)
	}
	if c.State.isInFlight() {
		if act := compactActivityGloss(c, now); act != "" {
			line += " · " + act
		}
	}
	line += callUsageGloss(c)
	if c.State == stVerifyFailed {
		for _, ex := range failingCheckExcerpt(c) {
			line += "\n    " + ex
		}
	}
	return line
}
