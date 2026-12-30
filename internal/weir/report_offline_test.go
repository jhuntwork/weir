package weir

import (
	"maps"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func checkReport(t *testing.T, got string, want ...string) {
	t.Helper()
	for _, part := range want {
		if !strings.Contains(got, part) {
			t.Errorf("missing %q in %s", part, got)
		}
	}
}

func TestOfflineReport(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("XDG_DATA_HOME", home)
	dir := DefaultMetricsDir()
	if err := os.MkdirAll(dir, 0700); err != nil {
		t.Fatal(err)
	}
	file := filepath.Join(dir, "sample.jsonl")
	data := `bad
[]
{}
{"ts":"2026-12-14T23:59:59Z","tool":"run","allowed":true}
{"ts":"2026-12-15T00:00:00Z","tool":"run","allowed":true,"command":"echo secret","exit_code":0}
`
	if err := os.WriteFile(file, []byte(data), 0600); err != nil {
		t.Fatal(err)
	}
	issues := newReportIssues()
	rows := loadReportMetrics(dir, "2026-12-15", issues)
	if len(rows) != 1 || sumReportCounter(issues) != 3 {
		t.Fatalf("rows=%v issues=%v", rows, issues)
	}
	var out, stderr strings.Builder
	render := func(args ...string) string {
		t.Helper()
		out.Reset()
		stderr.Reset()
		if err := Report(args, &out, &stderr); err != nil {
			t.Fatal(err)
		}
		return out.String()
	}
	plain := render("--since", "2026-12-15", "--transcripts", "")
	checkReport(t, plain, "1 records", "echo", "Skipped metric rows:")
	if strings.Contains(plain, "Transcripts:") || stderr.Len() != 0 {
		t.Fatal(plain, stderr.String())
	}
	s := NewServer(&Config{}, "test", nil)
	text, bad := call(t, s, "report", map[string]any{"since": "2026-12-15", "metrics_dir": dir, "include_transcripts": false})
	if bad || text != plain {
		t.Fatalf("CLI and MCP reports differ:\n%s\n%s", plain, text)
	}
	if err := os.MkdirAll(filepath.Join(home, ".claude", "projects"), 0700); err != nil {
		t.Fatal(err)
	}
	checkReport(t, render("--metrics", dir), "Transcripts: weir calls")
	if out := render("--behavior-only"); strings.Contains(out, "Transcript waits") || strings.Contains(out, "secret") {
		t.Fatal(out)
	}
	checkReport(t, render("--behavior-only", "--transcripts", t.TempDir()), "Transcript waits")
	render("--metrics", filepath.Join(home, "absent"))
	checkReport(t, stderr.String(), "missing directory")
	for _, args := range [][]string{{"--since", "2026-02-30"},
		{"extra"},
		{"--unknown"}} {
		if err := Report(args, &out, &stderr); err == nil {
			t.Errorf("accepted %v", args)
		}
	}
	render("--help")
	checkReport(t, stderr.String(), "-metrics")
	files, err := os.ReadDir(dir)
	if err != nil || len(files) != 1 || files[0].Name() != "sample.jsonl" {
		t.Fatalf("report changed metrics directory: %v %v", files, err)
	}
}

func TestReportRecoveryAndRepeats(t *testing.T) {
	row := func(changes map[string]any) map[string]any {
		r := map[string]any{"ts": "2026-12-15T00:00:00Z", "session": "a", "cwd": "/a", "tool": "run", "command": "rg word", "allowed": true, "exit_code": 0}
		maps.Copy(r, changes)
		return r
	}
	denied := row(map[string]any{"allowed": false})
	retry := row(map[string]any{"exit_code": 1, "ok_exit": []any{float64(1)}})
	var b reportBuilder
	reportFailures(&b, []map[string]any{denied, row(map[string]any{"rejection_reason": "invalid_filter", "session": "b"}), retry})
	checkReport(t, b.text(), "Denied 1", "Allowed with errors 1", "possible recovery 1")
	for key, value := range map[string]any{"cwd": "/b", "session": "b", "exit_code": 2, "ts": "2026-12-15T00:02:00Z", "command": "ls"} {
		next := maps.Clone(retry)
		next[key] = value
		var b reportBuilder
		reportFailures(&b, []map[string]any{denied, next})
		if strings.Contains(b.text(), "possible recovery") {
			t.Errorf("false match for %s", key)
		}
	}
	reportMetrics(&b, []map[string]any{row(nil), row(map[string]any{"session": "b"}), row(map[string]any{"requested_max_bytes": 10}), row(map[string]any{"exit_code": 1}), row(map[string]any{"stdin_sha256": "different"})})
	checkReport(t, b.text(), "1 successful repeats", "Changed filters or bounds: 1")
}

func TestReportBytePairs(t *testing.T) {
	var b reportBuilder
	reportOutput(&b, []map[string]any{{"output_bytes_pre": 100, "output_bytes_post": 20},
		{"output_bytes_pre": 900, "output_bytes_post": 900},
		{"output_bytes_pre": 50}})
	checkReport(t, b.text(), "2 of 3", "8.00% reduction")
}

func TestReportTranscriptProgram(t *testing.T) {
	for line, want := range map[string]string{"rg -n foo src": "rg", "cd /x && git -C y status --short": "git status", "cd '/a b' && FOO=1 go test ./...": "go test", "git -c k=v log": "git log", "/usr/bin/cat f | head": "cat", "git": "git", "": ""} {
		if got := reportProgramOf(line); got != want {
			t.Errorf("%q: got %q want %q", line, got, want)
		}
	}
}

func TestReportTranscriptPatternsAndWeighting(t *testing.T) {
	step := reportTranscriptCall{Name: "mcp__weir__run", File: "file", TS: "2026-12-15T00:00:00Z", HasResult: true, Result: "é", Input: map[string]any{"steps": []any{map[string]any{"command": "ls | head", "cwd": "/a"}, map[string]any{"command": "cat f | tail"}}}}
	var b reportBuilder
	reportTranscripts(&b, []reportTranscriptCall{step})
	checkReport(t, b.text(), "median=2 B", "| head/tail 100.00%", "Explicit cwd: 1", "Explicit steps: 1")
	calls := []reportTranscriptCall{step}
	add := func(name, command string, size, n int) {
		c := step
		c.Name = name
		c.Input = map[string]any{"command": command}
		c.Result = strings.Repeat("x", size)
		for range n {
			calls = append(calls, c)
		}
	}
	add("Bash", "rg foo", 100, 10)
	add("Bash", "git status", 1000, 30)
	add("Bash", "cat f", 10, 50)
	add("mcp__weir__run", "rg foo", 50, 30)
	add("mcp__weir__run", "git status", 1000, 10)
	add("mcp__weir__run", "cat f", 5, 9)
	add("mcp__weir__job_start", "cat f", 100, 10)
	var result reportBuilder
	reportTranscripts(&result, calls)
	got := result.text()
	checkReport(t, got,
		"git status  Bash n=30 median=1000 B",
		"2 commands, covering 40 of 90 Bash calls and 40 of 49 weir runs",
		"Median smaller with weir for 1 of them",
		"weir mean 287 B against a Bash mean of 325 B",
		"Weir calls: 2026-12-15T00:00:00Z", "Weir run in shared files")
	if strings.Contains(got, "cat  Bash") {
		t.Fatal(got)
	}
}

func TestReportUndatedDuplicates(t *testing.T) {
	dir := t.TempDir()
	data := `{"message":{"content":[{"type":"tool_use","id":"a","name":"Bash","input":{"command":"ls"}}]}}
{"timestamp":"2026-12-15T00:00:00Z","message":{"content":[{"type":"tool_use","id":"a","name":"Bash","input":{"command":"ls"}}]}}
{"message":{"content":[{"type":"tool_use","id":"b","name":"Bash","input":{"command":"ls"}}]}}
`
	if err := os.WriteFile(filepath.Join(dir, "sample.jsonl"), []byte(data), 0600); err != nil {
		t.Fatal(err)
	}
	issues := newReportIssues()
	calls := loadReportTranscripts(dir, "", issues)
	if len(calls) != 1 || sumReportCounter(issues) != 1 {
		t.Fatalf("calls=%v issues=%v", calls, issues)
	}
}

func TestReportExecutionCostCoverage(t *testing.T) {
	type row = map[string]any
	render := func(commands, calls []row) string {
		var rep reportBuilder
		for _, c := range calls {
			c["event"] = "call"
		}
		reportCosts(&rep, commands, calls)
		return rep.text()
	}
	commands := []row{{"job_id": "a", "sequence_id": "s", "step": 1, "log_id": "one", "output_bytes_pre": 100},
		{"job_id": "a", "sequence_id": "s", "step": 2, "log_id": "two", "output_bytes_pre": 50}}
	calls := []row{{"tool": "log_query", "log_id": "one", "response_bytes": 8},
		{"tool": "log_query", "log_id": "one", "response_bytes": 12},
		{"tool": "job_wait", "job_id": "a", "log_id": "two", "outcome": "succeeded", "response_bytes": 40},
		{"tool": "run", "job_id": "a", "response_bytes": 10, "outcome": "running", "client": "client", "server_version": "1.2"}}
	checkReport(t, render(commands, calls), "client, 1.2", "3 follow-ups adding 60 bytes", "Stored run logs read: 1 of 2", "Raw output 150 bytes, responses 70 bytes")
	checkReport(t, render(commands, calls[3:]), "without observed completion: 1")
	checkReport(t, render(commands[1:], calls), "Comparable executions: 0")
	checkReport(t, render([]row{{"job_id": "a", "empty_output": true},
		{"job_id": "b"}}, []row{{"tool": "run", "job_id": "a", "response_bytes": 20},
		{"tool": "run", "job_id": "b", "response_bytes": 30},
		{"tool": "run", "response_bytes": 10},
		{"tool": "log_query", "log_id": "unknown", "response_bytes": 7}}), "Unlinked starts: 1 (10 bytes)", "Unmatched follow-ups: 1 (7 bytes)", "Missing command data: 1", "raw minus responses -20 bytes")
	jobs := []row{{"tool": "job_start", "job_id": "a", "response_bytes": 5},
		{"tool": "job_logs", "job_id": "a", "log_id": "log", "response_bytes": 10},
		{"tool": "log_query", "log_id": "log", "response_bytes": 20}}
	checkReport(t, render(nil, jobs), "35 bytes total")
	checkReport(t, render([]row{{"job_id": "other", "log_id": "log"}}, jobs), "Unmatched follow-ups: 1 (20 bytes)", "15 bytes total")
}
