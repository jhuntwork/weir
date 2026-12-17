package main

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// translationServer allows what the differential cases need.
func translationServer(t *testing.T) *Server {
	t.Helper()
	return newLoggedServer(t, func(c *Config) {
		for _, name := range []string{"printf", "seq", "cat", "pwd", "ls", "git", "echo", "grep"} {
			c.Commands[name] = CommandConfig{}
		}
		c.Defaults.MaxOutputLines = 100000
		c.Defaults.MaxOutputBytes = 1 << 22
		c.Defaults.ViewLines = 0
		c.Defaults.ViewBytes = 0
	})
}

// shellOutput is what a real shell prints for the command.
func shellOutput(t *testing.T, dir, command string) string {
	t.Helper()
	shell := "/bin/sh"
	if strings.Contains(command, "<<<") {
		// A here-string is bash, not POSIX: a /bin/sh such as dash or busybox ash
		// does not have one, so compare with bash.
		bash, err := exec.LookPath("bash")
		if err != nil {
			t.Skip("here-strings need bash to compare with, and bash is not installed")
		}
		shell = bash
	}
	cmd := exec.Command(shell, "-c", command)
	cmd.Dir = dir
	out, _ := cmd.Output()
	return strings.TrimRight(string(out), "\n")
}

// weirOutput runs the command through weir and returns the output without the
// metadata that follows it.
func weirOutput(t *testing.T, s *Server, dir, command string) string {
	t.Helper()
	text, isErr := call(t, s, "run", map[string]any{"command": command, "cwd": dir, "max_lines": 0, "max_bytes": 0})
	if isErr {
		t.Fatalf("%q was not run: %s", command, text)
	}
	body, _, _ := strings.Cut(text, "\n\n---\n")
	return strings.TrimRight(body, "\n")
}

// A translation is only worth having if it gives what the shell gives.
func TestTranslatedCommandsGiveWhatTheShellGives(t *testing.T) {
	s := translationServer(t)
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "one.txt"), []byte("1\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(filepath.Join(dir, "sub"), 0o700); err != nil {
		t.Fatal(err)
	}
	cases := []string{
		// pipes into head
		`seq 1 20 | head -n 3`, `seq 1 20 | head -3`, `seq 1 20 | head`, `seq 1 5 | head -n 50`,
		// into tail
		`seq 1 20 | tail -n 4`, `seq 1 20 | tail -4`, `seq 1 20 | tail`, `seq 1 3 | tail -n 10`,
		// into wc -l
		`seq 1 30 | wc -l`,
		// into grep
		`seq 1 100 | grep 1`, `seq 1 100 | grep -v 1`, `printf 'A\na\nb\n' | grep -i a`,
		`printf 'a.b\naxb\n' | grep -F a.b`, `printf 'a.b\naxb\n' | grep 'a.b'`, `printf 'foo\nbar\n' | grep '^b'`,
		`printf 'x1\nx2\ny\n' | grep 'x[12]'`,
		// grep -c is a grep filter and a count
		`seq 1 100 | grep -c 1`, `seq 1 5 | grep -c 9`, `seq 1 30 | grep -vc 1`, `printf 'A\na\n' | grep -ic a`,
		// a leading tilde is the home directory, here and in an assignment
		`echo ~ ~/x a~b '~' "~/q"`, `P=~/bin sh -c 'echo $P'`,
		// chains
		`seq 1 100 | grep 1 | tail -n 3 | head -n 2`, `seq 1 100 | head -n 50 | tail -n 2`,
		// the common reflex
		`sh -c 'echo a; echo b >&2; echo c' 2>&1`,
		`sh -c 'echo a; echo b >&2; echo c' 2>&1 | tail -n 2`,
		`sh -c 'i=0; while [ $i -lt 50 ]; do echo o$i; echo e$i >&2; i=$((i+1)); done' 2>&1 | tail -n 5`,
		// environment prefixes
		`FOO=bar sh -c 'echo $FOO'`, `A=1 B=2 sh -c 'echo $A$B'`, `GREETING="hello world" sh -c 'echo $GREETING'`,
		`FOO=bar sh -c 'echo $FOO' | head -n 1`,
		// here-documents and here-strings
		"cat <<'EOF'\nhello $HOME `x`\nEOF", "cat <<'EOF'\nline1\nline2\nEOF", "cat <<EOF\nplain text\nEOF",
		"cat <<-'EOF'\n\tindented\n\tmore\nEOF", `cat <<< "abc"`, `cat <<< abc`,
		"sh -s <<'EOF'\necho from-script\nEOF",
		"sh <<'EOF' 2>&1 | tail -n 1\necho a\necho b\nEOF",
	}
	for _, command := range cases {
		t.Run(command, func(t *testing.T) {
			want := shellOutput(t, dir, command)
			got := weirOutput(t, s, dir, command)
			if strings.Contains(command, "wc -l") {
				want, got = strings.TrimSpace(want), strings.TrimSpace(got)
			}
			if got != want {
				t.Fatalf("weir and the shell disagree\n weir: %q\nshell: %q", got, want)
			}
		})
	}

	// into jq, with and without -r: a multi-line string field reads as lines
	// only with -r.
	if _, err := exec.LookPath("jq"); err == nil {
		for _, command := range []string{
			`printf '%s' '{"a":"x\ny","b":[1,"two"]}' | jq .a`,
			`printf '%s' '{"a":"x\ny","b":[1,"two"]}' | jq -r .a`,
			`printf '%s' '{"a":"x\ny","b":[1,"two"]}' | jq -r '.b[]' | tail -n 1`,
		} {
			t.Run(command, func(t *testing.T) {
				if want, got := shellOutput(t, dir, command), weirOutput(t, s, dir, command); got != want {
					t.Fatalf("weir and the shell disagree\n weir: %q\nshell: %q", got, want)
				}
			})
		}
	}

	// cd: relative and absolute, alone and with a pipeline.
	for _, command := range []string{
		"cd " + dir + " && ls",
		"cd " + dir + "/sub && /bin/pwd -P",
		"cd sub && /bin/pwd -P",
		"cd " + dir + " && ls | head -n 1",
		"cd sub && FOO=x sh -c 'echo $FOO'",
	} {
		t.Run(command, func(t *testing.T) {
			if want, got := shellOutput(t, dir, command), weirOutput(t, s, dir, command); got != want {
				t.Fatalf("weir and the shell disagree\n weir: %q\nshell: %q", got, want)
			}
		})
	}
}

func TestGitDashCRunsInThatDirectory(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git is not installed")
	}
	s := translationServer(t)
	repo := t.TempDir()
	for _, args := range [][]string{{"init", "-q"}, {"-c", "user.email=a@b", "-c", "user.name=x", "commit", "-q", "--allow-empty", "-m", "first"}} {
		cmd := exec.Command("git", args...)
		cmd.Dir = repo
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v %s", args, err, out)
		}
	}
	other := t.TempDir() // weir is not running in the repository
	command := "git -C " + repo + " log --oneline"
	if want, got := shellOutput(t, other, command), weirOutput(t, s, other, command); got != want || !strings.Contains(got, "first") {
		t.Fatalf("weir: %q shell: %q", got, want)
	}
}

// Anything the translation cannot reproduce exactly is refused, never guessed.
func TestFormsThatCannotBeReproducedExactlyAreStillRefused(t *testing.T) {
	cases := []struct{ name, in, id string }{
		{"sort", "seq 1 5 | sort -n", "shell.pipe"},
		{"uniq", "seq 1 5 | uniq -c", "shell.pipe"},
		{"awk", "seq 1 5 | awk '{print $1}'", "shell.pipe"},
		{"head from the end", "seq 1 5 | head -n -2", "shell.pipe"},
		{"tail from the start", "seq 1 5 | tail -n +2", "shell.pipe"},
		{"head with a sign", "seq 1 5 | head -n +2", "shell.pipe"},
		{"a herestring with an expansion", "cat <<< $HOME", "shell.parse"},
		{"head with a file", "seq 1 5 | head -n 2 file", "shell.pipe"},
		{"grep with a context flag", "seq 1 5 | grep -C 2 3", "shell.pipe"},
		{"grep plain with a regex operator", "seq 1 5 | grep '1\\|2'", "shell.pipe"},
		{"grep plain with a plus", "seq 1 5 | grep 'a+'", "shell.pipe"},
		{"grep ere with a perl class", "seq 1 5 | grep -E '\\d+'", "shell.pipe"},
		{"wc words", "seq 1 5 | wc -w", "shell.pipe"},
		{"redirect to a file", "seq 1 5 > out.txt", "shell.redirect"},
		{"redirect from a file", "cat < in.txt", "shell.redirect"},
		{"two commands", "echo a; echo b", "shell.sequence"},
		{"and between commands", "echo a && echo b", "shell.and"},
		{"cd twice", "cd a && cd b && ls", "shell.and"},
		{"cd back", "cd - && ls", "shell.and"},
		{"cd to a variable", "cd $HOME && ls", "shell.and"},
		{"unquoted heredoc with an expansion", "cat <<EOF\nhi $HOME\nEOF", "shell.redirect"},
		{"unquoted heredoc with a backslash", "cat <<EOF\nback\\slash\nEOF", "shell.redirect"},
		{"heredoc into a later stage", "echo x | cat <<'EOF'\nhi\nEOF", "shell.pipe"},
		{"or", "echo a || echo b", "shell.or"},
		{"substitution", "echo $(pwd)", "shell.substitution"},
		{"background", "sleep 1 &", "shell.background"},
		{"stdout redirect with a pipe", "seq 1 5 > out.txt | head", "shell.pipe"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			plan, ref := planCommand(c.in)
			if ref == nil {
				t.Fatalf("%q should be refused, got plan %+v", c.in, plan)
			}
			if ref.ID != c.id {
				t.Errorf("id = %s, want %s\n%s", ref.ID, c.id, ref.Message)
			}
		})
	}
}

func TestPlanDescribesWhatWasTranslated(t *testing.T) {
	cases := []struct {
		in   string
		want Plan
	}{
		{"go test ./... 2>&1 | tail -50", Plan{Argv: []string{"go", "test", "./..."}, MergeStderr: true, Filters: []filterArg{{Type: "tail", Expr: "50"}}}},
		{"cd /tmp && ls", Plan{Argv: []string{"ls"}, Cwd: "/tmp"}},
		{"cd sub && git status", Plan{Argv: []string{"git", "status"}, Cwd: "sub"}},
		{"FOO=bar make test", Plan{Argv: []string{"make", "test"}, Env: map[string]string{"FOO": "bar"}}},
		{"git -C ../x log", Plan{Argv: []string{"git", "log"}, Cwd: "../x"}},
		{"cd a && git -C b log", Plan{Argv: []string{"git", "log"}, Cwd: "a/b"}},
		{"seq 1 9 | grep -v 3 | head -n 2", Plan{Argv: []string{"seq", "1", "9"}, Filters: []filterArg{{Type: "grep_v", Expr: "3"}, {Type: "head", Expr: "2"}}}},
		{"seq 1 9 | grep -i abc", Plan{Argv: []string{"seq", "1", "9"}, Filters: []filterArg{{Type: "grep", Expr: "(?i)abc"}}}},
		{"seq 1 9 | grep -F a.b", Plan{Argv: []string{"seq", "1", "9"}, Filters: []filterArg{{Type: "grep", Expr: `a\.b`}}}},
		{"seq 1 9 | wc -l", Plan{Argv: []string{"seq", "1", "9"}, Filters: []filterArg{{Type: "wc", Expr: "lines"}}}},
		{"cat <<< hi", Plan{Argv: []string{"cat"}, Stdin: "hi\n"}},
		{"cat <<'EOF'\na\nb\nEOF", Plan{Argv: []string{"cat"}, Stdin: "a\nb\n"}},
		{"git --no-pager log", Plan{Argv: []string{"git", "log"}}},
		{"gh pr view --json body | jq .body", Plan{Argv: []string{"gh", "pr", "view", "--json", "body"}, Filters: []filterArg{{Type: "jq", Expr: ".body"}}}},
		{"gh pr view --json body | jq -r '.body'", Plan{Argv: []string{"gh", "pr", "view", "--json", "body"}, Filters: []filterArg{{Type: "jq_raw", Expr: ".body"}}}},
	}
	for _, c := range cases {
		t.Run(c.in, func(t *testing.T) {
			got, ref := planCommand(c.in)
			if ref != nil {
				t.Fatalf("refused: %s", ref.Message)
			}
			if strings.Join(got.Argv, "\x00") != strings.Join(c.want.Argv, "\x00") || got.Cwd != c.want.Cwd ||
				got.MergeStderr != c.want.MergeStderr || got.Stdin != c.want.Stdin ||
				!equalFilters(got.Filters, c.want.Filters) || !equalEnv(got.Env, c.want.Env) {
				t.Fatalf("plan = %+v\nwant   %+v", got, c.want)
			}
			if len(got.Translated) == 0 {
				t.Fatal("a translation must say what it did")
			}
		})
	}
}

func equalFilters(a, b []filterArg) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

func equalEnv(a, b map[string]string) bool {
	if len(a) != len(b) {
		return false
	}
	for k, v := range a {
		if b[k] != v {
			return false
		}
	}
	return true
}

func TestAPlainCommandIsNotATranslation(t *testing.T) {
	plan, ref := planCommand("rg -n 'foo bar' src")
	if ref != nil || len(plan.Translated) != 0 {
		t.Fatalf("a plain command has nothing to translate: ref=%v plan=%+v", ref, plan)
	}
}

// The command text weir puts in a note must read back as the same argv.
func TestQuotedArgvReadsBackAsTheSameWords(t *testing.T) {
	for _, argv := range [][]string{
		{"ls"}, {"rg", "-n", "foo bar", "src"}, {"echo", "it's"}, {"echo", `say "hi"`}, {"printf", "%s\n", "x"},
		{"echo", ""}, {"echo", "a;b", "c|d", "$HOME", "`x`", "*.go", "~/x"}, {"echo", "é ü"}, {"echo", "back\\slash"},
	} {
		text := quoteArgv(argv)
		got, ref := splitCommand(text)
		if ref != nil || strings.Join(got, "\x00") != strings.Join(argv, "\x00") {
			t.Errorf("%q -> %q -> %q (%v)", argv, text, got, ref)
		}
	}
}
