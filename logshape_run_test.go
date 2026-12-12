package main

import (
	"strconv"
	"strings"
	"testing"
)

func newShapedServer(t *testing.T) *Server {
	t.Helper()
	return newLoggedServer(t, func(c *Config) {
		c.Defaults.ViewLines = 40
		c.Defaults.ViewBytes = 4096
	})
}

func TestRunShowsStartAndEndWhenOverBudget(t *testing.T) {
	s := newShapedServer(t)
	text, _ := runSh(t, s, "seq 1 3000; echo failed-here >&2; exit 2", nil)
	id := onlyLog(t, s).ID
	// stdout and stderr come through separate pipes, so the stderr line can be
	// read before the stdout around it. Look at the start of stdout alone.
	var stdout []string
	for _, line := range strings.Split(text, "\n") {
		if !strings.HasPrefix(line, stderrPrefix) {
			stdout = append(stdout, line)
		}
	}
	if !strings.HasPrefix(strings.Join(stdout, "\n"), "1\n2\n") {
		t.Fatalf("the start should be shown: %.80q", text)
	}
	// Shown at the end, or listed as stderr in the omitted lines when it was read
	// in the middle of stdout; either way it must be visible.
	if !strings.Contains(text, "[stderr] failed-here") && !strings.Contains(text, ": failed-here") {
		t.Fatalf("the failure must be visible: %q", text)
	}
	if !strings.Contains(text, `[... `) || !strings.Contains(text, `log_query {"id":"`+id+`","lines":"`) {
		t.Fatalf("an omission marker with an exact log_query call is missing: %q", text)
	}
	if !strings.Contains(text, "exit_code=2") {
		t.Fatalf("exit code missing: %q", text)
	}
	if len(text) > 2500 {
		t.Fatalf("response is %d bytes for a 40 line budget", len(text))
	}
}

func TestRunDoesNotRepeatStderrThatIsAlreadyInTheView(t *testing.T) {
	s := newShapedServer(t)
	text, _ := runSh(t, s, "seq 1 3000; echo failed-here >&2; exit 2", nil)
	if n := strings.Count(text, "failed-here"); n != 1 {
		t.Fatalf("stderr appears %d times, want once: %q", n, text)
	}
}

func TestRunReportsStderrThatFellInTheOmittedMiddle(t *testing.T) {
	s := newShapedServer(t)
	text, _ := runSh(t, s, "seq 1 100; sleep 0.3; echo mid-failure >&2; sleep 0.3; seq 101 3000", nil)
	if !strings.Contains(text, "stderr inside the omitted lines") || !strings.Contains(text, "mid-failure") {
		t.Fatalf("stderr hidden in the middle must be reported: %q", text)
	}
}

func TestRunPointsFollowUpAtTheOmittedRange(t *testing.T) {
	s := newShapedServer(t)
	text, _ := runSh(t, s, "seq 1 300", nil)
	id := onlyLog(t, s).ID
	if !strings.Contains(text, `log_query {"id":"`+id+`","lines":"`) {
		t.Fatalf("marker missing: %q", text)
	}
	// Following the marker's range returns exactly the omitted lines.
	start := strings.Index(text, `"lines":"`) + len(`"lines":"`)
	rng := text[start : strings.Index(text[start:], `"`)+start]
	page, isErr := call(t, s, "log_query", map[string]any{"id": id, "lines": rng, "max_lines": 0, "max_bytes": 0})
	if isErr {
		t.Fatal(page)
	}
	// The range starts on the line after the last one the head showed.
	beforeMarker, _, _ := strings.Cut(text, "[... ")
	headLines := strings.Split(strings.TrimSpace(beforeMarker), "\n")
	lastShown, err := strconv.Atoi(headLines[len(headLines)-1])
	if err != nil {
		t.Fatalf("the head should end on a numbered line: %q", beforeMarker)
	}
	want := strconv.Itoa(lastShown+1) + "\n" + strconv.Itoa(lastShown+2) + "\n"
	if !strings.HasPrefix(page, want) {
		t.Fatalf("range %q should start where the head ended (line %d): %.60q", rng, lastShown+1, page)
	}
}

func TestRunExplicitMaxLinesChoosesTheBudget(t *testing.T) {
	s := newShapedServer(t)
	text, _ := runSh(t, s, "seq 1 150", map[string]any{"max_lines": 500})
	if strings.Contains(text, "[... ") || strings.Contains(text, "log_query") {
		t.Fatalf("150 lines fit a 500 line budget and should be returned whole: %.120q", text)
	}
	text, _ = runSh(t, s, "seq 1 150", map[string]any{"max_lines": 60})
	if !strings.Contains(text, "[... ") || !strings.HasSuffix(strings.SplitN(text, "\n\n---", 2)[0], "150") {
		t.Fatalf("a 60 line budget should show head and tail: %q", text)
	}
}

func TestRunFilteredOutputIsStillShapedAndPointsAtTheFullOutput(t *testing.T) {
	s := newShapedServer(t)
	text, _ := runSh(t, s, "seq 1 3000", map[string]any{"filters": []map[string]string{{"type": "grep", "expr": "^1"}}})
	if !strings.Contains(text, "omitted from the filtered output") {
		t.Fatalf("the filtered output is over budget, so the omission should be stated: %.300q", text)
	}
	if !strings.Contains(text, "full_output=log_query") {
		t.Fatalf("a filtered response should still point at the full output: %q", text)
	}
}

func TestRunWithoutAStoreKeepsTheOldBudget(t *testing.T) {
	cfg := &Config{
		Commands: map[string]CommandConfig{"sh": {}},
		Defaults: DefaultConfig{Timeout: 10, MaxOutputLines: 1000, MaxOutputBytes: 1 << 20, MaxStreamBytes: 1 << 20, ViewLines: 40, ViewBytes: 4096},
		Jobs:     JobConfig{Dir: t.TempDir(), MaxConcurrent: 1, LogBytes: 1024},
	}
	s := NewServer(cfg, "test", nil)
	text, _ := call(t, s, "run", map[string]any{"command": `sh -c "seq 1 100"`, "cwd": t.TempDir()})
	if !strings.Contains(text, "\n100\n") || strings.Contains(text, "[... ") {
		t.Fatalf("without a log the whole 100 lines must be returned: %.100q", text)
	}
}

func TestRunShapingDoesNotCountAsReadingTheLog(t *testing.T) {
	s := newShapedServer(t)
	runSh(t, s, "seq 1 3000", nil)
	e := onlyLog(t, s)
	m, err := s.logs.Get(e.ID)
	if err != nil {
		t.Fatal(err)
	}
	if m.LastAccess.After(m.CreatedAt) {
		t.Fatal("building a response must not mark the log as read")
	}
}

func TestRunReturnsEverythingWhenFoldingMakesItFit(t *testing.T) {
	s := newShapedServer(t)
	text, _ := runSh(t, s, "i=0; while [ $i -lt 500 ]; do echo retrying; i=$((i+1)); done; echo ok", nil)
	if !strings.Contains(text, "retrying  [x500]\nok\n") {
		t.Fatalf("repeats should fold into one line: %q", text)
	}
	if strings.Contains(text, "truncated=true") || strings.Contains(text, "[... ") {
		t.Fatalf("nothing is missing, so the response must not claim it is: %q", text)
	}
}

func TestRunStripsTerminalControlCodesInTheView(t *testing.T) {
	s := newShapedServer(t)
	text, _ := runSh(t, s, `i=0; while [ $i -lt 100 ]; do printf '\033[32mline %d\033[0m\n' $i; i=$((i+1)); done`, nil)
	if strings.Contains(text, "\x1b") {
		t.Fatalf("escape codes should be removed from the view: %.120q", text)
	}
}
