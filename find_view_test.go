package main

import (
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
)

func findViewServer(t *testing.T, logs bool) *Server {
	t.Helper()
	cfg := &Config{
		AllowAny: true,
		Deny:     map[string]bool{"bash": true},
		Defaults: DefaultConfig{Timeout: 10, MaxOutputLines: 1000, MaxOutputBytes: 1 << 20, MaxStreamBytes: 1 << 20, MaxFindResults: 1000, ViewLines: 40, ViewBytes: 4096},
		Jobs:     JobConfig{Dir: t.TempDir(), MaxConcurrent: 1, LogBytes: 4096},
	}
	if logs {
		cfg.Logs = LogStoreConfig{Root: t.TempDir(), BudgetBytes: 1 << 30}
	}
	return NewServer(cfg, "test", nil)
}

func makeFiles(t *testing.T, n int) string {
	t.Helper()
	dir := t.TempDir()
	for i := 0; i < n; i++ {
		if err := os.WriteFile(filepath.Join(dir, fmt.Sprintf("file-%04d.txt", i)), nil, 0o644); err != nil {
			t.Fatal(err)
		}
	}
	return dir
}

// A long result is a bounded view, and the whole list is stored.
func TestFindShowsABoundedViewOfALongResult(t *testing.T) {
	s := findViewServer(t, true)
	dir := makeFiles(t, 300)
	text, isErr := call(t, s, "find", map[string]any{"path": dir, "type": "f"})
	if isErr {
		t.Fatal(text)
	}
	if n := strings.Count(text, "file-"); n == 0 || n > 45 {
		t.Fatalf("%d paths shown, want a view of about 40:\n%s", n, text)
	}
	if !strings.Contains(text, "--- 300 matches\n") || !strings.Contains(text, "lines omitted: log_query") {
		t.Fatalf("want the count and the omission marker:\n%s", text)
	}
	m := regexp.MustCompile(`full_output=log_query \{"id":"(\w+)"\} \(300 lines`).FindStringSubmatch(text)
	if m == nil {
		t.Fatalf("want the pointer to the stored list:\n%s", text)
	}
	stored, isErr := call(t, s, "log_query", map[string]any{"id": m[1], "grep": "file-0150"})
	if isErr || !strings.Contains(stored, filepath.Join(dir, "file-0150.txt")) {
		t.Fatalf("the stored list should hold every path: %s", stored)
	}
}

// A short result is returned whole, as before.
func TestFindReturnsAShortResultWhole(t *testing.T) {
	s := findViewServer(t, true)
	dir := makeFiles(t, 3)
	text, _ := call(t, s, "find", map[string]any{"path": dir, "type": "f"})
	if strings.Count(text, "file-") != 3 || !strings.Contains(text, "--- 3 matches") || strings.Contains(text, "log_query") {
		t.Fatalf("got %s", text)
	}
}

// A search that stopped at max_find_results says so.
func TestFindViewSaysWhenTheSearchStoppedAtItsLimit(t *testing.T) {
	s := findViewServer(t, true)
	s.config.Defaults.MaxFindResults = 100
	dir := makeFiles(t, 150)
	text, _ := call(t, s, "find", map[string]any{"path": dir, "type": "f"})
	if !strings.Contains(text, "--- 100 matches; the search stopped there, at its limit of 100 results") {
		t.Fatalf("got %s", text)
	}
}

// Without a log store there is nowhere to keep the rest, so the list is
// returned up to the response limit, as before.
func TestFindWithoutLogsKeepsTheWholeList(t *testing.T) {
	s := findViewServer(t, false)
	dir := makeFiles(t, 300)
	text, _ := call(t, s, "find", map[string]any{"path": dir, "type": "f"})
	if strings.Count(text, "file-") != 300 || strings.Contains(text, "log_query") {
		t.Fatalf("want all 300 paths, got %d", strings.Count(text, "file-"))
	}
}
