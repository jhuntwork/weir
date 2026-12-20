package main

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// A step whose exit status is an answer, such as a search that found nothing,
// does not stop the steps after it.
func TestOkExitLetsTheSequenceContinue(t *testing.T) {
	s, _ := sequenceServer(t, nil)
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "f"), []byte("alpha\nbeta\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	text, isErr := call(t, s, "run", map[string]any{"cwd": dir, "steps": []map[string]any{
		{"command": "grep nothing f", "ok_exit": []int{1}},
		{"command": "grep beta f"},
	}})
	if isErr {
		t.Fatal(text)
	}
	for _, want := range []string{"All 2 steps succeeded.", "  1. `grep nothing f`: exit 1 (allowed), no output", "Step 2, `grep beta f`:\nbeta\n"} {
		if !strings.Contains(text, want) {
			t.Errorf("missing %q in:\n%s", want, text)
		}
	}
}

// An exit status the step did not list still stops the sequence: rg's 2 is a
// real error, not an answer.
func TestOkExitDoesNotHideOtherFailures(t *testing.T) {
	s, _ := sequenceServer(t, nil)
	dir := t.TempDir()
	text, _ := call(t, s, "run", map[string]any{"cwd": dir, "steps": []map[string]any{
		{"command": "sh -c 'exit 2'", "ok_exit": []int{1}},
		{"command": "touch ran"},
	}})
	if !strings.Contains(text, "Step 1 of 2 exited with 2") || exists(filepath.Join(dir, "ran")) {
		t.Fatalf("exit 2 should stop the sequence: %s", text)
	}
}

func TestOkExitOnASingleRun(t *testing.T) {
	s, metricsDir := sequenceServer(t, nil)
	text, isErr := call(t, s, "run", map[string]any{"command": "false", "cwd": t.TempDir(), "ok_exit": []int{1}})
	if isErr || !strings.Contains(text, "exit_code=1 (allowed by ok_exit)") {
		t.Fatalf("got %v %s", isErr, text)
	}
	text, _ = call(t, s, "run", map[string]any{"command": "false", "cwd": t.TempDir()})
	if strings.Contains(text, "allowed") {
		t.Fatalf("no ok_exit, nothing allowed: %s", text)
	}
	data, err := os.ReadFile(filepath.Join(metricsDir, time.Now().Format("2006-01-02")+".jsonl"))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(data), `"ok_exit":[1]`) {
		t.Fatalf("the record should keep ok_exit: %s", data)
	}
}

func TestOkExitIsChecked(t *testing.T) {
	s, _ := sequenceServer(t, nil)
	dir := t.TempDir()
	for _, tc := range []struct {
		args map[string]any
		want string
	}{
		{map[string]any{"command": "touch ran", "ok_exit": []int{-1}}, "ok_exit lists -1"},
		{map[string]any{"steps": []map[string]any{{"command": "touch ran", "ok_exit": []int{256}}}}, "step 1: ok_exit lists 256"},
		{map[string]any{"steps": []map[string]any{{"command": "touch ran"}}, "ok_exit": []int{1}}, "go on the step they are for"},
		{map[string]any{"command": "true && touch ran", "ok_exit": []int{1}}, "belong to one command"},
	} {
		tc.args["cwd"] = dir
		text, isErr := call(t, s, "run", tc.args)
		if !isErr || !strings.Contains(text, tc.want) {
			t.Errorf("%v: want an error with %q, got %s", tc.args, tc.want, text)
		}
	}
	if exists(filepath.Join(dir, "ran")) {
		t.Fatal("nothing should have run")
	}
}

// A sequence handed over as a job that ends on an allowed exit is a job that
// succeeded.
func TestOkExitInAHandedOverSequence(t *testing.T) {
	t.Parallel()
	s, _ := sequenceServer(t, func(c *Config) { c.Defaults.SoftWait = 300 * time.Millisecond })
	text, _ := call(t, s, "run", map[string]any{"cwd": t.TempDir(), "steps": []map[string]any{
		{"command": "sleep 1"},
		{"command": "false", "ok_exit": []int{1}},
	}})
	var id string
	if _, err := fmt.Sscanf(text, "Still running as job %s", &id); err != nil {
		t.Fatalf("should be handed over: %s", text)
	}
	waited, _ := call(t, s, "job_wait", map[string]any{"id": id, "timeout": 10, "include_output": true})
	if !strings.Contains(waited, "All 2 steps succeeded.") || !strings.Contains(waited, "exit_code=1 (allowed by ok_exit)") {
		t.Fatalf("job_wait should return the sequence result: %s", waited)
	}
	got, _ := call(t, s, "job_get", map[string]any{"id": id})
	if !strings.Contains(got, `"state":"succeeded"`) || !strings.Contains(got, `"exit_code":1`) || strings.Contains(got, "terminal_error") {
		t.Fatalf("the job should have succeeded: %s", got)
	}
}
