package main

import (
	"path/filepath"
	"testing"
)

func TestParseArgsLogDefaultsToTheUserStateDirectory(t *testing.T) {
	state := t.TempDir()
	t.Setenv("XDG_STATE_HOME", state)
	cfg, _, err := parseArgs([]string{"--run-allow", "sh"})
	if err != nil {
		t.Fatal(err)
	}
	if want := filepath.Join(state, "weir", "logs"); cfg.Logs.Root != want {
		t.Fatalf("Logs.Root = %q, want %q", cfg.Logs.Root, want)
	}
	if cfg.Logs.BudgetBytes != 0 {
		t.Fatalf("BudgetBytes = %d, want 0 (adaptive)", cfg.Logs.BudgetBytes)
	}
}

func TestParseArgsLogFlags(t *testing.T) {
	cfg, _, err := parseArgs([]string{"--run-allow", "sh", "--log-dir", "/var/tmp/weirlogs", "--log-budget", "5000"})
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Logs.Root != "/var/tmp/weirlogs" || cfg.Logs.BudgetBytes != 5000 {
		t.Fatalf("Logs = %+v", cfg.Logs)
	}
}

func TestParseArgsLogDirOffDisablesLogging(t *testing.T) {
	cfg, _, err := parseArgs([]string{"--run-allow", "sh", "--log-dir", "off"})
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Logs.Root != "" {
		t.Fatalf("Logs.Root = %q, want logging disabled", cfg.Logs.Root)
	}
}

func TestParseArgsRejectsBadLogBudget(t *testing.T) {
	if _, _, err := parseArgs([]string{"--run-allow", "sh", "--log-budget", "-1"}); err == nil {
		t.Fatal("a negative budget should be rejected")
	}
	if _, _, err := parseArgs([]string{"--run-allow", "sh", "--log-dir"}); err == nil {
		t.Fatal("--log-dir without a value should be rejected")
	}
}
