package main

import (
	"encoding/json"
	"fmt"
	"strings"
	"unicode/utf8"
)

// stderrFits reports whether stderr is within the response budget. Zero limits
// mean unlimited.
func stderrFits(stderr string, maxLines, maxBytes int) bool {
	if stderr == "" {
		return true
	}
	if maxLines > 0 && countLines(stderr) > maxLines {
		return false
	}
	return maxBytes <= 0 || len(stderr) <= maxBytes
}

// boundStderr keeps the newest stderr lines that fit the budget, since the
// failure is at the end, and says how many earlier lines were left out.
func boundStderr(stderr string, maxLines, maxBytes int) string {
	if stderrFits(stderr, maxLines, maxBytes) {
		return stderr
	}
	lines := strings.Split(strings.TrimRight(stderr, "\n"), "\n")
	clipAt := 0
	if maxBytes > 0 {
		clipAt = maxBytes / 4
		if clipAt < minClipBytes {
			clipAt = minClipBytes
		}
	}
	var kept []string
	used := 0
	for i := len(lines) - 1; i >= 0; i-- {
		line, _ := clipLine(cleanLine(lines[i]), clipAt)
		if maxLines > 0 && len(kept) >= maxLines {
			break
		}
		if maxBytes > 0 && len(kept) > 0 && used+len(line)+1 > maxBytes {
			break
		}
		kept = append(kept, line)
		used += len(line) + 1
	}
	for i, j := 0, len(kept)-1; i < j; i, j = i+1, j-1 {
		kept[i], kept[j] = kept[j], kept[i]
	}
	return fmt.Sprintf("[... %d earlier stderr lines omitted]\n%s\n", len(lines)-len(kept), strings.Join(kept, "\n"))
}

// filteredMarker is the omission marker for filtered output. The omitted line
// numbers belong to the filtered text, not to the stored log, so it names no
// range to fetch.
func filteredMarker(_, _, omitted int, limits string) string {
	return fmt.Sprintf("[... %d lines omitted from the filtered output; narrow the filters, or increase %s to see more]\n", omitted, limits)
}

func encodedLen(s string) int {
	b, _ := json.Marshal(s)
	return len(b)
}

func runeBoundary(s string, i int) int {
	for i < len(s) && !utf8.RuneStart(s[i]) {
		i++
	}
	return i
}

// fitWire makes sure a response can be sent. The wire limit applies to the
// JSON-encoded message, which is larger than the text when it holds quotes or
// control characters, so the encoding is measured. When the text is too large it
// keeps the start and the end and says where the rest is, so the log reference
// is never lost with it.
func fitWire(text, reference string) string {
	limit := maxSerializedResponseBytes - 4096 // room for the message around the text
	if encodedLen(text) <= limit {
		return text
	}
	note := "\n[... too large to send in one response; " + reference + " ...]\n"
	keep := len(text)
	for keep > 1024 {
		keep = keep * 3 / 4
		head := keep / 3
		tail := keep - head
		out := text[:runeBoundary(text, head)] + note + text[runeBoundary(text, len(text)-tail):]
		if encodedLen(out) <= limit {
			return out
		}
	}
	return text[:runeBoundary(text, 1024)] + note
}
