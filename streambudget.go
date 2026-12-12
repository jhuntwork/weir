package main

import (
	"context"
	"fmt"
	"io"
	"os/exec"
)

// drainCeiling is how much output weir keeps reading after a response budget or
// a filter has given up, when the output is being stored. Past it the command is
// stopped, so an endless writer cannot run forever when it has no timeout.
const drainCeiling = 1 << 30

// drainOutcome says how a command that was left to finish actually ended.
type drainOutcome struct {
	Finished   bool // the command ran to completion
	TimedOut   bool
	Killed     bool // the command passed drainCeiling and was stopped
	ExitCode   int
	TimeoutSec int
}

// outcomeError is an error that carries how the command itself ended. The
// response failed; the command may have succeeded. Callers use it to record the
// command's real outcome.
type outcomeError interface {
	error
	commandOutcome() (drainOutcome, bool)
}

// streamBudgetError reports that the requested filters needed more memory than
// the stream budget allows. When the output was being stored, the command was
// not stopped: it ran on, and the outcome says how it ended.
type streamBudgetError struct {
	Budget  int
	Drained bool // the output was stored and the command was allowed to continue
	drainOutcome
}

func (e *streamBudgetError) commandOutcome() (drainOutcome, bool) { return e.drainOutcome, e.Drained }

func (e *streamBudgetError) Error() string {
	switch {
	case !e.Drained:
		return fmt.Sprintf("command output exceeded the %d-byte stream budget; narrow the command or filter earlier", e.Budget)
	case e.TimedOut:
		return fmt.Sprintf("the output was too large for the requested filters within the %d-byte stream budget. The command was not stopped early: it timed out after %d seconds, and the output up to then is stored.", e.Budget, e.TimeoutSec)
	case e.Killed:
		return fmt.Sprintf("the output was too large for the requested filters within the %d-byte stream budget, and the command kept writing past %s, so it was stopped. The start and end of its output are stored.", e.Budget, humanBytes(drainCeiling))
	}
	return fmt.Sprintf("the output was too large for the requested filters within the %d-byte stream budget. The command was not stopped: it finished with exit code %d and its full output is stored.", e.Budget, e.ExitCode)
}

// filterFailureError reports that a filter failed while the command was running
// (a line too long to read, a jq runtime error). The output was being stored,
// so the command was left to finish.
type filterFailureError struct {
	Cause error
	drainOutcome
}

func (e *filterFailureError) commandOutcome() (drainOutcome, bool) { return e.drainOutcome, true }
func (e *filterFailureError) Unwrap() error                        { return e.Cause }

func (e *filterFailureError) Error() string {
	switch {
	case e.TimedOut:
		return fmt.Sprintf("a filter failed: %v. The command was not stopped early: it timed out after %d seconds, and the output up to then is stored.", e.Cause, e.TimeoutSec)
	case e.Killed:
		return fmt.Sprintf("a filter failed: %v. The command kept writing past %s, so it was stopped. The start and end of its output are stored.", e.Cause, humanBytes(drainCeiling))
	}
	return fmt.Sprintf("a filter failed: %v. The command was not stopped: it finished with exit code %d and its full output is stored.", e.Cause, e.ExitCode)
}

// drainOutput keeps reading a command's stdout, which feeds the log, until it
// ends, so the command can finish normally.
func drainOutput(ctx context.Context, cmd *exec.Cmd, wait func() error, stdout io.Reader, timeoutSec int) drainOutcome {
	o := drainOutcome{TimeoutSec: timeoutSec}
	if _, err := io.CopyN(io.Discard, stdout, drainCeiling); err == nil {
		// More than the ceiling is still coming.
		_ = terminateProcessTree(cmd)
		_ = wait()
		o.Killed, o.ExitCode = true, -1
		return o
	}
	// EOF, or the pipe closed because the command ended or was cancelled.
	waitErr := wait()
	switch {
	case ctx.Err() == context.DeadlineExceeded:
		o.TimedOut, o.ExitCode = true, -1
	case waitErr == nil:
		o.Finished = true
	default:
		o.Finished = true
		o.ExitCode = -1
		if exitErr, ok := waitErr.(*exec.ExitError); ok {
			o.ExitCode = exitErr.ExitCode()
		}
	}
	return o
}
