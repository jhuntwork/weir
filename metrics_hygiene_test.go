package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func readMetrics(t *testing.T, dir string) string {
	t.Helper()
	files, _ := filepath.Glob(filepath.Join(dir, "*.jsonl"))
	var all strings.Builder
	for _, f := range files {
		data, err := os.ReadFile(f)
		if err != nil {
			t.Fatal(err)
		}
		all.Write(data)
	}
	return all.String()
}

func TestMetricsDirectoryAndFilesArePrivate(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "metrics")
	mc, err := NewMetricsCollector(dir, time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	mc.Record(MetricsEvent{Tool: "run", Command: "ls"})
	mc.Close()
	info, err := os.Stat(dir)
	if err != nil {
		t.Fatal(err)
	}
	if mode := info.Mode().Perm(); mode != 0o700 {
		t.Errorf("metrics directory mode = %o, want 700", mode)
	}
	files, _ := filepath.Glob(filepath.Join(dir, "*.jsonl"))
	if len(files) != 1 {
		t.Fatalf("expected one metrics file, got %v", files)
	}
	fi, _ := os.Stat(files[0])
	if mode := fi.Mode().Perm(); mode != 0o600 {
		t.Errorf("metrics file mode = %o, want 600", mode)
	}
}

// Files written by an older weir were world-readable. Creating new ones
// privately does not fix those. A directory weir did not create is left alone:
// it may be one the user shares for other things.
func TestMetricsTightensItsOwnExistingFilesButNotADirectoryItDidNotCreate(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "metrics")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(dir, 0o755); err != nil { // the umask may have narrowed it
		t.Fatal(err)
	}
	old := filepath.Join(dir, time.Now().UTC().Format("2006-01-02")+".jsonl")
	other := filepath.Join(dir, "notes.txt")
	for _, f := range []string{old, other} {
		if err := os.WriteFile(f, []byte("{}\n"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	mc, err := NewMetricsCollector(dir, 48*time.Hour) // keep today's file through gc
	if err != nil {
		t.Fatal(err)
	}
	mc.Close()
	di, _ := os.Stat(dir)
	fi, _ := os.Stat(old)
	oi, _ := os.Stat(other)
	if fi.Mode().Perm() != 0o600 {
		t.Errorf("weir's own old metrics file mode = %o, want 600", fi.Mode().Perm())
	}
	if di.Mode().Perm() != 0o755 {
		t.Errorf("a directory weir did not create was changed to %o", di.Mode().Perm())
	}
	if oi.Mode().Perm() != 0o644 {
		t.Errorf("a file that is not weir's was changed to %o", oi.Mode().Perm())
	}
}

func TestMetricsRedactsEnvValuesButKeepsNames(t *testing.T) {
	dir := t.TempDir()
	mc, err := NewMetricsCollector(dir, time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	env := map[string]string{"AWS_SECRET_ACCESS_KEY": "s3cret-value", "AWS_PROFILE": "prod"}
	mc.Record(MetricsEvent{Tool: "run", Command: "aws s3 ls", Env: env})
	mc.Close()
	got := readMetrics(t, dir)
	if strings.Contains(got, "s3cret-value") || strings.Contains(got, "prod") {
		t.Fatalf("an env value reached the metrics file: %s", got)
	}
	for _, want := range []string{"AWS_SECRET_ACCESS_KEY", "AWS_PROFILE", "[redacted]"} {
		if !strings.Contains(got, want) {
			t.Errorf("metrics should contain %q: %s", want, got)
		}
	}
	if env["AWS_PROFILE"] != "prod" {
		t.Fatal("redaction must not change the caller's map")
	}
}

// `NAME=secret cmd` is an env assignment written inline. Weir runs it as the
// env option, and telemetry must not record the value, or the original text.
func TestInlineAssignmentValuesNeverReachTelemetry(t *testing.T) {
	dir := t.TempDir()
	mc, err := NewMetricsCollector(dir, time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	cfg := &Config{
		Commands: map[string]CommandConfig{"echo": {}},
		Defaults: DefaultConfig{Timeout: 10, MaxOutputLines: 100, MaxOutputBytes: 1 << 20, MaxStreamBytes: 1 << 20},
		Jobs:     JobConfig{Dir: t.TempDir(), MaxConcurrent: 1, LogBytes: 1024},
	}
	s := NewServer(cfg, "test", mc)
	text, isErr := call(t, s, "run", map[string]any{"command": `API_KEY=hunter2 TOKEN="a b c" echo hi`, "cwd": t.TempDir()})
	if isErr || !strings.HasPrefix(text, "hi\n") {
		t.Fatalf("the command should have run: isErr=%v %q", isErr, text)
	}
	mc.Close()
	got := readMetrics(t, dir)
	if strings.Contains(got, "hunter2") || strings.Contains(got, "a b c") {
		t.Fatalf("an inline assignment value reached the metrics file: %s", got)
	}
	for _, want := range []string{"API_KEY", "TOKEN", "[redacted]", `"command":"echo hi"`, `"translated":["env","env"]`} {
		if !strings.Contains(got, want) {
			t.Errorf("the record should contain %q: %s", want, got)
		}
	}
}

// A command that is refused is recorded too, and any value assigned inline in it,
// wherever it sits, must be left out.
func TestRefusedCommandsNeverRecordInlineAssignmentValues(t *testing.T) {
	dir := t.TempDir()
	mc, err := NewMetricsCollector(dir, time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	cfg := &Config{
		Commands: map[string]CommandConfig{"echo": {}},
		Defaults: DefaultConfig{Timeout: 10, MaxOutputLines: 100, MaxOutputBytes: 1 << 20, MaxStreamBytes: 1 << 20},
		Jobs:     JobConfig{Dir: t.TempDir(), MaxConcurrent: 1, LogBytes: 1024},
	}
	s := NewServer(cfg, "test", mc)
	for _, command := range []string{
		"TOKEN=hunter2 echo hi | awk '{print}'",
		"TOKEN=hunter2 echo hi; echo done",
		"echo start || TOKEN=hunter2 echo hi",
		"TOKEN=hunter2 echo hi > out.txt",
		"TOKEN=hunter2 echo hi && echo b > out.txt", // a chain refused for another part
	} {
		if _, isErr := call(t, s, "run", map[string]any{"command": command}); !isErr {
			t.Fatalf("%q should have been refused", command)
		}
	}
	mc.Close()
	got := readMetrics(t, dir)
	if strings.Contains(got, "hunter2") {
		t.Fatalf("an inline assignment value reached the metrics file: %s", got)
	}
	if strings.Count(got, "TOKEN=[redacted]") < 5 {
		t.Fatalf("the names should be kept: %s", got)
	}
}

// Telemetry is bookkeeping. If it cannot be set up, weir still starts.
func TestWeirStartsWhenTheMetricsDirectoryIsUnusable(t *testing.T) {
	blocker := filepath.Join(t.TempDir(), "file")
	if err := os.WriteFile(blocker, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	mc := openMetrics(filepath.Join(blocker, "metrics"), time.Hour) // a directory under a regular file
	if mc != nil {
		t.Fatal("expected telemetry to be switched off")
	}
	mc.Record(MetricsEvent{Tool: "run"}) // a nil collector must be safe to use
	mc.Close()
}
