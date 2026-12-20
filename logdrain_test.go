package main

import (
	"strings"
	"testing"
	"time"
)

func newDrainServer(t *testing.T, streamBytes int) *Server {
	t.Helper()
	return newLoggedServer(t, func(c *Config) {
		c.Defaults.MaxStreamBytes = streamBytes
		c.Defaults.ViewLines = 40
		c.Defaults.ViewBytes = 4096
	})
}

// A response budget is no reason to kill a command. With a log behind the
// response, output past the stream budget is stored and the command finishes.
func TestRunKeepsRunningPastTheStreamBudgetWhenLogged(t *testing.T) {
	s := newDrainServer(t, 1000)
	text, isErr := runSh(t, s, "seq 1 100000", nil)
	if isErr {
		t.Fatalf("unfiltered output should not fail on the stream budget: %q", text)
	}
	e := onlyLog(t, s)
	if e.Lines != 100000 || e.ExitCode != 0 || e.Failed {
		t.Fatalf("stored lines=%d exit=%d failed=%v, want the whole run", e.Lines, e.ExitCode, e.Failed)
	}
	if !strings.Contains(text, "[... ") || !strings.Contains(text, "\n100000\n") {
		t.Fatalf("response should show the start and the end: %.200q", text)
	}
}

func TestRunFilterBeyondTheStreamBudgetLetsTheCommandFinish(t *testing.T) {
	s := newDrainServer(t, 1000)
	text, isErr := runSh(t, s, "seq 1 20000; sleep 0.3; echo finished >&2", map[string]any{
		"filters": []map[string]string{{"type": "sort", "expr": "numeric"}},
	})
	if !isErr {
		t.Fatalf("a buffered filter that cannot hold the output must fail, got %q", text)
	}
	e := onlyLog(t, s)
	if e.Failed || e.ExitCode != 0 {
		t.Fatalf("the command succeeded, but failed=%v exit=%d", e.Failed, e.ExitCode)
	}
	if e.Lines != 20001 {
		t.Fatalf("stored %d lines, want 20001 (all stdout plus the stderr line)", e.Lines)
	}
	if got := readLog(t, s.logs, e.ID); !strings.HasSuffix(got, "[stderr] finished\n") {
		t.Fatalf("the command must have run to completion, log ends %q", got[len(got)-40:])
	}
	for _, want := range []string{"stream budget", "was not stopped", "exit code 0", e.ID} {
		if !strings.Contains(text, want) {
			t.Errorf("error should mention %q: %q", want, text)
		}
	}
}

func TestRunUnlimitedResponseStillHonorsTheStreamBudget(t *testing.T) {
	s := newDrainServer(t, 1000)
	// With no byte limit the collector would hold everything, so the budget applies.
	text, isErr := runSh(t, s, "seq 1 100000", map[string]any{"max_bytes": 0, "max_lines": 0})
	if !isErr || !strings.Contains(text, "stream budget") {
		t.Fatalf("an unlimited response must still respect the stream budget: %q", text)
	}
	if e := onlyLog(t, s); e.Lines != 100000 {
		t.Fatalf("the command should still have finished, stored %d lines", e.Lines)
	}
}

func TestRunStreamBudgetStillStopsTheCommandWithoutALog(t *testing.T) {
	cfg := &Config{
		Commands: map[string]CommandConfig{"sh": {}},
		Defaults: DefaultConfig{Timeout: 10, MaxOutputLines: 1000, MaxOutputBytes: 1 << 20, MaxStreamBytes: 1000},
		Jobs:     JobConfig{Dir: t.TempDir(), MaxConcurrent: 1, LogBytes: 1024},
	}
	s := NewServer(cfg, "test", nil)
	text, isErr := call(t, s, "run", map[string]any{"command": `sh -c "seq 1 100000"`, "cwd": t.TempDir()})
	if !isErr || !strings.Contains(text, "narrow the command or filter earlier") {
		t.Fatalf("without a log the old behavior must remain: %q", text)
	}
}

func TestRunDrainEndsAtTheTimeout(t *testing.T) {
	t.Parallel()
	s := newDrainServer(t, 1000)
	start := time.Now()
	text, isErr := runSh(t, s, "seq 1 10000; exec sleep 10", map[string]any{
		"timeout": 1,
		"filters": []map[string]string{{"type": "sort", "expr": ""}},
	})
	if elapsed := time.Since(start); elapsed > 8*time.Second {
		t.Fatalf("an endless command kept running for %s after the timeout", elapsed)
	}
	if !isErr || !strings.Contains(text, "timed out") {
		t.Fatalf("expected a timeout message, got %q", text)
	}
	e := onlyLog(t, s)
	if !e.Failed {
		t.Fatal("a timed out command should be stored as failed")
	}
}
