package main

import (
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"
)

// Config defines the whitelist and default behavior.
type Config struct {
	Commands map[string]CommandConfig
	AllowAny bool            // no allowlist: any command runs except those in Deny
	Deny     map[string]bool // never run, whatever else says

	Defaults      DefaultConfig
	FindDenyPaths []string // additional paths to reject in find tool
	Jobs          JobConfig
	Logs          LogStoreConfig // zero Root disables the log store
}

// JobConfig controls persisted, server-lifetime local job execution.
type JobConfig struct {
	Dir           string
	MaxConcurrent int
	LogBytes      int
	Retention     time.Duration
}

// CommandConfig is per-command settings.
type CommandConfig struct {
	Path           string
	Env            map[string]string
	MaxOutputLines int
	DefaultTimeout int
	Subcommands    []string // if non-empty, only these first-arg subcommands are allowed
}

// DefaultConfig holds global defaults.
type DefaultConfig struct {
	MaxOutputLines int
	MaxOutputBytes int
	MaxStreamBytes int
	MaxFindResults int
	Timeout        int

	// ViewLines and ViewBytes are the default response budget for run and
	// log_query when a log store can hold the rest. Zero means unset. They are
	// separate from MaxOutput* so a small response budget does not shrink find
	// results or job logs.
	ViewLines int
	ViewBytes int

	// SoftWait is how long run waits for a command before handing it over to a
	// job that keeps going. Zero means wait for the command to finish.
	SoftWait time.Duration
}

// shellNames are the shells weir does not run unless an operator lists one on
// purpose. The point is the habit: a shell hides the structure weir gives an
// agent (cwd, env, filters, stdin). It is not a security boundary, since an
// interpreter or a wrapper can still reach a shell.
var shellNames = map[string]bool{
	"sh": true, "bash": true, "zsh": true, "dash": true, "ash": true, "ksh": true,
	"mksh": true, "csh": true, "tcsh": true, "fish": true,
}

// multiCallBinaries run the program named by their first argument:
// `busybox sh` is sh. On systems where /bin/sh is busybox, it is the first way
// around the shell denial an agent finds.
var multiCallBinaries = map[string]bool{"busybox": true, "toybox": true}

// deniedApplet returns the program a multi-call binary was asked to run, and
// its arguments, when that program is denied. A denial of sh then holds for
// `busybox sh` as well.
func (c *Config) deniedApplet(basename string, args []string) (string, []string, bool) {
	if !multiCallBinaries[basename] || len(args) == 0 || strings.HasPrefix(args[0], "-") {
		return "", nil, false
	}
	applet := filepath.Base(args[0])
	if !c.Deny[applet] {
		return "", nil, false
	}
	return applet, append([]string{applet}, args[1:]...), true
}

// IsAllowed reports whether a command may run. A name that is denied never runs.
// Otherwise a name on the allowlist runs, and with no allowlist (AllowAny)
// anything else does too.
func (c *Config) IsAllowed(basename string) bool {
	if c.Deny[basename] {
		return false
	}
	if _, ok := c.Commands[basename]; ok {
		return true
	}
	return c.AllowAny
}

// Available is IsAllowed and, when nothing was listed, also installed. It is for
// advice (an interpreter to script with, a tool to search with) so weir never
// recommends what would fail.
func (c *Config) Available(basename string) bool {
	if !c.IsAllowed(basename) {
		return false
	}
	if _, listed := c.Commands[basename]; listed {
		return true
	}
	_, err := lookPath(basename)
	return err == nil
}

// DeniedNames lists what is denied, shells first-class, sorted.
func (c *Config) DeniedNames() []string {
	names := make([]string, 0, len(c.Deny))
	for name := range c.Deny {
		names = append(names, name)
	}
	sort.Strings(names)
	return names
}

// IsSubcommandAllowed checks whether the first argument is an allowed
// subcommand. Restricted commands intentionally use the canonical form
// "command subcommand [args...]"; flags before the subcommand are rejected.
func (c *Config) IsSubcommandAllowed(basename string, args []string) bool {
	if !c.IsAllowed(basename) {
		return false
	}
	cmd := c.Commands[basename] // zero when nothing was listed
	if len(cmd.Subcommands) == 0 {
		return true // no restriction
	}
	sub := findSubcommand(args)
	if sub == "" {
		return false // subcommands required and must be first
	}
	for _, allowed := range cmd.Subcommands {
		if allowed == sub {
			return true
		}
	}
	return false
}

// findSubcommand returns the first argument only when it is a subcommand.
// Flags before a restricted command's subcommand are intentionally unsupported.
func findSubcommand(args []string) string {
	if len(args) == 0 || (len(args[0]) > 0 && args[0][0] == '-') {
		return ""
	}
	return args[0]
}

// Resolve returns the full path for a command.
func (c *Config) Resolve(basename string) (string, error) {
	if !c.IsAllowed(basename) {
		return "", fmt.Errorf("command %q not in whitelist", basename)
	}
	cmd := c.Commands[basename]
	if cmd.Path != "" {
		if _, err := os.Stat(cmd.Path); err != nil {
			return "", fmt.Errorf("configured path %q: %w", cmd.Path, err)
		}
		return cmd.Path, nil
	}
	return lookPath(basename)
}

// ResolveFor finds the file to run for a command as the caller wrote it. A bare
// name is looked up on PATH. A word with a slash (`./apply.sh`, `bin/tool`,
// `/opt/x/run`) is a path, relative to the directory the command runs in, the
// way a shell treats it. The allowlist is by name either way, and a path set in
// the configuration for that name still decides which file runs.
func (c *Config) ResolveFor(command, dir string) (string, error) {
	if !strings.ContainsRune(command, '/') {
		return c.Resolve(command)
	}
	basename := filepath.Base(command)
	if !c.IsAllowed(basename) {
		return "", fmt.Errorf("command %q not in whitelist", basename)
	}
	if c.Commands[basename].Path != "" {
		return c.Resolve(basename)
	}
	p := command
	if !filepath.IsAbs(p) {
		p = filepath.Join(dir, p)
	}
	p, err := filepath.Abs(p) // relative to dir already, so it must not be resolved against dir again
	if err != nil {
		return "", err
	}
	info, err := os.Stat(p)
	if err != nil {
		return "", fmt.Errorf("%s: %w", command, err)
	}
	if info.IsDir() {
		return "", fmt.Errorf("%s is a directory, not a command", command)
	}
	return p, nil
}

// TimeoutFor returns the effective timeout for a command in seconds.
func (c *Config) TimeoutFor(basename string) int {
	if cmd, ok := c.Commands[basename]; ok && cmd.DefaultTimeout > 0 {
		return cmd.DefaultTimeout
	}
	return c.Defaults.Timeout
}

// MaxOutputFor returns the effective max output lines for a command.
func (c *Config) MaxOutputFor(basename string) int {
	if cmd, ok := c.Commands[basename]; ok && cmd.MaxOutputLines > 0 {
		return cmd.MaxOutputLines
	}
	return c.Defaults.MaxOutputLines
}

// EnvFor returns any extra env vars configured for a command.
func (c *Config) EnvFor(basename string) map[string]string {
	if cmd, ok := c.Commands[basename]; ok {
		return cmd.Env
	}
	return nil
}

func lookPath(name string) (string, error) {
	pathEnv := os.Getenv("PATH")
	for _, dir := range filepath.SplitList(pathEnv) {
		full := filepath.Join(dir, name)
		if info, err := os.Stat(full); err == nil && !info.IsDir() {
			return full, nil
		}
	}
	return "", fmt.Errorf("%q not found in PATH", name)
}

// readyMessage says which mode weir is in, so a person reading the log or a
// harness reading stderr is never left believing an allowlist protects them when
// there is none.
func readyMessage(cfg *Config) string {
	if cfg.AllowAny {
		return "any command except shells, no allowlist: " + strings.Join(cfg.DeniedNames(), " ") + " are denied"
	}
	return fmt.Sprintf("%d commands allowlisted", len(cfg.Commands))
}
