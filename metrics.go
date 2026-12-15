package main

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"time"
)

// MetricsEvent is a single recorded tool invocation.
type MetricsEvent struct {
	Timestamp         string            `json:"ts"`
	Tool              string            `json:"tool"`
	Command           string            `json:"command,omitempty"`
	Executable        string            `json:"executable,omitempty"`
	Arguments         []string          `json:"arguments,omitempty"`
	Subcommand        string            `json:"subcommand,omitempty"`
	Cwd               string            `json:"cwd,omitempty"`           // where the command ran, absolute
	CwdRequested      string            `json:"cwd_requested,omitempty"` // the cwd the call sent, if any
	SequenceID        string            `json:"sequence_id,omitempty"`   // shared by the steps of one sequence
	Step              int               `json:"step,omitempty"`          // the step's place in it, from 1
	Env               map[string]string `json:"env,omitempty"`
	RequestedTimeout  *int              `json:"requested_timeout,omitempty"`
	RequestedMaxLines *int              `json:"requested_max_lines,omitempty"`
	RequestedMaxBytes *int              `json:"requested_max_bytes,omitempty"`
	RejectionReason   string            `json:"rejection_reason,omitempty"`
	Translated        []string          `json:"translated,omitempty"` // shell habits turned into options
	Allowed           bool              `json:"allowed"`
	Filters           []filterArg       `json:"filters,omitempty"`
	OkExit            []int             `json:"ok_exit,omitempty"`
	StdinSHA256       string            `json:"stdin_sha256,omitempty"` // first 16 hex digits; stdin itself is not kept
	StdinBytes        int               `json:"stdin_bytes,omitempty"`
	ExitCode          *int              `json:"exit_code,omitempty"`
	DurationMs        int64             `json:"duration_ms,omitempty"`
	OutputLinesPre    int               `json:"output_lines_pre,omitempty"`  // what the command printed
	OutputLinesPost   int               `json:"output_lines_post,omitempty"` // what the response shows
	OutputBytesPre    int               `json:"output_bytes_pre,omitempty"`
	OutputBytesPost   int               `json:"output_bytes_post,omitempty"`
	Truncated         bool              `json:"truncated,omitempty"`
	StderrTruncated   bool              `json:"stderr_truncated,omitempty"`
	// find-specific fields
	Path          string         `json:"path,omitempty"`
	FindParams    map[string]any `json:"params,omitempty"`
	ResultCount   *int           `json:"result_count,omitempty"`
	FindTruncated bool           `json:"find_truncated,omitempty"`
}

// MetricsCollector handles writing metrics events to daily JSONL files.
type MetricsCollector struct {
	dir       string
	retention time.Duration
	mu        sync.Mutex
	file      *os.File
	fileDate  string // YYYY-MM-DD of the currently open file
}

// NewMetricsCollector creates a collector, ensures the directory exists,
// and runs GC to remove stale files.
func NewMetricsCollector(dir string, retention time.Duration) (*MetricsCollector, error) {
	if dir == "" {
		return nil, nil // metrics disabled
	}
	_, statErr := os.Stat(dir)
	created := os.IsNotExist(statErr)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, fmt.Errorf("metrics dir: %w", err)
	}
	mc := &MetricsCollector{
		dir:       dir,
		retention: retention,
	}
	mc.tighten(created)
	mc.gc()
	return mc, nil
}

var metricsFileName = regexp.MustCompile(`^\d{4}-\d{2}-\d{2}\.jsonl$`)

// tighten makes what weir wrote private. Files from an older weir were created
// world-readable, and creating new ones privately does not fix those. A
// directory weir did not create is left alone: it may be one the user shares
// for other things, and only weir's own dated files in it are touched.
func (mc *MetricsCollector) tighten(createdDir bool) {
	if createdDir {
		_ = os.Chmod(mc.dir, 0o700)
	}
	entries, err := os.ReadDir(mc.dir)
	if err != nil {
		return
	}
	for _, e := range entries {
		if !e.IsDir() && metricsFileName.MatchString(e.Name()) {
			_ = os.Chmod(filepath.Join(mc.dir, e.Name()), 0o600)
		}
	}
}

// redactEnv keeps the names of the environment variables a caller set and drops
// the values, which are often credentials. It returns a new map.
func redactEnv(env map[string]string) map[string]string {
	if len(env) == 0 {
		return env
	}
	out := make(map[string]string, len(env))
	for name := range env {
		out[name] = "[redacted]"
	}
	return out
}

// Record appends an event to today's JSONL file.
func (mc *MetricsCollector) Record(event MetricsEvent) {
	if mc == nil {
		return
	}
	if event.Timestamp == "" {
		event.Timestamp = time.Now().UTC().Format(time.RFC3339)
	}
	event.Env = redactEnv(event.Env)

	data, err := json.Marshal(event)
	if err != nil {
		fmt.Fprintf(os.Stderr, "[weir] metrics marshal: %v\n", err)
		return
	}
	data = append(data, '\n')

	mc.mu.Lock()
	defer mc.mu.Unlock()

	today := time.Now().UTC().Format("2006-01-02")
	if err := mc.ensureFile(today); err != nil {
		fmt.Fprintf(os.Stderr, "[weir] metrics file: %v\n", err)
		return
	}

	if _, err := mc.file.Write(data); err != nil {
		fmt.Fprintf(os.Stderr, "[weir] metrics write: %v\n", err)
	}
}

// Close closes the current file handle.
func (mc *MetricsCollector) Close() {
	if mc == nil {
		return
	}
	mc.mu.Lock()
	defer mc.mu.Unlock()
	if mc.file != nil {
		mc.file.Close()
		mc.file = nil
	}
}

// ensureFile opens (or rotates to) the file for the given date.
// Must be called with mc.mu held.
func (mc *MetricsCollector) ensureFile(date string) error {
	if mc.file != nil && mc.fileDate == date {
		return nil
	}
	if mc.file != nil {
		mc.file.Close()
		mc.file = nil
	}

	path := filepath.Join(mc.dir, date+".jsonl")
	f, err := os.OpenFile(path, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600)
	if err != nil {
		return err
	}
	mc.file = f
	mc.fileDate = date
	return nil
}

// gc removes metrics files older than the retention period.
func (mc *MetricsCollector) gc() {
	entries, err := os.ReadDir(mc.dir)
	if err != nil {
		return
	}
	cutoff := time.Now().UTC().Add(-mc.retention)
	for _, entry := range entries {
		if entry.IsDir() {
			continue
		}
		name := entry.Name()
		if !strings.HasSuffix(name, ".jsonl") {
			continue
		}
		dateStr := strings.TrimSuffix(name, ".jsonl")
		fileDate, err := time.Parse("2006-01-02", dateStr)
		if err != nil {
			continue // not a date-named file, skip
		}
		if fileDate.Before(cutoff) {
			path := filepath.Join(mc.dir, name)
			if err := os.Remove(path); err != nil {
				fmt.Fprintf(os.Stderr, "[weir] metrics gc: %v\n", err)
			} else {
				fmt.Fprintf(os.Stderr, "[weir] metrics gc: removed %s\n", name)
			}
		}
	}
}
