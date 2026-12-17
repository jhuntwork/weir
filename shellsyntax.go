package main

import (
	"fmt"
	"path/filepath"
	"regexp"
	"strings"

	"mvdan.cc/sh/v3/expand"
	"mvdan.cc/sh/v3/syntax"
)

// Refusal explains why a command string was not run. Nothing has executed when
// one is returned. ID is stable so telemetry can count refusals by construct.
type Refusal struct {
	ID      string
	Message string
	// Logged is the command text that is safe to record in telemetry. Empty
	// means the original text is. It differs when the command carries inline
	// `NAME=value` assignments, whose values are often credentials.
	Logged string
	// Scripted means the message already gives a script call, so the general
	// advice to write a script is not added to it.
	Scripted bool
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
// Each refusal says what to call instead.
//
// A leading `~` becomes the home directory, as a shell does. Nothing else is
// expanded: unquoted globs and {a,b} are passed as written, and a glob that
// matches files is refused before the command runs (see globRefusal).
func splitCommand(input string) ([]string, *Refusal) {
	return splitCommandWith(input, suggestion{})
}

// splitCommandWith is splitCommand for a request with options of its own.
func splitCommandWith(input string, base suggestion) ([]string, *Refusal) {
	file, err := syntax.NewParser(syntax.Variant(syntax.LangPOSIX)).Parse(strings.NewReader(input), "")
	if err != nil {
		return nil, &Refusal{ID: "shell.parse", Message: fmt.Sprintf(
			"Not run: the command could not be parsed: %v\nWeir has no shell. Quote arguments with single quotes, and send one plain command per call.", err)}
	}
	r := refuser{input: input, base: base}
	switch len(file.Stmts) {
	case 0:
		return nil, nil
	case 1:
	default:
		return nil, r.sequence(file.Stmts)
	}
	stmt := file.Stmts[0]
	switch {
	case stmt.Background:
		return nil, r.background(stmt)
	case len(stmt.Redirs) > 0:
		return nil, r.redirect(stmt)
	case stmt.Negated:
		return nil, r.compound("`!` (negating an exit status)")
	}

	switch cmd := stmt.Cmd.(type) {
	case *syntax.CallExpr:
		return splitCall(r, cmd)
	case *syntax.BinaryCmd:
		switch cmd.Op {
		case syntax.Pipe, syntax.PipeAll:
			return nil, r.pipe(cmd)
		case syntax.AndStmt:
			return nil, r.and(cmd)
		case syntax.OrStmt:
			return nil, r.or(cmd)
		}
		return nil, r.compound("a compound command")
	default:
		return nil, r.compound("a compound command (a group, loop, condition or function)")
	}
}

func splitCall(r refuser, call *syntax.CallExpr) ([]string, *Refusal) {
	if len(call.Assigns) > 0 {
		ref := r.assignment(call)
		ref.Logged = r.redactAssignments(call)
		return nil, ref
	}
	argv := make([]string, 0, len(call.Args))
	for _, word := range call.Args {
		if id := dynamicKind(word); id != "" {
			return nil, r.dynamic(id, call)
		}
		value, err := expand.Literal(&expand.Config{}, word)
		if err != nil {
			return nil, &Refusal{ID: "shell.parse", Message: fmt.Sprintf("Not run: the command could not be read: %v", err)}
		}
		value, _ = expandTilde(word, value)
		argv = append(argv, value)
	}
	if len(argv) > 0 && argv[0] == "cd" {
		return nil, r.cd(argv)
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

// refusedMetricsEvent records a command that was refused before it could run.
var assignmentWord = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*=`)

// leadingProgram is the basename of the first program a refused command
// names, past any NAME=value prefixes, so a refusal's record says which
// program it was about without the record having to be parsed again.
func leadingProgram(command string) string {
	for _, word := range strings.Fields(command) {
		if assignmentWord.MatchString(word) {
			continue
		}
		return filepath.Base(strings.Trim(word, `'"`))
	}
	return ""
}

func refusedMetricsEvent(args runArgs, ref *Refusal) MetricsEvent {
	command := args.Command
	if ref.Logged != "" {
		command = ref.Logged
	}
	return MetricsEvent{
		Tool:            "run",
		Command:         command,
		Executable:      leadingProgram(args.Command),
		Cwd:             args.Cwd,
		CwdRequested:    args.CwdRequested,
		SequenceID:      args.SequenceID,
		Step:            args.Step,
		Env:             args.Env,
		Filters:         args.Filters,
		RejectionReason: ref.ID,
		Allowed:         false,
	}
}
