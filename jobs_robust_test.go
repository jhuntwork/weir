package main

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func jobsConfigAt(dir string) *Config {
	return &Config{
		Commands: map[string]CommandConfig{"sh": {}},
		Defaults: DefaultConfig{Timeout: 30, MaxOutputBytes: 1024},
		Jobs:     JobConfig{Dir: dir, MaxConcurrent: 1, LogBytes: 256, Retention: time.Hour},
	}
}

func writeJobFile(t *testing.T, dir string, j Job) {
	t.Helper()
	data, err := json.Marshal(j)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, j.ID+".json"), data, 0o600); err != nil {
		t.Fatal(err)
	}
}

func readJobState(t *testing.T, dir, id string) JobState {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(dir, id+".json"))
	if err != nil {
		t.Fatal(err)
	}
	var j Job
	if err := json.Unmarshal(data, &j); err != nil {
		t.Fatal(err)
	}
	return j.State
}

// One unreadable file must not stop weir from starting.
func TestCorruptJobFileDoesNotStopWeir(t *testing.T) {
	dir := t.TempDir()
	now := time.Now().UTC()
	writeJobFile(t, dir, Job{ID: "aaaa0001", State: JobSucceeded, Command: "sh", CreatedAt: now, FinishedAt: &now})
	if err := os.WriteFile(filepath.Join(dir, "deadbeef.json"), []byte("{not json"), 0o600); err != nil {
		t.Fatal(err)
	}
	m, err := NewJobManager(jobsConfigAt(dir))
	if err != nil {
		t.Fatalf("a corrupt job file stopped the job manager: %v", err)
	}
	if _, err := m.Get("aaaa0001"); err != nil {
		t.Fatalf("the readable job should still be loaded: %v", err)
	}
	if _, err := os.Stat(filepath.Join(dir, "deadbeef.json.corrupt")); err != nil {
		t.Fatalf("the bad file should be set aside, not parsed again at every start: %v", err)
	}
}

func TestServerStartsWhenTheJobsDirectoryIsUnusable(t *testing.T) {
	blocker := filepath.Join(t.TempDir(), "file")
	if err := os.WriteFile(blocker, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg := jobsConfigAt(filepath.Join(blocker, "jobs")) // a directory under a regular file
	s := NewServer(cfg, "test", nil)                    // must not panic
	j, err := s.jobs.Start(`sh -c "echo hi"`, "", nil, nil, "test")
	if err != nil {
		t.Fatal(err)
	}
	done, err := s.jobs.Wait(t.Context(), j.ID, 10*time.Second)
	if err != nil || done.State != JobSucceeded {
		t.Fatalf("jobs should still work without persistence: %v %+v", err, done)
	}
}

// Recording a job is bookkeeping. If it fails, the job still runs, and the
// caller is told it started, so a retry cannot run it twice.
func TestJobStartStillRunsWhenItCannotBeRecorded(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "jobs")
	m, err := NewJobManager(jobsConfigAt(dir))
	if err != nil {
		t.Fatal(err)
	}
	if err := os.RemoveAll(dir); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(dir, []byte("not a directory"), 0o600); err != nil {
		t.Fatal(err)
	}
	j, err := m.Start(`sh -c "echo ran"`, "", nil, nil, "test")
	if err != nil {
		t.Fatalf("Start must not fail over bookkeeping: %v", err)
	}
	done, err := m.Wait(t.Context(), j.ID, 10*time.Second)
	if err != nil || done.State != JobSucceeded || !strings.Contains(done.Stdout, "ran") {
		t.Fatalf("the job should have run: %v %+v", err, done)
	}
}

func TestShutdownDoesNotStartQueuedJobs(t *testing.T) {
	dir := t.TempDir()
	work := t.TempDir()
	m, err := NewJobManager(jobsConfigAt(dir)) // one job at a time
	if err != nil {
		t.Fatal(err)
	}
	running, err := m.Start(`sh -c "echo up; sleep 30"`, work, nil, intp(0), "test")
	if err != nil {
		t.Fatal(err)
	}
	queued, err := m.Start(`sh -c "echo started > marker.txt"`, work, nil, nil, "test")
	if err != nil {
		t.Fatal(err)
	}
	waitForStdout(t, m, running.ID, "up")
	m.Shutdown()

	time.Sleep(300 * time.Millisecond)
	if markerExists(work) {
		t.Fatal("a queued job was started while weir was shutting down")
	}
	q, err := m.Get(queued.ID)
	if err != nil {
		t.Fatal(err)
	}
	if q.State != JobCancelled || !strings.Contains(q.TerminalError, "shut down") {
		t.Fatalf("queued job state=%s err=%q, want cancelled by shutdown", q.State, q.TerminalError)
	}
	if got := readJobState(t, dir, queued.ID); got != JobCancelled {
		t.Fatalf("the record on disk says %s", got)
	}
}

func TestFinishedJobReleasesItsBuffers(t *testing.T) {
	m := testJobs(t, 1)
	j, err := m.Start(`sh -c "echo kept"`, "", nil, nil, "test")
	if err != nil {
		t.Fatal(err)
	}
	waitJob(t, m, j.ID)
	m.mu.Lock()
	r := m.jobs[j.ID]
	released := r.runlog == nil && r.stdout == nil && r.stderr == nil && r.cmd == nil
	m.mu.Unlock()
	if !released {
		t.Fatal("a finished job still holds its capture buffers and recorder")
	}
	got, err := m.Get(j.ID)
	if err != nil || !strings.Contains(got.Stdout, "kept") {
		t.Fatalf("the output must survive in the job record: %v %+v", err, got)
	}
}

// Wren and pi may each run a weir that shares one jobs directory.
func TestSecondWeirDoesNotInterruptTheFirstOnesJobs(t *testing.T) {
	dir := t.TempDir()
	first, err := NewJobManager(jobsConfigAt(dir))
	if err != nil {
		t.Fatal(err)
	}
	j, err := first.Start(`sh -c "echo up; sleep 30"`, "", nil, intp(0), "test")
	if err != nil {
		t.Fatal(err)
	}
	waitForStdout(t, first, j.ID, "up")

	second, err := NewJobManager(jobsConfigAt(dir)) // a second weir starts
	if err != nil {
		t.Fatal(err)
	}
	if got := readJobState(t, dir, j.ID); got != JobRunning {
		t.Fatalf("the first weir's live job was rewritten as %s", got)
	}
	if _, err := second.Get(j.ID); err == nil {
		t.Fatal("the second weir should not list a job it does not own and cannot cancel")
	}
	first.Shutdown()
	second.Shutdown()
}

func TestJobsOfADeadOwnerAreMarkedInterrupted(t *testing.T) {
	dir := t.TempDir()
	now := time.Now().UTC()
	writeJobFile(t, dir, Job{ID: "bbbb0001", State: JobRunning, Command: "sh", CreatedAt: now, StartedAt: &now, OwnerID: "ghost000"})
	writeJobFile(t, dir, Job{ID: "bbbb0002", State: JobQueued, Command: "sh", CreatedAt: now}) // from before owners existed
	m, err := NewJobManager(jobsConfigAt(dir))
	if err != nil {
		t.Fatal(err)
	}
	defer m.Shutdown()
	for _, id := range []string{"bbbb0001", "bbbb0002"} {
		j, err := m.Get(id)
		if err != nil {
			t.Fatal(err)
		}
		if j.State != JobInterrupted {
			t.Errorf("%s state = %s, want interrupted", id, j.State)
		}
	}
}

func TestOwnerLockIsRemovedOnShutdown(t *testing.T) {
	dir := t.TempDir()
	m, err := NewJobManager(jobsConfigAt(dir))
	if err != nil {
		t.Fatal(err)
	}
	locks, _ := filepath.Glob(filepath.Join(dir, ".owner-*.lock"))
	if len(locks) != 1 {
		t.Fatalf("expected one owner lock while running, got %v", locks)
	}
	m.Shutdown()
	locks, _ = filepath.Glob(filepath.Join(dir, ".owner-*.lock"))
	if len(locks) != 0 {
		t.Fatalf("the owner lock should be removed on shutdown, got %v", locks)
	}
}
