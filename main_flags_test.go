package main

import (
	"path/filepath"
	"testing"
	"time"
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

func TestParseArgsViewBudgetDefaultsWhenLoggingIsOn(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	cfg, _, err := parseArgs([]string{"--run-allow", "sh"})
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Defaults.ViewLines != defaultViewLines || cfg.Defaults.ViewBytes != defaultViewBytes {
		t.Fatalf("view budget = %d lines, %d bytes", cfg.Defaults.ViewLines, cfg.Defaults.ViewBytes)
	}
	if cfg.Defaults.MaxOutputLines != 1000 {
		t.Fatalf("the hard limit should stay at 1000, got %d", cfg.Defaults.MaxOutputLines)
	}
}

func TestParseArgsExplicitLimitsBeatTheViewBudget(t *testing.T) {
	cfg, _, err := parseArgs([]string{"--run-allow", "sh", "--max-lines", "300", "--max-bytes", "65536"})
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Defaults.ViewLines != 0 || cfg.Defaults.ViewBytes != 0 {
		t.Fatalf("explicit limits must win, got view %d/%d", cfg.Defaults.ViewLines, cfg.Defaults.ViewBytes)
	}
}

func TestParseArgsNoViewBudgetWithoutLogging(t *testing.T) {
	cfg, _, err := parseArgs([]string{"--run-allow", "sh", "--log-dir", "off"})
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Defaults.ViewLines != 0 || cfg.Defaults.ViewBytes != 0 {
		t.Fatal("a small budget needs a log behind it")
	}
}

// A slow command must not die by default. Weir hands it over to a job instead.
func TestParseArgsDefaultsNeverKillASlowCommand(t *testing.T) {
	cfg, _, err := parseArgs([]string{"--run-allow", "sh"})
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Defaults.Timeout != 0 {
		t.Errorf("default timeout = %d, want 0 (no limit)", cfg.Defaults.Timeout)
	}
	if cfg.Defaults.SoftWait != 20*time.Second {
		t.Errorf("default soft wait = %s, want 20s", cfg.Defaults.SoftWait)
	}
}

func TestParseArgsWaitAndTimeoutFlags(t *testing.T) {
	cfg, _, err := parseArgs([]string{"--run-allow", "sh", "--wait", "5", "--timeout", "30"})
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Defaults.SoftWait != 5*time.Second || cfg.Defaults.Timeout != 30 {
		t.Fatalf("wait=%s timeout=%d", cfg.Defaults.SoftWait, cfg.Defaults.Timeout)
	}
	off, _, err := parseArgs([]string{"--run-allow", "sh", "--wait", "0"})
	if err != nil {
		t.Fatal(err)
	}
	if off.Defaults.SoftWait != 0 {
		t.Fatalf("--wait 0 should turn the hand-over off, got %s", off.Defaults.SoftWait)
	}
	if _, _, err := parseArgs([]string{"--run-allow", "sh", "--wait", "-1"}); err == nil {
		t.Fatal("a negative wait should be rejected")
	}
}
