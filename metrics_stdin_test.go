package main

import (
	"os"
	"strings"
	"testing"
	"time"
)

// A run's record identifies its stdin by digest, so the same script run twice
// can be told from two scripts with the same command text, and stdin itself,
// which can hold secrets, is not kept.
func TestMetricsIdentifyStdinWithoutKeepingIt(t *testing.T) {
	metricsDir := t.TempDir()
	mc, err := NewMetricsCollector(metricsDir, time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	cfg := &Config{
		AllowAny: true,
		Deny:     map[string]bool{"bash": true},
		Defaults: DefaultConfig{Timeout: 10, MaxOutputLines: 1000, MaxOutputBytes: 1 << 20, MaxStreamBytes: 1 << 20},
		Jobs:     JobConfig{Dir: t.TempDir(), MaxConcurrent: 1, LogBytes: 4096},
	}
	s := NewServer(cfg, "test", mc)
	dir := t.TempDir()
	call(t, s, "run", map[string]any{"command": "cat", "cwd": dir, "stdin": "secret-one\n"})
	call(t, s, "run", map[string]any{"command": "cat", "cwd": dir, "stdin": "secret-one\n"})
	call(t, s, "run", map[string]any{"command": "cat", "cwd": dir, "stdin": "secret-two\n"})
	call(t, s, "run", map[string]any{"command": "cat <<EOF\nheredoc\nEOF", "cwd": dir})
	call(t, s, "run", map[string]any{"command": "echo none", "cwd": dir})
	mc.Close()

	raw, err := os.ReadFile(metricsDir + "/" + time.Now().UTC().Format("2006-01-02") + ".jsonl")
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(raw), "secret-") {
		t.Fatal("stdin must not be recorded")
	}
	got := metricsRecords(t, metricsDir)
	if len(got) != 5 {
		t.Fatalf("got %d records", len(got))
	}
	one, again, two, heredoc, none := got[0], got[1], got[2], got[3], got[4]
	if len(one.StdinSHA256) != 16 || one.StdinBytes != len("secret-one\n") {
		t.Fatalf("want a 16-digit digest and the size: %+v", one)
	}
	if again.StdinSHA256 != one.StdinSHA256 || two.StdinSHA256 == one.StdinSHA256 {
		t.Errorf("same stdin, same digest; different stdin, different digest: %q %q %q", one.StdinSHA256, again.StdinSHA256, two.StdinSHA256)
	}
	if heredoc.StdinSHA256 == "" || heredoc.StdinBytes != len("heredoc\n") {
		t.Errorf("a here-document is stdin too: %+v", heredoc)
	}
	if none.StdinSHA256 != "" || none.StdinBytes != 0 {
		t.Errorf("no stdin, no digest: %+v", none)
	}
}
