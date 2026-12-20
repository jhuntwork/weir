package main

import (
	"bytes"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"
)

// With merge_stderr the filters see stdout and stderr as one stream, which is
// what `cmd 2>&1 | filter` means.
func TestMergeStderrFeedsTheFiltersBothStreams(t *testing.T) {
	s := newShapedServer(t)
	script := "echo a; sleep 0.1; echo b >&2; sleep 0.1; echo c"

	merged, isErr := runSh(t, s, script, map[string]any{
		"merge_stderr": true,
		"filters":      []map[string]string{{"type": "tail", "expr": "2"}},
	})
	if isErr || !strings.HasPrefix(merged, "b\nc\n") {
		t.Fatalf("with the streams merged, tail 2 is b and c: isErr=%v %q", isErr, merged)
	}
	if strings.Contains(merged, "stderr=") {
		t.Fatalf("a merged run has no separate stderr: %q", merged)
	}

	apart, _ := runSh(t, s, script, map[string]any{
		"filters": []map[string]string{{"type": "tail", "expr": "2"}},
	})
	if !strings.HasPrefix(apart, "a\nc\n") || !strings.Contains(apart, "stderr=b") {
		t.Fatalf("without merging, the filter sees stdout only: %q", apart)
	}
}

// The order must be the order the command wrote. Compare with what a real
// shell produces for `2>&1`.
func TestMergeStderrOrderMatchesTheShell(t *testing.T) {
	s := newShapedServer(t)
	script := "i=0; while [ $i -lt 300 ]; do echo out$i; echo err$i >&2; i=$((i+1)); done"
	cmd := exec.Command("/bin/sh", "-c", script)
	var want bytes.Buffer
	cmd.Stdout, cmd.Stderr = &want, &want // one writer: one pipe, as 2>&1 does
	if err := cmd.Run(); err != nil {
		t.Fatal(err)
	}
	got, isErr := runSh(t, s, script, map[string]any{"merge_stderr": true, "max_lines": 0, "max_bytes": 0})
	if isErr {
		t.Fatal(got)
	}
	if strings.TrimSpace(got) != strings.TrimSpace(want.String()) {
		t.Fatalf("merged output differs from the shell's (%d vs %d bytes)", len(got), want.Len())
	}
}

func TestMergedRunStoresOneStreamWithoutPrefixes(t *testing.T) {
	s := newShapedServer(t)
	runSh(t, s, "echo out; sleep 0.1; echo err >&2", map[string]any{"merge_stderr": true})
	e := onlyLog(t, s)
	if got := readLog(t, s.logs, e.ID); got != "out\nerr\n" {
		t.Fatalf("stored log = %q: with the streams merged there is nothing to prefix", got)
	}
}

// A daemon that keeps the shared pipe open must not hold the response hostage.
func TestMergedRunDoesNotWaitForADaemonHoldingThePipe(t *testing.T) {
	t.Parallel()
	s := newShapedServer(t)
	dir := t.TempDir()
	start := time.Now()
	text, isErr := runSh(t, s, "sleep 30 & echo $! > pid.txt; echo launched", map[string]any{"merge_stderr": true, "cwd": dir})
	elapsed := time.Since(start)
	if data, err := os.ReadFile(filepath.Join(dir, "pid.txt")); err == nil {
		if pid, err := strconv.Atoi(strings.TrimSpace(string(data))); err == nil {
			defer killPID(pid)
		}
	}
	if isErr || !strings.Contains(text, "launched") {
		t.Fatalf("isErr=%v %q", isErr, text)
	}
	if elapsed > 8*time.Second {
		t.Fatalf("the run waited %s for a background process to let go of the pipe", elapsed)
	}
}

func killPID(pid int) {
	if p, err := os.FindProcess(pid); err == nil {
		_ = p.Kill()
	}
}

func TestMergeStderrIsAnExplicitOption(t *testing.T) {
	s := newShapedServer(t)
	for _, tool := range s.tools {
		if tool.Name != "run" {
			continue
		}
		schema, _ := tool.InputSchema.(map[string]any)
		props, _ := schema["properties"].(map[string]any)
		if _, ok := props["merge_stderr"]; !ok {
			t.Fatalf("run's schema should list merge_stderr: %v", props)
		}
		return
	}
	t.Fatal("run tool not found")
}

// Without merging, a background process that keeps the pipe open must not hold
// the response after the command has exited either.
func TestRunDoesNotWaitForADaemonHoldingThePipe(t *testing.T) {
	t.Parallel()
	s := newShapedServer(t)
	dir := t.TempDir()
	start := time.Now()
	text, isErr := runSh(t, s, "sleep 30 & echo $! > pid.txt; echo launched", map[string]any{"cwd": dir})
	elapsed := time.Since(start)
	if data, err := os.ReadFile(filepath.Join(dir, "pid.txt")); err == nil {
		if pid, err := strconv.Atoi(strings.TrimSpace(string(data))); err == nil {
			defer killPID(pid)
		}
	}
	if isErr || !strings.Contains(text, "launched") {
		t.Fatalf("isErr=%v %q", isErr, text)
	}
	if elapsed > 9*time.Second {
		t.Fatalf("the run waited %s for a background process to let go of the pipe", elapsed)
	}
}

func TestStdinReachesTheCommand(t *testing.T) {
	s := newShapedServer(t)
	text, isErr := call(t, s, "run", map[string]any{
		"command": `sh -c 'while read l; do echo got:$l; done'`,
		"stdin":   "one\ntwo\n",
		"cwd":     t.TempDir(),
	})
	if isErr || !strings.HasPrefix(text, "got:one\ngot:two\n") {
		t.Fatalf("isErr=%v %q", isErr, text)
	}
}

// A command that reads stdin when none was given must see end of input, not
// wait for a terminal that is not there.
func TestACommandWithNoStdinSeesEndOfInput(t *testing.T) {
	s := newShapedServer(t)
	start := time.Now()
	text, _ := runSh(t, s, "cat; echo done-reading", nil)
	if time.Since(start) > 5*time.Second || !strings.Contains(text, "done-reading") {
		t.Fatalf("a command with no stdin hung or failed: %q", text)
	}
}

func TestDaemonHoldingThePipeIsMentionedNotTreatedAsAnError(t *testing.T) {
	t.Parallel()
	s := newShapedServer(t)
	dir := t.TempDir()
	text, isErr := runSh(t, s, "sleep 30 & echo $! > pid.txt; echo launched", map[string]any{"cwd": dir})
	if data, err := os.ReadFile(filepath.Join(dir, "pid.txt")); err == nil {
		if pid, err := strconv.Atoi(strings.TrimSpace(string(data))); err == nil {
			defer killPID(pid)
		}
	}
	if isErr || !strings.Contains(text, "a background process still holds") {
		t.Fatalf("the command succeeded; the response should only note the background process: isErr=%v %q", isErr, text)
	}
}
