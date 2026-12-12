package main

import (
	"strings"
	"testing"
)

// `busybox sh` is sh. Where /bin/sh is busybox it is the first way around the
// shell denial, so it is refused the same way, with the same advice.
func TestBusyboxShellIsRefusedAsAShell(t *testing.T) {
	cfg := parseTestArgs(t, "--run-deny", "rm")
	s := NewServer(cfg, "test", nil)
	for _, command := range []string{"busybox sh -c 'echo hi'", "busybox ash", "/bin/busybox bash -c x", "toybox sh -c x", "busybox /bin/sh -c x", "busybox rm -rf x"} {
		text, isErr := call(t, s, "run", map[string]any{"command": command, "cwd": t.TempDir()})
		if !isErr {
			t.Errorf("%s should be refused: %q", command, text)
			continue
		}
		if strings.Contains(command, "rm") {
			continue
		}
		if !strings.Contains(text, "is a shell") || !strings.Contains(text, "merge_stderr") {
			t.Errorf("%s should get the shell advice: %q", command, text)
		}
	}
	if _, err := s.jobs.Start("busybox sh -c 'sleep 1'", t.TempDir(), nil, nil, "test"); err == nil {
		t.Error("job_start should refuse busybox sh too")
	}
}

// Other applets are the program they name, and run as it would.
func TestBusyboxRunsOtherApplets(t *testing.T) {
	cfg := parseTestArgs(t)
	if _, _, denied := cfg.deniedApplet("busybox", []string{"echo", "hi"}); denied {
		t.Error("busybox echo should run")
	}
	if _, _, denied := cfg.deniedApplet("busybox", []string{"--list"}); denied {
		t.Error("busybox --list names no applet")
	}
	if _, _, denied := cfg.deniedApplet("env", []string{"sh"}); denied {
		t.Error("only multi-call binaries are read this way")
	}
}

// Listing a shell on purpose allows it through busybox too.
func TestBusyboxShellListedOnPurposeIsAllowed(t *testing.T) {
	cfg := parseTestArgs(t, "--run-allow", "busybox,sh")
	if _, _, denied := cfg.deniedApplet("busybox", []string{"sh"}); denied {
		t.Error("sh was listed explicitly")
	}
}
