package main

import (
	"fmt"
	"sort"
	"strconv"
	"strings"
)

// deniedMessage explains why a command is not available and what to do instead.
// Both run and job_start use it, so an agent gets the same guidance either way.
//
// It only recommends things that can work in this setup: Swamp advice appears
// only when the suggested swamp subcommands are allowed, and a substitute is
// named only if it exists here.
func deniedMessage(cfg *Config, basename string, parts []string, reason string) string {
	if reason == "shell_denied" {
		return shellDeniedMessage(cfg, basename)
	}
	intent := basename
	if len(parts) > 1 && !strings.HasPrefix(parts[1], "-") {
		intent += " " + parts[1]
	}

	var detail string
	switch reason {
	case "subcommand_must_be_first":
		detail = "Restricted commands must use the canonical form `command subcommand [args...]`; flags before the subcommand are unsupported."
	case "missing_subcommand":
		detail = "This command requires an explicit allowed subcommand."
	case "subcommand_not_allowed":
		detail = fmt.Sprintf("Allowed direct subcommands for %q: %s.", basename, strings.Join(cfg.Commands[basename].Subcommands, ", "))
	case "command_denied":
		detail = fmt.Sprintf("Command %q is denied in this setup.", basename)
	default:
		detail = fmt.Sprintf("Command %q is not in Weir's direct allowlist.", basename)
	}

	var b strings.Builder
	fmt.Fprintf(&b, "The requested operation %q is not available through Weir's intentionally small direct surface. %s", intent, detail)
	if hint := substituteHint(cfg, basename); hint != "" {
		b.WriteString("\n\n" + hint)
	}
	b.WriteString("\n\n" + allowedSummary(cfg))
	if handoff := swampHandoff(cfg, basename); handoff != "" {
		b.WriteString("\n\n" + handoff)
	} else {
		b.WriteString("\n\nIf the task needs something else, tell the user it is not available in this setup.")
	}
	return b.String()
}

// allowedSummary lists what can be run, so the agent can pick without guessing.
func allowedSummary(cfg *Config) string {
	if cfg.AllowAny {
		return "Any command runs here except: " + strings.Join(cfg.DeniedNames(), ", ") + "."
	}
	names := make([]string, 0, len(cfg.Commands))
	for name := range cfg.Commands {
		names = append(names, name)
	}
	sort.Strings(names)
	items := make([]string, 0, len(names))
	for _, name := range names {
		if subs := cfg.Commands[name].Subcommands; len(subs) > 0 {
			items = append(items, fmt.Sprintf("%s (%s)", name, strings.Join(subs, ", ")))
		} else {
			items = append(items, name)
		}
	}
	if len(items) == 0 {
		return "Nothing can be run here."
	}
	return "Allowed here: " + strings.Join(items, ", ") + "."
}

// swampHandoff is the Swamp-first guidance. It names only the swamp
// subcommands that are allowed, and says nothing when there are none.
func swampHandoff(cfg *Config, basename string) string {
	if !cfg.Available("swamp") {
		return ""
	}
	ext := cfg.IsSubcommandAllowed("swamp", []string{"extension"})
	model := cfg.IsSubcommandAllowed("swamp", []string{"model"})
	if !ext && !model {
		return ""
	}
	q := strconv.Quote(basename)
	var paras []string
	switch {
	case ext && model:
		paras = []string{
			fmt.Sprintf("Search Swamp model extensions by service (not operation):\n  swamp extension search %s --content-type models --json", q),
			"Prefer @swamp/* candidates, but inspect each candidate's types and methods before pulling:\n  swamp extension info <package> --json",
			fmt.Sprintf("Pull only a candidate that exposes the needed type and method. If none does, check installed types:\n  swamp model type search %s --json", q),
		}
	case ext:
		paras = []string{
			fmt.Sprintf("Search Swamp model extensions by service (not operation):\n  swamp extension search %s --content-type models --json", q),
			"Prefer @swamp/* candidates, but inspect each candidate's types and methods before pulling:\n  swamp extension info <package> --json",
			"Pull only a candidate that exposes the needed type and method.",
		}
	default:
		paras = []string{fmt.Sprintf("Check the installed Swamp model types:\n  swamp model type search %s --json", q)}
	}
	paras = append(paras, "If no candidate or installed type covers the operation, extend the closest model type; create a new Swamp model extension only when no type fits.")
	return strings.Join(paras, "\n\n")
}

// substituteHint names the weir way to do what a denied command was usually
// reached for. It only points at things that exist in this setup.
func substituteHint(cfg *Config, basename string) string {
	hasRg := cfg.Available("rg")
	switch basename {
	case "ls":
		return `To list files, use the find tool, for example find {"path":"."}.`
	case "cat", "less", "more", "bat":
		s := "To read a file, use your file-reading tool."
		if hasRg {
			s += " To search inside files, use rg."
		}
		return s
	case "grep", "egrep", "fgrep", "ag", "ack":
		s := `To filter the output of any command, add a grep filter: "filters":[{"type":"grep","expr":"PATTERN"}].`
		if hasRg {
			s = "To search files, use rg PATTERN [path]. " + s
		}
		return s
	case "head", "tail", "sort", "uniq", "wc":
		return fmt.Sprintf("`%s` is a filter in weir. Add it to the call whose output you are processing, for example run {\"command\":\"...\",\"filters\":[{\"type\":\"head\",\"expr\":\"20\"}]}.", basename)
	case "sleep":
		return "To wait for something, start it with job_start and use job_wait with a timeout. Do not sleep."
	case "sh", "bash", "zsh", "dash", "fish":
		return "Weir has no shell, so there is nothing to run a script in. Run the command directly, and use filters, cwd and env for what a shell would do."
	}
	return ""
}

// shellDeniedMessage is the refusal for a shell. It is not about permission: weir
// runs a command without one, and says what each shell habit becomes.
func shellDeniedMessage(cfg *Config, basename string) string {
	msg := fmt.Sprintf("%q is a shell, and weir runs one command at a time without one. What a shell was for becomes options of the call: `cd` is cwd, `NAME=value` is env, pipes are filters, `2>&1` is merge_stderr, and a here-document is stdin.\n"+
		`For example: run {"command":"go test ./...","cwd":"/path/to/repo","merge_stderr":true,"filters":[{"type":"tail","expr":"50"}]}`, basename)
	if interp := scriptInterpreter(cfg); interp != "" {
		msg += fmt.Sprintf("\nFor a loop, a condition or parsing, write a short script instead: run {\"command\":%q,\"stdin\":\"<your script>\"}", interp)
	}
	return msg
}
