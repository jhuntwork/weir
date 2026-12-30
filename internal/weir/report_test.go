package weir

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
	var single reportBuilder
	reportCosts(&single, commands[:1], calls[:1])
	if strings.Contains(single.text(), "Totals:") {
		t.Fatal(single.text())
	}
	commands = append(commands, map[string]any{"job_id": "c", "log_id": "three", "output_bytes_pre": 2000})
	calls = append(calls,
		map[string]any{"event": "call", "tool": "run", "job_id": "c", "response_bytes": 500, "client": "codex", "server_version": "2"},
		map[string]any{"event": "call", "tool": "log_query", "log_id": "one", "response_bytes": 0})
	rep := &reportBuilder{}
	reportCosts(rep, commands, calls)
	text := rep.text()
	if strings.Contains(text, "codex, all versions") {
		t.Fatal(text)
	}
	_, total, found := strings.Cut(text, "All clients")
	if !found {
		t.Fatal(text)
	}
	checkReport(t, total, "Stored run logs read: 1 of 3 (33.33%)", "Comparable executions: 3", "Raw output 4,000 bytes, responses 1,000 bytes (25.00% of raw)")
	for _, want := range []string{"pi, 1", "pi, 2", "pi, all versions: 2 starts", "responses 200 bytes (20.00% of raw)", "Raw output 2,000 bytes"} {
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
	checkReport(t, text, "Per session: median 2 calls, max 2. Text returned n=1 median=100 B")
	if !strings.Contains(text, "all          n=1") {
		t.Fatalf("cancelled call counted in response sizes:\n%s", text)
	}
}
