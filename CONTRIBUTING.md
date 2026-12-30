# Contributing to Weir

Use Go 1.27 or later.

## Design principles

- Make it easy to inspect a result without rerunning a command. Show a
  useful first view and give the exact call to retrieve more.
- Translate familiar syntax when the meaning is clear. When refusing a
  request, explain why and suggest a concrete next step the agent can use
  without client-specific instructions.
- Keep commands running if logging or cleanup fails. Tell the caller when
  output could not be saved.
- Check whether a change reduces repeated work. Compare task correctness,
  tool calls and response sizes using the [measurement guide](docs/execution-reuse.md).

## Build

The root `main.go` handles version reporting and command selection.
[`internal/weir`](internal/weir) contains the MCP server, command execution,
storage and reporting. [`internal/dashboard`](internal/dashboard) contains
the local HTTP server and embedded page. [`internal/benchmark`](internal/benchmark)
compares ways to inspect command output. Tests live alongside each package.

```
go build -o weir .
gofmt -l .
go vet ./...
go test -race ./...
```

Weir has one dependency, [`mvdan.cc/sh/v3`](https://github.com/mvdan/sh) (BSD-3),
used only to parse command strings. It is pinned in `go.sum`.

## Releases

Use `weir --version` to see the same version reported by MCP initialization.
Go installs use the module version. Local builds can show a Go pseudo-version
or `0.0.0-dev` when version information is unavailable.

Choose a patch bump for fixes, a minor bump for new features, and a major
bump for breaking changes after 1.0. During 0.x, bump the minor version for
breaking changes and describe them in the release notes.

From the tested commit on main, create and push an annotated tag. For example:

```sh
git tag -a v0.4.0 -m "Release v0.4.0"
git push origin v0.4.0
```

Use a suffix like `-rc.1` for a GitHub prerelease. Omit build metadata so
the tag works with Go modules. Never move a published tag.

GitHub Actions uses the latest stable Go release to build binaries. The Go
version in `go.mod` sets the minimum supported version.

GitHub Actions runs the tests, checks the embedded version, and publishes
Linux and macOS archives for amd64 and arm64 with SHA-256 checksums and
generated notes. To rehearse locally on Linux, run
`bash scripts/release.sh v0.4.0-rc.1` with no existing `dist/` directory.
This only builds local artifacts.
