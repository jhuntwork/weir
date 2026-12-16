package main

import (
	"fmt"
	"regexp"
	"strings"
	"unicode/utf8"
)

const (
	maxOmittedStderrLines = 10
	maxNoteLineBytes      = 200
	minClipBytes          = 64
	foldThreshold         = 3 // runs of at least this many identical lines are folded
)

// view is the bounded form of a stored log that run returns to the caller.
type view struct {
	Body    string   // head, an omission marker, then tail
	Omitted bool     // lines were left out of the middle
	Clipped int      // lines cut short to respect the byte budget
	Notes   []string // facts the caller should see, such as omitted stderr
}

var ansiPattern = regexp.MustCompile(`\x1b\[[0-9;?]*[ -/]*[@-~]|\x1b\][^\x07\x1b]*(?:\x07|\x1b\\)`)

// cleanLine removes terminal control sequences and keeps only the final
// rewrite of a line drawn with carriage returns (progress bars).
func cleanLine(s string) string {
	if strings.IndexByte(s, 0x1b) >= 0 {
		s = ansiPattern.ReplaceAllString(s, "")
	}
	if strings.IndexByte(s, '\r') >= 0 {
		parts := strings.Split(s, "\r")
		s = ""
		for i := len(parts) - 1; i >= 0; i-- {
			if parts[i] != "" {
				s = parts[i]
				break
			}
		}
	}
	return s
}

// viewEntry is one displayed line. A folded run of identical lines is one
// entry that still remembers which log lines it covers.
type viewEntry struct {
	text        string
	first, last int // log line numbers, 1-based
	count       int
}

func buildEntries(lines []string) []viewEntry {
	var runs []viewEntry
	for i, raw := range lines {
		n := i + 1
		text := cleanLine(raw)
		if k := len(runs) - 1; k >= 0 && text != "" && runs[k].text == text {
			runs[k].last = n
			runs[k].count++
			continue
		}
		runs = append(runs, viewEntry{text: text, first: n, last: n, count: 1})
	}
	// Short runs are not worth folding. Expand them back into single lines.
	entries := make([]viewEntry, 0, len(runs))
	for _, r := range runs {
		if r.count > 1 && r.count < foldThreshold {
			for n := r.first; n <= r.last; n++ {
				entries = append(entries, viewEntry{text: r.text, first: n, last: n, count: 1})
			}
			continue
		}
		entries = append(entries, r)
	}
	return entries
}

func clipLine(s string, limit int) (string, bool) {
	if limit <= 0 || len(s) <= limit {
		return s, false
	}
	cut := limit
	for cut > 0 && !utf8.RuneStart(s[cut]) {
		cut--
	}
	return fmt.Sprintf("%s [+%d bytes]", s[:cut], len(s)-cut), true
}

func (e viewEntry) render(clipAt int) (string, bool) {
	text, clipped := clipLine(e.text, clipAt)
	if e.count >= foldThreshold {
		text += fmt.Sprintf("  [x%d]", e.count)
	}
	return text, clipped
}

// buildView shapes stored log text for a response. maxLines and maxBytes are
// the response budget (0 means no limit). Everything is returned when it fits.
// Otherwise the view keeps the start (a third of the lines) and the end (the
// rest), because failures usually sit at the end, and says exactly how to read
// the omitted lines.
func buildView(logText string, maxLines, maxBytes int, id string) view {
	return buildViewMarked(logText, maxLines, maxBytes, func(first, last, omitted int, limits string) string {
		return fmt.Sprintf("[... %d lines omitted: log_query {\"id\":%q,\"lines\":\"%d-%d\"}]\n", omitted, id, first, last)
	})
}

// buildViewMarked is buildView with the omission marker supplied by the caller,
// which receives the first and last omitted line numbers and how many lines were
// omitted, plus the limits exceeded. A view of filtered output cannot point at line numbers of the raw
// log, so it says something else.
func buildViewMarked(logText string, maxLines, maxBytes int, marker func(first, last, omitted int, limits string) string) view {
	var v view
	logText = strings.TrimSuffix(logText, "\n")
	if logText == "" {
		return v
	}
	entries := buildEntries(strings.Split(logText, "\n"))

	clipAt := 0
	if maxBytes > 0 {
		clipAt = maxBytes / 4
		if clipAt < minClipBytes {
			clipAt = minClipBytes
		}
	}
	rendered := make([]string, len(entries))
	clipped := make([]bool, len(entries))
	total := 0
	for i, e := range entries {
		rendered[i], clipped[i] = e.render(clipAt)
		total += len(rendered[i]) + 1
	}

	var limits []string
	if maxLines > 0 && len(entries) > maxLines {
		limits = append(limits, "max_lines")
	}
	if maxBytes > 0 && total > maxBytes {
		limits = append(limits, "max_bytes")
	}
	if len(limits) == 0 {
		v.Body = strings.Join(rendered, "\n") + "\n"
		for _, c := range clipped {
			if c {
				v.Clipped++
			}
		}
		v.Notes = clippedNote(v.Notes, v.Clipped)
		return v
	}

	// The output does not fit, so the agent will most likely ask for more. What
	// it gets meanwhile is a digest of half the budget, not the whole of it: the
	// budget is the ceiling for showing everything, and a long run of noise
	// followed by a failure is what this case usually is. A small budget is a
	// limit someone chose, so it is used as given.
	digestLines, digestBytes := maxLines, maxBytes
	if digestLines >= 20 {
		digestLines /= 2
	}
	if digestBytes >= 2048 {
		digestBytes /= 2
	}

	headLines, tailLines := len(entries), len(entries)
	if digestLines > 0 {
		headLines = digestLines / 3
		if headLines < 1 {
			headLines = 1
		}
		tailLines = digestLines - headLines
	}
	headBytes, tailBytes := 0, 0
	if digestBytes > 0 {
		headBytes = digestBytes / 3
		tailBytes = digestBytes - headBytes
	}

	headEnd, used := 0, 0
	for headEnd < len(entries) && headEnd < headLines {
		cost := len(rendered[headEnd]) + 1
		if headBytes > 0 && used+cost > headBytes && headEnd > 0 {
			break
		}
		used += cost
		headEnd++
	}
	tailStart, used := len(entries), 0
	for tailStart > headEnd && len(entries)-tailStart < tailLines {
		cost := len(rendered[tailStart-1]) + 1
		if tailBytes > 0 && used+cost > tailBytes && tailStart < len(entries) {
			break
		}
		used += cost
		tailStart--
	}

	var b strings.Builder
	for i := 0; i < headEnd; i++ {
		b.WriteString(rendered[i])
		b.WriteByte('\n')
		if clipped[i] {
			v.Clipped++
		}
	}
	if tailStart > headEnd {
		first, last := entries[headEnd].first, entries[tailStart-1].last
		b.WriteString(marker(first, last, last-first+1, strings.Join(limits, " and ")))
		v.Omitted = true
		if hasStdoutEntry(entries) {
			v.Notes = omittedStderr(entries[headEnd:tailStart])
		}
	}
	for i := tailStart; i < len(entries); i++ {
		b.WriteString(rendered[i])
		b.WriteByte('\n')
		if clipped[i] {
			v.Clipped++
		}
	}
	v.Notes = clippedNote(v.Notes, v.Clipped)
	v.Body = b.String()
	return v
}

func clippedNote(notes []string, clipped int) []string {
	if clipped == 0 {
		return notes
	}
	return append(notes, fmt.Sprintf("%d long lines were clipped; read them whole with log_query and a lines range", clipped))
}

// hasStdoutEntry reports whether the log holds any stdout. Omitted stderr is
// worth listing when it is hidden among stdout. When the whole log is stderr,
// the view already is the stderr.
func hasStdoutEntry(entries []viewEntry) bool {
	for _, e := range entries {
		if !strings.HasPrefix(e.text, stderrPrefix) {
			return true
		}
	}
	return false
}

// omittedStderr lists stderr lines that fall inside the omitted region, so an
// error message in the middle of a long run is not lost.
func omittedStderr(omitted []viewEntry) []string {
	var found []viewEntry
	count := 0
	for _, e := range omitted {
		if strings.HasPrefix(e.text, stderrPrefix) {
			count += e.count
			if len(found) < maxOmittedStderrLines {
				found = append(found, e)
			}
		}
	}
	if count == 0 {
		return nil
	}
	notes := []string{fmt.Sprintf("stderr inside the omitted lines (showing %d of %d):", len(found), count)}
	for _, e := range found {
		text, _ := clipLine(strings.TrimPrefix(e.text, stderrPrefix), maxNoteLineBytes)
		line := fmt.Sprintf("  %d: %s", e.first, text)
		if e.count > 1 {
			line += fmt.Sprintf("  [x%d]", e.count)
		}
		notes = append(notes, line)
	}
	return notes
}
