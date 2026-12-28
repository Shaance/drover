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
		case stFailed, stVerifyFailed:
			p.Failed++
		case stQueued:
			p.Queued++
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
			start := c.dispatched
			if start.IsZero() {
				start = c.queuedAt
			}
			if !start.IsZero() && (minStart.IsZero() || start.Before(minStart)) {
				minStart = start
			}
			if !c.settled.IsZero() && c.settled.After(maxEnd) {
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
		switch c.State {
		case stOK, stSchemaNull:
		default:
			return false
		}
	}
	return true
}

func firstActivity(calls []*callView) time.Time {
	var t time.Time
	for _, c := range calls {
		start := c.dispatched
		if start.IsZero() {
			start = c.queuedAt
		}
		if !start.IsZero() && (t.IsZero() || start.Before(t)) {
			t = start
		}
	}
	return t
}

// computeStall keeps the run-level stall clock exactly as status has always
// computed it: from the latest settle of any key (or the earliest open
// dispatch when nothing ever settled), never from a fresh dispatch.
func (s *snapshot) computeStall(states []engine.CallState, held bool, pid int, now time.Time) {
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
	s.stallPID = pid
	s.Stalled = held && !s.stallFrom.IsZero() && now.Sub(s.stallFrom) > stallAfter
	if s.Stalled {
		s.StallAgeS = round1(now.Sub(s.stallFrom).Seconds())
	}
}

func (s *snapshot) runElapsed(now time.Time) float64 {
	start := s.started
	if start.IsZero() {
		start = s.firstDispatch()
	}
	if start.IsZero() {
		return 0
	}
	return round1(now.Sub(start).Seconds())
}

func (s *snapshot) firstDispatch() time.Time {
	var t time.Time
	for _, c := range s.Calls {
		if !c.dispatched.IsZero() && (t.IsZero() || c.dispatched.Before(t)) {
			t = c.dispatched
		}
	}
	return t
}

// refresh recomputes the time-derived fields from the stored timestamps, so
// the watch loop can tick elapsed every second without re-reading disk.
func (s *snapshot) refresh(now time.Time) {
	s.ElapsedS = s.runElapsed(now)
	for _, c := range s.Calls {
		c.ElapsedS = callElapsed(c, now)
		if !c.activityAt.IsZero() {
			q := round1(now.Sub(c.activityAt).Seconds())
			c.QuietS = &q
		}
	}
	if s.Stalled {
		s.StallAgeS = round1(now.Sub(s.stallFrom).Seconds())
	}
}

// recommend is the self-describing recommended_action for polling agents: a
// concrete plain-English next step with its command.
func (s *snapshot) recommend() string {
	open := s.Counts.Running + s.Counts.Correcting + s.Counts.Queued
	switch {
	case s.Counts.Unresolved > 0:
		ref := s.firstUnresolvedRef()
		return fmt.Sprintf("check interrupted launch: herder status %s; unresolved calls are not auto-retried on resume (inspect and start a new run or reroute) (%d call(s) need check)", ref, s.Counts.Unresolved)
	case s.orphaned:
		return fmt.Sprintf("run: drover resume %s (drover exited; %d call(s) open)", s.RunID, open)
	case s.Counts.VerifyFailed > 0 && s.Status != "running":
		return fmt.Sprintf("inspect failed verification worktree(s) (terminal; not retried on resume): drover status %s (%d call(s) verify failed)", s.RunID, s.Counts.VerifyFailed)
	case s.Counts.Failed > 0 && s.Status != "running":
		return fmt.Sprintf("run: drover resume %s (%d call(s) failed)", s.RunID, s.Counts.Failed)
	case s.Status == "interrupted":
		return fmt.Sprintf("run: drover resume %s (interrupted; %d call(s) open)", s.RunID, open)
	case s.Alive && open > 0:
		if s.Counts.Queued > 0 {
			return fmt.Sprintf("wait (%d calls running, %d queued)", s.Counts.Running+s.Counts.Correcting, s.Counts.Queued)
		}
		return fmt.Sprintf("wait (%d calls running)", s.Counts.Running+s.Counts.Correcting)
	case s.Status == "ok":
		return "none (completed ok)"
	case s.Status == "error":
		return fmt.Sprintf("check the run error; drover resume %s retries open calls", s.RunID)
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
		pairs = append(pairs, name+"="+e.Executor+":"+e.Model)
	}
	slices.Sort(pairs)
	return pairs, nil
}
