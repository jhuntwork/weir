package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func scriptDir(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	write := func(rel, body string) {
		p := filepath.Join(dir, rel)
		if err := os.MkdirAll(filepath.Dir(p), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(body), 0o700); err != nil {
			t.Fatal(err)
		}
	}
	write("tool.sh", "#!/bin/sh\necho from-tool \"$@\"\n")
	write("bin/inner.sh", "#!/bin/sh\necho from-inner\n")
	return dir
}

// `./script.sh` is how an agent runs a project's own script. The allowlist is by
// name; the file is found relative to the call's cwd.
func TestACommandWrittenWithAPathIsRunFromThatPath(t *testing.T) {
	dir := scriptDir(t)
	s := serverWith(t, "tool.sh", "inner.sh")
	for _, c := range []struct{ command, cwd, want string }{
		{"./tool.sh", dir, "from-tool"},
		{"./tool.sh a b", dir, "from-tool a b"},
		{"bin/inner.sh", dir, "from-inner"},
		{"./inner.sh", filepath.Join(dir, "bin"), "from-inner"},
		{"../tool.sh x", filepath.Join(dir, "bin"), "from-tool x"},
		{filepath.Join(dir, "tool.sh"), t.TempDir(), "from-tool"},
	} {
		text, isErr := call(t, s, "run", map[string]any{"command": c.command, "cwd": c.cwd})
		if isErr || !strings.HasPrefix(text, c.want+"\n") {
			t.Errorf("%q in %s: isErr=%v %q", c.command, c.cwd, isErr, text)
		}
	}
}

func TestAPathedCommandStillHasToBeOnTheAllowlistByName(t *testing.T) {
	dir := scriptDir(t)
	s := serverWith(t, "inner.sh") // tool.sh is not allowed
	text, isErr := call(t, s, "run", map[string]any{"command": "./tool.sh", "cwd": dir})
	if !isErr || !strings.Contains(text, "tool.sh") || strings.Contains(text, "from-tool") {
		t.Fatalf("isErr=%v %q", isErr, text)
	}
}

func TestAMissingPathedCommandNamesThePathItLookedAt(t *testing.T) {
	dir := scriptDir(t)
	s := serverWith(t, "nothing.sh")
	text, isErr := call(t, s, "run", map[string]any{"command": "./nothing.sh", "cwd": dir})
	if !isErr || !strings.Contains(text, "./nothing.sh") || strings.Contains(text, "not found in PATH") {
		t.Fatalf("the error should name the path, not PATH: isErr=%v %q", isErr, text)
	}
	if err := os.Mkdir(filepath.Join(dir, "adir.sh"), 0o700); err != nil {
		t.Fatal(err)
	}
	s = serverWith(t, "adir.sh")
	text, isErr = call(t, s, "run", map[string]any{"command": "./adir.sh", "cwd": dir})
	if !isErr || !strings.Contains(text, "directory") {
		t.Fatalf("a directory is not a command: isErr=%v %q", isErr, text)
	}
}

func TestJobStartRunsAPathedCommandToo(t *testing.T) {
	dir := scriptDir(t)
	s := serverWith(t, "tool.sh")
	j, err := s.jobs.Start("./tool.sh job", dir, nil, nil, "test")
	if err != nil {
		t.Fatal(err)
	}
	waitJob(t, s.jobs, j.ID)
	logs, _ := call(t, s, "job_logs", map[string]any{"id": j.ID})
	if !strings.Contains(logs, "from-tool job") {
		t.Fatalf("%q", logs)
	}
}

// A configured path for a command still decides which binary runs.
func TestAConfiguredPathStillWins(t *testing.T) {
	dir := scriptDir(t)
	cfg := &Config{Commands: map[string]CommandConfig{"tool.sh": {Path: filepath.Join(dir, "bin", "inner.sh")}}}
	got, err := cfg.ResolveFor("./tool.sh", dir)
	if err != nil || got != filepath.Join(dir, "bin", "inner.sh") {
		t.Fatalf("got %q, %v", got, err)
	}
}
