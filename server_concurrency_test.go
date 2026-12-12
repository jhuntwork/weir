package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"strings"
	"sync"
	"testing"
	"time"
)

type syncBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *syncBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *syncBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

type testRPC struct {
	t    *testing.T
	in   *os.File
	out  *syncBuffer
	done chan error
}

func startTestServer(t *testing.T) *testRPC {
	t.Helper()
	return startTestServerWith(t, &Config{
		Commands: map[string]CommandConfig{"sh": {}},
		Defaults: DefaultConfig{Timeout: 10, MaxOutputBytes: 1024, MaxStreamBytes: 1 << 20},
		Jobs:     JobConfig{Dir: t.TempDir(), MaxConcurrent: 2, LogBytes: 1024, Retention: time.Hour},
	})
}

func startTestServerWith(t *testing.T, cfg *Config) *testRPC {
	t.Helper()
	s := NewServer(cfg, "test", nil)
	pr, pw, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	r := &testRPC{t: t, in: pw, out: &syncBuffer{}, done: make(chan error, 1)}
	go func() {
		err := s.serve(context.Background(), pr, r.out)
		_ = pr.Close()
		r.done <- err
	}()
	t.Cleanup(func() {
		_ = pw.Close()
		select {
		case <-r.done:
		case <-time.After(15 * time.Second):
			t.Error("server did not stop after stdin closed")
		}
	})
	r.send(`{"jsonrpc":"2.0","id":1,"method":"initialize","params":{}}`)
	return r
}

func (r *testRPC) send(line string) {
	r.t.Helper()
	if _, err := io.WriteString(r.in, line+"\n"); err != nil {
		r.t.Fatal(err)
	}
}

func (r *testRPC) call(id int, tool, args string) {
	r.t.Helper()
	r.send(fmt.Sprintf(`{"jsonrpc":"2.0","id":%d,"method":"tools/call","params":{"name":%q,"arguments":%s}}`, id, tool, args))
}

// response waits for the response with the given id and returns its text.
func (r *testRPC) response(id int, within time.Duration) (string, bool) {
	r.t.Helper()
	deadline := time.Now().Add(within)
	for time.Now().Before(deadline) {
		for _, line := range strings.Split(r.out.String(), "\n") {
			var resp struct {
				ID     int `json:"id"`
				Result struct {
					Content []struct {
						Text string `json:"text"`
					} `json:"content"`
				} `json:"result"`
			}
			if json.Unmarshal([]byte(line), &resp) == nil && resp.ID == id && len(resp.Result.Content) > 0 {
				return resp.Result.Content[0].Text, true
			}
		}
		time.Sleep(10 * time.Millisecond)
	}
	return "", false
}

func jobIDFrom(t *testing.T, text string) string {
	t.Helper()
	var j struct {
		ID string `json:"id"`
	}
	if err := json.Unmarshal([]byte(text), &j); err != nil || j.ID == "" {
		t.Fatalf("no job id in %q: %v", text, err)
	}
	return j.ID
}

// A blocked job_wait must not stop a later job_cancel from being served.
func TestServerCancelsJobWhileWaitIsBlocked(t *testing.T) {
	r := startTestServer(t)
	r.call(2, "job_start", `{"command":"sh -c \"sleep 30\"","timeout":60}`)
	text, ok := r.response(2, 3*time.Second)
	if !ok {
		t.Fatal("no job_start response")
	}
	id := jobIDFrom(t, text)

	r.call(3, "job_wait", fmt.Sprintf(`{"id":%q,"timeout":20}`, id))
	time.Sleep(100 * time.Millisecond)
	r.call(4, "job_cancel", fmt.Sprintf(`{"id":%q}`, id))

	if _, ok := r.response(4, 5*time.Second); !ok {
		t.Fatal("job_cancel was not served while job_wait was blocked")
	}
	if _, ok := r.response(3, 5*time.Second); !ok {
		t.Fatal("job_wait did not return after the job was cancelled")
	}
}

// Requests that do not block are handled in arrival order, so a client may
// pipeline job_start and job_get.
func TestServerKeepsPipelinedRequestsOrdered(t *testing.T) {
	r := startTestServer(t)
	r.call(2, "job_start", `{"command":"sh -c \"sleep 0.2\""}`)
	// The job ID is unknown until the first response, so pipeline a list call
	// and check it sees the job started on the line before it.
	r.call(3, "job_list", `{}`)
	text, ok := r.response(3, 3*time.Second)
	if !ok {
		t.Fatal("no job_list response")
	}
	if !strings.Contains(text, `"command":"sh"`) {
		t.Fatalf("job_list did not see the job started just before it: %s", text)
	}
}

// Closing stdin right after a request must not drop that request's response.
func TestServerAnswersInFlightRequestsAfterEOF(t *testing.T) {
	r := startTestServer(t)
	r.call(2, "run", `{"command":"sh -c \"sleep 0.3; echo finished\""}`)
	if err := r.in.Close(); err != nil {
		t.Fatal(err)
	}
	text, ok := r.response(2, 5*time.Second)
	if !ok {
		t.Fatal("in-flight run request got no response after stdin closed")
	}
	if !strings.Contains(text, "finished") {
		t.Fatalf("unexpected run output: %q", text)
	}
}
