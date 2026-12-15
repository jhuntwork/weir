package main

import (
	"testing"
	"time"
)

// A run's record says how much the command printed and how much of it the
// response showed, so the records show what weir kept out of the context.
func TestMetricsRecordOutputBeforeAndAfterTheView(t *testing.T) {
	metricsDir := t.TempDir()
	mc, err := NewMetricsCollector(metricsDir, time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	cfg := &Config{
		AllowAny: true,
		Deny:     map[string]bool{"bash": true},
		Defaults: DefaultConfig{Timeout: 10, MaxOutputLines: 1000, MaxOutputBytes: 1 << 20, MaxStreamBytes: 1 << 20, ViewLines: 40, ViewBytes: 4096},
		Jobs:     JobConfig{Dir: t.TempDir(), MaxConcurrent: 1, LogBytes: 4096},
		Logs:     LogStoreConfig{Root: t.TempDir(), BudgetBytes: 1 << 30},
	}
	s := NewServer(cfg, "test", mc)
	dir := t.TempDir()
	call(t, s, "run", map[string]any{"command": "seq 1 3", "cwd": dir})                                                                      // fits
	call(t, s, "run", map[string]any{"command": "seq 1 500", "cwd": dir})                                                                    // over the view
	call(t, s, "run", map[string]any{"command": "seq 1 500", "cwd": dir, "filters": []map[string]any{{"type": "grep", "expr": "^4[0-9]$"}}}) // filtered
	call(t, s, "run", map[string]any{"command": "sh -c 'echo out; echo err >&2'", "cwd": dir})                                               // stderr counts too
	mc.Close()

	got := metricsRecords(t, metricsDir)
	if len(got) != 4 {
		t.Fatalf("got %d records", len(got))
	}
	fits, big, filtered, both := got[0], got[1], got[2], got[3]
	if fits.OutputLinesPre != 3 || fits.OutputLinesPost != 3 || fits.OutputBytesPre != 6 || fits.OutputBytesPost != 6 {
		t.Errorf("output that fits: %+v", fits)
	}
	if big.OutputLinesPre != 500 || big.OutputBytesPre != 1892 {
		t.Errorf("pre should be all the command printed: lines %d bytes %d", big.OutputLinesPre, big.OutputBytesPre)
	}
	if big.OutputLinesPost == 0 || big.OutputLinesPost > 45 || big.OutputBytesPost >= big.OutputBytesPre {
		t.Errorf("post should be the bounded view: lines %d bytes %d", big.OutputLinesPost, big.OutputBytesPost)
	}
	if filtered.OutputLinesPre != 500 || filtered.OutputLinesPost != 10 || filtered.OutputBytesPost != 30 {
		t.Errorf("filtered: pre %d, post %d lines %d bytes", filtered.OutputLinesPre, filtered.OutputLinesPost, filtered.OutputBytesPost)
	}
	if both.OutputLinesPre != 2 || both.OutputLinesPost != 2 {
		t.Errorf("stdout and stderr: pre %d post %d", both.OutputLinesPre, both.OutputLinesPost)
	}
}

// Without a log, what the command printed is known only when the response
// holds all of it.
func TestMetricsLeaveOutputPreOutWhenItIsUnknown(t *testing.T) {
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
	call(t, s, "run", map[string]any{"command": "seq 1 3", "cwd": dir})
	call(t, s, "run", map[string]any{"command": "seq 1 500", "cwd": dir, "filters": []map[string]any{{"type": "head", "expr": "2"}}})
	mc.Close()

	got := metricsRecords(t, metricsDir)
	if got[0].OutputLinesPre != 3 || got[0].OutputLinesPost != 3 {
		t.Errorf("unfiltered, no log: %+v", got[0])
	}
	if got[1].OutputLinesPre != 0 || got[1].OutputBytesPre != 0 || got[1].OutputLinesPost != 2 {
		t.Errorf("filtered, no log: pre should be left out: %+v", got[1])
	}
}

func TestMeasuredEmptyOutput(t *testing.T) {
	for _, filtered := range []bool{true, false} {
		var event MetricsEvent
		recordOutputSizes(&event, &RunResult{}, nil, filtered)
		if event.EmptyOutput == filtered {
			t.Errorf("filtered=%v, measured empty=%v", filtered, event.EmptyOutput)
		}
	}
}
