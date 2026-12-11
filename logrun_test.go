package main

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
)

func newLoggedServer(t *testing.T, mutate func(*Config)) *Server {
	t.Helper()
	cfg := &Config{
		Commands: map[string]CommandConfig{"sh": {}},
		Defaults: DefaultConfig{Timeout: 10, MaxOutputLines: 1000, MaxOutputBytes: 1 << 20, MaxStreamBytes: 1 << 20, MaxFindResults: 100},
		Jobs:     JobConfig{Dir: t.TempDir(), MaxConcurrent: 2, LogBytes: 1024, Retention: 0},
		Logs:     LogStoreConfig{Root: t.TempDir(), BudgetBytes: 1 << 30},
	}
	if mutate != nil {
		mutate(cfg)
	}
	s := NewServer(cfg, "test", nil)
	if s.logs == nil {
		t.Fatal("server has no log store")
	}
	return s
}

func toolArgs(t *testing.T, m map[string]any) json.RawMessage {
	t.Helper()
	data, err := json.Marshal(m)
	if err != nil {
		t.Fatal(err)
	}
	return data
}

// call invokes a tool handler directly and returns its text and error flag.
func call(t *testing.T, s *Server, tool string, args map[string]any) (string, bool) {
	t.Helper()
	h, ok := s.handlers[tool]
	if !ok {
		t.Fatalf("tool %q is not registered", tool)
	}
	res := h(context.Background(), toolArgs(t, args))
	if res == nil || len(res.Content) == 0 {
		t.Fatalf("tool %q returned no content", tool)
	}
	return res.Content[0].Text, res.IsError
}

func runSh(t *testing.T, s *Server, script string, extra map[string]any) (string, bool) {
	t.Helper()
	args := map[string]any{"command": "sh -c " + shellQuote(script), "cwd": t.TempDir()}
	for k, v := range extra {
		args[k] = v
	}
	return call(t, s, "run", args)
}

func shellQuote(s string) string { return `"` + strings.ReplaceAll(s, `"`, `\"`) + `"` }

func onlyLog(t *testing.T, s *Server) LogListEntry {
	t.Helper()
	entries := s.logs.List("")
	if len(entries) != 1 {
		t.Fatalf("expected exactly one stored log, got %d", len(entries))
	}
	return entries[0]
}

func TestRunStoresStdoutAndStderrInOrder(t *testing.T) {
	s := newLoggedServer(t, nil)
	runSh(t, s, "echo out1; sleep 0.1; echo err1 >&2; sleep 0.1; echo out2", nil)
	e := onlyLog(t, s)
	if got, want := readLog(t, s.logs, e.ID), "out1\n[stderr] err1\nout2\n"; got != want {
		t.Fatalf("log = %q, want %q", got, want)
	}
	if e.Lines != 3 {
		t.Fatalf("Lines = %d, want 3", e.Lines)
	}
}

func TestRunClosesAnOpenStdoutLineBeforeStderr(t *testing.T) {
	s := newLoggedServer(t, nil)
	runSh(t, s, "printf partial; sleep 0.1; echo err >&2; sleep 0.1; echo rest", nil)
	e := onlyLog(t, s)
	if got, want := readLog(t, s.logs, e.ID), "partial\n[stderr] err\nrest\n"; got != want {
		t.Fatalf("log = %q, want %q", got, want)
	}
}

func TestRunStoresOutputWithoutTrailingNewline(t *testing.T) {
	s := newLoggedServer(t, nil)
	runSh(t, s, "printf abc", nil)
	e := onlyLog(t, s)
	if got := readLog(t, s.logs, e.ID); got != "abc\n" {
		t.Fatalf("log = %q, want a closed final line", got)
	}
}

func TestRunOmitsLogReferenceWhenOutputFits(t *testing.T) {
	s := newLoggedServer(t, nil)
	text, isErr := runSh(t, s, "echo hi", nil)
	if isErr {
		t.Fatal(text)
	}
	if strings.Contains(text, "log_query") {
		t.Fatalf("a response that holds all output should not carry a log reference: %q", text)
	}
	_ = onlyLog(t, s) // the output is still stored
}

func TestRunStoresNothingForEmptyOutput(t *testing.T) {
	s := newLoggedServer(t, nil)
	runSh(t, s, "true", nil)
	if n := len(s.logs.List("")); n != 0 {
		t.Fatalf("empty output stored %d logs", n)
	}
}

func TestRunPointsToTheLogWhenTruncated(t *testing.T) {
	s := newLoggedServer(t, nil)
	text, _ := runSh(t, s, "seq 1 50", map[string]any{"max_lines": 5})
	e := onlyLog(t, s)
	if e.Lines != 50 {
		t.Fatalf("stored %d lines, want 50", e.Lines)
	}
	if !strings.Contains(text, e.ID) || !strings.Contains(text, "log_query") {
		t.Fatalf("truncated response should name the log and how to read it: %q", text)
	}
}

func TestRunStoresRawOutputWhenFiltered(t *testing.T) {
	s := newLoggedServer(t, nil)
	text, _ := runSh(t, s, "seq 1 50", map[string]any{"filters": []map[string]string{{"type": "grep", "expr": "^4"}}})
	e := onlyLog(t, s)
	raw := readLog(t, s.logs, e.ID)
	if !strings.HasPrefix(raw, "1\n") || !strings.Contains(raw, "\n50\n") {
		t.Fatalf("the log must hold the unfiltered output, got %q", raw)
	}
	if !strings.Contains(text, e.ID) {
		t.Fatalf("a filtered response should point at the full output: %q", text)
	}
}

func TestRunKeepsLogForFailedCommand(t *testing.T) {
	s := newLoggedServer(t, nil)
	runSh(t, s, "echo boom >&2; exit 3", nil)
	e := onlyLog(t, s)
	if !e.Failed || e.ExitCode != 3 {
		t.Fatalf("failed=%v exit=%d, want failed with exit 3", e.Failed, e.ExitCode)
	}
}

func TestRunErrorStillReferencesTheLog(t *testing.T) {
	s := newLoggedServer(t, func(c *Config) { c.Defaults.MaxStreamBytes = 100 })
	text, isErr := runSh(t, s, "seq 1 1000", nil)
	if !isErr {
		t.Fatalf("expected the stream budget error, got %q", text)
	}
	e := onlyLog(t, s)
	if !strings.Contains(text, e.ID) || !e.Failed {
		t.Fatalf("error should reference a failed log: %q (failed=%v)", text, e.Failed)
	}
}

func TestLogQueryReturnsALineRange(t *testing.T) {
	s := newLoggedServer(t, nil)
	runSh(t, s, "seq 1 100", map[string]any{"max_lines": 2})
	id := onlyLog(t, s).ID
	text, isErr := call(t, s, "log_query", map[string]any{"id": id, "lines": "10-12"})
	if isErr {
		t.Fatal(text)
	}
	if !strings.HasPrefix(text, "10\n11\n12\n") {
		t.Fatalf("unexpected range output: %q", text)
	}
	if !strings.Contains(text, "100 lines") {
		t.Fatalf("response should report the log's total lines: %q", text)
	}
}

func TestLogQueryGrepWithContext(t *testing.T) {
	s := newLoggedServer(t, nil)
	runSh(t, s, "seq 1 100", map[string]any{"max_lines": 2})
	id := onlyLog(t, s).ID
	text, _ := call(t, s, "log_query", map[string]any{"id": id, "grep": "^50$", "context": 1})
	if !strings.HasPrefix(text, "49-49\n50:50\n51-51\n") {
		t.Fatalf("grep output should number lines and mark matches: %q", text)
	}
}

func TestLogQueryGrepSeparatesDistantMatches(t *testing.T) {
	s := newLoggedServer(t, nil)
	runSh(t, s, "seq 1 100", map[string]any{"max_lines": 2})
	id := onlyLog(t, s).ID
	text, _ := call(t, s, "log_query", map[string]any{"id": id, "grep": "^(10|90)$"})
	if !strings.HasPrefix(text, "10:10\n--\n90:90\n") {
		t.Fatalf("non-adjacent matches should be separated: %q", text)
	}
}

func TestLogQueryAppliesFilters(t *testing.T) {
	s := newLoggedServer(t, nil)
	runSh(t, s, "seq 1 100", map[string]any{"max_lines": 2})
	id := onlyLog(t, s).ID
	text, _ := call(t, s, "log_query", map[string]any{"id": id, "filters": []map[string]string{{"type": "tail", "expr": "3"}}})
	if !strings.HasPrefix(text, "98\n99\n100\n") {
		t.Fatalf("tail filter output = %q", text)
	}
}

func TestLogQueryPagesWithANextHint(t *testing.T) {
	s := newLoggedServer(t, nil)
	runSh(t, s, "seq 1 100", map[string]any{"max_lines": 2})
	id := onlyLog(t, s).ID
	text, _ := call(t, s, "log_query", map[string]any{"id": id, "max_lines": 10})
	if !strings.HasPrefix(text, "1\n2\n") || strings.Contains(text, "\n11\n") {
		t.Fatalf("first page = %q", text)
	}
	if !strings.Contains(text, `"lines":"11-20"`) {
		t.Fatalf("response should say how to fetch the next page: %q", text)
	}
	next, _ := call(t, s, "log_query", map[string]any{"id": id, "lines": "11-20"})
	if !strings.HasPrefix(next, "11\n12\n") {
		t.Fatalf("second page = %q", next)
	}
}

func TestLogQueryRejectsBadInput(t *testing.T) {
	s := newLoggedServer(t, nil)
	runSh(t, s, "seq 1 10", map[string]any{"max_lines": 2})
	id := onlyLog(t, s).ID
	cases := []map[string]any{
		{"id": "../../etc/passwd"},
		{"id": "deadbeef"},
		{"id": ""},
		{"id": id, "lines": "0-5"},
		{"id": id, "lines": "9-3"},
		{"id": id, "lines": "abc"},
		{"id": id, "grep": "("},
		{"id": id, "context": -1},
	}
	for _, c := range cases {
		if text, isErr := call(t, s, "log_query", c); !isErr {
			t.Errorf("args %v should be an error, got %q", c, text)
		}
	}
}

func TestLogListScopesToTheRequestProject(t *testing.T) {
	s := newLoggedServer(t, nil)
	dirA, dirB := t.TempDir(), t.TempDir()
	call(t, s, "run", map[string]any{"command": "sh -c \"echo a1; echo a2\"", "cwd": dirA, "max_lines": 1})
	call(t, s, "run", map[string]any{"command": "sh -c \"echo b1; echo b2\"", "cwd": dirB, "max_lines": 1})
	text, isErr := call(t, s, "log_list", map[string]any{"cwd": dirA})
	if isErr {
		t.Fatal(text)
	}
	if got := strings.Count(text, "sh"); got != 1 {
		t.Fatalf("expected one entry for the project, got %d in %q", got, text)
	}
	all, _ := call(t, s, "log_list", map[string]any{"all": true})
	if strings.Count(all, "sh") != 2 {
		t.Fatalf("all=true should list both projects: %q", all)
	}
}

func TestLogToolsAreRegisteredOnlyWithAStore(t *testing.T) {
	with := newLoggedServer(t, nil)
	if _, ok := with.handlers["log_query"]; !ok {
		t.Fatal("log_query missing with a store")
	}
	cfg := &Config{
		Commands: map[string]CommandConfig{"sh": {}},
		Defaults: DefaultConfig{Timeout: 10, MaxOutputLines: 1000, MaxOutputBytes: 1 << 20, MaxStreamBytes: 1 << 20},
		Jobs:     JobConfig{Dir: t.TempDir(), MaxConcurrent: 1, LogBytes: 1024},
	}
	bare := NewServer(cfg, "test", nil)
	if _, ok := bare.handlers["log_query"]; ok {
		t.Fatal("log_query must not be registered without a store")
	}
	if _, ok := bare.handlers["run"]; !ok {
		t.Fatal("run must still work without a store")
	}
}
