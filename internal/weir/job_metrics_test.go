package weir

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"
)

func TestBackgroundCompletionMetrics(t *testing.T) {
	s, dir := sequenceServer(t, nil)
	j, err := s.jobs.Start("sleep 30", "", nil, nil, "test")
	if err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 2)
	for range 2 {
		go func() { _, err := s.jobs.Wait(context.Background(), j.ID, 5*time.Second); done <- err }()
	}
	deadline := time.Now().Add(3 * time.Second)
	for {
		s.jobs.mu.Lock()
		n := s.jobs.jobs[j.ID].waiters
		s.jobs.mu.Unlock()
		if n == 2 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("waiters did not register")
		}
		time.Sleep(time.Millisecond)
	}
	if _, err := s.jobs.Cancel(j.ID); err != nil {
		t.Fatal(err)
	}
	for range 2 {
		if err := <-done; err != nil {
			t.Fatal(err)
		}
	}
	waitJob(t, s.jobs, j.ID)
	records := metricsRecords(t, dir)
	if len(records) != 1 || records[0].Event != "job_finished" || records[0].PeakWaiters != 2 || records[0].Outcome != "cancelled" || records[0].Command != "" {
		t.Fatalf("%+v", records)
	}
}

func TestBackgroundTelemetryWithoutWait(t *testing.T) {
	s, dir := sequenceServer(t, nil)
	start := metricCall(t, s, dir, "job_start", map[string]any{"command": "echo hello"})
	deadline := time.Now().Add(3 * time.Second)
	for {
		j, err := s.jobs.Get(start.JobID)
		if err != nil {
			t.Fatal(err)
		}
		if j.FinishedAt != nil {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("job did not finish")
		}
		time.Sleep(time.Millisecond)
	}
	s.metrics.RecordJobNotification(start.JobID, "unknown", 0)
	s.metrics.RecordJobNotification(start.JobID, "sent", 75)
	s.metrics.RecordJobNotification(start.JobID, "acknowledged", 0)
	rows := loadReportMetrics(dir, "", newReportIssues())
	if len(rows) != 4 {
		t.Fatalf("expected start, completion, send and receipt, got %v", rows)
	}
	var b reportBuilder
	reportJobLifecycle(&b, rows)
	for _, want := range []string{"1 background completions", "maximum 0 simultaneous", "1 recent", "Explicit receipts: 1", "after receipt: 0"} {
		if !strings.Contains(b.text(), want) {
			t.Fatal(b.text())
		}
	}
}

func TestJobResultWindow(t *testing.T) {
	var rows []map[string]any
	add := func(ms int, fields string) {
		var r map[string]any
		if err := json.Unmarshal([]byte(fields), &r); err != nil {
			t.Fatal(err)
		}
		r["ts"] = time.UnixMilli(int64(ms)).UTC().Format(time.RFC3339Nano)
		rows = append(rows, r)
	}
	add(-10, `{"event":"call","tool":"job_wait","job_id":"a","response_bytes":23,"outcome":"running"}`)
	for _, id := range []string{"a", "b", "c", "d", "e"} {
		add(0, `{"event":"job_finished","tool":"job_start","job_id":"`+id+`","outcome":"succeeded","log_id":"log`+id+`"}`)
	}
	add(10, `{"event":"job_notification","job_id":"a","outcome":"sent","notification_bytes":67}`)
	add(12, `{"event":"job_notification","job_id":"a","outcome":"acknowledged"}`)
	add(15, `{"event":"job_notification","job_id":"b","outcome":"send_failed"}`)
	add(18, `{"event":"call","tool":"job_get","job_id":"b","outcome":"succeeded"}`)
	add(22, `{"event":"call","tool":"job_wait","job_id":"b","outcome":"succeeded","include_output":false}`)
	add(30, `{"event":"call","tool":"job_wait","job_id":"a","outcome":"succeeded","response_bytes":10}`)
	add(36, `{"event":"call","tool":"job_logs","job_id":"a","outcome":"succeeded"}`)
	add(40, `{"event":"call","tool":"log_query","log_id":"logc","outcome":"found"}`)
	add(50, `{"event":"call","tool":"job_wait","job_id":"d","outcome":"succeeded","cancelled":true}`)
	add(60, `{"event":"call","tool":"job_logs","job_id":"d","outcome":"succeeded","is_error":true}`)
	add(70, `{"event":"call","tool":"log_query","log_id":"logd","outcome":"found"}`)
	add(80, `{"job_id":"other","log_id":"logd"}`)
	add(600001, `{"event":"call","tool":"job_logs","job_id":"e","outcome":"succeeded"}`)
	var b reportBuilder
	reportJobLifecycle(&b, rows)
	for _, want := range []string{"4 wait calls returned 33 bytes", "within 10 minutes: 2/5", "observed: 2 (1 status only)", "0.80 waits, 20.0 follow-up", "median 40 ms, p95 600001 ms", "1 failed attempts", "after receipt: 1"} {
		if !strings.Contains(b.text(), want) {
			t.Errorf("missing %q in %s", want, b.text())
		}
	}
}
