package weir

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"time"
)

// awaitRun waits for a run for up to the soft wait. If the command finishes in
// that time the response is the one run has always returned. If not, the run is
// handed over to a job and the response says how to follow it: the command is
// never stopped just because the caller stopped waiting.
func (s *Server) awaitRun(ctx context.Context, h *runHandle) *ToolResult {
	var expired <-chan time.Time
	wait := s.config.Defaults.SoftWait
	if wait > 0 {
		t := time.NewTimer(wait)
		defer t.Stop()
		expired = t.C
	}
	select {
	case <-h.done():
	case <-ctx.Done():
		// The client gave up on the call before the wait ended. That is an
		// explicit stop, so the command is stopped, as it always was.
		h.cancel()
		<-h.done()
	case <-expired:
		if job, adopted := h.adopt(); adopted {
			return textResult(s.stillRunning(h, job, wait)).withJob(job)
		}
		<-h.done() // it finished at the boundary: answer normally
	}
	return h.response()
}

// jobCall renders a tool call the way the instructions show them.
func jobCall(tool string, args map[string]any) string {
	var b bytes.Buffer
	enc := json.NewEncoder(&b)
	enc.SetEscapeHTML(false)
	_ = enc.Encode(args) // map keys are sorted, so "id" comes first
	return "  " + tool + " " + strings.TrimSpace(b.String())
}

func lastLines(s string, n int) string {
	s = strings.TrimRight(s, "\n")
	if s == "" {
		return ""
	}
	lines := strings.Split(s, "\n")
	if len(lines) > n {
		lines = lines[len(lines)-n:]
	}
	return strings.Join(lines, "\n")
}

// stillRunning is the response for a run that outlived its soft wait.
func (s *Server) stillRunning(h *runHandle, job *Job, wait time.Duration) string {
	var b strings.Builder
	fmt.Fprintf(&b, "Still running as job %s after %gs. Weir did not stop it: it keeps running until it finishes, or until this weir session ends.\n", job.ID, wait.Seconds())
	if job.Steps > 0 {
		fmt.Fprintf(&b, "It is a sequence of %d steps, now on step %d: `%s`. The rest run after it, and the sequence stops at the first step that fails. job_wait returns the sequence's result.\n", job.Steps, job.Step, quoteArgv(job.Argv))
	}
	b.WriteString("Choose one action. Send one job_wait per job at a time.\n")
	b.WriteString(jobCall("job_wait", map[string]any{"id": job.ID, "timeout": 60, "include_output": true}) + "\n")
	b.WriteString(jobCall("job_logs", map[string]any{"id": job.ID}) + "\n")
	b.WriteString(jobCall("job_cancel", map[string]any{"id": job.ID}) + "\n")

	filters := s.jobs.runFilters(h)
	out, applied := interimOutput(job.Stdout, job.StdoutCut, filters, s.config.Defaults.MaxStreamBytes)
	errOut := lastLines(job.Stderr, 5)
	switch {
	case !applied:
		// Raw lines are what the filters were there to keep out.
		fmt.Fprintf(&b, "\nOutput so far is not shown: %s is applied when the command finishes, and job_wait returns the filtered result.\n", filterNamesOf(filters))
		errOut = ""
		if job.Stderr != "" {
			b.WriteString("It has written to stderr; job_logs shows the most recent lines.\n")
		}
	case out == "" && errOut == "" && len(filters) > 0:
		b.WriteString("\nNo output matching the filters yet.\n")
	case out == "" && errOut == "":
		b.WriteString("\nNo output yet.\n")
	default:
		if len(filters) > 0 {
			b.WriteString("\nOutput so far, filtered:\n")
		} else {
			b.WriteString("\nOutput so far:\n")
		}
		if out != "" {
			b.WriteString(out + "\n")
		}
		for _, line := range strings.Split(errOut, "\n") {
			if line != "" {
				b.WriteString(stderrPrefix + line + "\n")
			}
		}
	}
	if other, ok := s.jobs.matchingRun(h.r); ok {
		since := "a moment"
		if other.StartedAt != nil {
			since = time.Since(*other.StartedAt).Round(time.Second).String()
		}
		fmt.Fprintf(&b, "\nA job with the same command and directory is already running: %s (started %s ago). If that is the same work, follow that job instead of starting another.\n", other.ID, since)
	}
	return b.String()
}

func isTerminal(state JobState) bool {
	switch state {
	case JobSucceeded, JobFailed, JobCancelled, JobInterrupted, JobExpired:
		return true
	}
	return false
}

// jobOutput is the bounded output of a finished job, for job_wait with
// include_output. A run that was adopted returns exactly what run would have
// returned. Any other job gets a view of what it printed, read from its stored
// log when there is one.
func (s *Server) jobOutput(j *Job) (string, []StepView) {
	if resp, ok := s.jobs.runResponse(j.ID); ok && len(resp.Content) > 0 {
		return resp.Content[0].Text, resp.stepViews
	}
	lines, bytes := defaultQueryLines, defaultQueryBytes
	if s.config.Defaults.ViewLines > 0 {
		lines = s.config.Defaults.ViewLines
	}
	if s.config.Defaults.ViewBytes > 0 {
		bytes = s.config.Defaults.ViewBytes
	}
	var merged string
	if j.LogID != "" && s.logs != nil {
		if rc, _, err := s.logs.OpenQuiet(j.LogID); err == nil {
			if data, err := readAllBounded(rc, s.logs.MaxReadBytes()); err == nil {
				merged = string(data)
			}
			rc.Close()
		}
	}
	if merged == "" {
		merged = j.Stdout
		for _, line := range strings.Split(strings.TrimRight(j.Stderr, "\n"), "\n") {
			if line != "" {
				merged += stderrPrefix + line + "\n"
			}
		}
	}
	marker := func(first, last, omitted int, limits string) string {
		if j.LogID != "" {
			return fmt.Sprintf("[... %d lines omitted: log_query {\"id\":%q,\"lines\":\"%d-%d\"}]\n", omitted, j.LogID, first, last)
		}
		return fmt.Sprintf("[... %d lines omitted]\n", omitted)
	}
	v := buildViewMarked(merged, lines, bytes, marker)
	out := v.Body
	for _, n := range v.Notes {
		out += n + "\n"
	}
	return fitWire(out, "read it with job_logs or log_query"), nil
}

// interimOutput is the last lines of a command's output so far, through its
// filters, as the final result will be. Filters that only look at one line at a
// time (grep, grep_v) or at the end (tail) can work on part of the output; head
// can when the start is still held. sort, uniq, wc and jq need all of it, so
// applied is false and nothing should be shown.
func interimOutput(stdout string, cut bool, filters []Filter, maxStream int) (string, bool) {
	if len(filters) == 0 {
		return lastLines(stdout, 10), true
	}
	for _, f := range filters {
		switch f.Type {
		case FilterGrep, FilterGrepV, FilterTail:
		case FilterHead:
			if cut {
				return "", false
			}
		default:
			return "", false
		}
	}
	text := stdout
	if cut {
		// Keep the newest part only, from its first whole line: the gap means the
		// start no longer joins up with it.
		if i := strings.LastIndex(text, " bytes omitted from this log]\n"); i >= 0 {
			text = text[i+len(" bytes omitted from this log]\n"):]
			if j := strings.IndexByte(text, '\n'); j >= 0 {
				text = text[j+1:]
			}
		}
	}
	// A line still being written is not a line yet.
	if i := strings.LastIndexByte(text, '\n'); i >= 0 {
		text = text[:i+1]
	} else {
		text = ""
	}
	out, _, err := ApplyFilterStreamWithLimits(strings.NewReader(text), filters, 0, 0, maxStream)
	if err != nil {
		return "", false
	}
	return lastLines(out, 10), true
}

// filterNamesOf names the filters that wait for the whole output.
func filterNamesOf(filters []Filter) string {
	var names []string
	for _, f := range filters {
		switch f.Type {
		case FilterGrep, FilterGrepV, FilterTail, FilterHead:
			continue
		}
		names = append(names, filterTypeName(f.Type))
	}
	if len(names) == 0 {
		return "the head filter" // head with the start of the output already gone
	}
	if len(names) == 1 {
		return "the " + names[0] + " filter"
	}
	return "the " + strings.Join(names, ", ") + " filters"
}

func filterTypeName(t FilterType) string {
	switch t {
	case FilterGrep:
		return "grep"
	case FilterGrepV:
		return "grep_v"
	case FilterJQ:
		return "jq"
	case FilterJQRaw:
		return "jq_raw"
	case FilterHead:
		return "head"
	case FilterTail:
		return "tail"
	case FilterSort:
		return "sort"
	case FilterUniq:
		return "uniq"
	case FilterWC:
		return "wc"
	}
	return "a"
}
