package main

import (
	"fmt"
	"io"
	"syscall"
	"time"

	"github.com/Shaance/drover/internal/herder"
	"github.com/Shaance/drover/internal/proc"
	"golang.org/x/sys/unix"
)

// orphanBound bounds how long a resume waits for the killed drover's herder
// mutators before refusing.
const orphanBound = 5 * time.Minute

// observerTermBound bounds the graceful period before a stale observer is
// killed outright.
const observerTermBound = 2 * time.Second

// handleOrphans implements resume's orphan handling (statechart rule 4): when
// the recorded boot ID matches, wait bounded until no mutator the killed
// drover started remains in its recorded group, then terminate the remaining
// observers. A different boot ID means nothing survived. No process failing
// the herder, start-time or boot checks is ever signalled.
func handleOrphans(m *meta, bound time.Duration, stderr io.Writer) error {
	boot, err := proc.BootID()
	if err != nil {
		return err
	}
	if boot != m.BootID {
		return nil
	}
	started, err := time.Parse(time.RFC3339Nano, m.Started)
	if err != nil {
		return fmt.Errorf("meta.json: bad start time: %w", err)
	}
	return waitOrphans(m.PGID, started, m.HerderBin, bound, stderr)
}

// waitOrphans waits until no herder mutator of the recorded group remains,
// then terminates the remaining observers. It refuses when the bound expires
// with a mutator alive. When mutators are found it announces the wait once on
// stderr, so an operator (and a test) can see the gate before it blocks.
func waitOrphans(pgid int, started time.Time, bin string, bound time.Duration, stderr io.Writer) error {
	deadline := time.Now().Add(bound)
	announced := false
	for {
		procs, err := proc.Group(pgid)
		if err != nil {
			return fmt.Errorf("listing process group %d: %w", pgid, err)
		}
		var mutators, observers []proc.Process
		for _, p := range procs {
			if !p.Start.After(started) {
				continue
			}
			if cls := herder.ProcessClass(p.Args, bin); cls == herder.Mutator {
				mutators = append(mutators, p)
			} else if cls == herder.Observer {
				observers = append(observers, p)
			}
		}
		if len(mutators) == 0 {
			for _, p := range observers {
				terminate(p)
			}
			return nil
		}
		if !announced {
			fmt.Fprintf(stderr, "drover: waiting up to %s for %d herder mutator process(es) of the killed drover to exit\n", bound, len(mutators))
			announced = true
		}
		if time.Now().After(deadline) {
			return fmt.Errorf("refusing to resume: %d herder mutator process(es) from the killed drover still alive in group %d after %s", len(mutators), pgid, bound)
		}
		time.Sleep(100 * time.Millisecond)
	}
}

// terminate ends a stale observer: SIGTERM, a bounded graceful period, then
// SIGKILL. The process is re-checked before each signal so a reused PID is
// never signalled.
func terminate(p proc.Process) {
	if !sameProcess(p) {
		return
	}
	_ = unix.Kill(p.PID, syscall.SIGTERM)
	deadline := time.Now().Add(observerTermBound)
	for time.Now().Before(deadline) {
		if !sameProcess(p) {
			return
		}
		time.Sleep(50 * time.Millisecond)
	}
	if sameProcess(p) {
		_ = unix.Kill(p.PID, syscall.SIGKILL)
	}
}

// sameProcess re-checks that pid still is the listed process (same start
// time), so a PID reused since the listing is never signalled.
func sameProcess(p proc.Process) bool {
	start, err := proc.StartTime(p.PID)
	if err != nil {
		return false
	}
	return start.Equal(p.Start)
}

// reapOrphanVerifies ends the herder verify process groups a killed drover
// left recorded under the run directory, so a resume never runs a verify
// concurrently with a surviving orphan (statechart rule 5). The current boot
// ID is the liveness bound: a verify recorded on an earlier boot cannot
// still be alive, and the reaper drops its stale record.
func reapOrphanVerifies(runDir string, stderr io.Writer) error {
	boot, err := proc.BootID()
	if err != nil {
		return err
	}
	return herder.ReapOrphanVerifies(runDir, boot, stderr)
}
