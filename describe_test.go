package main

import (
	"strings"
	"testing"
)

func serverWith(t *testing.T, commands ...string) *Server {
	t.Helper()
	return newLoggedServer(t, func(c *Config) {
		for _, name := range commands {
			c.Commands[name] = CommandConfig{}
		}
	})
}

func runDescriptionOf(t *testing.T, s *Server) string {
	t.Helper()
	for _, tool := range s.tools {
		if tool.Name == "run" {
			return tool.Description
		}
	}
	t.Fatal("run tool not found")
	return ""
}

// The description is the first thing a model reads. It should say what the
// model gets, show calls that work, and not open with a restriction.
func TestRunDescriptionLeadsWithWhatTheAgentGets(t *testing.T) {
	desc := runDescriptionOf(t, serverWith(t))
	first := strings.SplitN(desc, "\n", 2)[0]
	if strings.HasPrefix(first, "Execute a whitelisted command") || strings.Contains(strings.ToLower(first), "whitelist") {
		t.Errorf("the description should not open with a restriction: %q", first)
	}
	for _, want := range []string{
		"never need to run it again", "Examples:", `run {"command":"go test ./...","cwd":`,
		`"merge_stderr":true`, "There is no shell", "translated for you", "Allowed commands",
	} {
		if !strings.Contains(desc, want) {
			t.Errorf("the description should contain %q:\n%s", want, desc)
		}
	}
	for _, banned := range []string{"tell\nthe user", "under active development", "raw shell access"} {
		if strings.Contains(desc, banned) {
			t.Errorf("the description should not contain %q", banned)
		}
	}
}

// An agent sees only the description, so it states how command is split.
func TestRunDescriptionStatesTheQuotingRules(t *testing.T) {
	desc := runDescriptionOf(t, serverWith(t))
	for _, want := range []string{"POSIX shell quoting", "single quotes keep everything literal",
		"\\\", \\\\, \\` and \\$ are escapes", "nothing else is expanded", "`$NAME` and `$(...)` are refused"} {
		if !strings.Contains(desc, want) {
			t.Errorf("the description should contain %q:\n%s", want, desc)
		}
	}
}

// What the description says about quoting must be what weir does: the same
// words a POSIX shell would pass. The refusals of `$NAME` and `$(...)` are
// covered by TestSplitCommandRefusesShellSyntax.
func TestQuotingIsWhatTheDescriptionSays(t *testing.T) {
	s := translationServer(t)
	dir := t.TempDir()
	command := `printf '%s|' "a\` + "`" + `b" 'c\` + "`" + `d' "x\"y" 'z\\w' "p\\q" "d\$x" 'e f'`
	if got, want := weirOutput(t, s, dir, command), shellOutput(t, dir, command); got != want {
		t.Errorf("%s\nweir:  %q\nshell: %q", command, got, want)
	}
}

func TestSwampAdviceInTheDescriptionOnlyWhenSwampIsAllowed(t *testing.T) {
	without := runDescriptionOf(t, serverWith(t))
	if strings.Contains(strings.ToLower(without), "swamp") {
		t.Errorf("swamp is not allowed, so the description should not mention it:\n%s", without)
	}
	with := runDescriptionOf(t, serverWith(t, "swamp"))
	if !strings.Contains(with, "swamp extension") {
		t.Errorf("swamp is allowed, so the advice should be there:\n%s", with)
	}
}

// Taking the shell away must not take away the ability to write a loop.
func TestAnAllowedInterpreterIsNamedAsTheWayToScript(t *testing.T) {
	with := serverWith(t, "python3")
	desc := runDescriptionOf(t, with)
	for _, want := range []string{`"command":"python3 -","stdin":`, "loop, a condition"} {
		if !strings.Contains(desc, want) {
			t.Errorf("the description should show how to script with python3 (%q):\n%s", want, desc)
		}
	}
	instr, _ := initializeResultOf(t, with)["instructions"].(string)
	if !strings.Contains(instr, "python3 -") {
		t.Errorf("the instructions should name the interpreter:\n%s", instr)
	}

	without := serverWith(t)
	if strings.Contains(runDescriptionOf(t, without), "python") {
		t.Error("no interpreter is allowed, so none should be named")
	}
	if instr, _ := initializeResultOf(t, without)["instructions"].(string); strings.Contains(instr, "python") {
		t.Errorf("no interpreter is allowed, so none should be named:\n%s", instr)
	}
}

func TestInterpreterChoicePrefersPython3(t *testing.T) {
	cfg := &Config{Commands: map[string]CommandConfig{"node": {}, "python": {}, "python3": {}}}
	if got := scriptInterpreter(cfg); got != "python3 -" {
		t.Errorf("got %q", got)
	}
	cfg = &Config{Commands: map[string]CommandConfig{"node": {}}}
	if got := scriptInterpreter(cfg); got != "node -" {
		t.Errorf("got %q", got)
	}
	// An interpreter limited to some subcommands cannot run a script.
	cfg = &Config{Commands: map[string]CommandConfig{"python3": {Subcommands: []string{"-m"}}}}
	if got := scriptInterpreter(cfg); got != "" {
		t.Errorf("got %q, want none", got)
	}
}

// A loop, a condition or a substitution is what a script is for.
func TestRefusalsPointAtTheInterpreterWhenOneIsAllowed(t *testing.T) {
	for _, command := range []string{
		"for i in 1 2 3; do echo $i; done", "echo a; echo b", "echo $(pwd)", "false || echo no", "seq 1 5 | awk '{print $1}'",
	} {
		s := serverWith(t, "python3")
		text, isErr := call(t, s, "run", map[string]any{"command": command})
		if !isErr || !strings.Contains(text, `run {"command":"python3 -","stdin":`) {
			t.Errorf("%q: the refusal should offer a script: %q", command, text)
		}
		plain := serverWith(t)
		text, _ = call(t, plain, "run", map[string]any{"command": command})
		if strings.Contains(text, "python") {
			t.Errorf("%q: nothing to offer when no interpreter is allowed: %q", command, text)
		}
	}
}

// Issue #46: `git show ...:script.py | python3 -` cannot be fixed by running
// the first command alone, because its output never reaches the interpreter.
// The refusal gives the interpreter call with the script as stdin, once.
func TestPipeIntoAnInterpreterOffersTheScriptAsStdin(t *testing.T) {
	s := serverWith(t, "python3", "git")
	text, isErr := call(t, s, "run", map[string]any{
		"command": "git show origin/main:scripts/weir-report.py | python3 - --help", "cwd": "/repo"})
	if !isErr {
		t.Fatalf("a pipe should be refused: %q", text)
	}
	for _, want := range []string{
		`run {"command":"python3 - --help","cwd":"/repo","stdin":"<the script>"}`,
		"`python3 - --help` reads its script from stdin",
		"The script is what `git show origin/main:scripts/weir-report.py` prints",
	} {
		if !strings.Contains(text, want) {
			t.Errorf("the refusal should contain %q:\n%s", want, text)
		}
	}
	for _, unwanted := range []string{"Run the first command on its own", "For a loop, a condition"} {
		if strings.Contains(text, unwanted) {
			t.Errorf("the refusal should not contain %q:\n%s", unwanted, text)
		}
	}
}

func TestReadsScriptFromStdin(t *testing.T) {
	for argv, want := range map[string]bool{
		"python3 -":            true,
		"python3 - --help":     true,
		"python3 -u -":         true,
		"python3":              true,
		"perl":                 true,
		"node -":               true,
		"python3 -c print(1)":  false, // code in an argument; stdin is data
		"python3 -m json.tool": false,
		"perl -ne print":       false,
		"node -e x":            false,
		"python3 script.py":    false,
		"awk {print}":          false,
	} {
		if got := readsScriptFromStdin(strings.Fields(argv)); got != want {
			t.Errorf("%s: got %v, want %v", argv, got, want)
		}
	}
}

// Other pipes into a program keep their refusal.
func TestPipeIntoOtherProgramsIsUnchanged(t *testing.T) {
	s := serverWith(t, "python3", "seq")
	for _, command := range []string{"seq 1 3 | python3 -c 'import sys; print(sys.stdin.read())'", "seq 1 3 | awk '{print}'"} {
		text, _ := call(t, s, "run", map[string]any{"command": command})
		if !strings.Contains(text, "Run the first command on its own") || strings.Contains(text, "<the script>") {
			t.Errorf("%s:\n%s", command, text)
		}
	}
}

// A translated call needs no extra advice.
func TestScriptHintIsNotAddedToTranslatedCommands(t *testing.T) {
	s := serverWith(t, "python3", "seq")
	text, _ := call(t, s, "run", map[string]any{"command": "seq 1 3 | head -n 1", "cwd": t.TempDir()})
	if strings.Contains(text, "python3 -") {
		t.Errorf("a translated command should not be told to write a script: %q", text)
	}
}
