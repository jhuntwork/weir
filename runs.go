package main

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
			return textResult(s.stillRunning(h, job, wait))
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
	b.WriteString("Follow it with:\n")
	b.WriteString(jobCall("job_wait", map[string]any{"id": job.ID, "timeout": 60, "include_output": true}) + "\n")
	b.WriteString(jobCall("job_logs", map[string]any{"id": job.ID}) + "\n")
	b.WriteString(jobCall("job_cancel", map[string]any{"id": job.ID}) + "\n")

	out, errOut := lastLines(job.Stdout, 10), lastLines(job.Stderr, 5)
	switch {
	case out == "" && errOut == "":
		b.WriteString("\nNo output yet.\n")
	default:
		b.WriteString("\nOutput so far:\n")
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
func (s *Server) jobOutput(j *Job) string {
	if resp, ok := s.jobs.runResponse(j.ID); ok && len(resp.Content) > 0 {
		return resp.Content[0].Text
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
	marker := func(first, last, omitted int) string {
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
	return fitWire(out, "read it with job_logs or log_query")
}
