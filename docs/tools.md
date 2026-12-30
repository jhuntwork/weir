# MCP tools

[run](#run) · [log_query](#log_query) · [log_list](#log_list) · [find](#find) · [jobs](#jobs) · [report](#report)

## Concurrency and cancellation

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

## report

Read existing metrics from the terminal or an MCP client without rerunning
commands. The full report covers execution costs, repeat commands and
response sizes. Use `--behavior-only` for aggregate diagnostics.

```sh
weir report --since 2026-12-01
weir report --metrics /path/to/metrics --transcripts ""
weir report --behavior-only
```

For the MCP tool, pass `{"since":"2026-12-01"}`. Full reports check Claude
Code transcripts by default. MCP also checks Codex and Pi. Behavior reports
skip transcripts unless explicitly requested. See [reporting](reporting.md)
for options, examples and measurement details.

## run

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

## Stored output

With a log store on (the default), every `run` captures stdout and stderr subject to the
[log size limit](storage.md#stored-output-on-disk), whatever the response shows.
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

## Slow commands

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

## log_query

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

## log_list

Lists stored logs, newest first, with age, exit code, line count, size and why
each is still kept. Defaults to the project of `cwd`; `all: true` lists every
project.

## find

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

## jobs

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

## Protocol

JSON-RPC 2.0 over stdin/stdout, per the [MCP spec](https://modelcontextprotocol.io).
Weir speaks MCP revisions 2024-11-05, 2025-03-26 and 2025-06-18, and answers
`initialize` with the one the client asks for, or the newest of these.
A request is one line of at most 16 MiB. A longer one is dropped and answered
with an error, and the session goes on.
