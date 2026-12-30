package weir

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"
)

type JobState string

const (
	JobQueued                JobState = "queued"
	JobRunning               JobState = "running"
	JobCancellationRequested JobState = "cancellation_requested"
	JobSucceeded             JobState = "succeeded"
	JobFailed                JobState = "failed"
	JobCancelled             JobState = "cancelled"
	JobInterrupted           JobState = "interrupted"
	JobExpired               JobState = "expired"
)

type Job struct {
	ID             string     `json:"id"`
	State          JobState   `json:"state"`
	Command        string     `json:"command"`
	Argv           []string   `json:"argv"`
	Cwd            string     `json:"cwd,omitempty"`
	Env            []string   `json:"env,omitempty"`
	TimeoutSeconds int        `json:"timeout_seconds,omitempty"`
	Attribution    string     `json:"attribution,omitempty"`
	EffectScope    string     `json:"effect_scope"`
	CreatedAt      time.Time  `json:"created_at"`
	StartedAt      *time.Time `json:"started_at,omitempty"`
	FinishedAt     *time.Time `json:"finished_at,omitempty"`
	DurationMs     int64      `json:"duration_ms,omitempty"`
	PID            int        `json:"pid,omitempty"`
	PGID           int        `json:"pgid,omitempty"`
	ExitCode       *int       `json:"exit_code,omitempty"`
	TerminalError  string     `json:"terminal_error,omitempty"`
	Stdout         string     `json:"stdout,omitempty"`
	Stderr         string     `json:"stderr,omitempty"`
	StdoutCut      bool       `json:"stdout_truncated,omitempty"`
	StderrCut      bool       `json:"stderr_truncated,omitempty"`
	LogID          string     `json:"log_id,omitempty"`   // full output in the log store, set when the job ends
	OwnerID        string     `json:"owner_id,omitempty"` // the weir process that runs the job
	Origin         string     `json:"origin,omitempty"`   // "run" for a run that outlived its soft wait
	Step           int        `json:"step,omitempty"`     // for a sequence, the step running or last run, from 1
	Steps          int        `json:"steps,omitempty"`    // for a sequence, how many steps it has
}

type jobRuntime struct {
	waiters, peakWaiters int // protected by JobManager.mu
	job                  *Job
	cmd                  *exec.Cmd
	cancel               context.CancelFunc
	done                 chan struct{}
	stdout               *jobLog
	stderr               *jobLog
	env                  map[string]string
	runlog               *runLog // streams the job's output into the log store; nil when logging is off

	// A `run` is registered here before its process starts. It is only written
	// to disk, and kept after it finishes, if it outlives its soft wait.
	isRun   bool
	adopted bool
	filters []Filter    // a run's filters, for the view shown when it is handed over
	result  *ToolResult // what run returns for it, kept in memory for job_wait
}

// jobLog captures a job's output in memory within a fixed limit. It keeps the
// first half and the newest half, because the latest output is what a caller
// watching a job needs. The complete output also goes to the log store.
type jobLog struct {
	mu        sync.Mutex
	head      []byte
	headLimit int
	tail      *tailRing
}

func newJobLog(limit int) *jobLog {
	head := limit / 2
	return &jobLog{headLimit: head, tail: newTailRing(limit - head)}
}

func (l *jobLog) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	n := len(p)
	if room := l.headLimit - len(l.head); room > 0 {
		k := room
		if k > len(p) {
			k = len(p)
		}
		l.head = append(l.head, p[:k]...)
		p = p[k:]
	}
	if len(p) > 0 {
		l.tail.write(p)
	}
	return n, nil
}

func (l *jobLog) snapshot() (string, bool) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.tail.dropped == 0 {
		return string(l.head) + string(l.tail.bytes()), false
	}
	return fmt.Sprintf("%s\n[weir: %d bytes omitted from this log]\n%s", l.head, l.tail.dropped, l.tail.bytes()), true
}

type JobManager struct {
	metrics *MetricsCollector
	cfg     *Config
	root    string
	logs    *LogStore // optional; when set, every job's full output is stored
	mu      sync.Mutex
	jobs    map[string]*jobRuntime
	pending []string
	running int
	closed  bool

	// ownerID names this weir process in the job files it writes. lock is held
	// for the process lifetime, so another weir sharing the directory can tell a
	// live owner from a dead one.
	ownerID string
	lock    *os.File

	// Runs execute under baseCtx, not under the request that started them, so a
	// run that outlives its request keeps going. Shutdown cancels it.
	baseCtx    context.Context
	baseCancel context.CancelFunc
}

// UseLogs makes every job store its full output in the log store. Call it
// before starting jobs.
func (m *JobManager) UseLogs(store *LogStore) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.logs = store
}

// finishJobLog stores a job's output and returns the log id, or "" when the
// job printed nothing or the log could not be stored.
func finishJobLog(rl *runLog, waitErr error) string {
	if rl == nil {
		return ""
	}
	exit := 0
	if waitErr != nil {
		exit = -1
		if ee, ok := waitErr.(*exec.ExitError); ok {
			exit = ee.ExitCode()
		}
	}
	meta, err := rl.finish(exit, waitErr != nil, false)
	if err != nil {
		fmt.Fprintf(os.Stderr, "[weir] job log not stored: %v\n", err)
		return ""
	}
	if meta == nil {
		return ""
	}
	return meta.ID
}

func NewJobManager(cfg *Config) (*JobManager, error) {
	if cfg.Jobs.MaxConcurrent <= 0 {
		cfg.Jobs.MaxConcurrent = 2
	}
	if cfg.Jobs.LogBytes <= 0 {
		cfg.Jobs.LogBytes = cfg.Defaults.MaxOutputBytes
	}
	if cfg.Jobs.LogBytes <= 0 {
		cfg.Jobs.LogBytes = defaultMaxOutputBytes
	}
	if cfg.Jobs.Retention <= 0 {
		cfg.Jobs.Retention = 7 * 24 * time.Hour
	}
	m := &JobManager{cfg: cfg, root: cfg.Jobs.Dir, jobs: make(map[string]*jobRuntime)}
	m.baseCtx, m.baseCancel = context.WithCancel(context.Background())
	if m.root == "" {
		return m, nil
	}
	if err := os.MkdirAll(m.root, 0o700); err != nil {
		return nil, fmt.Errorf("create job directory: %w", err)
	}
	entries, err := os.ReadDir(m.root)
	if err != nil {
		return nil, fmt.Errorf("read job directory: %w", err)
	}
	m.claimOwnership()
	for _, entry := range entries {
		if entry.IsDir() || filepath.Ext(entry.Name()) != ".json" {
			continue
		}
		path := filepath.Join(m.root, entry.Name())
		data, err := os.ReadFile(path)
		var job Job
		if err == nil {
			err = json.Unmarshal(data, &job)
		}
		if err != nil {
			// One unreadable file must not stop weir. Set it aside so it is not
			// parsed, and complained about, at every start.
			fmt.Fprintf(os.Stderr, "[weir] skipping unreadable job file %s: %v\n", entry.Name(), err)
			_ = os.Rename(path, path+".corrupt")
			continue
		}
		if job.State == JobQueued || job.State == JobRunning || job.State == JobCancellationRequested {
			if ownerIsAlive(m.root, job.OwnerID) {
				continue // another weir owns this job and is still running it
			}
			now := time.Now().UTC()
			job.State = JobInterrupted
			job.FinishedAt = &now
			job.TerminalError = "weir restarted before the job reached a terminal state"
			m.persistLocked(&job)
		}
		m.jobs[job.ID] = &jobRuntime{job: &job, done: closedChannel()}
	}
	return m, nil
}

// claimOwnership marks this process as the owner of the jobs it writes. It is
// best effort: without it, weir behaves as it did before ownership existed.
func (m *JobManager) claimOwnership() {
	var b [4]byte
	if _, err := rand.Read(b[:]); err != nil {
		return
	}
	id := hex.EncodeToString(b[:])
	f, err := os.OpenFile(filepath.Join(m.root, ownerLockName(id)), os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return
	}
	if ok, err := tryLockExclusive(f); err != nil || !ok {
		_ = f.Close()
		_ = os.Remove(f.Name())
		return
	}
	m.ownerID, m.lock = id, f
}

func ownerLockName(id string) string { return ".owner-" + id + ".lock" }

// ownerIsAlive reports whether the weir that wrote a job is still running. A job
// with no owner (written before owners existed), or whose owner's lock is free,
// belongs to a process that is gone.
func ownerIsAlive(root, ownerID string) bool {
	if ownerID == "" {
		return false
	}
	path := filepath.Join(root, ownerLockName(ownerID))
	f, err := os.OpenFile(path, os.O_RDWR, 0o600)
	if err != nil {
		return false
	}
	defer f.Close()
	free, err := tryLockExclusive(f)
	if err != nil {
		return true // cannot tell, so do not rewrite someone else's job
	}
	if free {
		_ = os.Remove(path) // the owner is gone; tidy its lock
		return false
	}
	return true
}

func closedChannel() chan struct{} { ch := make(chan struct{}); close(ch); return ch }

func (m *JobManager) Start(command string, cwd string, env map[string]string, timeout *int, attribution string) (*Job, error) {
	base := suggestion{Cwd: shownCwd(resolveCwd(cwd)), Env: env, Timeout: timeout}
	plan, ref := planCommandWith(command, base)
	if ref != nil {
		return nil, ref
	}
	if len(plan.Filters) > 0 {
		return nil, &Refusal{ID: "shell.pipe", Message: "Not run: job_start does not filter output. Start the job as it is, then read it with job_logs, or search it with log_query (grep, lines, filters). To filter the output of a command you wait for, use run with filters."}
	}
	if plan.Stdin != "" {
		return nil, &Refusal{ID: "shell.redirect", Message: "Not run: job_start cannot give a command input. Use run with stdin for that."}
	}
	parts := plan.Argv
	cwd = resolveCwd(joinDir(cwd, plan.Cwd))
	if ref := globRefusal(command, cwd, base); ref != nil {
		return nil, ref
	}
	env = mergeEnv(env, plan.Env)
	if len(parts) == 0 {
		return nil, errors.New("empty command")
	}
	basename := filepath.Base(parts[0])
	if applet, argv, denied := m.cfg.deniedApplet(basename, parts[1:]); denied {
		basename, parts = applet, argv // judged, and refused, as the program it runs
	}
	if !m.cfg.IsAllowed(basename) || !m.cfg.IsSubcommandAllowed(basename, parts[1:]) {
		return nil, errors.New(deniedMessage(m.cfg, basename, parts, runRejectionReason(m.cfg, basename, parts[1:])))
	}
	path, err := m.cfg.ResolveFor(parts[0], cwd)
	if err != nil {
		return nil, err
	}
	// A nil timeout inherits the configured default. Zero means no time limit,
	// which is what a long build or apply needs. A negative value is a mistake.
	var seconds int
	switch {
	case timeout == nil:
		seconds = m.cfg.TimeoutFor(basename)
	case *timeout < 0:
		return nil, errors.New("timeout must be 0 (no time limit) or a positive number of seconds")
	default:
		seconds = *timeout
	}
	id, err := newJobID()
	if err != nil {
		return nil, err
	}
	now := time.Now().UTC()
	job := &Job{ID: id, State: JobQueued, Command: basename, Argv: append([]string{path}, parts[1:]...), Cwd: cwd, Env: envNames(env), TimeoutSeconds: seconds, Attribution: attribution, EffectScope: "local_process_tree", CreatedAt: now, OwnerID: m.ownerID}
	r := &jobRuntime{job: job, done: make(chan struct{}), stdout: newJobLog(m.cfg.Jobs.LogBytes), stderr: newJobLog(m.cfg.Jobs.LogBytes), env: copyEnv(env)}
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.closed {
		return nil, errors.New("job manager is shutting down")
	}
	m.jobs[id] = r
	m.pending = append(m.pending, id)
	// Recording the job is bookkeeping. If it fails the job still runs, and the
	// caller is told it started: an error here would invite a retry that runs the
	// command a second time.
	if err := m.persistLocked(job); err != nil {
		fmt.Fprintf(os.Stderr, "[weir] job %s was not recorded on disk: %v\n", id, err)
	}
	m.pumpLocked()
	return copyJob(job), nil
}

func (m *JobManager) pumpLocked() {
	if m.closed {
		return // shutting down: nothing new starts
	}
	for m.running < m.cfg.Jobs.MaxConcurrent && len(m.pending) > 0 {
		id := m.pending[0]
		m.pending = m.pending[1:]
		r := m.jobs[id]
		if r == nil || r.job.State != JobQueued {
			continue
		}
		m.running++
		go m.run(r, r.job.TimeoutSeconds)
	}
}

func (m *JobManager) run(r *jobRuntime, timeout int) {
	m.mu.Lock()
	if r.job.State != JobQueued {
		m.running--
		m.pumpLocked()
		m.mu.Unlock()
		return
	}
	now := time.Now().UTC()
	r.job.State = JobRunning
	r.job.StartedAt = &now
	ctx := context.Background()
	if timeout > 0 {
		ctx, r.cancel = context.WithTimeout(ctx, time.Duration(timeout)*time.Second)
	} else {
		ctx, r.cancel = context.WithCancel(ctx)
	}
	cmd := exec.CommandContext(ctx, r.job.Argv[0], r.job.Argv[1:]...)
	cmd.Dir = r.job.Cwd
	reaped := configureProcessTree(cmd)
	cmd.Env = os.Environ()
	for k, v := range r.env {
		cmd.Env = append(cmd.Env, k+"="+v)
	}
	cmd.Stdout, cmd.Stderr = r.stdout, r.stderr
	if m.logs != nil {
		if rl := newRunLog(m.logs, logProject(r.job.Cwd), strings.Join(r.job.Argv, " ")); rl != nil {
			r.runlog = rl
			cmd.Stdout = io.MultiWriter(r.stdout, writerFunc(rl.writeStdout))
			cmd.Stderr = io.MultiWriter(r.stderr, writerFunc(rl.writeStderr))
		}
	}
	r.cmd = cmd
	if err := cmd.Start(); err != nil {
		if r.runlog != nil {
			r.runlog.w.Abort()
		}
		m.finishLocked(r, JobFailed, nil, "start: "+err.Error())
		m.mu.Unlock()
		return
	}
	r.job.PID, r.job.PGID = cmd.Process.Pid, cmd.Process.Pid
	_ = m.persistLocked(r.job)
	m.mu.Unlock()

	err := cmd.Wait()
	reaped()
	// Store the output before the job is marked finished, so anyone woken by
	// the state change can already see the log id.
	logID := finishJobLog(r.runlog, err)
	m.mu.Lock()
	r.job.LogID = logID
	state := JobSucceeded
	var exit *int
	message := ""
	if r.job.State == JobCancellationRequested {
		state = JobCancelled
	} else if ctx.Err() == context.DeadlineExceeded {
		state = JobFailed
		message = "job timed out"
	} else if errors.Is(err, exec.ErrWaitDelay) && cmd.ProcessState != nil && cmd.ProcessState.Success() {
		// The job exited 0 but a descendant kept its output pipes open, so
		// later output from that descendant is not captured.
		message = "job exited 0; a descendant process still holds its output pipes and later output is not captured"
	} else if err != nil {
		state = JobFailed
		message = err.Error()
		if ee, ok := err.(*exec.ExitError); ok {
			code := ee.ExitCode()
			exit = &code
		}
	}
	m.finishLocked(r, state, exit, message)
	m.mu.Unlock()
}

// completeLocked records a background job exactly once, even if nobody
// waits for it. Inline runs already have their result in the run response.
func (m *JobManager) completeLocked(r *jobRuntime) {
	if m.metrics != nil && (!r.isRun || r.adopted) {
		tool := "job_start"
		if r.isRun {
			tool = "run"
		}
		m.metrics.Record(MetricsEvent{
			Event: "job_finished", DurationMs: r.job.DurationMs, Tool: tool, Allowed: true, Timestamp: r.job.FinishedAt.Format(time.RFC3339Nano),
			JobID: r.job.ID, LogID: r.job.LogID, Outcome: string(r.job.State), PeakWaiters: r.peakWaiters,
		})
	}
	close(r.done)
}

func (m *JobManager) finishLocked(r *jobRuntime, state JobState, exit *int, message string) {
	now := time.Now().UTC()
	r.job.State, r.job.FinishedAt, r.job.ExitCode, r.job.TerminalError = state, &now, exit, message
	if r.job.StartedAt != nil {
		r.job.DurationMs = now.Sub(*r.job.StartedAt).Milliseconds()
	}
	r.job.Stdout, r.job.StdoutCut = r.stdout.snapshot()
	r.job.Stderr, r.job.StderrCut = r.stderr.snapshot()
	if r.job.LogID != "" {
		// The log store holds the output. A second copy in the record would only
		// sit in memory until the process exits.
		r.job.Stdout, r.job.Stderr = "", ""
	}
	// The output now lives in the job record and the log store. Let go of the
	// capture buffers and the recorder, which would otherwise be kept for the
	// life of the process.
	r.stdout, r.stderr, r.runlog, r.cmd = nil, nil, nil, nil
	_ = m.persistLocked(r.job)
	m.running--
	m.completeLocked(r)
	m.pumpLocked()
}

func (m *JobManager) Get(id string) (*Job, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	r := m.jobs[id]
	if r == nil {
		return nil, os.ErrNotExist
	}
	return snapshotLocked(r), nil
}

// snapshotLocked copies a job with its live output. Callers that already hold
// the runtime use it, so a run that was dropped from the registry when it
// finished can still be reported.
func snapshotLocked(r *jobRuntime) *Job {
	j := copyJob(r.job)
	if r.stdout != nil {
		j.Stdout, j.StdoutCut = r.stdout.snapshot()
		j.Stderr, j.StderrCut = r.stderr.snapshot()
	}
	return j
}

func (m *JobManager) snapshot(r *jobRuntime) *Job {
	m.mu.Lock()
	defer m.mu.Unlock()
	return snapshotLocked(r)
}

// Wait returns when a job becomes terminal, the caller cancels, or the wait
// deadline elapses. A wait deadline never changes or cancels the job itself.
func (m *JobManager) Wait(ctx context.Context, id string, timeout time.Duration) (*Job, error) {
	if timeout <= 0 {
		return nil, errors.New("wait timeout must be positive")
	}
	m.mu.Lock()
	r := m.jobs[id]
	if r == nil {
		m.mu.Unlock()
		return nil, os.ErrNotExist
	}
	done := r.done
	select {
	case <-done:
		job := snapshotLocked(r)
		m.mu.Unlock()
		return job, nil
	default:
	}
	r.waiters++
	r.peakWaiters = max(r.peakWaiters, r.waiters)
	m.mu.Unlock()
	defer func() {
		m.mu.Lock()
		r.waiters--
		m.mu.Unlock()
	}()

	timer := time.NewTimer(timeout)
	defer timer.Stop()
	select {
	case <-done:
		return m.snapshot(r), nil
	case <-timer.C:
		return m.snapshot(r), nil
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

func (m *JobManager) List() []*Job {
	m.mu.Lock()
	defer m.mu.Unlock()
	out := make([]*Job, 0, len(m.jobs))
	for _, r := range m.jobs {
		out = append(out, copyJob(r.job))
	}
	sort.Slice(out, func(i, j int) bool { return out[i].CreatedAt.After(out[j].CreatedAt) })
	return out
}

// ListPage returns a newest-first page and whether more jobs remain after it.
func (m *JobManager) ListPage(limit, offset int) ([]*Job, bool) {
	m.mu.Lock()
	defer m.mu.Unlock()

	if limit <= 0 {
		return []*Job{}, offset < len(m.jobs)
	}
	ordered := make([]*Job, 0, len(m.jobs))
	for _, r := range m.jobs {
		ordered = append(ordered, r.job)
	}
	sort.Slice(ordered, func(i, j int) bool { return ordered[i].CreatedAt.After(ordered[j].CreatedAt) })
	if offset < 0 {
		offset = 0
	}
	if offset >= len(ordered) {
		return []*Job{}, false
	}
	end := offset + limit
	if end > len(ordered) {
		end = len(ordered)
	}
	out := make([]*Job, end-offset)
	for i := offset; i < end; i++ {
		out[i-offset] = copyJob(ordered[i])
	}
	return out, end < len(ordered)
}

func (m *JobManager) Cancel(id string) (*Job, error) {
	m.mu.Lock()
	r := m.jobs[id]
	if r == nil {
		m.mu.Unlock()
		return nil, os.ErrNotExist
	}
	if r.job.State == JobQueued {
		r.job.State = JobCancelled
		now := time.Now().UTC()
		r.job.FinishedAt = &now
		_ = m.persistLocked(r.job)
		m.completeLocked(r)
		m.mu.Unlock()
		return copyJob(r.job), nil
	}
	if r.job.State != JobRunning && r.job.State != JobCancellationRequested {
		j := copyJob(r.job)
		m.mu.Unlock()
		return j, nil
	}
	r.job.State = JobCancellationRequested
	if !r.isRun || r.adopted {
		_ = m.persistLocked(r.job) // a run that has not been adopted is not on disk
	}
	// Cancelling the context sends SIGTERM to the process group, then SIGKILL
	// after the grace period (see configureProcessTree).
	if r.cancel != nil {
		r.cancel()
	}
	done := r.done
	m.mu.Unlock()
	<-done
	return m.snapshot(r), nil
}

// Cleanup expires finished jobs that are past retention, and removes jobs that
// have been expired for another retention period. The summary of an expired job
// stays for that long, so a caller can tell "expired" from "unknown id".
func (m *JobManager) Cleanup() (expired, removed int, err error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	now := time.Now()
	cutoff := now.Add(-m.cfg.Jobs.Retention)
	removeBefore := now.Add(-2 * m.cfg.Jobs.Retention)
	for id, r := range m.jobs {
		if r.job.FinishedAt == nil {
			continue
		}
		switch {
		case r.job.State == JobExpired && r.job.FinishedAt.Before(removeBefore):
			if m.root != "" {
				_ = os.Remove(filepath.Join(m.root, id+".json"))
			}
			delete(m.jobs, id)
			removed++
		case r.job.State != JobExpired && r.job.FinishedAt.Before(cutoff):
			r.job.State = JobExpired
			r.job.Stdout, r.job.Stderr = "", ""
			r.job.StdoutCut, r.job.StderrCut = false, false
			if err := m.persistLocked(r.job); err != nil {
				return expired, removed, err
			}
			expired++
		}
	}
	return expired, removed, nil
}
func (m *JobManager) Shutdown() {
	m.mu.Lock()
	if m.closed {
		m.mu.Unlock()
		return
	}
	m.closed = true
	ids := make([]string, 0)
	for id, r := range m.jobs {
		if r.job.State == JobRunning || r.job.State == JobCancellationRequested {
			ids = append(ids, id)
		}
	}
	// Jobs that never started are cancelled, not left queued: nothing may start
	// while weir is going away.
	now := time.Now().UTC()
	for _, id := range m.pending {
		if r := m.jobs[id]; r != nil && r.job.State == JobQueued {
			r.job.State, r.job.FinishedAt = JobCancelled, &now
			r.job.TerminalError = "weir shut down before the job started"
			_ = m.persistLocked(r.job)
			m.completeLocked(r)
		}
	}
	m.pending = nil
	m.mu.Unlock()
	var wg sync.WaitGroup
	for _, id := range ids {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, _ = m.Cancel(id)
		}()
	}
	wg.Wait()
	m.baseCancel()
	m.releaseOwnership()
}

// releaseOwnership drops the lock that tells other weirs this one is alive.
func (m *JobManager) releaseOwnership() {
	if m.lock == nil {
		return
	}
	_ = os.Remove(m.lock.Name())
	_ = m.lock.Close()
	m.lock = nil
}

func (m *JobManager) persistLocked(job *Job) error {
	if m.root == "" {
		return nil
	}
	// A job file records what happened, never what was printed. Output belongs to
	// the log store, or, with stored output off, to memory alone, so that turning
	// storage off keeps output off the disk.
	disk := *job
	disk.Stdout, disk.Stderr = "", ""
	data, err := json.MarshalIndent(&disk, "", "  ")
	if err != nil {
		return err
	}
	tmp := filepath.Join(m.root, job.ID+".tmp")
	target := filepath.Join(m.root, job.ID+".json")
	if err := os.WriteFile(tmp, data, 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, target)
}
func newJobID() (string, error) {
	var b [16]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "", err
	}
	return hex.EncodeToString(b[:]), nil
}
func copyEnv(in map[string]string) map[string]string {
	if len(in) == 0 {
		return nil
	}
	out := make(map[string]string, len(in))
	for k, v := range in {
		out[k] = v
	}
	return out
}
func envNames(in map[string]string) []string {
	if len(in) == 0 {
		return nil
	}
	out := make([]string, 0, len(in))
	for key := range in {
		out = append(out, key)
	}
	sort.Strings(out)
	return out
}

func copyJob(in *Job) *Job {
	out := *in
	out.Argv = append([]string(nil), in.Argv...)
	out.Env = append([]string(nil), in.Env...)
	return &out
}
