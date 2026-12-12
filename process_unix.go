//go:build unix

package main

import (
	"errors"
	"os/exec"
	"sync"
	"syscall"
	"time"
)

// processKillGrace is how long a process group gets to exit after SIGTERM
// before it receives SIGKILL.
var processKillGrace = 3 * time.Second

// processWaitSlack is added to processKillGrace to bound how long Wait blocks
// on I/O after the context ends or the process exits. Without a bound, a
// descendant that leaves the process group but keeps the output pipes open
// blocks Wait forever.
const processWaitSlack = 2 * time.Second

// configureProcessTree puts each direct Weir child in its own process group.
// Context cancellation (timeout or explicit cancel) sends SIGTERM to the whole
// group, then SIGKILL after processKillGrace.
//
// The caller must call the returned function once Wait has returned. A group
// id is a process id, and once the leader is reaped and the group is empty the
// kernel may give that id to an unrelated process. The pending SIGKILL is
// dropped at that point, so it can never reach a group that is not this one.
func configureProcessTree(cmd *exec.Cmd) (reaped func()) {
	t := &processTree{cmd: cmd}
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Cancel = t.interrupt
	cmd.WaitDelay = processKillGrace + processWaitSlack
	return t.reaped
}

type processTree struct {
	cmd   *exec.Cmd
	mu    sync.Mutex
	kill  *time.Timer // the SIGKILL that follows SIGTERM
	empty bool        // the leader is reaped and no member is left
}

// interrupt asks the group to exit, then force-kills it if it is still running
// after processKillGrace. ESRCH means the group already exited.
func (t *processTree) interrupt() error {
	if t.cmd.Process == nil {
		return nil
	}
	pgid := t.cmd.Process.Pid
	err := syscall.Kill(-pgid, syscall.SIGTERM)
	if errors.Is(err, syscall.ESRCH) {
		return nil
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	if !t.empty && t.kill == nil {
		t.kill = time.AfterFunc(processKillGrace, func() {
			t.mu.Lock()
			defer t.mu.Unlock()
			if !t.empty {
				_ = syscall.Kill(-pgid, syscall.SIGKILL)
			}
		})
	}
	return err
}

// reaped is called after Wait. While any member of the group is alive its id
// stays reserved, so a pending SIGKILL still goes to the right processes (a
// descendant holding the output pipe, say). Once the group is empty the
// SIGKILL is dropped.
func (t *processTree) reaped() {
	if t.cmd.Process == nil {
		return
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	if errors.Is(syscall.Kill(-t.cmd.Process.Pid, 0), syscall.ESRCH) {
		t.empty = true
		if t.kill != nil {
			t.kill.Stop()
		}
	}
}

// terminateProcessTree kills the process group immediately. Call it only
// before Wait has returned, while the group id still belongs to this command.
func terminateProcessTree(cmd *exec.Cmd) error {
	return killProcessGroup(cmd)
}

func killProcessGroup(cmd *exec.Cmd) error {
	if cmd.Process == nil {
		return nil
	}
	// A negative PID targets the child-created process group rather than only
	// the direct child. ESRCH means the group has already exited.
	err := syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
	if errors.Is(err, syscall.ESRCH) {
		return nil
	}
	return err
}
