package main

import (
	"strings"
	"testing"
	"time"
)

func intp(n int) *int { return &n }

func jobsWithDefaultTimeout(t *testing.T, seconds int) *JobManager {
	t.Helper()
	m, err := NewJobManager(&Config{
		Commands: map[string]CommandConfig{"sh": {}},
		Defaults: DefaultConfig{Timeout: seconds, MaxOutputBytes: 1024},
		Jobs:     JobConfig{Dir: t.TempDir(), MaxConcurrent: 2, LogBytes: 64, Retention: time.Hour},
	})
	if err != nil {
		t.Fatal(err)
	}
	return m
}

func TestJobStartOmittedTimeoutInheritsTheDefault(t *testing.T) {
	m := jobsWithDefaultTimeout(t, 7)
	j, err := m.Start(`sh -c "true"`, "", nil, nil, "test")
	if err != nil {
		t.Fatal(err)
	}
	if j.TimeoutSeconds != 7 {
		t.Fatalf("TimeoutSeconds = %d, want the configured default 7", j.TimeoutSeconds)
	}
}

// A job that must outlive the default is exactly what job_start is for.
func TestJobStartZeroTimeoutMeansNoLimit(t *testing.T) {
	t.Parallel()
	m := jobsWithDefaultTimeout(t, 1)
	j, err := m.Start(`sh -c "sleep 2; echo survived"`, "", nil, intp(0), "test")
	if err != nil {
		t.Fatal(err)
	}
	if j.TimeoutSeconds != 0 {
		t.Fatalf("TimeoutSeconds = %d, want 0 (no limit)", j.TimeoutSeconds)
	}
	done, err := m.Wait(t.Context(), j.ID, 10*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	if done.State != JobSucceeded || !strings.Contains(done.Stdout, "survived") {
		t.Fatalf("a job with no limit was stopped at the 1 s default: state=%s err=%q", done.State, done.TerminalError)
	}
}

func TestJobStartExplicitTimeoutIsHonored(t *testing.T) {
	t.Parallel()
	m := jobsWithDefaultTimeout(t, 60)
	j, err := m.Start(`sh -c "sleep 10"`, "", nil, intp(1), "test")
	if err != nil {
		t.Fatal(err)
	}
	done, err := m.Wait(t.Context(), j.ID, 10*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	if done.State != JobFailed || !strings.Contains(done.TerminalError, "timed out") {
		t.Fatalf("state=%s err=%q, want a timeout", done.State, done.TerminalError)
	}
}

func TestJobStartRejectsNegativeTimeout(t *testing.T) {
	m := jobsWithDefaultTimeout(t, 60)
	if _, err := m.Start(`sh -c "true"`, "", nil, intp(-1), "test"); err == nil || !strings.Contains(err.Error(), "timeout") {
		t.Fatalf("a negative timeout must be rejected, got %v", err)
	}
}

// The handler must tell "not given" from "0".
func TestJobStartToolDistinguishesMissingFromZero(t *testing.T) {
	s := newLoggedServer(t, nil) // default timeout 10
	missing, isErr := call(t, s, "job_start", map[string]any{"command": `sh -c "true"`})
	if isErr || !strings.Contains(missing, `"timeout_seconds":10`) {
		t.Fatalf("a missing timeout should inherit the default: %q", missing)
	}
	zero, isErr := call(t, s, "job_start", map[string]any{"command": `sh -c "true"`, "timeout": 0})
	if isErr || strings.Contains(zero, "timeout_seconds") {
		t.Fatalf("timeout 0 should mean no limit (no timeout_seconds): %q", zero)
	}
	text, isErr := call(t, s, "job_start", map[string]any{"command": `sh -c "true"`, "timeout": -5})
	if !isErr || !strings.Contains(text, "timeout") {
		t.Fatalf("a negative timeout should be an error: %q", text)
	}
}

func TestJobStartDescriptionSaysWhenToUseIt(t *testing.T) {
	s := newLoggedServer(t, nil)
	var desc string
	for _, tool := range s.tools {
		if tool.Name == "job_start" {
			desc = tool.Description
		}
	}
	for _, want := range []string{"longer", "timeout", "job_wait", "job_logs"} {
		if !strings.Contains(desc, want) {
			t.Errorf("job_start description should mention %q: %s", want, desc)
		}
	}
}

// A run that hits its timeout is stopped; the response must say how to run it
// without that limit.
func TestRunTimeoutNamesTheJobStartCall(t *testing.T) {
	t.Parallel()
	s := newLoggedServer(t, nil)
	text, _ := call(t, s, "run", map[string]any{"command": `sh -c 'sleep 5'`, "timeout": 1})
	for _, want := range []string{"timed out", "stopped", `job_start {"command":"sh -c 'sleep 5'","timeout":0}`} {
		if !strings.Contains(text, want) {
			t.Errorf("timeout response should contain %q:\n%s", want, text)
		}
	}
}
