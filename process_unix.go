//go:build unix

package main

import (
	"errors"
	"os/exec"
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
func configureProcessTree(cmd *exec.Cmd) {
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Cancel = func() error {
		return interruptProcessGroup(cmd)
	}
	cmd.WaitDelay = processKillGrace + processWaitSlack
}

// terminateProcessTree kills the process group immediately.
func terminateProcessTree(cmd *exec.Cmd) error {
	return killProcessGroup(cmd)
}

// interruptProcessGroup asks the group to exit, then force-kills it if it is
// still running after processKillGrace. ESRCH on the later kill means the group
// already exited.
func interruptProcessGroup(cmd *exec.Cmd) error {
	if cmd.Process == nil {
		return nil
	}
	pgid := cmd.Process.Pid
	err := syscall.Kill(-pgid, syscall.SIGTERM)
	if errors.Is(err, syscall.ESRCH) {
		return nil
	}
	time.AfterFunc(processKillGrace, func() {
		_ = syscall.Kill(-pgid, syscall.SIGKILL)
	})
	return err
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
