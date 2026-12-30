package weir

import (
	"context"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"time"
)

// maxRunningRuns bounds how many runs may be registered at once, adopted or
// not. A run beyond it is refused before it spawns.
var maxRunningRuns = 32

// runSpec describes a run for the registry.
type runSpec struct {
	Argv       []string
	Cwd        string
	EnvNames   []string
	TimeoutSec int
	Filters    []Filter
}

// runHandle is one `run` registered with the job manager. It is registered
// before its process starts, so it shows in job_list from that moment, and it
// is owned by the manager, not by the request that started it.
type runHandle struct {
	m *JobManager
	r *jobRuntime
}

// beginRun registers a run and returns the context its command must use.
func (m *JobManager) beginRun(spec runSpec) (*runHandle, context.Context, error) {
	id, err := newJobID()
	if err != nil {
		return nil, nil, err
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.closed {
		return nil, nil, fmt.Errorf("weir is shutting down. Nothing was run")
	}
	running := 0
	for _, r := range m.jobs {
		if r.isRun && (r.job.State == JobRunning || r.job.State == JobCancellationRequested) {
			running++
		}
	}
	if running >= maxRunningRuns {
		return nil, nil, fmt.Errorf("Weir is already running %d commands. Nothing was run. Wait for one to finish, or stop one with job_cancel (job_list shows them), then send this again.", running)
	}
	ctx, cancel := context.WithCancel(m.baseCtx)
	now := time.Now().UTC()
	job := &Job{
		ID: id, State: JobRunning, Command: filepath.Base(spec.Argv[0]), Argv: append([]string(nil), spec.Argv...),
		Cwd: spec.Cwd, Env: spec.EnvNames, TimeoutSeconds: spec.TimeoutSec, Attribution: "run",
		EffectScope: "local_process_tree", CreatedAt: now, StartedAt: &now, OwnerID: m.ownerID, Origin: "run",
	}
	r := &jobRuntime{
		job: job, done: make(chan struct{}), cancel: cancel, isRun: true, filters: spec.Filters,
		stdout: newJobLog(m.cfg.Jobs.LogBytes), stderr: newJobLog(m.cfg.Jobs.LogBytes),
	}
	m.jobs[id] = r
	return &runHandle{m: m, r: r}, ctx, nil
}

// sinks feed the live tail that job_logs reads while the run is in progress.
func (h *runHandle) sinks() execSinks {
	h.m.mu.Lock()
	defer h.m.mu.Unlock()
	return execSinks{Stdout: h.r.stdout, Stderr: h.r.stderr}
}

// mergeSinks sends output to both sets of sinks. Either side may be empty.
func mergeSinks(a, b execSinks) execSinks {
	join := func(x, y io.Writer) io.Writer {
		switch {
		case x == nil:
			return y
		case y == nil:
			return x
		}
		return io.MultiWriter(x, y)
	}
	return execSinks{Stdout: join(a.Stdout, b.Stdout), Stderr: join(a.Stderr, b.Stderr), Durable: a.Durable || b.Durable}
}

// setRunStep records which step of a sequence a run has reached, so job_list
// and job_get show the command running now.
func (m *JobManager) setRunStep(h *runHandle, step, steps int, p *preparedRun) {
	m.mu.Lock()
	defer m.mu.Unlock()
	j := h.r.job
	j.Step, j.Steps = step, steps
	j.Command, j.Argv, j.Cwd, j.Env = p.basename, append([]string(nil), p.parts...), p.args.Cwd, envNames(p.args.Env)
	h.r.filters = p.filters
	// Each step's output is its own: the live tail starts empty, so a job's
	// output so far is the current step's, read through that step's filters.
	// Earlier steps' output is in their own logs. The step picks up these
	// buffers through sinks() when it starts.
	if step > 1 {
		h.r.stdout, h.r.stderr = newJobLog(m.cfg.Jobs.LogBytes), newJobLog(m.cfg.Jobs.LogBytes)
	}
	if h.r.adopted {
		_ = m.persistLocked(j)
	}
}

// runFilters is the filters of the command a run is running now.
func (m *JobManager) runFilters(h *runHandle) []Filter {
	m.mu.Lock()
	defer m.mu.Unlock()
	return h.r.filters
}

// cancel stops the command, as a client that gave up on the call would.
func (h *runHandle) cancel() { h.r.cancel() }

func (h *runHandle) done() <-chan struct{} { return h.r.done }

// response is what run returns for the finished command. Read it after done.
func (h *runHandle) response() *ToolResult { return h.r.result }

// adopt turns a run that outlived its soft wait into a recorded job. It reports
// false if the run finished first, in which case the caller returns its result.
func (h *runHandle) adopt() (*Job, bool) {
	m, r := h.m, h.r
	m.mu.Lock()
	defer m.mu.Unlock()
	select {
	case <-r.done:
		return nil, false
	default:
	}
	r.adopted = true
	if err := m.persistLocked(r.job); err != nil {
		fmt.Fprintf(os.Stderr, "[weir] job %s was not recorded on disk: %v\n", r.job.ID, err)
	}
	return snapshotLocked(r), true
}

// finish records how the command ended and wakes anyone waiting for it. A run
// that was never adopted leaves the registry; one that was stays, with its end
// recorded and written to disk.
func (h *runHandle) finish(response *ToolResult, result *RunResult, execErr error, logInfo *RunLogInfo) {
	m, r := h.m, h.r
	m.mu.Lock()
	defer m.mu.Unlock()
	r.result = response

	state, exit, message := runEnd(r.job.State == JobCancellationRequested, result, execErr, r.job.TimeoutSeconds)
	now := time.Now().UTC()
	r.job.State, r.job.FinishedAt, r.job.ExitCode, r.job.TerminalError = state, &now, exit, message
	r.job.DurationMs = now.Sub(*r.job.StartedAt).Milliseconds()
	if logInfo != nil {
		r.job.LogID = logInfo.ID
	}
	response.withJob(r.job)
	r.job.Stdout, r.job.StdoutCut = r.stdout.snapshot()
	r.job.Stderr, r.job.StderrCut = r.stderr.snapshot()
	if r.job.LogID != "" {
		r.job.Stdout, r.job.Stderr = "", "" // the log store holds the output
	}
	r.stdout, r.stderr = nil, nil
	r.cancel()
	if r.adopted {
		_ = m.persistLocked(r.job)
	} else {
		delete(m.jobs, r.job.ID)
	}
	m.completeLocked(r)
}

// runEnd maps how a run ended to a job state.
func runEnd(cancelRequested bool, result *RunResult, execErr error, timeoutSec int) (JobState, *int, string) {
	if cancelRequested {
		return JobCancelled, nil, ""
	}
	if execErr != nil {
		if oe, ok := execErr.(outcomeError); ok {
			if o, drained := oe.commandOutcome(); drained {
				exit := o.ExitCode
				if exit == 0 && !o.TimedOut && !o.Killed {
					return JobSucceeded, nil, execErr.Error()
				}
				return JobFailed, &exit, execErr.Error()
			}
		}
		return JobFailed, nil, execErr.Error()
	}
	if result.TimedOut {
		exit := -1
		return JobFailed, &exit, fmt.Sprintf("command timed out after %d seconds and was stopped", timeoutSec)
	}
	if result.ExitCode != 0 {
		exit := result.ExitCode
		if result.ExitAllowed {
			return JobSucceeded, &exit, ""
		}
		return JobFailed, &exit, fmt.Sprintf("exit status %d", exit)
	}
	return JobSucceeded, nil, ""
}

// matchingRun names another running job with the same command and directory,
// if there is one. It is advice, never a refusal: repeating a command is often
// right.
func (m *JobManager) matchingRun(self *jobRuntime) (*Job, bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	for _, r := range m.jobs {
		if r == self || r.job.State != JobRunning || r.job.Cwd != self.job.Cwd || len(r.job.Argv) != len(self.job.Argv) {
			continue
		}
		same := true
		for i := range r.job.Argv {
			if r.job.Argv[i] != self.job.Argv[i] {
				same = false
				break
			}
		}
		if same {
			return copyJob(r.job), true
		}
	}
	return nil, false
}

// runResponse returns what run returned for a finished run, if weir still has it.
func (m *JobManager) runResponse(id string) (*ToolResult, bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	r := m.jobs[id]
	if r == nil || r.result == nil {
		return nil, false
	}
	return r.result, true
}
