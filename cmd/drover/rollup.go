package main

import (
	"fmt"
	"slices"
	"time"

	"github.com/Shaance/drover/internal/engine"
	"github.com/Shaance/drover/internal/routes"
)

func (s *snapshot) countAndGroup() {
	phases := map[string]*phaseView{}
	var order []string
	for _, c := range s.Calls {
		if c.Superseded {
			continue
		}
		switch c.State {
		case stQueued:
			s.Counts.Queued++
		case stRunning:
			s.Counts.Running++
		case stCorrecting:
			s.Counts.Correcting++
		case stOK:
			s.Counts.OK++
		case stSchemaNull:
			s.Counts.SchemaNull++
		case stFailed:
			s.Counts.Failed++
		case stVerifyFailed:
			s.Counts.VerifyFailed++
		case stUnresolved:
			s.Counts.Unresolved++
		}
		name := c.Phase
		if name == "" {
			name = "(default)"
		}
		p, ok := phases[name]
		if !ok {
			p = &phaseView{Name: name}
			phases[name] = p
			order = append(order, name)
		}
		p.Seen++
		switch c.State {
		case stOK, stSchemaNull:
			p.Done++
		case stFailed, stVerifyFailed, stUnresolved:
			p.Failed++
		case stQueued:
			p.Queued++
		case stRunning, stCorrecting:
		}
	}
	s.SlotsUsed = s.Counts.Running + s.Counts.Correcting
	// Phase order: first activity first. Wall time and completeness need the
	// phase's calls, so walk them once more.
	byPhase := map[string][]*callView{}
	for _, c := range s.Calls {
		if c.Superseded {
			continue
		}
		name := c.Phase
		if name == "" {
			name = "(default)"
		}
		byPhase[name] = append(byPhase[name], c)
	}
	slices.SortStableFunc(order, func(a, b string) int {
		return firstActivity(byPhase[a]).Compare(firstActivity(byPhase[b]))
	})
	for _, name := range order {
		p := phases[name]
		calls := byPhase[name]
		// A phase is complete when every call settled ok or null after
		// retry: no failed, unresolved, open or queued call inside it.
		p.Complete = phaseComplete(calls)
		var minStart, maxEnd time.Time
		for _, c := range calls {
			start := c.startedAt
			if !start.IsZero() && (minStart.IsZero() || start.Before(minStart)) {
				minStart = start
			}
			// Only a call whose own attempt settled contributes its settle:
			// a key's Settled keeps a prior attempt's settle while a newer
			// attempt is open (the stall clock needs it), and that prior
			// settle must never enter the phase wall time.
			if c.State.isSettled() && !c.settled.IsZero() && c.settled.After(maxEnd) {
				maxEnd = c.settled
			}
		}
		if !minStart.IsZero() && !maxEnd.IsZero() {
			p.WallS = round1(maxEnd.Sub(minStart).Seconds())
		}
		s.Phases = append(s.Phases, p)
	}
}

func phaseComplete(calls []*callView) bool {
	if len(calls) == 0 {
		return false
	}
	for _, c := range calls {
		if !c.State.isSuccess() {
			return false
		}
	}
	return true
}

// projectPlan computes the display status of each planned stage from the
// run's calls and the latest phase() title. The rules, in priority order:
//   - failed: any call in the stage settled failed, verify_failed or
//     unresolved (never marked done, per the fail-closed rule);
//   - done: at least one call and every call settled ok or schema_null;
//   - active: the stage is the latest phase() title while the run is still
//     running, or has open/queued calls;
//   - skipped: optional stages only, when a later planned stage has started
//     or the run finished ok (never on interrupted/error);
//   - pending: everything else.
//
// Stages not named in plan() are ignored here; they render through the
// existing phase tree, so scripts without plan() are unaffected.
func (s *snapshot) projectPlan() {
	if len(s.rawPlan) == 0 {
		return
	}
	// Group headline (non-superseded) calls by phase name.
	byPhase := map[string][]*callView{}
	for _, c := range s.Calls {
		if c.Superseded {
			continue
		}
		name := c.Phase
		if name == "" {
			name = "(default)"
		}
		byPhase[name] = append(byPhase[name], c)
	}
	// phaseStarted reports whether any call has been seen in the named phase.
	phaseStarted := func(name string) bool { return len(byPhase[name]) > 0 }
	// laterStarted reports whether any planned stage after index i has
	// started (has calls, or is the current phase while the run is live:
	// latestPhase is only meaningful on a running run, never on a finished
	// one whose last phase title must not resurrect a zero-call stage).
	laterStarted := func(i int) bool {
		for j := i + 1; j < len(s.rawPlan); j++ {
			if phaseStarted(s.rawPlan[j].Name) {
				return true
			}
			if s.Status == "running" && s.rawPlan[j].Name == s.latestPhase {
				return true
			}
		}
		return false
	}
	runOK := s.hasMeta && s.Status == "ok"
	for i, ps := range s.rawPlan {
		stage := planStage{Name: ps.Name, Optional: ps.Optional}
		calls := byPhase[ps.Name]
		stage.Seen = len(calls)
		var minStart, maxEnd time.Time
		hasBad, hasOpen, allSuccess := false, false, len(calls) > 0
		for _, c := range calls {
			switch {
			case c.State == stFailed || c.State == stVerifyFailed || c.State == stUnresolved:
				hasBad = true
				allSuccess = false
			case c.State.isOpen():
				hasOpen = true
				allSuccess = false
			case !c.State.isSuccess():
				allSuccess = false
			default:
				stage.Done++
			}
			start := c.startedAt
			if !start.IsZero() && (minStart.IsZero() || start.Before(minStart)) {
				minStart = start
			}
			if c.State.isSettled() && !c.settled.IsZero() && c.settled.After(maxEnd) {
				maxEnd = c.settled
			}
		}
		if !minStart.IsZero() && !maxEnd.IsZero() {
			stage.WallS = round1(maxEnd.Sub(minStart).Seconds())
		}
		switch {
		case hasBad:
			stage.Status = planFailed
		case allSuccess:
			stage.Status = planDone
		case hasOpen || (s.Status == "running" && ps.Name == s.latestPhase):
			stage.Status = planActive
		case ps.Optional && (laterStarted(i) || runOK):
			stage.Status = planSkipped
		default:
			stage.Status = planPending
		}
		s.Plan = append(s.Plan, stage)
	}
}

func firstActivity(calls []*callView) time.Time {
	var t time.Time
	for _, c := range calls {
		start := c.startedAt
		if !start.IsZero() && (t.IsZero() || start.Before(t)) {
			t = start
		}
	}
	return t
}

// computeStall keeps the run-level stall clock exactly as status has always
// computed it: from the latest settle of any key (or the earliest open
// dispatch when nothing ever settled), never from a fresh dispatch.
func (s *snapshot) computeStall(states []engine.CallState, now time.Time) {
	var earliestOpen time.Time
	for _, cs := range states {
		if !cs.Settled.IsZero() && cs.Settled.After(s.lastSettle) {
			s.lastSettle = cs.Settled
		}
		if cs.Status == "" && (earliestOpen.IsZero() || cs.Dispatched.Before(earliestOpen)) {
			earliestOpen = cs.Dispatched
		}
	}
	s.stallFrom = s.lastSettle
	if s.stallFrom.IsZero() {
		s.stallFrom = earliestOpen
	}
	s.Stalled = s.Alive && !s.stallFrom.IsZero() && now.Sub(s.stallFrom) > stallAfter
	if s.Stalled {
		s.StallAgeS = round1(now.Sub(s.stallFrom).Seconds())
	}
}

// runElapsed is the run's duration: live runs count to now; a finished run
// (meta present with a recorded final status) freezes at the run's last
// settle, falling back to the start time when nothing ever settled, so a
// finished run's elapsed_s stops growing.
func (s *snapshot) runElapsed(now time.Time) float64 {
	start := s.started
	if start.IsZero() {
		start = s.firstDispatch()
	}
	if start.IsZero() {
		return 0
	}
	end := now
	if s.hasMeta && (s.Status == "ok" || s.Status == "error" || s.Status == "interrupted") {
		end = s.lastSettle
		if end.IsZero() {
			end = start
		}
	}
	return round1(end.Sub(start).Seconds())
}

func (s *snapshot) firstDispatch() time.Time {
	var t time.Time
	for _, c := range s.Calls {
		if c.State != stQueued && !c.startedAt.IsZero() && (t.IsZero() || c.startedAt.Before(t)) {
			t = c.startedAt
		}
	}
	return t
}

// refresh recomputes the time-derived fields from the stored timestamps, so
// the watch loop can tick elapsed every second without re-reading disk.
// Stalled flips in both directions as now crosses stallAfter.
func (s *snapshot) refresh(now time.Time) {
	s.ElapsedS = s.runElapsed(now)
	for _, c := range s.Calls {
		c.ElapsedS = callElapsed(c, now)
		if !c.activityAt.IsZero() {
			q := round1(now.Sub(c.activityAt).Seconds())
			c.QuietS = &q
		}
	}
	s.Stalled = s.Alive && !s.stallFrom.IsZero() && now.Sub(s.stallFrom) > stallAfter
	if s.Stalled {
		s.StallAgeS = round1(now.Sub(s.stallFrom).Seconds())
	} else {
		s.StallAgeS = 0
	}
}

// runAction is the single typed classification of what a run needs next.
// recommend (--json polling agents) and footerLines (human text) both render
// from it, so the two surfaces cannot drift.
type runAction int

const (
	actNone runAction = iota
	actCheckUnresolved
	actResumeOrphaned
	actInspectDebris
	actResumeInterrupted
	actInspectVerify
	actInspectVerifyAndResume
	actResumeFailed
	actWaitIdle
	actWait
	actCompletedOK
	actCheckError
)

// action classifies the run; first match wins. open counts running,
// correcting and queued calls.
func (s *snapshot) action() runAction {
	open := s.Counts.Running + s.Counts.Correcting + s.Counts.Queued
	switch {
	case s.Counts.Unresolved > 0:
		return actCheckUnresolved
	case s.isOrphaned():
		return actResumeOrphaned
	case !s.hasMeta && s.Status == "unknown" && (open > 0 || s.Counts.Failed > 0 || s.Counts.VerifyFailed > 0):
		// Crash debris without meta.json: resume refuses at readMeta, so
		// never recommend it here.
		return actInspectDebris
	case s.Status == "interrupted":
		return actResumeInterrupted
	case s.Counts.VerifyFailed > 0 && s.Status != "running":
		if s.Counts.Failed > 0 {
			return actInspectVerifyAndResume
		}
		return actInspectVerify
	case s.Counts.Failed > 0 && s.Status != "running":
		return actResumeFailed
	case s.Alive && s.Status == "running" && open == 0:
		return actWaitIdle
	case s.Alive && open > 0:
		return actWait
	case s.Status == "ok":
		return actCompletedOK
	case s.Status == "error":
		return actCheckError
	default:
		return actNone
	}
}

// debrisCount is the number of journaled calls needing attention in crash
// debris without meta.json: open plus failed plus verify-failed.
func (s *snapshot) debrisCount() int {
	return s.Counts.Running + s.Counts.Correcting + s.Counts.Queued +
		s.Counts.Failed + s.Counts.VerifyFailed
}

// recommend is the self-describing recommended_action for polling agents: a
// concrete plain-English next step with its command.
func (s *snapshot) recommend() string {
	open := s.Counts.Running + s.Counts.Correcting + s.Counts.Queued
	switch s.action() {
	case actCheckUnresolved:
		ref := s.firstUnresolvedRef()
		return fmt.Sprintf("check interrupted launch: herder status %s; unresolved calls are not auto-retried on resume (inspect and start a new run or reroute) (%d call(s) need check)", ref, s.Counts.Unresolved)
	case actResumeOrphaned:
		return fmt.Sprintf("run: drover resume %s (drover exited; %d call(s) open)", s.RunID, open)
	case actInspectDebris:
		return fmt.Sprintf("inspect crash debris: no meta.json; %d call(s) open or failed in the journal (drover resume needs meta.json)", s.debrisCount())
	case actResumeInterrupted:
		line := fmt.Sprintf("run: drover resume %s (interrupted; %d call(s) open", s.RunID, open)
		if s.Counts.Failed > 0 {
			line += fmt.Sprintf(", %d failed", s.Counts.Failed)
		}
		if s.Counts.VerifyFailed > 0 {
			line += fmt.Sprintf(", %d verify failed (terminal)", s.Counts.VerifyFailed)
		}
		return line + ")"
	case actInspectVerify:
		return fmt.Sprintf("inspect failed verification worktree(s) (terminal; not retried on resume): drover status %s (%d call(s) verify failed)", s.RunID, s.Counts.VerifyFailed)
	case actInspectVerifyAndResume:
		return fmt.Sprintf("inspect failed verification worktree(s) (terminal; not retried on resume): drover status %s (%d call(s) verify failed); run: drover resume %s retries the %d failed call(s)", s.RunID, s.Counts.VerifyFailed, s.RunID, s.Counts.Failed)
	case actResumeFailed:
		return fmt.Sprintf("run: drover resume %s (%d call(s) failed)", s.RunID, s.Counts.Failed)
	case actWaitIdle:
		return "wait (run is live; no calls open yet)"
	case actWait:
		if s.Counts.Queued > 0 {
			return fmt.Sprintf("wait (%d calls running, %d queued)", s.Counts.Running+s.Counts.Correcting, s.Counts.Queued)
		}
		return fmt.Sprintf("wait (%d calls running)", s.Counts.Running+s.Counts.Correcting)
	case actCompletedOK:
		return "none (completed ok)"
	case actCheckError:
		return fmt.Sprintf("check the run error; drover resume %s retries open calls", s.RunID)
	case actNone:
		return "none"
	default:
		return "none"
	}
}

func (s *snapshot) firstUnresolvedRef() string {
	for _, c := range s.Calls {
		if c.State == stUnresolved && !c.Superseded {
			if c.HerderRunID != "" {
				return c.HerderRunID
			}
			return c.reqID
		}
	}
	return "<run-ref>"
}

// routePairs returns the recorded routes snapshot as sorted name=executor:model
// pairs, the same pairs the routes: line has always printed. A corrupt
// snapshot is an error, not an empty list: status has always exited 1 on
// unreadable recorded routes, and silently dropping them would hide the
// corruption.
func routePairs(m *meta) ([]string, error) {
	if len(m.Routes) == 0 {
		return nil, nil
	}
	models, err := routes.ReadSnapshot(m.Routes)
	if err != nil {
		return nil, fmt.Errorf("meta.json routes: %w", err)
	}
	var pairs []string
	for name, e := range models {
		pair := name + "=" + e.Executor + ":" + e.Model
		if e.Effort != "" {
			pair += "@" + e.Effort
		}
		pairs = append(pairs, pair)
	}
	slices.Sort(pairs)
	return pairs, nil
}
