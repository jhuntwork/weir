package weir

import (
	"fmt"
	"sort"
	"time"
)

// Only emit aggregate counts. Commands, paths and identifiers are join keys,
// never labels. loadReportMetrics returns rows ordered by completion time.
func reportBehavior(b *reportBuilder, rows []map[string]any) {
	b.section("Behavior signals (review candidates, not proven waste)")
	if len(rows) == 0 {
		b.add("No metrics in this window.")
		return
	}
	b.add(reportWindow(rows))
	var runs, waits, responses []map[string]any
	for _, r := range rows {
		switch reportString(r["event"]) {
		case "call":
			switch r["tool"] {
			case "job_wait":
				waits = append(waits, r)
			case "run":
				responses = append(responses, r)
			}
		case "":
			if r["tool"] == "run" {
				runs = append(runs, r)
			}
		}
	}
	reportWaitOverlap(b, waits)
	reportJobLifecycle(b, rows)
	reportRetrySignals(b, runs)
	reportResponseTail(b, responses, runs)
}

type waitJobKey struct{ session, id string }
type waitSelector struct {
	waitJobKey
	timeout int64
	output  bool
}

// WaitStats accumulates job_wait completions in timestamp order.
// The zero value is ready for use. Omitted include_output means true.
type WaitStats struct {
	last                                     map[waitSelector]time.Time
	jobs                                     map[waitJobKey]int
	Linked, Running, Long, Overlap, Measured int
	OverlapBytes                             int64
}

// Observe records a non-cancelled wait using the completion timestamp.
func (w *WaitStats) Observe(end time.Time, session, id string, timeout int64, output bool, ms int64, running bool, size int64) {
	if session == "" || id == "" {
		return
	}
	if w.jobs == nil {
		w.jobs = make(map[waitJobKey]int)
		w.last = make(map[waitSelector]time.Time)
	}
	job := waitJobKey{session, id}
	w.Linked++
	w.jobs[job]++
	if running {
		w.Running++
		if ms >= 100000 {
			w.Long++
		}
	}
	if timeout <= 0 {
		return
	}
	key := waitSelector{job, timeout, output}
	// Allow a second of uncertainty for timestamps rounded down to seconds.
	if prev, ok := w.last[key]; ok {
		if end.Before(prev) {
			return
		}
		if ms > 0 {
			w.Measured++
			if ms > end.Sub(prev).Milliseconds()+1000 {
				w.Overlap++
				w.OverlapBytes += size
			}
		}
	}
	w.last[key] = end
}

// RaisedByteLimit reports an explicit override above the default view budget.
func RaisedByteLimit(limit int64) bool { return limit == 0 || limit > defaultViewBytes }

func reportWaitOverlap(b *reportBuilder, waits []map[string]any) {
	var w WaitStats
	for _, r := range waits {
		if reportBoolValue(r, "cancelled") {
			continue
		}
		end, _ := reportTime(r)
		timeout, _ := reportInt(r, "requested_timeout")
		output, set := reportBool(r, "include_output")
		ms, _ := reportInt(r, "duration_ms")
		size, _ := reportInt(r, "response_bytes")
		w.Observe(end, reportString(r["session"]), reportString(r["job_id"]), timeout, !set || output, ms, r["outcome"] == "running", size)
	}
	frequent, peak := 0, 0
	for _, n := range w.jobs {
		if n >= 5 {
			frequent++
		}
		peak = max(peak, n)
	}
	b.section("Job waits")
	b.add(fmt.Sprintf("%d/%d waits linked to a session and job (cancelled calls excluded). %d jobs, %d with 5+ waits, maximum %d.", w.Linked, len(waits), len(w.jobs), frequent, peak))
	b.add(fmt.Sprintf("%d still running, %d of those waited at least 100s. Likely overlapping waits with matching options: %d/%d timed repeats (%s), %d response bytes.", w.Running, w.Long, w.Overlap, w.Measured, reportPct(w.Overlap, w.Measured), w.OverlapBytes))
}

func reportRetrySignals(b *reportBuilder, runs []map[string]any) {
	type identity struct{ session, cwd, command, stdin, env string }
	last := map[identity]map[string]any{}
	var exits, broad, accepted, eligible, repeats, changed, logged, failed int
	for _, r := range runs {
		code, ok := reportInt(r, "exit_code")
		if !ok || !reportBoolValue(r, "allowed") || reportString(r["rejection_reason"]) != "" {
			continue
		}
		exits++
		success := reportSuccessful(r)
		if codes, _ := r["ok_exit"].([]any); len(codes) >= 3 {
			broad++
			if success && code != 0 {
				accepted++
			}
		}
		k := identity{reportString(r["session"]), reportString(r["cwd"]), reportString(r["command"]), reportString(r["stdin_sha256"]), reportString(r["env"])}
		if k.session == "" || k.cwd == "" || k.command == "" || MissingStdinDigest(reportCommandName(r), k.stdin) {
			continue
		}
		eligible++
		prev := last[k]
		last[k] = r
		if prev == nil {
			continue
		}
		now, _ := reportTime(r)
		then, _ := reportTime(prev)
		if now.Sub(then) >= RepeatWindow {
			continue
		}
		priorOK := reportSuccessful(prev)
		if !success && !priorOK {
			failed++
		}
		if !success || !priorOK {
			continue
		}
		repeats++
		if changedView(r, prev) {
			changed++
			if reportString(prev["log_id"]) != "" {
				logged++
			}
		}
	}
	b.section("Repeated commands and exit handling")
	b.add(fmt.Sprintf("%d comparable exits of %d. Within %s: %d successful repeat pairs (%s of comparable exits), %d failure pairs.", eligible, exits, RepeatWindow, repeats, reportPct(repeats, eligible), failed))
	b.add(fmt.Sprintf("%d successful repeats changed view options; %d had a previous log ID. Log availability and input stability are unknown.", changed, logged))
	b.add(fmt.Sprintf("%d/%d exits used 3+ ok_exit entries; %d accepted a nonzero exit.", broad, exits, accepted))
}

func changedView(a, p map[string]any) bool {
	for _, key := range []string{"filters", "requested_max_lines", "requested_max_bytes"} {
		if reportString(a[key]) != reportString(p[key]) {
			return true
		}
	}
	return false
}

func reportResponseTail(b *reportBuilder, calls, runs []map[string]any) {
	// A sequence shares one response across steps. Only attribute a budget
	// when a single command record matches both the session and job.
	type key struct{ session, job string }
	identity := func(r map[string]any) key { return key{reportString(r["session"]), reportString(r["job_id"])} }
	single := map[key]map[string]any{}
	for _, r := range runs {
		k := identity(r)
		if k.session == "" || k.job == "" {
			continue
		}
		if _, seen := single[k]; seen || reportString(r["sequence_id"]) != "" {
			single[k] = nil
		} else {
			single[k] = r
		}
	}
	type response struct {
		bytes int64
		id    key
	}
	var sizes []response
	var total, tail, raisedBytes int64
	for _, r := range calls {
		if n, ok := reportInt(r, "response_bytes"); ok && n >= 0 && !reportBoolValue(r, "cancelled") {
			sizes = append(sizes, response{n, identity(r)})
			total += n
		}
	}
	b.section("Run response concentration")
	if total == 0 {
		b.add("No positive response sizes.")
		return
	}
	sort.SliceStable(sizes, func(i, j int) bool { return sizes[i].bytes > sizes[j].bytes })
	count := (len(sizes) + 19) / 20
	var linked, raised int
	for _, v := range sizes[:count] {
		tail += v.bytes
		if r := single[v.id]; r != nil {
			linked++
			if limit, ok := reportInt(r, "requested_max_bytes"); ok && RaisedByteLimit(limit) {
				raised++
				raisedBytes += v.bytes
			}
		}
	}
	b.add(fmt.Sprintf("Largest 5%% rounded up (%d of %d measured, %d calls total): %d/%d bytes (%.2f%%).", count, len(sizes), len(calls), tail, total, 100*float64(tail)/float64(total)))
	b.add(fmt.Sprintf("Of these, %d matched single commands. %d explicitly disabled or raised the %d-byte default (%d response bytes).", linked, raised, defaultViewBytes, raisedBytes))
}

// Transcript readers deduplicate tool-use IDs before this step. A message
// may contain many waits for different jobs, which is often intentional.
func reportWaitMessages(b *reportBuilder, calls []reportTranscriptCall, rows []map[string]any) {
	observed := map[string]bool{}
	for _, r := range rows {
		if r["event"] == "call" && r["tool"] == "job_wait" {
			observed[reportString(r["job_id"])] = true
		}
	}
	type key struct{ file, message, job string }
	groups := map[key]int{}
	type options struct {
		key
		timeout int64
		output  bool
	}
	seen := map[options]bool{}
	var waits, linked, extra, clusters, matching int
	for _, c := range calls {
		if c.Name != "mcp__weir__job_wait" {
			continue
		}
		waits++
		id := reportString(c.Input["id"])
		if id == "" || c.MessageID == "" || !observed[id] {
			continue
		}
		linked++
		k := key{c.File, c.MessageID, id}
		if timeout, ok := reportInt(c.Input, "timeout"); ok && timeout > 0 {
			output, set := reportBool(c.Input, "include_output")
			opt := options{k, timeout, !set || output}
			if seen[opt] {
				matching++
			}
			seen[opt] = true
		}
		groups[k]++
		if groups[k] == 2 {
			clusters++
		}
		if groups[k] > 1 {
			extra++
		}
	}
	b.section("Transcript waits")
	b.add(fmt.Sprintf("%d/%d waits have a message ID and an observed job ID. %d message/job groups repeated a wait, with %d additional calls (%s of linked waits). %d repeated the same timeout and output options.", linked, waits, clusters, extra, reportPct(extra, linked), matching))
}
