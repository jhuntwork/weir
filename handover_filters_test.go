package main

import (
	"strings"
	"testing"
	"time"
)

func handoverServer(t *testing.T) *Server {
	t.Helper()
	s, _ := sequenceServer(t, func(c *Config) { c.Defaults.SoftWait = 500 * time.Millisecond })
	return s
}

// The view shown at handover is filtered, like the result will be.
func TestHandoverShowsTheFilteredOutputSoFar(t *testing.T) {
	s := handoverServer(t)
	text, _ := call(t, s, "run", map[string]any{
		"command":      `sh -c 'for i in 1 2 3 4 5 6; do echo "trace line $i"; echo "error: bad $i" >&2; done; sleep 2'`,
		"cwd":          t.TempDir(),
		"merge_stderr": true,
		"filters":      []map[string]any{{"type": "grep", "expr": "^error: "}, {"type": "tail", "expr": "2"}},
	})
	if !strings.Contains(text, "Still running as job") {
		t.Fatalf("should be handed over: %s", text)
	}
	if strings.Contains(text, "trace line") {
		t.Fatalf("the filters were there to keep trace lines out: %s", text)
	}
	if !strings.Contains(text, "Output so far, filtered:\nerror: bad 5\nerror: bad 6\n") {
		t.Fatalf("want the filtered tail: %s", text)
	}
}

func TestHandoverSaysWhenNothingMatchesYet(t *testing.T) {
	s := handoverServer(t)
	text, _ := call(t, s, "run", map[string]any{
		"command": `sh -c 'echo noise; sleep 2'`, "cwd": t.TempDir(),
		"filters": []map[string]any{{"type": "grep", "expr": "error"}},
	})
	if strings.Contains(text, "noise") || !strings.Contains(text, "No output matching the filters yet.") {
		t.Fatalf("got %s", text)
	}
}

// A filter that needs the whole output shows nothing rather than raw lines.
func TestHandoverLeavesOutOutputAFilterCannotHandleYet(t *testing.T) {
	s := handoverServer(t)
	text, _ := call(t, s, "run", map[string]any{
		"command": `sh -c 'echo b; echo a; echo oops >&2; sleep 2'`, "cwd": t.TempDir(),
		"filters": []map[string]any{{"type": "grep", "expr": "."}, {"type": "sort", "expr": ""}},
	})
	if strings.Contains(text, "\nb\n") || strings.Contains(text, "oops") {
		t.Fatalf("no raw output should be shown: %s", text)
	}
	if !strings.Contains(text, "Output so far is not shown: the sort filter is applied when the command finishes") ||
		!strings.Contains(text, "It has written to stderr") {
		t.Fatalf("got %s", text)
	}
}

// A step of a sequence is shown through its own filters.
func TestHandoverFiltersTheSequenceStepRunning(t *testing.T) {
	s := handoverServer(t)
	text, _ := call(t, s, "run", map[string]any{"cwd": t.TempDir(), "steps": []map[string]any{
		{"command": "echo first"},
		{"command": `sh -c 'echo keep; echo drop; sleep 2'`, "filters": []map[string]any{{"type": "grep", "expr": "keep"}}},
	}})
	if !strings.Contains(text, "now on step 2") || strings.Contains(text, "\ndrop\n") || !strings.Contains(text, "Output so far, filtered:\nkeep\n") {
		t.Fatalf("got %s", text)
	}
}

// The output so far is the running step's own: earlier steps' output, which
// their own filters shaped and their logs hold, is not shown under the
// current step's filters.
func TestHandoverShowsOnlyTheRunningStepsOutput(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name    string
		filters []map[string]any
		want    string
	}{
		{"grep", []map[string]any{{"type": "grep", "expr": "keep"}}, "Output so far, filtered:\nkeep step 2\n"},
		{"head", []map[string]any{{"type": "head", "expr": "1"}}, "Output so far, filtered:\nkeep step 2\n"},
		{"none", nil, "keep step 2\n"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := handoverServer(t)
			text, _ := call(t, s, "run", map[string]any{"cwd": t.TempDir(), "steps": []map[string]any{
				{"command": `sh -c 'echo keep step 1; echo more step 1'`, "filters": []map[string]any{{"type": "grep", "expr": "nothing"}}},
				{"command": `sh -c 'echo keep step 2; sleep 2'`, "filters": tc.filters},
			}})
			if !strings.Contains(text, "now on step 2") || !strings.Contains(text, tc.want) {
				t.Fatalf("want %q in:\n%s", tc.want, text)
			}
			if strings.Contains(text, "step 1\n") {
				t.Fatalf("step 1's output should not be shown as step 2's:\n%s", text)
			}
		})
	}
}

func TestInterimOutputUsesOnlyWholeLines(t *testing.T) {
	grep := []Filter{{Type: FilterGrep, Arg: "x"}}
	if out, ok := interimOutput("ax\nbx\npartial x", false, grep, 1<<20); !ok || out != "ax\nbx" {
		t.Fatalf("got %q %v", out, ok)
	}
	// After a gap, the first line of the newest part may be a fragment.
	cut := "x1\nx2\n\n[weir: 100 bytes omitted from this log]\nagment x\nx9\n"
	if out, ok := interimOutput(cut, true, grep, 1<<20); !ok || out != "x9" {
		t.Fatalf("got %q %v", out, ok)
	}
	if _, ok := interimOutput(cut, true, []Filter{{Type: FilterHead, Arg: "1"}}, 1<<20); ok {
		t.Fatal("head cannot be shown once the start of the output is gone")
	}
	if out, ok := interimOutput("1\n2\n", false, []Filter{{Type: FilterHead, Arg: "1"}}, 1<<20); !ok || out != "1" {
		t.Fatalf("head over output that is all still held: %q %v", out, ok)
	}
}
