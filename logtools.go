package main

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"
)

const (
	logSweepInterval = 5 * time.Minute
	maxLogLineBytes  = 4 << 20 // longest single line log_query will read
	maxGrepContext   = 50
	defaultListLimit = 50
	maxListLimit     = 200
	defaultStreamCap = 32 << 20

	// A follow-up read is a page, not the whole log. The response says how to
	// fetch the next one.
	defaultQueryLines = 200
	defaultQueryBytes = 32 << 10
)

// RunLogInfo describes the stored log of one run.
type RunLogInfo struct {
	ID           string
	Lines        int64
	RawBytes     int64
	OmittedBytes int64
	Fit          bool // the response already holds all of the output
}

// reference is the footer line telling the caller where the rest of the output is.
func (i *RunLogInfo) reference() string {
	s := fmt.Sprintf("full_output=log_query {\"id\":%q} (%d lines, %s)", i.ID, i.Lines, humanBytes(i.RawBytes))
	if i.OmittedBytes > 0 {
		s += fmt.Sprintf("; the stored log omits %s from its middle", humanBytes(i.OmittedBytes))
	}
	return s
}

// errorSuffix is appended to an execution error when output was captured.
func (i *RunLogInfo) errorSuffix() string {
	if i == nil {
		return ""
	}
	return "\n" + i.reference()
}

// finishRunLog stores the log and describes it. It returns nil when there is
// no log, either because logging is off or the command printed nothing.
func finishRunLog(rl *runLog, result *RunResult, execErr error, stderrOverBudget bool) *RunLogInfo {
	if rl == nil {
		return nil
	}
	failed := execErr != nil
	exit, fit := -1, false
	if result != nil {
		exit = result.ExitCode
		failed = failed || (exit != 0 && !result.ExitAllowed)
		fit = execErr == nil && !result.Truncated && !result.Filtered && !result.StderrTruncated && !stderrOverBudget
	}
	var oe outcomeError
	if errors.As(execErr, &oe) {
		// The response failed, not necessarily the command. How long the log is
		// kept should follow how the command itself ended.
		if o, ok := oe.commandOutcome(); ok {
			exit = o.ExitCode
			failed = exit != 0 || o.TimedOut || o.Killed
		}
	}
	meta, err := rl.finish(exit, failed, fit)
	if err != nil {
		fmt.Fprintf(os.Stderr, "[weir] log not stored: %v\n", err)
		return nil
	}
	if meta == nil {
		return nil
	}
	return &RunLogInfo{ID: meta.ID, Lines: meta.Lines, RawBytes: meta.RawBytes, OmittedBytes: meta.OmittedBytes, Fit: fit}
}

// shapeFromLog replaces a head-only response with a head-and-tail view built
// from the stored log. It leaves the result alone if the log cannot be read.
func (s *Server) shapeFromLog(result *RunResult, info *RunLogInfo, maxLines, maxBytes int) {
	rc, _, err := s.logs.OpenQuiet(info.ID)
	if err != nil {
		return
	}
	defer rc.Close()
	data, err := readAllBounded(rc, s.logs.MaxReadBytes())
	if err != nil {
		return
	}
	v := buildView(string(data), maxLines, maxBytes, info.ID)
	result.Stdout = v.Body
	result.Stderr = "" // stderr is inline in the view, or listed in the notes
	result.StderrTruncated = false
	result.ViewNotes = v.Notes
	result.Shaped = true
	if !v.Omitted && v.Clipped == 0 {
		// Cleaning and folding made everything fit, so nothing is missing.
		result.Truncated = false
		info.Fit = true
	}
}

// logProject names the project a command ran in.
// resolveCwd is the directory a command given cwd runs in: cwd made absolute
// against the directory weir was started in, which is also the default. Weir
// never changes its own directory, so that is the process's working directory.
// It is what records report, so a call that leaves cwd out and one that names
// the same directory are seen as the same place.
func resolveCwd(cwd string) string {
	if filepath.IsAbs(cwd) {
		return filepath.Clean(cwd)
	}
	wd, err := os.Getwd()
	if err != nil {
		return cwd
	}
	return filepath.Join(wd, cwd)
}

// shownCwd is cwd as a suggested call should carry it: left out when it is the
// directory weir runs in anyway, so the call stays short.
func shownCwd(cwd string) string {
	if cwd == resolveCwd("") {
		return ""
	}
	return cwd
}

func logProject(cwd string) string {
	if cwd == "" {
		if wd, err := os.Getwd(); err == nil {
			cwd = wd
		}
	}
	return ProjectKey(cwd)
}

func humanBytes(n int64) string {
	switch {
	case n >= 1<<30:
		return fmt.Sprintf("%.1f GiB", float64(n)/(1<<30))
	case n >= 1<<20:
		return fmt.Sprintf("%.1f MiB", float64(n)/(1<<20))
	case n >= 1<<10:
		return fmt.Sprintf("%.1f KiB", float64(n)/(1<<10))
	}
	return fmt.Sprintf("%d B", n)
}

func shortAge(d time.Duration) string {
	switch {
	case d < time.Minute:
		return fmt.Sprintf("%ds", int(d.Seconds()))
	case d < time.Hour:
		return fmt.Sprintf("%dm", int(d.Minutes()))
	case d < 48*time.Hour:
		return fmt.Sprintf("%dh", int(d.Hours()))
	}
	return fmt.Sprintf("%dd", int(d.Hours()/24))
}

// housekeeping tidies what weir keeps: expired job summaries, and stored logs
// over budget. It runs when the server starts and then every few minutes.
func (s *Server) housekeeping(ctx context.Context) {
	tidy := func() {
		_, _, _ = s.jobs.Cleanup()
		if s.logs != nil {
			_, _ = s.logs.Sweep()
		}
	}
	tidy()
	t := time.NewTicker(logSweepInterval)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			tidy()
		}
	}
}

// storedJobOutput splits a stored log back into the stdout and stderr of the job
// that wrote it. It returns nothing if the log is gone.
func (s *Server) storedJobOutput(logID string) (stdout, stderr string) {
	rc, _, err := s.logs.OpenQuiet(logID)
	if err != nil {
		return "", ""
	}
	defer rc.Close()
	data, err := readAllBounded(rc, s.logs.MaxReadBytes())
	if err != nil {
		return "", ""
	}
	var out, errOut strings.Builder
	for _, line := range strings.SplitAfter(string(data), "\n") {
		if strings.HasPrefix(line, stderrPrefix) {
			errOut.WriteString(strings.TrimPrefix(line, stderrPrefix))
		} else {
			out.WriteString(line)
		}
	}
	return out.String(), errOut.String()
}

func (s *Server) registerLogTools() {
	if s.logs == nil {
		return
	}
	s.register(Tool{
		Name: "log_query",
		Description: `Read part of the full output that an earlier run stored, without rerunning the command.

Every run keeps its complete stdout and stderr (stderr lines start with "[stderr] "). A run
response that left output out ends with 'full_output=log_query {"id":"..."}'. Pass that id here.

Select with any combination of:
  lines   — a line range: "100-200", "100-" (to the end) or "100" (one line)
  grep    — a regular expression. Matching lines print as "N:text", context lines as "N-text".
            Use the numbers with lines to read around a match.
  context — lines of context around each grep match (0-50, default 0)
  stream  — "stdout" or "stderr" instead of both, so a jq or grep filter sees one stream.
            Line numbers stay those of the whole log.
  filters — the same output filters as run (grep, grep_v, head, tail, sort, uniq, wc, jq, jq_raw),
            applied after the selection above
  max_lines, max_bytes — response limits, as in run

When a response stops at a limit, it says how to fetch the next page. Logs are kept for a
limited time, longest for failed commands. If the id is gone, check what state the
command left before running it again.`,
		InputSchema: objectSchema(map[string]any{
			"id":        map[string]any{"type": "string", "description": "Log id from a run response."},
			"lines":     map[string]any{"type": "string", "description": "Line range such as \"100-200\", \"100-\" or \"100\" (1-based), or \"-30\" for the last 30 lines."},
			"grep":      map[string]any{"type": "string", "description": "Regular expression to select matching lines."},
			"context":   map[string]any{"type": "integer", "description": "Lines of context around each grep match (0-50)."},
			"stream":    map[string]any{"type": "string", "enum": []string{"both", "stdout", "stderr"}, "description": "Select stdout or stderr only. Default both. Line numbers stay those of the whole log."},
			"filters":   runFiltersSchema(),
			"max_lines": map[string]any{"type": "integer", "description": "Maximum lines to return. 0 for unlimited."},
			"max_bytes": map[string]any{"type": "integer", "description": "Maximum bytes to return. 0 for unlimited."},
		}, "id"),
	}, s.handleLogQuery)

	s.register(Tool{
		Name: "log_list",
		Description: `List stored run logs, newest first, with why each is still being kept.

Defaults to the project of cwd (or weir's working directory). Set all=true to list every
project. Use this to find a log id after the run response has scrolled out of context.`,
		InputSchema: objectSchema(map[string]any{
			"cwd":   map[string]any{"type": "string", "description": "Directory whose project to list. Defaults to weir's working directory."},
			"all":   map[string]any{"type": "boolean", "description": "List logs from every project."},
			"limit": map[string]any{"type": "integer", "description": fmt.Sprintf("Maximum entries (default %d, max %d).", defaultListLimit, maxListLimit)},
		}),
	}, s.handleLogList)
}

func runFiltersSchema() map[string]any {
	return map[string]any{
		"type":        "array",
		"description": "Optional ordered output filters, applied left to right.",
		"items": map[string]any{
			"type": "object",
			"properties": map[string]any{
				"type": map[string]any{"type": "string", "enum": []string{"grep", "grep_v", "jq", "jq_raw", "head", "tail", "sort", "uniq", "wc"}},
				"expr": map[string]any{"type": "string"},
			},
			"required": []string{"type", "expr"},
		},
	}
}

type logQueryArgs struct {
	ID       string      `json:"id"`
	Lines    string      `json:"lines,omitempty"`
	Stream   string      `json:"stream,omitempty"`
	Grep     string      `json:"grep,omitempty"`
	Context  *int        `json:"context,omitempty"`
	Filters  []filterArg `json:"filters,omitempty"`
	MaxLines *int        `json:"max_lines,omitempty"`
	MaxBytes *int        `json:"max_bytes,omitempty"`
}

// parseLineRange parses "N", "A-B", "A-" or "-N" (the last N lines). end 0
// means to the end of the log. tail is N for the last form and 0 otherwise; the
// caller turns it into a start once it knows how long the log is.
func parseLineRange(s string) (start, end, tail int, err error) {
	s = strings.TrimSpace(s)
	if s == "" {
		return 1, 0, 0, nil
	}
	bad := fmt.Errorf("lines %q: use \"N\", \"A-B\", \"A-\" or \"-N\" (the last N lines), with 1-based line numbers", s)
	if strings.HasPrefix(s, "-") {
		n, convErr := strconv.Atoi(s[1:])
		if convErr != nil || n < 1 || strings.HasPrefix(s[1:], "+") {
			return 0, 0, 0, bad
		}
		return 1, 0, n, nil
	}
	a, b, hasDash := strings.Cut(s, "-")
	start, err = strconv.Atoi(a)
	if err != nil || start < 1 {
		return 0, 0, 0, bad
	}
	switch {
	case !hasDash:
		return start, start, 0, nil
	case b == "":
		return start, 0, 0, nil
	}
	end, err = strconv.Atoi(b)
	if err != nil || end < start {
		return 0, 0, 0, bad
	}
	return start, end, 0, nil
}

type lineSelection struct {
	text      string
	total     int
	matched   int
	streamCut bool
	// numbers holds the stored-log line number of each line emitted when there is
	// no grep, so a paging hint can continue from the right place even when a
	// stream filter skipped lines in between.
	numbers []int
}

type ctxLine struct {
	n    int
	text string
}

// selectLines reads a log once and returns the requested lines. Without a
// pattern it returns lines start..end verbatim. With one it returns matches
// and their context, numbered. total always counts every line in the log, and
// line numbers are those of the whole stored log whatever stream is selected.
// stream is "", "both", "stdout" or "stderr".
func selectLines(data []byte, start, end int, stream string, re *regexp.Regexp, ctxN, limit int) (lineSelection, error) {
	var out bytes.Buffer
	var sel lineSelection
	emit := func(s string) {
		if sel.streamCut {
			return
		}
		if limit > 0 && out.Len()+len(s) > limit {
			sel.streamCut = true
			return
		}
		out.WriteString(s)
	}

	sc := bufio.NewScanner(bytes.NewReader(data))
	sc.Buffer(make([]byte, 0, 64*1024), maxLogLineBytes)
	var before []ctxLine
	afterLeft, lastEmitted := 0, 0
	for sc.Scan() {
		sel.total++
		n := sel.total
		if n < start || (end > 0 && n > end) {
			continue
		}
		line := sc.Text()
		isStderr := strings.HasPrefix(line, stderrPrefix)
		switch stream {
		case "stdout":
			if isStderr {
				continue
			}
		case "stderr":
			if !isStderr {
				continue
			}
			line = strings.TrimPrefix(line, stderrPrefix)
		}
		if re == nil {
			if !sel.streamCut {
				sel.numbers = append(sel.numbers, n)
			}
			emit(line + "\n")
			continue
		}
		switch {
		case re.MatchString(line):
			sel.matched++
			first := n
			if len(before) > 0 {
				first = before[0].n
			}
			if lastEmitted > 0 && first > lastEmitted+1 {
				emit("--\n")
			}
			for _, b := range before {
				emit(fmt.Sprintf("%d-%s\n", b.n, b.text))
			}
			before = before[:0]
			emit(fmt.Sprintf("%d:%s\n", n, line))
			lastEmitted, afterLeft = n, ctxN
		case afterLeft > 0:
			emit(fmt.Sprintf("%d-%s\n", n, line))
			lastEmitted = n
			afterLeft--
		case ctxN > 0:
			before = append(before, ctxLine{n, line})
			if len(before) > ctxN {
				before = before[1:]
			}
		}
	}
	if err := sc.Err(); err != nil {
		if errors.Is(err, bufio.ErrTooLong) {
			return sel, fmt.Errorf("the log has a line longer than %s", humanBytes(maxLogLineBytes))
		}
		return sel, err
	}
	sel.text = out.String()
	return sel, nil
}

func (s *Server) handleLogQuery(_ context.Context, params json.RawMessage) *ToolResult {
	var args logQueryArgs
	if err := json.Unmarshal(params, &args); err != nil {
		return errorResult("parse params: " + err.Error())
	}
	if args.ID == "" {
		return errorResult("id is required")
	}
	start, end, tail, err := parseLineRange(args.Lines)
	if err != nil {
		return errorResult(err.Error())
	}
	ctxN := 0
	if args.Context != nil {
		ctxN = *args.Context
		if ctxN < 0 || ctxN > maxGrepContext {
			return errorResult(fmt.Sprintf("context must be between 0 and %d", maxGrepContext))
		}
	}
	var re *regexp.Regexp
	switch args.Stream {
	case "", "both", "stdout", "stderr":
	default:
		return errorResult(fmt.Sprintf("stream %q is not one of both, stdout, stderr", args.Stream))
	}
	if args.Grep != "" {
		if re, err = compilePattern(args.Grep); err != nil {
			return errorResult("grep: " + err.Error())
		}
	} else if ctxN > 0 {
		return errorResult("context needs grep")
	}
	if (args.MaxLines != nil && *args.MaxLines < 0) || (args.MaxBytes != nil && *args.MaxBytes < 0) {
		return errorResult("max_lines and max_bytes must be non-negative")
	}
	var filters []Filter
	for _, f := range args.Filters {
		ft, err := parseFilterType(f.Type)
		if err != nil {
			return errorResult(err.Error())
		}
		filters = append(filters, Filter{Type: ft, Arg: f.Expr})
	}

	rc, meta, err := s.logs.Open(args.ID)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return missingResult(fmt.Sprintf("no log with id %q. It may have expired or been evicted. If the command changed anything, check what state it left before running it again. Use log_list to see what is stored.", args.ID))
		}
		return errorResult("open log: " + err.Error())
	}
	defer rc.Close()
	raw, err := readAllBounded(rc, s.logs.MaxReadBytes())
	if err != nil {
		return errorResult(err.Error())
	}

	if tail > 0 {
		// The last N lines: now that the log is in hand, say which numbers those are.
		total := bytes.Count(raw, []byte("\n"))
		if len(raw) > 0 && raw[len(raw)-1] != '\n' {
			total++
		}
		start = max(1, total-tail+1)
	}
	sel, err := selectLines(raw, start, end, args.Stream, re, ctxN, s.streamCap())
	if err != nil {
		return errorResult(err.Error())
	}

	maxLines, maxBytes := defaultQueryLines, defaultQueryBytes
	if n := s.config.Defaults.MaxOutputLines; n > 0 && n < maxLines {
		maxLines = n
	}
	if n := s.config.Defaults.MaxOutputBytes; n > 0 && n < maxBytes {
		maxBytes = n
	}
	if args.MaxLines != nil {
		maxLines = *args.MaxLines
	}
	if args.MaxBytes != nil {
		maxBytes = *args.MaxBytes
	}
	var output string
	var truncated bool
	if len(filters) > 0 {
		output, truncated, err = ApplyFilterStreamWithLimits(strings.NewReader(sel.text), filters, maxLines, maxBytes, s.streamCap())
	} else {
		output, truncated, err = CollectOutput(strings.NewReader(sel.text), maxLines, maxBytes)
	}
	if err != nil {
		return errorResult(err.Error())
	}
	return textResult(fitWire(formatLogQuery(meta, args, sel, output, truncated, start, end, maxLines, re != nil, len(filters) > 0),
		"ask for a smaller range with lines, or lower max_lines"))
}

func (s *Server) streamCap() int {
	if n := s.config.Defaults.MaxStreamBytes; n > 0 {
		return n
	}
	return defaultStreamCap
}

func readAllBounded(r io.Reader, limit int) ([]byte, error) {
	data, err := io.ReadAll(io.LimitReader(r, int64(limit)+1))
	if err != nil {
		return nil, err
	}
	if len(data) > limit {
		return nil, fmt.Errorf("the stored log is larger than the %s stream budget; query a narrower part with lines", humanBytes(int64(limit)))
	}
	return data, nil
}

func formatLogQuery(meta *LogMeta, args logQueryArgs, sel lineSelection, output string, truncated bool, start, end, pageSize int, grepped, filtered bool) string {
	var b strings.Builder
	if output != "" {
		b.WriteString(output)
		if !strings.HasSuffix(output, "\n") {
			b.WriteString("\n")
		}
	}
	b.WriteString("\n---\n")
	fmt.Fprintf(&b, "log %s: %d lines", meta.ID, sel.total)
	if grepped {
		fmt.Fprintf(&b, ", %d matching lines", sel.matched)
	}
	b.WriteString("\n")
	if output == "" && !grepped && start > sel.total {
		fmt.Fprintf(&b, "lines %d%s are past the end of the log\n", start, rangeSuffix(end))
	}
	if sel.streamCut {
		b.WriteString("the selection was cut at the stream budget; narrow it with lines or grep\n")
	}
	if truncated {
		if !grepped && !filtered {
			shown := countLines(output)
			next := start + shown
			if shown > 0 && shown <= len(sel.numbers) {
				next = sel.numbers[shown-1] + 1 // the line after the last one shown
			}
			if shown > 0 && next <= sel.total && (end == 0 || next <= end) {
				last := next + shown - 1
				if pageSize > 0 {
					last = next + pageSize - 1
				}
				if last > sel.total {
					last = sel.total
				}
				if end > 0 && last > end {
					last = end
				}
				stream := ""
				if args.Stream == "stdout" || args.Stream == "stderr" {
					stream = fmt.Sprintf(",\"stream\":%q", args.Stream)
				}
				fmt.Fprintf(&b, "next: log_query {\"id\":%q%s,\"lines\":\"%d-%d\"}\n", meta.ID, stream, next, last)
			}
		} else {
			b.WriteString("truncated: narrow the query or raise max_lines\n")
		}
	}
	if meta.OmittedBytes > 0 {
		fmt.Fprintf(&b, "the stored log omits %s from its middle\n", humanBytes(meta.OmittedBytes))
	}
	return b.String()
}

func rangeSuffix(end int) string {
	if end == 0 {
		return "-"
	}
	return "-" + strconv.Itoa(end)
}

type logListArgs struct {
	Cwd   string `json:"cwd,omitempty"`
	All   bool   `json:"all,omitempty"`
	Limit *int   `json:"limit,omitempty"`
}

func (s *Server) handleLogList(_ context.Context, params json.RawMessage) *ToolResult {
	var args logListArgs
	if len(params) > 0 {
		if err := json.Unmarshal(params, &args); err != nil {
			return errorResult("parse params: " + err.Error())
		}
	}
	limit := defaultListLimit
	if args.Limit != nil {
		if *args.Limit < 1 || *args.Limit > maxListLimit {
			return errorResult(fmt.Sprintf("limit must be between 1 and %d", maxListLimit))
		}
		limit = *args.Limit
	}
	project := ""
	if !args.All {
		project = logProject(args.Cwd)
	}
	entries := s.logs.List(project)
	total := len(entries)
	if len(entries) > limit {
		entries = entries[:limit]
	}
	if len(entries) == 0 {
		return textResult("no stored logs\n")
	}
	now := time.Now()
	var b strings.Builder
	b.WriteString("id        age   exit  lines  size      kept                      command\n")
	for _, e := range entries {
		cmd := e.Command
		if len(cmd) > 60 {
			cmd = cmd[:57] + "..."
		}
		fmt.Fprintf(&b, "%-9s %-5s %-5d %-6d %-9s %-25s %s\n", e.ID, shortAge(now.Sub(e.CreatedAt)), e.ExitCode, e.Lines, humanBytes(e.RawBytes), e.Kept, cmd)
		if args.All {
			fmt.Fprintf(&b, "          project %s\n", e.Project)
		}
	}
	if total > len(entries) {
		fmt.Fprintf(&b, "\n%d more not shown; raise limit\n", total-len(entries))
	}
	return textResult(b.String())
}
