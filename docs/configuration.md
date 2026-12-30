# Configure Weir

[Command policy](#usage) · [Command syntax](#command-syntax) · [Denied operations](#denied-operation-handoff) · [Flags](#flags)

## Security boundaries

**Weir is not a sandbox.** By default it runs any command except shells.
With `--run-allow` it checks the command name and, where configured, the first argument. It does not
inspect other flags, arguments or environment variables, so an allowed command
can still do more than its name suggests (`git diff --output=FILE` writes a file,
`rg --pre CMD` runs a program, and environment variables such as `GIT_CONFIG_*`
or `RIPGREP_CONFIG_PATH` change what an allowed command loads).
`python3 -c 'import os; os.system(...)'`, `env sh` and
`xargs sh` still reach a shell. Do not use weir to contain an agent you do not
trust. If the harness decides when to ask the user, it can read weir's tool
annotations: `run` and `job_start` are marked destructive and open-world, and the
read tools (`find`, `log_query`, `job_logs`, and the rest) are marked read-only.

## Why shells are denied

In `bash -c "make test | tail -50"`, only the last 50 lines of stdout reach
Weir. Pass `make test | tail -50` directly and Weir translates the pipe into
a filter, keeping the original output available for later inspection.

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

## Command syntax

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

In an `&&` chain, `cd DIR` sets `cwd` for subsequent [steps](tools.md#run). Pipes,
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

## Denied-operation handoff

When `swamp` is allowed, the `run` tool description encourages agents to put
recurring operations in [Swamp](https://swamp-club.com/) extensions. Weir can
suggest commands to find a suitable extension for a denied operation.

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

## Flags

See [command policy](#usage) for `--run-allow` and `--run-deny`.

**--find-deny**: additional paths to block from `find` searches. Appends to
the hardcoded rules, which refuse `/`, `/proc`, `/sys` and `/dev`. A path is
matched exactly, so denying `/home/me` does not deny `/home/me/project`.

**--timeout**: default command timeout in seconds. 0, the default, means no
limit: a command is never stopped for taking long unless you set this or pass
`timeout` on the call. A slow command is handed over to a job instead (see
[Slow commands](tools.md#slow-commands)).

**--wait**: how many seconds `run` waits for a command before handing it over to
a job that keeps running. Defaults to 20. 0 waits for the command to finish.

**--max-lines**: maximum output lines returned from a command. 0 means
unlimited. Defaults to 1000. Can be overridden per request via `max_lines`.
Applied after all filters. Setting it explicitly also turns off the smaller
default response budget described under [Stored output](tools.md#stored-output).

**--max-bytes**: maximum output bytes returned from a command. 0 means
unlimited. Defaults to 1 MiB. Can be overridden per request via `max_bytes`.
Setting it explicitly also turns off the smaller default response budget.

**--max-stream-bytes**: byte budget for each command/filter pipeline stage.
Defaults to 32 MiB. Buffered filters (`sort`, `tail`, `uniq`) fail explicitly if
they cannot compute a complete result inside this budget. With stored output the
command is not stopped when this happens; see [Stored output](tools.md#stored-output).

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

See [Storage and retention](storage.md) for log limits, metrics fields and redaction.
