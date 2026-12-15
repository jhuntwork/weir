package main

import (
	"strings"
	"testing"
	"time"
)

func TestSequenceStepViews(t *testing.T) {
	s, dir := sequenceServer(t, nil)
	call := metricCall(t, s, dir, "run", map[string]any{"command": "echo first && seq 1 41 && echo last"})
	v := call.StepViews
	if len(v) != 3 || v[0].View != "inline" || v[1] != (StepView{2, "pointer", "line_limit"}) || v[2].View != "main" {
		t.Fatalf("views: %+v", v)
	}
}

func TestStepViewsAfterHandover(t *testing.T) {
	s, dir := sequenceServer(t, func(c *Config) { c.Defaults.SoftWait = time.Millisecond })
	run := metricCall(t, s, dir, "run", map[string]any{"command": "echo first && sleep 0.2"})
	wait := metricCall(t, s, dir, "job_wait", map[string]any{"id": run.JobID, "timeout": 5})
	if len(run.StepViews) != 0 || len(wait.StepViews) != 2 || wait.StepViews[0].View != "inline" {
		t.Fatalf("run: %+v, wait: %+v", run, wait)
	}
}

func TestInlineLimits(t *testing.T) {
	for _, tc := range []struct {
		stdout string
		want   string
	}{
		{"", "empty"}, {"123", ""}, {"1234", "shared_limit"}, {strings.Repeat("x", maxInlineBytes+1), "byte_limit"},
	} {
		_, reason := inlineOutput(runOutcome{result: &RunResult{Stdout: tc.stdout}}, 3)
		if reason != tc.want {
			t.Errorf("reason %q, want %q", reason, tc.want)
		}
	}
}
