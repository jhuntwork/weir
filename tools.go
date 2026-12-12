package main

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"
)

func (s *Server) registerTools() {
	allowed := make([]string, 0, len(s.config.Commands))
	for name := range s.config.Commands {
		allowed = append(allowed, name)
	}
	sort.Strings(allowed)

	description := `Execute a whitelisted command with optional environment variables and output filters.

The command's basename must be in the configured allowlist. Filters are applied
left-to-right on stdout, like a pipeline:
  grep   — keep lines matching a regex pattern
  grep_v — exclude lines matching a regex pattern
  jq     — parse output as JSON and apply a jq expression
  head   — keep the first n lines
  tail   — keep the last n lines
  sort   — sort lines (expr: "" for lexicographic, "reverse", "numeric", or "numeric,reverse")
  uniq   — deduplicate adjacent lines (expr: "" for plain, "count" for counts)
  wc     — count lines/words/chars (expr: "lines" (default), "words", or "chars")

Filters can be combined: jq to extract, then grep to narrow, then head to limit.

If a command you need is not in the whitelist, or a filter doesn't behave as
expected, or you find yourself working around a limitation of this tool, tell
the user. This tool is under active development and feedback about missing
commands, unhelpful error messages, or filter behaviors that don't match
expectations is valuable.

If the work requires a command that isn't whitelisted, the answer is usually
a swamp extension — not expanding the whitelist. Recurring capability belongs
in structured, validated tooling rather than raw shell access.

Allowed commands for this session: ` + strings.Join(allowed, ", ")
	if s.logs != nil {
		description += `

Every run's full stdout and stderr is stored. When output is larger than the response
budget, you get the start and the end (failures are usually at the end), the stderr lines
that fell in between, and an exact log_query call for the omitted lines. Fetch what you need
with log_query instead of rerunning the command.`
	}
	if wait := s.config.Defaults.SoftWait; wait > 0 {
		description += fmt.Sprintf(`

A command that is still running after %gs keeps running as a job. The response says so and
gives the job_wait, job_logs and job_cancel calls to follow it. It is not stopped for taking
long; only a timeout you set stops it.`, wait.Seconds())
	}

	s.register(Tool{
		Name:        "run",
		Description: description,
		InputSchema: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"command": map[string]any{
					"type":        "string",
					"description": "The command to run with its arguments. Example: 'swamp data get tracker all --json'",
				},
				"cwd": map[string]any{
					"type":        "string",
					"description": "Working directory for the command. Defaults to the directory weir was started in.",
				},
				"env": map[string]any{
					"type":                 "object",
					"description":          "Optional environment variables to set for the command.",
					"additionalProperties": map[string]any{"type": "string"},
				},
				"merge_stderr": map[string]any{
					"type":        "boolean",
					"description": "Send stderr down the same stream as stdout, in the order the command wrote them, so filters see both. This is what `2>&1` means. Default false: stderr is shown separately.",
				},
				"stdin": map[string]any{
					"type":        "string",
					"description": "Text for the command to read on standard input, for example a script for an interpreter that reads one (`python3 -`). This is what a here-document gives.",
				},
				"filters": map[string]any{
					"type":        "array",
					"description": "Optional ordered list of output filters, applied left-to-right.",
					"items": map[string]any{
						"type": "object",
						"properties": map[string]any{
							"type": map[string]any{
								"type":        "string",
								"enum":        []string{"grep", "grep_v", "jq", "head", "tail", "sort", "uniq", "wc"},
								"description": "Filter type.",
							},
							"expr": map[string]any{
								"type":        "string",
								"description": "Pattern (grep), expression (jq), or line count as string (head/tail).",
							},
						},
						"required": []string{"type", "expr"},
					},
				},
				"timeout": map[string]any{
					"type":        "number",
					"description": "Seconds before the command is stopped. Omit for no limit (weir's default). 0 also means no limit.",
				},
				"max_lines": map[string]any{
					"type":        "integer",
					"description": "Maximum output lines to return after filters. 0 for unlimited. Omit to use the configured default.",
				},
				"max_bytes": map[string]any{
					"type":        "integer",
					"description": "Maximum output bytes to return after filters. 0 for unlimited. Omit to use the configured default.",
				},
			},
			"required": []string{"command"},
		},
	}, s.handleRun)

	s.register(Tool{
		Name: "find",
		Description: `Search for files and directories matching criteria under a given path.

A safe, built-in alternative to the 'find' command. Searches a directory tree
with filters for name pattern, file type, depth, modification time, and size.
No exec, no delete, no shell evaluation — this is a pure query tool.

The path must be a specific directory (not "/" or system roots like /proc, /sys, /dev).`,
		InputSchema: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"path": map[string]any{
					"type":        "string",
					"description": "Directory to search. Required. Must not be '/' or a system root directory.",
				},
				"name": map[string]any{
					"type":        "string",
					"description": "Glob pattern matched against the file's basename. Example: '*.go', 'Makefile', '*.{ts,tsx}'.",
				},
				"type": map[string]any{
					"type":        "string",
					"enum":        []string{"f", "d", "l"},
					"description": "Filter by entry type: 'f' (file), 'd' (directory), 'l' (symlink).",
				},
				"maxdepth": map[string]any{
					"type":        "integer",
					"description": "Maximum directory depth to descend. 1 = immediate children only.",
				},
				"mtime": map[string]any{
					"type":        "string",
					"description": "Filter by modification time. '+7d' = older than 7 days, '-1h' = newer than 1 hour. Units: m(inutes), h(ours), d(ays), w(eeks).",
				},
				"size": map[string]any{
					"type":        "string",
					"description": "Filter by file size. '+1M' = larger than 1 MiB, '-10k' = smaller than 10 KiB. Units: b, k/K, M, G.",
				},
				"exclude": map[string]any{
					"type":        "array",
					"description": "Glob patterns to skip (matched against basename). Example: ['node_modules', '.*', '*.pyc'].",
					"items":       map[string]any{"type": "string"},
				},
			},
			"required": []string{"path"},
		},
	}, s.handleFind)
}

type runArgs struct {
	Command  string            `json:"command"`
	Cwd      string            `json:"cwd,omitempty"`
	Env      map[string]string `json:"env,omitempty"`
	Filters  []filterArg       `json:"filters,omitempty"`
	Timeout  *int              `json:"timeout,omitempty"`
	MaxLines *int              `json:"max_lines,omitempty"`
	MaxBytes *int              `json:"max_bytes,omitempty"`

	// MergeStderr is `2>&1`: filters see stdout and stderr as one stream.
	MergeStderr bool `json:"merge_stderr,omitempty"`
	// Stdin is text for the command to read, as a here-document would give it.
	Stdin string `json:"stdin,omitempty"`
}

type filterArg struct {
	Type string `json:"type"`
	Expr string `json:"expr"`
}

func runMetricsEvent(args runArgs, basename string, parts []string) MetricsEvent {
	event := MetricsEvent{
		Tool:              "run",
		Command:           args.Command,
		Executable:        basename,
		Arguments:         append([]string(nil), parts[1:]...),
		Cwd:               args.Cwd,
		Env:               args.Env,
		RequestedTimeout:  args.Timeout,
		RequestedMaxLines: args.MaxLines,
		RequestedMaxBytes: args.MaxBytes,
		Filters:           args.Filters,
	}
	if len(parts) > 1 && !strings.HasPrefix(parts[1], "-") {
		event.Subcommand = parts[1]
	}
	return event
}

func runRejectionReason(cfg *Config, basename string, args []string) string {
	if !cfg.IsAllowed(basename) {
		return "command_not_allowed"
	}
	if len(cfg.Commands[basename].Subcommands) == 0 {
		return ""
	}
	if len(args) == 0 {
		return "missing_subcommand"
	}
	if strings.HasPrefix(args[0], "-") {
		return "subcommand_must_be_first"
	}
	return "subcommand_not_allowed"
}

func deniedRunResult(cfg *Config, basename string, parts []string, reason string) *ToolResult {
	return errorResult(deniedMessage(cfg, basename, parts, reason))
}

func (s *Server) handleRun(ctx context.Context, params json.RawMessage) *ToolResult {
	var args runArgs
	if err := json.Unmarshal(params, &args); err != nil {
		return errorResult("parse params: " + err.Error())
	}
	if args.Command == "" {
		return errorResult("command is required")
	}

	if args.Timeout != nil && *args.Timeout < 0 {
		return errorResult("timeout must be non-negative")
	}
	if args.MaxLines != nil && *args.MaxLines < 0 {
		return errorResult("max_lines must be non-negative")
	}
	if args.MaxBytes != nil && *args.MaxBytes < 0 {
		return errorResult("max_bytes must be non-negative")
	}

	// Read the command string. Shell habits that weir can reproduce exactly become
	// options; the rest is refused before anything runs, with the call that works.
	plan, ref := planCommand(args.Command)
	if ref != nil {
		s.metrics.Record(refusedMetricsEvent(args, ref))
		return errorResult(ref.Message)
	}
	parts := plan.Argv
	if len(parts) == 0 {
		return errorResult("empty command")
	}
	if len(plan.Translated) > 0 {
		if plan.Stdin != "" && args.Stdin != "" {
			return errorResult("the command has a here-document and the call also has stdin: give the input once. Nothing was run.")
		}
		// From here the call is the structured one the command string amounted to.
		// The original text is not kept: it may carry NAME=value secrets.
		args.Command = quoteArgv(plan.Argv)
		args.Cwd = joinDir(args.Cwd, plan.Cwd)
		args.Env = mergeEnv(args.Env, plan.Env)
		args.Filters = append(append([]filterArg(nil), plan.Filters...), args.Filters...)
		args.MergeStderr = args.MergeStderr || plan.MergeStderr
		if plan.Stdin != "" {
			args.Stdin = plan.Stdin
		}
	}

	basename := filepath.Base(parts[0])

	// Validate the intentionally small direct-command surface.
	if !s.config.IsAllowed(basename) || !s.config.IsSubcommandAllowed(basename, parts[1:]) {
		event := runMetricsEvent(args, basename, parts)
		event.Allowed = false
		event.RejectionReason = runRejectionReason(s.config, basename, parts[1:])
		s.metrics.Record(event)
		return deniedRunResult(s.config, basename, parts, event.RejectionReason)
	}

	// Convert filter args to internal Filter type.
	var filters []Filter
	for _, f := range args.Filters {
		ft, err := parseFilterType(f.Type)
		if err != nil {
			event := runMetricsEvent(args, basename, parts)
			event.Allowed = true
			event.RejectionReason = "invalid_filter"
			s.metrics.Record(event)
			return errorResult(err.Error())
		}
		filters = append(filters, Filter{Type: ft, Arg: f.Expr})
	}

	// A filter that can never work is refused now, while nothing is running.
	// Discovering it after the command has started would mean killing the command.
	if err := ValidateFilters(filters); err != nil {
		event := runMetricsEvent(args, basename, parts)
		event.Allowed = true
		event.RejectionReason = "invalid_filter"
		s.metrics.Record(event)
		return errorResult(err.Error() + "\nNothing was run.")
	}

	// Build Parsed struct for Execute.
	parsed := &Parsed{
		Env:         args.Env,
		Command:     parts[0],
		Args:        parts[1:],
		Filters:     filters,
		MergeStderr: args.MergeStderr,
		Stdin:       args.Stdin,
	}

	// Determine timeout.
	timeoutSec := s.config.TimeoutFor(basename)
	if args.Timeout != nil {
		timeoutSec = *args.Timeout
	}

	// Determine final response limits after filters. When a log store can hold
	// the rest, the default budget is the small view budget. An explicit
	// per-command limit or per-request value always wins.
	maxLines := s.config.MaxOutputFor(basename)
	maxBytes := s.config.Defaults.MaxOutputBytes
	if s.logs != nil {
		if v := s.config.Defaults.ViewLines; v > 0 && s.config.Commands[basename].MaxOutputLines == 0 {
			maxLines = v
		}
		if v := s.config.Defaults.ViewBytes; v > 0 {
			maxBytes = v
		}
	}
	if args.MaxLines != nil {
		maxLines = *args.MaxLines
	}
	if args.MaxBytes != nil {
		maxBytes = *args.MaxBytes
	}

	// Register the run before its process starts, so it can be found while it is
	// running, and let the job manager own it. The command does not belong to
	// this request: if it outlives the soft wait it carries on as a job.
	handle, execCtx, err := s.jobs.beginRun(runSpec{Argv: parts, Cwd: args.Cwd, EnvNames: envNames(args.Env), TimeoutSec: timeoutSec})
	if err != nil {
		return errorResult(err.Error())
	}

	var rl *runLog
	var sinks execSinks
	if s.logs != nil {
		if rl = newRunLog(s.logs, logProject(args.Cwd), args.Command); rl != nil {
			sinks = rl.sinks()
		}
	}
	sinks = mergeSinks(sinks, handle.sinks())

	go func() {
		start := time.Now()
		result, execErr := executeWithSinks(execCtx, s.config, parsed, timeoutSec, maxLines, maxBytes, s.config.Defaults.MaxStreamBytes, args.Cwd, sinks)
		response, logInfo := s.finishRun(finishedRun{
			args: args, basename: basename, parts: parts, filters: filters, log: rl, plan: plan,
			result: result, err: execErr, duration: time.Since(start), maxLines: maxLines, maxBytes: maxBytes,
		})
		handle.finish(response, result, execErr, logInfo)
	}()
	return s.awaitRun(ctx, handle)
}

// finishedRun is everything known when a command has ended.
type finishedRun struct {
	args     runArgs
	basename string
	parts    []string
	filters  []Filter
	plan     *Plan
	log      *runLog
	result   *RunResult
	err      error
	duration time.Duration
	maxLines int
	maxBytes int
}

// finishRun turns how a command ended into the response run returns: it stores
// the log, shapes the output to the budget, and records telemetry. It runs
// whether or not anyone is still waiting for the answer.
func (s *Server) finishRun(f finishedRun) (*ToolResult, *RunLogInfo) {
	args, result, err := f.args, f.result, f.err
	durationMs := f.duration.Milliseconds()
	stderrOver := result != nil && !stderrFits(result.Stderr, f.maxLines, f.maxBytes)
	logInfo := finishRunLog(f.log, result, err, stderrOver)

	if err != nil {
		event := runMetricsEvent(args, f.basename, f.parts)
		event.Allowed = true
		event.RejectionReason = "execution_error"
		event.DurationMs = durationMs
		s.metrics.Record(event)
		return errorResult(err.Error() + logInfo.errorSuffix()), logInfo
	}
	result.Log = logInfo
	if f.plan != nil && len(f.plan.Translated) > 0 {
		result.Translation = "ran as " + f.plan.equivalentCall() + ". Pass them like that next time. The exit code is the command's own, not the last stage's."
	}
	// Output over budget is read from the stored log, so stdout and stderr share
	// one bounded view in the order they were written. Large stderr alone counts.
	if logInfo != nil && len(f.filters) == 0 && (result.Truncated || stderrOver) {
		s.shapeFromLog(result, logInfo, f.maxLines, f.maxBytes)
	}
	// Whatever was not reshaped from the log (filtered output, or no log) still
	// keeps stderr inside the budget, newest lines first to go last.
	if !stderrFits(result.Stderr, f.maxLines, f.maxBytes) {
		result.Stderr = boundStderr(result.Stderr, f.maxLines, f.maxBytes)
	}
	if result.TimedOut {
		zero := 0
		result.Hint = "The command was stopped at its timeout. To run it with no time limit and follow it, start a job, then use job_wait and job_logs:\n" +
			callText("job_start", suggestion{Command: args.Command, Cwd: args.Cwd, Env: args.Env, Timeout: &zero})
	}

	// Count output lines for metrics.
	outputLines := countLines(result.Stdout)
	exitCode := result.ExitCode

	event := runMetricsEvent(args, f.basename, f.parts)
	event.Allowed = true
	event.ExitCode = &exitCode
	if f.plan != nil {
		event.Translated = f.plan.Translated
	}
	event.DurationMs = durationMs
	event.OutputLinesPre = outputLines
	event.OutputLinesPost = outputLines // same if no filters changed line count at this level
	event.Truncated = result.Truncated
	event.StderrTruncated = result.StderrTruncated
	s.metrics.Record(event)

	reference := "run a narrower command, or lower max_lines and max_bytes"
	if logInfo != nil {
		reference = logInfo.reference()
	}
	return textResult(fitWire(formatResult(result), reference)), logInfo
}

type findArgs struct {
	Path     string   `json:"path"`
	Name     string   `json:"name,omitempty"`
	Type     string   `json:"type,omitempty"`
	MaxDepth int      `json:"maxdepth,omitempty"`
	Mtime    string   `json:"mtime,omitempty"`
	Size     string   `json:"size,omitempty"`
	Exclude  []string `json:"exclude,omitempty"`
}

func (s *Server) handleFind(ctx context.Context, params json.RawMessage) *ToolResult {
	var args findArgs
	if err := json.Unmarshal(params, &args); err != nil {
		return errorResult("parse params: " + err.Error())
	}
	if args.Path == "" {
		return errorResult("path is required")
	}

	// Validate path safety.
	if err := ValidateFindPath(args.Path, s.config.FindDenyPaths); err != nil {
		s.metrics.Record(MetricsEvent{
			Tool:    "find",
			Path:    args.Path,
			Allowed: false,
		})
		return errorResult(err.Error())
	}

	// Validate type if provided.
	if args.Type != "" && args.Type != "f" && args.Type != "d" && args.Type != "l" {
		return errorResult(fmt.Sprintf("invalid type %q: must be 'f', 'd', or 'l'", args.Type))
	}

	// Build params.
	fp := &FindParams{
		Path:     args.Path,
		Name:     args.Name,
		Type:     args.Type,
		MaxDepth: args.MaxDepth,
		Exclude:  args.Exclude,
	}

	// Parse mtime if provided.
	if args.Mtime != "" {
		mtime, err := ParseMtime(args.Mtime)
		if err != nil {
			return errorResult(err.Error())
		}
		fp.Mtime = mtime
	}

	// Parse size if provided.
	if args.Size != "" {
		size, err := ParseSize(args.Size)
		if err != nil {
			return errorResult(err.Error())
		}
		fp.Size = size
	}

	// Check path exists.
	info, err := os.Stat(args.Path)
	if err != nil {
		return errorResult(fmt.Sprintf("path %q: %v", args.Path, err))
	}
	if !info.IsDir() {
		return errorResult(fmt.Sprintf("path %q is not a directory", args.Path))
	}

	// Run find with timing and the server's bounded result collection.
	start := time.Now()
	search, err := RunFindWithLimits(ctx, fp, s.config.Defaults.MaxFindResults)
	durationMs := time.Since(start).Milliseconds()

	if err != nil {
		s.metrics.Record(MetricsEvent{
			Tool:       "find",
			Path:       args.Path,
			Allowed:    true,
			DurationMs: durationMs,
		})
		return errorResult(fmt.Sprintf("find error: %v", err))
	}

	// Record metrics.
	resultCount := len(search.Results)
	findParams := map[string]any{}
	if args.Name != "" {
		findParams["name"] = args.Name
	}
	if args.Type != "" {
		findParams["type"] = args.Type
	}
	if args.MaxDepth > 0 {
		findParams["maxdepth"] = args.MaxDepth
	}
	if args.Mtime != "" {
		findParams["mtime"] = args.Mtime
	}
	if args.Size != "" {
		findParams["size"] = args.Size
	}
	if len(args.Exclude) > 0 {
		findParams["exclude"] = args.Exclude
	}

	s.metrics.Record(MetricsEvent{
		Tool:          "find",
		Path:          args.Path,
		FindParams:    findParams,
		Allowed:       true,
		DurationMs:    durationMs,
		ResultCount:   &resultCount,
		FindTruncated: search.Truncated,
	})

	return textResult(formatFindResults(search, s.config.Defaults.MaxOutputBytes))
}

func formatFindResults(search FindSearchResult, maxBytes int) string {
	if len(search.Results) == 0 {
		return "no matches found"
	}

	var b strings.Builder
	shown := 0
	truncated := search.Truncated
	for _, result := range search.Results {
		line := result.Path + "\n"
		switch result.Type {
		case "dir":
			line = result.Path + "/\n"
		case "symlink":
			line = result.Path + "@\n"
		}
		if maxBytes > 0 && b.Len()+len(line) > maxBytes {
			truncated = true
			break
		}
		b.WriteString(line)
		shown++
	}
	if truncated {
		fmt.Fprintf(&b, "\n--- %d matches shown; results truncated\n", shown)
	} else {
		fmt.Fprintf(&b, "\n--- %d matches\n", shown)
	}
	return b.String()
}

func parseFilterType(s string) (FilterType, error) {
	switch strings.ToLower(s) {
	case "grep":
		return FilterGrep, nil
	case "grep_v":
		return FilterGrepV, nil
	case "jq":
		return FilterJQ, nil
	case "head":
		return FilterHead, nil
	case "tail":
		return FilterTail, nil
	case "sort":
		return FilterSort, nil
	case "uniq":
		return FilterUniq, nil
	case "wc":
		return FilterWC, nil
	default:
		return 0, fmt.Errorf("unknown filter type %q (allowed: grep, grep_v, jq, head, tail, sort, uniq, wc)", s)
	}
}

func formatResult(r *RunResult) string {
	var b strings.Builder

	if r.Stdout != "" {
		b.WriteString(r.Stdout)
		if !strings.HasSuffix(r.Stdout, "\n") {
			b.WriteString("\n")
		}
	}

	var meta []string
	if r.ExitCode != 0 {
		meta = append(meta, fmt.Sprintf("exit_code=%d", r.ExitCode))
	}
	if r.Truncated {
		if r.Shaped {
			meta = append(meta, "truncated=true (output exceeded the response budget; the start and end are shown)")
		} else {
			meta = append(meta, "truncated=true (final output reached max_lines or max_bytes)")
		}
	}
	meta = append(meta, r.ViewNotes...)
	if r.Translation != "" {
		meta = append(meta, "translated: "+r.Translation)
	}
	if r.Hint != "" {
		meta = append(meta, r.Hint)
	}
	if r.StderrTruncated {
		meta = append(meta, "stderr_truncated=true (stderr reached max_stream_bytes)")
	}
	if r.Stderr != "" {
		meta = append(meta, fmt.Sprintf("stderr=%s", strings.TrimSpace(r.Stderr)))
	}
	if r.Log != nil && !r.Log.Fit {
		meta = append(meta, r.Log.reference())
	}

	if len(meta) > 0 {
		b.WriteString("\n---\n")
		for _, m := range meta {
			b.WriteString(m)
			b.WriteString("\n")
		}
	}

	return b.String()
}

func countLines(s string) int {
	if s == "" {
		return 0
	}
	n := strings.Count(s, "\n")
	if !strings.HasSuffix(s, "\n") {
		n++
	}
	return n
}
