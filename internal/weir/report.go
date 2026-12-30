package weir

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"
)

const (
	reportSoftWaitMS = 20_000
	// RepeatWindow bounds the time between successful runs counted as repeats.
	RepeatWindow           = 10 * time.Minute
	reportByCommandMinimum = 10
)

var reportStdinInterpreters = map[string]bool{"python3": true, "python": true, "node": true, "deno": true, "ruby": true, "perl": true}
var reportBashHabits = []struct{ name, pattern string }{
	{"| head/tail", `\|\s*(head|tail)\b`},
	{"cd ... &&", `^\s*cd\s`},
	{"2>&1", `2>&1`},
	{"| grep", `\|\s*grep\b`},
	{"sleep", `\bsleep\b`},
}
var reportBashHabitRE = func() []*regexp.Regexp {
	out := make([]*regexp.Regexp, len(reportBashHabits))
	for i, h := range reportBashHabits {
		out[i] = regexp.MustCompile(h.pattern)
	}
	return out
}()

// MissingStdinDigest identifies interpreter runs that cannot be compared reliably.
func MissingStdinDigest(executable, digest string) bool {
	return reportStdinInterpreters[executable] && digest == ""
}

type reportArgs struct {
	BehaviorOnly   bool    `json:"behavior_only,omitempty"`
	Since          string  `json:"since,omitempty"`
	MetricsDir     string  `json:"metrics_dir,omitempty"`
	TranscriptsDir *string `json:"transcripts_dir,omitempty"`
	// These aliases make the tool easy to call when converting the CLI's
	// --metrics and --transcripts flags into a tools/call argument.
	Metrics            string  `json:"metrics,omitempty"`
	Transcripts        *string `json:"transcripts,omitempty"`
	IncludeTranscripts *bool   `json:"include_transcripts,omitempty"`
}

func reportSchema() map[string]any {
	return objectSchema(map[string]any{
		"behavior_only":       map[string]any{"type": "boolean", "description": "Return aggregate wait, retry, exit and response-size diagnostics only. Set include_transcripts=true to also check repeated waits in one assistant message."},
		"since":               map[string]any{"type": "string", "description": "Only records from this UTC date onward (YYYY-MM-DD). Omit for all retained records."},
		"metrics_dir":         map[string]any{"type": "string", "description": "Directory of weir's daily JSONL metrics. Defaults to this server's metrics directory."},
		"transcripts_dir":     map[string]any{"type": "string", "description": "Directory of Claude Code, Codex, or Pi JSONL transcripts to compare with weir. Omit to inspect the usual Claude, Codex, and Pi directories; pass an empty string to skip transcripts."},
		"include_transcripts": map[string]any{"type": "boolean", "description": "Include transcript comparisons. Defaults to true when a transcript directory exists."},
	})
}

func (s *Server) registerReportTool() {
	s.register(Tool{
		Name:        "report",
		Description: "Analyze weir's retained metrics in the binary. It reports refusals and recovery, translated shell habits, sequences and filters, output and execution costs, response sizes, reruns, and (when available) Claude Code, Codex, and Pi transcript comparisons. Pass behavior_only=true for aggregate diagnostics on waits, repeat commands and large responses. It reads JSONL only and does not rerun commands. Pass since as YYYY-MM-DD; metrics_dir and transcripts_dir override the defaults. Pass transcripts_dir as an empty string or include_transcripts=false to skip transcript files.",
		InputSchema: reportSchema(),
	}, s.handleReport)
}

func (s *Server) handleReport(_ context.Context, params json.RawMessage) *ToolResult {
	var args reportArgs
	if err := json.Unmarshal(params, &args); err != nil {
		return errorResult("parse params: " + err.Error())
	}
	text, err := buildReport(args, s.metrics.directory())
	if err != nil {
		return errorResult(err.Error())
	}
	return textResult(text)
}

func buildReport(args reportArgs, defaultDir string) (string, error) {
	if args.Since != "" {
		if _, err := time.Parse(time.DateOnly, args.Since); err != nil {
			return "", fmt.Errorf("since must be a date in YYYY-MM-DD format")
		}
	}
	metricsDir := args.MetricsDir
	if metricsDir == "" {
		metricsDir = args.Metrics
	}
	if metricsDir == "" {
		metricsDir = defaultDir
	}
	if metricsDir == "" {
		metricsDir = DefaultMetricsDir()
	}
	if metricsDir == "" {
		return "", fmt.Errorf("cannot determine metrics directory")
	}
	var transcriptDirs []string
	include := !args.BehaviorOnly
	if args.IncludeTranscripts != nil {
		include = *args.IncludeTranscripts
	}
	if include {
		var transcriptPath *string
		if args.TranscriptsDir != nil {
			transcriptPath = args.TranscriptsDir
		} else if args.Transcripts != nil {
			transcriptPath = args.Transcripts
		}
		if transcriptPath != nil {
			if *transcriptPath != "" {
				transcriptDirs = []string{*transcriptPath}
			}
		} else {
			transcriptDirs = defaultTranscriptDirs()
		}
	}
	issues := newReportIssues()
	rows := loadReportMetrics(metricsDir, args.Since, issues)
	var b reportBuilder
	b.add("# weir usage report" + func() string {
		if args.Since != "" {
			return " since " + args.Since
		}
		return ""
	}())
	if args.BehaviorOnly {
		reportBehavior(&b, rows)
	} else {
		reportMetrics(&b, rows)
	}
	b.add("Skipped metric rows: " + reportTop(issues, 12))
	if len(transcriptDirs) > 0 {
		issues = newReportIssues()
		var calls []reportTranscriptCall
		for _, dir := range transcriptDirs {
			calls = append(calls, loadReportTranscripts(dir, args.Since, issues)...)
		}
		if args.BehaviorOnly {
			reportWaitMessages(&b, calls, rows)
		} else {
			reportTranscripts(&b, calls)
		}
		b.add("Skipped transcript rows: " + reportTop(issues, 12))
	}
	return b.text(), nil
}

// directory is deliberately small and read-only. It is used by report instead
// of reconstructing the configured path from environment variables.
func (mc *MetricsCollector) directory() string {
	if mc == nil {
		return ""
	}
	return mc.dir
}

type reportBuilder struct{ lines []string }

func (r *reportBuilder) section(title string) { r.lines = append(r.lines, "", "## "+title) }
func (r *reportBuilder) add(s string)         { r.lines = append(r.lines, s) }
func (r *reportBuilder) text() string         { return strings.TrimSpace(strings.Join(r.lines, "\n")) + "\n" }

type reportCounter map[string]int

func newReportIssues() reportCounter { return reportCounter{} }
func (c reportCounter) add(k string) { c[k]++ }
func reportTop(c reportCounter, n int) string {
	if len(c) == 0 {
		return "none"
	}
	keys := make([]string, 0, len(c))
	for k := range c {
		keys = append(keys, k)
	}
	sort.Slice(keys, func(i, j int) bool {
		if c[keys[i]] != c[keys[j]] {
			return c[keys[i]] > c[keys[j]]
		}
		return keys[i] < keys[j]
	})
	if n > len(keys) {
		n = len(keys)
	}
	parts := make([]string, 0, n)
	for _, k := range keys[:n] {
		parts = append(parts, fmt.Sprintf("%s %d", k, c[k]))
	}
	return strings.Join(parts, ", ")
}
func reportPct(n, d int) string {
	if d == 0 {
		return "-"
	}
	return fmt.Sprintf("%.2f%%", 100*float64(n)/float64(d))
}
func reportFmtBytes(n int64) string {
	if n < 1024 {
		return fmt.Sprintf("%d B", n)
	}
	return fmt.Sprintf("%.1f KiB", float64(n)/1024)
}
func reportDist(values []int64) string {
	if len(values) == 0 {
		return "none"
	}
	v := append([]int64(nil), values...)
	sort.Slice(v, func(i, j int) bool { return v[i] < v[j] })
	n := len(v)
	median := v[(n-1)/2]
	if n%2 == 0 {
		median = (v[n/2-1] + v[n/2]) / 2
	}
	p90 := v[(9*n-1)/10]
	var sum int64
	for _, x := range v {
		sum += x
	}
	return fmt.Sprintf("n=%d median=%s p90=%s max=%s mean=%s", n, reportFmtBytes(median), reportFmtBytes(p90), reportFmtBytes(v[n-1]), reportFmtBytes(sum/int64(n)))
}
func reportString(v any) string {
	if v == nil {
		return ""
	}
	switch x := v.(type) {
	case string:
		return x
	case float64:
		return strconv.FormatFloat(x, 'g', -1, 64)
	case bool:
		return strconv.FormatBool(x)
	default:
		b, _ := json.Marshal(x)
		return string(b)
	}
}
func reportBool(row map[string]any, key string) (bool, bool) { v, ok := row[key].(bool); return v, ok }
func reportInt(row map[string]any, key string) (int64, bool) {
	v, ok := row[key]
	if !ok {
		return 0, false
	}
	switch x := v.(type) {
	case float64:
		return int64(x), true
	case int:
		return int64(x), true
	case json.Number:
		n, e := x.Int64()
		return n, e == nil
	}
	return 0, false
}
func reportTime(row map[string]any) (time.Time, bool) {
	s, ok := row["ts"].(string)
	if !ok {
		return time.Time{}, false
	}
	t, e := time.Parse(time.RFC3339Nano, strings.Replace(s, "Z", "+00:00", 1))
	return t.UTC(), e == nil
}
func reportDate(t time.Time) string { return t.UTC().Format("2006-01-02") }
func reportWindow(rows []map[string]any) string {
	var min, max time.Time
	for _, r := range rows {
		if t, ok := reportTime(r); ok {
			if min.IsZero() || t.Before(min) {
				min = t
			}
			if max.IsZero() || t.After(max) {
				max = t
			}
		}
	}
	if min.IsZero() {
		return "unknown"
	}
	return min.Format(time.RFC3339) + " to " + max.Format(time.RFC3339)
}
func loadReportMetrics(dir, since string, issues reportCounter) []map[string]any {
	paths, _ := filepath.Glob(filepath.Join(dir, "*.jsonl"))
	sort.Strings(paths)
	var rows []map[string]any
	for _, path := range paths {
		f, e := os.Open(path)
		if e != nil {
			issues.add("unreadable file")
			continue
		}
		sc := bufio.NewScanner(f)
		sc.Buffer(make([]byte, 64*1024), 16*1024*1024)
		for sc.Scan() {
			var row map[string]any
			if err := json.Unmarshal(sc.Bytes(), &row); err != nil {
				issues.add("invalid JSON")
				continue
			}
			if row == nil {
				issues.add("non-object")
				continue
			}
			t, ok := reportTime(row)
			tool, tok := row["tool"].(string)
			_, aok := reportBool(row, "allowed")
			if !ok || !tok || tool == "" || !aok {
				issues.add("invalid timestamp, tool or allowed flag")
				continue
			}
			if since != "" && reportDate(t) < since {
				continue
			}
			row["ts"] = t.Format(time.RFC3339Nano)
			rows = append(rows, row)
		}
		if sc.Err() != nil {
			issues.add("unreadable file")
		}
		_ = f.Close()
	}
	sort.SliceStable(rows, func(i, j int) bool { a, _ := reportTime(rows[i]); b, _ := reportTime(rows[j]); return a.Before(b) })
	return rows
}

func reportSuccessful(r map[string]any) bool {
	allowed, _ := reportBool(r, "allowed")
	if !allowed || reportString(r["rejection_reason"]) != "" {
		return false
	}
	code, ok := reportInt(r, "exit_code")
	if !ok {
		return false
	}
	if code == 0 {
		return true
	}
	if vals, ok := r["ok_exit"].([]any); ok {
		for _, v := range vals {
			if f, ok := v.(float64); ok && int64(f) == code {
				return true
			}
		}
	}
	return false
}
func reportCommandName(r map[string]any) string {
	if x := reportString(r["executable"]); x != "" {
		return x
	}
	words := strings.Fields(reportString(r["command"]))
	if len(words) == 0 {
		return ""
	}
	return filepath.Base(words[0])
}
func reportLabel(v any) string {
	s := reportString(v)
	if s == "" {
		return "unknown"
	}
	return s
}

func reportCounterFor(rows []map[string]any, key string) reportCounter {
	c := reportCounter{}
	for _, r := range rows {
		c[reportLabel(r[key])]++
	}
	return c
}

func reportMetrics(rep *reportBuilder, all []map[string]any) {
	calls := make([]map[string]any, 0)
	records := make([]map[string]any, 0)
	for _, r := range all {
		if reportString(r["event"]) == "call" {
			calls = append(calls, r)
		} else if reportString(r["event"]) == "" {
			records = append(records, r)
		}
	}
	rep.section("Weir server versions")
	rep.add("Commands: " + reportTop(reportCounterFor(records, "server_version"), len(records)))
	rep.add("Calls: " + reportTop(reportCounterFor(calls, "server_version"), len(calls)))
	reportCalls(rep, calls)
	runs := make([]map[string]any, 0)
	for _, r := range records {
		if reportString(r["tool"]) == "run" {
			runs = append(runs, r)
		}
	}
	reportCosts(rep, runs, calls)
	rep.section("Weir metrics")
	if len(records) == 0 {
		rep.add("No records.")
		return
	}
	days := reportCounter{}
	for _, r := range records {
		if t, ok := reportTime(r); ok {
			days[reportDate(t)]++
		}
	}
	rep.add(reportWindow(records))
	rep.add(fmt.Sprintf("%d records. By day: %s", len(records), reportTop(days, len(days))))
	rep.add("Tools: " + reportTop(reportCounterFor(records, "tool"), 12))
	cwd := reportCounter{}
	for _, r := range runs {
		cwd[reportString(r["cwd"])]++
	}
	rep.add("Projects: " + reportTop(cwd, 10))
	names := reportCounter{}
	for _, r := range runs {
		names[reportCommandName(r)]++
	}
	rep.add("Commands: " + reportTop(names, 15))
	reportFailures(rep, records)
	rep.section("Structured calls")
	seqs := reportCounter{}
	for _, r := range runs {
		if s := reportString(r["sequence_id"]); s != "" {
			seqs[s]++
		}
	}
	translated := reportCounter{}
	filters := reportCounter{}
	for _, r := range records {
		if xs, ok := r["translated"].([]any); ok {
			for _, x := range xs {
				translated[reportString(x)]++
			}
		}
		if fs, ok := r["filters"].([]any); ok {
			for _, x := range fs {
				if m, ok := x.(map[string]any); ok {
					filters[reportString(m["type"])]++
				}
			}
		}
	}
	rep.add("Translated shell habits: " + reportTop(translated, 12))
	lengths := reportCounter{}
	for _, steps := range seqs {
		lengths[strconv.Itoa(steps)]++
	}
	rep.add(fmt.Sprintf("Sequences: %d, steps each: %s", len(seqs), reportTop(lengths, len(lengths))))
	rep.add("Filters: " + reportTop(filters, 12))
	rep.section("Output and time")
	truncated := 0
	timed := 0
	slow := reportCounter{}
	timeoutValues := reportCounter{}
	maxLinesZero := reportCounter{}
	okExitRuns := 0
	okExitLists := reportCounter{}
	broadOKExit := reportCounter{}
	for _, r := range runs {
		if v, _ := reportBool(r, "truncated"); v {
			truncated++
		}
		if max, ok := r["requested_max_lines"]; ok && reportIntValue(max) == 0 {
			maxLinesZero[reportString(r["executable"])]++
		}
		if codes, ok := r["ok_exit"].([]any); ok {
			okExitRuns++
			okExitLists[reportString(codes)]++
			if len(codes) > 2 {
				broadOKExit[reportString(r["executable"])]++
			}
		}
		if _, ok := r["requested_timeout"]; ok {
			timed++
			timeoutValues[reportString(r["requested_timeout"])]++
		}
		if d, _ := reportInt(r, "duration_ms"); d > reportSoftWaitMS {
			slow[reportCommandName(r)]++
		}
	}
	rep.add(fmt.Sprintf("Truncated views: %d of %d runs", truncated, len(runs)))
	rep.add(fmt.Sprintf("max_lines 0 (line limit disabled) asked for: %s", reportTop(maxLinesZero, 5)))
	rep.add(fmt.Sprintf("ok_exit: %d runs; lists %s; broad lists (3+ codes) on %s", okExitRuns, reportTop(okExitLists, 5), reportTop(broadOKExit, 5)))
	rep.add(fmt.Sprintf("timeout set on %d runs (%s); values %s", timed, reportPct(timed, len(runs)), reportTop(timeoutValues, 6)))
	rep.add(fmt.Sprintf("Runs past the soft wait (~20s): %d. Commands: %s", sumReportCounter(slow), reportTop(slow, 5)))
	reportOutput(rep, runs)
	rep.section("Reruns (same command and cwd within 10 min)")
	type prior struct {
		row map[string]any
		t   time.Time
	}
	last := map[string]prior{}
	reruns := [][2]map[string]any{}
	skipped := 0
	for _, r := range runs {
		if !reportSuccessful(r) || reportString(r["command"]) == "" {
			continue
		}
		name := reportCommandName(r)
		if MissingStdinDigest(name, reportString(r["stdin_sha256"])) {
			skipped++
			continue
		}
		t, ok := reportTime(r)
		if !ok {
			continue
		}
		key := reportString(r["session"]) + "\x00" + reportString(r["command"]) + "\x00" + reportString(r["cwd"]) + "\x00" + reportString(r["stdin_sha256"])
		if p, ok := last[key]; ok && t.Sub(p.t) < RepeatWindow {
			reruns = append(reruns, [2]map[string]any{r, p.row})
		}
		last[key] = prior{r, t}
	}
	changed := 0
	readCount := 0
	var missingSession, truncatedBefore int
	repeat := reportCounter{}
	readNames := reportCounter{}
	for _, pair := range reruns {
		a, p := pair[0], pair[1]
		if reportString(a["session"]) == "" {
			missingSession++
		}
		if reportBoolValue(p, "truncated") {
			truncatedBefore++
		}
		if changedView(a, p) {
			changed++
		}
		if map[string]bool{"cat": true, "rg": true, "grep": true, "head": true, "tail": true, "ls": true, "wc": true}[reportCommandName(a)] {
			readCount++
			readNames[reportCommandName(a)]++
		}
		// Match the offline report's bounded command previews.
		cmd := []rune(reportString(a["command"]))
		repeat[string(cmd[:min(len(cmd), 60)])]++
	}
	rep.add(fmt.Sprintf("%d successful repeats, %d without session IDs. Excluded %d interpreter runs without stdin digests.", len(reruns), missingSession, skipped))
	rep.add(fmt.Sprintf("After truncation: %d. Changed filters or bounds: %d. Repeated inspection commands: %d (%s).", truncatedBefore, changed, readCount, reportTop(readNames, 7)))
	rep.add("Most repeated: " + reportTop(repeat, 6))
}
func reportIntValue(v any) int64 {
	switch x := v.(type) {
	case float64:
		return int64(x)
	case int:
		return int64(x)
	}
	return -1
}

func reportFailures(rep *reportBuilder, records []map[string]any) {
	denied := []map[string]any{}
	errors := []map[string]any{}
	for _, r := range records {
		allowed, _ := reportBool(r, "allowed")
		if !allowed {
			denied = append(denied, r)
		} else if reportString(r["rejection_reason"]) != "" {
			errors = append(errors, r)
		}
	}
	rep.section("Refusals and recovery")
	rep.add(fmt.Sprintf("Denied %d of %d (%s). Reasons: %s", len(denied), len(records), reportPct(len(denied), len(records)), reportTop(reportCounterFor(denied, "rejection_reason"), 8)))
	rep.add(fmt.Sprintf("Allowed with errors %d of %d (%s). Reasons: %s", len(errors), len(records), reportPct(len(errors), len(records)), reportTop(reportCounterFor(errors, "rejection_reason"), 8)))
	exits := []map[string]any{}
	for _, r := range records {
		if reportString(r["tool"]) == "run" {
			if _, ok := r["exit_code"]; ok && reportBoolValue(r, "allowed") && reportString(r["rejection_reason"]) == "" {
				exits = append(exits, r)
			}
		}
	}
	bad := 0
	for _, r := range exits {
		if !reportSuccessful(r) {
			bad++
		}
	}
	rep.add(fmt.Sprintf("Unaccepted exit codes on %d of %d runs with recorded exits and no rejection reason.", bad, len(exits)))
	outcomes := reportCounter{}
	var next map[string]map[string]any
	for i := len(records) - 1; i >= 0; i-- {
		r := records[i]
		session := reportString(r["session"])
		if _, ok := r["allowed"].(bool); !ok {
			continue
		}
		if !reportBoolValue(r, "allowed") {
			if session == "" || reportString(r["cwd"]) == "" || reportCommandName(r) == "" {
				outcomes["missing identity"]++
			} else if n, ok := next[session]; !ok {
				outcomes["no next record"]++
			} else if reportString(n["cwd"]) == reportString(r["cwd"]) && reportCommandName(n) == reportCommandName(r) {
				if t1, ok := reportTime(r); ok {
					if t2, ok := reportTime(n); ok && t2.Sub(t1) < 2*time.Minute && reportSuccessful(n) {
						outcomes["possible recovery"]++
					} else {
						outcomes["no match"]++
					}
				}
			} else {
				outcomes["no match"]++
			}
		}
		if next == nil {
			next = map[string]map[string]any{}
		}
		next[session] = r
	}
	rep.add("Next command in same session, same directory and program, accepted exit within 2 min: " + reportTop(outcomes, 8))
}
func reportBoolValue(r map[string]any, k string) bool { v, _ := r[k].(bool); return v }

func reportOutput(rep *reportBuilder, runs []map[string]any) {
	pairs := []map[string]any{}
	for _, r := range runs {
		if _, a := r["output_bytes_pre"]; a {
			if _, b := r["output_bytes_post"]; b {
				pairs = append(pairs, r)
			}
		}
	}
	rep.add(fmt.Sprintf("Explicit byte pairs on %d of %d runs (%s). Missing or omitted zero counts excluded.", len(pairs), len(runs), reportWindow(pairs)))
	if len(pairs) > 0 {
		var before, after int64
		smaller := 0
		for _, r := range pairs {
			x, _ := reportInt(r, "output_bytes_pre")
			y, _ := reportInt(r, "output_bytes_post")
			before += x
			after += y
			if x > y {
				smaller++
			}
		}
		rep.add(fmt.Sprintf("Command output %d bytes, initial views %d bytes (%s reduction, %d smaller views). Excludes response framing and later reads.", before, after, reportPct(int(before-after), int(before)), smaller))
	}
}

func reportCalls(rep *reportBuilder, calls []map[string]any) {
	rep.section("Weir metrics: calls")
	if len(calls) == 0 {
		rep.add("No call records (weir before session and response_bytes were recorded).")
		return
	}
	rep.add(reportWindow(calls))
	clients := map[string][]map[string]any{}
	for _, c := range calls {
		client := reportString(c["client"])
		if client == "" {
			client = "unknown"
		}
		clients[client] = append(clients[client], c)
	}
	keys := make([]string, 0, len(clients))
	for k := range clients {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		cnt := reportCounter{}
		for _, c := range clients[k] {
			cnt[reportString(c["tool"])]++
		}
		rep.add(fmt.Sprintf("%s (%s): %s", k, reportWindow(clients[k]), reportTop(cnt, 20)))
	}
	sessions := reportCounter{}
	sessionBytes := map[string]int64{}
	vers := reportCounter{}
	for _, c := range calls {
		id := reportString(c["session"])
		sessions[id]++
		if !reportBoolValue(c, "cancelled") {
			sessionBytes[id] += mustReportInt(c, "response_bytes")
		}
		vers[reportString(c["client"])+" "+reportString(c["client_version"])]++
	}
	rep.add(fmt.Sprintf("%d calls in %d sessions. Clients: %s", len(calls), len(sessions), reportTop(vers, 5)))
	errs := reportCounter{}
	cancelled := 0
	for _, c := range calls {
		if reportBoolValue(c, "is_error") {
			errs[reportString(c["tool"])]++
		}
		if reportBoolValue(c, "cancelled") {
			cancelled++
		}
	}
	rep.add(fmt.Sprintf("Errors: %s; cancelled: %d", reportTop(errs, 8), cancelled))
	views := reportCounter{}
	reasons := reportCounter{}
	for _, c := range calls {
		if items, ok := c["step_views"].([]any); ok {
			for _, item := range items {
				if v, ok := item.(map[string]any); ok {
					views[reportString(v["view"])]++
					if reason := reportString(v["reason"]); reason != "" {
						reasons[reason]++
					}
				}
			}
		}
	}
	if len(views) > 0 {
		rep.add("Sequence steps in returned answers: " + reportTop(views, 8))
		rep.add("Reasons for summaries or pointers: " + reportTop(reasons, 8))
	}

	sizes := map[string][]int64{}
	for _, c := range calls {
		if !reportBoolValue(c, "cancelled") {
			sizes[reportString(c["tool"])] = append(sizes[reportString(c["tool"])], mustReportInt(c, "response_bytes"))
		}
	}
	rep.add("Response sizes (bytes of text weir returned):")
	for _, k := range sortedSliceKeys(sizes) {
		rep.add(fmt.Sprintf("  %-12s %s", k, reportDist(sizes[k])))
	}
	var all []int64
	for _, v := range sizes {
		all = append(all, v...)
	}
	rep.add(fmt.Sprintf("  %-12s %s", "all", reportDist(all)))
	var counts, totals []int64
	var peak int
	for id, n := range sessions {
		counts = append(counts, int64(n))
		totals = append(totals, sessionBytes[id])
		peak = max(peak, n)
	}
	rep.add(fmt.Sprintf("Per session: median %g calls, max %d. Text returned %s", medianReport(counts), peak, reportDist(totals)))
}
func mustReportInt(r map[string]any, k string) int64 { x, _ := reportInt(r, k); return x }
func sortedSliceKeys[T any](m map[string][]T) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}

type reportCostTotals struct {
	starts, initial, later, calls, logs, queried, unknown, pending, measured, raw, returned int64
}

func addReportCostTotals(dst *reportCostTotals, src *reportCostTotals) {
	dst.starts += src.starts
	dst.initial += src.initial
	dst.later += src.later
	dst.calls += src.calls
	dst.logs += src.logs
	dst.queried += src.queried
	dst.unknown += src.unknown
	dst.pending += src.pending
	dst.measured += src.measured
	dst.raw += src.raw
	dst.returned += src.returned
}

func reportComma(n int64) string {
	s := strconv.FormatInt(n, 10)
	start := 0
	if strings.HasPrefix(s, "-") {
		start = 1
	}
	for i := len(s) - 3; i > start; i -= 3 {
		s = s[:i] + "," + s[i:]
	}
	return s
}

func reportCostLine(rep *reportBuilder, label string, t *reportCostTotals) {
	rep.add(fmt.Sprintf("%s: %d starts, %s initial bytes, %d follow-ups adding %s bytes, %s bytes total. Stored run logs read: %d of %d (%s).", label, t.starts, reportComma(t.initial), t.calls, reportComma(t.later), reportComma(t.initial+t.later), t.queried, t.logs, reportPct(int(t.queried), int(t.logs))))
	rep.add(fmt.Sprintf("  Missing command data: %d. Handovers without observed completion: %d. Comparable executions: %d.", t.unknown, t.pending, t.measured))
	if t.measured > 0 {
		rep.add(fmt.Sprintf("  Raw output %s bytes, responses %s bytes (%s of raw), raw minus responses %+d bytes.", reportComma(t.raw), reportComma(t.returned), reportPct(int(t.returned), int(t.raw)), t.raw-t.returned))
	}
}

func reportCosts(rep *reportBuilder, runs, calls []map[string]any) {
	rep.section("Execution costs in the selected window")
	starts := []map[string]any{}
	for _, c := range calls {
		if reportString(c["tool"]) == "run" || reportString(c["tool"]) == "job_start" {
			starts = append(starts, c)
		}
	}
	jobs := map[string]map[string]any{}
	for _, c := range starts {
		if id := reportString(c["job_id"]); id != "" {
			jobs[id] = c
		}
	}
	steps := map[string][]map[string]any{}
	owners := map[string]map[string]bool{}
	for _, r := range append(append([]map[string]any{}, runs...), calls...) {
		job := reportString(r["job_id"])
		if job == "" {
			continue
		}
		if id := reportString(r["log_id"]); id != "" {
			if owners[id] == nil {
				owners[id] = map[string]bool{}
			}
			owners[id][job] = true
		}
		if reportString(r["event"]) != "call" {
			steps[job] = append(steps[job], r)
		}
	}
	reads := map[string][]map[string]any{}
	unmatched := []map[string]any{}
	for _, c := range calls {
		tool := reportString(c["tool"])
		var job string
		if tool == "log_query" {
			set := owners[reportString(c["log_id"])]
			if len(set) == 1 {
				for id := range set {
					job = id
				}
			}
		} else if tool == "job_wait" || tool == "job_get" || tool == "job_logs" || tool == "job_cancel" {
			job = reportString(c["job_id"])
		} else {
			continue
		}
		if job != "" {
			if _, ok := jobs[job]; ok {
				reads[job] = append(reads[job], c)
			} else {
				unmatched = append(unmatched, c)
			}
		} else {
			unmatched = append(unmatched, c)
		}
	}
	size := func(c map[string]any) int64 {
		if reportBoolValue(c, "cancelled") {
			return 0
		}
		return mustReportInt(c, "response_bytes")
	}
	missing := 0
	var missingBytes int64
	for _, c := range starts {
		if reportString(c["job_id"]) == "" {
			missing++
			missingBytes += size(c)
		}
	}
	rep.add(fmt.Sprintf("Starts with job IDs: %d of %d. Unlinked starts: %d (%d bytes). Unmatched follow-ups: %d (%d bytes).", len(jobs), len(starts), missing, missingBytes, len(unmatched), sumReportSizes(unmatched, size)))
	groups := map[string]*reportCostTotals{}
	for id, start := range jobs {
		group := reportString(start["client"]) + ", " + reportString(start["server_version"])
		if groups[group] == nil {
			groups[group] = &reportCostTotals{}
		}
		t := groups[group]
		t.starts++
		t.initial += size(start)
		follow := reads[id]
		for _, c := range follow {
			t.later += size(c)
		}
		t.calls += int64(len(follow))
		logs := map[string]bool{}
		queried := map[string]bool{}
		for _, r := range steps[id] {
			if l := reportString(r["log_id"]); l != "" {
				logs[l] = true
			}
		}
		for _, c := range follow {
			if reportString(c["tool"]) == "log_query" && !reportBoolValue(c, "is_error") && !reportBoolValue(c, "cancelled") {
				queried[reportString(c["log_id"])] = true
			}
		}
		t.logs += int64(len(logs))
		for l := range logs {
			if queried[l] {
				t.queried++
			}
		}
		cmds := steps[id]
		if len(cmds) == 0 {
			t.unknown++
			continue
		}
		valid := true
		stepsSeen := make(map[int64]bool)
		for _, r := range cmds {
			if reportString(r["sequence_id"]) != "" {
				step, _ := reportInt(r, "step")
				if step < 1 || step > int64(len(cmds)) || stepsSeen[step] {
					valid = false
				}
				stepsSeen[step] = true
			}
			if _, a := r["output_bytes_pre"]; !a {
				if !reportBoolValue(r, "empty_output") {
					valid = false
				}
			}
		}
		if !valid || (len(stepsSeen) > 0 && len(stepsSeen) != len(cmds)) {
			t.unknown++
			continue
		}
		if reportString(start["outcome"]) == "running" {
			done := false
			for _, c := range follow {
				if !reportBoolValue(c, "cancelled") && (reportString(c["outcome"]) == "succeeded" || reportString(c["outcome"]) == "failed" || reportString(c["outcome"]) == "cancelled") && (reportString(c["tool"]) == "job_wait" || reportString(c["tool"]) == "job_get" || reportString(c["tool"]) == "job_logs") {
					done = true
				}
			}
			if !done {
				t.pending++
				continue
			}
		}
		t.measured++
		for _, r := range cmds {
			t.raw += mustReportInt(r, "output_bytes_pre")
		}
		t.returned += size(start) + sumReportSizes(follow, size)
	}
	clientGroups := reportCounter{}
	clientTotals := map[string]*reportCostTotals{}
	for group, t := range groups {
		client := group
		if i := strings.Index(group, ", "); i >= 0 {
			client = group[:i]
		}
		clientGroups[client]++
		if clientTotals[client] == nil {
			clientTotals[client] = &reportCostTotals{}
		}
		addReportCostTotals(clientTotals[client], t)
	}
	keys := make([]string, 0, len(groups))
	for k := range groups {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		reportCostLine(rep, k, groups[k])
	}
	if len(groups) > 1 {
		rep.add("Totals:")
		clientKeys := make([]string, 0, len(clientTotals))
		for client := range clientTotals {
			clientKeys = append(clientKeys, client)
		}
		sort.Strings(clientKeys)
		for _, client := range clientKeys {
			if clientGroups[client] > 1 {
				reportCostLine(rep, client+", all versions", clientTotals[client])
			}
		}
		all := &reportCostTotals{}
		for _, t := range groups {
			addReportCostTotals(all, t)
		}
		reportCostLine(rep, "All clients", all)
	}
}
func sumReportSizes(rows []map[string]any, f func(map[string]any) int64) int64 {
	var n int64
	for _, r := range rows {
		n += f(r)
	}
	return n
}

// Transcript loading normalizes Claude Code content blocks, Codex response_item
// records, and Pi session entries. Pi calls are toolCall/toolResult records;
// Claude uses tool_use/tool_result; Codex uses function_call/function_call_output.
// Keeping this normalization here makes the report's comparisons provider-neutral
// and means new MCP clients need only the same small JSONL shape.
type reportTranscriptCall struct {
	MessageID        string
	File, TS, Name   string
	Input            map[string]any
	Result           string
	HasResult, Error bool
}

func defaultTranscriptDirs() []string {
	home, e := os.UserHomeDir()
	if e != nil {
		return nil
	}
	return []string{filepath.Join(home, ".claude", "projects"), filepath.Join(home, ".codex", "sessions"), filepath.Join(home, ".pi", "agent", "sessions")}
}
func reportJSONLines(dir string, issues reportCounter, fn func(string, string, map[string]any)) {
	if _, err := os.Stat(dir); err != nil {
		issues.add("missing directory")
		return
	}
	_ = filepath.WalkDir(dir, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return nil
		}
		if d.IsDir() {
			return nil
		}
		if filepath.Ext(path) != ".jsonl" {
			return nil
		}
		f, e := os.Open(path)
		if e != nil {
			issues.add("unreadable file")
			return nil
		}
		sc := bufio.NewScanner(f)
		sc.Buffer(make([]byte, 64*1024), 16*1024*1024)
		for sc.Scan() {
			var row map[string]any
			if err := json.Unmarshal(sc.Bytes(), &row); err != nil {
				issues.add("invalid JSON")
				continue
			}
			if row == nil {
				issues.add("non-object")
				continue
			}
			fn(path, sc.Text(), row)
		}
		if sc.Err() != nil {
			issues.add("unreadable file")
		}
		_ = f.Close()
		return nil
	})
}
func reportTextOf(v any) string {
	switch x := v.(type) {
	case string:
		return x
	case []any:
		var b strings.Builder
		for _, item := range x {
			if m, ok := item.(map[string]any); ok {
				b.WriteString(reportString(m["text"]))
			} else if s, ok := item.(string); ok {
				b.WriteString(s)
			}
		}
		return b.String()
	case map[string]any:
		return reportString(x["text"])
	}
	return ""
}

type reportTranscriptResult struct {
	text string
	err  bool
}

func reportAddTranscriptCall(path, ts, since, id, name string, input map[string]any, calls map[string]*reportTranscriptCall, undated, dated map[string]bool, issues reportCounter) {
	if id == "" {
		issues.add("invalid tool call")
		return
	}
	t, err := time.Parse(time.RFC3339Nano, strings.Replace(ts, "Z", "+00:00", 1))
	if err != nil {
		undated[id] = true
		return
	}
	dated[id] = true
	if since != "" && t.UTC().Format("2006-01-02") < since {
		return
	}
	if _, exists := calls[id]; exists {
		return
	}
	if name == "bash" || name == "exec_command" {
		name = "Bash"
		if command := reportString(input["cmd"]); command != "" {
			input["command"] = command
		}
	}
	calls[id] = &reportTranscriptCall{File: path, TS: t.UTC().Format(time.RFC3339Nano), Name: name, Input: input}
}

func reportParseJSONArguments(value any) map[string]any {
	input := map[string]any{}
	switch x := value.(type) {
	case map[string]any:
		return x
	case string:
		_ = json.Unmarshal([]byte(x), &input)
	}
	return input
}

func reportParseCodexRow(path string, row map[string]any, since string, calls map[string]*reportTranscriptCall, results map[string]reportTranscriptResult, undated, dated map[string]bool, issues reportCounter) bool {
	if reportString(row["type"]) != "response_item" {
		return false
	}
	payload, ok := row["payload"].(map[string]any)
	if !ok {
		return true
	}
	ts := reportString(row["timestamp"])
	typ := reportString(payload["type"])
	switch typ {
	case "function_call":
		name := reportString(payload["name"])
		if name != "mcp__weir__" && !strings.HasPrefix(name, "mcp__weir__") && name != "exec_command" {
			return true
		}
		id := reportString(payload["call_id"])
		if id == "" {
			id = reportString(payload["id"])
		}
		reportAddTranscriptCall(path, ts, since, id, name, reportParseJSONArguments(payload["arguments"]), calls, undated, dated, issues)
	case "function_call_output":
		id := reportString(payload["call_id"])
		if id != "" {
			results[id] = reportTranscriptResult{text: reportTextOf(payload["output"]), err: reportString(payload["status"]) == "failed"}
		}
	case "custom_tool_call":
		// Codex's codemode integration records the JavaScript as a custom
		// tool call. Keep the first Weir namespace call visible in the report;
		// the complete script remains in the source transcript.
		input := reportString(payload["input"])
		match := regexp.MustCompile(`tools\.mcp__weir__([A-Za-z0-9_]+)\s*\(`).FindStringSubmatch(input)
		if len(match) == 0 {
			return true
		}
		id := reportString(payload["call_id"])
		if id == "" {
			id = reportString(payload["id"])
		}
		reportAddTranscriptCall(path, ts, since, id, "mcp__weir__"+match[1], map[string]any{"codemode": true}, calls, undated, dated, issues)
	case "custom_tool_call_output":
		id := reportString(payload["call_id"])
		if id != "" {
			results[id] = reportTranscriptResult{text: reportTextOf(payload["output"]), err: reportString(payload["status"]) == "failed"}
		}
	}
	return true
}

func loadReportTranscripts(dir, since string, issues reportCounter) []reportTranscriptCall {
	if dir == "" {
		return nil
	}
	calls := map[string]*reportTranscriptCall{}
	results := map[string]reportTranscriptResult{}
	undated := map[string]bool{}
	dated := map[string]bool{}
	reportJSONLines(dir, issues, func(path, _ string, row map[string]any) {
		if reportParseCodexRow(path, row, since, calls, results, undated, dated, issues) {
			return
		}
		msg, ok := row["message"].(map[string]any)
		if !ok {
			return
		}
		content, ok := msg["content"].([]any)
		if !ok {
			return
		}
		role := reportString(msg["role"])
		ts := reportString(row["timestamp"])
		if ts == "" {
			ts = reportString(row["ts"])
		}
		for _, v := range content {
			item, ok := v.(map[string]any)
			if !ok {
				continue
			}
			typ := reportString(item["type"])
			name := reportString(item["name"])
			id := reportString(item["id"])
			// Older Claude exports omit the assistant role on tool_use messages.
			toolUse := typ == "tool_use" && (role == "assistant" || role == "")
			toolCall := typ == "toolCall" && role == "assistant"
			if (toolUse || toolCall) && (name == "Bash" || name == "bash" || strings.HasPrefix(name, "mcp__weir__")) {
				_, validInput := item["input"].(map[string]any)
				if id == "" || (typ == "tool_use" && !validInput) {
					issues.add("invalid tool call")
					continue
				}
				t, e := time.Parse(time.RFC3339Nano, strings.Replace(ts, "Z", "+00:00", 1))
				if e != nil {
					undated[id] = true
					continue
				}
				dated[id] = true
				if since != "" && t.UTC().Format("2006-01-02") < since {
					continue
				}
				input := map[string]any{}
				if x, ok := item["input"].(map[string]any); ok {
					input = x
				}
				if x, ok := item["arguments"].(map[string]any); ok {
					input = x
				}
				if _, ok := calls[id]; ok {
					continue
				}
				calls[id] = &reportTranscriptCall{File: path, MessageID: reportString(msg["id"]), TS: t.UTC().Format(time.RFC3339Nano), Name: func() string {
					if name == "bash" {
						return "Bash"
					}
					return name
				}(), Input: input}
			}
			if role == "toolResult" || typ == "tool_result" {
				rid := reportString(item["tool_use_id"])
				if rid == "" {
					rid = reportString(msg["toolCallId"])
				}
				if rid == "" {
					rid = reportString(item["toolCallId"])
				}
				if rid != "" {
					results[rid] = reportTranscriptResult{text: reportTextOf(item["content"]), err: reportBoolValue(item, "is_error")}
					if reportString(msg["toolName"]) != "" {
						results[rid] = reportTranscriptResult{text: reportTextOf(msg["content"]), err: reportBoolValue(msg, "isError")}
					}
				}
			}
		}
	})
	for id, c := range calls {
		if r, ok := results[id]; ok {
			c.Result = r.text
			c.HasResult = true
			c.Error = r.err
		}
	}
	for id := range undated {
		if !dated[id] {
			issues.add("unique calls without valid timestamps")
		}
	}
	out := make([]reportTranscriptCall, 0, len(calls))
	for _, c := range calls {
		out = append(out, *c)
	}
	sort.SliceStable(out, func(i, j int) bool {
		a, _ := time.Parse(time.RFC3339Nano, out[i].TS)
		b, _ := time.Parse(time.RFC3339Nano, out[j].TS)
		return a.Before(b)
	})
	return out
}

var reportLeadingCD = regexp.MustCompile(`^\s*cd\s+("[^"]*"|'[^']*'|\S+)\s*(&&|;)`)
var reportLeadingEnv = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*=`)

func reportProgramOf(command string) string {
	text := command
	for {
		m := reportLeadingCD.FindStringIndex(text)
		if m == nil {
			break
		}
		text = text[m[1]:]
	}
	words := strings.Fields(text)
	for len(words) > 0 && reportLeadingEnv.MatchString(words[0]) {
		words = words[1:]
	}
	if len(words) == 0 {
		return ""
	}
	name := filepath.Base(words[0])
	switch name {
	case "git", "go", "gh", "cargo", "npm", "swamp":
		for i := 1; i < len(words); i++ {
			w := words[i]
			if w == "-C" || w == "-c" {
				i++
				continue
			}
			if !strings.HasPrefix(w, "-") {
				return name + " " + w
			}
		}
	}
	return name
}
func reportTranscriptWindow(calls []reportTranscriptCall) string {
	rows := make([]map[string]any, 0, len(calls))
	for _, c := range calls {
		rows = append(rows, map[string]any{"ts": c.TS})
	}
	return reportWindow(rows)
}
func reportTranscriptBytes(s string) int64 { return int64(len([]byte(s))) }

func reportTranscripts(rep *reportBuilder, calls []reportTranscriptCall) {
	weir := []reportTranscriptCall{}
	bash := []reportTranscriptCall{}
	for _, c := range calls {
		if strings.HasPrefix(c.Name, "mcp__weir__") {
			c.Name = strings.TrimPrefix(c.Name, "mcp__weir__")
			weir = append(weir, c)
		} else if c.Name == "Bash" {
			bash = append(bash, c)
		}
	}
	sort.SliceStable(weir, func(i, j int) bool { return weir[i].TS < weir[j].TS })
	sort.SliceStable(bash, func(i, j int) bool { return bash[i].TS < bash[j].TS })
	rep.section("Transcripts: weir calls")
	if len(weir) == 0 {
		rep.add("No weir calls found.")
	} else {
		rep.add(reportTranscriptWindow(weir))
		files := reportCounter{}
		tools := reportCounter{}
		errs := reportCounter{}
		sizes := map[string][]int64{}
		for _, c := range weir {
			files[c.File]++
			tools[c.Name]++
			if c.Error {
				errs[c.Name]++
			}
			if c.HasResult {
				sizes[c.Name] = append(sizes[c.Name], reportTranscriptBytes(c.Result))
			}
		}
		rep.add(fmt.Sprintf("%d calls in %d session files: %s", len(weir), len(files), reportTop(tools, 12)))
		rep.add("Errors: " + reportTop(errs, 8))
		rep.add("Response sizes (UTF-8 bytes in transcript results):")
		for _, k := range sortedSliceKeys(sizes) {
			rep.add(fmt.Sprintf("  %-12s %s", k, reportDist(sizes[k])))
		}
		var all []int64
		for _, v := range sizes {
			all = append(all, v...)
		}
		rep.add(fmt.Sprintf("  %-12s %s", "all", reportDist(all)))
	}
	reportTranscriptPrevious(rep, weir)
	reportTranscriptJobs(rep, weir)
	rep.section("Transcripts: Bash, for comparison")
	rep.add(fmt.Sprintf("%d Bash calls (%s)", len(bash), reportTranscriptWindow(bash)))
	vals := []int64{}
	for _, c := range bash {
		if c.HasResult {
			vals = append(vals, reportTranscriptBytes(c.Result))
		}
	}
	rep.add("Response sizes: " + reportDist(vals))
	if len(weir) > 0 {
		rep.add("Weir calls: " + reportTranscriptWindow(weir) + ". The periods and the work differ, so the totals are not like for like; the next section compares the same commands.")
	}
	var runs []reportTranscriptCall
	for _, c := range weir {
		if c.Name == "run" {
			runs = append(runs, c)
		}
	}
	reportByTranscriptCommand(rep, bash, runs)
	reportTranscriptHabits(rep, bash, runs)
}
func reportCallSizes(calls []reportTranscriptCall) map[string][]int64 {
	out := map[string][]int64{}
	for _, c := range calls {
		if n := reportProgramOf(reportString(c.Input["command"])); n != "" && c.HasResult {
			out[n] = append(out[n], reportTranscriptBytes(c.Result))
		}
	}
	return out
}

var stepPointer = regexp.MustCompile("\\d+\\. `.*log_query")

func reportTranscriptPrevious(rep *reportBuilder, calls []reportTranscriptCall) {
	rep.section("Transcripts: previous non-query Weir response before log_query")
	previous := map[string]reportTranscriptCall{}
	why := reportCounter{}
	queries := reportCounter{}
	for _, c := range calls {
		if c.Name == "log_query" {
			id := reportString(c.Input["id"])
			queries[id]++
			p, ok := previous[c.File]
			if !ok {
				why["unknown"]++
			} else if stepPointer.MatchString(p.Result) {
				why["a sequence step's pointer"]++
			} else if strings.Contains(p.Result, "truncated=true") {
				why["a truncated view"]++
			} else if strings.Contains(p.Result, "Still running") || strings.HasPrefix(p.Name, "job_") {
				why["a job or handover"]++
			} else if strings.Contains(p.Result, "full_output=log_query") {
				why["a full_output pointer"]++
			} else {
				why["other"]++
			}
		} else {
			previous[c.File] = c
		}
	}
	rep.add(fmt.Sprintf("%d log_query calls over %d logs. After: %s", sumReportCounter(queries), len(queries), reportTop(why, 8)))
	counts := reportCounter{}
	for _, n := range queries {
		counts[strconv.Itoa(n)+"x"]++
	}
	rep.add("Queries per log: " + reportTop(counts, 8))
	selectors := reportCounter{}
	for _, c := range calls {
		if c.Name != "log_query" {
			continue
		}
		keys := make([]string, 0, len(c.Input))
		for k := range c.Input {
			if k != "id" {
				keys = append(keys, k)
			}
		}
		sort.Strings(keys)
		selectors[strings.Join(keys, ",")]++
	}
	rep.add("Selectors used: " + reportTop(selectors, 8))
}

func sumReportCounter(c reportCounter) int {
	var n int
	for _, v := range c {
		n += v
	}
	return n
}

func reportTranscriptJobs(rep *reportBuilder, calls []reportTranscriptCall) {
	rep.section("Transcripts: jobs")
	waits := reportCounter{}
	timeouts := reportCounter{}
	for _, c := range calls {
		if c.Name != "job_wait" {
			continue
		}
		id := reportString(c.Input["id"])
		waits[id]++
		timeouts[reportString(c.Input["timeout"])]++
	}
	perJob := reportCounter{}
	for _, n := range waits {
		perJob[strconv.Itoa(n)+"x"]++
	}
	rep.add("job_wait calls per job: " + reportTop(perJob, 8))
	rep.add("job_wait timeouts: " + reportTop(timeouts, 8))
}

func reportByTranscriptCommand(rep *reportBuilder, bash, weir []reportTranscriptCall) {
	rep.section("Transcripts: Bash and weir run, by command")
	b := reportCallSizes(bash)
	w := reportCallSizes(weir)
	shared := []string{}
	for n := range b {
		if len(w[n]) >= reportByCommandMinimum && len(b[n]) >= reportByCommandMinimum {
			shared = append(shared, n)
		}
	}
	sort.Slice(shared, func(i, j int) bool {
		a, c := shared[i], shared[j]
		x, y := len(b[a])+len(w[a]), len(b[c])+len(w[c])
		if x == y {
			return a < c
		}
		return x > y
	})
	rep.add(fmt.Sprintf("Single commands with at least %d calls on each side. Sizes are UTF-8 bytes of transcript results.", reportByCommandMinimum))
	if len(shared) == 0 {
		rep.add("No command has enough calls on both sides.")
		return
	}
	var bi, wi int
	var weirBytes int64
	var weightedBash float64
	for i, n := range shared {
		if i < 20 {
			rep.add(fmt.Sprintf("  %s  Bash %s  weir %s", n, reportDist(b[n]), reportDist(w[n])))
		}
		bi += len(b[n])
		wi += len(w[n])
		for _, size := range w[n] {
			weirBytes += size
		}
		var bashBytes int64
		for _, size := range b[n] {
			bashBytes += size
		}
		// Give the Bash mean for each command the same weight it has in Weir.
		weightedBash += float64(bashBytes) * float64(len(w[n])) / float64(len(b[n]))
	}
	if len(shared) > 20 {
		rep.add(fmt.Sprintf("  ... and %d more", len(shared)-20))
	}
	total := func(groups map[string][]int64) int {
		count := 0
		for _, sizes := range groups {
			count += len(sizes)
		}
		return count
	}
	rep.add(fmt.Sprintf("%d commands, covering %d of %d Bash calls and %d of %d weir runs. Median smaller with weir for %d of them.", len(shared), bi, total(b), wi, total(w), countSmallerMedians(shared, b, w)))
	ratio := "-"
	if weightedBash > 0 {
		ratio = fmt.Sprintf("%.2f%%", 100*float64(weirBytes)/weightedBash)
	}
	rep.add(fmt.Sprintf("Over these commands, weir mean %s against a Bash mean of %s weighted to weir's command mix (weir returns %s of it).", reportFmtBytes(weirBytes/int64(wi)), reportFmtBytes(int64(weightedBash/float64(wi))), ratio))
}

func countSmallerMedians(names []string, b, w map[string][]int64) int {
	n := 0
	for _, name := range names {
		if medianReport(w[name]) < medianReport(b[name]) {
			n++
		}
	}
	return n
}
func medianReport(v []int64) float64 {
	if len(v) == 0 {
		return 0
	}
	x := append([]int64(nil), v...)
	sort.Slice(x, func(i, j int) bool { return x[i] < x[j] })
	return float64(x[(len(x)-1)/2]+x[len(x)/2]) / 2
}
func reportTranscriptHabits(rep *reportBuilder, bash, runs []reportTranscriptCall) {
	rep.section("Transcript request habits")
	reportHabitGroup(rep, "Bash", bash, false)
	reportHabitGroup(rep, "Weir run", runs, true)
	files := map[string]bool{}
	for _, c := range bash {
		files[c.File] = true
	}
	shared := map[string]bool{}
	for _, c := range runs {
		if files[c.File] {
			shared[c.File] = true
		}
	}
	if len(shared) == 0 {
		return
	}
	rep.add(fmt.Sprintf("%d transcript files contain both tools. Subsets below overlap the totals.", len(shared)))
	subset := func(calls []reportTranscriptCall) []reportTranscriptCall {
		var out []reportTranscriptCall
		for _, c := range calls {
			if shared[c.File] {
				out = append(out, c)
			}
		}
		return out
	}
	reportHabitGroup(rep, "Bash in shared files", subset(bash), false)
	reportHabitGroup(rep, "Weir run in shared files", subset(runs), false)
}

func reportHabitGroup(rep *reportBuilder, label string, calls []reportTranscriptCall, showFields bool) {
	var requests int
	counts := make([]int, len(reportBashHabits))
	fields := []string{"steps", "filters", "cwd", "merge_stderr"}
	explicit := reportCounter{}
	for _, c := range calls {
		inputs := []map[string]any{c.Input}
		if steps, ok := c.Input["steps"].([]any); ok {
			for _, step := range steps {
				if item, ok := step.(map[string]any); ok {
					inputs = append(inputs, item)
				}
			}
		}
		if len(inputs) == 1 && reportString(c.Input["command"]) == "" {
			continue
		}
		requests++
		// A sequence counts once for each pattern, even if several steps match.
		for i, re := range reportBashHabitRE {
			for _, in := range inputs {
				if re.MatchString(reportString(in["command"])) {
					counts[i]++
					break
				}
			}
		}
		if showFields {
			for _, field := range fields {
				for _, in := range inputs {
					switch v := in[field].(type) {
					case bool:
						if !v {
							continue
						}
					case string:
						if v == "" {
							continue
						}
					case []any:
						if len(v) == 0 {
							continue
						}
					default:
						continue
					}
					explicit[field]++
					break
				}
			}
		}
	}
	if requests < len(calls) {
		rep.add(fmt.Sprintf("%s: excluded %d requests without commands.", label, len(calls)-requests))
	}
	if requests == 0 {
		return
	}
	var parts []string
	for i, h := range reportBashHabits {
		parts = append(parts, fmt.Sprintf("%s %s", h.name, reportPct(counts[i], requests)))
	}
	rep.add(fmt.Sprintf("%s (%d requests, %s): %s", label, requests, reportTranscriptWindow(calls), strings.Join(parts, ", ")))
	if showFields {
		for _, field := range fields {
			rep.add(fmt.Sprintf("  Explicit %s: %d (%s)", field, explicit[field], reportPct(explicit[field], requests)))
		}
	}
}
