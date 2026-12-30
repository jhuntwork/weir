package benchmark

import (
	"encoding/csv"
	"io"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"
)

func TestFlags(t *testing.T) {
	for _, args := range [][]string{{"--trials", "0"}, {"--trials", "-1"}, {"unexpected"}, {"--fixture", "-1"}} {
		if err := Run(args, io.Discard); err == nil {
			t.Errorf("accepted %v", args)
		}
	}
	if err := Run([]string{"--help"}, io.Discard); err != nil {
		t.Fatal(err)
	}
}

func TestMedian(t *testing.T) {
	for _, d := range [][]time.Duration{{3 * time.Millisecond, time.Millisecond}, {time.Millisecond, 3 * time.Millisecond, 2 * time.Millisecond}} {
		if got := medianMS(d); got != 2 {
			t.Errorf("got %f ms", got)
		}
	}
}

func TestBenchmarkCLI(t *testing.T) {
	if testing.Short() {
		t.Skip("builds and executes the CLI")
	}
	dir := t.TempDir()
	binary := filepath.Join(dir, "weir with spaces")
	if output, err := exec.Command("go", "build", "-o", binary, "../..").CombinedOutput(); err != nil {
		t.Fatalf("%v: %s", err, output)
	}
	cmd := exec.Command(binary, "benchmark", "--trials", "1")
	cmd.Dir = dir
	cmd.Env = append(cmd.Environ(), "TMPDIR="+dir)
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("%v: %s", err, out)
	}
	rows, err := csv.NewReader(strings.NewReader(string(out))).ReadAll()
	if err != nil || len(rows) != 7 || len(rows[0]) != 7 {
		t.Fatalf("invalid CSV: %v %s", err, out)
	}
	for i, row := range rows[1:] {
		if row[1] != []string{"rerun", "saved", "weir"}[i%3] || row[2] != []string{"3", "1", "1"}[i%3] {
			t.Fatalf("unexpected result: %v", row)
		}
		text, err := strconv.Atoi(row[5])
		if err != nil || text <= 0 {
			t.Fatalf("missing response size: %v", row)
		}
		if row[1] == "weir" {
			wire, err := strconv.Atoi(row[6])
			if err != nil || wire <= text {
				t.Fatalf("invalid wire bytes: %v", row)
			}
		} else if row[6] != "" {
			t.Fatalf("unexpected shell framing: %v", row)
		}
	}
}
