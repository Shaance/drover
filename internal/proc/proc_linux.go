//go:build linux

package proc

import (
	"bytes"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"
)

// userHZ is the USER_HZ clock rate /proc/<pid>/stat starttime is counted in.
const userHZ = 100

func BootID() (string, error) {
	data, err := os.ReadFile("/proc/sys/kernel/random/boot_id")
	if err != nil {
		return "", err
	}
	return strings.TrimSpace(string(data)), nil
}

type statInfo struct {
	state byte
	pgrp  int
	start uint64 // clock ticks since boot
}

// readStat parses /proc/<pid>/stat. comm can contain spaces and parens, so
// fields are counted from the last ')'.
func readStat(pid int) (statInfo, error) {
	data, err := os.ReadFile(filepath.Join("/proc", strconv.Itoa(pid), "stat"))
	if err != nil {
		return statInfo{}, err
	}
	i := bytes.LastIndexByte(data, ')')
	if i < 0 {
		return statInfo{}, fmt.Errorf("stat of pid %d: no comm terminator", pid)
	}
	fields := strings.Fields(string(data[i+1:]))
	if len(fields) < 20 {
		return statInfo{}, fmt.Errorf("stat of pid %d: too few fields", pid)
	}
	pgrp, err := strconv.Atoi(fields[2])
	if err != nil {
		return statInfo{}, fmt.Errorf("stat of pid %d: %w", pid, err)
	}
	start, err := strconv.ParseUint(fields[19], 10, 64)
	if err != nil {
		return statInfo{}, fmt.Errorf("stat of pid %d: %w", pid, err)
	}
	return statInfo{state: fields[0][0], pgrp: pgrp, start: start}, nil
}

func bootTime() (time.Time, error) {
	data, err := os.ReadFile("/proc/stat")
	if err != nil {
		return time.Time{}, err
	}
	for _, line := range strings.Split(string(data), "\n") {
		if rest, ok := strings.CutPrefix(line, "btime "); ok {
			sec, err := strconv.ParseInt(strings.TrimSpace(rest), 10, 64)
			if err != nil {
				return time.Time{}, err
			}
			return time.Unix(sec, 0), nil
		}
	}
	return time.Time{}, fmt.Errorf("no btime in /proc/stat")
}

func (s statInfo) startTime(bt time.Time) time.Time {
	return bt.Add(time.Duration(s.start) * (time.Second / userHZ))
}

func StartTime(pid int) (time.Time, error) {
	st, err := readStat(pid)
	if err != nil {
		return time.Time{}, err
	}
	bt, err := bootTime()
	if err != nil {
		return time.Time{}, err
	}
	return st.startTime(bt), nil
}

func Group(pgid int) ([]Process, error) {
	entries, err := os.ReadDir("/proc")
	if err != nil {
		return nil, err
	}
	bt, err := bootTime()
	if err != nil {
		return nil, err
	}
	var out []Process
	for _, e := range entries {
		pid, err := strconv.Atoi(e.Name())
		if err != nil {
			continue
		}
		st, err := readStat(pid)
		if err != nil {
			// Exited between listing and reading: omitted, not an error.
			continue
		}
		if st.pgrp != pgid || st.state == 'Z' {
			continue
		}
		args, err := readCmdline(pid)
		if err != nil {
			continue
		}
		out = append(out, Process{PID: pid, PGID: st.pgrp, Start: st.startTime(bt), Args: args})
	}
	return out, nil
}

func readCmdline(pid int) ([]string, error) {
	data, err := os.ReadFile(filepath.Join("/proc", strconv.Itoa(pid), "cmdline"))
	if err != nil {
		return nil, err
	}
	var args []string
	for _, p := range bytes.Split(data, []byte{0}) {
		if len(p) > 0 {
			args = append(args, string(p))
		}
	}
	return args, nil
}
