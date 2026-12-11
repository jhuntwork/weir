package main

import (
	"bytes"
	"fmt"
	"io"
	"os"
	"sync"
)

const (
	stderrPrefix      = "[stderr] "
	maxPartialStderr  = 64 * 1024
	logWriteErrNotice = "[weir] log write failed: %v\n"
)

// runLog copies one command's output into the log store. Stdout is stored
// as-is. Stderr is stored as whole lines prefixed with "[stderr] ", in arrival
// order. A stdout line that is still open when stderr arrives is closed first
// so the two streams never share a line.
//
// Logging is best effort: a failed write is reported on weir's own stderr and
// never fails the command.
type runLog struct {
	mu      sync.Mutex
	w       *LogWriter
	open    bool // the last stdout byte was not a newline
	lines   int64
	partial []byte // stderr bytes waiting for a newline
	broken  bool
}

// newRunLog starts a log for a command. It returns nil if the store cannot
// create one, in which case the command runs unlogged.
func newRunLog(store *LogStore, project, command string) *runLog {
	w, err := store.Create(project, command)
	if err != nil {
		fmt.Fprintf(os.Stderr, "[weir] log not created: %v\n", err)
		return nil
	}
	return &runLog{w: w}
}

func (l *runLog) sinks() execSinks {
	return execSinks{Stdout: writerFunc(l.writeStdout), Stderr: writerFunc(l.writeStderr)}
}

type writerFunc func([]byte) (int, error)

func (f writerFunc) Write(p []byte) (int, error) { return f(p) }

var _ io.Writer = writerFunc(nil)

// write appends to the log. The caller holds l.mu.
func (l *runLog) write(p []byte) {
	if l.broken || len(p) == 0 {
		return
	}
	if _, err := l.w.Write(p); err != nil {
		l.broken = true
		fmt.Fprintf(os.Stderr, logWriteErrNotice, err)
	}
}

func (l *runLog) writeStdout(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if len(p) == 0 {
		return 0, nil
	}
	l.write(p)
	l.lines += int64(bytes.Count(p, []byte{'\n'}))
	l.open = p[len(p)-1] != '\n'
	return len(p), nil
}

func (l *runLog) writeStderr(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.partial = append(l.partial, p...)
	for {
		i := bytes.IndexByte(l.partial, '\n')
		if i < 0 {
			break
		}
		l.emitStderrLine(l.partial[:i])
		l.partial = l.partial[i+1:]
	}
	if len(l.partial) > maxPartialStderr {
		l.emitStderrLine(l.partial)
		l.partial = nil
	}
	return len(p), nil
}

// emitStderrLine writes one complete stderr line. The caller holds l.mu.
func (l *runLog) emitStderrLine(line []byte) {
	if l.open {
		l.write([]byte{'\n'})
		l.lines++
		l.open = false
	}
	l.write([]byte(stderrPrefix))
	l.write(line)
	l.write([]byte{'\n'})
	l.lines++
}

// finish closes any open line and stores the log. It returns nil metadata when
// the command produced no output.
func (l *runLog) finish(exitCode int, failed, fit bool) (*LogMeta, error) {
	l.mu.Lock()
	if len(l.partial) > 0 {
		l.emitStderrLine(l.partial)
		l.partial = nil
	}
	if l.open {
		l.write([]byte{'\n'})
		l.lines++
		l.open = false
	}
	l.w.SetLines(l.lines)
	l.mu.Unlock()
	return l.w.Commit(exitCode, failed, fit)
}
