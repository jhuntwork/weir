package main

import (
	"bytes"
	"math/rand"
	"runtime"
	"strings"
	"testing"
	"time"
)

// The ring grows with the data, up to its limit, so a tiny log does not cost
// the limit.
func TestTailRingGrowsWithTheData(t *testing.T) {
	r := newTailRing(8 << 20)
	r.write([]byte("hello"))
	if cap(r.buf) > 1<<20 {
		t.Fatalf("5 bytes reserved %d bytes", cap(r.buf))
	}
	if got := string(r.bytes()); got != "hello" || r.dropped != 0 {
		t.Fatalf("bytes=%q dropped=%d", got, r.dropped)
	}
}

// Whatever the chunking, the ring must hold exactly the last max bytes and
// count exactly what it dropped. The reference is a plain slice.
func TestTailRingMatchesAReferenceForAnyChunking(t *testing.T) {
	rng := rand.New(rand.NewSource(7))
	for trial := 0; trial < 300; trial++ {
		max := rng.Intn(40)
		r := newTailRing(max)
		var all []byte
		for c := 0; c < rng.Intn(12); c++ {
			chunk := make([]byte, rng.Intn(25))
			rng.Read(chunk)
			r.write(chunk)
			all = append(all, chunk...)

			want := all
			if len(want) > max {
				want = want[len(want)-max:]
			}
			if got := r.bytes(); !bytes.Equal(got, want) {
				t.Fatalf("trial %d max=%d after %d bytes: got %x want %x", trial, max, len(all), got, want)
			}
			if wantDropped := int64(len(all) - len(want)); r.dropped != wantDropped {
				t.Fatalf("trial %d: dropped=%d want %d", trial, r.dropped, wantDropped)
			}
		}
	}
}

// 20 open logs holding five bytes each used to cost 174 MiB.
func TestOpenLogsDoNotPreallocateTheirTail(t *testing.T) {
	h := newLogHarness(t, LogStoreConfig{BudgetBytes: 1 << 30, FairShare: 0.25})
	var before, after runtime.MemStats
	runtime.GC()
	runtime.ReadMemStats(&before)
	var open []*LogWriter
	for i := 0; i < 20; i++ {
		w, err := h.store.Create("p", "cmd")
		if err != nil {
			t.Fatal(err)
		}
		w.Write([]byte("tiny\n"))
		open = append(open, w)
	}
	runtime.ReadMemStats(&after)
	if grown := int64(after.HeapAlloc) - int64(before.HeapAlloc); grown > 32<<20 {
		t.Fatalf("20 tiny open logs grew the heap by %d MiB", grown>>20)
	}
	for _, w := range open {
		w.Abort()
	}
}

// A command that runs for hours must not lose its log to the cleanup sweep.
func TestLogOfAStillRunningCommandIsNotSwept(t *testing.T) {
	h := newLogHarness(t, LogStoreConfig{BudgetBytes: 1 << 30})
	long, err := h.store.Create("p", "long-running")
	if err != nil {
		t.Fatal(err)
	}
	long.Write([]byte("early output\n"))
	h.clock.advance(2 * time.Hour) // the command is still running

	other, _ := h.store.Create("p", "other")
	other.Write([]byte("x\n"))
	if _, err := other.Commit(0, false, false); err != nil { // this commit sweeps
		t.Fatal(err)
	}

	long.Write([]byte("late output\n"))
	m, err := long.Commit(0, false, false)
	if err != nil {
		t.Fatalf("the long-running command's log was removed under it: %v", err)
	}
	if got := readLog(t, h.store, m.ID); got != "early output\nlate output\n" {
		t.Fatalf("log = %q", got)
	}
}

// Retention is counted from when the log is committed. A job that ran for hours
// must not be evicted the moment it finishes because it "started" long ago.
func TestLongRunningLogIsProtectedAtItsOwnCommit(t *testing.T) {
	h := newLogHarness(t, LogStoreConfig{BudgetBytes: 3000, KeepRecent: 5})
	long, err := h.store.Create("p", "terraform apply")
	if err != nil {
		t.Fatal(err)
	}
	buf := make([]byte, 1000)
	h.rng.Read(buf)
	long.Write(buf)

	h.clock.advance(3 * time.Hour)
	for i := 0; i < 8; i++ { // newer logs that push usage over the budget
		h.put("p", 1000, false, true)
	}
	committedAt := h.clock.now()
	m, err := long.Commit(1, true, false)
	if err != nil {
		t.Fatal(err)
	}
	if m.CreatedAt.Before(committedAt.Add(-time.Second)) {
		t.Fatalf("CreatedAt = %s, should be the commit time (%s)", m.CreatedAt, committedAt)
	}
	if !h.exists(m) {
		t.Fatal("a log that just finished was evicted at its own commit")
	}
}

func TestLogIDsAreUniqueAcrossProjects(t *testing.T) {
	h := newLogHarness(t, LogStoreConfig{BudgetBytes: 1 << 30})
	ids := []string{"aaaaaaaa", "aaaaaaaa", "bbbbbbbb"}
	next := 0
	old := randomLogID
	randomLogID = func() (string, error) { id := ids[next]; next++; return id, nil }
	t.Cleanup(func() { randomLogID = old })

	w1, err := h.store.Create("project-a", "one")
	if err != nil {
		t.Fatal(err)
	}
	w1.Write([]byte("x\n"))
	if _, err := w1.Commit(0, false, false); err != nil {
		t.Fatal(err)
	}
	w2, err := h.store.Create("project-b", "two")
	if err != nil {
		t.Fatal(err)
	}
	defer w2.Abort()
	if w2.ID() != "bbbbbbbb" {
		t.Fatalf("id = %s: it reused an id that already names another project's log", w2.ID())
	}
}

func TestLogQueryStreamSelectsStdoutOrStderr(t *testing.T) {
	s := newLoggedServer(t, nil)
	runSh(t, s, `echo out1; sleep 0.2; echo err1 >&2; sleep 0.2; echo out2; sleep 0.2; echo err2 >&2`, map[string]any{"max_lines": 1})
	id := onlyLog(t, s).ID

	stdout, isErr := call(t, s, "log_query", map[string]any{"id": id, "stream": "stdout"})
	if isErr || !strings.HasPrefix(stdout, "out1\nout2\n") || strings.Contains(stdout, "err") {
		t.Fatalf("stdout view = %q", stdout)
	}
	stderr, isErr := call(t, s, "log_query", map[string]any{"id": id, "stream": "stderr"})
	if isErr || !strings.HasPrefix(stderr, "err1\nerr2\n") || strings.Contains(stderr, "[stderr]") || strings.Contains(stderr, "out") {
		t.Fatalf("stderr view (prefix removed) = %q", stderr)
	}
	both, _ := call(t, s, "log_query", map[string]any{"id": id})
	if !strings.Contains(both, "[stderr] err1") || !strings.Contains(both, "out2") {
		t.Fatalf("default view should hold both: %q", both)
	}
}

// One stderr line used to make jq fail on a log of JSON.
func TestLogQueryJQWorksOnStdoutOnly(t *testing.T) {
	requireJQ(t)
	s := newLoggedServer(t, nil)
	runSh(t, s, `echo '{"a":1}'; sleep 0.2; echo warning >&2`, map[string]any{"max_lines": 1})
	id := onlyLog(t, s).ID
	text, isErr := call(t, s, "log_query", map[string]any{
		"id": id, "stream": "stdout", "filters": []map[string]string{{"type": "jq", "expr": ".a"}},
	})
	if isErr || !strings.HasPrefix(text, "1") {
		t.Fatalf("got isErr=%v %q", isErr, text)
	}
}

func TestLogQueryKeepsLineNumbersOfTheWholeLog(t *testing.T) {
	s := newLoggedServer(t, nil)
	runSh(t, s, `echo a; sleep 0.2; echo e >&2; sleep 0.2; echo b`, map[string]any{"max_lines": 1})
	id := onlyLog(t, s).ID
	text, _ := call(t, s, "log_query", map[string]any{"id": id, "stream": "stdout", "grep": "b"})
	if !strings.HasPrefix(text, "3:b") {
		t.Fatalf("line numbers must stay those of the stored log, so lines can be used with them: %q", text)
	}
}

func TestLogQueryRejectsAnUnknownStream(t *testing.T) {
	s := newLoggedServer(t, nil)
	runSh(t, s, "seq 1 5", map[string]any{"max_lines": 1})
	id := onlyLog(t, s).ID
	if text, isErr := call(t, s, "log_query", map[string]any{"id": id, "stream": "stdin"}); !isErr || !strings.Contains(text, "stream") {
		t.Fatalf("got isErr=%v %q", isErr, text)
	}
}

// An expired log must not tell the agent to rerun a command that may have
// changed something.
func TestMissingLogMessageDoesNotAdviseARerun(t *testing.T) {
	s := newLoggedServer(t, nil)
	text, isErr := call(t, s, "log_query", map[string]any{"id": "deadbeef"})
	if !isErr {
		t.Fatalf("expected an error, got %q", text)
	}
	lower := strings.ToLower(text)
	if strings.Contains(lower, "rerun the command") || strings.Contains(lower, "run it again") {
		t.Errorf("must not advise a rerun: %s", text)
	}
	for _, want := range []string{"log_list", "state"} {
		if !strings.Contains(text, want) {
			t.Errorf("should mention %q: %s", want, text)
		}
	}
}
