package weir

import (
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"
)

// Report reads existing files without starting an MCP server or opening a
// metrics collector (which would also apply retention).
func Report(argv []string, out, stderr io.Writer) error {
	var args reportArgs
	fs := flag.NewFlagSet("weir report", flag.ContinueOnError)
	fs.SetOutput(stderr)
	fs.StringVar(&args.Since, "since", "", "include records from this UTC date (YYYY-MM-DD)")
	fs.StringVar(&args.MetricsDir, "metrics", DefaultMetricsDir(), "daily metrics directory")
	fs.BoolVar(&args.BehaviorOnly, "behavior-only", false, "show aggregate behavior diagnostics only (skips transcripts unless specified)")
	fs.Func("transcripts", `transcript directory (default ~/.claude/projects for full reports, "" to skip)`, func(dir string) error {
		args.TranscriptsDir = &dir
		return nil
	})
	if err := fs.Parse(argv); err != nil {
		if err == flag.ErrHelp {
			return nil
		}
		return err
	}
	if args.MetricsDir == "" {
		return fmt.Errorf("a metrics directory is required")
	}
	if fs.NArg() != 0 {
		return fmt.Errorf("unexpected report argument %q", fs.Arg(0))
	}
	// Preserve the offline script's narrower default. Never scan additional
	// clients' transcripts implicitly when migrating a command line.
	if args.TranscriptsDir == nil && !args.BehaviorOnly {
		dir := ""
		if home, err := os.UserHomeDir(); err == nil {
			dir = filepath.Join(home, ".claude", "projects")
		}
		args.TranscriptsDir = &dir
	}
	if args.TranscriptsDir != nil {
		include := *args.TranscriptsDir != ""
		args.IncludeTranscripts = &include
	}
	warn := func(dir string) {
		if dir != "" {
			if info, err := os.Stat(dir); err != nil || !info.IsDir() {
				fmt.Fprintf(stderr, "Warning: missing directory %s\n", dir)
			}
		}
	}
	warn(args.MetricsDir)
	if args.TranscriptsDir != nil {
		warn(*args.TranscriptsDir)
	}
	text, err := buildReport(args, "")
	if err != nil {
		return err
	}
	_, err = io.WriteString(out, text)
	return err
}
