//go:build unix

package host

import (
	"errors"
	"syscall"
)

// sysProcAttr starts the backend in its own process group so a kill reaches the
// whole tree (sh -c → llama-server → children), not just the shell.
//
// detach uses a new session instead. setsid also makes the child the leader of
// a new process group with pgid == pid, so every group operation below works
// unchanged; Setpgid must NOT be set alongside it, because a session leader
// cannot change its process group and the spawn would fail with EPERM.
func sysProcAttr(detach bool) *syscall.SysProcAttr {
	if detach {
		return &syscall.SysProcAttr{Setsid: true}
	}
	return &syscall.SysProcAttr{Setpgid: true}
}

// killGroup signals the backend's entire process group.
func killGroup(pid int) error {
	// Negative pid → the process group led by pid.
	return syscall.Kill(-pid, syscall.SIGTERM)
}

// killGroupHard SIGKILLs the backend's entire process group, and every process
// of the session it leads that left the group (sessionMembers). Used only after
// a SIGTERM grace period has expired — see proc.Manager.reapGroup. ESRCH only
// when nothing of it was left to kill.
func killGroupHard(pid int) error {
	err := syscall.Kill(-pid, syscall.SIGKILL)
	others := sessionMembers(pid)
	for _, m := range others {
		_ = syscall.Kill(m, syscall.SIGKILL)
	}
	if errors.Is(err, syscall.ESRCH) && len(others) > 0 {
		return nil
	}
	return err
}

// groupAlive reports whether ANY process remains in the group led by pid.
//
// Signal 0 performs the permission/existence check without delivering
// anything. This is deliberately a group check, not a check on the leader: the
// leader is `sh -c`, which exits as soon as it has exec'd or been signalled,
// while the llama-server GRANDCHILD is the process actually holding tens of GB
// of VRAM. Watching only the leader is exactly how a "backend exited" log line
// coexisted with a live process still owning the GPU.
//
// A child that moved to a group of its own still counts while it lives in the
// session the backend leads (sessionMembers): it may be the one holding the
// GPU.
func groupAlive(pid int) bool {
	return syscall.Kill(-pid, 0) == nil || len(sessionMembers(pid)) > 0
}
