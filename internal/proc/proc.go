// Package proc identifies live processes and holds the per-run exclusive lock.
package proc

import "time"

// Process is one live process of a process group.
type Process struct {
	PID, PGID int
	Start     time.Time
	Args      []string
}
