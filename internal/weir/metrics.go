package weir

import (
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"time"
)

// StepView describes one step in the composed sequence answer.
type StepView struct {
	Step   int    `json:"step"`
	View   string `json:"view"`
	Reason string `json:"reason,omitempty"`
}

// MetricsEvent records a command, tool call or job lifecycle event.
//
// A command record (Event empty) describes one command
// run, refused or searched: a run, each step of a sequence, a find. A call
// record (Event "call") is written for every tools/call when weir answers it,
// and says how large the answer was. A run that is handed over to a job has a
// command record when its command ends and a call record when the call is
// answered, so the two are counted apart.
// A job_finished record marks an explicit or handed-over job reaching a
// terminal state. Notification events are separate from tool responses.
type MetricsEvent struct {
	NotificationBytes int    `json:"notification_bytes,omitempty"`
	PeakWaiters       int    `json:"peak_waiters,omitempty"`
	Timestamp         string `json:"ts"`
	Event             string `json:"event,omitempty"` // "call" for a call record
	// Session names the weir process, which serves one client connection;
	// Client and ClientVersion are what that client said in initialize.
	Session           string            `json:"session,omitempty"`
	Client            string            `json:"client,omitempty"`
	ServerVersion     string            `json:"server_version,omitempty"`
	ClientVersion     string            `json:"client_version,omitempty"`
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
	EmptyOutput       bool              `json:"empty_output,omitempty"`      // measured zero, distinct from an unknown raw size
	OutputBytesPre    int               `json:"output_bytes_pre,omitempty"`
	OutputBytesPost   int               `json:"output_bytes_post,omitempty"`
	Truncated         bool              `json:"truncated,omitempty"`
	StderrTruncated   bool              `json:"stderr_truncated,omitempty"`
	JobID             string            `json:"job_id,omitempty"`
	LogID             string            `json:"log_id,omitempty"`
	// call record fields
	StepViews []StepView `json:"step_views,omitempty"`

	Outcome       string `json:"outcome,omitempty"`
	Lines         string `json:"lines,omitempty"`
	Grep          string `json:"grep,omitempty"`
	Context       *int   `json:"context,omitempty"`
	Stream        string `json:"stream,omitempty"`
	IncludeOutput *bool  `json:"include_output,omitempty"`
	Limit         *int   `json:"limit,omitempty"`
	All           bool   `json:"all,omitempty"`
	WireBytes     int    `json:"wire_bytes,omitempty"`     // serialized JSON-RPC response including trailing newline
	ResponseBytes int    `json:"response_bytes,omitempty"` // text weir returned for the call
	IsError       bool   `json:"is_error,omitempty"`       // the answer was an error
	Cancelled     bool   `json:"cancelled,omitempty"`      // the client cancelled the call; no answer was sent
	// find-specific fields
	Path          string         `json:"path,omitempty"`
	FindParams    map[string]any `json:"params,omitempty"`
	ResultCount   *int           `json:"result_count,omitempty"`
	FindTruncated bool           `json:"find_truncated,omitempty"`
}

// recordSelectors keeps only the options relevant to each tool. In particular,
// job_start may carry a command and environment, which don't belong here.
func (e *MetricsEvent) recordSelectors(raw json.RawMessage) {
	switch e.Tool {
	case "log_query":
		var p logQueryArgs
		_ = json.Unmarshal(raw, &p)
		e.LogID, e.Lines, e.Grep, e.Context, e.Stream, e.Filters = p.ID, p.Lines, p.Grep, p.Context, p.Stream, p.Filters
		e.RequestedMaxLines, e.RequestedMaxBytes = p.MaxLines, p.MaxBytes
		if e.Outcome == "" {
			e.Outcome = "found"
		}
	case "log_list":
		var p logListArgs
		_ = json.Unmarshal(raw, &p)
		e.CwdRequested, e.Limit, e.All = p.Cwd, p.Limit, p.All
		if e.Outcome == "" {
			e.Outcome = "listed"
		}
	case "job_start", "job_wait", "job_get", "job_cancel", "job_logs":
		var p struct {
			ID            string
			Timeout       *int
			IncludeOutput *bool `json:"include_output"`
			MaxLines      *int  `json:"max_lines"`
			MaxBytes      *int  `json:"max_bytes"`
		}
		_ = json.Unmarshal(raw, &p)
		if e.Tool != "job_start" {
			e.JobID = p.ID
		}
		if e.Tool == "job_wait" || e.Tool == "job_start" {
			e.RequestedTimeout = p.Timeout
		}
		if e.Tool == "job_wait" {
			e.IncludeOutput = p.IncludeOutput
		}
		if e.Tool == "job_logs" {
			e.RequestedMaxLines, e.RequestedMaxBytes = p.MaxLines, p.MaxBytes
		}
	}
}

// MetricsCollector handles writing metrics events to daily JSONL files.
type MetricsCollector struct {
	dir       string
	retention time.Duration
	mu        sync.Mutex
	file      *os.File
	fileDate  string // YYYY-MM-DD of the currently open file

	session       string
	client        string
	clientVersion string
	serverVersion string
}

// SetClient records which client this weir serves, from initialize. Records
// written after it carry the client's name and version.
func (mc *MetricsCollector) SetClient(name, version string) {
	if mc == nil {
		return
	}
	mc.mu.Lock()
	defer mc.mu.Unlock()
	mc.client, mc.clientVersion = name, version
}

// newSessionID names one weir process in its records.
func newSessionID() string {
	var b [6]byte
	if _, err := rand.Read(b[:]); err != nil {
		return fmt.Sprintf("%x", time.Now().UnixNano())
	}
	return hex.EncodeToString(b[:])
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
		session:   newSessionID(),
	}
	mc.tighten(created)
	mc.gc()
	return mc, nil
}

var metricsFileName = regexp.MustCompile(`^\d{4}-\d{2}-\d{2}\.jsonl$`)

// IsMetricsFile reports whether name matches the daily metrics naming convention.
func IsMetricsFile(name string) bool { return metricsFileName.MatchString(name) }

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
		if !e.IsDir() && IsMetricsFile(e.Name()) {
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
		event.Timestamp = time.Now().UTC().Format(time.RFC3339Nano)
	}
	event.Env = redactEnv(event.Env)

	mc.mu.Lock()
	defer mc.mu.Unlock()
	event.ServerVersion = mc.serverVersion
	event.Session, event.Client, event.ClientVersion = mc.session, mc.client, mc.clientVersion

	data, err := json.Marshal(event)
	if err != nil {
		fmt.Fprintf(os.Stderr, "[weir] metrics marshal: %v\n", err)
		return
	}
	data = append(data, '\n')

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
