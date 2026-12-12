package main

import (
	"strings"
	"testing"
)

// "The last N lines" is the first thing anyone asks of a log.
func TestLogQueryLinesAcceptsTheLastN(t *testing.T) {
	s := serverWith(t, "seq")
	call(t, s, "run", map[string]any{"command": "seq 1 100", "cwd": t.TempDir()})
	id := onlyLog(t, s).ID
	for _, c := range []struct {
		lines, first, last string
		count              int
	}{
		{"-30", "71", "100", 30},
		{"-1", "100", "100", 1},
		{"-100", "1", "100", 100},
		{"-1000", "1", "100", 100}, // more than there is: all of it
	} {
		text, isErr := call(t, s, "log_query", map[string]any{"id": id, "lines": c.lines, "max_lines": 0, "max_bytes": 0})
		body, _, _ := strings.Cut(text, "\n---\n")
		got := strings.Split(strings.TrimSpace(body), "\n")
		if isErr || len(got) != c.count || got[0] != c.first || got[len(got)-1] != c.last {
			t.Errorf("lines %q: isErr=%v want %d lines %s..%s, got %d: %.80q", c.lines, isErr, c.count, c.first, c.last, len(got), body)
		}
	}
}

func TestLogQueryLinesStillRejectsNonsenseAndListsTheForms(t *testing.T) {
	s := serverWith(t, "seq")
	call(t, s, "run", map[string]any{"command": "seq 1 10", "cwd": t.TempDir()})
	id := onlyLog(t, s).ID
	for _, bad := range []string{"-0", "-x", "--5", "5-3", "abc", "0"} {
		text, isErr := call(t, s, "log_query", map[string]any{"id": id, "lines": bad})
		if !isErr || !strings.Contains(text, `"-N"`) {
			t.Errorf("lines %q should be refused, naming the forms that work: isErr=%v %q", bad, isErr, text)
		}
	}
}

// Waiting for a job and wanting its result are the same intent. A model that
// writes its own job_wait call should not have to remember to ask for it.
func TestJobWaitReturnsTheOutputUnlessToldNot(t *testing.T) {
	s := serverWith(t, "seq")
	dir := t.TempDir()
	j, err := s.jobs.Start("seq 1 5", dir, nil, nil, "test")
	if err != nil {
		t.Fatal(err)
	}
	waitJob(t, s.jobs, j.ID)

	text, isErr := call(t, s, "job_wait", map[string]any{"id": j.ID, "timeout": 5})
	if isErr || !strings.Contains(text, `"output"`) || !strings.Contains(text, `1\n2\n3\n4\n5`) {
		t.Fatalf("the output should come with the wait: isErr=%v %q", isErr, text)
	}
	text, _ = call(t, s, "job_wait", map[string]any{"id": j.ID, "timeout": 5, "include_output": false})
	if strings.Contains(text, `"output"`) {
		t.Fatalf("include_output false should leave it out: %q", text)
	}
}
