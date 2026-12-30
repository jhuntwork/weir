package dashboard

import (
	"time"

	"github.com/jhuntwork/weir/internal/weir"
)

type usage struct {
	ResponseBytes, WireBytes, WireCalls      int
	StartBytes, FollowupBytes, OtherBytes    int
	Reads, ReadBytes, ReadErrors, UniqueLogs int
	ReadMS                                   int64
	LinkedLogs, LinkedReads                  int
	OriginalMS, ReplayMS                     int64
}

// Log queries can come from later sessions. Keep only the fields needed
// to join them after scanning, since merged files can arrive out of order.
type logUsage struct {
	job       string
	ambiguous bool
	completed time.Time
	ms        int64
	reads     []time.Time
}

func (u *usage) record(logs map[string]*logUsage, at time.Time, e *weir.MetricsEvent) {
	if e.Event == "call" && !e.Cancelled {
		u.ResponseBytes += e.ResponseBytes
		if e.WireBytes > 0 {
			u.WireCalls++
			u.WireBytes += e.WireBytes
		}
		switch e.Tool {
		case "run", "job_start":
			u.StartBytes += e.ResponseBytes
		case "job_get", "job_wait", "job_cancel", "job_logs", "log_query":
			u.FollowupBytes += e.ResponseBytes
		default:
			u.OtherBytes += e.ResponseBytes
		}
		if e.Tool == "log_query" {
			if e.IsError || e.Outcome != "found" {
				u.ReadErrors++
				return
			}
			u.Reads++
			u.ReadBytes += e.ResponseBytes
			u.ReadMS += e.DurationMs
		}
	}
	if e.LogID == "" {
		return
	}
	l := logs[e.LogID]
	if l == nil {
		l = &logUsage{}
		logs[e.LogID] = l
	}
	if e.JobID != "" {
		if l.job != "" && l.job != e.JobID {
			l.ambiguous = true
		}
		l.job = e.JobID
	}
	if e.Event == "call" && e.Tool == "log_query" && !e.Cancelled {
		l.reads = append(l.reads, at)
	}
	// A handed-over run already has a command record per step. Only
	// explicit jobs need their finish record as the source of runtime.
	// Older job_finished records omit duration, so require a positive value.
	run := e.Event == "" && e.Tool == "run" && e.Allowed && e.RejectionReason == ""
	explicit := e.Event == "job_finished" && e.Tool == "job_start" && e.DurationMs > 0
	if run || explicit {
		if !l.completed.IsZero() {
			l.ambiguous = true
		}
		l.completed = at
		l.ms = e.DurationMs
	}
}

func (u *usage) summarize(logs map[string]*logUsage) {
	for _, l := range logs {
		if len(l.reads) == 0 {
			continue
		}
		u.UniqueLogs++
		if l.ambiguous || l.completed.IsZero() {
			continue
		}
		linked := false
		for _, at := range l.reads {
			if at.Before(l.completed) {
				continue
			}
			if !linked {
				u.LinkedLogs++
				u.OriginalMS += l.ms
				linked = true
			}
			u.LinkedReads++
			u.ReplayMS += l.ms
		}
	}
}
