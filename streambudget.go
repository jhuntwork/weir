package main

import (
	"context"
	"fmt"
	"io"
	"os/exec"
)

// drainCeiling is how much output weir keeps reading after the stream budget
// is hit when the output is being stored. Past it the command is stopped, so
// an endless writer cannot run forever when it has no timeout.
const drainCeiling = 1 << 30

// streamBudgetError reports that the requested filters needed more memory than
// the stream budget allows. When the output was being stored, the command was
// not stopped: it ran on, and Finished, TimedOut and Killed say how it ended.
type streamBudgetError struct {
	Budget     int
	Drained    bool // the output was stored and the command was allowed to continue
	Finished   bool // the command ran to completion
	TimedOut   bool
	Killed     bool // the command passed drainCeiling and was stopped
	ExitCode   int
	TimeoutSec int
}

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

// drainAfterBudget keeps reading a command's stdout, which feeds the log, until
// it ends, so the command can finish normally.
func drainAfterBudget(ctx context.Context, cmd *exec.Cmd, stdout io.Reader, budget, timeoutSec int) *streamBudgetError {
	e := &streamBudgetError{Budget: budget, Drained: true, TimeoutSec: timeoutSec}
	if _, err := io.CopyN(io.Discard, stdout, drainCeiling); err == nil {
		// More than the ceiling is still coming.
		_ = terminateProcessTree(cmd)
		_ = cmd.Wait()
		e.Killed, e.ExitCode = true, -1
		return e
	}
	// EOF, or the pipe closed because the command ended or was cancelled.
	waitErr := cmd.Wait()
	switch {
	case ctx.Err() == context.DeadlineExceeded:
		e.TimedOut, e.ExitCode = true, -1
	case waitErr == nil:
		e.Finished = true
	default:
		e.Finished = true
		e.ExitCode = -1
		if exitErr, ok := waitErr.(*exec.ExitError); ok {
			e.ExitCode = exitErr.ExitCode()
		}
	}
	return e
}
