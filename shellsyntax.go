package main

import (
	"fmt"
	"strings"

	"mvdan.cc/sh/v3/expand"
	"mvdan.cc/sh/v3/syntax"
)

// Refusal explains why a command string was not run. Nothing has executed when
// one is returned. ID is stable so telemetry can count refusals by construct.
type Refusal struct {
	ID      string
	Message string
}

func (r *Refusal) Error() string { return r.Message }

// splitCommand turns a command string into argv without a shell. The string is
// parsed as POSIX shell so that quoting and escapes mean what an agent expects:
// "\d+" keeps its backslash, "" is an empty argument, 'a|b' is one word.
//
// Only a single plain command is accepted. Pipes, lists, redirects, background
// jobs, expansions, assignments and compound commands need a shell. They are
// refused, because passing them to the program as literal arguments does real
// damage (`mkdir -p out && cd out` creates directories named "&&" and "cd").
//
// Nothing is expanded. `~` and unquoted globs are passed through as written.
func splitCommand(input string) ([]string, *Refusal) {
	file, err := syntax.NewParser(syntax.Variant(syntax.LangPOSIX)).Parse(strings.NewReader(input), "")
	if err != nil {
		return nil, &Refusal{ID: "shell.parse", Message: fmt.Sprintf(
			"Not run: the command could not be parsed: %v\nWeir has no shell. Quote arguments with single quotes, and send one plain command per call.\ncommand: %s", err, input)}
	}
	switch len(file.Stmts) {
	case 0:
		return nil, nil
	case 1:
	default:
		return nil, refusal("shell.sequence", input, "several commands in one call")
	}
	stmt := file.Stmts[0]
	switch {
	case stmt.Background:
		return nil, refusal("shell.background", input, "`&` runs a command in the background")
	case len(stmt.Redirs) > 0:
		return nil, refusal("shell.redirect", input, "a redirect (`>`, `<`, `2>&1`)")
	case stmt.Negated:
		return nil, refusal("shell.compound", input, "`!` negates an exit status")
	}

	switch cmd := stmt.Cmd.(type) {
	case *syntax.CallExpr:
		return splitCall(input, cmd)
	case *syntax.BinaryCmd:
		switch cmd.Op {
		case syntax.Pipe, syntax.PipeAll:
			return nil, refusal("shell.pipe", input, "a pipe (`|`)")
		case syntax.AndStmt:
			return nil, refusal("shell.and", input, "`&&` joins two commands")
		case syntax.OrStmt:
			return nil, refusal("shell.or", input, "`||` runs a fallback command")
		}
		return nil, refusal("shell.compound", input, "a compound command")
	default:
		return nil, refusal("shell.compound", input, "a compound command (a group, loop, condition or function)")
	}
}

func splitCall(input string, call *syntax.CallExpr) ([]string, *Refusal) {
	if len(call.Assigns) > 0 {
		return nil, refusal("shell.assignment", input, "a `NAME=value` prefix sets an environment variable")
	}
	argv := make([]string, 0, len(call.Args))
	for _, word := range call.Args {
		if id := dynamicKind(word); id != "" {
			desc := "a variable or arithmetic expansion"
			if id == "shell.substitution" {
				desc = "a command substitution (`$(...)` or backticks)"
			}
			return nil, refusal(id, input, desc)
		}
		value, err := expand.Literal(&expand.Config{}, word)
		if err != nil {
			return nil, refusal("shell.parse", input, fmt.Sprintf("the command could not be read: %v", err))
		}
		argv = append(argv, value)
	}
	if len(argv) > 0 && argv[0] == "cd" {
		return nil, refusal("shell.cd", input, "`cd` changes the directory of a shell")
	}
	return argv, nil
}

// dynamicKind reports whether a word needs a shell to evaluate, and which kind.
func dynamicKind(word *syntax.Word) string {
	kind := ""
	syntax.Walk(word, func(n syntax.Node) bool {
		switch n.(type) {
		case *syntax.CmdSubst, *syntax.ProcSubst:
			kind = "shell.substitution"
		case *syntax.ParamExp, *syntax.ArithmExp, *syntax.ExtGlob:
			if kind == "" {
				kind = "shell.variable"
			}
		}
		return true
	})
	return kind
}

func refusal(id, input, what string) *Refusal {
	return &Refusal{ID: id, Message: fmt.Sprintf(
		"Not run: %s needs a shell, and weir has no shell. Send one plain command per call.\ncommand: %s", what, input)}
}

// refusedMetricsEvent records a command that was refused before it could run.
func refusedMetricsEvent(args runArgs, ref *Refusal) MetricsEvent {
	return MetricsEvent{
		Tool:            "run",
		Command:         args.Command,
		Cwd:             args.Cwd,
		Env:             args.Env,
		Filters:         args.Filters,
		RejectionReason: ref.ID,
		Allowed:         false,
	}
}
