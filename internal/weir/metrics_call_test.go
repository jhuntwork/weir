package weir

import (
	"context"
	"encoding/json"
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
		if r.ServerVersion != "test" || r.Session != session || r.Client != "test-client" || r.ClientVersion != "1.2.3" {
			t.Errorf("every record should name the server version, session and client: %+v", r)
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

func metricCall(t *testing.T, s *Server, dir, tool string, args map[string]any) MetricsEvent {
	t.Helper()
	params, err := json.Marshal(map[string]any{"name": tool, "arguments": args})
	if err != nil {
		t.Fatal(err)
	}
	s.handleToolCall(context.Background(), json.NewEncoder(io.Discard), &request{ID: json.RawMessage("1"), Params: params})
	records := metricsRecords(t, dir)
	var last MetricsEvent
	for _, r := range records {
		if r.Event == "call" {
			last = r
		}
	}
	if last.Event != "call" || last.Tool != tool || last.ResponseBytes == 0 {
		t.Fatalf("missing call for %s: %+v", tool, last)
	}
	return last
}

func TestMetricsJoinSequenceLogs(t *testing.T) {
	s, dir := sequenceServer(t, nil)
	run := metricCall(t, s, dir, "run", map[string]any{"command": "echo first && echo second"})
	records := metricsRecords(t, dir)
	if len(records) != 3 || run.JobID == "" || records[0].JobID != run.JobID || records[1].JobID != run.JobID || records[0].LogID == "" || records[1].LogID != run.LogID || run.LogID == "" {
		t.Fatalf("sequence: %+v", records)
	}
	id := records[0].LogID
	q := metricCall(t, s, dir, "log_query", map[string]any{"id": id, "lines": "1-1", "grep": "first", "context": 0, "stream": "stdout", "filters": []filterArg{{Type: "head", Expr: "1"}}})
	if q.LogID != id || q.Outcome != "found" || q.Lines != "1-1" || q.Grep != "first" || q.Context == nil || *q.Context != 0 || q.Stream != "stdout" || len(q.Filters) != 1 {
		t.Fatalf("query: %+v", q)
	}
	missing := metricCall(t, s, dir, "log_query", map[string]any{"id": "deadbeef"})
	if !missing.IsError || missing.Outcome != "not_found" || missing.LogID != "deadbeef" {
		t.Fatalf("missing: %+v", missing)
	}
	list := metricCall(t, s, dir, "log_list", map[string]any{"all": true, "limit": 1})
	if list.Outcome != "listed" || !list.All || list.Limit == nil || *list.Limit != 1 {
		t.Fatalf("list: %+v", list)
	}
}

func TestMetricsJoinJobCalls(t *testing.T) {
	s, dir := sequenceServer(t, nil)
	start := metricCall(t, s, dir, "job_start", map[string]any{"command": "echo hello", "timeout": 0})
	if start.JobID == "" || start.RequestedTimeout == nil || *start.RequestedTimeout != 0 {
		t.Fatalf("start: %+v", start)
	}
	wait := metricCall(t, s, dir, "job_wait", map[string]any{"id": start.JobID, "timeout": 5, "include_output": false})
	if wait.Outcome != "succeeded" || wait.JobID != start.JobID || wait.RequestedTimeout == nil || *wait.RequestedTimeout != 5 || wait.IncludeOutput == nil || *wait.IncludeOutput {
		t.Fatalf("wait: %+v", wait)
	}
	for _, tool := range []string{"job_get", "job_logs", "job_cancel"} {
		e := metricCall(t, s, dir, tool, map[string]any{"id": start.JobID})
		if e.JobID != start.JobID || e.Outcome != "succeeded" || e.LogID != wait.LogID {
			t.Errorf("%s: %+v", tool, e)
		}
	}
}

func TestMetricsJoinHandover(t *testing.T) {
	s, dir := sequenceServer(t, func(c *Config) { c.Defaults.SoftWait = time.Millisecond })
	run := metricCall(t, s, dir, "run", map[string]any{"command": "sleep 0.2"})
	if run.JobID == "" || run.Outcome != "running" {
		t.Fatalf("handover: %+v", run)
	}
	wait := metricCall(t, s, dir, "job_wait", map[string]any{"id": run.JobID, "timeout": 5})
	records := metricsRecords(t, dir)
	if len(records) != 4 || records[2].Event != "job_finished" || records[2].JobID != run.JobID || records[1].JobID != run.JobID || wait.JobID != run.JobID || wait.Outcome != "succeeded" {
		t.Fatalf("handover: %+v", records)
	}
}

func TestSerializedToolReplySize(t *testing.T) {
	s, dir := sequenceServer(t, nil)
	var output strings.Builder
	s.handleToolCall(context.Background(), json.NewEncoder(&output), &request{
		ID:     json.RawMessage(`"reply-1"`),
		Params: json.RawMessage(`{"name":"run","arguments":{"command":"echo 'a<&> Ω'"}}`),
	})
	records := metricsRecords(t, dir)
	call := records[len(records)-1]
	if call.Event != "call" || call.WireBytes != output.Len() || call.WireBytes <= call.ResponseBytes || !strings.HasSuffix(output.String(), "\n") {
		t.Fatalf("metrics=%+v response=%q", call, output.String())
	}
}
