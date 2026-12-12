package main

import (
	"bytes"
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"
)

func denialFor(t *testing.T, commands map[string]CommandConfig, command string) string {
	t.Helper()
	cfg := &Config{
		Commands: commands,
		Defaults: DefaultConfig{Timeout: 10, MaxOutputLines: 100, MaxOutputBytes: 1 << 20, MaxStreamBytes: 1 << 20},
		Jobs:     JobConfig{Dir: t.TempDir(), MaxConcurrent: 1, LogBytes: 1024},
	}
	s := NewServer(cfg, "test", nil)
	text, isErr := call(t, s, "run", map[string]any{"command": command})
	if !isErr {
		t.Fatalf("%q should have been denied, got %q", command, text)
	}
	return text
}

// Advising a tool that is not there sends the agent into a second denial.
func TestDenialMentionsSwampOnlyWhenSwampCanBeUsed(t *testing.T) {
	without := denialFor(t, map[string]CommandConfig{"git": {Subcommands: []string{"status", "log"}}, "rg": {}}, "git commit -m x")
	if strings.Contains(strings.ToLower(without), "swamp") {
		t.Errorf("swamp is not allowed, so the denial must not recommend it:\n%s", without)
	}
	for _, want := range []string{"Allowed here", "git (status, log)", "rg", "not available"} {
		if !strings.Contains(without, want) {
			t.Errorf("denial should say what is available (%q):\n%s", want, without)
		}
	}

	with := denialFor(t, map[string]CommandConfig{"git": {Subcommands: []string{"status"}}, "swamp": {}}, "git commit -m x")
	for _, want := range []string{`swamp extension search "git"`, "swamp extension info", `swamp model type search "git"`} {
		if !strings.Contains(with, want) {
			t.Errorf("swamp is allowed, so the handoff should be shown (%q):\n%s", want, with)
		}
	}
}

// swamp:model allows `swamp model ...` but not `swamp extension search`.
func TestDenialOnlySuggestsSwampSubcommandsThatCanRun(t *testing.T) {
	text := denialFor(t, map[string]CommandConfig{"swamp": {Subcommands: []string{"model"}}}, "terraform apply")
	if strings.Contains(text, "swamp extension") {
		t.Errorf("`swamp extension` is not an allowed subcommand, so it must not be suggested:\n%s", text)
	}
	if !strings.Contains(text, "swamp model type search") {
		t.Errorf("`swamp model` is allowed and should be suggested:\n%s", text)
	}

	none := denialFor(t, map[string]CommandConfig{"swamp": {Subcommands: []string{"data"}}}, "terraform apply")
	if strings.Contains(none, "swamp extension") || strings.Contains(none, "swamp model") {
		t.Errorf("no suggested swamp subcommand is allowed:\n%s", none)
	}
}

func TestDenialSuggestsTheRightSubstituteForCommonHabits(t *testing.T) {
	cmds := map[string]CommandConfig{"rg": {}, "git": {Subcommands: []string{"status"}}}
	cases := []struct {
		command string
		wants   []string
	}{
		{"ls -la", []string{"find"}},
		{"cat main.go", []string{"file-reading tool", "rg"}},
		{"grep -r foo .", []string{"rg", `"type":"grep"`}},
		{"head -n 5 file", []string{"filters"}},
		{"sleep 30", []string{"job_wait"}},
		{"bash -c 'ls'", []string{"no shell", "filters"}},
	}
	for _, c := range cases {
		t.Run(c.command, func(t *testing.T) {
			text := denialFor(t, cmds, c.command)
			for _, want := range c.wants {
				if !strings.Contains(text, want) {
					t.Errorf("denial of %q should contain %q:\n%s", c.command, want, text)
				}
			}
		})
	}
}

func TestDenialWithoutRgDoesNotSendTheAgentToRg(t *testing.T) {
	text := denialFor(t, map[string]CommandConfig{"git": {Subcommands: []string{"status"}}}, "grep -r foo .")
	if strings.Contains(text, "rg ") {
		t.Errorf("rg is not allowed, so it must not be suggested:\n%s", text)
	}
	if !strings.Contains(text, `"type":"grep"`) {
		t.Errorf("the grep filter is always available:\n%s", text)
	}
}

func TestJobStartDenialGivesTheSameGuidance(t *testing.T) {
	s := newLoggedServer(t, nil) // only sh is allowed
	text, isErr := call(t, s, "job_start", map[string]any{"command": "terraform apply"})
	if !isErr {
		t.Fatalf("expected a denial, got %q", text)
	}
	for _, want := range []string{"Allowed here", "sh", "not available"} {
		if !strings.Contains(text, want) {
			t.Errorf("job_start denial should contain %q:\n%s", want, text)
		}
	}
	if strings.Contains(strings.ToLower(text), "swamp") {
		t.Errorf("swamp is not allowed:\n%s", text)
	}
}

func initializeResultOf(t *testing.T, s *Server) map[string]any {
	t.Helper()
	var buf bytes.Buffer
	s.handle(context.Background(), json.NewEncoder(&buf), &request{Method: "initialize", ID: json.RawMessage("1")})
	var resp struct {
		Result map[string]any `json:"result"`
	}
	if err := json.Unmarshal(buf.Bytes(), &resp); err != nil {
		t.Fatalf("%v: %s", err, buf.String())
	}
	return resp.Result
}

// Instructions reach the model on every MCP client, with no project files.
func TestInitializeCarriesInstructions(t *testing.T) {
	s := newLoggedServer(t, func(c *Config) { c.Defaults.SoftWait = 20 * time.Second }) // logging and the handover on
	instr, _ := initializeResultOf(t, s)["instructions"].(string)
	if instr == "" {
		t.Fatal("initialize should carry instructions")
	}
	first := strings.SplitN(instr, "\n", 2)[0]
	if len(first) > 160 {
		t.Errorf("clients use the first line as a summary, so keep it short (%d bytes): %s", len(first), first)
	}
	for _, want := range []string{"no shell", "translated", "filters", "log_query", "job_start", "job_wait", "not killed", "never run one twice"} {
		if !strings.Contains(instr, want) {
			t.Errorf("instructions should mention %q:\n%s", want, instr)
		}
	}
	if lines := strings.Count(instr, "\n") + 1; lines > 8 {
		t.Errorf("instructions should stay short, got %d lines", lines)
	}
}

func TestInstructionsDoNotMentionLogsThatAreOff(t *testing.T) {
	cfg := &Config{
		Commands: map[string]CommandConfig{"sh": {}},
		Defaults: DefaultConfig{Timeout: 10, MaxOutputLines: 100, MaxOutputBytes: 1 << 20, MaxStreamBytes: 1 << 20},
		Jobs:     JobConfig{Dir: t.TempDir(), MaxConcurrent: 1, LogBytes: 1024},
	}
	s := NewServer(cfg, "test", nil)
	instr, _ := initializeResultOf(t, s)["instructions"].(string)
	if instr == "" || strings.Contains(instr, "log_query") {
		t.Errorf("log_query does not exist with stored output off:\n%s", instr)
	}
}
