package main

import (
	"fmt"
	"os"
	"runtime/debug"
	"strings"

	"github.com/jhuntwork/weir/internal/benchmark"
	"github.com/jhuntwork/weir/internal/dashboard"
	"github.com/jhuntwork/weir/internal/weir"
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

func main() {
	var err error
	switch {
	case len(os.Args) > 1 && os.Args[1] == "report":
		err = weir.Report(os.Args[2:], os.Stdout, os.Stderr)
	case len(os.Args) > 1 && os.Args[1] == "benchmark":
		err = benchmark.Run(os.Args[2:], os.Stdout)
	case len(os.Args) > 1 && os.Args[1] == "dashboard":
		err = dashboard.Run(os.Args[2:])
	case len(os.Args) == 2 && os.Args[1] == "--version":
		fmt.Println(buildVersion())
	default:
		err = weir.Run(buildVersion())
	}
	if err != nil {
		fmt.Fprintln(os.Stderr, "[weir]", err)
		os.Exit(1)
	}
}
