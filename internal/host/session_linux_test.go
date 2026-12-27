//go:build linux

package host

import (
	"bufio"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"
)

// A detached backend whose child moved to a process group of its own (as
// Basalt's server runs its engine) is alive until that child is gone, and a
// hard kill reaches the child too.
func TestASessionChildOutsideTheGroupKeepsTheBackendAlive(t *testing.T) {
	// The child is this test binary again, which moves to a process group of
	// its own and sleeps, in sh's session.
	cmd := exec.Command("sh", "-c", `"$0" -test.run='^TestHelperOwnGroupChild$' & echo $!; wait`, os.Args[0])
	cmd.Env = append(os.Environ(), "CORRALLM_OWN_GROUP_CHILD=1")
	cmd.SysProcAttr = sysProcAttr(true)
	out, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	leader := cmd.Process.Pid
	line, err := bufio.NewReader(out).ReadString('\n')
	if err != nil {
		t.Fatal(err)
	}
	child, _ := strconv.Atoi(strings.TrimSpace(line))
	t.Cleanup(func() { _ = syscall.Kill(child, syscall.SIGKILL); _ = syscall.Kill(-leader, syscall.SIGKILL) })
	deadline := time.Now().Add(5 * time.Second)
	for { // the child moves itself once it runs
		if pg, err := syscall.Getpgid(child); err == nil && pg == child {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("the child did not move to a group of its own")
		}
		time.Sleep(10 * time.Millisecond)
	}

	// The leader's group dies; the child does not.
	_ = syscall.Kill(-leader, syscall.SIGKILL)
	_ = cmd.Wait()
	if syscall.Kill(-leader, 0) == nil {
		t.Fatal("the leader's group should be gone")
	}
	if !groupAlive(leader) {
		t.Fatal("the session's child still runs: the backend is not gone")
	}
	if got := sessionMembers(leader); len(got) != 1 || got[0] != child {
		t.Fatalf("session members = %v, want [%d]", got, child)
	}

	if err := killGroupHard(leader); err != nil {
		t.Fatalf("hard kill with a session child left: %v", err)
	}
	deadline = time.Now().Add(5 * time.Second)
	for groupAlive(leader) && time.Now().Before(deadline) {
		time.Sleep(20 * time.Millisecond)
	}
	if groupAlive(leader) {
		t.Fatal("the hard kill did not reach the session's child")
	}
	if err := killGroupHard(leader); err == nil {
		t.Fatal("nothing left to kill should be ESRCH")
	}
}

// A backend that leads no session has no session members: the group is all.
func TestABackendThatLeadsNoSessionHasNoSessionMembers(t *testing.T) {
	cmd := exec.Command("sleep", "60")
	cmd.SysProcAttr = sysProcAttr(false)
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL); _ = cmd.Wait() })
	if got := sessionMembers(cmd.Process.Pid); len(got) != 0 {
		t.Fatalf("session members = %v, want none", got)
	}
}

// TestHelperOwnGroupChild is the child of the test above, not a test: it moves
// to a process group of its own, as Basalt's engine does, and waits.
func TestHelperOwnGroupChild(t *testing.T) {
	if os.Getenv("CORRALLM_OWN_GROUP_CHILD") != "1" {
		t.Skip("helper process")
	}
	_ = syscall.Setpgid(0, 0)
	time.Sleep(60 * time.Second)
}
