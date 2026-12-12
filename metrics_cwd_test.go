package main

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func metricsRecords(t *testing.T, dir string) []MetricsEvent {
	t.Helper()
	var out []MetricsEvent
	for _, line := range strings.Split(strings.TrimSpace(readMetrics(t, dir)), "\n") {
		var e MetricsEvent
		if err := json.Unmarshal([]byte(line), &e); err != nil {
			t.Fatalf("%v: %s", err, line)
		}
		out = append(out, e)
	}
	return out
}

// Every record says where the command ran, as an absolute directory, so the
// README's "run more than once in the same directory" query groups correctly.
func TestMetricsRecordTheDirectoryTheCommandRanIn(t *testing.T) {
	wd, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	metricsDir := t.TempDir()
	mc, err := NewMetricsCollector(metricsDir, time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	cfg := &Config{
		Commands: map[string]CommandConfig{"echo": {}},
		Deny:     map[string]bool{"sh": true},
		Defaults: DefaultConfig{Timeout: 10, MaxOutputLines: 100, MaxOutputBytes: 1 << 20, MaxStreamBytes: 1 << 20},
		Jobs:     JobConfig{Dir: t.TempDir(), MaxConcurrent: 1, LogBytes: 1024},
	}
	s := NewServer(cfg, "test", mc)
	abs := t.TempDir()
	call(t, s, "run", map[string]any{"command": "echo omitted"})
	call(t, s, "run", map[string]any{"command": "echo relative", "cwd": "testdata/../."})
	call(t, s, "run", map[string]any{"command": "echo absolute", "cwd": abs})
	call(t, s, "run", map[string]any{"command": "echo a || echo b"}) // refused
	call(t, s, "run", map[string]any{"command": "sh -c x"})          // denied
	mc.Close()

	want := []struct{ cwd, requested string }{
		{wd, ""}, {wd, "testdata/../."}, {abs, abs}, {wd, ""}, {wd, ""},
	}
	got := metricsRecords(t, metricsDir)
	if len(got) != len(want) {
		t.Fatalf("got %d records, want %d", len(got), len(want))
	}
	for i, w := range want {
		if got[i].Cwd != w.cwd || got[i].CwdRequested != w.requested {
			t.Errorf("record %d (%s): cwd=%q cwd_requested=%q, want %q and %q", i, got[i].Command, got[i].Cwd, got[i].CwdRequested, w.cwd, w.requested)
		}
	}
}

// A cd translated from the command is part of where it ran.
func TestMetricsRecordATranslatedCdAsTheDirectory(t *testing.T) {
	metricsDir := t.TempDir()
	mc, err := NewMetricsCollector(metricsDir, time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	cfg := &Config{
		Commands: map[string]CommandConfig{"echo": {}},
		Defaults: DefaultConfig{Timeout: 10, MaxOutputLines: 100, MaxOutputBytes: 1 << 20, MaxStreamBytes: 1 << 20},
		Jobs:     JobConfig{Dir: t.TempDir(), MaxConcurrent: 1, LogBytes: 1024},
	}
	s := NewServer(cfg, "test", mc)
	base := t.TempDir()
	if err := os.Mkdir(filepath.Join(base, "sub"), 0o700); err != nil {
		t.Fatal(err)
	}
	call(t, s, "run", map[string]any{"command": "cd sub && echo hi", "cwd": base})
	mc.Close()
	got := metricsRecords(t, metricsDir)
	if len(got) != 1 || got[0].Cwd != filepath.Join(base, "sub") {
		t.Fatalf("the record should name the directory after cd: %+v", got)
	}
}

func TestJobsRecordTheDirectoryTheyRunIn(t *testing.T) {
	wd, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	s := translationServer(t)
	j, err := s.jobs.Start("echo hi", "", nil, nil, "test")
	if err != nil {
		t.Fatal(err)
	}
	waitJob(t, s.jobs, j.ID) // let it finish before its log directory is removed
	if j.Cwd != wd {
		t.Fatalf("a job started without cwd should record weir's directory %q, got %q", wd, j.Cwd)
	}
}
