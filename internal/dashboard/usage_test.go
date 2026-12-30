package dashboard

import (
	"testing"
	"time"

	"github.com/jhuntwork/weir/internal/weir"
)

func TestExecutionReuse(t *testing.T) {
	var u usage
	logs := map[string]*logUsage{}
	base := time.Now()
	query := func(id string, delta int) {
		u.record(logs, base.Add(time.Duration(delta)*time.Second), &weir.MetricsEvent{
			Event: "call", Tool: "log_query", LogID: id, Outcome: "found", Session: "later", ResponseBytes: 30, DurationMs: 2, WireBytes: 80})
	}
	run := func(id, job string) {
		u.record(logs, base, &weir.MetricsEvent{
			Tool: "run", JobID: job, LogID: id, Session: "original", Allowed: true, DurationMs: 700})
	}
	// Queries may be scanned first and may cross session boundaries.
	query("a", 2)
	query("a", 5)
	query("absent", 1)
	query("collision", 2)
	query("future", -1)
	run("a", "job")
	run("collision", "first")
	run("collision", "second")
	run("future", "third")
	u.record(logs, base, &weir.MetricsEvent{Event: "call", Tool: "run", JobID: "job", LogID: "a", ResponseBytes: 100})
	u.record(logs, base, &weir.MetricsEvent{Event: "call", Tool: "log_query", LogID: "a", IsError: true, ResponseBytes: 10})
	u.record(logs, base, &weir.MetricsEvent{Event: "call", Tool: "log_query", LogID: "a", Outcome: "found", Cancelled: true})
	u.record(logs, base, &weir.MetricsEvent{Event: "call", Tool: "find", ResponseBytes: 11})
	u.record(logs, base, &weir.MetricsEvent{Event: "call", Tool: "job_wait", ResponseBytes: 25})
	u.summarize(logs)
	if u.Reads != 5 || u.UniqueLogs != 4 || u.LinkedReads != 2 || u.LinkedLogs != 1 || u.OriginalMS != 700 || u.ReplayMS != 1400 || u.ReadMS != 10 || u.ReadBytes != 150 || u.ReadErrors != 1 {
		t.Fatalf("reuse %+v", u)
	}
	if u.ResponseBytes != 296 || u.FollowupBytes != 185 || u.StartBytes != 100 || u.OtherBytes != 11 || u.WireBytes != 400 || u.WireCalls != 5 {
		t.Fatalf("cost %+v", u)
	}
}

func TestBackgroundLogReuse(t *testing.T) {
	var u usage
	logs := map[string]*logUsage{}
	now := time.Now()
	for _, e := range []weir.MetricsEvent{
		{Tool: "run", Allowed: true, LogID: "step", DurationMs: 15},
		{Event: "job_finished", Tool: "run", LogID: "step", DurationMs: 42},
		{Event: "job_finished", Tool: "job_start", LogID: "old"},
		{Event: "job_finished", Tool: "job_start", LogID: "explicit", DurationMs: 50},
	} {
		u.record(logs, now, &e)
	}
	for _, id := range []string{"step", "old", "explicit"} {
		u.record(logs, now, &weir.MetricsEvent{Event: "call", Tool: "log_query", LogID: id, Outcome: "found"})
	}
	u.summarize(logs)
	if u.LinkedReads != 2 || u.OriginalMS != 65 || u.ReplayMS != 65 {
		t.Fatalf("%+v", u)
	}
}
