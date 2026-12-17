package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"regexp"
	"strconv"
	"strings"

	"mvdan.cc/sh/v3/expand"
	"mvdan.cc/sh/v3/syntax"
)

// refuser builds the text of a refusal. Every refusal says that nothing ran and
// then gives a call that works, built from the parsed command so the agent can
// copy it. base holds the options the request came with, which every suggested
// call carries, so a call copied from a refusal runs where the request would
// have run.
type refuser struct {
	input string
	base  suggestion
}

// call renders a suggested call with the request's options added. A directory
// from a cd in the command is resolved against the request's cwd, and the
// command's own filters come before the request's, as they would have run.
func (r refuser) call(tool string, s suggestion) string {
	b := r.base
	s.Cwd = joinDir(b.Cwd, s.Cwd)
	s.Env = mergeEnv(b.Env, s.Env)
	if s.Timeout == nil {
		s.Timeout = b.Timeout
	}
	if tool == "run" {
		s.Filters = append(append([]filterArg(nil), s.Filters...), b.Filters...)
		s.MergeStderr = s.MergeStderr || b.MergeStderr
		if s.OkExit == nil {
			s.OkExit = b.OkExit
		}
		if s.MaxLines == nil {
			s.MaxLines = b.MaxLines
		}
		if s.MaxBytes == nil {
			s.MaxBytes = b.MaxBytes
		}
	}
	return callText(tool, s)
}

// suggestion is a corrected tool call.
type suggestion struct {
	Command  string            `json:"command"`
	Cwd      string            `json:"cwd,omitempty"`
	Env      map[string]string `json:"env,omitempty"`
	Filters  []filterArg       `json:"filters,omitempty"`
	Timeout  *int              `json:"timeout,omitempty"`
	MaxLines *int              `json:"max_lines,omitempty"`
	MaxBytes *int              `json:"max_bytes,omitempty"`
	// MergeStderr is shown after the other options, so a call reads naturally.
	MergeStderr bool  `json:"merge_stderr,omitempty"`
	OkExit      []int `json:"ok_exit,omitempty"`
	// Stdin is last, so a placeholder for a script ends the call.
	Stdin string `json:"stdin,omitempty"`
}

func callText(tool string, s suggestion) string {
	var b bytes.Buffer
	enc := json.NewEncoder(&b)
	enc.SetEscapeHTML(false)
	_ = enc.Encode(s)
	return "  " + tool + " " + strings.TrimSpace(b.String())
}

func headline(what string) string {
	return fmt.Sprintf("Not run: weir has no shell, so it cannot run %s.", what)
}

func refusalOf(id string, lines ...string) *Refusal {
	return &Refusal{ID: id, Message: strings.Join(lines, "\n")}
}

// src returns the original text of a node.
func (r refuser) src(n syntax.Node) string {
	start, end := int(n.Pos().Offset()), int(n.End().Offset())
	if start < 0 || end > len(r.input) || start > end {
		return ""
	}
	return strings.TrimSpace(r.input[start:end])
}

// staticArgv returns the words of a plain command with no redirects and no
// expansions.
func (r refuser) staticArgv(st *syntax.Stmt) ([]string, bool) {
	return r.commandWords(st, false)
}

// onlyStderrRedirects reports whether every redirect only merges or discards
// stderr (`2>&1`, `2>/dev/null`), which weir already handles.
func onlyStderrRedirects(st *syntax.Stmt) bool {
	if len(st.Redirs) == 0 {
		return false
	}
	for _, rd := range st.Redirs {
		if rd.Op == syntax.DplOut {
			continue
		}
		target := ""
		if rd.Word != nil {
			target, _ = expand.Literal(&expand.Config{}, rd.Word)
		}
		if target == "/dev/null" && rd.N != nil && rd.N.Value == "2" {
			continue
		}
		return false
	}
	return true
}

func (r refuser) commandWords(st *syntax.Stmt, allowStderrRedirects bool) ([]string, bool) {
	call, ok := st.Cmd.(*syntax.CallExpr)
	if !ok || st.Background || st.Negated || len(call.Assigns) > 0 || len(call.Args) == 0 {
		return nil, false
	}
	if len(st.Redirs) > 0 && !(allowStderrRedirects && onlyStderrRedirects(st)) {
		return nil, false
	}
	argv := make([]string, 0, len(call.Args))
	for _, w := range call.Args {
		if dynamicKind(w) != "" {
			return nil, false
		}
		v, err := expand.Literal(&expand.Config{}, w)
		if err != nil {
			return nil, false
		}
		v, _ = expandTilde(w, v)
		argv = append(argv, v)
	}
	return argv, true
}

func (r refuser) sequence(stmts []*syntax.Stmt) *Refusal {
	lines := []string{headline("several commands in one call"), "Make one call per command:"}
	for _, st := range stmts {
		lines = append(lines, r.call("run", suggestion{Command: r.src(st.Cmd)}))
	}
	lines = append(lines, "Make a later call only if the earlier ones succeeded: read each result first. Calls that do not depend on each other can be made at the same time.")
	return refusalOf("shell.sequence", lines...)
}

func (r refuser) background(st *syntax.Stmt) *Refusal {
	return refusalOf("shell.background",
		headline("`&` (a background job)"),
		"Start long-running commands with job_start, then follow them with job_wait and job_logs:",
		r.call("job_start", suggestion{Command: r.src(st.Cmd)}))
}

func (r refuser) compound(what string) *Refusal {
	return refusalOf("shell.compound", headline(what), "Make a separate call for each command.")
}

func (r refuser) cd(argv []string) *Refusal {
	lines := []string{headline("`cd`"), "Weir keeps no shell state between calls, so `cd` changes nothing for the next call. Pass the directory as cwd on the call that needs it:"}
	if len(argv) == 2 {
		lines = append(lines, r.call("run", suggestion{Command: "<command>", Cwd: argv[1]}))
	}
	return refusalOf("shell.cd", lines...)
}

func (r refuser) redirect(st *syntax.Stmt) *Refusal {
	var stdin, file, discard bool
	for _, rd := range st.Redirs {
		target := ""
		if rd.Word != nil {
			target, _ = expand.Literal(&expand.Config{}, rd.Word)
		}
		switch rd.Op {
		case syntax.RdrIn, syntax.RdrInOut, syntax.DplIn, syntax.Hdoc, syntax.DashHdoc, syntax.WordHdoc:
			stdin = true
		case syntax.DplOut:
			// `2>&1` and friends: handled by the default explanation below.
		default:
			if target == "/dev/null" {
				discard = true
			} else {
				file = true
			}
		}
	}
	var why string
	switch {
	case stdin:
		why = "Commands run with no stdin. Pass the file as an argument instead."
	case file:
		why = "Output is already stored in full (stdout and stderr), so there is nothing to redirect. Read any part of it with log_query. To write a file, use your file-writing tool."
	case discard:
		why = "Both stdout and stderr are captured: weir stores them in full and keeps stderr bounded in the response, so sending them to /dev/null is not needed."
	default:
		why = "stderr is already captured: it is stored in order with stdout and shown separately in the response, so `2>&1` is not needed."
	}
	lines := []string{headline("a redirect (`>`, `<`, `2>&1`)"), why}
	if st.Cmd != nil {
		lines = append(lines, "Run the command without it:", r.call("run", suggestion{Command: r.src(st.Cmd)}))
	}
	return refusalOf("shell.redirect", lines...)
}

func (r refuser) assignment(call *syntax.CallExpr) *Refusal {
	head := headline("a `NAME=value` prefix")
	env := map[string]string{}
	ok := true
	for _, a := range call.Assigns {
		if a.Value == nil || a.Array != nil || a.Append || dynamicKind(a.Value) != "" {
			ok = false
			break
		}
		v, err := expand.Literal(&expand.Config{}, a.Value)
		if err != nil {
			ok = false
			break
		}
		env[a.Name.Value] = v
	}
	if !ok || len(call.Args) == 0 {
		return refusalOf("shell.assignment", head, "Assignments set shell variables, which do not persist between calls. Pass environment variables in the env parameter of the call that needs them.")
	}
	command := strings.TrimSpace(r.input[int(call.Args[0].Pos().Offset()):int(call.End().Offset())])
	return refusalOf("shell.assignment", head,
		"Set environment variables with the env parameter:",
		r.call("run", suggestion{Command: command, Env: env}))
}

func (r refuser) dynamic(id string, call *syntax.CallExpr) *Refusal {
	if id != "shell.substitution" {
		return refusalOf("shell.variable", headline("a variable or arithmetic expansion"),
			"Weir does not expand `$NAME`. If the `$` belongs to the command, as in sh -c '...$i...', put the whole argument in single quotes. To set environment variables for the command, use the env parameter.")
	}
	inner := ""
	syntax.Walk(call, func(n syntax.Node) bool {
		if cs, ok := n.(*syntax.CmdSubst); ok && inner == "" && len(cs.Stmts) > 0 {
			inner = strings.TrimSpace(r.input[int(cs.Stmts[0].Pos().Offset()):int(cs.Stmts[len(cs.Stmts)-1].End().Offset())])
		}
		return true
	})
	lines := []string{headline("a command substitution (`$(...)` or backticks)")}
	if inner != "" {
		lines = append(lines, "Run the inner command first, then use its output as an argument in the next call:", r.call("run", suggestion{Command: inner}))
	}
	return refusalOf("shell.substitution", lines...)
}

func flattenPipe(st *syntax.Stmt) []*syntax.Stmt {
	if b, ok := st.Cmd.(*syntax.BinaryCmd); ok && (b.Op == syntax.Pipe || b.Op == syntax.PipeAll) && len(st.Redirs) == 0 {
		return append(flattenPipe(b.X), flattenPipe(b.Y)...)
	}
	return []*syntax.Stmt{st}
}

// pipelineSuggestion maps `cmd | stage | stage` to one call with filters.
// It returns the name of the first stage that has no filter equivalent when it
// cannot.
func (r refuser) pipelineSuggestion(b *syntax.BinaryCmd) (s suggestion, notes []string, unmapped string, ok bool) {
	stages := append(flattenPipe(b.X), flattenPipe(b.Y)...)
	first := stages[0]
	if _, plain := r.commandWords(first, true); !plain {
		return s, nil, r.src(first), false
	}
	s.Command = r.src(first)
	if len(first.Redirs) > 0 {
		// `cmd 2>&1 | ...`: the redirect is not part of the command to send.
		s.Command = r.src(first.Cmd)
		notes = append(notes, "Note: `2>&1` is dropped because stderr is already captured and shown separately in the response. Filters apply to stdout only.")
	}
	for _, st := range stages[1:] {
		argv, plain := r.staticArgv(st)
		if !plain {
			return s, nil, r.src(st), false
		}
		argv, count := withoutGrepCount(argv)
		f, note, mapped := suggestFilter(argv)
		if !mapped {
			return s, nil, r.src(st), false
		}
		s.Filters = append(s.Filters, f)
		if count {
			s.Filters = append(s.Filters, filterArg{Type: "wc", Expr: "lines"})
		}
		if note != "" {
			notes = append(notes, note)
		}
	}
	return s, notes, "", true
}

func (r refuser) pipe(b *syntax.BinaryCmd) *Refusal {
	head := headline("a pipe (`|`)")
	s, notes, unmapped, ok := r.pipelineSuggestion(b)
	if ok {
		lines := []string{head, "Filters do the same job, inside the call:", r.call("run", s),
			"The whole output is stored, so you can read more of it with log_query without running the command again."}
		return refusalOf("shell.pipe", append(lines, notes...)...)
	}
	stages := append(flattenPipe(b.X), flattenPipe(b.Y)...)
	if ref := r.pipeIntoInterpreter(head, stages); ref != nil {
		return ref
	}
	lines := []string{head, unmappedStage(unmapped)}
	if _, plain := r.commandWords(stages[0], true); plain {
		lines = append(lines,
			"Run the first command on its own. Its whole output is stored, and log_query can search it (grep, lines, filters):",
			r.call("run", suggestion{Command: r.src(stages[0].Cmd)}))
	}
	return refusalOf("shell.pipe", lines...)
}

// pipeIntoInterpreter refuses `producer | python3 -`, where the interpreter
// reads its script from the pipe. Running the producer on its own would not
// get the script to the interpreter, so the refusal gives the interpreter call
// with the script as stdin. It returns nil for any other pipe.
func (r refuser) pipeIntoInterpreter(head string, stages []*syntax.Stmt) *Refusal {
	if len(stages) != 2 {
		return nil
	}
	argv, plain := r.staticArgv(stages[1])
	if !plain || !readsScriptFromStdin(argv) {
		return nil
	}
	interp := r.src(stages[1])
	lines := []string{head,
		fmt.Sprintf("`%s` reads its script from stdin, and weir cannot send one command's output to another. Give the script as stdin instead:", interp),
		r.call("run", suggestion{Command: interp, Stdin: "<the script>"}),
	}
	if _, plain := r.commandWords(stages[0], true); plain {
		lines = append(lines, fmt.Sprintf("The script is what `%s` prints: run that first if you need to read it, then pass its text as stdin.", r.src(stages[0].Cmd)))
	}
	ref := refusalOf("shell.pipe", lines...)
	ref.Scripted = true
	return ref
}

// readsScriptFromStdin reports whether an interpreter command takes its script
// from stdin: no script file and no inline code (-c, -e, -m), or `-` in place
// of the script file.
func readsScriptFromStdin(argv []string) bool {
	known := false
	for _, in := range scriptInterpreters {
		known = known || argv[0] == in.name
	}
	if !known {
		return false
	}
	for _, a := range argv[1:] {
		switch {
		case a == "-":
			return true
		case a == "-c", a == "-m", a == "-e", a == "-E", a == "-p", a == "--eval", a == "--print":
			return false // the code comes from an argument; stdin is data
		case strings.HasPrefix(a, "-"):
			continue
		default:
			return false // a script file
		}
	}
	return true
}

func flattenAnd(st *syntax.Stmt) []*syntax.Stmt {
	if b, ok := st.Cmd.(*syntax.BinaryCmd); ok && b.Op == syntax.AndStmt && len(st.Redirs) == 0 {
		return append(flattenAnd(b.X), flattenAnd(b.Y)...)
	}
	return []*syntax.Stmt{st}
}

func (r refuser) suggestionFor(st *syntax.Stmt) (suggestion, []string, bool) {
	if _, plain := r.staticArgv(st); plain {
		return suggestion{Command: r.src(st)}, nil, true
	}
	if b, ok := st.Cmd.(*syntax.BinaryCmd); ok && (b.Op == syntax.Pipe || b.Op == syntax.PipeAll) && len(st.Redirs) == 0 {
		if s, notes, _, ok := r.pipelineSuggestion(b); ok {
			return s, notes, true
		}
	}
	return suggestion{}, nil, false
}

func (r refuser) and(b *syntax.BinaryCmd) *Refusal {
	head := headline("`&&` (two commands in one call)")
	items := append(flattenAnd(b.X), flattenAnd(b.Y)...)
	if len(items) == 2 {
		if argv, plain := r.staticArgv(items[0]); plain && len(argv) == 2 && argv[0] == "cd" {
			if s, notes, ok := r.suggestionFor(items[1]); ok {
				s.Cwd = argv[1]
				lines := []string{head, "`cd` only changes the directory of a shell. Pass the directory as cwd:", r.call("run", s)}
				return refusalOf("shell.and", append(lines, notes...)...)
			}
		}
	}
	// A `cd` in the chain is not a call of its own: it becomes the cwd of the
	// calls after it, and a trailing one is the cwd for whatever comes next.
	lines := []string{head, "Make one call per command:"}
	cwd, calls, trailing := "", 0, ""
	for _, it := range items {
		if argv, plain := r.staticArgv(it); plain && len(argv) == 2 && argv[0] == "cd" && usableDir(argv[1]) {
			cwd = joinDir(cwd, argv[1])
			trailing = cwd
			continue
		}
		trailing = ""
		s, notes, ok := r.suggestionFor(it)
		if !ok {
			s, notes = suggestion{Command: r.src(it)}, nil
		}
		s.Cwd = joinDir(cwd, s.Cwd)
		lines = append(lines, r.call("run", s))
		lines = append(lines, notes...)
		calls++
	}
	if trailing != "" {
		lines = append(lines, fmt.Sprintf("Weir keeps no shell state, so the last `cd` changes nothing by itself. Pass \"cwd\":%q on the calls that should run there.", trailing))
	}
	if calls > 1 {
		lines = append(lines, "Make a later call only if the earlier ones succeeded: read each result first. Calls that do not depend on each other can be made at the same time.")
	}
	return refusalOf("shell.and", lines...)
}

func (r refuser) or(b *syntax.BinaryCmd) *Refusal {
	head := headline("`||` (a fallback command)")
	if argv, plain := r.staticArgv(b.Y); plain && len(argv) == 1 && argv[0] == "true" {
		return refusalOf("shell.or", head,
			"`|| true` hides a failing exit status. Here a failing command still returns its output and its exit_code, so drop it:",
			r.call("run", suggestion{Command: r.src(b.X)}))
	}
	return refusalOf("shell.or", head,
		"Run the first command, read its exit_code, and run the fallback only if you need it:",
		r.call("run", suggestion{Command: r.src(b.X)}),
		r.call("run", suggestion{Command: r.src(b.Y)}))
}

// filterNames are the commands a pipe stage can name that have a filter of the
// same name, even if not every option of the command does.
var filterNames = map[string]bool{"grep": true, "egrep": true, "head": true, "tail": true, "sort": true, "uniq": true, "wc": true, "jq": true}

// unmappedStage says why a pipe stage has no filter. When the command has a
// filter but not with these options, it says so rather than that there is none.
func unmappedStage(stage string) string {
	name, _, _ := strings.Cut(stage, " ")
	const list = "The filters are grep, grep_v, head, tail, sort, uniq, wc and jq; see the run tool's filters for their options."
	if filterNames[name] {
		return fmt.Sprintf("`%s` uses options weir's %s filter does not have. %s", stage, strings.TrimPrefix(name, "e"), list)
	}
	return fmt.Sprintf("Weir has no filter for `%s`. %s", name, list)
}

// withoutGrepCount takes -c out of a grep stage. `grep -c P` is a grep filter
// followed by wc lines, which counts the same lines.
func withoutGrepCount(argv []string) ([]string, bool) {
	if len(argv) == 0 || (argv[0] != "grep" && argv[0] != "egrep") {
		return argv, false
	}
	out := []string{argv[0]}
	count := false
	for _, a := range argv[1:] {
		if len(a) > 1 && a[0] == '-' && a[1] != '-' && strings.Contains(a, "c") {
			count = true
			a = strings.ReplaceAll(a, "c", "")
			if a == "-" {
				continue
			}
		}
		out = append(out, a)
	}
	return out, count
}

// suggestFilter maps one pipe stage to the closest weir filter. It maps only
// forms it understands exactly, and says so when the dialect differs.
func suggestFilter(argv []string) (filterArg, string, bool) {
	switch argv[0] {
	case "head", "tail":
		if n, ok := countFlag(argv[1:]); ok {
			return filterArg{Type: argv[0], Expr: strconv.Itoa(n)}, "", true
		}
	case "wc":
		if len(argv) == 2 && argv[1] == "-l" {
			return filterArg{Type: "wc", Expr: "lines"}, "", true
		}
		if len(argv) == 2 && argv[1] == "-w" {
			return filterArg{Type: "wc", Expr: "words"}, "", true
		}
	case "uniq":
		if len(argv) == 1 {
			return filterArg{Type: "uniq"}, "", true
		}
		if len(argv) == 2 && argv[1] == "-c" {
			return filterArg{Type: "uniq", Expr: "count"}, "", true
		}
	case "sort":
		numeric, reverse := false, false
		for _, a := range argv[1:] {
			if len(a) < 2 || a[0] != '-' || strings.Trim(a[1:], "nr") != "" {
				return filterArg{}, "", false
			}
			numeric = numeric || strings.Contains(a, "n")
			reverse = reverse || strings.Contains(a, "r")
		}
		expr := ""
		switch {
		case numeric && reverse:
			expr = "numeric,reverse"
		case numeric:
			expr = "numeric"
		case reverse:
			expr = "reverse"
		}
		return filterArg{Type: "sort", Expr: expr}, "", true
	case "grep", "egrep":
		return suggestGrep(argv[1:], argv[0] == "egrep")
	case "jq":
		if len(argv) == 2 && !strings.HasPrefix(argv[1], "-") {
			return filterArg{Type: "jq", Expr: argv[1]}, "Note: the jq filter prints strings JSON-quoted, like jq without -r.", true
		}
	}
	return filterArg{}, "", false
}

var countFlagPattern = regexp.MustCompile(`^-n?([0-9]+)$`)

// countFlag reads head and tail counts: none (10), -N, -nN or -n N.
func countFlag(args []string) (int, bool) {
	valid := func(s string) (int, bool) {
		// Digits only. A sign changes the meaning: `tail -n +2` is "from line 2".
		if s == "" || strings.Trim(s, "0123456789") != "" {
			return 0, false
		}
		n, err := strconv.Atoi(s)
		return n, err == nil && n > 0 && n <= 1_000_000
	}
	switch len(args) {
	case 0:
		return 10, true
	case 1:
		if m := countFlagPattern.FindStringSubmatch(args[0]); m != nil {
			return valid(m[1])
		}
	case 2:
		if args[0] == "-n" {
			return valid(args[1])
		}
	}
	return 0, false
}

func suggestGrep(args []string, extended bool) (filterArg, string, bool) {
	invert, fold, fixed := false, false, false
	var patterns []string
	for _, a := range args {
		if len(a) > 1 && a[0] == '-' {
			for _, c := range a[1:] {
				switch c {
				case 'v':
					invert = true
				case 'i':
					fold = true
				case 'E':
					extended = true
				case 'F':
					fixed = true
				default:
					return filterArg{}, "", false
				}
			}
			continue
		}
		patterns = append(patterns, a)
	}
	if len(patterns) != 1 {
		return filterArg{}, "", false
	}
	expr := patterns[0]
	if fixed {
		expr = regexp.QuoteMeta(expr)
	}
	if fold {
		expr = "(?i)" + expr
	}
	typ := "grep"
	if invert {
		typ = "grep_v"
	}
	note := "Note: weir's grep filter uses Go regular expressions (RE2), close to grep -E."
	if !extended && !fixed && strings.ContainsAny(patterns[0], "+?|(){}") {
		note += " Plain grep treats + ? | ( ) { } literally, but this filter treats them as operators."
	}
	return filterArg{Type: typ, Expr: expr}, note, true
}

// redactAssignments returns the command text with the value of every inline
// `NAME=value` replaced, so telemetry records the names and not the secrets.
func (r refuser) redactAssignments(call *syntax.CallExpr) string {
	type span struct{ start, end int }
	var spans []span
	for _, a := range call.Assigns {
		if a.Value != nil {
			spans = append(spans, span{int(a.Value.Pos().Offset()), int(a.Value.End().Offset())})
		}
	}
	text := r.input
	for i := len(spans) - 1; i >= 0; i-- { // last first, so earlier offsets stay valid
		if spans[i].start < 0 || spans[i].end > len(text) || spans[i].start > spans[i].end {
			continue
		}
		text = text[:spans[i].start] + "[redacted]" + text[spans[i].end:]
	}
	return text
}
