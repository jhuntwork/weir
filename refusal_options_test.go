package main

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// suggestedCalls returns every call a refusal suggests.
func suggestedCalls(text string) []string {
	var calls []string
	for _, line := range strings.Split(text, "\n") {
		for _, tool := range []string{"run {", "job_start {"} {
			if i := strings.Index(line, tool); i >= 0 {
				calls = append(calls, line[i:])
			}
		}
	}
	return calls
}

// A call copied from a refusal runs where the request would have run.
func TestRefusalSuggestionsKeepTheRequestsCwd(t *testing.T) {
	s, _ := sequenceServer(t, nil)
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "a.go"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	for _, command := range []string{
		"git diff --quiet || git status --short", // ||
		"echo hi > out.txt",                      // a redirect
		"ls *.go",                                // a glob that matches
		"echo $(pwd)",                            // a substitution
		"seq 1 3 | awk '{}'",                     // a pipe with no filter
		"sleep 1 &",                              // background: job_start
		"touch a && echo b || echo c",            // a chain with ||
	} {
		text, isErr := call(t, s, "run", map[string]any{"command": command, "cwd": dir})
		if !isErr {
			t.Errorf("%s should be refused", command)
			continue
		}
		calls := suggestedCalls(text)
		if len(calls) == 0 {
			t.Errorf("%s: no suggested call in %s", command, text)
		}
		for _, c := range calls {
			if !strings.Contains(c, fmt.Sprintf(`"cwd":%q`, dir)) {
				t.Errorf("%s: suggested call without the request's cwd: %s", command, c)
			}
		}
	}
}

// env, filters and limits go along with the cwd, and a cd in the command is
// resolved against the request's cwd.
func TestRefusalSuggestionsKeepTheRequestsOptions(t *testing.T) {
	s, _ := sequenceServer(t, nil)
	dir := t.TempDir()
	text, _ := call(t, s, "run", map[string]any{
		"command": "git diff --quiet || git status --short", "cwd": dir, "env": map[string]string{"CI": "1"},
		"filters": []map[string]any{{"type": "tail", "expr": "5"}}, "timeout": 30, "max_lines": 20,
	})
	want := fmt.Sprintf(`run {"command":"git status --short","cwd":%q,"env":{"CI":"1"},"filters":[{"type":"tail","expr":"5"}],"timeout":30,"max_lines":20}`, dir)
	if !strings.Contains(text, want) {
		t.Fatalf("want %s in:\n%s", want, text)
	}

	text, _ = call(t, s, "run", map[string]any{"command": "cd sub && echo $(pwd)", "cwd": dir})
	if want := fmt.Sprintf(`"cwd":%q`, filepath.Join(dir, "sub")); !strings.Contains(text, want) {
		t.Fatalf("the cd should be resolved against the request's cwd, want %s in:\n%s", want, text)
	}
}

// A call without cwd runs in weir's directory, and its suggestions say nothing
// about it, as before.
func TestRefusalSuggestionsOmitWeirsOwnDirectory(t *testing.T) {
	s, _ := sequenceServer(t, nil)
	text, _ := call(t, s, "run", map[string]any{"command": "echo a || echo b"})
	if strings.Contains(text, `"cwd"`) {
		t.Fatalf("no cwd was given, so none should be suggested: %s", text)
	}
}

// stdin is not repeated, but the refusal says where it goes.
func TestRefusalSaysWhereTheStdinGoes(t *testing.T) {
	s, _ := sequenceServer(t, nil)
	text, _ := call(t, s, "run", map[string]any{"command": "python3 - || echo failed", "stdin": "print(1)", "cwd": t.TempDir()})
	if strings.Contains(text, "print(1)") || !strings.Contains(text, "leave out this call's stdin") {
		t.Fatalf("got %s", text)
	}
}

func TestJobStartRefusalKeepsItsCwd(t *testing.T) {
	s, _ := sequenceServer(t, nil)
	dir := t.TempDir()
	_, err := s.jobs.Start("echo a || echo b", dir, nil, nil, "test")
	if err == nil || !strings.Contains(err.Error(), fmt.Sprintf(`"cwd":%q`, dir)) {
		t.Fatalf("job_start's refusal should keep its cwd: %v", err)
	}
}
