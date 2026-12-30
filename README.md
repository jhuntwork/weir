# Weir

**Run once. Inspect many times.**

Weir is a [Model Context Protocol](https://modelcontextprotocol.io) (MCP)
server that lets AI agents run commands and search the output later.
An agent can ask for the last 60 lines of a test run, then look up the first
failure without running the tests again.

By default, Weir shows the start and end of long results and saves the output
locally. Commands still running after 20 seconds become jobs the agent can
check or cancel.

[Install](#install) · [Connect a client](#connect-a-client) · [Example](#inspect-a-test-run) · [Dashboard](#local-dashboard) · [Reference](#reference)

[![Weir dashboard showing execution reuse, response cost and output reduction](docs/dashboard.png)](#local-dashboard)

*Local dashboard with 24 hours of sample data.*

> [!CAUTION]
> **Weir is not a sandbox.** It denies common shells by default, but other
> programs can still run arbitrary code. Use it only with agents you trust.
> Logs can contain secrets and metrics include command arguments. Review
> [command restrictions](docs/configuration.md#security-boundaries) and
> [storage and retention](docs/storage.md) before handling sensitive data.

## Install

Download a [release](https://github.com/jhuntwork/weir/releases/latest)
for Linux or macOS (amd64 or arm64), or install with Go 1.27 or later.

```sh
go install github.com/jhuntwork/weir@latest
```

Go installs the binary in `GOBIN` if set, otherwise in `$(go env GOPATH)/bin`
(usually `~/go/bin`). Make sure your client can find `weir` on its `PATH`,
or use the full path to the binary when adding the server.

```sh
weir --version
```

## Connect a client

Choose your client below. The first command registers Weir once. The second
starts a session with the built-in shell disabled so the agent uses Weir
for commands.

### Claude Code

```sh
claude mcp add --scope user weir -- weir
claude --disallowedTools "Bash Monitor"
```

### Codex

```sh
codex mcp add weir -- weir
codex --disable shell_tool
```

### Pi

```sh
pi mcp add weir --exposure direct -- weir
pi --tools read,edit,write,'mcp__weir__*'
```

See [client setup](docs/clients.md) for persistent settings, connection
checks and other MCP clients. To customize Weir, pass [server flags](docs/configuration.md#flags)
after the final `weir` in the registration command.

## Inspect a test run

Try this prompt in a Go project.

> Run the tests with Weir and show me the last 60 lines. If anything failed,
> search the saved output for FAIL and show three lines of context.

The agent starts with the `run` MCP tool.

```json
{"command":"go test ./... | tail -60"}
```

Weir runs `go test ./...` directly and applies `tail` to the result it shows
the agent. Earlier lines remain available in the [stored log](docs/storage.md#stored-output-on-disk).
The response includes a log ID and the exit code from `go test`.

The agent then calls `log_query` with the returned ID, shown here as `a1b2c3d4`.

```json
{"id":"a1b2c3d4","grep":"FAIL","context":3}
```

The matches include line numbers. To read more around a match, the agent
can use the same ID with a line range.

```json
{"id":"a1b2c3d4","lines":"100-120"}
```

Each read shows what happened in the original run. After editing the code,
run the tests again to check the change.

If `run` returns a job ID, follow the suggested `job_wait` call to get the
result when it finishes. Use `job_logs` to check progress or `job_cancel`
to stop it. See [slow commands](docs/tools.md#slow-commands) for details.

## Local dashboard

Run the dashboard in a separate terminal.

```sh
weir dashboard
```

Open [127.0.0.1:8787](http://127.0.0.1:8787/). The page refreshes every
10 seconds and covers all clients writing to the same metrics directory.
Press Ctrl+C in the terminal to stop it.

**Execution reuse** shows how often agents read saved results. **Output
reduction** compares raw output with the initial views agents received.
It includes requested filters like `tail` and excludes follow-up reads,
so it cannot tell you how many tokens a shell session would have used.
See [dashboard metrics](docs/dashboard.md) for how to interpret the numbers.

To investigate repeated commands and waits across sessions, run the
[behavior report](docs/reporting.md#investigate-repeated-work).

```sh
weir report --behavior-only
```

To compare rerunning shell pipelines, saving output to a file and querying
Weir logs on the same workloads, run the [benchmark](docs/execution-reuse.md).

```sh
weir benchmark --trials 7
```

## Reference

| Guide | Topics |
| --- | --- |
| [Client setup](docs/clients.md) | Claude Code, Codex, Pi and other MCP clients |
| [Configuration](docs/configuration.md) | Command policy, supported syntax and server flags |
| [MCP tools](docs/tools.md) | Commands, filters, log queries, file searches and jobs |
| [Storage and retention](docs/storage.md) | Disk limits, metrics fields and privacy |
| [Dashboard](docs/dashboard.md) | Local server options and metric definitions |
| [Reporting](docs/reporting.md) | Offline reports and repeated work |
| [Execution reuse](docs/execution-reuse.md) | Benchmark methodology and sample results |
| [Notification experiment](docs/notification-experiment.md) | Job completion and client behavior |
| [Contributing](CONTRIBUTING.md) | Building, testing and releasing Weir |

[MIT license](LICENSE)
