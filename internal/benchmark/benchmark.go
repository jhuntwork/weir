// Package benchmark compares three ways of inspecting the same output.
package benchmark

import (
	"bufio"
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"math"
	"math/rand/v2"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"time"
)

// Run executes a fixed workload. No user-supplied command reaches the shell.
func Run(args []string, out io.Writer) error {
	// The benchmark invokes its own binary as the producer in all three arms.
	if len(args) == 2 && args[0] == "--fixture" && (args[1] == "0" || args[1] == "200") {
		work := 0
		if args[1] == "200" {
			work = 200
		}
		return produce(out, work)
	}
	flags := flag.NewFlagSet("weir benchmark", flag.ContinueOnError)
	trials := flags.Int("trials", 5, "repetitions per workload and method")
	if err := flags.Parse(args); err != nil {
		if err == flag.ErrHelp {
			return nil
		}
		return err
	}
	if flags.NArg() != 0 || *trials < 1 {
		return fmt.Errorf("usage: weir benchmark [--trials positive-integer]")
	}
	binary, err := os.Executable()
	if err != nil {
		return err
	}
	rng := rand.New(rand.NewPCG(42, 1))
	methods := []string{"rerun", "saved", "weir"}
	if _, err := fmt.Fprintln(out, "work,arm,starts,wall_ms,cpu_ms,response_text_bytes,mcp_reply_bytes"); err != nil {
		return err
	}
	for _, work := range []int{0, 200} {
		samples := make(map[string][]sample)
		for range *trials {
			var reference [3]string
			for i, index := range rng.Perm(len(methods)) {
				arm := methods[index]
				result, err := trial(binary, arm, work)
				if err != nil {
					return fmt.Errorf("%s (work=%d): %w", arm, work, err)
				}
				if i == 0 {
					reference = result.views
				} else if result.views != reference {
					return fmt.Errorf("requested views differ for work=%d", work)
				}
				result.views = [3]string{}
				samples[arm] = append(samples[arm], result)
			}
		}
		for _, arm := range methods {
			var wall, cpu []time.Duration
			for _, r := range samples[arm] {
				wall = append(wall, r.wall)
				cpu = append(cpu, r.cpu)
			}
			r := samples[arm][0]
			wire := ""
			if arm == "weir" {
				wire = fmt.Sprint(r.wire)
			}
			if _, err := fmt.Fprintf(out, "%d,%s,%d,%.1f,%.1f,%d,%s\n", work, arm, r.starts, medianMS(wall), medianMS(cpu), r.text, wire); err != nil {
				return err
			}
		}
	}
	return nil
}

func medianMS(d []time.Duration) float64 {
	slices.Sort(d)
	return float64(d[(len(d)-1)/2]+d[len(d)/2]) / 2 / float64(time.Millisecond)
}

func produce(out io.Writer, work int) error {
	// Count actual starts independently of command success and output.
	marker, err := os.CreateTemp("starts", "producer-")
	if err != nil {
		return err
	}
	if err := marker.Close(); err != nil {
		return err
	}
	w := bufio.NewWriter(out)
	for i := 1; i <= 10000; i++ {
		var value float64
		for j := range work {
			value += math.Sqrt(float64(i + j))
		}
		fmt.Fprintf(w, "%05d %.4f\n", i, value)
	}
	return w.Flush()
}

type sample struct {
	views              [3]string
	wall, cpu          time.Duration
	starts, text, wire int
}

func trial(binary, arm string, work int) (sample, error) {
	var s sample
	dir, err := os.MkdirTemp("", "weir-benchmark-")
	if err != nil {
		return s, err
	}
	defer os.RemoveAll(dir)
	if err := os.Mkdir(filepath.Join(dir, "starts"), 0700); err != nil {
		return s, err
	}
	if err := os.Symlink(binary, filepath.Join(dir, "weir")); err != nil {
		return s, err
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	command := fmt.Sprintf("./weir benchmark --fixture %d", work)
	if arm == "weir" {
		err = s.inspectLogs(ctx, binary, dir, command)
	} else {
		err = s.inspectShell(ctx, dir, command, arm == "saved")
	}
	if err != nil {
		return s, err
	}
	starts, err := os.ReadDir(filepath.Join(dir, "starts"))
	if err != nil {
		return s, err
	}
	s.starts = len(starts)
	want := 1
	if arm == "rerun" {
		want = 3
	}
	if s.starts != want {
		return s, fmt.Errorf("expected %d producer starts, got %d", want, s.starts)
	}
	return s, nil
}

func (s *sample) inspectShell(ctx context.Context, dir, command string, save bool) error {
	start := time.Now()
	for i, selector := range []string{"tail -n 60", "grep -n '^00513 '", "sed -n '512,514p'"} {
		script := command + " | " + selector
		if save {
			script = selector + " < saved"
			if i == 0 {
				script = command + " > saved && " + script
			}
		}
		cmd := exec.CommandContext(ctx, "sh", "-c", script)
		cmd.Dir = dir
		data, err := cmd.Output()
		if err != nil {
			return fmt.Errorf("%s: %w", selector, err)
		}
		s.cpu += cmd.ProcessState.UserTime() + cmd.ProcessState.SystemTime()
		s.text += len(data)
		s.views[i] = string(data)
	}
	s.wall = time.Since(start)
	return nil
}

var logReference = regexp.MustCompile(`full_output=log_query \{"id":"([0-9a-f]{8})"`)

// Use a real stdio server so measurements include the log store, protocol
// framing and tool dispatch. Keep its state outside the user's directories.
func (s *sample) inspectLogs(ctx context.Context, binary, dir, command string) error {
	cmd := exec.CommandContext(ctx, binary, "--metrics-dir", "metrics", "--log-dir", "logs")
	cmd.Dir = dir
	cmd.Env = append(cmd.Environ(), "XDG_STATE_HOME="+dir, "XDG_DATA_HOME="+dir)
	in, err := cmd.StdinPipe()
	if err != nil {
		return err
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return err
	}
	if err = cmd.Start(); err != nil {
		return err
	}
	defer func() {
		if cmd.ProcessState == nil {
			in.Close()
			cmd.Process.Kill()
			cmd.Wait()
		}
	}()
	writer := json.NewEncoder(in)
	reader := bufio.NewReader(stdout)
	request := func(id int, method string, params any) ([]byte, error) {
		if err := writer.Encode(map[string]any{"jsonrpc": "2.0", "id": id, "method": method, "params": params}); err != nil {
			return nil, err
		}
		return reader.ReadBytes('\n')
	}
	init, err := request(1, "initialize", map[string]any{"protocolVersion": "2025-06-18", "capabilities": map[string]any{}, "clientInfo": map[string]string{"name": "reuse-benchmark", "version": "1"}})
	if err != nil {
		return err
	}
	var hello struct{ Result json.RawMessage }
	if json.Unmarshal(init, &hello) != nil || hello.Result == nil {
		return fmt.Errorf("MCP initialization failed: %s", init)
	}
	if err := writer.Encode(map[string]string{"jsonrpc": "2.0", "method": "notifications/initialized"}); err != nil {
		return err
	}
	call := func(i int, name string, args map[string]any) error {
		data, err := request(i+2, "tools/call", map[string]any{"name": name, "arguments": args})
		if err != nil {
			return err
		}
		var reply struct {
			Result struct {
				IsError bool
				Content []struct{ Text string }
			}
		}
		if err := json.Unmarshal(data, &reply); err != nil {
			return err
		}
		if reply.Result.IsError || len(reply.Result.Content) != 1 {
			return fmt.Errorf("%s failed: %s", name, data)
		}
		text := reply.Result.Content[0].Text
		s.wire += len(data)
		s.text += len(text)
		s.views[i] = text
		return nil
	}
	start := time.Now()
	if err := call(0, "run", map[string]any{"command": command, "filters": []map[string]string{{"type": "tail", "expr": "60"}}}); err != nil {
		return err
	}
	// The first call includes a log reference following the requested view.
	ref := logReference.FindStringSubmatch(s.views[0])
	if ref == nil {
		return fmt.Errorf("missing log reference")
	}

	if err := call(1, "log_query", map[string]any{"id": ref[1], "grep": "^00513 "}); err != nil {
		return err
	}
	if err := call(2, "log_query", map[string]any{"id": ref[1], "lines": "512-514"}); err != nil {
		return err
	}
	s.wall = time.Since(start)
	for i, text := range s.views {
		s.views[i], _, _ = strings.Cut(text, "\n---\n")
	}
	in.Close()
	if err := cmd.Wait(); err != nil {
		return err
	}
	s.cpu = cmd.ProcessState.UserTime() + cmd.ProcessState.SystemTime()
	return verifyWire(dir, s.wire)
}

func verifyWire(dir string, want int) error {
	paths, err := filepath.Glob(filepath.Join(dir, "metrics", "*.jsonl"))
	if err != nil {
		return err
	}
	total := 0
	for _, path := range paths {
		data, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		for line := range strings.Lines(string(data)) {
			var row struct {
				Bytes int `json:"wire_bytes"`
			}
			if err := json.Unmarshal([]byte(line), &row); err != nil {
				return err
			}
			total += row.Bytes
		}
	}
	if total != want {
		return fmt.Errorf("wire telemetry mismatch: %d vs %d", total, want)
	}
	return nil
}
