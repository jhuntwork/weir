package main

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"runtime/debug"
	"strconv"
	"strings"
	"time"
)

// Release builds set version with -ldflags. Go installs carry the module version.
var version string

func buildVersion() string {
	if version != "" {
		return version
	}
	if info, ok := debug.ReadBuildInfo(); ok && strings.HasPrefix(info.Main.Version, "v") {
		return strings.TrimPrefix(info.Main.Version, "v")
	}
	return "0.0.0-dev"
}

const (
	defaultMaxOutputBytes = 1 * 1024 * 1024
	defaultMaxStreamBytes = 32 * 1024 * 1024
	defaultMaxFindResults = 1000

	// Default response budget for run when a log backs the rest of the output.
	// Bytes are what cost an agent context, so they are the real limit. The line
	// cap only stops very short lines from running on: a 47 line, 2 KB output sent
	// an agent back for a line it had already been shown, which cost more than
	// showing it.
	defaultViewLines = 100
	defaultViewBytes = 6144

	// How long run waits before handing a command over to a job.
	defaultSoftWait = 20 * time.Second
)

func main() {
	if len(os.Args) == 2 && os.Args[1] == "--version" {
		fmt.Println(buildVersion())
		return
	}
	cfg, mCfg, err := loadFromArgs()
	if err != nil {
		fmt.Fprintf(os.Stderr, "[weir] %v\n", err)
		fmt.Fprintf(os.Stderr, "usage: weir --version | weir [--run-allow cmd1,cmd2:sub1;sub2] [--run-deny cmd1,cmd2] [--timeout 0] [--wait 20] [--max-lines 1000] [--max-bytes 1048576] [--max-stream-bytes 33554432] [--max-find-results 1000] [--find-deny /path1,/path2] [--metrics-dir path] [--metrics-retention 30d]\n")
		os.Exit(1)
	}

	metrics := openMetrics(mCfg.Dir, mCfg.Retention)
	defer func() {
		if metrics != nil {
			metrics.Close()
		}
	}()

	fmt.Fprintf(os.Stderr, "[weir] ready (%s)\n", readyMessage(cfg))
	server := NewServer(cfg, buildVersion(), metrics)
	if err := server.Serve(context.Background()); err != nil {
		fmt.Fprintf(os.Stderr, "[weir] error: %v\n", err)
		os.Exit(1)
	}
}

// openMetrics sets up telemetry. It is bookkeeping, so a directory that cannot
// be used switches it off with a warning and never stops weir from starting.
func openMetrics(dir string, retention time.Duration) *MetricsCollector {
	mc, err := NewMetricsCollector(dir, retention)
	if err != nil {
		fmt.Fprintf(os.Stderr, "[weir] telemetry is off: %v\n", err)
		return nil
	}
	return mc
}

type metricsConfig struct {
	Dir       string
	Retention time.Duration
}

func defaultJobsDir() string {
	if dir := os.Getenv("XDG_STATE_HOME"); dir != "" {
		return filepath.Join(dir, "weir", "jobs")
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return ""
	}
	return filepath.Join(home, ".local", "state", "weir", "jobs")
}

func defaultMetricsDir() string {
	if dir := os.Getenv("XDG_DATA_HOME"); dir != "" {
		return filepath.Join(dir, "weir", "metrics")
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return ""
	}
	return filepath.Join(home, ".local", "share", "weir", "metrics")
}

func parseNonNegativeInt(value, flag string) (int, error) {
	n, err := strconv.Atoi(value)
	if err != nil || n < 0 {
		return 0, fmt.Errorf("%s must be a non-negative number", flag)
	}
	return n, nil
}

func defaultLogDir() string {
	if dir := os.Getenv("XDG_STATE_HOME"); dir != "" {
		return filepath.Join(dir, "weir", "logs")
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return ""
	}
	return filepath.Join(home, ".local", "state", "weir", "logs")
}

func loadFromArgs() (*Config, *metricsConfig, error) {
	return parseArgs(os.Args[1:])
}

func parseArgs(args []string) (*Config, *metricsConfig, error) {
	var allowList string
	var denyList string
	var findDenyPaths string
	timeout := 0 // no limit: a slow command is handed over to a job, never killed
	softWait := defaultSoftWait
	maxLines := 1000
	maxBytes := defaultMaxOutputBytes
	maxStreamBytes := defaultMaxStreamBytes
	maxFindResults := defaultMaxFindResults
	metricsDir := defaultMetricsDir()
	metricsRetention := 30 * 24 * time.Hour
	logDir := defaultLogDir()
	logBudget := 0
	maxLinesSet, maxBytesSet := false, false

	for i := 0; i < len(args); i++ {
		flag := args[i]
		next := func() (string, error) {
			if i+1 >= len(args) {
				return "", fmt.Errorf("%s requires a value", flag)
			}
			i++
			return args[i], nil
		}

		switch flag {
		case "--run-allow":
			value, err := next()
			if err != nil {
				return nil, nil, err
			}
			allowList = value
		case "--run-deny":
			value, err := next()
			if err != nil {
				return nil, nil, err
			}
			denyList = value
		case "--find-deny":
			value, err := next()
			if err != nil {
				return nil, nil, err
			}
			findDenyPaths = value
		case "--timeout", "--max-lines", "--max-bytes", "--max-stream-bytes", "--max-find-results", "--log-budget", "--wait":
			value, err := next()
			if err != nil {
				return nil, nil, err
			}
			n, err := parseNonNegativeInt(value, flag)
			if err != nil {
				return nil, nil, err
			}
			switch flag {
			case "--timeout":
				timeout = n
			case "--wait":
				softWait = time.Duration(n) * time.Second
			case "--max-lines":
				maxLines = n
				maxLinesSet = true
			case "--max-bytes":
				maxBytes = n
				maxBytesSet = true
			case "--max-stream-bytes":
				maxStreamBytes = n
			case "--max-find-results":
				maxFindResults = n
			case "--log-budget":
				logBudget = n
			}
		case "--log-dir":
			value, err := next()
			if err != nil {
				return nil, nil, err
			}
			logDir = value
		case "--metrics-dir":
			value, err := next()
			if err != nil {
				return nil, nil, err
			}
			metricsDir = value
		case "--metrics-retention":
			value, err := next()
			if err != nil {
				return nil, nil, err
			}
			dur, err := parseRetention(value)
			if err != nil {
				return nil, nil, fmt.Errorf("--metrics-retention: %w", err)
			}
			metricsRetention = dur
		default:
			return nil, nil, fmt.Errorf("unknown argument: %s", flag)
		}
	}

	cfg := &Config{
		Commands: make(map[string]CommandConfig),
		AllowAny: allowList == "", // no allowlist: any command runs except the denied ones
		Deny:     make(map[string]bool),
		Defaults: DefaultConfig{
			MaxOutputLines: maxLines,
			MaxOutputBytes: maxBytes,
			MaxStreamBytes: maxStreamBytes,
			MaxFindResults: maxFindResults,
			Timeout:        timeout,
			SoftWait:       softWait,
		},
		Jobs: JobConfig{Dir: defaultJobsDir(), MaxConcurrent: 2, LogBytes: maxBytes, Retention: 7 * 24 * time.Hour},
	}
	if logDir != "" && logDir != "off" {
		cfg.Logs = LogStoreConfig{Root: logDir, BudgetBytes: int64(logBudget)}
		// With a log behind every response, the default budget can be small.
		// An explicit --max-lines or --max-bytes keeps its meaning.
		if !maxLinesSet {
			cfg.Defaults.ViewLines = defaultViewLines
		}
		if !maxBytesSet {
			cfg.Defaults.ViewBytes = defaultViewBytes
		}
	}
	for _, entry := range strings.Split(allowList, ",") {
		entry = strings.TrimSpace(entry)
		if entry == "" {
			continue
		}
		if colonIdx := strings.IndexByte(entry, ':'); colonIdx > 0 {
			name := entry[:colonIdx]
			subs := strings.Split(entry[colonIdx+1:], ";")
			var subcommands []string
			for _, subcommand := range subs {
				subcommand = strings.TrimSpace(subcommand)
				if subcommand != "" {
					subcommands = append(subcommands, subcommand)
				}
			}
			cfg.Commands[name] = CommandConfig{Subcommands: subcommands}
		} else {
			cfg.Commands[entry] = CommandConfig{}
		}
	}
	// Shells are denied unless an operator listed one on purpose. --run-deny adds
	// to that, and a denied name never runs even if it is also allowed.
	for name := range shellNames {
		if _, listed := cfg.Commands[name]; !listed {
			cfg.Deny[name] = true
		}
	}
	for _, name := range strings.Split(denyList, ",") {
		if name = strings.TrimSpace(name); name != "" {
			cfg.Deny[name] = true
		}
	}
	if findDenyPaths != "" {
		for _, path := range strings.Split(findDenyPaths, ",") {
			path = strings.TrimSpace(path)
			if path != "" {
				cfg.FindDenyPaths = append(cfg.FindDenyPaths, path)
			}
		}
	}

	return cfg, &metricsConfig{Dir: metricsDir, Retention: metricsRetention}, nil
}

// parseRetention parses a duration string like "30d", "7d", "24h".
func parseRetention(s string) (time.Duration, error) {
	if len(s) < 2 {
		return 0, fmt.Errorf("too short, use e.g. '30d' or '24h'")
	}
	unit := s[len(s)-1]
	numStr := s[:len(s)-1]
	n := 0
	for _, c := range numStr {
		if c < '0' || c > '9' {
			return 0, fmt.Errorf("invalid number in %q", s)
		}
		n = n*10 + int(c-'0')
	}
	switch unit {
	case 'h':
		return time.Duration(n) * time.Hour, nil
	case 'd':
		return time.Duration(n) * 24 * time.Hour, nil
	case 'w':
		return time.Duration(n) * 7 * 24 * time.Hour, nil
	default:
		return 0, fmt.Errorf("unknown unit %q (use h, d, or w)", string(unit))
	}
}
