package main

import (
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"
)

func waitForStdout(t *testing.T, m *JobManager, id, want string) {
	t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		j, err := m.Get(id)
		if err != nil {
			t.Fatal(err)
		}
		if strings.Contains(j.Stdout, want) {
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatalf("job %s never printed %q", id, want)
}

// A descendant that leaves the job's process group and keeps the output pipes
// open must not make Cancel block forever.
func TestJobCancelReturnsWithDetachedDescendant(t *testing.T) {
	t.Parallel()
	m := testJobs(t, 1)
	pidFile := filepath.Join(t.TempDir(), "pid")
	script := `sh -c "set -m; sleep 30 & echo \$! > ` + pidFile + `; echo ready; wait"`
	j, err := m.Start(script, "", nil, nil, "test")
	if err != nil {
		t.Fatal(err)
	}
	waitForStdout(t, m, j.ID, "ready")
	t.Cleanup(func() {
		if data, err := os.ReadFile(pidFile); err == nil {
			if pid, err := strconv.Atoi(strings.TrimSpace(string(data))); err == nil {
				_ = syscall.Kill(pid, syscall.SIGKILL)
			}
		}
	})

	type result struct {
		job *Job
		err error
	}
	done := make(chan result, 1)
	go func() {
		job, err := m.Cancel(j.ID)
		done <- result{job, err}
	}()
	select {
	case r := <-done:
		if r.err != nil {
			t.Fatal(r.err)
		}
		if r.job.State != JobCancelled {
			t.Fatalf("state = %s, want cancelled", r.job.State)
		}
	case <-time.After(15 * time.Second):
		t.Fatal("Cancel did not return while a detached descendant held the output pipes")
	}
}

// Cancel must give the job a chance to clean up before killing it.
func TestJobCancelSendsSIGTERMFirst(t *testing.T) {
	t.Parallel()
	m := testJobs(t, 1)
	j, err := m.Start(`sh -c "trap 'echo cleaned-up; exit 0' TERM; echo ready; while :; do sleep 0.05; done"`, "", nil, nil, "test")
	if err != nil {
		t.Fatal(err)
	}
	waitForStdout(t, m, j.ID, "ready")
	j, err = m.Cancel(j.ID)
	if err != nil {
		t.Fatal(err)
	}
	if j.State != JobCancelled {
		t.Fatalf("state = %s, want cancelled", j.State)
	}
	if !strings.Contains(j.Stdout, "cleaned-up") {
		t.Fatalf("job did not receive SIGTERM before exit; stdout = %q", j.Stdout)
	}
}

// A job that ignores SIGTERM is killed once the grace period passes.
func TestJobCancelEscalatesToSIGKILL(t *testing.T) {
	old := processKillGrace
	processKillGrace = 200 * time.Millisecond
	t.Cleanup(func() { processKillGrace = old })

	m := testJobs(t, 1)
	j, err := m.Start(`sh -c "trap '' TERM; echo ready; while :; do sleep 0.05; done"`, "", nil, nil, "test")
	if err != nil {
		t.Fatal(err)
	}
	waitForStdout(t, m, j.ID, "ready")
	start := time.Now()
	j, err = m.Cancel(j.ID)
	if err != nil {
		t.Fatal(err)
	}
	if j.State != JobCancelled {
		t.Fatalf("state = %s, want cancelled", j.State)
	}
	if time.Since(start) < processKillGrace {
		t.Fatalf("job died after %s, before the %s grace period", time.Since(start), processKillGrace)
	}
}

// A job that exits normally but leaves a daemon holding its pipes still
// finishes, and is reported as succeeded.
func TestJobFinishesWhenDescendantHoldsPipes(t *testing.T) {
	t.Parallel()
	m := testJobs(t, 1)
	pidFile := filepath.Join(t.TempDir(), "pid")
	t.Cleanup(func() {
		if data, err := os.ReadFile(pidFile); err == nil {
			if pid, err := strconv.Atoi(strings.TrimSpace(string(data))); err == nil {
				_ = syscall.Kill(pid, syscall.SIGKILL)
			}
		}
	})
	j, err := m.Start(`sh -c "sleep 30 & echo \$! > `+pidFile+`; echo done"`, "", nil, nil, "test")
	if err != nil {
		t.Fatal(err)
	}
	j, err = m.Wait(t.Context(), j.ID, 20*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	if j.State != JobSucceeded {
		t.Fatalf("state = %s (%s), want succeeded", j.State, j.TerminalError)
	}
}
