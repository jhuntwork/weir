package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"math"
	"strings"
	"time"

	"mvdan.cc/sh/v3/syntax"
)

// A sequence is a list of steps run one after another, stopping at the first
// that fails. It is what `a && b` means, so weir runs `&&` chains as one, and a
// call can ask for one directly with steps. Each step is an ordinary run: weir
// sees its command, stores its output, bounds its view and records it, exactly
// as if it had been called on its own. Every step is checked before the first
// starts, so a refusal never leaves a chain half run.

// chain is a command string that is a list of commands joined by `&&`.
type chain struct {
	input string
	b     *syntax.BinaryCmd
	items []*syntax.Stmt
}

// andChain reports whether the command string is an `&&` chain worth running
// as a sequence: at least two commands that are not `cd`. `cd DIR && cmd` is a
// single run in DIR, and planCommand already handles it.
func andChain(input string) (*chain, bool) {
	file := parseCommandText(input)
	if file == nil || len(file.Stmts) != 1 {
		return nil, false
	}
	st := file.Stmts[0]
	b, ok := st.Cmd.(*syntax.BinaryCmd)
	if !ok || b.Op != syntax.AndStmt || st.Background || st.Negated || len(st.Redirs) > 0 {
		return nil, false
	}
	c := &chain{input: input, b: b, items: flattenAnd(st)}
	r := refuser{input: input}
	commands := 0
	for _, it := range c.items {
		if argv, plain := r.staticArgv(it); !plain || argv[0] != "cd" {
			commands++
		}
	}
	return c, commands >= 2
}

// handleChain runs an `&&` chain as a sequence, or refuses all of it.
func (s *Server) handleChain(ctx context.Context, args runArgs, c *chain) *ToolResult {
	base := refusalBase(args)
	r := refuser{input: c.input, base: base}
	// The per-call breakdown refuser.and gives, without its headline, for when
	// some part of the chain cannot run.
	breakdown := ""
	if lines := strings.SplitN(r.and(c.b).Message, "\n", 2); len(lines) == 2 {
		breakdown = "\nWithout the chain:\n" + lines[1]
	}
	refuse := func(ref *Refusal, step string) *ToolResult {
		// Record the whole chain, with every inline NAME=value redacted, not only
		// the part that was refused: another part may carry a credential.
		logged := *ref
		logged.Logged = redactAssignmentsIn(c.input)
		s.metrics.Record(refusedMetricsEvent(args, &logged))
		return errorResult(fmt.Sprintf("Not run: nothing in this `&&` chain ran, because `%s` would be refused on its own.\n%s%s", step, ref.Message, breakdown))
	}
	if len(args.Filters) > 0 || args.Stdin != "" || len(args.OkExit) > 0 {
		return errorResult("filters, stdin and ok_exit belong to one command, and this call has several joined by `&&`. Nothing was run. Put them on the step they are for with steps: run {\"steps\":[{\"command\":\"...\",\"filters\":[...]}, ...]}")
	}

	var steps []runArgs
	var shown []stepArgs
	cwd, trailing := "", ""
	for _, it := range c.items {
		// A part's own suggestions run where that part would have run.
		here := r
		here.base.Cwd = joinDir(base.Cwd, cwd)
		if argv, plain := r.staticArgv(it); plain && argv[0] == "cd" {
			if len(argv) != 2 || !usableDir(argv[1]) {
				return refuse(here.cd(argv), r.src(it))
			}
			cwd = joinDir(cwd, argv[1])
			trailing = cwd
			continue
		}
		trailing = ""
		plan, ok := r.translateBody(it)
		if !ok {
			ref := &Refusal{ID: "shell.and", Message: "It needs a shell."}
			if _, inner := splitCommandWith(r.src(it), here.base); inner != nil {
				ref = inner
			}
			return refuse(ref, r.src(it))
		}
		plan.normalizeGit()
		dir := joinDir(args.Cwd, joinDir(cwd, plan.Cwd))
		if ref := globRefusalIn(it, c.input, dir, base); ref != nil {
			return refuse(ref, r.src(it))
		}
		step := args
		step.Command = quoteArgv(plan.Argv)
		step.Cwd = resolveCwd(dir)
		step.Env = mergeEnv(args.Env, plan.Env)
		step.Filters = plan.Filters
		step.Stdin = plan.Stdin
		step.MergeStderr = args.MergeStderr || plan.MergeStderr
		step.Translated = append([]string{"and"}, plan.Translated...)
		steps = append(steps, step)

		display := stepArgs{Command: step.Command, Cwd: joinDir(cwd, plan.Cwd), Env: plan.Env, Filters: plan.Filters, MergeStderr: plan.MergeStderr}
		if plan.Stdin != "" {
			display.Stdin = "<the here-document>"
		}
		shown = append(shown, display)
	}
	note := "translated: ran as " + stepsCall(shown) + ". Pass them like that next time: the steps run in order and stop at the first that fails, as `&&` does."
	if trailing != "" {
		note += fmt.Sprintf("\nThe last `cd` changes nothing by itself: weir keeps no shell state. Pass \"cwd\":%q on the calls that should run there.", joinDir(base.Cwd, trailing))
	}
	return s.runSequence(ctx, args, steps, note, breakdown)
}

// handleSteps runs the steps a call gave.
func (s *Server) handleSteps(ctx context.Context, args runArgs) *ToolResult {
	if len(args.Filters) > 0 || args.Stdin != "" || len(args.OkExit) > 0 {
		return errorResult("with steps, filters, stdin and ok_exit go on the step they are for, not on the call. Nothing was run.")
	}
	steps := make([]runArgs, 0, len(args.Steps))
	for i, st := range args.Steps {
		if st.Command == "" {
			return errorResult(fmt.Sprintf("step %d has no command. Nothing was run.", i+1))
		}
		if err := checkOkExit(st.OkExit); err != nil {
			return errorResult(fmt.Sprintf("step %d: %s", i+1, err))
		}
		step := args
		step.Steps = nil
		step.Command = st.Command
		step.Cwd = resolveCwd(joinDir(args.Cwd, st.Cwd))
		step.Env = mergeEnv(args.Env, st.Env)
		step.Filters = st.Filters
		step.Stdin = st.Stdin
		step.MergeStderr = args.MergeStderr || st.MergeStderr
		step.OkExit = st.OkExit
		steps = append(steps, step)
	}
	return s.runSequence(ctx, args, steps, "", "")
}

// stepsCall renders the structured call a chain amounted to.
func stepsCall(steps []stepArgs) string {
	var b bytes.Buffer
	enc := json.NewEncoder(&b)
	enc.SetEscapeHTML(false)
	_ = enc.Encode(map[string]any{"steps": steps})
	return "run " + strings.TrimSpace(b.String())
}

// runSequence checks every step, then runs them in order under one job handle,
// so a sequence still going after the soft wait is handed over as one job.
// onRefusal is added to the answer when a step would be refused.
func (s *Server) runSequence(ctx context.Context, args runArgs, steps []runArgs, note, onRefusal string) *ToolResult {
	id, err := newJobID()
	if err != nil {
		return errorResult(err.Error())
	}
	seq := id[:12]
	prepared := make([]*preparedRun, len(steps))
	for i := range steps {
		steps[i].SequenceID, steps[i].Step = seq, i+1
		p, fail := s.prepareRun(steps[i])
		if fail != nil {
			text := ""
			if len(fail.Content) > 0 {
				text = fail.Content[0].Text
			}
			return errorResult(fmt.Sprintf("Not run: step %d of %d would be refused on its own, so no step ran.\n%s%s", i+1, len(steps), text, onRefusal))
		}
		prepared[i] = p
	}

	// A timeout on the call covers the whole sequence. Without one, each step
	// keeps its own (none, unless configured).
	total := 0
	if args.Timeout != nil {
		total = *args.Timeout
	}
	first := prepared[0]
	handle, execCtx, err := s.jobs.beginRun(runSpec{Argv: first.parts, Cwd: first.args.Cwd, EnvNames: envNames(first.args.Env), TimeoutSec: total, Filters: first.filters})
	if err != nil {
		return errorResult(err.Error())
	}
	go func() {
		start := time.Now()
		var outs []runOutcome
		stopped := ""
		for i, p := range prepared {
			if execCtx.Err() != nil {
				stopped = fmt.Sprintf("The sequence was stopped before step %d of %d.", i+1, len(prepared))
				break
			}
			if total > 0 {
				left := time.Duration(total)*time.Second - time.Since(start)
				if left <= 0 {
					stopped = fmt.Sprintf("The sequence reached its %d second timeout before step %d of %d, which did not run.", total, i+1, len(prepared))
					break
				}
				p.timeoutSec = int(math.Ceil(left.Seconds()))
			}
			s.jobs.setRunStep(handle, i+1, len(prepared), p)
			o := s.execPrepared(execCtx, p, handle, true)
			outs = append(outs, o)
			if o.failed() {
				break
			}
		}
		response := composeSequence(outs, len(prepared), stopped, note)
		var last runOutcome
		if len(outs) > 0 {
			last = outs[len(outs)-1]
		}
		result, endErr, logInfo := last.result, last.err, last.logInfo
		if stopped != "" {
			result, endErr = nil, fmt.Errorf("%s", stopped)
		}
		handle.finish(response, result, endErr, logInfo)
	}()
	return s.awaitRun(ctx, handle)
}

// composeSequence is the answer for a finished sequence: one line for each
// step that passed, then the full view of the step that failed, or of the last
// step when all passed.
func composeSequence(outs []runOutcome, n int, stopped, note string) *ToolResult {
	var b strings.Builder
	shownIdx := len(outs) - 1
	switch {
	case stopped != "":
		b.WriteString(stopped + "\n")
		shownIdx = -1
	case len(outs) == n && !outs[n-1].failed():
		fmt.Fprintf(&b, "All %d steps succeeded.\n", n)
	default:
		o := outs[len(outs)-1]
		how := "failed"
		if o.err == nil && o.result != nil {
			how = fmt.Sprintf("exited with %d", o.result.ExitCode)
			if o.result.TimedOut {
				how = "timed out"
			}
		}
		fmt.Fprintf(&b, "Step %d of %d %s: `%s`. The steps after it did not run.\n", len(outs), n, how, o.p.args.Command)
	}
	views := make([]StepView, len(outs))
	inlineLeft := maxInlineTotal
	for i, o := range outs {
		views[i] = StepView{Step: i + 1, View: "main"}
		if i == shownIdx {
			continue
		}
		// A step run for its answer (git rev-parse, rg -c) prints less than the
		// pointer to its log would take, so show it instead.
		lines, reason := inlineOutput(o, inlineLeft)
		if reason == "" {
			views[i].View = "inline"
			inlineLeft -= len(strings.Join(lines, "\n"))
			fmt.Fprintf(&b, "  %d. `%s`: %s\n", i+1, o.p.args.Command, stepStatus(o))
			for _, line := range lines {
				b.WriteString("     " + line + "\n")
			}
			continue
		}
		fmt.Fprintf(&b, "  %d. `%s`: %s\n", i+1, o.p.args.Command, stepSummary(o))
		views[i].View, views[i].Reason = "summary", reason
		if o.logInfo != nil {
			views[i].View = "pointer"
		}
	}
	isErr := false
	if shownIdx >= 0 {
		o := outs[shownIdx]
		fmt.Fprintf(&b, "\nStep %d, `%s`:\n", shownIdx+1, o.p.args.Command)
		if o.response != nil && len(o.response.Content) > 0 {
			b.WriteString(o.response.Content[0].Text)
			isErr = o.response.IsError
		}
	}
	if note != "" {
		b.WriteString("\n" + note + "\n")
	}
	reference := "read a step's output with log_query"
	if shownIdx >= 0 && outs[shownIdx].logInfo != nil {
		reference = outs[shownIdx].logInfo.reference()
	}
	text := fitWire(b.String(), reference)
	var answer *ToolResult
	if isErr {
		answer = errorResult(text)
	} else {
		answer = textResult(text)
	}
	// A wire cap can cut through a step. Avoid reporting unverified views.
	if text == b.String() {
		answer.stepViews = views
	}
	return answer
}

// An earlier step's output is shown inline when it is at most maxInlineLines
// lines and maxInlineBytes bytes, and all inline steps share maxInlineTotal, so
// many steps cannot add up to a large response. A caller who asked for a step
// usually wants its output: before these limits, agents read the log of two in
// three steps shown only as a pointer, and those were a median of 29 lines.
const (
	maxInlineLines = 40
	maxInlineBytes = 4096
	maxInlineTotal = 4096
)

// inlineOutput is what a step's response would show, when it is short enough
// to show in place of the pointer to its log: its output after filters,
// cleaned of terminal control codes the way the bounded view cleans it, with
// stderr lines keeping their prefix. A view that left anything out, or carries
// notes about the output, is not shown: the pointer leads to all of it.
func inlineOutput(o runOutcome, remaining int) ([]string, string) {
	r := o.result
	switch {
	case o.err != nil || r == nil:
		return nil, "error"
	case r.Truncated || r.StderrTruncated:
		return nil, "truncated"
	case len(r.ViewNotes) > 0:
		return nil, "notes"
	}
	var lines []string
	for _, l := range splitOutputLines(r.Stdout) {
		lines = append(lines, cleanLine(l))
	}
	for _, l := range splitOutputLines(r.Stderr) {
		lines = append(lines, stderrPrefix+cleanLine(l))
	}
	switch {
	case len(lines) == 0:
		return nil, "empty"
	case len(lines) > maxInlineLines:
		return nil, "line_limit"
	}
	size := len(strings.Join(lines, "\n"))
	switch {
	case size > maxInlineBytes:
		return nil, "byte_limit"
	case size > remaining:
		return nil, "shared_limit"
	}
	return lines, ""
}

func splitOutputLines(s string) []string {
	s = strings.TrimRight(s, "\n")
	if s == "" {
		return nil
	}
	return strings.Split(s, "\n")
}

// stepStatus is how a step ended, in a few words.
func stepStatus(o runOutcome) string {
	switch {
	case o.err != nil:
		return "failed: " + strings.SplitN(o.err.Error(), "\n", 2)[0]
	case o.result != nil && o.result.TimedOut:
		return "timed out"
	case o.result != nil && o.result.ExitAllowed:
		return fmt.Sprintf("exit %d (allowed)", o.result.ExitCode)
	case o.result != nil:
		return fmt.Sprintf("exit %d", o.result.ExitCode)
	}
	return "failed"
}

// afterFilters says how many lines a step's filters let through, so a pointer
// to the raw log still shows the filters did their work.
func afterFilters(o runOutcome) string {
	if len(o.p.filters) == 0 || o.result == nil || !o.result.Shaped {
		return ""
	}
	if o.result.FilteredLines == 0 {
		return ", none after filters"
	}
	return fmt.Sprintf(", %d after filters", o.result.FilteredLines)
}

// stepSummary is one line about a step that is not shown in full.
func stepSummary(o runOutcome) string {
	status := stepStatus(o)
	if o.logInfo != nil {
		return fmt.Sprintf("%s, %d %s%s, log_query {\"id\":%q}", status, o.logInfo.Lines, plural(int(o.logInfo.Lines), "line", "lines"), afterFilters(o), o.logInfo.ID)
	}
	if o.result != nil && o.result.Stdout == "" && o.result.Stderr == "" {
		return status + ", no output"
	}
	return status
}
