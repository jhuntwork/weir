//go:build unix

package main

import (
	"os/exec"
	"syscall"
	"testing"
	"time"
)

// Once the group is gone its id can belong to someone else, so the SIGKILL
// that follows SIGTERM must be dropped.
func TestPendingKillIsDroppedOnceTheGroupIsGone(t *testing.T) {
	cmd := exec.Command("sleep", "30")
	tree := &processTree{cmd: cmd}
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	if err := tree.interrupt(); err != nil {
		t.Fatal(err)
	}
	_ = cmd.Wait()
	tree.reaped()
	if !tree.empty {
		t.Fatal("the group should be seen as empty after its only member exited")
	}
	if tree.kill == nil || tree.kill.Stop() {
		t.Fatal("the pending SIGKILL should already have been stopped")
	}
}

// A member that ignores SIGTERM keeps the group, and its id, alive, so the
// SIGKILL still goes out after the leader is reaped.
func TestPendingKillStillReachesAMemberThatOutlivesTheLeader(t *testing.T) {
	old := processKillGrace
	processKillGrace = 200 * time.Millisecond
	t.Cleanup(func() { processKillGrace = old })

	// The leader starts a member that ignores SIGTERM, then exits on SIGTERM.
	cmd := exec.Command("sh", "-c", `sh -c 'trap "" TERM; sleep 30' & echo $!; wait`)
	tree := &processTree{cmd: cmd}
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	out, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	buf := make([]byte, 32)
	if _, err := out.Read(buf); err != nil { // the member has started
		t.Fatal(err)
	}
	time.Sleep(50 * time.Millisecond) // let the member set its trap
	pgid := cmd.Process.Pid
	_ = tree.interrupt()
	_ = cmd.Wait()
	tree.reaped()
	if tree.empty {
		t.Fatal("the member that ignored SIGTERM should still be in the group")
	}
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		if syscall.Kill(-pgid, 0) != nil {
			return // the SIGKILL reached it
		}
		time.Sleep(20 * time.Millisecond)
	}
	_ = syscall.Kill(-pgid, syscall.SIGKILL)
	t.Fatal("the member outlived the SIGKILL that should have followed SIGTERM")
}
