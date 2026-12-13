package main

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"time"
)

// RunResult is the structured output returned to the model.
type RunResult struct {
	Stdout          string      `json:"stdout"`
	Stderr          string      `json:"stderr,omitempty"`
	ExitCode        int         `json:"exit_code"`
	Filtered        bool        `json:"filtered,omitempty"`
	Truncated       bool        `json:"truncated,omitempty"`
	StderrTruncated bool        `json:"stderr_truncated,omitempty"`
	Shaped          bool        `json:"-"` // Stdout is a head-and-tail view built from the log
	FilteredLines   int         `json:"-"` // lines the filters let through, before the view bounded them
	ViewNotes       []string    `json:"-"`
	TimedOut        bool        `json:"-"`
	ExitAllowed     bool        `json:"-"` // a non-zero exit the call's ok_exit counts as success
	Translation     string      `json:"-"` // what a shell habit in the command became
	Hint            string      `json:"-"` // what to do next, shown after the result
	Log             *RunLogInfo `json:"-"`
}

// limitedBuffer captures at most limit bytes while continuing to accept writes
// so a verbose child process cannot grow stderr in memory without bound.
type limitedBuffer struct {
	buffer    bytes.Buffer
	limit     int
	truncated bool
}

func (b *limitedBuffer) Write(p []byte) (int, error) {
	if b.limit <= 0 {
		return b.buffer.Write(p)
	}
	remaining := b.limit - b.buffer.Len()
	if remaining <= 0 {
		b.truncated = true
		return len(p), nil
	}
	if len(p) > remaining {
		_, _ = b.buffer.Write(p[:remaining])
		b.truncated = true
		return len(p), nil
	}
	_, err := b.buffer.Write(p)
	return len(p), err
}

// Execute runs a parsed command through the whitelist. It preserves the
// historic API for callers that use Config defaults directly.
func Execute(ctx context.Context, cfg *Config, p *Parsed, timeoutSec int, maxLines int, cwd string) (*RunResult, error) {
	return ExecuteWithLimits(ctx, cfg, p, timeoutSec, maxLines, cfg.Defaults.MaxOutputBytes, cfg.Defaults.MaxStreamBytes, cwd)
}

// ExecuteWithLimits runs a command and applies response limits after its filter
// pipeline. MaxStreamBytes bounds every pipeline edge so buffered filters never
// accumulate unbounded input or output in memory.
func ExecuteWithLimits(ctx context.Context, cfg *Config, p *Parsed, timeoutSec, maxLines, maxBytes, maxStreamBytes int, cwd string) (*RunResult, error) {
	return executeWithSinks(ctx, cfg, p, timeoutSec, maxLines, maxBytes, maxStreamBytes, cwd, execSinks{})
}

// execSinks receive a copy of the raw output before any filtering or limits.
// Either may be nil. Writers must not fail the command: errors are ignored.
type execSinks struct {
	Stdout io.Writer
	Stderr io.Writer
	// Durable says the output is also being stored in the log store, so the
	// command does not have to be stopped when a response budget or a filter gives
	// up. A live-tail buffer alone is not storage.
	Durable bool
}

func executeWithSinks(ctx context.Context, cfg *Config, p *Parsed, timeoutSec, maxLines, maxBytes, maxStreamBytes int, cwd string, sinks execSinks) (*RunResult, error) {
	basename := filepath.Base(p.Command)
	if applet, _, denied := cfg.deniedApplet(basename, p.Args); denied {
		return nil, fmt.Errorf("command %q is denied", applet)
	}
	if !cfg.IsAllowed(basename) {
		return nil, fmt.Errorf("command %q is not in the whitelist", basename)
	}
	if !cfg.IsSubcommandAllowed(basename, p.Args) {
		return nil, fmt.Errorf("subcommand %q is not allowed for %q (allowed: %s)",
			firstArg(p.Args), basename, strings.Join(cfg.Commands[basename].Subcommands, ", "))
	}

	binPath, err := cfg.ResolveFor(p.Command, cwd)
	if err != nil {
		return nil, err
	}

	if timeoutSec > 0 {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, time.Duration(timeoutSec)*time.Second)
		defer cancel()
	}

	cmd := exec.CommandContext(ctx, binPath, p.Args...)
	if p.Stdin != "" {
		cmd.Stdin = strings.NewReader(p.Stdin)
	}
	if cwd != "" {
		cmd.Dir = cwd
	}
	reaped := configureProcessTree(cmd)

	env := os.Environ()
	if cfgEnv := cfg.EnvFor(basename); cfgEnv != nil {
		for k, v := range cfgEnv {
			env = append(env, k+"="+v)
		}
	}
	for k, v := range p.Env {
		env = append(env, k+"="+v)
	}
	cmd.Env = env

	stderr := &limitedBuffer{limit: maxStreamBytes}

	// Weir owns the stdout pipe, so one pipe can carry both streams (`2>&1`) and a
	// background process that keeps the pipe open cannot hold the response
	// hostage after the command itself has exited.
	pr, pw, err := os.Pipe()
	if err != nil {
		return nil, fmt.Errorf("stdout pipe: %w", err)
	}
	defer pr.Close()
	cmd.Stdout = pw
	if p.MergeStderr {
		cmd.Stderr = pw // one pipe for both: the kernel keeps the order they were written
	} else {
		cmd.Stderr = stderr
		if sinks.Stderr != nil {
			cmd.Stderr = io.MultiWriter(stderr, sinks.Stderr)
		}
	}
	var stdout io.Reader = &eofOnClose{pr}
	if sinks.Stdout != nil {
		stdout = io.TeeReader(stdout, sinks.Stdout)
	}
	if err := cmd.Start(); err != nil {
		_ = pw.Close()
		return nil, fmt.Errorf("start: %w", err)
	}
	_ = pw.Close() // the child holds the write end now
	wait := sync.OnceValue(func() error {
		err := cmd.Wait()
		reaped()
		return err
	})
	go func() {
		_ = wait()
		// Anything still holding the pipe after this is not the command. Give the
		// reader a moment to take what is already buffered, then let go.
		time.Sleep(readerGraceAfterExit)
		_ = pr.Close()
	}()

	var output string
	var truncated bool
	var viewNotes []string
	shaped := false
	filteredLines := 0
	if len(p.Filters) > 0 && sinks.Durable {
		// The full output is stored, so the response is a view of the filtered
		// text: its start and its end, where the newest lines and failures are.
		// Keeping only the first lines would cut `tail 50` down to lines the
		// caller did not ask for.
		var full string
		full, _, err = ApplyFilterStreamWithLimits(stdout, p.Filters, 0, 0, maxStreamBytes)
		if err == nil {
			v := buildViewMarked(full, maxLines, maxBytes, filteredMarker)
			output, truncated, viewNotes, shaped = v.Body, v.Omitted || v.Clipped > 0, v.Notes, true
			filteredLines = countLines(full)
		}
	} else if len(p.Filters) > 0 {
		output, truncated, err = ApplyFilterStreamWithLimits(stdout, p.Filters, maxLines, maxBytes, maxStreamBytes)
	} else {
		// The stream budget protects memory. An unfiltered collector only keeps
		// what the response byte limit allows, and a log caps what goes to disk,
		// so when both exist the command does not need to be cut off.
		limit := maxStreamBytes
		if sinks.Durable && maxBytes > 0 {
			limit = 0
		}
		output, truncated, err = CollectOutput(newByteLimitReader(stdout, limit), maxLines, maxBytes)
	}
	if err != nil {
		if sinks.Durable {
			// The output is being stored, so neither a response budget nor a
			// failing filter is a reason to kill the command. Let it finish and
			// say so.
			o := drainOutput(ctx, cmd, wait, stdout, timeoutSec)
			if errors.Is(err, ErrStreamLimit) {
				return nil, &streamBudgetError{Budget: maxStreamBytes, Drained: true, drainOutcome: o}
			}
			return nil, &filterFailureError{Cause: err, drainOutcome: o}
		}
		// Without a log nothing keeps the output, so stop the child rather than
		// leaving a writer blocked on stdout while this request holds the loop.
		_ = terminateProcessTree(cmd)
		_ = wait()
		if errors.Is(err, ErrStreamLimit) {
			return nil, &streamBudgetError{Budget: maxStreamBytes}
		}
		return nil, fmt.Errorf("process output: %w", err)
	}
	// The pipeline is done. A stage that stopped early (`tail 0`, a jq program
	// that halts) can leave output unread, and a command blocked on a full pipe
	// would hang until its timeout. Read what is left.
	if _, copyErr := io.CopyN(io.Discard, stdout, drainCeiling); copyErr == nil {
		_ = terminateProcessTree(cmd)
		_ = wait()
		return nil, &streamBudgetError{Budget: maxStreamBytes, Drained: true, drainOutcome: drainOutcome{Killed: true, ExitCode: -1, TimeoutSec: timeoutSec}}
	}

	err = wait()
	exitCode := 0
	if errors.Is(err, exec.ErrWaitDelay) && cmd.ProcessState != nil {
		// The command exited, but a background process still holds its output
		// pipe. The command's own status is what matters. What the background
		// process prints later is not captured, and the response says so.
		viewNotes = append(viewNotes, "a background process still holds this command's output pipe; anything it prints later is not captured")
		if cmd.ProcessState.Success() {
			err = nil
		} else {
			exitCode, err = cmd.ProcessState.ExitCode(), nil
		}
	}
	if err != nil {
		if ctx.Err() == context.DeadlineExceeded {
			return &RunResult{
				Stdout:          output,
				Stderr:          fmt.Sprintf("command timed out after %d seconds and was stopped", timeoutSec),
				ExitCode:        -1,
				TimedOut:        true,
				Filtered:        len(p.Filters) > 0,
				Truncated:       truncated,
				StderrTruncated: stderr.truncated,
				Shaped:          shaped,
				FilteredLines:   filteredLines,
				ViewNotes:       viewNotes,
			}, nil
		}
		if exitErr, ok := err.(*exec.ExitError); ok {
			exitCode = exitErr.ExitCode()
		} else {
			return nil, fmt.Errorf("exec: %w", err)
		}
	}

	return &RunResult{
		Stdout:          output,
		Stderr:          stderr.buffer.String(),
		ExitCode:        exitCode,
		Filtered:        len(p.Filters) > 0,
		Truncated:       truncated,
		StderrTruncated: stderr.truncated,
		Shaped:          shaped,
		FilteredLines:   filteredLines,
		ViewNotes:       viewNotes,
	}, nil
}

func firstArg(args []string) string {
	if len(args) == 0 {
		return ""
	}
	return args[0]
}
