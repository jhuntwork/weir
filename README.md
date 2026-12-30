# weir

Weir is an MCP server that lets AI agents run commands directly. By default,
it saves command output and shows the start and end of long results. The agent
can use the supplied `log_query` call to read more without rerunning the command.
Commands still running after 20 seconds become jobs the agent can watch or cancel.

Run [`weir dashboard`](#local-dashboard) to see how often agents reuse stored
output and how much text Weir returns. This 24-hour view uses sample data.

[![Weir dashboard showing execution reuse, response cost and output reduction](docs/dashboard.png)](#local-dashboard)

When `swamp` is allowed, the `run` tool description encourages agents to put
recurring operations in [Swamp](https://swamp-club.com/) extensions. For a
[denied operation](#denied-operation-handoff), Weir can suggest specific
commands to find a suitable extension.

## Why shells are denied

In `bash -c "make test | tail -50"`, only the last 50 lines of stdout reach
Weir. Pass `make test | tail -50` directly and Weir translates the pipe into
a filter, keeping the original output available for later inspection.

## What weir is not

**Weir is not a sandbox.** By default it runs any command except shells.
With `--run-allow` it
gates the command name and, where configured, the first argument. It does not
inspect other flags, arguments or environment variables, so an allowed command
can still do more than its name suggests (`git diff --output=FILE` writes a file,
`rg --pre CMD` runs a program, and environment variables such as `GIT_CONFIG_*`
or `RIPGREP_CONFIG_PATH` change what an allowed command loads).
`python3 -c 'import os; os.system(...)'`, `env sh` and
`xargs sh` still reach a shell. Do not use weir to contain an agent you do not
trust. If the harness decides when to ask the user, it can read weir's tool
annotations: `run` and `job_start` are marked destructive and open-world, and the
read tools (`find`, `log_query`, `job_logs`, and the rest) are marked read-only.

## Install

Weir needs Go 1.27 or later to build.

```
go install github.com/jhuntwork/weir@latest
```

This puts `weir` in `$(go env GOPATH)/bin` (usually `~/go/bin`). Make sure that
directory is on the `PATH` your agent's client sees, or give the client the full
path to the binary.

To build from a checkout instead, run `go build -o weir .` and put the binary
anywhere on your `PATH`.

## Set up a client

Add Weir as an MCP server and disable the client’s built-in shell so the agent
uses Weir for commands.

Weir runs a command in the directory the client starts it in unless the call
gives `cwd`. Pass any [flags](#flags) after `weir` in the commands below.

### Claude Code

Add the server. `--scope user` makes it available in every project; leave it out
to add weir to the current project only.

```
claude mcp add --scope user weir -- weir
```

Then deny the tools that run shell commands. `Monitor` runs one too, so deny it
along with `Bash`. Put this in `~/.claude/settings.json` for every project, or in
`.claude/settings.json` for one:

```json
{
  "permissions": {
    "deny": ["Bash", "Monitor"]
  }
}
```

To try weir for a single session without changing settings, run
`claude --disallowedTools "Bash Monitor"`. `claude mcp list` shows whether weir
is connected.

### Codex

Add the server:

```
codex mcp add weir -- weir
```

Then turn off Codex's shell tool in `~/.codex/config.toml`. This removes
`exec_command` and `write_stdin` from what the model can call:

```toml
[features]
shell_tool = false
```

To try it for a single session, run `codex --disable shell_tool`.
`codex mcp list` shows the server.

### Pi

Add Weir as a user-level MCP server and expose its tools directly. Pi's default
MCP exposure is `codemode`, which keeps tools out of the model's direct tool
list, so use `--exposure direct` for the same behavior as Claude Code and Codex:

```
pi mcp add weir --exposure direct -- weir
pi mcp list
```

Pi enables `read`, `bash`, `edit`, and `write` by default. Remove its shell and
keep the file tools plus every Weir tool for one session with:

```
pi --tools read,edit,write,'mcp__weir__*'
```

To make that selection persistent, put this in `~/.pi/agent/settings.json`:

```json
{
  "defaultTools": ["read", "edit", "write", "mcp__weir__*"]
}
```

Use `.pi/mcp.json` and `.pi/settings.json` instead when the setup belongs to one
trusted project. `pi mcp list` validates the connection, and `/mcp` lets you
inspect or reconnect it in an interactive session. Pi sends standard MCP
`initialize` metadata, so Weir records `client` and `client_version` for Pi in
metrics just as it does for Claude Code and Codex. Pi transcripts live under
`~/.pi/agent/sessions`; the `report` tool reads them when they are present.

### Other clients

Most other MCP clients take a JSON entry like this one. Check where your client
keeps it, and how it turns off its built-in terminal or shell tool:

```json
{
  "mcpServers": {
    "weir": {
      "command": "weir",
      "args": []
    }
  }
}
```


When weir starts it writes one line to stderr saying which mode it is in, for
example `[weir] ready (any command except shells, ...)`. Most clients put that
line in their MCP server log.

## Usage

```
weir [--run-allow cmd1,cmd2,...] [--run-deny cmd1,...] [--find-deny /path1,/path2,...] [--timeout 0] [--wait 20] [--max-lines 1000]
```

With no flags, any command runs except `sh`, `bash`, `zsh`, `dash`, `ash`, `ksh`,
`mksh`, `csh`, `tcsh` and `fish`. A multi-call binary is judged
as the program it is asked to run, so `busybox sh` and `toybox sh` are refused
too, and `busybox rm` is refused when `rm` is in `--run-deny`.

**--run-deny**: comma-separated command basenames that never run, added to the
shells. A denied name stays denied even if it is also in `--run-allow`.

**--run-allow** (optional): comma-separated list of command basenames to
allow, and nothing else runs. Use it when an operator wants a restricted set.
Listing a shell here allows it.

To restrict subcommands, append a colon and a semicolon-separated list.
For Swamp projects, try this allowlist.

```
weir --run-allow "swamp,rg,deno:test;fmt;lint;check,git:status;log;diff"
```

- `swamp`: allow all Swamp subcommands.
- `rg`: a general-purpose exploration command.
- `deno:test;fmt;lint;check`: only these subcommands, so `deno eval` and
  `deno run` are not available directly. `deno test` still executes project
  code.
- `git:status;log;diff`: only these subcommands. Flags and arguments after the
  subcommand are not inspected.

When subcommands are specified, the first argument to the command is checked
against the list. Use the canonical form `command subcommand [args...]`; flags
before the subcommand are unsupported.

### Command syntax

For loops, conditions or parsing, use an allowed interpreter such as
`python3 -` with the script in `stdin`. Weir parses quotes and escapes
like `sh` (`"\d+"` keeps its backslash, `""` is an empty
argument, `'a|b'` is one word).

Weir translates these forms automatically and shows the equivalent call in
the response.

| Written | Becomes |
|---|---|
| `cd DIR && cmd` | `cwd` |
| `NAME=value cmd` | `env` |
| `git -C DIR cmd` | `cwd` (and `git --no-pager` loses the flag) |
| `cmd 2>&1` | `merge_stderr` |
| `cmd <<'EOF' ... EOF`, `cmd <<< text` | `stdin` |
| `cmd \| head`, `tail`, `wc -l` | filters |
| `cmd \| grep [-i] [-v] [-F] PATTERN` | a `grep` filter, when the pattern means the same in both regex dialects |
| `cmd \| grep -c PATTERN` | a `grep` filter and a `wc` lines filter |
| `~`, `~/path`, `~user/path` | the home directory, as a shell expands it |
| `a && b && c` | `steps`: each command runs in turn, stopping at the first that fails |

The exit code of a translated pipeline is the command's own, not the last stage's.
`sort` and `uniq` are not translated: `sort -n` breaks ties by comparing whole
lines, and plain `sort` follows the locale, so the result would not be the same.

In an `&&` chain, `cd DIR` sets `cwd` for subsequent [steps](#run). Pipes,
`NAME=value` and here-documents apply only to their own step. Each step has
its own stored output. The response gives one line for each step that passed,
then the step that failed, or the last step, in full. When what a step that
passed would show, after its filters, is at most 40 lines and 4 KiB, it is shown
in place of a pointer to its log, up to 4 KiB for all such steps. A pointer to a
filtered step also says how many lines the filters let through.

Everything else that needs a shell (`;`, `||`, redirects to files, `$(...)`,
`$VAR`, a pipe into `awk` or `sort`, compound commands) is **refused before
anything runs**, because passing those to the program as literal arguments does
real damage (`mkdir -p out; cd out` would create directories named `out;`, `cd`
and `out`).
Each refusal names the construct and gives the call that works. A suggested
call keeps the request's `cwd`, `env`, `filters`, `merge_stderr`, `timeout`,
`max_lines` and `max_bytes`, so it runs where the request would have run, and a
`cd` in the command is resolved against that `cwd`. The request's `stdin` is not
repeated; the refusal says to send it with the call that reads it.

Apart from a leading `~`, nothing is expanded, and `{a,b}` is passed as written.
An unquoted glob (`*`, `?`, `[...]`) that matches files is refused before
anything runs, because a shell would pass the files and weir would pass the
pattern: the refusal gives the call with the matching paths written out, or
points at `find` when there are more than 50. A glob that matches nothing runs,
since a shell passes it as written too (`--include=*.c`).

### Denied-operation handoff

When `run` or `job_start` denies a command or subcommand, Weir lists what
is allowed and suggests alternatives where available, such as `find` for
`ls` or `job_wait` for `sleep`. Shell binaries get separate guidance on
[command syntax](#command-syntax).

With the [example allowlist](#usage), a denied `git commit` also prompts
the agent to take these steps. Weir only suggests commands the allowlist
permits, so restricting `swamp extension` or `swamp model` narrows the advice.

1. Search model extensions by service, not operation:
   `swamp extension search "git" --content-type models --json`
2. Prefer `@swamp/*` candidates, but inspect their types and methods before
   pulling: `swamp extension info <package> --json`
3. Pull only a candidate with the needed type and method; otherwise check local
   types: `swamp model type search "git" --json`
4. Extend the closest fitting model type. Create a new Swamp model extension
   only when no type covers the operation.

Weir also sends short usage instructions in the MCP `initialize` response, which
clients can show to the model without any project file. They cover the no-shell
rule, `filters`, `log_query` (when stored output is on), `job_start`, and
searching from the project directory.

### Flags

**--find-deny**: additional paths to block from `find` searches. Appends to
the hardcoded rules, which refuse `/`, `/proc`, `/sys` and `/dev`. A path is
matched exactly, so denying `/home/me` does not deny `/home/me/project`.

**--timeout**: default command timeout in seconds. 0, the default, means no
limit: a command is never stopped for taking long unless you set this or pass
`timeout` on the call. A slow command is handed over to a job instead (see
[Slow commands](#slow-commands)).

**--wait**: how many seconds `run` waits for a command before handing it over to
a job that keeps running. Defaults to 20. 0 waits for the command to finish.

**--max-lines**: maximum output lines returned from a command. 0 means
unlimited. Defaults to 1000. Can be overridden per request via `max_lines`.
Applied after all filters. Setting it explicitly also turns off the smaller
default response budget described under [Stored output](#stored-output).

**--max-bytes**: maximum output bytes returned from a command. 0 means
unlimited. Defaults to 1 MiB. Can be overridden per request via `max_bytes`.
Setting it explicitly also turns off the smaller default response budget.

**--max-stream-bytes**: byte budget for each command/filter pipeline stage.
Defaults to 32 MiB. Buffered filters (`sort`, `tail`, `uniq`) fail explicitly if
they cannot compute a complete result inside this budget. With stored output the
command is not stopped when this happens; see [Stored output](#stored-output).

**--max-find-results**: maximum `find` matches collected. Defaults to 1000;
truncated searches say so in their result. How many are shown is set by the
view budget, as for `run`.

**--log-dir**: where stored output lives. Defaults to
`$XDG_STATE_HOME/weir/logs`, or `~/.local/state/weir/logs`. `off` turns stored
output off.

**--log-budget**: a fixed size in bytes for the log store. 0 (the default)
sizes it from free disk space.

**--metrics-dir**, **--metrics-retention**: where weir records one JSON line per
command attempt, including denied ones, and how long to keep them. Defaults to
`$XDG_DATA_HOME/weir/metrics` (or `~/.local/share/weir/metrics`) and 30 days.
A command record describes one command run,
refused or searched: a `run`, each step of a sequence, a `find`. A call record
(`"event":"call"`) is written for every tool call weir answers, with
`response_bytes`, the size of the result text, and `wire_bytes`, the size
of the serialized JSON-RPC reply including the newline, plus `is_error` and
`cancelled`. A run handed over to a job has its command record when the
command ends, and its call record when the call is answered. Every record
carries `session`, which names the weir process and so one client connection,
`server_version` from the running Weir server, and `client` and
`client_version` from the client's `initialize`.

Background jobs also produce a `job_finished` record with the terminal
timestamp, job ID, outcome, duration and peak simultaneous waiters (zeros omitted).
The `job_notification` event is reserved for notification adapters.
Filter for an absent `event` to count only command records.

Use `log_id` to match a stored run or step to its `log_query` calls. Each run
has a `job_id` shared by its steps, even if it finishes during the initial
wait. A run call with `outcome` of `running` handed that job to the caller.
Match its `job_id` or one from `job_start` to subsequent job calls to see
the job state at each call and the `requested_timeout` for each wait.
When a run or job_wait returns a composed sequence, its call record includes
`step_views` with each step number and its presentation (`main`, `inline`,
`pointer` or `summary`). Earlier steps left out of the inline output carry
a reason such as `line_limit`, `shared_limit` or `empty`. If the final response
cap cuts the sequence, Weir omits the list.
Log queries record the requested `lines`, `grep`, `context`, `stream` and
`filters` when supplied. A missing log has outcome `not_found` because
expiration, eviction and an unknown ID look the same to the store.

`cwd` in a record is the absolute directory the command ran in, which is weir's
own directory when the call left it out; `cwd_requested` keeps what the call
sent, if anything. Each record holds the command text and arguments exactly as
the caller sent them, so a credential passed as an argument (for example
`--password`) is recorded. Values of `env` entries, and of inline `NAME=value` prefixes in
refused commands, are replaced with `[redacted]`; the names are kept. A run's
`stdin`, or its here-document, is not recorded. Its size (`stdin_bytes`) and
the first 16 hex digits of its SHA-256 (`stdin_sha256`) are recorded instead,
so the same script run twice can be told from two different ones. Files are
created with mode 0600, in a 0700 directory when weir creates it, and weir
tightens its own existing metrics files to 0600. If the directory cannot be
used, weir starts without telemetry and says so on stderr.

### Measuring whether it works

Run the report with the built-in MCP `report` tool. For offline analysis, the
same report remains available with Python 3:

```json
{"since":"2026-12-01"}
```

```sh
python3 scripts/weir-report.py [--since 2026-12-01] [--metrics DIR] [--transcripts DIR]
```

The built-in report reads the server's metrics directory and, by default, the
usual Claude Code, Codex, and Pi transcript directories. The Python version reads
Claude Code transcripts by default and accepts `--transcripts ""` to skip them.
Both versions read the same daily JSONL records. The built-in tool also accepts
`metrics_dir`, `transcripts_dir`, and `include_transcripts`.

It reads the metrics without rerunning commands. The transcripts provide a
Bash baseline from before Weir. The report covers

- refusals, and whether the next call recovered;
- translated habits, sequences, filters and `ok_exit`;
- truncated views, runs past the soft wait and reruns;
- response sizes by tool;
- bytes returned by each client and server version, including subsequent
  job calls and log reads linked by job and log IDs. Raw output totals
  include all recorded steps of comparable runs. A measured zero has
  `empty_output` set. Older missing sizes and jobs without command records
  contribute only to response totals;
- what led to each `log_query`;
- how many `job_wait` calls a job took;
- how large Bash responses were and which shell habits they used.

For the queries below, substitute your metrics directory if you set `--metrics-dir`.

Shell habits still being refused, by kind. A falling count means agents are
learning the structured forms:

```sh
cat ~/.local/share/weir/metrics/*.jsonl \
  | jq -r 'select((.rejection_reason // "") | startswith("shell.")) | .rejection_reason' \
  | sort | uniq -c | sort -rn
```

Habits that were translated and run, by kind (`cd`, `env`, `merge-stderr`, `stdin`,
`git-C`, `pipe.head`, `pipe.grep`, ...). A habit that is common here is one worth
stating in the instructions:

```sh
cat ~/.local/share/weir/metrics/*.jsonl \
  | jq -r 'select(.translated) | .translated[]' | sort | uniq -c | sort -rn
```

Commands run more than once in the same directory. A high count means agents are
running a command again to see more of its output, which stored output is meant
to prevent:

```sh
cat ~/.local/share/weir/metrics/*.jsonl \
  | jq -s -r '[.[] | select(.tool=="run" and .allowed==true)]
      | group_by(.cwd + "\u0000" + .command)
      | map(select(length > 1) | {command: .[0].command, times: length})
      | sort_by(-.times) | .[] | "\(.times)x  \(.command)"'
```

## Tools

Tools that can block (`run`, `find`, `report`, `job_wait`, `job_cancel`, `log_query`) are
served concurrently, so a long `job_wait` does not delay a `job_cancel`. Other
requests are handled in the order they arrive. At most 16 of them run at once.
A request beyond that is answered immediately with a "busy" error and nothing
runs, so the reader is never stuck and a quick request, or end of input, is
never held up behind a long wait. `job_cancel` has its own reserved capacity, so
it gets through even when every other slot is taken.

A client can cancel a request it has sent (MCP `notifications/cancelled`). Weir
stops the work, which kills the command a `run` started, or ends a `job_wait`
without touching its job, and sends no response, as the spec asks.

Run the report from an MCP client with the `report` tool:

```json
{"since":"2026-12-01"}
```

It reads Weir's daily JSONL metrics without rerunning commands. By default it
uses the server's metrics directory and checks the usual Claude Code, Codex, and Pi
transcript directories. Set `transcripts_dir` to an explicit directory, or pass
an empty string (or `include_transcripts: false`) to omit transcript comparison.
The original Python implementation remains at `scripts/weir-report.py` for
offline analysis and compatibility with older data workflows.

### report

Reads retained metrics and optional Claude Code, Codex, and Pi transcript JSONL
files and returns a plain-text usage analysis. It never executes a command. Use
`since` to select a UTC date range. `metrics_dir` selects another metrics
folder; `transcripts_dir` selects one transcript tree, and an empty value or
`include_transcripts: false` skips transcript comparison. When omitted, Weir
checks `~/.claude/projects`, `~/.codex/sessions`, and `~/.pi/agent/sessions` when
those directories exist.

#### Investigate repeated work

Call `report` with the following arguments to get aggregate diagnostics.
Choose a UTC start date covered by your retained metrics.

```json
{"behavior_only": true, "since": "2026-12-15"}
```

This mode omits raw commands, paths and identifiers. It skips transcripts
unless you explicitly set `include_transcripts: true`. With that option,
Weir also counts additional waits for the same job in a single assistant
message, where the transcript provides message IDs and metrics contain
the job ID. A transcript can extend beyond the recorded metrics window.

- **Waits** compare completions for the same session, job, timeout and
  output option. A later wait whose duration exceeds the completion gap
  by more than one second likely overlapped the earlier wait. This margin
  accounts for timestamp precision.
- **Retries** compare consecutive recorded exits for the same session,
  directory, command, recorded environment and stdin digest under ten
  minutes apart. The report skips missing identities and interpreter
  commands without stdin digests. A previous log ID suggests checking
  whether `log_query` could have answered the follow-up. Files may have changed.
- **Exit handling** counts lists with at least three `ok_exit` entries
  and how often they actually accepted a nonzero result.
- **Response sizes** show the largest 5% of measured run responses, rounded
  up. Only unambiguous single-command matches contribute to the count of
  explicit byte limit overrides. Omitted sizes and cancelled calls are
  excluded from the ranking.

Use these signals to choose examples for review. Counts can overlap.
Compare rates across similar workloads and check coverage before drawing
conclusions about a new version.

The background job section measures observed result retrieval, delay,
simultaneous waits and follow-up bytes. It separates successful and failed
jobs with ten minutes of follow-up from recent or cancelled jobs.
See the [notification experiment](docs/notification-experiment.md) for
measurement rules and proposed targets. Notifications remain disabled.

### run

Executes an allowed command. Supports per-command environment variables,
per-request timeout overrides, and output limits. `cwd` sets the working
directory and defaults to the directory weir was started in. A `run` that reaches
an explicit `timeout` is stopped, and the response gives the `job_start` call that
runs the same command with no time limit.

`ok_exit` lists exit codes besides 0 that count as success, for commands whose
exit status is an answer: `rg` and `grep` exit 1 when nothing matches, `git diff
--quiet` and `cmp` when their inputs differ, `test` when its condition is false.
The response then shows `exit_code=1 (allowed by ok_exit)`, and a run handed over
as a job ends as a job that succeeded. Any other status is still a failure, so
`rg`'s exit 2 for a bad pattern or a missing path still is. With `steps`, below,
`ok_exit` goes on the step: a step that exits with one of its codes does not stop
the sequence, and its line says `exit 1 (allowed)`. An `&&` chain cannot carry it.

Instead of `command`, a call can give `steps`: a list of commands run in order,
stopping at the first that fails, as `&&` does. Each step takes `command`, and
optionally `cwd` (relative to the call's), `env`, `stdin`, `filters`,
`merge_stderr` and `ok_exit`. On the call, `timeout` covers the whole sequence, and
`merge_stderr`, `max_lines` and `max_bytes` apply to every step. Every step is
checked before the first one starts. A sequence still running at the soft wait
is handed over as one job: `job_get` shows the step it is on, and `job_wait`
returns the sequence's result. Telemetry has one record per step, sharing a
`sequence_id`, with the step's number in `step`.

Output can be post-processed through a chain of filters applied left-to-right.
Filters shape only what the response shows: the stored log keeps the command's
raw output.

| Filter   | Implementation | Description                                  |
|----------|----------------|----------------------------------------------|
| `grep`   | built-in       | keep lines matching a regex                  |
| `grep_v` | built-in       | exclude lines matching a regex               |
| `head`   | built-in       | keep the first N lines                       |
| `tail`   | built-in       | keep the last N lines                        |
| `sort`   | built-in       | sort lines (lexicographic, numeric, reverse) |
| `uniq`   | built-in       | deduplicate adjacent lines, optional counts  |
| `wc`     | built-in       | count lines, words, or chars                 |
| `jq`     | system `jq`    | apply a jq expression to JSON                |
| `jq_raw` | system `jq -r` | the same, with strings printed as plain text |

`jq` and `jq_raw` shell out to the system's `jq` binary, which must be in PATH.
The others are built in. Use `jq_raw` when a field holds text: a multi-line
string then prints as its lines, not as one JSON-quoted line.

**Filter expressions:**

- `sort`: empty for lexicographic, `"reverse"`, `"numeric"`, or `"numeric,reverse"`
- `uniq`: empty for plain dedup, `"count"` to prefix each line with its run count
- `wc`: `"lines"` (default), `"words"`, or `"chars"`

Filters are checked before the command starts. A regular expression that does
not compile, a count that is not a number, an unknown option, or a `jq`
expression that does not compile is refused, and nothing runs.

Two options stand in for shell syntax. `merge_stderr: true` is `2>&1`: stdout and
stderr share one pipe, so the filters see both in the order the command wrote
them, and nothing is shown separately as stderr. `stdin` is a here-document: the
text the command reads on standard input, for example the script for
`python3 -`. A command given no `stdin` sees end of input at once.

If a command starts a background process that keeps the output pipe open, `run`
answers when the command exits (after a short grace) and says that output the
background process prints later is not captured.

### Stored output

With a log store on (the default), every `run` captures stdout and stderr subject to the
[log size limit](#stored-output-on-disk), whatever the response shows.
Stderr lines are stored with a `[stderr] `
prefix, in the order weir read them. A stdout line is never split by a stderr
line. A command that prints nothing stores nothing.

**The response is bounded.** Unless `--max-lines` or `--max-bytes` is set, or the
request passes `max_lines` or `max_bytes`, the budget is 100 lines or 6 KiB.
Output that fits comes back whole. Output that does not fit comes back as a digest
of half the budget, because the agent is likely to ask for more anyway and the
budget is the ceiling for showing everything (a budget under 20 lines or 2 KiB is
used as given):

- the first third of the digest,
- a marker with the exact `log_query` call for the omitted lines,
- the rest of the digest from the end,
- any stderr lines that fell in the omitted part, with their line numbers, and
- the exit code.

Terminal control codes and carriage-return progress are removed from this view,
runs of three or more identical lines are folded into one line with a count, and
very long lines are clipped with the size of the cut stated. The stored log
keeps the raw bytes. Stderr counts toward the budget: a compiler that writes only
to stderr is shown the same way, instead of being pasted whole. Stderr lines that
fall in the omitted part are listed separately when there is stdout around them.

A call that passes `filters` gets the same treatment on the filtered output: its
start and its end, with a marker that says how many filtered lines were left out
(`tail 50` of 200 lines shows the newest lines, not the first ones). The stored
log holds the raw output, so the response also points at it. With stored output
off, filtered output is cut after the first lines, and stderr keeps its newest
lines with a note.

No response is larger than the 256 KiB message limit, whatever `max_lines` and
`max_bytes` ask for: a larger one keeps its start and end and the log reference.

**The command is not stopped for the response.** Output that passes
`--max-stream-bytes` does not kill a command whose output is stored. If a
buffered filter cannot hold the output, the call returns an error saying so,
while the command runs to the end and its full output is stored. The same holds
when a filter fails while the command is running (for example, a line longer
than 1 MiB): the error names the filter and the exit code, and the output is
stored. A command that writes more than 1 GiB, or runs past its timeout, is
still stopped. With stored output off, a command whose filter fails or whose
output exceeds the stream budget is stopped.

### Slow commands

With the soft wait (`--wait`, 20 seconds by default), `run` hands a command that
is still going over to a job instead of leaving the caller blocked, and never
stops it for taking long. A `run` is registered with the job manager before its process
starts, so `job_list` shows it from that moment, and the command belongs to the
manager, not to the request. If it finishes inside the wait, the response is
exactly what `run` always returned and no job file is written. If not, the
response says `Still running as job ID`, shows the last lines, and gives the
`job_wait`, `job_logs` and `job_cancel` calls to follow it. The last lines go
through the call's filters, as the result will: `grep`, `grep_v` and `tail` work
on the output so far, and `head` does while its start is still held. With
`sort`, `uniq`, `wc` or `jq`, which need the whole output, no lines are shown
and the response says why. `job_wait` returns, once the job has finished, what
`run` would have returned (`include_output: false` leaves it out). The job ends
when it finishes, when it is cancelled, or when the weir session ends. A client that cancels the call during the wait stops the command;
after the hand-over the request is gone and cannot. If an identical command (same
arguments and directory) is already running, the response names that job. Up to
32 runs may be registered at once; one beyond that is refused before it starts.

### log_query

Reads part of a stored log by id, without rerunning the command. Arguments:
`lines` (`"100-200"`, `"100-"` or `"100"`), `grep` with `context`, `stream`,
`filters` (the same as `run`), and `max_lines` / `max_bytes`. With `grep`,
matching lines print as `N:text` and context lines as `N-text`, so the numbers
can be used with `lines`. `stream` is `stdout` or `stderr` (default both): it
lets a `jq` or `grep` filter see one stream, and line numbers stay those of the
whole log. A stdout line that itself begins with `[stderr] ` is indistinguishable
from a stderr line. A read is a page: unless `max_lines` or `max_bytes` say
otherwise it returns up to 200 lines or 32 KiB. When a response stops at a limit
it gives the call for the next page. If an id is gone, the error says to check what
state the command left before running it again, not to rerun it.

### log_list

Lists stored logs, newest first, with age, exit code, line count, size and why
each is still kept. Defaults to the project of `cwd`; `all: true` lists every
project.

### find

A built-in, read-only subset of POSIX `find`. Walks a directory tree and
matches entries by name glob, type (file/dir/symlink), depth, modification
time, and size. Supports exclude patterns matched against basenames.

No `-exec`, no `-delete`, no shell evaluation, no permission changes.
Unknown parameters are rejected before the search starts, with a suggestion when
one is close to a declared parameter. This prevents a misspelled `name` filter
from turning into an unfiltered search.
It exists so agents can explore the filesystem without needing a real `find` in
the allowlist. `path` is required.

A result longer than the view budget is stored like a run's output. The
response shows its start and end, the number of matches, and the `log_query`
call for the full list. With `--log-dir off`, the list is returned up to the
response limit.

### jobs

`job_start` launches an inspectable server-lifetime process through the same
restricted command surface as `run`. Use it to start something you do not want
to wait for at all, such as a dev server or a build you will check later: it
returns a job id at once and does not block. A slow `run` becomes a job by itself,
so `job_start` is not needed just because a command is slow. A job has no time
limit unless `--timeout` is set or `timeout` is given: omit it to inherit that
default, pass `0` for no time limit, or a number of
seconds. A negative value is rejected. Jobs run until they finish, are
cancelled, or the weir session ends. Jobs that have not started when weir shuts
down are cancelled, never started. Several weir processes may share one jobs
directory: each holds a lock for as long as it runs, a job records which process
owns it, and a new weir marks a job `interrupted` only when its owner is gone.
A job file that cannot be read is set aside (`.corrupt`) and weir starts anyway.
If the jobs directory cannot be used, jobs still run and are not recorded. Jobs are Weir-owned local process trees;
stopping one does not claim that remote or durable effects were rolled back.
`job_cancel` sends SIGTERM to the job's process group and SIGKILL after a short
grace period. A descendant that leaves the process group can outlive the job,
but it no longer blocks cancellation.

Use `job_get`, `job_logs`, and `job_list` for inspection, `job_cancel` for
explicit cancellation, and `job_cleanup` for retention cleanup.
`job_get`, `job_list` and `job_cancel` return metadata only.
`job_list` returns at most 50
jobs by default and accepts `limit` (up to 100) and `offset` for pagination.

`job_logs` returns the most recent lines and bytes of the job's output, 32 KiB
and 1000 lines by default, up to 64 KiB and 5000 lines. While a job runs this is
its live tail. When a job ends, its complete output is stored and the job
carries a `log_id`; use `log_query` to search it or read any range.

A job's file on disk records what happened, never what was printed: output lives
in the log store, or, with stored output off, in memory for the life of the weir
process and nowhere on disk. After a restart, `job_logs` reads a finished job's
output from its stored log. `job_cleanup` (which also runs when weir starts and
every five minutes) expires finished jobs past the retention period, and removes
a job's summary once it has been expired for another retention period.

`job_wait` accepts an opaque job ID and a required timeout from 1 to 300
seconds. It returns immediately for terminal jobs, otherwise waits until the
job becomes terminal or the wait deadline elapses. A queued, running, or
cancellation-requested result means only that the wait deadline elapsed.
`job_wait` never changes the job's own timeout and never cancels the job.

Send one wait at a time for a given job. Wait in parallel only for different
job IDs. If the first wait returns a running job, do other work or issue
another wait. A completed wait includes output by default. Use `job_logs`
when you need progress before completion.

## Stored output on disk

Logs are gzip-compressed, grouped by project (the git root of `cwd`, or `cwd`),
and written with mode 0600 in directories with mode 0700. Weir keeps them within
a budget of 2% of the free space on the volume, between 64 MiB and 4 GiB, and
removes the least valuable first: output that fit the response, then older and
larger logs. Failed commands, recently read logs and small logs are kept longer.
A log is never removed in its first 10 minutes, counted from when the command
finished and its log was written, not from when it started, and a log that is
still being written is never removed, however long the command runs. The newest
20 per project are always kept. A project over its fair share of the budget is
trimmed before
others, so one noisy project does not push out another's logs. A single log is
capped at a quarter of the budget, and at most 16 MiB: past that it keeps its
first and last part, with a marker for the gap.

Logs hold whatever a command printed, including any secrets. Weir does not
redact them. Use `--log-dir off` for an environment where that is a problem.

## Local dashboard

Run `weir dashboard` in a separate terminal and open
[127.0.0.1:8787](http://127.0.0.1:8787/). Stop it with Ctrl+C.
Use `--port` to change the port or `--metrics-dir` to match a custom
server metrics directory. One dashboard covers all sessions writing there.

The page refreshes every 10 seconds and reads daily JSONL files for the
selected rolling window. Times are UTC. Tool calls count answers separately
from executed commands, including individual sequence steps. Success uses
recorded exit codes and honors `ok_exit`.

**Execution reuse** counts successful `log_query` calls and distinct log IDs.
Query duration and text cover all successful reads, including searches with
no matches. For reads matched to a single original command or explicit job
in the window, original runtime counts each log once. Estimated rerun time
counts its duration once per matched read. It assumes the agent would have
rerun the command each time. A shell could also have saved the output.
Unmatched reads, ambiguous IDs and older jobs without timing information
do not contribute to the estimate.

**Response cost** splits result text across starts, follow-ups and other
tools. Follow-ups include job status, waits, cancellation, logs and log
queries. Serialized reply bytes include JSON framing and escaping. The page
shows coverage because older records lack this measurement. Neither figure
includes request traffic or tells us how the harness bills model tokens.

**Output reduction** compares measured raw bytes with initial views. It
includes requested filters and excludes later reads. A shell pipeline
could discard the same bytes. See the [reuse benchmark](docs/execution-reuse.md)
for a comparison with both rerunning a command and saving its output.

The version table groups records by the Weir version that wrote them.
It compares average response bytes per call, raised or disabled byte limits
per run, log queries, accepted nonzero exits with broad lists and overlapping
waits per timed repeat. The [behavior report](#investigate-repeated-work)
explains the matching rules. Older records without a version appear as
`Unknown`. Compare similar workloads before attributing a change to a release.

The server binds to IPv4 loopback. Other local users can see client names,
executable names and statistics. It omits arguments, working directories,
environment variables and command output.

## Benchmark

Run `weir benchmark` to compare three ways of inspecting the same output.
The benchmark reruns a command through shell pipelines, saves its output
to a file, and uses Weir log queries. It checks that all three approaches
return the same requested lines. It reports execution counts, median wall
and CPU time, text bytes and serialized MCP reply bytes in CSV.

```sh
weir benchmark --trials 7
```

The default is five trials per method and workload. The shell comparisons
use `sh`, `tail`, `grep` and `sed`. The [benchmark guide](docs/execution-reuse.md)
explains the measurements and includes sample results.

## Build

The root `main.go` handles version reporting and command selection.
[`internal/weir`](internal/weir) contains the MCP server, command execution,
storage and reporting. [`internal/dashboard`](internal/dashboard) contains
the local HTTP server and embedded page. Tests live alongside each package.

```
go build -o weir .
go test ./...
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

## Protocol

JSON-RPC 2.0 over stdin/stdout, per the [MCP spec](https://modelcontextprotocol.io).
Weir speaks MCP revisions 2024-11-05, 2025-03-26 and 2025-06-18, and answers
`initialize` with the one the client asks for, or the newest of these.
A request is one line of at most 16 MiB. A longer one is dropped and answered
with an error, and the session goes on.
