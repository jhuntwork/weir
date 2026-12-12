package main

import (
	"strings"
	"testing"
)

// Patterns written for PCRE are a habit. The error should say what the engine
// is and what to do instead, so the next call works.
func TestAPatternRE2CannotParseSaysWhatToDoInstead(t *testing.T) {
	s := serverWith(t, "echo")
	for _, pattern := range []string{`foo(?!bar)`, `(?<=x)y`, `(a)\1`} {
		text, isErr := call(t, s, "run", map[string]any{
			"command": "echo hi", "cwd": t.TempDir(),
			"filters": []map[string]string{{"type": "grep", "expr": pattern}},
		})
		if !isErr || !strings.Contains(text, "RE2") || !strings.Contains(text, "grep_v") || !strings.Contains(text, "Nothing was run") {
			t.Errorf("filter %q: isErr=%v %q", pattern, isErr, text)
		}
	}
}

func TestLogQueryGrepGivesTheSameAdvice(t *testing.T) {
	s := serverWith(t, "seq")
	call(t, s, "run", map[string]any{"command": "seq 1 500", "cwd": t.TempDir()})
	id := onlyLog(t, s).ID
	got, isErr := call(t, s, "log_query", map[string]any{"id": id, "grep": `foo(?!bar)`})
	if !isErr || !strings.Contains(got, "RE2") {
		t.Fatalf("isErr=%v %q", isErr, got)
	}
}

// A plain syntax mistake keeps the engine's own message, with no advice that does not apply.
func TestAnOrdinaryRegexMistakeIsNotBlamedOnRE2(t *testing.T) {
	_, err := compilePattern(`(unclosed`)
	if err == nil || strings.Contains(err.Error(), "lookahead") {
		t.Fatalf("%v", err)
	}
}
