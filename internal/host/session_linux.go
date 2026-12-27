//go:build linux

package host

import (
	"os"
	"strconv"
	"strings"
)

// sessionMembers lists the live processes of the session sid leads, zombies
// left out. A backend started detached (setsid) leads its own session, and a
// child of it may move into a process group of its own: Basalt's server runs
// its engine, the process that holds the GPU memory, in a new group. Such a
// child is outside the backend's group, so a group check calls the backend
// gone while the engine is still tearing down its CUDA context, and the next
// start runs out of device memory (box1, 2026-12-25 and 12-27). It stays in the
// session, which this finds. For a backend that leads no session (Setpgid), no
// process has sid == its pid, and the list is empty.
func sessionMembers(sid int) []int {
	if sid <= 0 {
		return nil
	}
	entries, err := os.ReadDir("/proc")
	if err != nil {
		return nil
	}
	var out []int
	for _, e := range entries {
		pid, err := strconv.Atoi(e.Name())
		if err != nil {
			continue
		}
		state, session, ok := statStateSession(pid)
		if ok && session == sid && state != "Z" && state != "X" {
			out = append(out, pid)
		}
	}
	return out
}

// statStateSession reads a process's state and session id from
// /proc/<pid>/stat. comm is parenthesized and may hold spaces or ')', so the
// fields are counted from the LAST ')': state, ppid, pgrp, session.
func statStateSession(pid int) (state string, session int, ok bool) {
	b, err := os.ReadFile("/proc/" + strconv.Itoa(pid) + "/stat")
	if err != nil {
		return "", 0, false
	}
	s := string(b)
	i := strings.LastIndexByte(s, ')')
	if i < 0 {
		return "", 0, false
	}
	f := strings.Fields(s[i+1:])
	if len(f) < 4 {
		return "", 0, false
	}
	n, err := strconv.Atoi(f[3])
	if err != nil {
		return "", 0, false
	}
	return f[0], n, true
}
