package main

import (
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// shWords asks /bin/sh what words it makes from rest, in an empty directory so
// that unmatched globs stay literal.
func shWords(t *testing.T, rest string) []string {
	t.Helper()
	cmd := exec.Command("/bin/sh", "-c", `printf '%s\0' `+rest)
	cmd.Dir = t.TempDir()
	out, err := cmd.Output()
	if err != nil {
		t.Fatalf("sh rejected %q: %v", rest, err)
	}
	parts := strings.Split(string(out), "\x00")
	return parts[:len(parts)-1]
}

// Every plain command must split into exactly the words a POSIX shell makes.
func TestSplitCommandMatchesSh(t *testing.T) {
	cases := []string{
		`plain words here`,
		`'single quoted' next`,
		`"double quoted" next`,
		`--flag="x y"`,
		`--flag='x y'`,
		`a\ b`,
		`"a\"b"`,
		`'a"b'`,
		`"a\$b"`,
		`"a\\b"`,
		`a\\b`,
		`"\d+"`,
		`"\bfoo\b"`,
		`"\."`,
		`'\d+'`,
		`""`,
		`''`,
		`a""b`,
		`"" x ""`,
		`'it'"'"'s'`,
		`"tab\there"`,
		`a#b`,
		`'a|b'`,
		`"a && b"`,
		`';'`,
		`'$HOME'`,
		`'$(pwd)'`,
		`*.nomatch`,
		`"é ü"`,
		`'{"assignedToId": 1403}'`,
		`--format='%H %s'`,
		"a\\\nb",
		`"foo$"`,
		`"^\$"`,
		`'^$'`,
		`"a$ b"`,
		`$`,
	}
	for _, rest := range cases {
		argv, ref := splitCommand("x " + rest)
		if ref != nil {
			t.Errorf("%q was refused: %s", rest, ref.Message)
			continue
		}
		want := append([]string{"x"}, shWords(t, rest)...)
		if strings.Join(argv, "\x00") != strings.Join(want, "\x00") {
			t.Errorf("%q: got %q, sh makes %q", rest, argv, want)
		}
	}
}

// A leading `~` is the home directory, as in every shell. Braces stay what the
// caller wrote: bash and dash disagree about them.
func TestSplitCommandExpandsTildeButNotBraces(t *testing.T) {
	t.Setenv("HOME", "/home/someone")
	argv, ref := splitCommand(`rg x ~/src {a,b} '~/q' a~b`)
	if ref != nil || len(argv) != 6 || argv[2] != "/home/someone/src" || argv[3] != "{a,b}" || argv[4] != "~/q" || argv[5] != "a~b" {
		t.Fatalf("argv=%q ref=%v", argv, ref)
	}
}

func TestSplitCommandEmptyAndComments(t *testing.T) {
	for _, in := range []string{"", "   \t ", "# only a comment", "\n"} {
		argv, ref := splitCommand(in)
		if ref != nil || len(argv) != 0 {
			t.Errorf("%q: argv=%q ref=%v, want nothing", in, argv, ref)
		}
	}
	argv, ref := splitCommand("ls # trailing comment")
	if ref != nil || len(argv) != 1 || argv[0] != "ls" {
		t.Errorf("trailing comment: argv=%q ref=%v", argv, ref)
	}
}

func TestSplitCommandRefusesShellSyntax(t *testing.T) {
	cases := []struct{ in, id string }{
		{"ls | head", "shell.pipe"},
		{"ls |& head", "shell.parse"}, // `|&` is bash-only
		{"a && b", "shell.and"},
		{"a || b", "shell.or"},
		{"a; b", "shell.sequence"},
		{"a\nb", "shell.sequence"},
		{"mkdir -p out && cd out", "shell.and"},
		{"sleep 1 &", "shell.background"},
		{"echo hi > f", "shell.redirect"},
		{"echo hi >> f", "shell.redirect"},
		{"echo hi 2>&1", "shell.redirect"},
		{"echo hi 2>/dev/null", "shell.redirect"},
		{"cat < f", "shell.redirect"},
		{"echo $(pwd)", "shell.substitution"},
		{"echo `pwd`", "shell.substitution"},
		{`echo "$(pwd)"`, "shell.substitution"},
		{"echo $HOME", "shell.variable"},
		{`echo "$HOME"`, "shell.variable"},
		{"echo ${HOME}", "shell.variable"},
		{"echo $((1+2))", "shell.variable"},
		{"FOO=bar cmd", "shell.assignment"},
		{"FOO=bar", "shell.assignment"},
		{"(a)", "shell.compound"},
		{"{ a; }", "shell.compound"},
		{"if a; then b; fi", "shell.compound"},
		{"for i in a b; do c; done", "shell.compound"},
		{"! a", "shell.compound"},
		{"cd /tmp", "shell.cd"},
		{`echo "unterminated`, "shell.parse"},
		{"echo 'unterminated", "shell.parse"},
	}
	for _, c := range cases {
		argv, ref := splitCommand(c.in)
		if ref == nil {
			t.Errorf("%q: expected a refusal, got argv %q", c.in, argv)
			continue
		}
		if ref.ID != c.id {
			t.Errorf("%q: id = %s, want %s (%s)", c.in, ref.ID, c.id, ref.Message)
		}
		if !strings.Contains(ref.Message, "Not run") {
			t.Errorf("%q: the message should say nothing ran: %s", c.in, ref.Message)
		}
	}
}

// Operators the caller quoted are data, not syntax.
func TestSplitCommandAllowsQuotedOperators(t *testing.T) {
	for _, in := range []string{
		`rg 'a|b' file`, `rg "a && b" file`, `echo ';'`, `jq '.a | .b' f`, `echo 'a > b'`, `echo "a > b"`, `echo '$HOME'`,
	} {
		if argv, ref := splitCommand(in); ref != nil {
			t.Errorf("%q was refused: %s (argv %q)", in, ref.Message, argv)
		}
	}
}

// The reported bug: without a shell, `&&` and `>` reached the command as
// arguments and created files and directories with those names.
func TestRunNeverCreatesFilesNamedAfterShellOperators(t *testing.T) {
	s := newLoggedServer(t, func(c *Config) {
		c.Commands["mkdir"] = CommandConfig{}
		c.Commands["touch"] = CommandConfig{}
	})
	dir := t.TempDir()
	for _, command := range []string{"mkdir -p out && cd out", "touch a > b", "mkdir x; mkdir y"} {
		text, isErr := call(t, s, "run", map[string]any{"command": command, "cwd": dir})
		if !isErr || !strings.Contains(text, "Not run") {
			t.Errorf("%q should be refused, got %q", command, text)
		}
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 0 {
		t.Fatalf("a refused command touched the filesystem: %v", entries)
	}
}

func TestJobStartRefusesShellSyntaxToo(t *testing.T) {
	s := newLoggedServer(t, func(c *Config) { c.Commands["mkdir"] = CommandConfig{} })
	dir := t.TempDir()
	if _, err := s.jobs.Start("mkdir -p out && cd out", dir, nil, nil, "test"); err == nil || !strings.Contains(err.Error(), "Not run") {
		t.Fatalf("job_start should refuse shell syntax, got %v", err)
	}
	if entries, _ := os.ReadDir(dir); len(entries) != 0 {
		t.Fatalf("a refused job touched the filesystem: %v", entries)
	}
}

// Quoted regexes now reach the command intact.
func TestRunPassesQuotedRegexUnchanged(t *testing.T) {
	s := newLoggedServer(t, func(c *Config) { c.Commands["printf"] = CommandConfig{} })
	text, isErr := call(t, s, "run", map[string]any{"command": `printf "[%s]" "\bfoo\b" "" x`, "cwd": t.TempDir()})
	if isErr || !strings.HasPrefix(text, `[\bfoo\b][][x]`) {
		t.Fatalf("got %q", text)
	}
}

func TestRefusalIsRecordedInTelemetryWithItsID(t *testing.T) {
	dir := t.TempDir()
	mc, err := NewMetricsCollector(dir, time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	cfg := &Config{
		Commands: map[string]CommandConfig{"ls": {}},
		Defaults: DefaultConfig{Timeout: 10, MaxOutputLines: 100, MaxOutputBytes: 1 << 20, MaxStreamBytes: 1 << 20},
		Jobs:     JobConfig{Dir: t.TempDir(), MaxConcurrent: 1, LogBytes: 1024},
	}
	s := NewServer(cfg, "test", mc)
	call(t, s, "run", map[string]any{"command": "ls | awk '{print}'"})
	mc.Close()
	files, _ := filepath.Glob(filepath.Join(dir, "*"))
	if len(files) == 0 {
		t.Fatal("no metrics file written")
	}
	data, err := os.ReadFile(files[0])
	if err != nil {
		t.Fatal(err)
	}
	var ev MetricsEvent
	if err := json.Unmarshal([]byte(strings.TrimSpace(strings.Split(string(data), "\n")[0])), &ev); err != nil {
		t.Fatal(err)
	}
	if ev.Allowed || ev.RejectionReason != "shell.pipe" {
		t.Fatalf("event = %+v, want a refusal with reason shell.pipe", ev)
	}
}
