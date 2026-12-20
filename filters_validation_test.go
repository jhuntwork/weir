package main

import (
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"
)

func requireJQ(t *testing.T) {
	t.Helper()
	if _, err := exec.LookPath("jq"); err != nil {
		t.Skip("jq is not installed")
	}
}

func markerExists(dir string) bool {
	_, err := os.Stat(filepath.Join(dir, "marker.txt"))
	return err == nil
}

// A filter that cannot work must be refused while nothing is running, not after
// the command has started and then been killed.
func TestBadFilterIsRejectedBeforeTheCommandStarts(t *testing.T) {
	t.Parallel()
	bad := []struct {
		name   string
		filter map[string]string
	}{
		{"grep regex", map[string]string{"type": "grep", "expr": "("}},
		{"grep_v regex", map[string]string{"type": "grep_v", "expr": "[a-"}},
		{"head count", map[string]string{"type": "head", "expr": "abc"}},
		{"tail count", map[string]string{"type": "tail", "expr": "x"}},
		{"wc mode", map[string]string{"type": "wc", "expr": "bogus"}},
		{"sort option", map[string]string{"type": "sort", "expr": "bogus"}},
		{"uniq option", map[string]string{"type": "uniq", "expr": "bogus"}},
	}
	s := newLoggedServer(t, nil)
	for _, b := range bad {
		t.Run(b.name, func(t *testing.T) {
			dir := t.TempDir()
			text, isErr := call(t, s, "run", map[string]any{
				"command": `sh -c 'echo started > marker.txt; sleep 1'`,
				"cwd":     dir,
				"filters": []map[string]string{b.filter},
			})
			if !isErr || !strings.Contains(text, "filter") {
				t.Fatalf("expected a filter error, got isErr=%v %q", isErr, text)
			}
			time.Sleep(300 * time.Millisecond)
			if markerExists(dir) {
				t.Fatal("the command was started even though its filter could never work")
			}
		})
	}
}

func TestBadJQExpressionIsRejectedBeforeTheCommandStarts(t *testing.T) {
	requireJQ(t)
	s := newLoggedServer(t, nil)
	dir := t.TempDir()
	text, isErr := call(t, s, "run", map[string]any{
		"command": `sh -c 'echo started > marker.txt; echo {}'`,
		"cwd":     dir,
		"filters": []map[string]string{{"type": "jq", "expr": ".items["}},
	})
	if !isErr || !strings.Contains(text, "jq") {
		t.Fatalf("expected a jq error, got isErr=%v %q", isErr, text)
	}
	time.Sleep(300 * time.Millisecond)
	if markerExists(dir) {
		t.Fatal("the command was started with a jq expression that cannot compile")
	}
}

// A jq expression that is valid but fails on this input is not a compile error.
func TestJQExpressionThatIsValidIsAccepted(t *testing.T) {
	requireJQ(t)
	s := newLoggedServer(t, nil)
	text, isErr := call(t, s, "run", map[string]any{
		"command": `sh -c 'echo "{\"a\":{\"b\":7}}"'`,
		"filters": []map[string]string{{"type": "jq", "expr": ".a.b"}},
		"cwd":     t.TempDir(),
	})
	if isErr || !strings.HasPrefix(text, "7") {
		t.Fatalf("got isErr=%v %q", isErr, text)
	}
}

// jq_raw is jq -r: a string holding several lines comes back as those lines,
// on run and on log_query, and a bad expression is still refused up front.
func TestJQRawPrintsStringsAsText(t *testing.T) {
	requireJQ(t)
	s := serverWith(t, "printf")
	command := `printf '%s' '{"body":"line one\nline \"two\""}'`
	text, isErr := call(t, s, "run", map[string]any{
		"command": command, "cwd": t.TempDir(),
		"filters": []map[string]string{{"type": "jq_raw", "expr": ".body"}},
	})
	if isErr || !strings.HasPrefix(text, "line one\nline \"two\"") {
		t.Fatalf("got isErr=%v %q", isErr, text)
	}
	stored := serverWith(t, "printf")
	call(t, stored, "run", map[string]any{"command": command, "cwd": t.TempDir()})
	text, isErr = call(t, stored, "log_query", map[string]any{
		"id": onlyLog(t, stored).ID, "filters": []map[string]string{{"type": "jq_raw", "expr": ".body"}},
	})
	if isErr || !strings.Contains(text, "line one\nline \"two\"") {
		t.Fatalf("log_query: got isErr=%v %q", isErr, text)
	}
	text, isErr = call(t, s, "run", map[string]any{
		"command": command, "cwd": t.TempDir(),
		"filters": []map[string]string{{"type": "jq_raw", "expr": ".body["}},
	})
	if !isErr || !strings.Contains(text, "filter jq_raw") {
		t.Fatalf("a bad expression should be refused, got isErr=%v %q", isErr, text)
	}
}

// Once the output is stored, a filter that fails mid-run must not take the
// command down with it.
func TestFilterRuntimeErrorDoesNotKillALoggedCommand(t *testing.T) {
	s := newLoggedServer(t, nil)
	dir := t.TempDir()
	// A single 3 MB line is longer than the filters can read.
	text, isErr := call(t, s, "run", map[string]any{
		"command": `sh -c 'head -c 3000000 /dev/zero | tr "\0" a; echo; sleep 0.3; echo finished > marker.txt'`,
		"cwd":     dir,
		"filters": []map[string]string{{"type": "grep", "expr": "a"}},
	})
	if !isErr {
		t.Fatalf("a line the filter cannot read should be reported, got %q", text)
	}
	for _, want := range []string{"not stopped", "exit code 0"} {
		if !strings.Contains(text, want) {
			t.Errorf("error should contain %q: %s", want, text)
		}
	}
	if !markerExists(dir) {
		t.Fatal("the command was killed before it finished")
	}
	e := onlyLog(t, s)
	if e.Failed || e.ExitCode != 0 {
		t.Fatalf("the command succeeded: failed=%v exit=%d", e.Failed, e.ExitCode)
	}
	if !strings.Contains(text, e.ID) {
		t.Fatalf("the error should point at the stored output: %s", text)
	}
}

// A stage that stops reading must not leave the command blocked on a full pipe.
func TestStageThatStopsReadingDoesNotBlockTheCommand(t *testing.T) {
	cases := []struct {
		name    string
		filters []map[string]string
		jq      bool
	}{
		{"tail 0", []map[string]string{{"type": "tail", "expr": "0"}}, false},
		{"head 0", []map[string]string{{"type": "head", "expr": "0"}}, false},
		{"jq that halts", []map[string]string{{"type": "jq", "expr": "halt"}}, true},
	}
	s := newLoggedServer(t, nil)
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if c.jq {
				requireJQ(t)
			}
			start := time.Now()
			// 300,000 lines is about 2 MB, far more than a pipe buffer holds, so a
			// stage that stopped reading would leave the command blocked. A larger
			// count only makes the test slow under -race.
			text, _ := call(t, s, "run", map[string]any{
				"command": `sh -c 'seq 1 300000'`,
				"cwd":     t.TempDir(),
				"timeout": 20,
				"filters": c.filters,
			})
			if elapsed := time.Since(start); elapsed > 10*time.Second {
				t.Fatalf("the command was left blocked for %s: %q", elapsed, text)
			}
			if strings.Contains(text, "timed out") {
				t.Fatalf("the command hit its timeout instead of finishing: %q", text)
			}
		})
	}
}

func TestTailDoesNotAllocateTheRequestedCount(t *testing.T) {
	var before, after runtime.MemStats
	runtime.GC()
	runtime.ReadMemStats(&before)
	out, _, err := ApplyFilterStreamWithLimits(strings.NewReader("a\nb\n"), []Filter{{Type: FilterTail, Arg: "30000000"}}, 0, 0, 0)
	runtime.ReadMemStats(&after)
	if err != nil || out != "a\nb" {
		t.Fatalf("out=%q err=%v", out, err)
	}
	if grown := int64(after.TotalAlloc) - int64(before.TotalAlloc); grown > 64<<20 {
		t.Fatalf("tail 30000000 on two lines allocated %d MiB", grown>>20)
	}
}

func TestValidateFiltersAcceptsWorkingFilters(t *testing.T) {
	ok := []Filter{
		{Type: FilterGrep, Arg: "^a+$"},
		{Type: FilterGrepV, Arg: "x"},
		{Type: FilterHead, Arg: "5"},
		{Type: FilterTail, Arg: "5"},
		{Type: FilterSort, Arg: "numeric,reverse"},
		{Type: FilterUniq, Arg: "count"},
		{Type: FilterWC, Arg: "lines"},
	}
	if err := ValidateFilters(ok); err != nil {
		t.Fatalf("valid filters were rejected: %v", err)
	}
}
