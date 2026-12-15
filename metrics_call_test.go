package main

import (
	"context"
	"io"
	"os"
	"strings"
	"testing"
	"time"
)

// serveWithMetrics runs a server over pipes with a metrics collector, sends the
// requests, waits for the given number of responses, and returns the records.
func serveWithMetrics(t *testing.T, requests []string, responses int) []MetricsEvent {
	t.Helper()
	metricsDir := t.TempDir()
	mc, err := NewMetricsCollector(metricsDir, time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	cfg := &Config{
		AllowAny: true,
		Deny:     map[string]bool{"bash": true},
		Defaults: DefaultConfig{Timeout: 10, MaxOutputLines: 1000, MaxOutputBytes: 1 << 20, MaxStreamBytes: 1 << 20},
		Jobs:     JobConfig{Dir: t.TempDir(), MaxConcurrent: 1, LogBytes: 4096, Retention: time.Hour},
	}
	s := NewServer(cfg, "test", mc)
	pr, pw, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	out := &syncBuffer{}
	done := make(chan error, 1)
	go func() { done <- s.serve(context.Background(), pr, out) }()
	for _, r := range requests {
		if _, err := io.WriteString(pw, r+"\n"); err != nil {
			t.Fatal(err)
		}
	}
	deadline := time.Now().Add(10 * time.Second)
	for strings.Count(out.String(), "\n") < responses && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	_ = pw.Close()
	<-done
	_ = pr.Close()
	mc.Close()
	return metricsRecords(t, metricsDir)
}

const initializeRequest = `{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-06-18","clientInfo":{"name":"test-client","version":"1.2.3"}}}`

// Every answered tool call gets a call record with the size of its answer,
// and every record carries the session and the client.
func TestEveryToolCallIsRecordedWithItsResponseSize(t *testing.T) {
	dir := t.TempDir()
	records := serveWithMetrics(t, []string{
		initializeRequest,
		`{"jsonrpc":"2.0","id":2,"method":"tools/call","params":{"name":"run","arguments":{"command":"echo hello","cwd":"` + dir + `"}}}`,
		`{"jsonrpc":"2.0","id":3,"method":"tools/call","params":{"name":"run","arguments":{"command":"echo a || echo b","cwd":"` + dir + `"}}}`,
		`{"jsonrpc":"2.0","id":4,"method":"tools/call","params":{"name":"job_list","arguments":{}}}`,
	}, 4)

	var calls, commands []MetricsEvent
	for _, r := range records {
		if r.Event == "call" {
			calls = append(calls, r)
		} else {
			commands = append(commands, r)
		}
	}
	if len(calls) != 3 || len(commands) != 2 {
		t.Fatalf("want 3 call records and 2 command records, got %d and %d: %+v", len(calls), len(commands), records)
	}
	session := records[0].Session
	if len(session) != 12 {
		t.Fatalf("want a session id, got %q", session)
	}
	for _, r := range records {
		if r.Session != session || r.Client != "test-client" || r.ClientVersion != "1.2.3" {
			t.Errorf("every record should name the session and client: %+v", r)
		}
	}
	// run is served concurrently, so the calls can be answered in any order.
	var run, refused, list MetricsEvent
	for _, c := range calls {
		switch {
		case c.Tool == "job_list":
			list = c
		case c.IsError:
			refused = c
		default:
			run = c
		}
	}
	if run.Tool != "run" || run.ResponseBytes != len("hello\n") || run.IsError {
		t.Errorf("run call: %+v", run)
	}
	if refused.Tool != "run" || !refused.IsError || refused.ResponseBytes < 50 {
		t.Errorf("refused call: %+v", refused)
	}
	if list.Tool != "job_list" || list.ResponseBytes == 0 {
		t.Errorf("job_list call: %+v", list)
	}
	if commands[1].Executable != "echo" {
		t.Errorf("a refusal's record should name the program: %+v", commands[1])
	}
}

func TestLeadingProgram(t *testing.T) {
	for in, want := range map[string]string{
		"git diff --quiet || git status": "git",
		"FOO=[redacted] BAR=x make test": "make",
		"/usr/bin/rg -n x *.go":          "rg",
		"'./script.sh' && echo done":     "script.sh",
		"":                               "",
	} {
		if got := leadingProgram(in); got != want {
			t.Errorf("leadingProgram(%q) = %q, want %q", in, got, want)
		}
	}
}
