package main

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestTranslatedRunSaysWhatItDid(t *testing.T) {
	s := translationServer(t)
	text, isErr := call(t, s, "run", map[string]any{"command": "seq 1 20 | tail -n 2", "cwd": t.TempDir()})
	if isErr || !strings.HasPrefix(text, "19\n20\n") {
		t.Fatalf("isErr=%v %q", isErr, text)
	}
	for _, want := range []string{`translated: ran as run {"command":"seq 1 20","filters":[{"type":"tail","expr":"2"}]}`, "exit code"} {
		if !strings.Contains(text, want) {
			t.Errorf("response should contain %q:\n%s", want, text)
		}
	}
}

// What the note names must itself work, and give the same output.
func TestTheEquivalentCallInTheNoteIsValidAndGivesTheSameOutput(t *testing.T) {
	s := translationServer(t)
	dir := t.TempDir()
	text, _ := call(t, s, "run", map[string]any{"command": "FOO=bar sh -c 'echo $FOO' 2>&1 | head -n 1", "cwd": dir})
	i := strings.Index(text, "ran as run ")
	if i < 0 {
		t.Fatalf("no equivalent call in the response: %q", text)
	}
	raw := text[i+len("ran as run "):]
	raw = raw[:strings.Index(raw, ". Pass them")]
	var args map[string]any
	if err := json.Unmarshal([]byte(raw), &args); err != nil {
		t.Fatalf("the equivalent call is not JSON: %v: %q", err, raw)
	}
	args["cwd"] = dir
	again, isErr := call(t, s, "run", args)
	if isErr || !strings.HasPrefix(again, "bar\n") || strings.Contains(again, "translated:") {
		t.Fatalf("the equivalent call should give the same output with nothing left to translate: isErr=%v %q", isErr, again)
	}
}

func TestTranslationsAreRecordedInTelemetryByKind(t *testing.T) {
	dir := t.TempDir()
	mc, err := NewMetricsCollector(dir, time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	cfg := &Config{
		Commands: map[string]CommandConfig{"seq": {}},
		Defaults: DefaultConfig{Timeout: 10, MaxOutputLines: 100, MaxOutputBytes: 1 << 20, MaxStreamBytes: 1 << 20},
		Jobs:     JobConfig{Dir: t.TempDir(), MaxConcurrent: 1, LogBytes: 1024},
	}
	s := NewServer(cfg, "test", mc)
	call(t, s, "run", map[string]any{"command": "seq 1 5 | head -n 2", "cwd": t.TempDir()})
	mc.Close()
	got := readMetrics(t, dir)
	if !strings.Contains(got, `"translated":["pipe.head"]`) || !strings.Contains(got, `"command":"seq 1 5"`) {
		t.Fatalf("the record should say what kind of habit this was, and keep the plain command: %s", got)
	}
}

func TestStdinGivenTwiceIsRefused(t *testing.T) {
	s := translationServer(t)
	text, isErr := call(t, s, "run", map[string]any{"command": "cat <<< hi", "stdin": "also", "cwd": t.TempDir()})
	if !isErr || !strings.Contains(text, "Nothing was run") {
		t.Fatalf("isErr=%v %q", isErr, text)
	}
}

func TestJobStartTranslatesWhatItCanAndSaysWhyNotTheRest(t *testing.T) {
	s := translationServer(t)
	dir := t.TempDir()
	if err := os.Mkdir(filepath.Join(dir, "sub"), 0o700); err != nil {
		t.Fatal(err)
	}
	j, err := s.jobs.Start("cd sub && FOO=x sh -c 'echo $FOO; /bin/pwd -P'", dir, nil, nil, "test")
	if err != nil {
		t.Fatal(err)
	}
	waitJob(t, s.jobs, j.ID)
	logs, _ := call(t, s, "job_logs", map[string]any{"id": j.ID})
	if !strings.Contains(logs, "x") || !strings.Contains(logs, "/sub") {
		t.Fatalf("the job should have run in sub with FOO set: %q", logs)
	}

	_, err = s.jobs.Start("seq 1 9 | head -n 2", dir, nil, nil, "test")
	if err == nil || !strings.Contains(err.Error(), "job_logs") {
		t.Fatalf("a pipe on job_start should say what to use instead: %v", err)
	}
	_, err = s.jobs.Start("cat <<< hi", dir, nil, nil, "test")
	if err == nil || !strings.Contains(err.Error(), "stdin") {
		t.Fatalf("a here-document on job_start should point at run: %v", err)
	}
}

// An explicit filter on the call still applies after the pipe's.
func TestPipeFiltersRunBeforeTheCallsOwnFilters(t *testing.T) {
	s := translationServer(t)
	text, _ := call(t, s, "run", map[string]any{
		"command": "seq 1 10 | tail -n 4", "cwd": t.TempDir(),
		"filters": []map[string]string{{"type": "head", "expr": "2"}},
	})
	if !strings.HasPrefix(text, "7\n8\n") || strings.Contains(text, "\n9\n") {
		t.Fatalf("tail 4 then head 2 should leave 7 and 8: %q", text)
	}
}
