package main

import (
	"fmt"
	"path/filepath"
	"regexp"
	"strings"

	"mvdan.cc/sh/v3/expand"
	"mvdan.cc/sh/v3/syntax"
)

// Plan is what a command string asks weir to do once the shell habits in it have
// been turned into the options weir has instead. A translation happens only when
// it is exact: the same output the shell would give. Anything else is refused.
type Plan struct {
	Argv        []string
	Cwd         string            // relative to the call's own cwd; absolute replaces it
	Env         map[string]string // from NAME=value prefixes
	Filters     []filterArg       // from pipes into head, tail, wc -l, grep and jq
	MergeStderr bool              // from 2>&1
	Stdin       string            // from here-documents and here-strings
	Translated  []string          // stable ids, for telemetry
	Notes       []string          // plain language, for the response
}

func (p *Plan) translated(id, note string) {
	p.Translated = append(p.Translated, id)
	p.Notes = append(p.Notes, note)
}

// planCommand reads a command string. Habits it can reproduce exactly become
// options; a plain command passes through; everything else is refused with the
// call that works.
func planCommand(input string) (*Plan, *Refusal) {
	return planCommandWith(input, suggestion{})
}

// planCommandWith is planCommand for a request with options of its own, which
// the calls a refusal suggests carry.
func planCommandWith(input string, base suggestion) (*Plan, *Refusal) {
	file, err := syntax.NewParser(syntax.Variant(syntax.LangPOSIX)).Parse(strings.NewReader(input), "")
	if err != nil && strings.Contains(err.Error(), "herestring") {
		// `cmd <<< text` is not POSIX, but agents write it constantly and it means
		// exactly stdin. Read it with the bash grammar, and accept the result only if
		// it translates; anything else keeps the POSIX answer.
		if f, e := syntax.NewParser(syntax.Variant(syntax.LangBash)).Parse(strings.NewReader(input), ""); e == nil {
			file, err = f, nil
		}
	}
	if err == nil && len(file.Stmts) == 1 {
		r := refuser{input: input, base: base}
		if plan, ok := r.translate(file.Stmts[0]); ok {
			plan.normalizeGit()
			return plan, nil
		}
	}
	argv, ref := splitCommandWith(input, base)
	if ref != nil {
		if ref.Logged == "" {
			if redacted := redactAssignmentsIn(input); redacted != input {
				ref.Logged = redacted
			}
		}
		return nil, ref
	}
	plan := &Plan{Argv: argv}
	plan.normalizeGit()
	return plan, nil
}

// normalizeGit turns `git -C DIR ...` into the command run in DIR, and drops
// `--no-pager`, which means nothing here. Weir needs the subcommand first.
func (p *Plan) normalizeGit() {
	for len(p.Argv) >= 2 && filepath.Base(p.Argv[0]) == "git" {
		switch {
		case p.Argv[1] == "-C" && len(p.Argv) >= 3 && p.Argv[2] != "":
			dir := p.Argv[2]
			p.Cwd = joinDir(p.Cwd, dir)
			p.Argv = append([]string{p.Argv[0]}, p.Argv[3:]...)
			p.translated("git-C", fmt.Sprintf("`git -C %s` became the working directory %s", dir, p.Cwd))
		case p.Argv[1] == "--no-pager":
			p.Argv = append([]string{p.Argv[0]}, p.Argv[2:]...)
			p.translated("git-no-pager", "`--no-pager` was dropped: weir never opens a pager")
		default:
			return
		}
	}
}

// joinDir resolves dir against base the way successive cd commands would.
func joinDir(base, dir string) string {
	switch {
	case dir == "":
		return base
	case base == "" || filepath.IsAbs(dir):
		return dir
	}
	return filepath.Join(base, dir)
}

func usableDir(d string) bool {
	return d != "" && !strings.HasPrefix(d, "~") && !strings.HasPrefix(d, "-")
}

func (r refuser) translate(st *syntax.Stmt) (*Plan, bool) {
	if st.Background || st.Negated {
		return nil, false
	}
	// cd DIR && REST
	if b, ok := st.Cmd.(*syntax.BinaryCmd); ok && b.Op == syntax.AndStmt && len(st.Redirs) == 0 {
		left, plain := r.staticArgv(b.X)
		if !plain || len(left) != 2 || left[0] != "cd" || !usableDir(left[1]) {
			return nil, false
		}
		inner, ok := r.translateBody(b.Y)
		if !ok {
			return nil, false
		}
		inner.Cwd = joinDir(left[1], inner.Cwd)
		inner.translated("cd", fmt.Sprintf("`cd %s &&` became the working directory %s", left[1], left[1]))
		return inner, true
	}
	plan, ok := r.translateBody(st)
	if !ok || len(plan.Translated) == 0 {
		return nil, false // a plain command takes the usual path
	}
	return plan, true
}

// translateBody reads a command, or a pipeline whose later stages are filters.
func (r refuser) translateBody(st *syntax.Stmt) (*Plan, bool) {
	b, isBinary := st.Cmd.(*syntax.BinaryCmd)
	if !isBinary || b.Op != syntax.Pipe || len(st.Redirs) != 0 {
		return r.translateCall(st)
	}
	stages := flattenPipe(st)
	plan, ok := r.translateCall(stages[0])
	if !ok {
		return nil, false
	}
	for _, stage := range stages[1:] {
		argv, plain := r.staticArgv(stage)
		if !plain {
			return nil, false
		}
		stripped, count := withoutGrepCount(argv)
		f, ok := exactFilter(stripped)
		if !ok {
			return nil, false
		}
		plan.Filters = append(plan.Filters, f)
		if count {
			plan.Filters = append(plan.Filters, filterArg{Type: "wc", Expr: "lines"})
			plan.translated("pipe.grep-c", fmt.Sprintf("`| %s` became a %s filter and a wc lines filter", quoteArgv(argv), f.Type))
			continue
		}
		plan.translated("pipe."+f.Type, fmt.Sprintf("`| %s` became a %s filter", quoteArgv(argv), f.Type))
	}
	return plan, true
}

// translateCall reads one command with its NAME=value prefixes, `2>&1` and
// here-documents. Any other redirect, or any expansion, is not translated.
func (r refuser) translateCall(st *syntax.Stmt) (*Plan, bool) {
	call, ok := st.Cmd.(*syntax.CallExpr)
	if !ok || st.Background || st.Negated || len(call.Args) == 0 {
		return nil, false
	}
	plan := &Plan{}
	for _, a := range call.Assigns {
		if a.Value == nil || a.Array != nil || a.Append || dynamicKind(a.Value) != "" || hasUnquotedTildeAfterColon(a.Value) {
			return nil, false
		}
		v, err := expand.Literal(&expand.Config{}, a.Value)
		if err != nil {
			return nil, false
		}
		if home, changed := expandTilde(a.Value, v); changed {
			v = home
			plan.translated("tilde", fmt.Sprintf("`~` in %s became %s, as a shell expands it", a.Name.Value, v))
		}
		if plan.Env == nil {
			plan.Env = map[string]string{}
		}
		plan.Env[a.Name.Value] = v
		plan.translated("env", fmt.Sprintf("`%s=...` became the env option", a.Name.Value))
	}
	for _, w := range call.Args {
		if dynamicKind(w) != "" {
			return nil, false
		}
		v, err := expand.Literal(&expand.Config{}, w)
		if err != nil {
			return nil, false
		}
		if home, changed := expandTilde(w, v); changed {
			plan.translated("tilde", fmt.Sprintf("`%s` became %s, as a shell expands it", v, home))
			v = home
		}
		plan.Argv = append(plan.Argv, v)
	}
	if plan.Argv[0] == "cd" {
		return nil, false
	}
	for _, rd := range st.Redirs {
		switch {
		case isStderrMerge(rd):
			plan.MergeStderr = true
			plan.translated("merge-stderr", "`2>&1` became merge_stderr: filters see stdout and stderr as one stream")
		case rd.Op == syntax.Hdoc || rd.Op == syntax.DashHdoc || rd.Op == syntax.WordHdoc:
			text, ok := hereText(rd)
			if !ok || plan.Stdin != "" {
				return nil, false
			}
			plan.Stdin = text
			plan.translated("stdin", "the here-document became stdin")
		default:
			return nil, false
		}
	}
	return plan, true
}

func isStderrMerge(rd *syntax.Redirect) bool {
	if rd.Op != syntax.DplOut || rd.N == nil || rd.N.Value != "2" || rd.Word == nil {
		return false
	}
	v, err := expand.Literal(&expand.Config{}, rd.Word)
	return err == nil && v == "1"
}

// hereText returns the text a here-document or here-string gives a command, if
// that text is exactly what is written, with nothing for a shell to expand.
func hereText(rd *syntax.Redirect) (string, bool) {
	if rd.Op == syntax.WordHdoc {
		if rd.Word == nil || dynamicKind(rd.Word) != "" {
			return "", false
		}
		v, err := expand.Literal(&expand.Config{}, rd.Word)
		return v + "\n", err == nil
	}
	if rd.Hdoc == nil || rd.Word == nil {
		return "", false
	}
	quoted := false
	for _, part := range rd.Word.Parts {
		switch p := part.(type) {
		case *syntax.SglQuoted, *syntax.DblQuoted:
			quoted = true
		case *syntax.Lit:
			if strings.Contains(p.Value, `\`) {
				quoted = true
			}
		}
	}
	var body strings.Builder
	for _, part := range rd.Hdoc.Parts {
		lit, ok := part.(*syntax.Lit)
		if !ok {
			return "", false // an expansion in an unquoted here-document
		}
		body.WriteString(lit.Value)
	}
	text := body.String()
	if !quoted && strings.Contains(text, `\`) {
		return "", false // an unquoted here-document treats backslashes specially
	}
	if rd.Op == syntax.DashHdoc {
		lines := strings.SplitAfter(text, "\n")
		for i, l := range lines {
			lines[i] = strings.TrimLeft(l, "\t")
		}
		text = strings.Join(lines, "")
	}
	return text, true
}

// exactFilter maps one pipe stage to a filter only when the result is the same
// as the shell's. sort and uniq are left out on purpose: sort -n breaks ties by
// comparing whole lines and the filter does not, and plain sort follows the
// locale where the filter compares bytes.
func exactFilter(argv []string) (filterArg, bool) {
	switch argv[0] {
	case "head", "tail":
		if n, ok := countFlag(argv[1:]); ok {
			return filterArg{Type: argv[0], Expr: fmt.Sprint(n)}, true
		}
	case "wc":
		if len(argv) == 2 && argv[1] == "-l" {
			return filterArg{Type: "wc", Expr: "lines"}, true
		}
	case "grep":
		return exactGrep(argv[1:])
	case "jq":
		// Both filters run the system jq with the same expression.
		return jqFilter(argv)
	}
	return filterArg{}, false
}

// jqFilter maps `jq EXPR` and `jq -r EXPR`, the forms the filters run.
func jqFilter(argv []string) (filterArg, bool) {
	switch {
	case len(argv) == 2 && !strings.HasPrefix(argv[1], "-"):
		return filterArg{Type: "jq", Expr: argv[1]}, true
	case len(argv) == 3 && argv[1] == "-r" && !strings.HasPrefix(argv[2], "-"):
		return filterArg{Type: "jq_raw", Expr: argv[2]}, true
	}
	return filterArg{}, false
}

func exactGrep(args []string) (filterArg, bool) {
	invert, fold, fixed, extended := false, false, false, false
	var patterns []string
	for _, a := range args {
		if len(a) > 1 && a[0] == '-' {
			for _, c := range a[1:] {
				switch c {
				case 'v':
					invert = true
				case 'i':
					fold = true
				case 'F':
					fixed = true
				case 'E':
					extended = true
				default:
					return filterArg{}, false
				}
			}
			continue
		}
		patterns = append(patterns, a)
	}
	if len(patterns) != 1 {
		return filterArg{}, false
	}
	expr := patterns[0]
	switch {
	case fixed:
		expr = regexp.QuoteMeta(expr)
	case extended:
		if !ereSafe(expr) {
			return filterArg{}, false
		}
	default:
		if !breSafe(expr) {
			return filterArg{}, false
		}
	}
	if _, err := regexp.Compile(expr); err != nil {
		return filterArg{}, false
	}
	if fold {
		expr = "(?i)" + expr
	}
	typ := "grep"
	if invert {
		typ = "grep_v"
	}
	return filterArg{Type: typ, Expr: expr}, true
}

// breSafe reports whether a basic regular expression means the same to the
// filter's engine. Backslash escapes and the characters that are operators in
// the engine but literal in a basic expression are left out.
func breSafe(p string) bool {
	return !strings.ContainsAny(p, `\+?|(){}`) && !strings.HasPrefix(p, "*")
}

// ereSafe is the same for an extended expression: a backslash may only escape
// punctuation, since `\d` and `\b` mean different things in the two engines.
func ereSafe(p string) bool {
	if strings.Contains(p, "(?") {
		return false
	}
	for i := 0; i < len(p); i++ {
		if p[i] != '\\' {
			continue
		}
		if i+1 >= len(p) {
			return false
		}
		c := p[i+1]
		if c == '_' || (c >= '0' && c <= '9') || (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') {
			return false
		}
		i++
	}
	return true
}

var plainWord = regexp.MustCompile(`^[A-Za-z0-9_@%+=:,./-]+$`)

// quoteArgv writes argv as a command string that reads back as the same words.
func quoteArgv(argv []string) string {
	words := make([]string, len(argv))
	for i, a := range argv {
		if plainWord.MatchString(a) {
			words[i] = a
		} else {
			words[i] = "'" + strings.ReplaceAll(a, "'", `'"'"'`) + "'"
		}
	}
	return strings.Join(words, " ")
}

// equivalentCall is the structured call the command string amounted to.
func (p *Plan) equivalentCall() string {
	s := suggestion{Command: quoteArgv(p.Argv), Cwd: p.Cwd, Env: p.Env, Filters: p.Filters, MergeStderr: p.MergeStderr}
	call := strings.TrimSpace(callText("run", s))
	if p.Stdin != "" {
		call += " with the here-document as stdin"
	}
	return call
}

// mergeEnv combines the call's env with NAME=value prefixes. A prefix is closer
// to the command, so it wins.
func mergeEnv(base, prefix map[string]string) map[string]string {
	if len(prefix) == 0 {
		return base
	}
	out := make(map[string]string, len(base)+len(prefix))
	for k, v := range base {
		out[k] = v
	}
	for k, v := range prefix {
		out[k] = v
	}
	return out
}

// redactAssignmentsIn returns the command text with the value of every inline
// NAME=value replaced, wherever it sits, so telemetry keeps the names and never
// the values, which are often credentials.
func redactAssignmentsIn(input string) string {
	file, err := syntax.NewParser(syntax.Variant(syntax.LangPOSIX)).Parse(strings.NewReader(input), "")
	if err != nil {
		return input
	}
	type span struct{ start, end int }
	var spans []span
	syntax.Walk(file, func(n syntax.Node) bool {
		if a, ok := n.(*syntax.Assign); ok && a.Value != nil {
			spans = append(spans, span{int(a.Value.Pos().Offset()), int(a.Value.End().Offset())})
		}
		return true
	})
	text := input
	for i := len(spans) - 1; i >= 0; i-- { // last first, so earlier offsets stay valid
		if spans[i].start < 0 || spans[i].end > len(text) || spans[i].start > spans[i].end {
			continue
		}
		text = text[:spans[i].start] + "[redacted]" + text[spans[i].end:]
	}
	return text
}
