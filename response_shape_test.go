package main

import (
	"encoding/json"
	"strings"
	"testing"
)

// The probe that started this: 60 000 lines on stderr only used to produce
// "response exceeded the serialized response limit", with no log id.
func TestStderrOnlyOutputIsBoundedAndKeepsTheLogID(t *testing.T) {
	s := newShapedServer(t)
	text, isErr := runSh(t, s, "seq 1 60000 >&2", nil)
	if isErr || strings.Contains(text, "serialized response limit") {
		t.Fatalf("a large stderr must not break the response: isErr=%v %.200q", isErr, text)
	}
	if len(text) > 8<<10 {
		t.Fatalf("response is %d bytes for a 40 line budget", len(text))
	}
	e := onlyLog(t, s)
	if e.Lines != 60000 || e.FitResponse {
		t.Fatalf("stored lines=%d fit=%v", e.Lines, e.FitResponse)
	}
	if !strings.Contains(text, e.ID) {
		t.Fatalf("the response must point at the stored output: %.300q", text)
	}
	if !strings.Contains(text, "[stderr] 60000") {
		t.Fatalf("the end of the stderr, where the failure is, must be shown: %.300q", text)
	}
}

func TestSmallStderrIsReturnedAsBefore(t *testing.T) {
	s := newShapedServer(t)
	text, _ := runSh(t, s, "echo out; echo warn >&2", nil)
	if !strings.Contains(text, "stderr=warn") || strings.Contains(text, "log_query") {
		t.Fatalf("a small stderr should be unchanged and need no log reference: %q", text)
	}
	if e := onlyLog(t, s); !e.FitResponse {
		t.Fatal("everything was shown, so the log should be recorded as fitting")
	}
}

func TestLargeStderrWithFiltersIsBounded(t *testing.T) {
	s := newShapedServer(t)
	text, isErr := runSh(t, s, "echo hi; seq 1 5000 >&2", map[string]any{
		"filters": []map[string]string{{"type": "head", "expr": "5"}},
	})
	if isErr || len(text) > 8<<10 {
		t.Fatalf("isErr=%v len=%d: %.200q", isErr, len(text), text)
	}
	e := onlyLog(t, s)
	if !strings.Contains(text, e.ID) || !strings.Contains(text, "5000") {
		t.Fatalf("the newest stderr and the log reference should be shown: %.400q", text)
	}
}

func TestLargeStderrIsBoundedWithoutALogStore(t *testing.T) {
	cfg := &Config{
		Commands: map[string]CommandConfig{"sh": {}},
		Defaults: DefaultConfig{Timeout: 10, MaxOutputLines: 40, MaxOutputBytes: 4096, MaxStreamBytes: 4 << 20},
		Jobs:     JobConfig{Dir: t.TempDir(), MaxConcurrent: 1, LogBytes: 1024},
	}
	s := NewServer(cfg, "test", nil)
	text, isErr := call(t, s, "run", map[string]any{"command": `sh -c 'seq 1 5000 >&2'`, "cwd": t.TempDir()})
	if isErr || len(text) > 8<<10 {
		t.Fatalf("isErr=%v len=%d", isErr, len(text))
	}
	if !strings.Contains(text, "earlier stderr lines omitted") || !strings.Contains(text, "5000") {
		t.Fatalf("the newest stderr should be kept with a note: %.300q", text)
	}
}

// `tail 50` of 200 lines used to return lines 151 to 190: the newest ten were
// cut by the response budget.
func TestFilteredOutputShowsTheNewestLines(t *testing.T) {
	s := newShapedServer(t)
	text, _ := runSh(t, s, "seq 1 200", map[string]any{
		"filters": []map[string]string{{"type": "tail", "expr": "50"}},
	})
	if !strings.Contains(text, "\n200\n") || !strings.Contains(text, "151\n") {
		t.Fatalf("both ends of the filtered output should be shown: %.400q", text)
	}
	if !strings.Contains(text, "omitted from the filtered output") {
		t.Fatalf("the omission should be explained: %.400q", text)
	}
	if strings.Count(text, "\n") > 50 {
		t.Fatalf("the response ignored its budget: %d lines", strings.Count(text, "\n"))
	}
}

func TestFilteredOutputThatFitsIsUnchanged(t *testing.T) {
	s := newShapedServer(t)
	text, _ := runSh(t, s, "seq 1 200", map[string]any{
		"filters": []map[string]string{{"type": "tail", "expr": "5"}},
	})
	if !strings.HasPrefix(text, "196\n197\n198\n199\n200\n") || strings.Contains(text, "omitted") {
		t.Fatalf("got %q", text)
	}
}

func TestFilteredHeadAndTailBothSurvive(t *testing.T) {
	s := newShapedServer(t)
	text, _ := runSh(t, s, "seq 1 3000", map[string]any{
		"filters": []map[string]string{{"type": "grep", "expr": "^1"}},
	})
	if !strings.HasPrefix(text, "1\n10\n11\n") || !strings.Contains(text, "1999\n") {
		t.Fatalf("the first and the last matches should both be visible: %.300q", text)
	}
}

// An explicit unlimited request on a large output used to exceed the wire limit
// and lose the log id with it.
func TestUnlimitedResponseStillFitsTheWireAndKeepsTheLogID(t *testing.T) {
	s := newShapedServer(t)
	text, isErr := runSh(t, s, "seq 1 80000", map[string]any{"max_lines": 0, "max_bytes": 0})
	if isErr || strings.Contains(text, "serialized response limit") {
		t.Fatalf("isErr=%v %.200q", isErr, text)
	}
	if encoded, _ := json.Marshal(text); len(encoded) > maxSerializedResponseBytes {
		t.Fatalf("response is %d bytes encoded, over the %d limit", len(encoded), maxSerializedResponseBytes)
	}
	e := onlyLog(t, s)
	if !strings.Contains(text, e.ID) || !strings.Contains(text, "80000") {
		t.Fatalf("the end and the log id should be kept: %.200q", text[len(text)-300:])
	}
}

func TestLogQueryDefaultPageIsBounded(t *testing.T) {
	s := newShapedServer(t)
	runSh(t, s, "seq 1 5000", nil)
	id := onlyLog(t, s).ID
	text, isErr := call(t, s, "log_query", map[string]any{"id": id})
	if isErr {
		t.Fatal(text)
	}
	if len(text) > 40<<10 || strings.Count(text, "\n") > 215 {
		t.Fatalf("the default page is %d bytes and %d lines", len(text), strings.Count(text, "\n"))
	}
	if !strings.Contains(text, `next: log_query {"id":"`+id+`","lines":"201-`) {
		t.Fatalf("a page that stops at its limit must say how to continue: %.100q ... %q", text, text[len(text)-200:])
	}
}

func TestLogQueryUnlimitedRequestStillFitsTheWire(t *testing.T) {
	s := newShapedServer(t)
	runSh(t, s, "seq 1 80000", map[string]any{"max_lines": 1})
	id := onlyLog(t, s).ID
	text, isErr := call(t, s, "log_query", map[string]any{"id": id, "max_lines": 0, "max_bytes": 0})
	if isErr || strings.Contains(text, "serialized response limit") {
		t.Fatalf("isErr=%v %.200q", isErr, text)
	}
	if encoded, _ := json.Marshal(text); len(encoded) > maxSerializedResponseBytes {
		t.Fatalf("response is %d bytes encoded", len(encoded))
	}
}
