package weir

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"
)

// adoptServer is a logged server whose runs hand over to a job after wait.
func adoptServer(t *testing.T, wait time.Duration) *Server {
	t.Helper()
	return newLoggedServer(t, func(c *Config) {
		c.Defaults.SoftWait = wait
		c.Defaults.ViewLines = 40
		c.Defaults.ViewBytes = 4096
	})
}

func slowRun(t *testing.T, s *Server, script string, extra map[string]any) (string, bool) {
	t.Helper()
	return runSh(t, s, script, extra)
}

func jobIDFromStillRunning(t *testing.T, text string) string {
	t.Helper()
	const marker = "Still running as job "
	i := strings.Index(text, marker)
	if i < 0 {
		t.Fatalf("not a still-running response: %.300q", text)
	}
	rest := text[i+len(marker):]
	return strings.Fields(rest)[0]
}

func readPID(t *testing.T, dir string) int {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if data, err := os.ReadFile(filepath.Join(dir, "pid.txt")); err == nil {
			if n, err := strconv.Atoi(strings.TrimSpace(string(data))); err == nil {
				return n
			}
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatal("the command never wrote its pid")
	return 0
}

func processGone(pid int) bool {
	for i := 0; i < 100; i++ {
		if syscall.Kill(pid, 0) != nil {
			return true
		}
		time.Sleep(50 * time.Millisecond)
	}
	return false
}

func TestFastRunIsUnchangedByTheSoftWait(t *testing.T) {
	s := adoptServer(t, 5*time.Second)
	text, isErr := slowRun(t, s, "echo hi", nil)
	if isErr || strings.Contains(text, "Still running") || !strings.HasPrefix(text, "hi\n") {
		t.Fatalf("a run that finishes inside the wait must look as it always did: isErr=%v %q", isErr, text)
	}
	list, _ := call(t, s, "job_list", map[string]any{})
	if strings.Contains(list, `"origin":"run"`) {
		t.Fatalf("a finished foreground run should not stay in the job list: %s", list)
	}
	files, _ := filepath.Glob(filepath.Join(s.config.Jobs.Dir, "*.json"))
	if len(files) != 0 {
		t.Fatalf("a run that was never adopted must not be written to disk: %v", files)
	}
}

// The point of the whole phase: a slow command is not killed, and its handle is
// not lost.
func TestSlowRunIsAdoptedAndNotKilled(t *testing.T) {
	t.Parallel()
	s := adoptServer(t, 300*time.Millisecond)
	dir := t.TempDir()
	start := time.Now()
	text, isErr := slowRun(t, s, "sleep 1; echo finished > marker.txt; echo done", map[string]any{"cwd": dir})
	if isErr {
		t.Fatalf("%q", text)
	}
	if elapsed := time.Since(start); elapsed > 900*time.Millisecond {
		t.Fatalf("the handler waited %s instead of handing over after the soft wait", elapsed)
	}
	id := jobIDFromStillRunning(t, text)
	for _, want := range []string{
		fmt.Sprintf(`job_wait {"id":%q`, id), fmt.Sprintf(`job_logs {"id":%q}`, id), fmt.Sprintf(`job_cancel {"id":%q}`, id),
		"did not stop it", "weir session ends", "one job_wait per job at a time",
	} {
		if !strings.Contains(text, want) {
			t.Errorf("response should contain %q:\n%s", want, text)
		}
	}
	if markerExists(dir) {
		t.Fatal("the command had not finished yet; the test setup is wrong")
	}

	waited, isErr := call(t, s, "job_wait", map[string]any{"id": id, "timeout": 10})
	if isErr || !strings.Contains(waited, `"state":"succeeded"`) {
		t.Fatalf("the adopted run should finish on its own: %v %q", isErr, waited)
	}
	if !markerExists(dir) {
		t.Fatal("the command was stopped before it finished")
	}
}

func TestAdoptedRunKeepsItsOutputInTheLog(t *testing.T) {
	t.Parallel()
	s := adoptServer(t, 200*time.Millisecond)
	text, _ := slowRun(t, s, "echo first; sleep 1; echo $((6*7))-done-line", nil)
	id := jobIDFromStillRunning(t, text)
	if !strings.Contains(text, "first") {
		t.Errorf("the output so far should be shown: %q", text)
	}
	call(t, s, "job_wait", map[string]any{"id": id, "timeout": 10})
	logs, _ := call(t, s, "job_logs", map[string]any{"id": id})
	if !strings.Contains(logs, "42-done-line") || !strings.Contains(logs, "log_id") {
		t.Fatalf("job_logs should show the finished output and the log id: %q", logs)
	}
	if raw := rawJobFile(t, s.config.Jobs.Dir, id); strings.Contains(raw, "42-done-line") {
		t.Fatalf("the job file must not hold output:\n%s", raw)
	}
}

func TestAdoptedRunCanBeCancelled(t *testing.T) {
	s := adoptServer(t, 200*time.Millisecond)
	dir := t.TempDir()
	text, _ := slowRun(t, s, "echo $$ > pid.txt; sleep 30", map[string]any{"cwd": dir})
	id := jobIDFromStillRunning(t, text)
	pid := readPID(t, dir)
	cancelled, isErr := call(t, s, "job_cancel", map[string]any{"id": id})
	if isErr || !strings.Contains(cancelled, `"state":"cancelled"`) {
		t.Fatalf("%v %q", isErr, cancelled)
	}
	if !processGone(pid) {
		t.Fatal("cancelling the job left its command running")
	}
}

// A client that times out during the wait must be able to find the work.
func TestRunIsListedBeforeItsWaitEnds(t *testing.T) {
	s := adoptServer(t, 3*time.Second)
	dir := t.TempDir()
	params, _ := json.Marshal(map[string]any{"command": `sh -c 'echo $$ > pid.txt; sleep 30'`, "cwd": dir})
	done := make(chan struct{})
	go func() {
		defer close(done)
		s.handlers["run"](context.Background(), params)
	}()
	readPID(t, dir)
	list, _ := call(t, s, "job_list", map[string]any{})
	if !strings.Contains(list, `"origin":"run"`) || !strings.Contains(list, `"state":"running"`) {
		t.Fatalf("a running run must be visible in job_list while the caller waits: %s", list)
	}
	s.jobs.Shutdown()
	<-done
}

func TestClientCancellationDuringTheSoftWaitStillKills(t *testing.T) {
	t.Parallel()
	cfg := &Config{
		Commands: map[string]CommandConfig{"sh": {}},
		Defaults: DefaultConfig{Timeout: 10, MaxOutputBytes: 1024, MaxStreamBytes: 1 << 20, SoftWait: 5 * time.Second},
		Jobs:     JobConfig{Dir: t.TempDir(), MaxConcurrent: 2, LogBytes: 1024, Retention: time.Hour},
	}
	r := startTestServerWith(t, cfg)
	dir := t.TempDir()
	r.call(5, "run", fmt.Sprintf(`{"command":"sh -c 'echo $$ > pid.txt; sleep 30'","cwd":%q}`, dir))
	pid := readPID(t, dir)
	r.send(`{"jsonrpc":"2.0","method":"notifications/cancelled","params":{"requestId":5}}`)
	if !processGone(pid) {
		t.Fatal("a client that cancelled during the wait left the command running")
	}
	if text, ok := r.response(5, 1500*time.Millisecond); ok {
		t.Fatalf("a cancelled request must not be answered, got %q", text)
	}
}

func TestExplicitTimeoutStillStopsAnAdoptedRun(t *testing.T) {
	t.Parallel()
	s := adoptServer(t, 200*time.Millisecond)
	text, _ := slowRun(t, s, "sleep 30", map[string]any{"timeout": 1})
	id := jobIDFromStillRunning(t, text)
	waited, _ := call(t, s, "job_wait", map[string]any{"id": id, "timeout": 10})
	if !strings.Contains(waited, `"state":"failed"`) || !strings.Contains(waited, "timed out") {
		t.Fatalf("the timeout should still apply after adoption: %q", waited)
	}
}

func TestShutdownCancelsAdoptedRuns(t *testing.T) {
	s := adoptServer(t, 200*time.Millisecond)
	dir := t.TempDir()
	text, _ := slowRun(t, s, "echo $$ > pid.txt; sleep 30", map[string]any{"cwd": dir})
	id := jobIDFromStillRunning(t, text)
	pid := readPID(t, dir)
	s.jobs.Shutdown()
	if !processGone(pid) {
		t.Fatal("an adopted run outlived weir's shutdown")
	}
	got, err := s.jobs.Get(id)
	if err != nil || got.State != JobCancelled {
		t.Fatalf("state = %v, err = %v; want cancelled", got, err)
	}
}

// Too many background commands are refused before anything spawns.
func TestTooManyRunsAreRefusedBeforeSpawning(t *testing.T) {
	old := maxRunningRuns
	maxRunningRuns = 2
	t.Cleanup(func() { maxRunningRuns = old })
	s := adoptServer(t, 150*time.Millisecond)
	a, _ := slowRun(t, s, "sleep 30", nil)
	b, _ := slowRun(t, s, "sleep 31", nil)
	idA, idB := jobIDFromStillRunning(t, a), jobIDFromStillRunning(t, b)
	dir := t.TempDir()
	text, isErr := slowRun(t, s, "echo started > marker.txt", map[string]any{"cwd": dir})
	if !isErr || !strings.Contains(text, "Nothing was run") || !strings.Contains(text, "job_cancel") {
		t.Fatalf("the third run should be refused with advice: isErr=%v %q", isErr, text)
	}
	time.Sleep(200 * time.Millisecond)
	if markerExists(dir) {
		t.Fatal("a refused run was started")
	}
	call(t, s, "job_cancel", map[string]any{"id": idA})
	call(t, s, "job_cancel", map[string]any{"id": idB})
}

func TestStillRunningResponseMentionsAMatchingJob(t *testing.T) {
	s := adoptServer(t, 150*time.Millisecond)
	dir := t.TempDir()
	first, _ := slowRun(t, s, "sleep 30", map[string]any{"cwd": dir})
	idFirst := jobIDFromStillRunning(t, first)
	second, _ := slowRun(t, s, "sleep 30", map[string]any{"cwd": dir})
	if !strings.Contains(second, "same command") || !strings.Contains(second, idFirst) {
		t.Fatalf("a second identical run should name the first: %q", second)
	}
	if strings.Contains(first, "same command") {
		t.Fatalf("the first run has nothing to mention: %q", first)
	}
	s.jobs.Shutdown()
}

func TestJobWaitReturnsTheOutputOfAFinishedRunByDefault(t *testing.T) {
	s := adoptServer(t, 150*time.Millisecond)
	text, _ := slowRun(t, s, "sleep 0.6; echo $((6*7))-the-answer", nil)
	id := jobIDFromStillRunning(t, text)
	with, isErr := call(t, s, "job_wait", map[string]any{"id": id, "timeout": 10})
	if isErr || !strings.Contains(with, "42-the-answer") {
		t.Fatalf("job_wait should return what run would have returned: %v %q", isErr, with)
	}
	without, _ := call(t, s, "job_wait", map[string]any{"id": id, "timeout": 10, "include_output": false})
	if strings.Contains(without, "42-the-answer") {
		t.Fatalf("include_output false should leave the output out: %q", without)
	}
}

func TestIncludeOutputWorksForAJobStartJobToo(t *testing.T) {
	s := adoptServer(t, 150*time.Millisecond)
	j, err := s.jobs.Start(`sh -c 'echo $((6*7))-job-output'`, "", nil, nil, "test")
	if err != nil {
		t.Fatal(err)
	}
	waitJob(t, s.jobs, j.ID)
	text, isErr := call(t, s, "job_wait", map[string]any{"id": j.ID, "timeout": 5, "include_output": true})
	if isErr || !strings.Contains(text, "42-job-output") {
		t.Fatalf("%v %q", isErr, text)
	}
}
