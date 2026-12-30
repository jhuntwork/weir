package weir

import (
	"fmt"
	"slices"
	"time"
)

// RecordJobNotification is the adapter boundary for the experiment.
// A successful transport write is not evidence that a client processed it.
// Adapters must only record acknowledged after an explicit client receipt.
func (mc *MetricsCollector) RecordJobNotification(jobID, outcome string, textBytes int) {
	if jobID == "" || textBytes < 0 {
		return
	}
	switch outcome {
	case "sent", "send_failed", "acknowledged":
		mc.Record(MetricsEvent{Event: "job_notification", Tool: "job", JobID: jobID, NotificationBytes: textBytes, Outcome: outcome, Allowed: true})
	}
}

const resultWindow = 10 * time.Minute

type jobObservation struct {
	waits, followupBytes    int64
	finish, read, sent, ack time.Time
	state                   string
	peak                    int64
	status                  bool
}

// Rows are sorted by completion time. Join by globally generated job IDs so
// an output read after a session restart still counts. Never guess the owner
// of a short log ID that maps to more than one job.
func reportJobLifecycle(b *reportBuilder, rows []map[string]any) {
	jobs := map[string]*jobObservation{}
	owners := map[string]string{}
	var end time.Time
	var waits, waitBytes int64
	for _, r := range rows {
		end, _ = reportTime(r)
		id := reportString(r["job_id"])
		if r["event"] == "call" && r["tool"] == "job_wait" {
			waits++
			n, _ := reportInt(r, "response_bytes")
			waitBytes += n
		}
		if id == "" {
			continue
		}
		if log := reportString(r["log_id"]); log != "" {
			if prior, ok := owners[log]; ok && prior != id {
				owners[log] = ""
			} else {
				owners[log] = id
			}
		}
		if r["event"] == "job_finished" && jobs[id] == nil {
			peak, _ := reportInt(r, "peak_waiters")
			jobs[id] = &jobObservation{finish: end, state: reportString(r["outcome"]), peak: peak}
		}
	}
	b.section("Background job results")
	b.add(fmt.Sprintf("%d wait calls returned %d bytes across the selected window.", waits, waitBytes))
	if len(jobs) == 0 {
		b.add("No job_finished records. Retrieval and concurrency coverage unavailable.")
		return
	}

	var failures, duplicateSends, matchedWaits, matchedBytes int
	for _, r := range rows {
		kind := reportString(r["event"])
		if kind != "call" && kind != "job_notification" {
			continue
		}
		id := reportString(r["job_id"])
		tool := reportString(r["tool"])
		if tool == "log_query" {
			id = owners[reportString(r["log_id"])]
		}
		j := jobs[id]
		if j == nil {
			continue
		}
		at, _ := reportTime(r)
		if kind == "call" {
			n, _ := reportInt(r, "response_bytes")
			if tool == "job_wait" {
				matchedWaits++
				matchedBytes += int(n)
			}
			if at.Sub(j.finish) <= resultWindow {
				switch tool {
				case "job_wait", "job_get", "job_logs", "job_cancel", "log_query":
					j.followupBytes += n
					if tool == "job_wait" {
						j.waits++
					}
				}
			}
		}
		if at.Before(j.finish) {
			continue
		}
		outcome := reportString(r["outcome"])
		if kind == "job_notification" {
			switch outcome {
			case "sent":
				if at.Sub(j.finish) <= resultWindow {
					n, _ := reportInt(r, "notification_bytes")
					j.followupBytes += n
				}
				if j.sent.IsZero() {
					j.sent = at
				} else {
					duplicateSends++
				}
			case "send_failed":
				failures++
			case "acknowledged":
				if !j.sent.IsZero() && j.ack.IsZero() {
					j.ack = at
				}
			}
			continue
		}
		if reportBoolValue(r, "cancelled") || reportBoolValue(r, "is_error") {
			continue
		}
		if tool == "log_query" {
			if outcome != "found" {
				continue
			}
		} else {
			if outcome != j.state {
				continue
			}
			switch tool {
			case "job_get":
				j.status = true
				continue
			case "job_wait":
				if enabled, set := reportBool(r, "include_output"); set && !enabled {
					j.status = true
					continue
				}
			case "job_logs":
			default:
				continue
			}
		}
		if j.read.IsZero() {
			j.read = at
		}
	}

	var concurrent, ready, within, statusOnly, unread, excluded, sent, ack, afterSend, afterAck int
	var peak, eligibleWaits, eligibleBytes int64
	var delays []int64
	for _, j := range jobs {
		peak = max(peak, j.peak)
		if j.peak > 1 {
			concurrent++
		}
		if !j.sent.IsZero() {
			sent++
			if !j.read.Before(j.sent) {
				afterSend++
			}
			if !j.ack.IsZero() {
				ack++
				if !j.read.Before(j.ack) {
					afterAck++
				}
			}
		}
		if j.state != "succeeded" && j.state != "failed" {
			excluded++
			continue
		}
		if end.Sub(j.finish) < resultWindow {
			continue
		}
		ready++
		eligibleWaits += j.waits
		eligibleBytes += j.followupBytes
		if j.read.IsZero() {
			unread++
			if j.status {
				statusOnly++
			}
			continue
		}
		lag := j.read.Sub(j.finish)
		if lag <= resultWindow {
			within++
		}
		delays = append(delays, lag.Milliseconds())
	}
	b.add(fmt.Sprintf("%d background completions, %d with concurrent waits (%s), maximum %d simultaneous waiters. Linked wait calls: %d (%d bytes).", len(jobs), concurrent, reportPct(concurrent, len(jobs)), peak, matchedWaits, matchedBytes))
	b.add(fmt.Sprintf("%d successful or failed jobs with 10 minutes of follow-up, %d recent, %d other outcomes. Result responses within 10 minutes: %d/%d (%s). No result response observed: %d (%d status only).", ready, len(jobs)-ready-excluded, excluded, within, ready, reportPct(within, ready), unread, statusOnly))
	if ready > 0 {
		b.add(fmt.Sprintf("Per eligible job through 10 minutes after completion: %.2f waits, %.1f follow-up and notification bytes.", float64(eligibleWaits)/float64(ready), float64(eligibleBytes)/float64(ready)))
	}
	if len(delays) > 0 {
		slices.Sort(delays)
		b.add(fmt.Sprintf("Completion to first result response (n=%d): median %d ms, p95 %d ms.", len(delays), delays[(len(delays)-1)/2], delays[(95*len(delays)-1)/100]))
	}
	b.add(fmt.Sprintf("Notification writes: %d jobs, %d additional writes, %d failed attempts. Explicit receipts: %d. First result after write: %d, after receipt: %d.", sent, duplicateSends, failures, ack, afterSend, afterAck))
}
