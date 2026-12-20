package main

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// sequenceServer runs anything but sh, with stored output and metrics.
func sequenceServer(t *testing.T, mutate func(*Config)) (*Server, string) {
	t.Helper()
	metricsDir := t.TempDir()
	mc, err := NewMetricsCollector(metricsDir, time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { mc.Close() })
	cfg := &Config{
		AllowAny: true,
		Commands: map[string]CommandConfig{"sh": {}},
		Deny:     map[string]bool{"bash": true},
		Defaults: DefaultConfig{MaxOutputLines: 1000, MaxOutputBytes: 1 << 20, MaxStreamBytes: 1 << 20, MaxFindResults: 100},
		Jobs:     JobConfig{Dir: t.TempDir(), MaxConcurrent: 2, LogBytes: 4096},
		Logs:     LogStoreConfig{Root: t.TempDir(), BudgetBytes: 1 << 30},
	}
	if mutate != nil {
		mutate(cfg)
	}
	s := NewServer(cfg, "test", mc)
	t.Cleanup(s.jobs.Shutdown)
	return s, metricsDir
}

func exists(path string) bool {
	_, err := os.Stat(path)
	return err == nil
}

// `a && b` runs as two runs, and the answer shows the last one in full.
func TestAndChainRunsEachStepAndShowsTheLast(t *testing.T) {
	s, _ := sequenceServer(t, nil)
	dir := t.TempDir()
	text, isErr := call(t, s, "run", map[string]any{"command": "echo first && echo second", "cwd": dir})
	if isErr {
		t.Fatal(text)
	}
	for _, want := range []string{
		"All 2 steps succeeded.",
		"  1. `echo first`: exit 0\n     first\n",
		"Step 2, `echo second`:\nsecond\n",
		`translated: ran as run {"steps":[{"command":"echo first"},{"command":"echo second"}]}`,
	} {
		if !strings.Contains(text, want) {
			t.Errorf("missing %q in:\n%s", want, text)
		}
	}
}

// Like a shell, the sequence stops at the first step that fails.
func TestAndChainStopsAtTheFirstFailure(t *testing.T) {
	s, _ := sequenceServer(t, nil)
	dir := t.TempDir()
	text, isErr := call(t, s, "run", map[string]any{"command": "touch one && sh -c 'echo broke >&2; exit 3' && touch two", "cwd": dir})
	if isErr {
		t.Fatal(text)
	}
	if exists(filepath.Join(dir, "two")) || !exists(filepath.Join(dir, "one")) {
		t.Fatal("the step before the failure should run and the step after it should not")
	}
	for _, want := range []string{
		"Step 2 of 3 exited with 3: `sh -c 'echo broke >&2; exit 3'`. The steps after it did not run.",
		"  1. `touch one`: exit 0, no output",
		"exit_code=3",
		"broke",
	} {
		if !strings.Contains(text, want) {
			t.Errorf("missing %q in:\n%s", want, text)
		}
	}
}

// A chain with any part that would be refused runs none of it.
func TestAndChainIsCheckedBeforeAnythingRuns(t *testing.T) {
	s, _ := sequenceServer(t, nil)
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "a.go"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	for _, command := range []string{
		"touch made && echo $(pwd)",        // a substitution
		"touch made && echo a || echo b",   // || binds the chain
		"touch made && ls *.go",            // a glob that matches
		"touch made && bash -c 'echo hi'",  // a denied command
		"touch made && echo hi > out.txt",  // a redirect
		"touch made && seq 1 3 | awk '{}'", // a pipe with no filter
	} {
		text, isErr := call(t, s, "run", map[string]any{"command": command, "cwd": dir})
		if !isErr {
			t.Errorf("%s should be refused: %s", command, text)
		}
		if exists(filepath.Join(dir, "made")) {
			t.Fatalf("%s: nothing should run when a later part is refused", command)
		}
		if !strings.Contains(text, "Not run") {
			t.Errorf("%s: the refusal should say nothing ran: %s", command, text)
		}
	}
}

// Each part keeps its own translations: cd is the cwd of later steps, a pipe is
// that step's filters, NAME=value is that step's env.
func TestAndChainKeepsEachStepsTranslations(t *testing.T) {
	s, _ := sequenceServer(t, nil)
	dir := t.TempDir()
	text, isErr := call(t, s, "run", map[string]any{"command": "mkdir -p sub && cd sub && GREETING=hi sh -c 'echo $GREETING; pwd -P' | head -n 5", "cwd": dir})
	if isErr {
		t.Fatal(text)
	}
	real, _ := filepath.EvalSymlinks(filepath.Join(dir, "sub"))
	if !strings.Contains(text, "hi\n"+real+"\n") {
		t.Fatalf("the last step should run in sub with its env: %s", text)
	}
	if !strings.Contains(text, `{"command":"sh -c 'echo $GREETING; pwd -P'","cwd":"sub","env":{"GREETING":"hi"},"filters":[{"type":"head","expr":"5"}]}`) {
		t.Fatalf("the reported step should carry cwd, env and filters: %s", text)
	}
}

func TestAndChainSaysATrailingCdChangesNothing(t *testing.T) {
	s, _ := sequenceServer(t, nil)
	dir := t.TempDir()
	text, _ := call(t, s, "run", map[string]any{"command": "mkdir -p out && touch out/x && cd out", "cwd": dir})
	if !exists(filepath.Join(dir, "out", "x")) || !strings.Contains(text, fmt.Sprintf(`Pass "cwd":%q`, filepath.Join(dir, "out"))) {
		t.Fatalf("the steps should run and the last cd be explained: %s", text)
	}
}

// One record per step, sharing a sequence id.
func TestAndChainRecordsEachStep(t *testing.T) {
	s, metricsDir := sequenceServer(t, nil)
	call(t, s, "run", map[string]any{"command": "echo a && echo b | head -n 1", "cwd": t.TempDir()})
	s.metrics.Close()
	recs := metricsRecords(t, metricsDir)
	if len(recs) != 2 {
		t.Fatalf("want a record per step, got %d", len(recs))
	}
	if recs[0].SequenceID == "" || recs[0].SequenceID != recs[1].SequenceID || recs[0].Step != 1 || recs[1].Step != 2 {
		t.Fatalf("the steps should share a sequence id and be numbered: %+v", recs)
	}
	if strings.Join(recs[1].Translated, ",") != "and,pipe.head" || recs[1].Command != "echo b" {
		t.Fatalf("the step record should keep its command and say what was translated: %+v", recs[1])
	}
}

// A call can ask for a sequence directly.
func TestStepsRunInOrderAndStopAtAFailure(t *testing.T) {
	s, _ := sequenceServer(t, nil)
	dir := t.TempDir()
	if err := os.Mkdir(filepath.Join(dir, "sub"), 0o700); err != nil {
		t.Fatal(err)
	}
	text, isErr := call(t, s, "run", map[string]any{"cwd": dir, "steps": []map[string]any{
		{"command": "touch made", "cwd": "sub"},
		{"command": "python3 -", "stdin": "import sys; sys.exit(4)"},
		{"command": "touch never"},
	}})
	if isErr {
		t.Fatal(text)
	}
	if !exists(filepath.Join(dir, "sub", "made")) || exists(filepath.Join(dir, "never")) {
		t.Fatalf("step 1 should run in sub and step 3 not at all: %s", text)
	}
	if !strings.Contains(text, "Step 2 of 3 exited with 4") || strings.Contains(text, "translated:") {
		t.Fatalf("got %s", text)
	}

	if _, isErr := call(t, s, "run", map[string]any{"command": "echo x", "steps": []map[string]any{{"command": "echo y"}}}); !isErr {
		t.Fatal("command and steps together should be refused")
	}
	if _, isErr := call(t, s, "run", map[string]any{"steps": []map[string]any{{"command": "echo y"}}, "filters": []map[string]any{{"type": "head", "expr": "1"}}}); !isErr {
		t.Fatal("filters on the call with steps should be refused")
	}
}

// A sequence still going after the soft wait is handed over as one job, and
// job_wait returns the sequence's answer.
func TestSlowSequenceIsHandedOverAsOneJob(t *testing.T) {
	t.Parallel()
	s, _ := sequenceServer(t, func(c *Config) { c.Defaults.SoftWait = 300 * time.Millisecond })
	dir := t.TempDir()
	text, isErr := call(t, s, "run", map[string]any{"command": "sleep 1 && touch done", "cwd": dir})
	if isErr || !strings.Contains(text, "Still running as job") || !strings.Contains(text, "a sequence of 2 steps, now on step 1: `sleep 1`") {
		t.Fatalf("the sequence should be handed over: %s", text)
	}
	var id string
	if _, err := fmt.Sscanf(text, "Still running as job %s", &id); err != nil {
		t.Fatal(err)
	}
	waited, _ := call(t, s, "job_wait", map[string]any{"id": id, "timeout": 10, "include_output": true})
	if !strings.Contains(waited, "All 2 steps succeeded.") || !exists(filepath.Join(dir, "done")) {
		t.Fatalf("job_wait should return the sequence result: %s", waited)
	}
}

// A timeout on the call covers the whole sequence.
func TestSequenceTimeoutCoversAllSteps(t *testing.T) {
	t.Parallel()
	s, _ := sequenceServer(t, nil)
	dir := t.TempDir()
	text, _ := call(t, s, "run", map[string]any{"command": "sleep 0.7 && sleep 0.7 && touch late", "cwd": dir, "timeout": 1})
	if exists(filepath.Join(dir, "late")) {
		t.Fatal("the step past the timeout should not run")
	}
	if !strings.Contains(text, "reached its 1 second timeout before step 3 of 3") {
		t.Fatalf("got %s", text)
	}
}

// job_cancel stops the step running and the steps after it.
func TestCancellingASequenceStopsTheRest(t *testing.T) {
	s, _ := sequenceServer(t, func(c *Config) { c.Defaults.SoftWait = 200 * time.Millisecond })
	dir := t.TempDir()
	text, _ := call(t, s, "run", map[string]any{"command": "sleep 30 && touch after", "cwd": dir})
	var id string
	if _, err := fmt.Sscanf(text, "Still running as job %s", &id); err != nil {
		t.Fatalf("%v: %s", err, text)
	}
	cancelled, _ := call(t, s, "job_cancel", map[string]any{"id": id})
	var j struct {
		State string `json:"state"`
		Step  int    `json:"step"`
		Steps int    `json:"steps"`
	}
	if err := json.Unmarshal([]byte(cancelled), &j); err != nil {
		t.Fatalf("%v: %s", err, cancelled)
	}
	if j.State != string(JobCancelled) || j.Step != 1 || j.Steps != 2 {
		t.Fatalf("got %+v", j)
	}
	time.Sleep(100 * time.Millisecond)
	if exists(filepath.Join(dir, "after")) {
		t.Fatal("no step should run after a cancel")
	}
}

// cd DIR && cmd stays a single run, as before.
func TestCdThenOneCommandIsStillASingleRun(t *testing.T) {
	s, _ := sequenceServer(t, nil)
	dir := t.TempDir()
	if err := os.Mkdir(filepath.Join(dir, "sub"), 0o700); err != nil {
		t.Fatal(err)
	}
	text, _ := call(t, s, "run", map[string]any{"command": "cd sub && echo hi", "cwd": dir})
	if strings.Contains(text, "steps") || !strings.HasPrefix(text, "hi\n") {
		t.Fatalf("got %s", text)
	}
}

// Output shorter than a pointer to its log is shown in place of the pointer.
func TestShortStepOutputIsShownInline(t *testing.T) {
	s, _ := sequenceServer(t, nil)
	dir := t.TempDir()
	text, isErr := call(t, s, "run", map[string]any{"cwd": dir, "steps": []map[string]any{
		{"command": "printf 'a\\033[31mred\\033[0m\\nb\\n'"},
		{"command": "sh -c 'echo warn >&2'"},
		{"command": "seq 1 41"},
		{"command": "seq 101 135"},
		{"command": "echo last"},
	}})
	if isErr {
		t.Fatal(text)
	}
	for _, want := range []string{
		"  1. `printf 'a\\033[31mred\\033[0m\\nb\\n'`: exit 0\n     ared\n     b\n",
		"  2. `sh -c 'echo warn >&2'`: exit 0\n     [stderr] warn\n",
		"  3. `seq 1 41`: exit 0, 41 lines, log_query", // over the line limit: the pointer
		"  4. `seq 101 135`: exit 0\n     101\n",       // a file section read with sed -n, say
		"     135\n\nStep 5",
	} {
		if !strings.Contains(text, want) {
			t.Errorf("missing %q in:\n%s", want, text)
		}
	}
}

// Many short steps still cannot add up to a large response.
func TestInlineStepOutputHasATotalLimit(t *testing.T) {
	s, _ := sequenceServer(t, nil)
	var steps []map[string]any
	line := strings.Repeat("x", 250)
	for i := 0; i < 20; i++ {
		steps = append(steps, map[string]any{"command": "echo " + line})
	}
	text, _ := call(t, s, "run", map[string]any{"cwd": t.TempDir(), "steps": steps})
	if n := strings.Count(text, "     "+line); n == 0 || n > maxInlineTotal/len(line) {
		t.Fatalf("%d steps were shown inline", n)
	}
	if !strings.Contains(text, "exit 0, 1 line, log_query") {
		t.Fatalf("steps past the total limit should get the pointer: %s", text)
	}
}

func TestFilteredStepOutputIsShownInline(t *testing.T) {
	s, _ := sequenceServer(t, nil)
	text, isErr := call(t, s, "run", map[string]any{"cwd": t.TempDir(), "steps": []map[string]any{
		{"command": "seq 1 500", "filters": []map[string]any{{"type": "grep", "expr": "^4[0-9]7$"}}},
		{"command": "seq 1 8"},
		{"command": "echo last"},
	}})
	if isErr {
		t.Fatal(text)
	}
	for _, want := range []string{
		"  1. `seq 1 500`: exit 0\n     407\n     417\n",
		"     497\n  2. `seq 1 8`: exit 0\n     1\n",
		"     8\n\nStep 3",
	} {
		if !strings.Contains(text, want) {
			t.Errorf("missing %q in:\n%s", want, text)
		}
	}
}

func TestFilteredStepPointerSaysWhatTheFiltersKept(t *testing.T) {
	s, _ := sequenceServer(t, nil)
	text, isErr := call(t, s, "run", map[string]any{"cwd": t.TempDir(), "steps": []map[string]any{
		{"command": "seq 1 500", "filters": []map[string]any{{"type": "grep", "expr": "^[0-9][0-9]$"}}},
		{"command": "seq 1 500", "filters": []map[string]any{{"type": "grep", "expr": "nothing"}}},
		{"command": "echo last"},
	}})
	if isErr {
		t.Fatal(text)
	}
	for _, want := range []string{
		"  1. `seq 1 500`: exit 0, 500 lines, 90 after filters, log_query",
		"  2. `seq 1 500`: exit 0, 500 lines, none after filters, log_query",
	} {
		if !strings.Contains(text, want) {
			t.Errorf("missing %q in:\n%s", want, text)
		}
	}
}
