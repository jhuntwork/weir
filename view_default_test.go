package main

import (
	"strings"
	"testing"
)

func defaultServer(t *testing.T) *Server {
	t.Helper()
	cfg, _, err := parseArgs([]string{"--run-allow", "seq", "--log-dir", t.TempDir(), "--metrics-dir", t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	cfg.Jobs.Dir = t.TempDir()
	return NewServer(cfg, "test", nil)
}

// A follow-up call costs a whole round trip. When the output is small enough
// that showing it costs less, show it, with nothing marked as omitted. A real
// run of this size sent an agent back for a line it already had.
func TestWithDefaultsASmallOutputComesBackWhole(t *testing.T) {
	s := defaultServer(t)
	text, isErr := call(t, s, "run", map[string]any{"command": "seq 1 90", "cwd": t.TempDir()})
	if isErr || strings.Contains(text, "omitted") || !strings.HasPrefix(text, "1\n2\n") || !strings.Contains(text, "\n90\n") {
		t.Fatalf("90 short lines should come back whole: isErr=%v\n%.400s", isErr, text)
	}
}

func TestWithDefaultsAHugeOutputIsStillBounded(t *testing.T) {
	s := defaultServer(t)
	text, _ := call(t, s, "run", map[string]any{"command": "seq 1 100000", "cwd": t.TempDir()})
	if len(text) > 12<<10 || !strings.Contains(text, "omitted") || !strings.Contains(text, "log_query") {
		t.Fatalf("a huge output should be bounded, with the call for the rest: %d bytes\n%.300s", len(text), text)
	}
}
