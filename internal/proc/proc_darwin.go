//go:build darwin

package proc

import (
	"bytes"
	"encoding/binary"
	"fmt"
	"time"

	"golang.org/x/sys/unix"
)

// stateZombie is SZOMB: terminated and waiting for the parent to reap.
const stateZombie = 5

func BootID() (string, error) {
	return unix.Sysctl("kern.bootsessionuuid")
}

func StartTime(pid int) (time.Time, error) {
	k, err := unix.SysctlKinfoProc("kern.proc.pid", pid)
	if err != nil {
		return time.Time{}, err
	}
	return startOf(k), nil
}

func startOf(k *unix.KinfoProc) time.Time {
	return time.Unix(k.Proc.P_starttime.Sec, int64(k.Proc.P_starttime.Usec)*1000)
}

func Group(pgid int) ([]Process, error) {
	kprocs, err := unix.SysctlKinfoProcSlice("kern.proc.pgrp", pgid)
	if err != nil {
		return nil, err
	}
	out := make([]Process, 0, len(kprocs))
	for _, k := range kprocs {
		if k.Proc.P_stat == stateZombie {
			continue
		}
		args, err := procArgs(int(k.Proc.P_pid))
		if err != nil {
			// Exited between listing and reading: omitted, not an error.
			continue
		}
		out = append(out, Process{
			PID:   int(k.Proc.P_pid),
			PGID:  int(k.Eproc.Pgid),
			Start: startOf(&k),
			Args:  args,
		})
	}
	return out, nil
}

// procArgs parses kern.procargs2: argc, the exec path, alignment padding,
// then the argv strings, each NUL-terminated.
func procArgs(pid int) ([]string, error) {
	buf, err := unix.SysctlRaw("kern.procargs2", pid)
	if err != nil {
		return nil, err
	}
	if len(buf) < 4 {
		return nil, fmt.Errorf("procargs2 of pid %d too short", pid)
	}
	argc := int(binary.LittleEndian.Uint32(buf))
	rest := buf[4:]
	i := bytes.IndexByte(rest, 0)
	if i < 0 {
		return nil, fmt.Errorf("procargs2 of pid %d has no exec path", pid)
	}
	rest = rest[i+1:]
	for len(rest) > 0 && rest[0] == 0 {
		rest = rest[1:]
	}
	var args []string
	for len(args) < argc && len(rest) > 0 {
		j := bytes.IndexByte(rest, 0)
		if j < 0 {
			args = append(args, string(rest))
			break
		}
		args = append(args, string(rest[:j]))
		rest = rest[j+1:]
	}
	return args, nil
}
