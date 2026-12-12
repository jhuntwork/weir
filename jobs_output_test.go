package main

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func rawJobFile(t *testing.T, dir, id string) string {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(dir, id+".json"))
	if err != nil {
		t.Fatal(err)
	}
	return string(data)
}

// With stored output off, nothing the job printed may reach the disk. Job files
// used to hold up to a megabyte of stdout and stderr each, which made
// --log-dir off leak through them.
func TestJobFileNeverHoldsOutput(t *testing.T) {
	dir := t.TempDir()
	m, err := NewJobManager(jobsConfigAt(dir))
	if err != nil {
		t.Fatal(err)
	}
	j, err := m.Start(`sh -c 'echo $((6*7))-printed; echo $((6*8))-warned >&2'`, "", nil, nil, "test")
	if err != nil {
		t.Fatal(err)
	}
	done := waitJob(t, m, j.ID)
	raw := rawJobFile(t, dir, j.ID)
	if strings.Contains(raw, "42-printed") || strings.Contains(raw, "48-warned") {
		t.Fatalf("the job file holds output:\n%s", raw)
	}
	if !strings.Contains(done.Stdout, "42-printed") {
		t.Fatalf("the output should stay available in memory while weir runs: %q", done.Stdout)
	}
}

// With stored output on, the log is the one copy.
func TestJobWithAStoredLogKeepsNoOtherCopy(t *testing.T) {
	s := newLoggedServer(t, nil)
	j, err := s.jobs.Start(`sh -c 'echo $((6*7))-printed'`, "", nil, nil, "test")
	if err != nil {
		t.Fatal(err)
	}
	waitJob(t, s.jobs, j.ID)
	s.jobs.mu.Lock()
	inMemory := s.jobs.jobs[j.ID].job.Stdout
	s.jobs.mu.Unlock()
	if inMemory != "" {
		t.Fatalf("the output is in the log store and should not also sit in the job record: %q", inMemory)
	}
	if raw := rawJobFile(t, s.config.Jobs.Dir, j.ID); strings.Contains(raw, "42-printed") {
		t.Fatalf("the job file holds output:\n%s", raw)
	}
	text, isErr := call(t, s, "job_logs", map[string]any{"id": j.ID})
	if isErr || !strings.Contains(text, "42-printed") {
		t.Fatalf("job_logs should read the stored log: isErr=%v %q", isErr, text)
	}
}

func TestJobLogsAfterARestartReadTheStoredLog(t *testing.T) {
	cfg := func() *Config {
		return &Config{
			Commands: map[string]CommandConfig{"sh": {}},
			Defaults: DefaultConfig{Timeout: 10, MaxOutputLines: 1000, MaxOutputBytes: 1 << 20, MaxStreamBytes: 1 << 20},
			Jobs:     JobConfig{Dir: dirOnce(t, "jobs"), MaxConcurrent: 2, LogBytes: 256, Retention: time.Hour},
			Logs:     LogStoreConfig{Root: dirOnce(t, "logs"), BudgetBytes: 1 << 30},
		}
	}
	first := NewServer(cfg(), "test", nil)
	j, err := first.jobs.Start(`sh -c 'echo $((6*7))-before-restart'`, "", nil, nil, "test")
	if err != nil {
		t.Fatal(err)
	}
	waitJob(t, first.jobs, j.ID)
	first.jobs.Shutdown()

	second := NewServer(cfg(), "test", nil) // the same directories, a new process
	text, isErr := call(t, second, "job_logs", map[string]any{"id": j.ID})
	if isErr || !strings.Contains(text, "42-before-restart") {
		t.Fatalf("after a restart the output should come from the stored log: isErr=%v %q", isErr, text)
	}
}

var dirsByName = map[string]string{}

// dirOnce returns the same directory every time it is asked for a name within a
// test, so two servers can share one.
func dirOnce(t *testing.T, name string) string {
	key := t.Name() + "/" + name
	if d, ok := dirsByName[key]; ok {
		return d
	}
	d := t.TempDir()
	dirsByName[key] = d
	return d
}

func writeFinishedJob(t *testing.T, dir, id string, state JobState, finished time.Time) {
	t.Helper()
	j := Job{ID: id, State: state, Command: "sh", CreatedAt: finished.Add(-time.Minute), FinishedAt: &finished}
	data, err := json.Marshal(j)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, id+".json"), data, 0o600); err != nil {
		t.Fatal(err)
	}
}

// Job files were never deleted. An expired summary is kept for one more
// retention period, so a caller can tell "expired" from "unknown", and is then
// removed.
func TestCleanupExpiresThenRemovesJobs(t *testing.T) {
	dir := t.TempDir() // retention is one hour
	now := time.Now().UTC()
	writeFinishedJob(t, dir, "aaaa0001", JobSucceeded, now.Add(-90*time.Minute)) // past retention: expire
	writeFinishedJob(t, dir, "aaaa0002", JobExpired, now.Add(-3*time.Hour))      // expired long ago: remove
	writeFinishedJob(t, dir, "aaaa0003", JobSucceeded, now.Add(-5*time.Minute))  // recent: keep
	writeFinishedJob(t, dir, "aaaa0004", JobExpired, now.Add(-90*time.Minute))   // expired recently: keep the summary
	m, err := NewJobManager(jobsConfigAt(dir))
	if err != nil {
		t.Fatal(err)
	}
	defer m.Shutdown()
	expired, removed, err := m.Cleanup()
	if err != nil {
		t.Fatal(err)
	}
	if expired != 1 || removed != 1 {
		t.Fatalf("expired=%d removed=%d, want 1 and 1", expired, removed)
	}
	if got, err := m.Get("aaaa0001"); err != nil || got.State != JobExpired {
		t.Errorf("aaaa0001 should now be an expired summary: %v %+v", err, got)
	}
	if _, err := m.Get("aaaa0002"); err == nil {
		t.Error("aaaa0002 was expired long ago and should be gone")
	}
	if _, err := os.Stat(filepath.Join(dir, "aaaa0002.json")); err == nil {
		t.Error("its file should be removed")
	}
	for _, id := range []string{"aaaa0003", "aaaa0004"} {
		if _, err := m.Get(id); err != nil {
			t.Errorf("%s should be kept: %v", id, err)
		}
	}
}

// Cleanup runs when the server starts, not only when someone asks for it.
func TestServerCleansUpOldJobFilesOnStart(t *testing.T) {
	dir := t.TempDir()
	writeFinishedJob(t, dir, "bbbb0001", JobExpired, time.Now().UTC().Add(-5*time.Hour))
	cfg := jobsConfigAt(dir)
	cfg.Jobs.Retention = time.Hour
	startTestServerWith(t, cfg)
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if _, err := os.Stat(filepath.Join(dir, "bbbb0001.json")); err != nil {
			return
		}
		time.Sleep(50 * time.Millisecond)
	}
	t.Fatal("an old expired job file was not removed after the server started")
}
