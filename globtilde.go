package main

import (
	"fmt"
	"os"
	"os/user"
	"path/filepath"
	"sort"
	"strings"

	"mvdan.cc/sh/v3/syntax"
)

// tildeHome returns the home directory a shell puts in place of a word's
// leading `~` or `~name`, and the length of that prefix in the word's first
// literal. ok is false when a shell would leave the word as it is: no tilde,
// a quoted character in the prefix, or a name that is not a user.
func tildeHome(w *syntax.Word) (home string, prefix int, ok bool) {
	if w == nil || len(w.Parts) == 0 {
		return "", 0, false
	}
	lit, isLit := w.Parts[0].(*syntax.Lit)
	if !isLit || !strings.HasPrefix(lit.Value, "~") {
		return "", 0, false
	}
	name := lit.Value[1:]
	if i := strings.IndexByte(name, '/'); i >= 0 {
		name = name[:i]
	} else if len(w.Parts) > 1 {
		return "", 0, false // `~"x"`: the prefix has quoted characters
	}
	if strings.ContainsAny(name, `\'"$`) {
		return "", 0, false
	}
	if name == "" {
		home = os.Getenv("HOME")
	} else if u, err := user.Lookup(name); err == nil {
		home = u.HomeDir
	}
	if home == "" {
		return "", 0, false
	}
	return home, 1 + len(name), true
}

// expandTilde gives a word's value with its leading `~` replaced the way a
// shell would, and whether it changed. value is the word read literally.
func expandTilde(w *syntax.Word, value string) (string, bool) {
	home, n, ok := tildeHome(w)
	if !ok || len(value) < n {
		return value, false
	}
	return home + value[n:], true
}

// hasUnquotedTildeAfterColon reports `~` after an unquoted `:` in an assignment
// value, which a shell also expands (PATH=~/bin:~/go/bin). Weir does not.
func hasUnquotedTildeAfterColon(w *syntax.Word) bool {
	for _, part := range w.Parts {
		if lit, ok := part.(*syntax.Lit); ok && strings.Contains(lit.Value, ":~") {
			return true
		}
	}
	return false
}

// globWord is a word that a shell would expand as a pathname pattern.
type globWord struct {
	start, end int    // byte offsets in the command text
	pattern    string // in filepath.Match syntax
	text       string // as written
}

// unquotedGlobs finds the words with an unquoted `*`, `?` or `[...]`.
func unquotedGlobs(node syntax.Node, input string) []globWord {
	var out []globWord
	syntax.Walk(node, func(n syntax.Node) bool {
		call, ok := n.(*syntax.CallExpr)
		if !ok {
			return true
		}
		if len(call.Args) == 0 {
			return true
		}
		cmd := filepath.Base(call.Args[0].Lit())
		options := true
		for i, w := range call.Args {
			if options && i > 0 {
				if takesGlob(cmd, call.Args[i-1].Lit()) {
					continue
				}
				arg := w.Lit()
				if opt, _, ok := strings.Cut(arg, "="); ok && strings.HasPrefix(opt, "--") && takesGlob(cmd, opt) {
					continue
				}
				if arg == "--" && cmd != "find" {
					if cmd == "git" && (call.Args[1].Lit() == "diff" || call.Args[1].Lit() == "ls-files") {
						break
					}
					options = false
				}
			}
			if g, ok := globOf(w, input); ok {
				out = append(out, g)
			}
		}
		return true
	})
	return out
}

// These options interpret their own patterns even when local files match.
func takesGlob(cmd, opt string) bool {
	switch cmd {
	case "rg":
		return opt == "-g" || opt == "--glob" || opt == "--iglob"
	case "find":
		return opt == "-name" || opt == "-iname" || opt == "-path" || opt == "-ipath"
	case "grep":
		return opt == "--include" || opt == "--exclude" || opt == "--exclude-dir"
	case "fd":
		return opt == "-g" || opt == "--glob"
	}
	return false
}

func globOf(w *syntax.Word, input string) (globWord, bool) {
	var pat strings.Builder
	meta := false
	for i, part := range w.Parts {
		switch p := part.(type) {
		case *syntax.Lit:
			v := p.Value
			if i == 0 {
				if home, n, ok := tildeHome(w); ok {
					pat.WriteString(escapeGlob(home))
					v = v[n:]
				}
			}
			if litHasGlob(v) {
				meta = true
			}
			pat.WriteString(strings.ReplaceAll(v, "[!", "[^"))
		case *syntax.SglQuoted:
			pat.WriteString(escapeGlob(p.Value))
		case *syntax.DblQuoted:
			for _, q := range p.Parts {
				lit, ok := q.(*syntax.Lit)
				if !ok {
					return globWord{}, false
				}
				pat.WriteString(escapeGlob(lit.Value))
			}
		default:
			return globWord{}, false
		}
	}
	if !meta {
		return globWord{}, false
	}
	start, end := int(w.Pos().Offset()), int(w.End().Offset())
	if start < 0 || end > len(input) || start > end {
		return globWord{}, false
	}
	return globWord{start: start, end: end, pattern: pat.String(), text: input[start:end]}, true
}

// litHasGlob reports an unescaped `*`, `?`, or `[` with a `]` after it.
func litHasGlob(v string) bool {
	for i := 0; i < len(v); i++ {
		switch v[i] {
		case '\\':
			i++
		case '*', '?':
			return true
		case '[':
			if strings.Contains(v[i+1:], "]") {
				return true
			}
		}
	}
	return false
}

func escapeGlob(s string) string {
	r := strings.NewReplacer(`\`, `\\`, `*`, `\*`, `?`, `\?`, `[`, `\[`)
	return r.Replace(s)
}

// globMatches lists what a shell would put in place of the pattern, relative
// to dir when the pattern is. Like a shell, a `*` or `?` does not match a
// leading dot.
func globMatches(pattern, dir string) []string {
	full := pattern
	if !filepath.IsAbs(pattern) {
		full = filepath.Join(dir, pattern)
	}
	found, err := filepath.Glob(full)
	if err != nil {
		return nil
	}
	patParts := strings.Split(filepath.Clean(full), "/")
	var out []string
	for _, m := range found {
		mParts := strings.Split(m, "/")
		if len(mParts) != len(patParts) {
			continue
		}
		hidden := false
		for i := range mParts {
			if strings.HasPrefix(mParts[i], ".") && !strings.HasPrefix(patParts[i], ".") && !strings.HasPrefix(patParts[i], `\.`) {
				hidden = true
				break
			}
		}
		if hidden {
			continue
		}
		if !filepath.IsAbs(pattern) {
			if rel, err := filepath.Rel(dir, m); err == nil {
				m = rel
			}
		}
		out = append(out, m)
	}
	sort.Strings(out)
	return out
}

// maxGlobSuggestion is how many matches a refusal will write into the call it
// suggests. Past that the call would be long enough to cost more than it saves.
const maxGlobSuggestion = 50

// globRefusal refuses a command whose unquoted pattern matches files in dir.
// A shell would pass the files and weir would pass the pattern, so running it
// would answer a different question. A pattern that matches nothing is passed
// as written by a shell too, so it runs.
func globRefusal(input, dir string, base suggestion) *Refusal {
	file := parseCommandText(input)
	if file == nil {
		return nil
	}
	return globRefusalIn(file, input, dir, base)
}

// globRefusalIn is globRefusal for one part of a parsed command string, such
// as one command of an `&&` chain, which runs in its own directory.
func globRefusalIn(node syntax.Node, input, dir string, base suggestion) *Refusal {
	if dir == "" || !filepath.IsAbs(dir) {
		wd, err := os.Getwd()
		if err != nil {
			return nil
		}
		dir = joinDir(wd, dir)
	}
	type hit struct {
		g       globWord
		matches []string
	}
	var hits []hit
	for _, g := range unquotedGlobs(node, input) {
		if m := globMatches(g.pattern, dir); len(m) > 0 {
			hits = append(hits, hit{g, m})
		}
	}
	if len(hits) == 0 {
		return nil
	}
	first := hits[0]
	lines := []string{
		fmt.Sprintf("Not run: weir has no shell, so it does not expand `%s`. A shell would pass the %d %s it matches; weir would pass the text `%s` itself.",
			first.g.text, len(first.matches), plural(len(first.matches), "path", "paths"), first.g.text),
	}
	lines = append(lines, fmt.Sprintf("If the command should get the pattern itself, quote it: '%s'.", first.g.text))
	total := 0
	for _, h := range hits {
		total += len(h.matches)
	}
	if total <= maxGlobSuggestion {
		text := input
		for i := len(hits) - 1; i >= 0; i-- { // last first, so earlier offsets stay valid
			quoted := make([]string, len(hits[i].matches))
			for j, m := range hits[i].matches {
				quoted[j] = quoteArgv([]string{m})
			}
			text = text[:hits[i].g.start] + strings.Join(quoted, " ") + text[hits[i].g.end:]
		}
		lines = append(lines, "To run it on those paths:", refuser{input: input, base: base}.call("run", suggestion{Command: text}))
	} else {
		lines = append(lines, "List them with the find tool, then pass the ones you need.")
	}
	return refusalOf("shell.glob", lines...)
}

func plural(n int, one, many string) string {
	if n == 1 {
		return one
	}
	return many
}

// parseCommandText parses a command string the way planCommand does: POSIX,
// with the bash grammar for a here-string.
func parseCommandText(input string) *syntax.File {
	file, err := syntax.NewParser(syntax.Variant(syntax.LangPOSIX)).Parse(strings.NewReader(input), "")
	if err != nil && strings.Contains(err.Error(), "herestring") {
		file, err = syntax.NewParser(syntax.Variant(syntax.LangBash)).Parse(strings.NewReader(input), "")
	}
	if err != nil {
		return nil
	}
	return file
}
