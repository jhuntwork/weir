package main

import (
	"fmt"
	"strings"
	"testing"
)

func numberedLines(n int) string {
	var b strings.Builder
	for i := 1; i <= n; i++ {
		fmt.Fprintf(&b, "line %d of the output\n", i)
	}
	return b.String()
}

// Whole when it fits. When it does not, the agent will ask for more anyway, so
// what it gets in the meantime is a digest, smaller than the ceiling for showing
// everything.
func TestWhatFitsComesBackWholeAndWhatDoesNotIsADigest(t *testing.T) {
	whole := buildView(numberedLines(100), 100, 6144, "deadbeef")
	if strings.Contains(whole.Body, "omitted") || strings.Count(whole.Body, "\n") != 100 {
		t.Fatalf("100 lines in a 100 line budget should come back whole:\n%.200s", whole.Body)
	}

	over := buildView(numberedLines(101), 100, 6144, "deadbeef")
	got := strings.Count(over.Body, "\n")
	if !strings.Contains(over.Body, "omitted") || got > 52 || got < 20 {
		t.Fatalf("101 lines should come back as a digest of about half the budget, got %d lines:\n%s", got, over.Body)
	}
	if !strings.HasPrefix(over.Body, "line 1 of the output\n") || !strings.HasSuffix(over.Body, "line 101 of the output\n") {
		t.Fatalf("the digest keeps the start and the end:\n%s", over.Body)
	}
}

func TestADigestHalvesTheByteBudgetToo(t *testing.T) {
	long := strings.Repeat("x", 200)
	var b strings.Builder
	for i := 0; i < 90; i++ { // 90 lines of 200 bytes: under the line cap, over the byte cap
		fmt.Fprintf(&b, "%03d %s\n", i, long)
	}
	v := buildView(b.String(), 100, 6144, "deadbeef")
	if len(v.Body) > 6144/2+400 {
		t.Fatalf("the digest is %d bytes for a 6144 byte ceiling", len(v.Body))
	}
}

// A small explicit budget is a limit, not a ceiling to halve again.
func TestASmallBudgetIsUsedAsGiven(t *testing.T) {
	v := buildView(numberedLines(50), 10, 4096, "deadbeef")
	got := strings.Count(v.Body, "\n")
	if got < 8 || got > 12 {
		t.Fatalf("a 10 line budget should give about 10 lines, got %d:\n%s", got, v.Body)
	}
}
