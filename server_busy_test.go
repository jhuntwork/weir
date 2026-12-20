package main

import (
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"
)

// startJobForWaiting starts a long job and returns its id.
func startJobForWaiting(t *testing.T, r *testRPC, id int) string {
	t.Helper()
	r.call(id, "job_start", `{"command":"sh -c \"echo up; sleep 60\"","timeout":0}`)
	text, ok := r.response(id, 5*time.Second)
	if !ok {
		t.Fatal("no job_start response")
	}
	return jobIDFrom(t, text)
}

// With every slot taken, the reader must still read: a refused request gets an
// answer at once, quick requests are served, and job_cancel gets through.
func TestReaderStaysResponsiveWhenEverySlotIsTaken(t *testing.T) {
	r := startTestServer(t)
	jobID := startJobForWaiting(t, r, 2)
	for i := 0; i < maxInFlight; i++ {
		r.call(10+i, "job_wait", fmt.Sprintf(`{"id":%q,"timeout":60}`, jobID))
	}
	time.Sleep(300 * time.Millisecond) // let the waits occupy their slots

	r.call(100, "run", `{"command":"sh -c \"echo hi\""}`)
	text, ok := r.response(100, 3*time.Second)
	if !ok {
		t.Fatal("the reader is blocked: a request beyond the limit got no answer")
	}
	if !strings.Contains(text, "busy") || !strings.Contains(text, "Nothing was run") {
		t.Fatalf("the refusal should say weir is busy and that nothing ran: %q", text)
	}

	r.call(101, "job_get", fmt.Sprintf(`{"id":%q}`, jobID))
	if _, ok := r.response(101, 3*time.Second); !ok {
		t.Fatal("a quick request was not served while every slot was taken")
	}

	r.call(102, "job_cancel", fmt.Sprintf(`{"id":%q}`, jobID))
	cancelled, ok := r.response(102, 10*time.Second)
	if !ok || !strings.Contains(cancelled, "cancelled") {
		t.Fatalf("job_cancel must get through when the slots are full: ok=%v %q", ok, cancelled)
	}
	if _, ok := r.response(10, 10*time.Second); !ok {
		t.Fatal("the waits should return once the job is cancelled")
	}
}

func TestClientCancellationStopsTheCommandAndSendsNoResponse(t *testing.T) {
	t.Parallel()
	r := startTestServer(t)
	dir := t.TempDir()
	r.call(5, "run", fmt.Sprintf(`{"command":"sh -c 'echo $$ > pid.txt; sleep 30'","cwd":%q}`, dir))

	var pid int
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if data, err := os.ReadFile(filepath.Join(dir, "pid.txt")); err == nil {
			if n, err := strconv.Atoi(strings.TrimSpace(string(data))); err == nil {
				pid = n
				break
			}
		}
		time.Sleep(20 * time.Millisecond)
	}
	if pid == 0 {
		t.Fatal("the command never started")
	}

	r.send(`{"jsonrpc":"2.0","method":"notifications/cancelled","params":{"requestId":5,"reason":"user pressed escape"}}`)

	gone := false
	for i := 0; i < 100 && !gone; i++ {
		gone = syscall.Kill(pid, 0) != nil
		time.Sleep(50 * time.Millisecond)
	}
	if !gone {
		t.Fatal("a cancelled request left its command running")
	}
	if text, ok := r.response(5, 1500*time.Millisecond); ok {
		t.Fatalf("a cancelled request must not be answered, got %q", text)
	}

	r.call(6, "run", `{"command":"sh -c \"echo still-works\""}`)
	if text, ok := r.response(6, 5*time.Second); !ok || !strings.Contains(text, "still-works") {
		t.Fatalf("the server should keep working after a cancellation: ok=%v %q", ok, text)
	}
}

func TestCancellationOfAnUnknownRequestIsHarmless(t *testing.T) {
	r := startTestServer(t)
	r.send(`{"jsonrpc":"2.0","method":"notifications/cancelled","params":{"requestId":999}}`)
	r.send(`{"jsonrpc":"2.0","method":"notifications/cancelled","params":{}}`)
	r.send(`{"jsonrpc":"2.0","method":"notifications/cancelled"}`)
	r.call(7, "run", `{"command":"sh -c \"echo fine\""}`)
	if text, ok := r.response(7, 5*time.Second); !ok || !strings.Contains(text, "fine") {
		t.Fatalf("ok=%v %q", ok, text)
	}
}
