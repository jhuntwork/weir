package weir

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"strings"
	"time"
	"unicode/utf8"
)

// objectSchema is a tool's input schema. A tool with no required arguments
// leaves required out: JSON Schema wants an array there, and a nil slice would
// be sent as null, which clients that validate tool lists reject.
func objectSchema(properties map[string]any, required ...string) map[string]any {
	schema := map[string]any{"type": "object", "properties": properties}
	if len(required) > 0 {
		schema["required"] = required
	}
	return schema
}

const (
	defaultJobListLimit = 50
	maxJobListLimit     = 100
	defaultJobLogBytes  = 32 * 1024
	maxJobLogBytes      = 64 * 1024
	defaultJobLogLines  = 1000
	maxJobLogLines      = 5000
)

type jobMetadata struct {
	ID             string     `json:"id"`
	State          JobState   `json:"state"`
	Command        string     `json:"command"`
	Argv           []string   `json:"argv"`
	Cwd            string     `json:"cwd,omitempty"`
	Env            []string   `json:"env,omitempty"`
	TimeoutSeconds int        `json:"timeout_seconds,omitempty"`
	Attribution    string     `json:"attribution,omitempty"`
	EffectScope    string     `json:"effect_scope"`
	CreatedAt      time.Time  `json:"created_at"`
	StartedAt      *time.Time `json:"started_at,omitempty"`
	FinishedAt     *time.Time `json:"finished_at,omitempty"`
	DurationMs     int64      `json:"duration_ms,omitempty"`
	PID            int        `json:"pid,omitempty"`
	PGID           int        `json:"pgid,omitempty"`
	ExitCode       *int       `json:"exit_code,omitempty"`
	TerminalError  string     `json:"terminal_error,omitempty"`
	StdoutCut      bool       `json:"stdout_truncated,omitempty"`
	StderrCut      bool       `json:"stderr_truncated,omitempty"`
	LogID          string     `json:"log_id,omitempty"`
	Origin         string     `json:"origin,omitempty"`
	Step           int        `json:"step,omitempty"`
	Steps          int        `json:"steps,omitempty"`
}

func metadataFor(job *Job) *jobMetadata {
	return &jobMetadata{
		ID:             job.ID,
		State:          job.State,
		Command:        job.Command,
		Argv:           append([]string(nil), job.Argv...),
		Cwd:            job.Cwd,
		Env:            append([]string(nil), job.Env...),
		TimeoutSeconds: job.TimeoutSeconds,
		Attribution:    job.Attribution,
		EffectScope:    job.EffectScope,
		CreatedAt:      job.CreatedAt,
		StartedAt:      job.StartedAt,
		FinishedAt:     job.FinishedAt,
		DurationMs:     job.DurationMs,
		PID:            job.PID,
		PGID:           job.PGID,
		ExitCode:       job.ExitCode,
		TerminalError:  job.TerminalError,
		StdoutCut:      job.StdoutCut,
		Step:           job.Step,
		Steps:          job.Steps,
		StderrCut:      job.StderrCut,
		LogID:          job.LogID,
		Origin:         job.Origin,
	}
}

func metadataText(job *Job) *ToolResult {
	return jobText(metadataFor(job)).withJob(job)
}

func (r *ToolResult) withJob(j *Job) *ToolResult {
	r.jobID, r.logID, r.outcome = j.ID, j.LogID, string(j.State)
	return r
}

func missingResult(message string) *ToolResult {
	r := errorResult(message)
	r.outcome = "not_found"
	return r
}

// boundJobLog keeps the most recent lines and bytes of a captured log. A caller
// watching a job wants what it printed last.
func boundJobLog(value string, maxBytes, maxLines int) (string, bool) {
	truncated := false
	if total := countLines(value); total > maxLines {
		start := 0
		for skipped := 0; skipped < total-maxLines; skipped++ {
			relative := strings.IndexByte(value[start:], byte(10))
			if relative < 0 {
				break
			}
			start += relative + 1
		}
		value = value[start:]
		truncated = true
	}
	if len(value) > maxBytes {
		value = value[len(value)-maxBytes:]
		for len(value) > 0 && !utf8.RuneStart(value[0]) {
			value = value[1:]
		}
		truncated = true
	}
	return value, truncated
}

func (s *Server) registerJobTools() {
	s.register(Tool{Name: "job_start", Description: "Start a command and do not wait for it, for example a dev server you only want to watch, or a build you will check later. It returns a job id immediately. A run that takes longer than its wait becomes a job by itself, so you do not need this just because a command is slow. Use one job_wait for the result, job_logs for progress, or job_cancel to stop it. A job has no time limit unless you pass timeout; the operator's --timeout applies when you omit it. Jobs run until they finish or the weir session ends. This is not a detached shell, and cancelling does not undo anything the command already changed elsewhere.", InputSchema: objectSchema(map[string]any{
		"command": map[string]any{"type": "string", "description": "One plain command with arguments. No pipes, redirects or && (see run)."}, "cwd": map[string]any{"type": "string", "description": "Working directory. Defaults to the directory weir was started in."}, "env": map[string]any{"type": "object", "additionalProperties": map[string]any{"type": "string"}, "description": "Environment variables for the command."}, "timeout": map[string]any{"type": "integer", "minimum": 0, "description": "Seconds before the job is stopped. Omit to use weir's default, which is no limit unless the operator set --timeout. 0 means no limit."}, "attribution": map[string]any{"type": "string", "description": "Optional label to recognise the job later."},
	}, "command")}, s.handleJobStart)
	s.register(Tool{Name: "job_get", Description: "Get one job's observable lifecycle state, outcome, and bounded captured metadata.", InputSchema: objectSchema(map[string]any{"id": map[string]any{"type": "string"}}, "id")}, s.handleJobGet)
	s.register(Tool{Name: "job_wait", Description: "Wait for one job. Send one job_wait per job at a time. Parallel waits are useful only for different IDs. The result includes output by default. If still running, wait again after this call returns. A wait timeout never cancels the job.", InputSchema: objectSchema(map[string]any{
		"id": map[string]any{"type": "string"}, "timeout": map[string]any{"type": "integer", "minimum": 1, "maximum": 300, "description": "Seconds to wait for the job to finish."}, "include_output": map[string]any{"type": "boolean", "description": "When the job has finished, its bounded output is included in the response (default true; pass false to leave it out). For a run that was handed over to a job, this is exactly what run would have returned."},
	}, "id", "timeout")}, s.handleJobWait)
	s.register(Tool{Name: "job_list", Description: "List a bounded page of inspectable local job metadata in newest-first order.", InputSchema: objectSchema(map[string]any{
		"limit":  map[string]any{"type": "integer", "minimum": 1, "maximum": maxJobListLimit},
		"offset": map[string]any{"type": "integer", "minimum": 0},
	})}, s.handleJobList)
	s.register(Tool{Name: "job_logs", Description: "Read the most recent captured stdout and stderr of one job (the last lines and bytes, within explicit bounds), with capture and response truncation flags. While a job runs this is the live tail. When it ends, the complete output is stored and the response carries a log_id: use log_query to search it or read any line range.", InputSchema: objectSchema(map[string]any{
		"id":        map[string]any{"type": "string"},
		"max_bytes": map[string]any{"type": "integer", "minimum": 1, "maximum": maxJobLogBytes},
		"max_lines": map[string]any{"type": "integer", "minimum": 1, "maximum": maxJobLogLines},
	}, "id")}, s.handleJobLogs)
	s.register(Tool{Name: "job_cancel", Description: "Cancel a Weir-owned local process tree and wait until its direct child is reaped.", InputSchema: objectSchema(map[string]any{"id": map[string]any{"type": "string"}}, "id")}, s.handleJobCancel)
	s.register(Tool{Name: "job_cleanup", Description: "Mark terminal jobs past the configured retention as expired and clear their bounded logs.", InputSchema: objectSchema(map[string]any{})}, s.handleJobCleanup)
}

type jobStartArgs struct {
	Command, Cwd, Attribution string
	Env                       map[string]string
	Timeout                   *int // nil: inherit the default, 0: no limit
}

func decodeJobID(params json.RawMessage) (string, error) {
	var p struct {
		ID string `json:"id"`
	}
	if err := json.Unmarshal(params, &p); err != nil {
		return "", err
	}
	if p.ID == "" {
		return "", fmt.Errorf("id is required")
	}
	return p.ID, nil
}
func jobText(value any) *ToolResult {
	data, err := json.Marshal(value)
	if err != nil {
		return errorResult(err.Error())
	}
	return textResult(string(data))
}
func (s *Server) handleJobStart(_ context.Context, params json.RawMessage) *ToolResult {
	var p jobStartArgs
	if err := json.Unmarshal(params, &p); err != nil {
		return errorResult("parse params: " + err.Error())
	}
	if p.Command == "" {
		return errorResult("command is required")
	}
	j, err := s.jobs.Start(p.Command, p.Cwd, p.Env, p.Timeout, p.Attribution)
	if err != nil {
		return errorResult(err.Error())
	}
	return metadataText(j)
}
func (s *Server) handleJobGet(_ context.Context, params json.RawMessage) *ToolResult {
	id, err := decodeJobID(params)
	if err != nil {
		return errorResult(err.Error())
	}
	j, err := s.jobs.Get(id)
	if err != nil {
		return missingResult("job not found")
	}
	return metadataText(j)
}
func (s *Server) handleJobWait(ctx context.Context, params json.RawMessage) *ToolResult {
	var p struct {
		ID            string `json:"id"`
		Timeout       int    `json:"timeout"`
		IncludeOutput *bool  `json:"include_output"`
	}
	if err := json.Unmarshal(params, &p); err != nil {
		return errorResult("parse params: " + err.Error())
	}
	if p.ID == "" {
		return errorResult("id is required")
	}
	if p.Timeout < 1 || p.Timeout > 300 {
		return errorResult("timeout must be between 1 and 300 seconds")
	}
	j, err := s.jobs.Wait(ctx, p.ID, time.Duration(p.Timeout)*time.Second)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return missingResult("job not found")
		}
		return errorResult(err.Error())
	}
	// Waiting for a job and wanting its result are the same intent, so the output
	// comes with the wait unless the caller says it does not want it.
	if (p.IncludeOutput == nil || *p.IncludeOutput) && isTerminal(j.State) {
		output, views := s.jobOutput(j)
		answer := jobText(struct {
			*jobMetadata
			Output string `json:"output,omitempty"`
		}{metadataFor(j), output}).withJob(j)
		answer.stepViews = views
		return answer
	}
	return metadataText(j)
}
func (s *Server) handleJobList(_ context.Context, params json.RawMessage) *ToolResult {
	var p struct {
		Limit  *int `json:"limit,omitempty"`
		Offset int  `json:"offset,omitempty"`
	}
	if err := json.Unmarshal(params, &p); err != nil {
		return errorResult("parse params: " + err.Error())
	}
	if p.Offset < 0 {
		return errorResult("offset must be non-negative")
	}
	limit := defaultJobListLimit
	if p.Limit != nil {
		if *p.Limit < 1 || *p.Limit > maxJobListLimit {
			return errorResult(fmt.Sprintf("limit must be between 1 and %d", maxJobListLimit))
		}
		limit = *p.Limit
	}
	jobs, hasMore := s.jobs.ListPage(limit, p.Offset)
	metadata := make([]*jobMetadata, len(jobs))
	for i, job := range jobs {
		metadata[i] = metadataFor(job)
	}
	return jobText(map[string]any{
		"jobs":     metadata,
		"limit":    limit,
		"offset":   p.Offset,
		"has_more": hasMore,
	})
}
func (s *Server) handleJobLogs(_ context.Context, params json.RawMessage) *ToolResult {
	var p struct {
		ID       string `json:"id"`
		MaxBytes *int   `json:"max_bytes,omitempty"`
		MaxLines *int   `json:"max_lines,omitempty"`
	}
	if err := json.Unmarshal(params, &p); err != nil {
		return errorResult("parse params: " + err.Error())
	}
	if p.ID == "" {
		return errorResult("id is required")
	}
	maxBytes := defaultJobLogBytes
	if p.MaxBytes != nil {
		if *p.MaxBytes < 1 || *p.MaxBytes > maxJobLogBytes {
			return errorResult(fmt.Sprintf("max_bytes must be between 1 and %d", maxJobLogBytes))
		}
		maxBytes = *p.MaxBytes
	}
	maxLines := defaultJobLogLines
	if p.MaxLines != nil {
		if *p.MaxLines < 1 || *p.MaxLines > maxJobLogLines {
			return errorResult(fmt.Sprintf("max_lines must be between 1 and %d", maxJobLogLines))
		}
		maxLines = *p.MaxLines
	}
	j, err := s.jobs.Get(p.ID)
	if err != nil {
		return missingResult("job not found")
	}
	if j.LogID != "" && j.Stdout == "" && j.Stderr == "" && s.logs != nil {
		// A finished job keeps its output in the log store, not in its record.
		j.Stdout, j.Stderr = s.storedJobOutput(j.LogID)
	}
	stdout, stdoutResponseCut := boundJobLog(j.Stdout, maxBytes, maxLines)
	stderr, stderrResponseCut := boundJobLog(j.Stderr, maxBytes, maxLines)
	response := map[string]any{
		"id":                        j.ID,
		"state":                     j.State,
		"stdout":                    stdout,
		"stderr":                    stderr,
		"view":                      "the most recent output",
		"stdout_truncated":          j.StdoutCut,
		"stderr_truncated":          j.StderrCut,
		"stdout_response_truncated": stdoutResponseCut,
		"stderr_response_truncated": stderrResponseCut,
		"max_bytes":                 maxBytes,
		"max_lines":                 maxLines,
	}
	if j.LogID != "" {
		response["log_id"] = j.LogID
		response["full_output"] = fmt.Sprintf("log_query {\"id\":%q}", j.LogID)
	}
	return jobText(response).withJob(j)
}
func (s *Server) handleJobCancel(_ context.Context, params json.RawMessage) *ToolResult {
	id, err := decodeJobID(params)
	if err != nil {
		return errorResult(err.Error())
	}
	j, err := s.jobs.Cancel(id)
	if err != nil {
		return missingResult("job not found")
	}
	return metadataText(j)
}
func (s *Server) handleJobCleanup(_ context.Context, _ json.RawMessage) *ToolResult {
	expired, removed, err := s.jobs.Cleanup()
	if err != nil {
		return errorResult(err.Error())
	}
	return jobText(map[string]any{"expired": expired, "removed": removed})
}
