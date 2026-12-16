package main

import (
	"fmt"
	"strings"
	"testing"
	"unicode/utf8"
)

func numbered(n int) string {
	var b strings.Builder
	for i := 1; i <= n; i++ {
		fmt.Fprintf(&b, "%d\n", i)
	}
	return b.String()
}

func TestBuildViewReturnsEverythingThatFits(t *testing.T) {
	v := buildView("a\nb\nc\n", 10, 0, "deadbeef")
	if v.Body != "a\nb\nc\n" || v.Omitted {
		t.Fatalf("view = %+v", v)
	}
}

func TestBuildViewKeepsHeadAndTailWithAnExactMarker(t *testing.T) {
	v := buildView(numbered(100), 9, 0, "deadbeef")
	if !v.Omitted {
		t.Fatal("expected omission")
	}
	// A third of 9 lines for the head, the rest for the tail.
	wantHead := "1\n2\n3\n"
	wantTail := "95\n96\n97\n98\n99\n100\n"
	if !strings.HasPrefix(v.Body, wantHead) || !strings.HasSuffix(v.Body, wantTail) {
		t.Fatalf("body = %q", v.Body)
	}
	if !strings.Contains(v.Body, `[... 91 lines omitted: log_query {"id":"deadbeef","lines":"4-94"}]`) {
		t.Fatalf("marker missing or wrong: %q", v.Body)
	}
}

func TestBuildViewShowsAFailureAtTheEnd(t *testing.T) {
	text := numbered(2000) + "ERROR: boom\n"
	v := buildView(text, 10, 0, "deadbeef")
	if !strings.HasSuffix(v.Body, "ERROR: boom\n") {
		t.Fatalf("the last line must be visible: %q", v.Body)
	}
}

func TestBuildViewStripsAnsiEscapes(t *testing.T) {
	v := buildView("\x1b[31mred\x1b[0m text\n\x1b]0;title\x07plain\n", 10, 0, "deadbeef")
	if v.Body != "red text\nplain\n" {
		t.Fatalf("body = %q", v.Body)
	}
}

func TestBuildViewCollapsesCarriageReturnProgress(t *testing.T) {
	v := buildView("10%\r50%\r100%\ndone\n", 10, 0, "deadbeef")
	if v.Body != "100%\ndone\n" {
		t.Fatalf("body = %q", v.Body)
	}
}

func TestBuildViewFoldsRepeatedLines(t *testing.T) {
	text := "start\n" + strings.Repeat("retrying\n", 200) + "end\n"
	v := buildView(text, 10, 0, "deadbeef")
	if v.Omitted {
		t.Fatalf("folding should make this fit: %q", v.Body)
	}
	if v.Body != "start\nretrying  [x200]\nend\n" {
		t.Fatalf("body = %q", v.Body)
	}
}

func TestBuildViewMarkerUsesLogLineNumbersAfterFolding(t *testing.T) {
	// 50 identical lines fold into one entry but still occupy log lines 2-51.
	text := "head\n" + strings.Repeat("same\n", 50) + numbered(20)
	v := buildView(text, 3, 0, "deadbeef")
	// head=1 entry, tail=2 entries (the last two numbers), omitted = log lines 2-69.
	if !strings.Contains(v.Body, `"lines":"2-69"`) {
		t.Fatalf("marker should count log lines, not folded entries: %q", v.Body)
	}
}

func TestBuildViewClipsHugeLinesToTheByteBudget(t *testing.T) {
	huge := func(c string) string { return strings.Repeat(c, 10000) }
	v := buildView(huge("a")+"\n"+huge("b")+"\n"+huge("c")+"\n", 10, 4096, "deadbeef")
	if len(v.Body) > 4096+300 {
		t.Fatalf("body is %d bytes for a 4096 byte budget", len(v.Body))
	}
	if !strings.Contains(v.Body, "[+") {
		t.Fatalf("clipped lines should say how much was cut: %q", v.Body[:200])
	}
}

func TestBuildViewNeverSplitsARune(t *testing.T) {
	line := strings.Repeat("é", 3000)
	v := buildView(line+"\n"+numbered(100), 5, 1500, "deadbeef")
	if !utf8.ValidString(v.Body) {
		t.Fatal("clipping produced invalid UTF-8")
	}
}

func TestBuildViewReportsStderrFromTheOmittedMiddle(t *testing.T) {
	var b strings.Builder
	for i := 1; i <= 100; i++ {
		if i == 50 {
			b.WriteString("[stderr] disk full\n")
			continue
		}
		fmt.Fprintf(&b, "%d\n", i)
	}
	v := buildView(b.String(), 9, 0, "deadbeef")
	joined := strings.Join(v.Notes, "\n")
	if !strings.Contains(joined, "50:") || !strings.Contains(joined, "disk full") {
		t.Fatalf("omitted stderr should be reported with its line number: %q", joined)
	}
}

func TestBuildViewDoesNotRepeatStderrAlreadyShown(t *testing.T) {
	v := buildView(numbered(100)+"[stderr] last words\n", 9, 0, "deadbeef")
	if len(v.Notes) != 0 {
		t.Fatalf("stderr in the visible tail should not be repeated: %v", v.Notes)
	}
}

func TestBuildViewBoundsOmittedStderrNotes(t *testing.T) {
	var b strings.Builder
	b.WriteString("start\n") // stderr is listed when it is hidden among stdout
	for i := 1; i <= 200; i++ {
		fmt.Fprintf(&b, "[stderr] warning %d\n", i)
	}
	v := buildView(b.String(), 6, 0, "deadbeef")
	shown := 0
	for _, n := range v.Notes {
		if strings.Contains(n, "warning") {
			shown++
		}
	}
	if shown == 0 || shown > maxOmittedStderrLines {
		t.Fatalf("shown %d omitted stderr lines, want 1..%d", shown, maxOmittedStderrLines)
	}
}

func TestBuildViewSingleLineBudget(t *testing.T) {
	v := buildView(numbered(10), 1, 0, "deadbeef")
	if !strings.HasPrefix(v.Body, "1\n") || !v.Omitted {
		t.Fatalf("body = %q", v.Body)
	}
}

// When the whole log is stderr, the view already is the stderr. Listing the
// omitted lines again as "stderr inside the omitted lines" is noise.
func TestBuildViewDoesNotListStderrWhenEverythingIsStderr(t *testing.T) {
	var b strings.Builder
	for i := 1; i <= 100; i++ {
		fmt.Fprintf(&b, "[stderr] %d\n", i)
	}
	v := buildView(b.String(), 9, 0, "deadbeef")
	if !v.Omitted {
		t.Fatal("expected omission")
	}
	if len(v.Notes) != 0 {
		t.Fatalf("an all-stderr log needs no note about omitted stderr: %v", v.Notes)
	}
}

func TestFilteredMarkerNamesExceededLimits(t *testing.T) {
	for _, tc := range []struct {
		lines, bytes int
		want         string
	}{
		{0, 30, "max_bytes"}, {3, 0, "max_lines"}, {3, 30, "max_lines and max_bytes"}, {100, 30, "max_bytes"}, {3, 10000, "max_lines"},
	} {
		body := buildViewMarked(numbered(20), tc.lines, tc.bytes, filteredMarker).Body
		if !strings.Contains(body, "increase "+tc.want+" to see more") {
			t.Errorf("limits %d/%d: %s", tc.lines, tc.bytes, body)
		}
	}
}
