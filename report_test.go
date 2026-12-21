package main

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestReportToolReadsMetricsWithoutRunningCommands(t *testing.T) {
	metrics := t.TempDir()
	row := map[string]any{
		"ts": "2026-12-21T12:00:00Z", "session": "s", "tool": "run", "command": "go test ./...",
		"executable": "go", "cwd": "/repo", "allowed": true, "exit_code": 0,
		"output_bytes_pre": 100, "output_bytes_post": 20,
	}
	data, err := json.Marshal(row)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(metrics, "2026-12-21.jsonl"), append(data, '\n'), 0o600); err != nil {
		t.Fatal(err)
	}

	s := NewServer(&Config{Defaults: DefaultConfig{SoftWait: 0}}, "test", nil)
	text, isErr := call(t, s, "report", map[string]any{
		"metrics_dir": metrics, "transcripts_dir": "", "since": "2026-12-21",
	})
	if isErr {
		t.Fatalf("report failed: %s", text)
	}
	for _, want := range []string{"# weir usage report since 2026-12-21", "1 records", "go", "100 bytes", "No call records"} {
		if !strings.Contains(text, want) {
			t.Errorf("report missing %q:\n%s", want, text)
		}
	}
}

func TestReportRejectsInvalidSince(t *testing.T) {
	s := NewServer(&Config{}, "test", nil)
	text, isErr := call(t, s, "report", map[string]any{"since": "yesterday"})
	if !isErr || !strings.Contains(text, "YYYY-MM-DD") {
		t.Fatalf("got error=%v text=%q", isErr, text)
	}
}

func TestReportLoadsPiTranscriptToolCalls(t *testing.T) {
	dir := t.TempDir()
	lines := []string{
		`{"type":"session","version":3,"id":"session-1","timestamp":"2026-12-21T12:00:00.000Z","cwd":"/repo"}`,
		`{"type":"message","timestamp":"2026-12-21T12:00:01.000Z","message":{"role":"assistant","content":[{"type":"toolCall","id":"call-1","name":"mcp__weir__run","arguments":{"command":"go test ./..."}}]}}`,
		`{"type":"message","timestamp":"2026-12-21T12:00:02.000Z","message":{"role":"toolResult","toolCallId":"call-1","toolName":"mcp__weir__run","content":[{"type":"text","text":"ok\n"}],"isError":false}}`,
		`{"type":"message","timestamp":"2026-12-21T12:00:03.000Z","message":{"role":"assistant","content":[{"type":"toolCall","id":"call-2","name":"bash","arguments":{"command":"printf hi"}}]}}`,
		`{"type":"message","timestamp":"2026-12-21T12:00:04.000Z","message":{"role":"toolResult","toolCallId":"call-2","toolName":"bash","content":[{"type":"text","text":"hi"}],"isError":false}}`,
	}
	if err := os.WriteFile(filepath.Join(dir, "session.jsonl"), []byte(strings.Join(lines, "\n")+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	calls := loadReportTranscripts(dir, "2026-12-21", newReportIssues())
	if len(calls) != 2 {
		t.Fatalf("got %d calls: %#v", len(calls), calls)
	}
	if calls[0].Name != "mcp__weir__run" || !calls[0].HasResult || calls[0].Result != "ok\n" {
		t.Fatalf("weir call: %#v", calls[0])
	}
	if calls[1].Name != "Bash" || calls[1].Result != "hi" {
		t.Fatalf("bash call: %#v", calls[1])
	}
}

func TestReportLoadsCodexTranscriptToolCalls(t *testing.T) {
	dir := t.TempDir()
	lines := []string{
		`{"timestamp":"2026-12-21T12:00:01.000Z","type":"response_item","payload":{"type":"function_call","call_id":"call-1","name":"mcp__weir__run","arguments":"{\"command\":\"go test ./...\"}"}}`,
		`{"timestamp":"2026-12-21T12:00:02.000Z","type":"response_item","payload":{"type":"function_call_output","call_id":"call-1","output":"ok\\n","status":"completed"}}`,
		`{"timestamp":"2026-12-21T12:00:03.000Z","type":"response_item","payload":{"type":"function_call","call_id":"call-2","name":"exec_command","arguments":"{\"cmd\":\"printf hi\"}"}}`,
		`{"timestamp":"2026-12-21T12:00:04.000Z","type":"response_item","payload":{"type":"function_call_output","call_id":"call-2","output":"hi","status":"completed"}}`,
	}
	if err := os.WriteFile(filepath.Join(dir, "rollout.jsonl"), []byte(strings.Join(lines, "\n")+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	calls := loadReportTranscripts(dir, "2026-12-21", newReportIssues())
	if len(calls) != 2 {
		t.Fatalf("got %d calls: %#v", len(calls), calls)
	}
	if calls[0].Name != "mcp__weir__run" || calls[0].Input["command"] != "go test ./..." || calls[0].Result != "ok\\n" {
		t.Fatalf("weir call: %#v", calls[0])
	}
	if calls[1].Name != "Bash" || calls[1].Input["command"] != "printf hi" || calls[1].Result != "hi" {
		t.Fatalf("exec call: %#v", calls[1])
	}
}

func TestReportDistUsesByteSizes(t *testing.T) {
	got := reportDist([]int64{100, 900})
	if !strings.Contains(got, "median=500 B") || !strings.Contains(got, "max=900 B") {
		t.Fatalf("%q", got)
	}
}

func TestReportExecutionCostsIncludeTotals(t *testing.T) {
	commands := []map[string]any{
		{"job_id": "a", "log_id": "one", "output_bytes_pre": float64(1000)},
		{"job_id": "b", "log_id": "two", "output_bytes_pre": float64(1000)},
	}
	calls := []map[string]any{
		{"event": "call", "tool": "run", "job_id": "a", "response_bytes": float64(200), "client": "pi", "server_version": "1"},
		{"event": "call", "tool": "run", "job_id": "b", "response_bytes": float64(300), "client": "pi", "server_version": "2"},
	}
	rep := &reportBuilder{}
	reportCosts(rep, commands, calls)
	text := rep.text()
	for _, want := range []string{"pi, 1", "pi, 2", "pi, all versions", "All clients", "Raw output 2,000 bytes"} {
		if !strings.Contains(text, want) {
			t.Errorf("cost report missing %q:\n%s", want, text)
		}
	}
}

func TestReportCallSizesExcludeCancelledCalls(t *testing.T) {
	rep := &reportBuilder{}
	reportCalls(rep, []map[string]any{
		{"ts": "2026-12-21T12:00:00Z", "tool": "run", "client": "pi", "response_bytes": float64(100)},
		{"ts": "2026-12-21T12:00:01Z", "tool": "run", "client": "pi", "response_bytes": float64(0), "cancelled": true},
	})
	text := rep.text()
	if !strings.Contains(text, "all          n=1") {
		t.Fatalf("cancelled call counted in response sizes:\n%s", text)
	}
}
