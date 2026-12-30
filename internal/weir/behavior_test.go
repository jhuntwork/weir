package weir

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestBehaviorReport(t *testing.T) {
	dir := t.TempDir()
	var data strings.Builder
	write := func(r map[string]any) {
		r["allowed"] = true
		raw, err := json.Marshal(r)
		if err != nil {
			t.Fatal(err)
		}
		data.Write(raw)
		data.WriteByte('\n')
	}
	for i, ts := range []string{"00:00:00", "00:00:01", "00:00:02", "00:00:03", "00:00:04", "00:00:05", "00:00:06"} {
		r := map[string]any{"event": "call", "tool": "job_wait", "ts": "2030-01-01T" + ts + "Z", "session": "secret", "job_id": "job", "requested_timeout": 120, "duration_ms": 120000, "outcome": "running", "response_bytes": 50}
		switch i {
		case 1:
			r["include_output"] = true // matches omitted default
		case 2:
			r["include_output"] = false
		case 3:
			r["session"] = "different"
		case 4:
			r["cancelled"] = true
		case 5:
			r["duration_ms"] = 5000 // exactly the 1s tolerance
		case 6:
			delete(r, "job_id")
		}
		write(r)
	}
	for i, ts := range []string{"00:00:00", "00:00:10", "00:10:10", "00:10:12", "00:10:15", "00:10:18", "00:10:19"} {
		r := map[string]any{"ts": "2030-01-01T" + ts + "Z", "session": "secret", "tool": "run", "command": "cat secret", "cwd": "/secret", "exit_code": 0}
		switch i {
		case 0:
			r["log_id"] = "secret"
			r["job_id"] = "large"
			r["requested_max_bytes"] = 0
		case 1:
			r["exit_code"] = 2
			r["ok_exit"] = []int{1, 2, 3}
		case 2: // exact 10 minute boundary
		case 3, 4:
			r["exit_code"] = 7
		case 5, 6:
			r["command"] = "python3 -"
			r["executable"] = "python3"
		}
		write(r)
	}
	for i := 0; i < 21; i++ {
		r := map[string]any{"ts": "2030-01-01T00:00:00Z", "session": "secret", "event": "call", "tool": "run", "response_bytes": 1}
		if i == 0 {
			r["job_id"] = "large"
			r["response_bytes"] = 100
		}
		write(r)
	}
	if err := os.WriteFile(filepath.Join(dir, "2030-01-01.jsonl"), []byte(data.String()), 0600); err != nil {
		t.Fatal(err)
	}
	transcript := t.TempDir()
	item := `{"timestamp":"2030-01-01T00:00:00Z","message":{"id":"secret","role":"assistant","content":[{"type":"tool_use","name":"mcp__weir__job_wait","id":"a","input":{"id":"job","timeout":120}},{"type":"tool_use","name":"mcp__weir__job_wait","id":"b","input":{"id":"job","timeout":120}},{"type":"tool_use","name":"mcp__weir__job_wait","id":"c","input":{"id":"absent"}}]}}`
	if err := os.WriteFile(filepath.Join(transcript, "test.jsonl"), []byte(item+"\n"+item+"\n"), 0600); err != nil {
		t.Fatal(err)
	}
	s := NewServer(&Config{}, "test", nil)
	args := map[string]any{"behavior_only": true, "metrics_dir": dir, "transcripts_dir": transcript}
	out, bad := call(t, s, "report", args)
	if bad || strings.Contains(out, "Transcript waits") || strings.Contains(out, "secret") {
		t.Fatal(out)
	}
	for _, want := range []string{"5/7 waits", "matching options: 1/2", "5 comparable exits", "1 successful repeat pairs", "1 failure pairs", "1 had a previous log", "1 accepted a nonzero", "2 of 21 measured", "101/120 bytes", "1 explicitly disabled"} {
		if !strings.Contains(out, want) {
			t.Errorf("missing %q in %s", want, out)
		}
	}
	args["include_transcripts"] = true
	out, bad = call(t, s, "report", args)
	if bad || !strings.Contains(out, "2/3 waits") || !strings.Contains(out, "1 repeated the same timeout") || strings.Contains(out, "secret") {
		t.Fatal(out)
	}
	args["since"] = "2030-01-02"
	out, bad = call(t, s, "report", args)
	if bad || !strings.Contains(out, "No metrics in this window") {
		t.Fatal(out)
	}
}

func TestBehaviorSkipsSequenceAttribution(t *testing.T) {
	b := new(reportBuilder)
	r := map[string]any{"session": "s", "job_id": "j", "sequence_id": "seq", "requested_max_bytes": 0, "response_bytes": 200}
	reportResponseTail(b, []map[string]any{r}, []map[string]any{r})
	if !strings.Contains(b.text(), "0 matched single commands") {
		t.Fatal(b.text())
	}
}
