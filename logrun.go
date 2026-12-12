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
	maxPendingStderr  = 64 * 1024
	logWriteErrNotice = "[weir] log write failed: %v\n"
)

// runLog copies one command's output into the log store. Stdout is stored
// as-is. Stderr is stored as whole lines prefixed with "[stderr] ", in arrival
// order, except that a stderr line never lands inside a stdout line: it waits
// until the stdout line ends (or the command does). Arrival order is the order
// weir read the two pipes, which can differ slightly from the order the command
// wrote them.
//
// Logging is best effort: a failed write is reported on weir's own stderr and
// never fails the command.
type runLog struct {
	mu           sync.Mutex
	w            *LogWriter
	open         bool // the last stdout byte was not a newline
	lines        int64
	partial      []byte   // stderr bytes waiting for a newline
	pending      [][]byte // complete stderr lines waiting for the open stdout line to end
	pendingBytes int
	broken       bool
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
	return execSinks{Stdout: writerFunc(l.writeStdout), Stderr: writerFunc(l.writeStderr), Durable: true}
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
	n := len(p)
	l.lines += int64(bytes.Count(p, []byte{'\n'}))
	if cut := bytes.IndexByte(p, '\n'); cut >= 0 && len(l.pending) > 0 {
		// Stderr lines were waiting for the open stdout line to end. That line
		// ends at the first newline here. Place them right after it, then carry
		// on with the rest of the chunk.
		l.write(p[:cut+1])
		l.open = false
		l.flushPending()
		p = p[cut+1:]
	}
	if len(p) > 0 {
		l.write(p)
		l.open = p[len(p)-1] != '\n'
	}
	return n, nil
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

// emitStderrLine stores one complete stderr line. While a stdout line is open
// the stderr line waits, so a stdout line is never split by an interleaved
// stderr line. The caller holds l.mu.
func (l *runLog) emitStderrLine(line []byte) {
	if l.open {
		if l.pendingBytes+len(line) <= maxPendingStderr {
			l.pending = append(l.pending, append([]byte(nil), line...))
			l.pendingBytes += len(line)
			return
		}
		// Too much is waiting. Close the stdout line to make room.
		l.write([]byte{'\n'})
		l.lines++
		l.open = false
		l.flushPending()
	}
	l.writeStderrLine(line)
}

func (l *runLog) writeStderrLine(line []byte) {
	l.write([]byte(stderrPrefix))
	l.write(line)
	l.write([]byte{'\n'})
	l.lines++
}

func (l *runLog) flushPending() {
	for _, line := range l.pending {
		l.writeStderrLine(line)
	}
	l.pending, l.pendingBytes = nil, 0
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
	l.flushPending()
	l.w.SetLines(l.lines)
	l.mu.Unlock()
	return l.w.Commit(exitCode, failed, fit)
}
