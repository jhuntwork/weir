package main

import (
	"regexp"
	"strings"
	"sync"
	"testing"
	"unicode/utf8"
)

func TestJobLogUnderTheLimitIsKeptWhole(t *testing.T) {
	l := newJobLog(100)
	l.Write([]byte("hello"))
	got, cut := l.snapshot()
	if got != "hello" || cut {
		t.Fatalf("snapshot = %q, cut=%v", got, cut)
	}
}

func TestJobLogKeepsTheStartAndTheNewestOutput(t *testing.T) {
	l := newJobLog(20) // 10 bytes of head, 10 of tail
	l.Write([]byte(strings.Repeat("H", 10)))
	for i := 0; i < 5; i++ {
		l.Write([]byte(strings.Repeat("M", 10)))
	}
	l.Write([]byte("0123456789"))
	got, cut := l.snapshot()
	if !cut {
		t.Fatal("output beyond the limit must be flagged as cut")
	}
	if !strings.HasPrefix(got, "HHHHHHHHHH") || !strings.HasSuffix(got, "0123456789") {
		t.Fatalf("both ends must survive: %q", got)
	}
	if !strings.Contains(got, "[weir: 50 bytes omitted from this log]") {
		t.Fatalf("the gap must be stated: %q", got)
	}
}

func TestJobLogTailIsTheMostRecentOutputAcrossWrites(t *testing.T) {
	l := newJobLog(40)
	for i := 0; i < 200; i++ {
		l.Write([]byte("line\n"))
	}
	l.Write([]byte("the very last line\n"))
	got, _ := l.snapshot()
	if !strings.HasSuffix(got, "the very last line\n") {
		t.Fatalf("the newest output was lost: %q", got)
	}
}

func TestJobLogIsSafeForConcurrentWriters(t *testing.T) {
	l := newJobLog(64)
	var wg sync.WaitGroup
	for g := 0; g < 8; g++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := 0; i < 200; i++ {
				l.Write([]byte("abc\n"))
				l.snapshot()
			}
		}()
	}
	wg.Wait()
}

func TestBoundJobLogKeepsTheLastLines(t *testing.T) {
	got, cut := boundJobLog("1\n2\n3\n4\n5\n", 1000, 2)
	if got != "4\n5\n" || !cut {
		t.Fatalf("got %q cut=%v, want the last two lines", got, cut)
	}
}

func TestBoundJobLogKeepsTheLastBytes(t *testing.T) {
	got, cut := boundJobLog("0123456789", 4, 100)
	if got != "6789" || !cut {
		t.Fatalf("got %q cut=%v, want the last four bytes", got, cut)
	}
}

func TestBoundJobLogDoesNotSplitARune(t *testing.T) {
	got, _ := boundJobLog(strings.Repeat("é", 10), 5, 100)
	if !utf8.ValidString(got) || len(got) > 5 {
		t.Fatalf("got %q (%d bytes)", got, len(got))
	}
}

func TestBoundJobLogLeavesShortLogsAlone(t *testing.T) {
	got, cut := boundJobLog("a\nb\n", 100, 100)
	if got != "a\nb\n" || cut {
		t.Fatalf("got %q cut=%v", got, cut)
	}
}

func TestJobKeepsTheNewestOutputOfALongRun(t *testing.T) {
	m := testJobs(t, 1) // in-memory capture limit is 64 bytes
	j, err := m.Start(`sh -c "seq 1 500"`, "", nil, nil, "test")
	if err != nil {
		t.Fatal(err)
	}
	j = waitJob(t, m, j.ID)
	if !strings.HasSuffix(j.Stdout, "499\n500\n") || !j.StdoutCut {
		t.Fatalf("the end of the output must be kept and flagged, got cut=%v %q", j.StdoutCut, j.Stdout)
	}
	if !strings.HasPrefix(j.Stdout, "1\n2\n") {
		t.Fatalf("the start must be kept too: %q", j.Stdout)
	}
}

func TestJobLogsReturnTheMostRecentOutput(t *testing.T) {
	s := newLoggedServer(t, nil)
	j, err := s.jobs.Start(`sh -c "seq 1 5000"`, "", nil, nil, "test")
	if err != nil {
		t.Fatal(err)
	}
	waitJob(t, s.jobs, j.ID)
	text, isErr := call(t, s, "job_logs", map[string]any{"id": j.ID, "max_lines": 3})
	if isErr {
		t.Fatal(text)
	}
	if !strings.Contains(text, "4998") || !strings.Contains(text, "5000") || strings.Contains(text, `\"1\\n2`) {
		t.Fatalf("job_logs should return the newest lines: %q", text)
	}
}

func finishedJob(t *testing.T, s *Server, command string) *Job {
	t.Helper()
	j, err := s.jobs.Start(command, "", nil, nil, "test")
	if err != nil {
		t.Fatal(err)
	}
	return waitJob(t, s.jobs, j.ID)
}

func TestJobOutputIsStoredAndQueryable(t *testing.T) {
	s := newLoggedServer(t, nil)
	j := finishedJob(t, s, `sh -c "seq 1 3000; echo job-warning >&2"`)
	if j.LogID == "" {
		t.Fatal("a finished job with output should have a stored log")
	}
	text, isErr := call(t, s, "log_query", map[string]any{"id": j.LogID, "grep": "^1500$|job-warning"})
	if isErr {
		t.Fatal(text)
	}
	// stdout and stderr come through separate pipes, so where the stderr line lands
	// among the stdout lines depends on scheduling. Check the contents, not the
	// line numbers.
	if !regexp.MustCompile(`(?m)^\d+:1500$`).MatchString(text) || !strings.Contains(text, "[stderr] job-warning") {
		t.Fatalf("the whole job output should be queryable: %q", text)
	}
}

func TestJobLifecycleResponsesPointAtTheLogButNotItsContents(t *testing.T) {
	s := newLoggedServer(t, nil)
	j := finishedJob(t, s, `sh -c 'echo $((6*7))-captured'`) // the output is not in the command text
	text, _ := call(t, s, "job_get", map[string]any{"id": j.ID})
	if !strings.Contains(text, j.LogID) {
		t.Fatalf("job_get should carry the log id: %q", text)
	}
	if strings.Contains(text, "42-captured") {
		t.Fatalf("lifecycle responses must not include captured output: %q", text)
	}
	logs, _ := call(t, s, "job_logs", map[string]any{"id": j.ID})
	if !strings.Contains(logs, "log_query") || !strings.Contains(logs, j.LogID) {
		t.Fatalf("job_logs should say where the full output is: %q", logs)
	}
}

func TestFailedAndCancelledJobsAreStoredAsFailed(t *testing.T) {
	s := newLoggedServer(t, nil)
	failed := finishedJob(t, s, `sh -c "echo bad; exit 4"`)
	m, err := s.logs.Get(failed.LogID)
	if err != nil {
		t.Fatal(err)
	}
	if !m.Failed || m.ExitCode != 4 {
		t.Fatalf("failed=%v exit=%d, want failed with exit 4", m.Failed, m.ExitCode)
	}

	running, err := s.jobs.Start(`sh -c "echo started; sleep 30"`, "", nil, nil, "test")
	if err != nil {
		t.Fatal(err)
	}
	waitForStdout(t, s.jobs, running.ID, "started")
	cancelled, err := s.jobs.Cancel(running.ID)
	if err != nil {
		t.Fatal(err)
	}
	if cancelled.State != JobCancelled || cancelled.LogID == "" {
		t.Fatalf("state=%s log=%q", cancelled.State, cancelled.LogID)
	}
	cm, _ := s.logs.Get(cancelled.LogID)
	if !cm.Failed {
		t.Fatal("a cancelled job should be kept as failed evidence")
	}
}

func TestJobWithoutOutputHasNoLog(t *testing.T) {
	s := newLoggedServer(t, nil)
	j := finishedJob(t, s, `sh -c "true"`)
	if j.LogID != "" {
		t.Fatalf("an empty job should not store a log, got %q", j.LogID)
	}
}

func TestRunningJobShowsLiveOutputWithoutAStoredLog(t *testing.T) {
	s := newLoggedServer(t, nil)
	j, err := s.jobs.Start(`sh -c "echo live-line; sleep 30"`, "", nil, nil, "test")
	if err != nil {
		t.Fatal(err)
	}
	waitForStdout(t, s.jobs, j.ID, "live-line")
	text, _ := call(t, s, "job_logs", map[string]any{"id": j.ID})
	if !strings.Contains(text, "live-line") {
		t.Fatalf("a running job's output must be readable: %q", text)
	}
	if strings.Contains(text, "log_query") {
		t.Fatalf("there is no stored log until the job ends: %q", text)
	}
	if _, err := s.jobs.Cancel(j.ID); err != nil {
		t.Fatal(err)
	}
}

func TestJobsStillWorkWithoutALogStore(t *testing.T) {
	m := testJobs(t, 1)
	j, err := m.Start(`sh -c "echo hi"`, "", nil, nil, "test")
	if err != nil {
		t.Fatal(err)
	}
	j = waitJob(t, m, j.ID)
	if j.LogID != "" || j.Stdout != "hi\n" {
		t.Fatalf("LogID=%q Stdout=%q", j.LogID, j.Stdout)
	}
}
