package main

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func parseTestArgs(t *testing.T, args ...string) *Config {
	t.Helper()
	args = append(args, "--log-dir", t.TempDir(), "--metrics-dir", t.TempDir())
	cfg, _, err := parseArgs(args)
	if err != nil {
		t.Fatalf("%v: %v", args, err)
	}
	cfg.Jobs.Dir = t.TempDir()
	return cfg
}

// With no allowlist, any command runs except the shells. Weir shapes habits; it
// does not decide what a project may run.
func TestWithoutAnAllowlistAnythingRunsExceptShells(t *testing.T) {
	cfg := parseTestArgs(t)
	for _, name := range []string{"make", "ls", "go", "curl", "python3", "apply.sh"} {
		if !cfg.IsAllowed(name) {
			t.Errorf("%s should run", name)
		}
	}
	for _, name := range []string{"sh", "bash", "zsh", "dash", "ash", "ksh", "mksh", "csh", "tcsh", "fish"} {
		if cfg.IsAllowed(name) {
			t.Errorf("%s is a shell and should not run", name)
		}
	}
	if !cfg.IsSubcommandAllowed("git", []string{"push"}) {
		t.Error("no allowlist means no subcommand limits")
	}
}

func TestAnExplicitAllowlistStillRestricts(t *testing.T) {
	cfg := parseTestArgs(t, "--run-allow", "make,git:status;log")
	if !cfg.IsAllowed("make") || cfg.IsAllowed("ls") {
		t.Error("only the listed commands should run")
	}
	if cfg.IsSubcommandAllowed("git", []string{"push"}) || !cfg.IsSubcommandAllowed("git", []string{"status"}) {
		t.Error("subcommand limits still apply")
	}
}

// Someone who lists a shell on purpose gets it. The default only decides what
// is allowed when nothing was said.
func TestAShellListedOnPurposeIsAllowed(t *testing.T) {
	cfg := parseTestArgs(t, "--run-allow", "sh,make")
	if !cfg.IsAllowed("sh") {
		t.Error("sh was listed explicitly")
	}
}

func TestRunDenyAddsToTheDenyList(t *testing.T) {
	cfg := parseTestArgs(t, "--run-deny", "curl,wget")
	if cfg.IsAllowed("curl") || cfg.IsAllowed("wget") || !cfg.IsAllowed("make") {
		t.Error("--run-deny should deny what it names and nothing else")
	}
	if cfg.IsAllowed("bash") {
		t.Error("the shells stay denied")
	}
	// Deny wins over allow.
	cfg = parseTestArgs(t, "--run-allow", "curl,make", "--run-deny", "curl")
	if cfg.IsAllowed("curl") || !cfg.IsAllowed("make") {
		t.Error("deny wins over allow")
	}
}

func TestADeniedShellGetsTheStructuredAlternatives(t *testing.T) {
	cfg := parseTestArgs(t)
	s := NewServer(cfg, "test", nil)
	for _, command := range []string{`bash -c "ls | head"`, "sh script.sh", "/bin/zsh -c ls"} {
		text, isErr := call(t, s, "run", map[string]any{"command": command})
		for _, want := range []string{"shell", "cwd", "filters", "stdin"} {
			if !isErr || !strings.Contains(text, want) {
				t.Errorf("%q: the refusal should mention %q: isErr=%v %q", command, want, isErr, text)
			}
		}
		if strings.Contains(text, "allowlist") || strings.Contains(text, "tell the user") {
			t.Errorf("%q: this is not an allowlist refusal: %q", command, text)
		}
	}
	if _, err := s.jobs.Start("bash -c ls", "", nil, nil, "test"); err == nil || !strings.Contains(err.Error(), "shell") {
		t.Errorf("job_start should refuse a shell the same way: %v", err)
	}
}

func TestAShellRefusalIsRecordedAsSuch(t *testing.T) {
	cfg := parseTestArgs(t)
	if got := runRejectionReason(cfg, "bash", nil); got != "shell_denied" {
		t.Errorf("reason = %q", got)
	}
	cfg = parseTestArgs(t, "--run-allow", "make")
	if got := runRejectionReason(cfg, "ls", nil); got != "command_not_allowed" {
		t.Errorf("reason = %q", got)
	}
}

func TestDescriptionSaysWhatIsAllowedInEachMode(t *testing.T) {
	open := runDescriptionOf(t, NewServer(parseTestArgs(t), "test", nil))
	if !strings.Contains(open, "Any command runs except shells") || strings.Contains(open, "Allowed commands for this session") {
		t.Errorf("open mode:\n%s", open)
	}
	restricted := runDescriptionOf(t, NewServer(parseTestArgs(t, "--run-allow", "make,go"), "test", nil))
	if !strings.Contains(restricted, "Allowed commands for this session: go, make") {
		t.Errorf("restricted mode:\n%s", restricted)
	}
}

// Without a list, an interpreter is offered only if it is installed.
func TestInterpreterIsOfferedOnlyIfInstalledWhenNothingIsListed(t *testing.T) {
	bin := t.TempDir()
	if err := os.WriteFile(filepath.Join(bin, "python3"), []byte("#!/bin/sh\n"), 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin)
	cfg := parseTestArgs(t)
	if got := scriptInterpreter(cfg); got != "python3 -" {
		t.Errorf("python3 is installed: got %q", got)
	}
	t.Setenv("PATH", t.TempDir())
	if got := scriptInterpreter(parseTestArgs(t)); got != "" {
		t.Errorf("nothing is installed: got %q", got)
	}
}

func TestStartupMessageSaysWhichModeWeirIsIn(t *testing.T) {
	if got := readyMessage(parseTestArgs(t)); !strings.Contains(got, "any command except shells") {
		t.Errorf("open: %q", got)
	}
	if got := readyMessage(parseTestArgs(t, "--run-allow", "make,go")); !strings.Contains(got, "2 commands allowlisted") {
		t.Errorf("restricted: %q", got)
	}
}

// Annotations are how a harness decides when to ask. They must be true: a tool
// that runs commands is not read-only.
func TestEveryToolCarriesHonestAnnotations(t *testing.T) {
	s := NewServer(parseTestArgs(t), "test", nil)
	raw, err := json.Marshal(s.tools)
	if err != nil {
		t.Fatal(err)
	}
	var tools []struct {
		Name        string `json:"name"`
		Annotations *struct {
			ReadOnly    *bool `json:"readOnlyHint"`
			Destructive *bool `json:"destructiveHint"`
			OpenWorld   *bool `json:"openWorldHint"`
		} `json:"annotations"`
	}
	if err := json.Unmarshal(raw, &tools); err != nil {
		t.Fatal(err)
	}
	want := map[string]struct{ readOnly, destructive, openWorld bool }{
		"run":         {false, true, true},
		"job_start":   {false, true, true},
		"find":        {true, false, false},
		"report":      {true, false, false},
		"job_get":     {true, false, false},
		"job_wait":    {true, false, false},
		"job_list":    {true, false, false},
		"job_logs":    {true, false, false},
		"log_query":   {true, false, false},
		"log_list":    {true, false, false},
		"job_cancel":  {false, true, false},
		"job_cleanup": {false, true, false},
	}
	seen := map[string]bool{}
	for _, tool := range tools {
		seen[tool.Name] = true
		w, ok := want[tool.Name]
		if !ok {
			t.Errorf("tool %s has no expected annotations in this test", tool.Name)
			continue
		}
		a := tool.Annotations
		if a == nil || a.ReadOnly == nil || a.Destructive == nil || a.OpenWorld == nil {
			t.Errorf("%s: annotations missing: %+v", tool.Name, a)
			continue
		}
		if *a.ReadOnly != w.readOnly || *a.Destructive != w.destructive || *a.OpenWorld != w.openWorld {
			t.Errorf("%s: readOnly=%v destructive=%v openWorld=%v, want %+v", tool.Name, *a.ReadOnly, *a.Destructive, *a.OpenWorld, w)
		}
	}
	for name := range want {
		if !seen[name] {
			t.Errorf("tool %s is not registered", name)
		}
	}
}
