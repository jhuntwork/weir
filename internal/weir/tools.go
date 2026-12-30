package weir

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"
)

func (s *Server) registerTools() {
	description := s.runDescription()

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
					"description": "Optional ordered list of output filters, applied left-to-right. They shape what the response shows; the stored log keeps the raw output.",
					"items": map[string]any{
						"type": "object",
						"properties": map[string]any{
							"type": map[string]any{
								"type":        "string",
								"enum":        []string{"grep", "grep_v", "jq", "jq_raw", "head", "tail", "sort", "uniq", "wc"},
								"description": "Filter type.",
							},
							"expr": map[string]any{
								"type":        "string",
								"description": "Pattern (grep), expression (jq, jq_raw), or line count as string (head/tail).",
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
					"description": "Maximum output bytes after filters. Omit for the default first view. Raise only when needed. 0 disables this limit.",
				},
				"ok_exit": map[string]any{
					"type":        "array",
					"items":       map[string]any{"type": "integer"},
					"description": "Non-zero exit codes that count as success, for a command whose exit status is an answer: [1] for rg or grep finding nothing, git diff --quiet finding changes, or test being false. 0 always counts. List only codes you have checked for that command. In steps, a step exiting with one of them does not stop the sequence.",
				},
				"steps": map[string]any{
					"type":        "array",
					"description": "Instead of command: commands to run in order, stopping at the first that fails, as `&&` does. Each is an ordinary run with its own stored output. The response shows the step that failed, or the last one, in full, and an earlier step's output after its filters when that is short. timeout covers the whole sequence; merge_stderr, max_lines and max_bytes apply to every step.",
					"items": map[string]any{
						"type": "object",
						"properties": map[string]any{
							"command":      map[string]any{"type": "string"},
							"cwd":          map[string]any{"type": "string", "description": "Relative to the call's cwd."},
							"env":          map[string]any{"type": "object", "additionalProperties": map[string]any{"type": "string"}},
							"stdin":        map[string]any{"type": "string"},
							"filters":      runFiltersSchema(),
							"merge_stderr": map[string]any{"type": "boolean"},
							"ok_exit":      map[string]any{"type": "array", "items": map[string]any{"type": "integer"}, "description": "As ok_exit on a single run: exit codes besides 0 that do not stop the sequence."},
						},
						"required": []string{"command"},
					},
				},
			},
		},
	}, s.handleRun)

	s.register(Tool{
		Name: "find",
		Description: `Search for files and directories matching criteria under a given path.

A safe, built-in alternative to the 'find' command. Searches a directory tree
with filters for name pattern, file type, depth, modification time, and size.
No exec, no delete, no shell evaluation — this is a pure query tool.
Unknown parameters are rejected before the search starts, with a suggestion when
one is close to a declared parameter.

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
	// OkExit lists non-zero exit codes that count as success: the answer a
	// command gives, such as rg's 1 for no match, rather than a failure.
	OkExit []int `json:"ok_exit,omitempty"`

	// Steps run one after another, stopping at the first that fails, as `&&`
	// does. Each takes command, cwd, env, stdin and filters. With steps there
	// is no command.
	Steps []stepArgs `json:"steps,omitempty"`

	// CwdRequested is the cwd the call sent, kept for records once Cwd has been
	// resolved. The fields after it are weir's own and never read from a request.
	CwdRequested string   `json:"-"`
	SequenceID   string   `json:"-"` // the sequence this run is a step of
	Step         int      `json:"-"` // its place in the sequence, from 1
	Translated   []string `json:"-"` // habits translated before the step was formed
}

// stepArgs is one step of a sequence.
type stepArgs struct {
	Command string            `json:"command"`
	Cwd     string            `json:"cwd,omitempty"`
	Env     map[string]string `json:"env,omitempty"`
	Stdin   string            `json:"stdin,omitempty"`
	Filters []filterArg       `json:"filters,omitempty"`
	// MergeStderr is shown after the other options, so a step reads naturally.
	MergeStderr bool  `json:"merge_stderr,omitempty"`
	OkExit      []int `json:"ok_exit,omitempty"`
}

type filterArg struct {
	Type string `json:"type"`
	Expr string `json:"expr"`
}

// stdinDigest identifies a run's stdin in its record without keeping it:
// stdin can be large or hold secrets. Two runs of `python3 -` with the same
// script have the same digest, and with different scripts different ones, so
// a rerun can be told from a new program with the same command text.
func stdinDigest(stdin string) (string, int) {
	if stdin == "" {
		return "", 0
	}
	sum := sha256.Sum256([]byte(stdin))
	return hex.EncodeToString(sum[:8]), len(stdin)
}

func runMetricsEvent(args runArgs, basename string, parts []string) MetricsEvent {
	event := MetricsEvent{
		Tool:              "run",
		Command:           args.Command,
		Executable:        basename,
		Arguments:         append([]string(nil), parts[1:]...),
		Cwd:               args.Cwd,
		CwdRequested:      args.CwdRequested,
		Env:               args.Env,
		RequestedTimeout:  args.Timeout,
		RequestedMaxLines: args.MaxLines,
		RequestedMaxBytes: args.MaxBytes,
		Filters:           args.Filters,
		OkExit:            args.OkExit,
		SequenceID:        args.SequenceID,
		Step:              args.Step,
	}
	event.StdinSHA256, event.StdinBytes = stdinDigest(args.Stdin)
	if len(parts) > 1 && !strings.HasPrefix(parts[1], "-") {
		event.Subcommand = parts[1]
	}
	return event
}

func runRejectionReason(cfg *Config, basename string, args []string) string {
	if cfg.Deny[basename] {
		if shellNames[basename] {
			return "shell_denied"
		}
		return "command_denied"
	}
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
	if args.Command == "" && len(args.Steps) == 0 {
		return errorResult("command is required")
	}
	if args.Command != "" && len(args.Steps) > 0 {
		return errorResult("give either command or steps, not both. Nothing was run.")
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
	if err := checkOkExit(args.OkExit); err != nil {
		return errorResult(err.Error())
	}
	// From here cwd is where the command runs, absolute, so records and the
	// duplicate-run check name the real directory even when the call left it out.
	args.CwdRequested = args.Cwd
	args.Cwd = resolveCwd(args.Cwd)

	if len(args.Steps) > 0 {
		return s.handleSteps(ctx, args)
	}
	if chain, ok := andChain(args.Command); ok {
		return s.handleChain(ctx, args, chain)
	}

	p, fail := s.prepareRun(args)
	if fail != nil {
		return fail
	}

	// Register the run before its process starts, so it can be found while it is
	// running, and let the job manager own it. The command does not belong to
	// this request: if it outlives the soft wait it carries on as a job.
	handle, execCtx, err := s.jobs.beginRun(runSpec{Argv: p.parts, Cwd: p.args.Cwd, EnvNames: envNames(p.args.Env), TimeoutSec: p.timeoutSec, Filters: p.filters})
	if err != nil {
		return errorResult(err.Error())
	}
	go func() {
		o := s.execPrepared(execCtx, p, handle, false)
		handle.finish(o.response, o.result, o.err, o.logInfo)
	}()
	return s.awaitRun(ctx, handle)
}

// refusalBase is what a call suggested in a refusal keeps from the request:
// where it runs and the options it was sent with. The directory is the one the
// request runs in, left out when it is weir's own.
func refusalBase(args runArgs) suggestion {
	return suggestion{
		Cwd: shownCwd(args.Cwd), Env: args.Env, Filters: args.Filters, MergeStderr: args.MergeStderr,
		Timeout: args.Timeout, MaxLines: args.MaxLines, MaxBytes: args.MaxBytes, OkExit: args.OkExit,
	}
}

// stdinNote says what became of the request's stdin, which the suggested calls
// leave out rather than repeat.
func stdinNote(args runArgs) string {
	if args.Stdin == "" {
		return ""
	}
	return "\nThe calls above leave out this call's stdin: send it with the call that reads it."
}

// preparedRun is a run that has passed every check and is ready to start.
type preparedRun struct {
	args       runArgs
	plan       *Plan
	parts      []string
	basename   string
	parsed     *Parsed
	filters    []Filter
	timeoutSec int
	maxLines   int
	maxBytes   int
}

// prepareRun reads a run's command and checks everything that can be checked
// before it starts: shell syntax, globs, the allowlist and the filters. A run
// that fails a check is recorded in telemetry, and the answer says why and what
// to call instead. args.Cwd must already be resolved.
func (s *Server) prepareRun(args runArgs) (*preparedRun, *ToolResult) {
	// Read the command string. Shell habits that weir can reproduce exactly become
	// options; the rest is refused before anything runs, with the call that works.
	base := refusalBase(args)
	plan, ref := planCommandWith(args.Command, base)
	if ref != nil {
		s.metrics.Record(refusedMetricsEvent(args, ref))
		return nil, errorResult(ref.Message + s.scriptHint(ref, base.Cwd) + stdinNote(args))
	}
	if ref := globRefusal(args.Command, joinDir(args.Cwd, plan.Cwd), base); ref != nil {
		s.metrics.Record(refusedMetricsEvent(args, ref))
		return nil, errorResult(ref.Message + stdinNote(args))
	}
	parts := plan.Argv
	if len(parts) == 0 {
		return nil, errorResult("empty command")
	}
	if len(plan.Translated) > 0 {
		if plan.Stdin != "" && args.Stdin != "" {
			return nil, errorResult("the command has a here-document and the call also has stdin: give the input once. Nothing was run.")
		}
		// From here the call is the structured one the command string amounted to.
		// The original text is not kept: it may carry NAME=value secrets.
		args.Command = quoteArgv(plan.Argv)
		args.Cwd = resolveCwd(joinDir(args.Cwd, plan.Cwd))
		args.Env = mergeEnv(args.Env, plan.Env)
		args.Filters = append(append([]filterArg(nil), plan.Filters...), args.Filters...)
		args.MergeStderr = args.MergeStderr || plan.MergeStderr
		if plan.Stdin != "" {
			args.Stdin = plan.Stdin
		}
	}

	basename := filepath.Base(parts[0])
	if applet, argv, denied := s.config.deniedApplet(basename, parts[1:]); denied {
		basename, parts = applet, argv // judged, and refused, as the program it runs
	}

	// Validate the intentionally small direct-command surface.
	if !s.config.IsAllowed(basename) || !s.config.IsSubcommandAllowed(basename, parts[1:]) {
		event := runMetricsEvent(args, basename, parts)
		event.Allowed = false
		event.RejectionReason = runRejectionReason(s.config, basename, parts[1:])
		s.metrics.Record(event)
		return nil, deniedRunResult(s.config, basename, parts, event.RejectionReason)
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
			return nil, errorResult(err.Error())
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
		return nil, errorResult(err.Error() + "\nNothing was run.")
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
	return &preparedRun{
		args: args, plan: plan, parts: parts, basename: basename, parsed: parsed, filters: filters,
		timeoutSec: timeoutSec, maxLines: maxLines, maxBytes: maxBytes,
	}, nil
}

// runOutcome is how one prepared run ended.
type runOutcome struct {
	p        *preparedRun
	result   *RunResult
	err      error
	response *ToolResult
	logInfo  *RunLogInfo
}

// failed reports whether the run ended in a way that stops a sequence.
func (o runOutcome) failed() bool {
	return o.err != nil || o.result == nil || o.result.TimedOut || (o.result.ExitCode != 0 && !o.result.ExitAllowed)
}

// checkOkExit refuses exit codes a process cannot exit with.
func checkOkExit(codes []int) error {
	for _, c := range codes {
		if c < 0 || c > 255 {
			return fmt.Errorf("ok_exit lists %d, and an exit status is from 0 to 255. Nothing was run.", c)
		}
	}
	return nil
}

// exitAllowed reports whether a command that ran to the end exited with a
// status the call counts as success.
func exitAllowed(result *RunResult, ok []int) bool {
	if result == nil || result.TimedOut || result.ExitCode == 0 {
		return false
	}
	for _, c := range ok {
		if c == result.ExitCode {
			return true
		}
	}
	return false
}

// execPrepared runs a prepared command to the end under ctx, stores its log,
// records it and builds its response. Its output also feeds the handle's live
// tail.
func (s *Server) execPrepared(ctx context.Context, p *preparedRun, handle *runHandle, inSequence bool) runOutcome {
	var rl *runLog
	var sinks execSinks
	if s.logs != nil {
		if rl = newRunLog(s.logs, logProject(p.args.Cwd), p.args.Command); rl != nil {
			sinks = rl.sinks()
		}
	}
	sinks = mergeSinks(sinks, handle.sinks())
	start := time.Now()
	result, execErr := executeWithSinks(ctx, s.config, p.parsed, p.timeoutSec, p.maxLines, p.maxBytes, s.config.Defaults.MaxStreamBytes, p.args.Cwd, sinks)
	response, logInfo := s.finishRun(finishedRun{
		args: p.args, basename: p.basename, parts: p.parts, filters: p.filters, log: rl, plan: p.plan,
		result: result, err: execErr, duration: time.Since(start), maxLines: p.maxLines, maxBytes: p.maxBytes,
		inSequence: inSequence, jobID: handle.r.job.ID,
	})
	return runOutcome{p: p, result: result, err: execErr, response: response, logInfo: logInfo}
}

// finishedRun is everything known when a command has ended.
type finishedRun struct {
	jobID    string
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
	// inSequence is a step of a sequence: the sequence reports the translation
	// once for all its steps, so the step does not.
	inSequence bool
}

// finishRun turns how a command ended into the response run returns: it stores
// the log, shapes the output to the budget, and records telemetry. It runs
// whether or not anyone is still waiting for the answer.
func (s *Server) finishRun(f finishedRun) (*ToolResult, *RunLogInfo) {
	args, result, err := f.args, f.result, f.err
	durationMs := f.duration.Milliseconds()
	stderrOver := result != nil && !stderrFits(result.Stderr, f.maxLines, f.maxBytes)
	if err == nil && exitAllowed(result, args.OkExit) {
		// Set before the log is stored, so the log is kept as a success's.
		result.ExitAllowed = true
	}
	logInfo := finishRunLog(f.log, result, err, stderrOver)

	event := runMetricsEvent(args, f.basename, f.parts)
	event.JobID = f.jobID
	if logInfo != nil {
		event.LogID = logInfo.ID
	}
	event.Allowed = true
	event.DurationMs = durationMs
	if err != nil {
		event.RejectionReason = "execution_error"
		s.metrics.Record(event)
		return errorResult(err.Error() + logInfo.errorSuffix()), logInfo
	}
	result.Log = logInfo
	if f.plan != nil && len(f.plan.Translated) > 0 && !f.inSequence {
		result.Translation = "ran as " + f.plan.equivalentCall() + ". Pass them like that next time."
		if len(f.plan.Filters) > 0 {
			result.Translation += " The exit code is the command's own, not the last stage's."
		}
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
			callText("job_start", suggestion{Command: args.Command, Cwd: shownCwd(args.Cwd), Env: args.Env, Timeout: &zero})
	}

	exitCode := result.ExitCode

	event.ExitCode = &exitCode
	if f.plan != nil {
		event.Translated = f.plan.Translated
	}
	event.Translated = append(append([]string(nil), args.Translated...), event.Translated...)
	recordOutputSizes(&event, result, logInfo, len(f.filters) > 0)
	event.Truncated = result.Truncated
	event.StderrTruncated = result.StderrTruncated
	s.metrics.Record(event)

	reference := "run a narrower command, or lower max_lines and max_bytes"
	if logInfo != nil {
		reference = logInfo.reference()
	}
	return textResult(fitWire(formatResult(result), reference)), logInfo
}

// recordOutputSizes puts in a run's record how much the command printed (pre)
// and how much of it the response shows (post), in lines and bytes, so the
// records show how much output weir kept out of the caller's context. The
// stored log holds everything the command printed, stdout and stderr. Without
// a log, what it printed is known only when the response holds all of it;
// otherwise pre is left out.
func recordOutputSizes(event *MetricsEvent, result *RunResult, logInfo *RunLogInfo, filtered bool) {
	event.OutputLinesPost = countLines(result.Stdout) + countLines(result.Stderr)
	event.OutputBytesPost = len(result.Stdout) + len(result.Stderr)
	switch {
	case logInfo != nil:
		event.OutputLinesPre = int(logInfo.Lines)
		event.OutputBytesPre = int(logInfo.RawBytes)
	case !filtered && !result.Truncated && !result.StderrTruncated:
		event.OutputLinesPre = event.OutputLinesPost
		event.OutputBytesPre = event.OutputBytesPost
	default:
		return
	}
	event.EmptyOutput = event.OutputBytesPre == 0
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

	return textResult(s.findResponse(args, search))
}

// findResponse is find's answer. A list that fits the view budget is returned
// whole. A longer one is stored like a run's output and shown as a bounded
// view of its start and end, with the log_query call for the rest, so a
// search that matches thousands of files costs no more than a run.
func (s *Server) findResponse(args findArgs, search FindSearchResult) string {
	lines := findLines(search)
	viewLines, viewBytes := s.config.Defaults.ViewLines, s.config.Defaults.ViewBytes
	if viewLines <= 0 {
		viewLines = s.config.Defaults.MaxOutputLines
	}
	if viewBytes <= 0 {
		viewBytes = s.config.Defaults.MaxOutputBytes
	}
	full := strings.Join(lines, "\n") + "\n"
	fits := (viewLines <= 0 || len(lines) <= viewLines) && (viewBytes <= 0 || len(full) <= viewBytes)
	if s.logs == nil || len(lines) == 0 || fits {
		return formatFindResults(search, s.config.Defaults.MaxOutputBytes)
	}
	rl := newRunLog(s.logs, logProject(args.Path), findCommandText(args))
	if rl == nil {
		return formatFindResults(search, s.config.Defaults.MaxOutputBytes)
	}
	_, _ = rl.writeStdout([]byte(full))
	meta, err := rl.finish(0, false, false)
	if err != nil || meta == nil {
		return formatFindResults(search, s.config.Defaults.MaxOutputBytes)
	}
	info := &RunLogInfo{ID: meta.ID, Lines: meta.Lines, RawBytes: meta.RawBytes, OmittedBytes: meta.OmittedBytes}
	var b strings.Builder
	b.WriteString(buildView(full, viewLines, viewBytes, meta.ID).Body)
	fmt.Fprintf(&b, "\n--- %d matches", len(lines))
	if search.Truncated {
		fmt.Fprintf(&b, "; the search stopped there, at its limit of %d results. Narrow it with name, type or maxdepth", len(lines))
	}
	fmt.Fprintf(&b, "\n%s\n", info.reference())
	return b.String()
}

// findLines is a find result as text, one path a line, with "/" after a
// directory and "@" after a symlink.
func findLines(search FindSearchResult) []string {
	lines := make([]string, 0, len(search.Results))
	for _, r := range search.Results {
		switch r.Type {
		case "dir":
			lines = append(lines, r.Path+"/")
		case "symlink":
			lines = append(lines, r.Path+"@")
		default:
			lines = append(lines, r.Path)
		}
	}
	return lines
}

// findCommandText names a find call in the log store, as its arguments.
func findCommandText(args findArgs) string {
	data, err := json.Marshal(args)
	if err != nil {
		return "find " + args.Path
	}
	return "find " + string(data)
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
	case "jq_raw":
		return FilterJQRaw, nil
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
		return 0, fmt.Errorf("unknown filter type %q (allowed: grep, grep_v, jq, jq_raw, head, tail, sort, uniq, wc)", s)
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
		if r.ExitAllowed {
			meta = append(meta, fmt.Sprintf("exit_code=%d (allowed by ok_exit)", r.ExitCode))
		} else {
			meta = append(meta, fmt.Sprintf("exit_code=%d", r.ExitCode))
		}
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
