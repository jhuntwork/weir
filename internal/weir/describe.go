package weir

import (
	"fmt"
	"sort"
	"strings"
)

// scriptInterpreters are the interpreters that read a script from standard
// input, with the command that does it, in the order weir prefers them.
var scriptInterpreters = []struct{ name, command string }{
	{"python3", "python3 -"},
	{"python", "python -"},
	{"node", "node -"},
	{"ruby", "ruby"},
	{"perl", "perl"},
}

// scriptInterpreter returns the command that runs a script given as stdin, for
// the first interpreter this setup allows, or "" if there is none. An
// interpreter limited to certain subcommands cannot be given a script.
func scriptInterpreter(cfg *Config) string {
	for _, in := range scriptInterpreters {
		if c := cfg.Commands[in.name]; cfg.Available(in.name) && len(c.Subcommands) == 0 {
			return in.command
		}
	}
	return ""
}

// scriptHint is added to a refusal when what the command wanted (a loop, a
// condition, a substitution, a filter that does not exist) is a script's job.
// It is empty when no interpreter is allowed, so weir never offers what it would
// then refuse.
func (s *Server) scriptHint(ref *Refusal, cwd string) string {
	if ref.Scripted {
		return ""
	}
	switch ref.ID {
	case "shell.sequence", "shell.compound", "shell.substitution", "shell.variable", "shell.or", "shell.and", "shell.pipe":
	default:
		return ""
	}
	interp := scriptInterpreter(s.config)
	if interp == "" {
		return ""
	}
	if cwd != "" {
		return fmt.Sprintf("\nFor a loop, a condition or parsing, write a short script instead: run {\"command\":%q,\"cwd\":%q,\"stdin\":\"<your script>\"}", interp, cwd)
	}
	return fmt.Sprintf("\nFor a loop, a condition or parsing, write a short script instead: run {\"command\":%q,\"stdin\":\"<your script>\"}", interp)
}

// instructions is what every MCP client can show a model about this server,
// with no project files. The first line is used as a summary, so it stands
// alone. It says what the agent gets and mentions only what exists in this setup.
func (s *Server) instructions() string {
	var lines []string
	if s.logs != nil {
		lines = append(lines,
			"Weir runs your commands and keeps everything they print, so you never run one twice to see more.",
			`- run {"command":"...","cwd":"..."} returns the start and the end of long output (failures are at the end) and the exact log_query call for the rest.`)
	} else {
		lines = append(lines,
			"Weir runs your commands, with filters to keep the output small.",
			`- run {"command":"...","cwd":"...","filters":[...]} runs a command and returns its output.`)
	}
	if wait := s.config.Defaults.SoftWait; wait > 0 {
		lines = append(lines, fmt.Sprintf("- A command still going after about %g seconds is not killed: it carries on as a job, and the response gives the calls to follow it (job_wait, job_logs, job_cancel).", wait.Seconds()))
	}
	shell := "- There is no shell. `a && b` (run as steps that stop at the first failure), `cd x &&`, `NAME=v cmd`, `2>&1`, `| head/tail/grep/wc -l/jq` and `<<EOF` are translated for you. For anything else use filters, cwd and env"
	if interp := scriptInterpreter(s.config); interp != "" {
		shell += fmt.Sprintf(", or a script: run {\"command\":%q,\"stdin\":\"...\"}.", interp)
	} else {
		shell += "."
	}
	lines = append(lines, shell,
		"- To start something and not wait for it at all, use job_start.",
		"- Search from the project directory with find or rg, not from / or your home directory.")
	return strings.Join(lines, "\n")
}

// runDescription is the text of the run tool. It leads with what the agent gets
// and shows calls that work, then lists the filters and what is allowed.
func (s *Server) runDescription() string {
	allowed := make([]string, 0, len(s.config.Commands))
	for name := range s.config.Commands {
		allowed = append(allowed, name)
	}
	sort.Strings(allowed)

	var d strings.Builder
	if s.logs != nil {
		d.WriteString("Run a command and get its output, kept and bounded. Everything it prints is stored, so you never need to run it again to see more: long output comes back as its start and its end (where failures are), with the exact log_query call for the rest. Start with default limits. For another view of the same output, use log_query with lines or grep before raising max_bytes or rerunning.\n")
	} else {
		d.WriteString("Run a command and get its output, with filters to keep it small.\n")
	}
	d.WriteString("\nExamples:\n")
	d.WriteString("  run {\"command\":\"go test ./...\",\"cwd\":\"/path/to/repo\"}\n")
	d.WriteString("  run {\"command\":\"make test\",\"merge_stderr\":true,\"filters\":[{\"type\":\"tail\",\"expr\":\"50\"}]}\n")
	d.WriteString("  run {\"command\":\"rg -n TODO src\",\"filters\":[{\"type\":\"head\",\"expr\":\"50\"}]}\n")
	interp := scriptInterpreter(s.config)
	if interp != "" {
		fmt.Fprintf(&d, "  run {\"command\":%q,\"stdin\":\"<a script>\"}\n", interp)
	}

	d.WriteString("\nThere is no shell. `cd DIR &&`, `NAME=value cmd`, `git -C DIR`, `2>&1`, here-documents and pipes into head, tail, wc -l, grep or jq are translated for you, and the response says what they became. Anything else that needs a shell is refused, with the call that works.")
	if interp != "" {
		d.WriteString(" For a loop, a condition or parsing, write a script and pass it as stdin to the interpreter.")
	}
	d.WriteString("\n\ncommand is split into words with POSIX shell quoting: single quotes keep everything literal; inside double quotes, \\\", \\\\, \\` and \\$ are escapes. A leading ~ becomes the home directory, and nothing else is expanded: `$NAME` and `$(...)` are refused, and so is an unquoted *, ? or [...] that matches files (quote it to pass the pattern itself).")
	d.WriteString(`

Filters are applied left-to-right on stdout, like a pipeline:
  grep   — keep lines matching a regex pattern
  grep_v — exclude lines matching a regex pattern
  jq     — parse output as JSON and apply a jq expression
  jq_raw — the same, printing strings as plain text (jq -r), so multi-line fields read as lines
  head   — keep the first n lines
  tail   — keep the last n lines
  sort   — sort lines (expr: "" for lexicographic, "reverse", "numeric", or "numeric,reverse")
  uniq   — deduplicate adjacent lines (expr: "" for plain, "count" for counts)
  wc     — count lines/words/chars (expr: "lines" (default), "words", or "chars")
Combine them: jq to extract, then grep to narrow, then head to limit.
merge_stderr sends stderr down the same stream, in order, so filters see both (that is 2>&1).`)

	if wait := s.config.Defaults.SoftWait; wait > 0 {
		fmt.Fprintf(&d, "\n\nA command still running after %gs is not killed. It keeps running as a job, and the response gives the job_wait, job_logs and job_cancel calls to follow it. Only a timeout you set stops it.", wait.Seconds())
	}
	if s.config.Available("swamp") {
		d.WriteString("\n\nIf the work needs a command that is not allowed, the answer is usually a swamp extension, not a wider allowlist. A recurring capability belongs in structured, validated tooling.")
	}
	if s.config.AllowAny {
		d.WriteString("\n\nAny command runs except shells (" + strings.Join(s.config.DeniedNames(), ", ") + ").")
	} else {
		d.WriteString("\n\nAllowed commands for this session: " + strings.Join(allowed, ", "))
	}
	return d.String()
}
