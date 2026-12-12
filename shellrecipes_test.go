package main

import (
	"encoding/json"
	"strings"
	"testing"
)

// Each refusal must hand the caller a call that works.
func TestRefusalsGiveTheCorrectedCall(t *testing.T) {
	cases := []struct {
		name    string
		in      string
		wants   []string // substrings that must all appear
		wantNot []string
	}{
		{
			name:  "pipe to head becomes a filter",
			in:    "ls | head -n 1",
			wants: []string{`run {"command":"ls","filters":[{"type":"head","expr":"1"}]}`, "log_query"},
		},
		{
			name:  "head with a bare count",
			in:    "git log --oneline | head -20",
			wants: []string{`run {"command":"git log --oneline","filters":[{"type":"head","expr":"20"}]}`},
		},
		{
			name:  "head with no count means ten",
			in:    "ls | head",
			wants: []string{`"filters":[{"type":"head","expr":"10"}]`},
		},
		{
			name:  "several stages keep their order",
			in:    "rg foo | grep -v bar | tail -5",
			wants: []string{`run {"command":"rg foo","filters":[{"type":"grep_v","expr":"bar"},{"type":"tail","expr":"5"}]}`},
		},
		{
			name:  "sort and uniq flags",
			in:    "cmd | sort -rn | uniq -c | head -3",
			wants: []string{`"filters":[{"type":"sort","expr":"numeric,reverse"},{"type":"uniq","expr":"count"},{"type":"head","expr":"3"}]`},
		},
		{
			name:  "case-insensitive grep and the regex dialect",
			in:    "cmd | grep -i error",
			wants: []string{`{"type":"grep","expr":"(?i)error"}`, "RE2"},
		},
		{
			name:  "line count",
			in:    "cmd | wc -l",
			wants: []string{`{"type":"wc","expr":"lines"}`},
		},
		{
			name:    "a stage with no filter equivalent is named and the rest is not guessed",
			in:      "cmd | awk '{print $1}'",
			wants:   []string{"awk", `run {"command":"cmd"}`, "log_query"},
			wantNot: []string{`"filters"`},
		},
		{
			name:  "the common reflex: merge stderr, then tail",
			in:    "go test ./... 2>&1 | tail -50",
			wants: []string{`run {"command":"go test ./...","filters":[{"type":"tail","expr":"50"}]}`, "stdout", "stderr"},
		},
		{
			name:    "a file redirect inside a pipeline is not guessed",
			in:      "cmd > out.txt | head",
			wantNot: []string{`"filters"`},
		},
		{
			name:  "cd and one command become cwd",
			in:    "cd /tmp && ls",
			wants: []string{`run {"command":"ls","cwd":"/tmp"}`},
		},
		{
			name:  "cd with a pipeline becomes cwd and filters",
			in:    "cd /tmp && ls | head -5",
			wants: []string{`run {"command":"ls","cwd":"/tmp","filters":[{"type":"head","expr":"5"}]}`},
		},
		{
			name:  "unrelated commands are separate calls",
			in:    "mkdir a && touch a/f",
			wants: []string{`run {"command":"mkdir a"}`, `run {"command":"touch a/f"}`, "only if"},
		},
		{
			name:  "or true",
			in:    "make test || true",
			wants: []string{`run {"command":"make test"}`, "exit_code"},
		},
		{
			name:  "sequence",
			in:    "a; b",
			wants: []string{`run {"command":"a"}`, `run {"command":"b"}`},
		},
		{
			name:  "background becomes a job",
			in:    "sleep 5 &",
			wants: []string{`job_start {"command":"sleep 5"}`},
		},
		{
			name:  "output redirect",
			in:    "ls > out.txt",
			wants: []string{`run {"command":"ls"}`, "stored", "log_query"},
		},
		{
			name:  "merge stderr",
			in:    "go test 2>&1",
			wants: []string{`run {"command":"go test"}`, "stderr"},
		},
		{
			name:  "discard stderr",
			in:    "go test 2>/dev/null",
			wants: []string{`run {"command":"go test"}`, "stderr"},
		},
		{
			name:  "input redirect",
			in:    "cat < f.txt",
			wants: []string{"stdin", "argument"},
		},
		{
			name:  "assignment becomes env",
			in:    "FOO=bar make test",
			wants: []string{`run {"command":"make test","env":{"FOO":"bar"}}`},
		},
		{
			name:  "assignment with a quoted value",
			in:    `AWS_PROFILE="my profile" aws s3 ls`,
			wants: []string{`"env":{"AWS_PROFILE":"my profile"}`, `"command":"aws s3 ls"`},
		},
		{
			name:  "cd alone",
			in:    "cd /tmp",
			wants: []string{`"cwd":"/tmp"`, "shell state"},
		},
		{
			name:  "command substitution",
			in:    "echo $(pwd)",
			wants: []string{`run {"command":"pwd"}`, "inner command"},
		},
		{
			name:  "variable",
			in:    "echo $HOME",
			wants: []string{"single quotes", "env"},
		},
		{
			name:  "variable inside sh -c in double quotes",
			in:    `sh -c "echo $i"`,
			wants: []string{"single quotes"},
		},
		{
			name:  "compound command",
			in:    "if a; then b; fi",
			wants: []string{"separate"},
		},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			_, ref := splitCommand(c.in)
			if ref == nil {
				t.Fatalf("%q was not refused", c.in)
			}
			if !strings.HasPrefix(ref.Message, "Not run:") {
				t.Errorf("message should start by saying nothing ran: %s", ref.Message)
			}
			for _, w := range c.wants {
				if !strings.Contains(ref.Message, w) {
					t.Errorf("message lacks %q:\n%s", w, ref.Message)
				}
			}
			for _, w := range c.wantNot {
				if strings.Contains(ref.Message, w) {
					t.Errorf("message must not contain %q:\n%s", w, ref.Message)
				}
			}
		})
	}
}

// A suggestion that would run must itself be accepted by weir.
func TestSuggestedCallsAreAcceptedBySplitCommand(t *testing.T) {
	for _, in := range []string{
		"ls | head -n 1", "cd /tmp && ls | head -5", "FOO=bar make test", "make test || true", "go test 2>&1",
	} {
		_, ref := splitCommand(in)
		if ref == nil {
			t.Fatalf("%q was not refused", in)
		}
		for _, line := range strings.Split(ref.Message, "\n") {
			line = strings.TrimSpace(line)
			if !strings.HasPrefix(line, "run {") {
				continue
			}
			var args runArgs
			if err := decodeSuggestedCall(line, &args); err != nil {
				t.Errorf("%q: suggestion %q is not valid JSON: %v", in, line, err)
				continue
			}
			if _, again := splitCommand(args.Command); again != nil {
				t.Errorf("%q: the suggested command %q is itself refused: %s", in, args.Command, again.Message)
			}
		}
	}
}

func decodeSuggestedCall(line string, args *runArgs) error {
	return json.Unmarshal([]byte(strings.TrimPrefix(line, "run ")), args)
}
