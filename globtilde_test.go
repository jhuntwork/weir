package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func globDir(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	for _, name := range []string{"a.go", "b.go", ".hidden.go", "notes.txt"} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte("x\n"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	return dir
}

// A glob that matches files would mean the files to a shell and the pattern to
// weir, so it is refused with the call that names the files.
func TestGlobThatMatchesIsRefusedWithTheExpandedCall(t *testing.T) {
	s := translationServer(t)
	dir := globDir(t)
	text, isErr := call(t, s, "run", map[string]any{"command": "ls *.go | wc -l", "cwd": dir})
	if !isErr {
		t.Fatalf("a matching glob should be refused: %q", text)
	}
	if !strings.Contains(text, `"command":"ls a.go b.go | wc -l"`) {
		t.Fatalf("the refusal should give the call with the files, not the hidden one: %q", text)
	}
	if !strings.Contains(text, "'*.go'") || strings.Index(text, "'*.go'") > strings.Index(text, "ls a.go") {
		t.Fatalf("the refusal should say how to pass the pattern itself: %q", text)
	}
}

// What a shell leaves alone runs: a quoted or escaped pattern, and a pattern
// that matches nothing, which a shell passes as written too.
func TestGlobsAShellWouldNotExpandStillRun(t *testing.T) {
	s := translationServer(t)
	dir := globDir(t)
	for _, command := range []string{
		`echo '*.go'`, `echo "*.go"`, `echo \*.go`, `echo *.rs`, `echo --include=*.c`, `echo [abc`,
	} {
		text, isErr := call(t, s, "run", map[string]any{"command": command, "cwd": dir})
		if isErr {
			t.Errorf("%s should run: %q", command, text)
		}
	}
}

func TestGlobMatchesSkipsDotFilesUnlessThePatternHasTheDot(t *testing.T) {
	dir := globDir(t)
	if got := globMatches("*.go", dir); strings.Join(got, " ") != "a.go b.go" {
		t.Fatalf("got %q", got)
	}
	if got := globMatches(".*.go", dir); strings.Join(got, " ") != ".hidden.go" {
		t.Fatalf("got %q", got)
	}
	if ref := globRefusal("ls [!a].go", dir, suggestion{}); ref == nil || !strings.Contains(ref.Message, `"command":"ls b.go"`) {
		t.Fatalf("a shell's [!...] should mean not: %v", ref)
	}
}

func TestJobStartRefusesAMatchingGlob(t *testing.T) {
	s := translationServer(t)
	dir := globDir(t)
	if _, err := s.jobs.Start("ls *.go", dir, nil, nil, "test"); err == nil || !strings.Contains(err.Error(), "a.go b.go") {
		t.Fatalf("job_start should refuse a matching glob with the files: %v", err)
	}
}

// A cd in an && chain is the cwd of the calls after it, never a call of its own.
func TestAndRefusalTurnsCdIntoCwd(t *testing.T) {
	_, ref := planCommand("mkdir -p out && cd out")
	if ref == nil {
		t.Fatal("should be refused")
	}
	if strings.Contains(ref.Message, `"command":"cd`) {
		t.Fatalf("the refusal must not suggest running cd: %s", ref.Message)
	}
	if !strings.Contains(ref.Message, `run {"command":"mkdir -p out"}`) || !strings.Contains(ref.Message, `"cwd":"out"`) {
		t.Fatalf("the refusal should run mkdir and say to pass cwd out: %s", ref.Message)
	}

	_, ref = planCommand("make && cd sub && make test | tail -n 5")
	if ref == nil {
		t.Fatal("should be refused")
	}
	if !strings.Contains(ref.Message, `run {"command":"make test","cwd":"sub","filters":[{"type":"tail","expr":"5"}]}`) {
		t.Fatalf("the call after cd should run in it, with its pipe as filters: %s", ref.Message)
	}
}

// A pipe into grep with an option the filter lacks is not "no filter for grep".
func TestPipeRefusalNamesTheOptionNotTheFilter(t *testing.T) {
	_, ref := planCommand("git log | grep -o fix")
	if ref == nil {
		t.Fatal("should be refused")
	}
	if strings.Contains(ref.Message, "no filter for `grep`") || !strings.Contains(ref.Message, "`grep -o fix` uses options weir's grep filter does not have") {
		t.Fatalf("got %s", ref.Message)
	}
	_, ref = planCommand("git log | awk '{print $1}'")
	if ref == nil || !strings.Contains(ref.Message, "Weir has no filter for `awk`") {
		t.Fatalf("got %v", ref)
	}
}

func TestGlobOptionValues(t *testing.T) {
	dir := globDir(t)
	for _, cmd := range []string{
		"rg pattern src -g *.go -m 3", "/bin/rg --glob *.go x", "rg --iglob *.go x",
		"find . -name *.go", "find . -iname *.go", "find . -path *.go",
		"grep --include *.go x", "grep --exclude *.go x", "fd -g *.go",
		"git diff -- *.go *.txt", "git ls-files -- *.go",
	} {
		if ref := globRefusal(cmd, dir, suggestion{}); ref != nil {
			t.Errorf("%s: %s", cmd, ref.Message)
		}
	}
	for _, cmd := range []string{"rg -g *.go x *.txt", "echo -g *.go", "rg x -- -g *.go", "git diff *.go", "git add -- *.go"} {
		if ref := globRefusal(cmd, dir, suggestion{}); ref == nil {
			t.Errorf("expected refusal for %s", cmd)
		}
	}
}
