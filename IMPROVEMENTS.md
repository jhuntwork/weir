# Weir improvements plan

Status: draft for review. Branch: `fix/job-cancel-and-concurrency` (local only, nothing pushed).

## Goal

Weir exists to replace agent habits that rules files fail to prevent: ad hoc
pipes, guessed `head`/`tail` lengths followed by reruns, host-wide `find /`,
and scratch files in temp directories. This plan makes the bounded path the
only path, and fixes the job lifecycle defects found while testing it.

Weir remains a routing and ergonomics layer. It is not a security boundary.
The policy items below reduce accidental misuse; they do not claim to stop a
determined caller.

## Design stance

Weir is for any engineer working with an agent, under any model or harness that
speaks MCP. It must not depend on one project's conventions or one agent's
instruction file.

- **Self-describing responses.** Every truncation, denial and log reference
  states what happened and the exact call that gets the rest. A model that
  ignores or never saw a rules file still gets the right next step from the
  tool result itself.
- **No special files.** Weir does not read or write `HANDOFF.md`, `CLAUDE.md`
  or any harness-specific path by default. Anything project-specific is an
  explicit flag or config entry.
- **Sensible defaults, per-user and per-project.** State lives in the user's
  state directory, namespaced by project. A project can opt into a different
  location.
- **Explicit over inferred.** Retention is driven by signals weir can observe
  itself (exit status, access, job references, explicit pins), never by parsing
  other tools' files.

## Findings this plan responds to

| # | Finding | Evidence |
|---|---------|----------|
| F1 | `job_cancel` never returns when a descendant leaves the process group and keeps the output pipes open. The server then stops answering. | `jobs.go` `run`/`Cancel`; no `WaitDelay` set |
| F2 | The server handles one request at a time, so a blocked `job_wait` (up to 300s) delays a later `job_cancel` until the wait ends. | `server.go` `Serve` loop |
| F3 | Cancel and timeout send SIGKILL immediately, so jobs cannot clean up (locks, state). | `process_unix.go` |
| F4 | A job that exits 0 but leaves a daemon holding its pipes never finishes. | `TestJobFinishesWhenDescendantHoldsPipes` |
| F5 | The subcommand check looks only at the first argument. `git diff --output=FILE`, `git diff --ext-diff` with caller `env`, and `rg --pre CMD` all write files or run programs. | probes in first review |
| F6 | Caller-supplied `env` is appended to the child environment unfiltered, and telemetry records it raw. | `exec.go`, `PLAN.md` first slice |
| F7 | Job logs keep the first N bytes, not the last N. Output near the end of a long job is lost. | `jobs.go` `jobLog.Write` |
| F8 | If weir is killed with SIGKILL, running job children are orphaned. Only orderly shutdown cancels them. | manual test |
| F9 | Nothing makes the full output of a command recoverable. A wrong filter means rerunning the command. | design gap |

## Work items

### Phase 1: job lifecycle (in progress on the branch)

**1.1 Bounded wait after cancel or exit (F1, F4). Done.**
`configureProcessTree` sets `cmd.WaitDelay = processKillGrace + processWaitSlack`.
A job that exits 0 with a descendant still holding its pipes is reported as
`succeeded`, with a `terminal_error` note that later output is not captured.
Tests: `TestJobCancelReturnsWithDetachedDescendant`, `TestJobFinishesWhenDescendantHoldsPipes`.

**1.2 SIGTERM, then SIGKILL (F3). Done.**
Context cancellation sends SIGTERM to the process group and SIGKILL after
`processKillGrace` (3s). `Cancel` now goes through the job context. `Shutdown`
cancels jobs in parallel. Foreground stream-budget kills stay immediate.
Tests: `TestJobCancelSendsSIGTERMFirst`, `TestJobCancelEscalatesToSIGKILL`.

**1.3 Concurrent request handling (F2). In progress.**
- `Serve` becomes `serve(ctx, in, out)` for testability (done).
- Dispatch `run`, `find`, `job_wait` and `job_cancel` in goroutines. Every other
  method stays inline, so pipelined `job_start` then `job_get` keeps its order.
- Serialize writes with a mutex in `writeResponse`.
- Cap in-flight async requests (start at 16) with a semaphore. A full semaphore
  blocks the reader.
- Cancel the request context on stdin EOF, wait for in-flight handlers, then
  run `jobs.Shutdown()`.
- Tests (written): `TestServerCancelsJobWhileWaitIsBlocked`,
  `TestServerKeepsPipelinedRequestsOrdered`. Test input uses `os.Pipe` because
  `io.Pipe` is unbuffered and hides the bug.
- Run the suite with `-race`.

**1.4 Orphan handling after SIGKILL of weir (F8). Not started.**
Options: record PGID in the job file (already done) and kill stale process
groups on startup after verifying the PID's start time; or set `Pdeathsig` on
Linux. macOS has no `Pdeathsig`, so the startup sweep is the portable choice.
Decide after 1.3. Risk: PID reuse, so the sweep must match start time or
command line before killing anything.

### Phase 2: output as logs, not pipes (F9, F7)

**Design goals.** Pipes and filters are the usual way an
agent limits tokens and disk, and they do it by discarding evidence. Weir
captures first and filters second, and holds three budgets at once:

1. **Tokens.** The response is small by default and says exactly what it left
   out, so the agent can ask for the missing part instead of guessing.
2. **Disk.** Total log storage has a hard ceiling enforced by garbage
   collection, plus per-log caps. Disk use never grows without bound.
3. **Evidence.** What the command actually produced stays recoverable for as
   long as it is likely to matter. Failures outlive successes.

Decision: `run` always writes a log. This depends on the garbage collection
in 2.3 being in place before 2.1 ships.

**2.1 Log-by-default for `run`.**

*Status: mostly done. Every `run` stores its raw stdout and stderr (stderr
lines prefixed `[stderr] `, in arrival order). When a log backs the response
and no filters were requested, a response over budget is built from the log:
the first third of the lines, a marker with the exact `log_query` call for the
omitted range, then the rest of the budget from the end. Stderr lines that fall
in the omitted middle are listed with their line numbers. ANSI escapes and
carriage-return progress are removed, and runs of three or more identical lines
fold into one line with a count. Over-long lines are clipped with the cut size
stated. The default budget is 40 lines or 4 KiB (`defaultViewLines`,
`defaultViewBytes`) and applies only when a log store is on and neither
`--max-lines`/`--max-bytes` nor a per-request value is set, so a response is
never cut without a way to read the rest. The hard limits stay at 1000 lines
and 1 MiB. Flags `--log-dir` (default `$XDG_STATE_HOME/weir/logs`, `off`
disables) and `--log-budget` exist.

Also done:
- Stream budget: with a log behind the response, output past
  `--max-stream-bytes` no longer kills the command. Unfiltered output is
  bounded by the response byte limit and the log caps, so the budget does not
  apply to it. A buffered filter that cannot hold the output fails with an
  explicit error, but the command keeps running into the log and finishes, and
  the error states its exit code. A command that passes 1 GiB of output is
  still stopped. Without a log the old behavior remains.
- A stored stdout line is never split by stderr. A stderr line that arrives
  while a stdout line is open waits (up to 64 KiB) and is placed after that
  line. Arrival order is the order weir read the two pipes, which can differ
  slightly from the order the command wrote them.
- Readers of a stored log (`run` shaping and `log_query`) are bounded by the
  store's own head-plus-tail size, not by the stream budget.

Not done:
- `intent` (`status`, `inspect`, `full`).
- Cleanup and folding of output that already fits the budget. Only over-budget
  responses are cleaned today.
- Filtered responses stay head-only, as the caller asked for those filters.
- The log path is not shown in responses (the file is gzip). `log_list` is the
  place for it if wanted.*
Every `run` writes full stdout and stderr to
`<log-dir>/<UTC-timestamp>-<command>-<shortid>.log`, then returns the filtered
and bounded view plus: the log path, total lines, total bytes, and whether the
response was truncated. A wrong `head` length no longer needs a rerun.

Response shape, tuned for token spend:
- The response budget is a server default (start at 40 lines or 4 KiB,
  whichever is hit first), settable per client and per request. Weir cannot
  see how much context the agent has left, so the budget is configuration, not
  something weir guesses.
- Optional `intent`: `status` returns exit code, counts and error lines only;
  `inspect` (default) returns head, tail and errors; `full` returns everything
  up to a hard response cap. This replaces guessing a `head` length.
- When output exceeds the budget, return the first lines, the last lines, and
  every stderr line (bounded), with a marker such as
  `[... 1,812 lines omitted; full output: /home/u/.local/state/weir/logs/myproj-3f9a/20261211T160037Z-terraform-a1b2.log. Fetch more with log_query {id: "a1b2", lines: "1-200"}]`.
  Errors usually sit at the end, and a head-only view is what causes reruns.
- Responses that omit output include a `next` cursor. Passing it to `log_query`
  returns the next chunk, so reading a long log needs no line arithmetic.
- Strip ANSI escapes and collapse carriage-return progress output in the
  response. The log keeps the raw bytes.
- Collapse runs of identical lines in the response (`line (x214)`). The log
  keeps every line.
- Include exit code, duration, and line and byte totals on every response.
- Output that fits the budget is returned whole with no omission marker, so
  the common small case costs no extra tokens.
- New flag `--log-dir`. Default is `$XDG_STATE_HOME/weir/logs` (falling back
  to `~/.local/state/weir/logs`), with one subdirectory per project, keyed by
  the request's git root or, outside a repository, its `cwd`. A project that
  wants logs inside its own tree (for example `./work`) sets `--log-dir`.
- Stdout and stderr go to one file with a stream marker, so order is kept.
- The stream budget (`--max-stream-bytes`) still applies to what is held in
  memory. On-disk size limits are in 2.3, and the response says when the log
  itself was cut.

**2.2 `log_query` tool.**

*Status: done for line ranges, grep with context, post-filters, and a `next`
hint for paging. `log_list` is done. Not done: `intent`, and `log_pin`,
`log_unpin`, `log_export`.*
Apply the existing filters (`grep`, `grep_v`, `head`, `tail`, `sort`, `uniq`,
`wc`, `jq`) to a saved log by path, with the same bounds as `run`. Only paths
inside the log directory are accepted. Replaces rerunning a command to see a
different slice.
Also supports an exact line range (`lines: "1200-1260"`), a match with
surrounding context (`grep` plus `context: 5`), and the gap marker from 2.3, so
the agent can fetch precisely the part the `run` response omitted and nothing
else.

**2.3 Log lifecycle and garbage collection.**

*Status: the store and GC are implemented in `logstore.go` with tests in
`logstore_test.go`, and `run` uses them. The periodic sweep runs every 5
minutes and at startup. Not yet done: pin, unpin and export tools, and metrics
output. Content-hash deduplication is deferred. Job references
(`Ref`/`Unref`) are in-memory per process, so weir processes sharing a store
rely on the 10-minute minimum age and on pins stored in the log metadata. 2.4
is where that matters.*
This lands before 2.1, because always-logging is only acceptable with a
bounded store. Fixed numbers break on real machines and workloads, so the
limits adapt to the volume and to observed use. The fixed values below are
safety rails that should rarely trigger, not the policy.
- **Disk budget is a share of free space.** The ceiling is a fraction of the
  free space on the log volume (default 2%), clamped between a floor (64 MiB)
  and a maximum (4 GiB), and recomputed on every sweep. A small disk gets a
  small store and a large one gets room.
- **Watermarks.** Eviction starts when usage passes the high mark (100% of
  budget) and stops at the low mark (80%), so GC does not run on every write.
  Usage is also checked after each write, so a burst cannot overshoot far.
- **Eviction by keep-score, not age alone.** Each log gets a score from
  signals weir observes: non-zero exit or timeout (higher), recent `log_query`
  access (higher), small size (higher), whether the whole output already fit
  the response (lower, since the caller saw it all), and age (lower). The
  lowest-scoring logs go first. Reading a log refreshes it, so evidence in
  active use does not expire mid-investigation.
- **Minimum retention floor.** Nothing is evicted within 10 minutes of being
  written, and the most recent 20 logs per project are always kept, whatever
  the score.
- **Per-project share.** Each project gets its own slice of the budget, so one
  noisy project cannot evict another's evidence. Unused share is lendable and
  reclaimed on demand.
- **Compress on write.** Logs are gzip-compressed as they stream and the size
  limits count compressed bytes. Repetitive output such as progress and retry
  loops shrinks sharply. `log_query` reads logs transparently. Identical
  outputs share storage by content hash.
- **One oversized log degrades gracefully.** If a single log would exceed a
  fair share (default one quarter of its project's budget), keep its first 8
  MiB and a rolling last 8 MiB, record the gap with a marker line and byte
  count, and say so in the response. It never evicts everyone else's evidence
  to make room. The 8 MiB values are rails and scale down with the budget.
- **Soft ceiling for protected logs.** Pinned and job-referenced logs may push
  usage over the budget. `log_list` and the metrics flag it rather than
  deleting protected data.
- **Calibration from use.** Metrics track bytes written per day and the 95th
  percentile log size. A later change can derive the default budget from about
  a day of recent writes, within the free-space clamp. Not in the first
  version, since it needs real usage data.
- **No empty logs:** commands that produce no output write no file. The
  response still carries the exit code and duration.
- **Retention signals, all observed by weir itself:** non-zero exit or
  timeout, recent `log_query` access, a reference from a non-terminal job, and
  an explicit pin. A log is never evicted while a non-terminal job references
  it.
- **Pinning is explicit:** `log_pin` / `log_unpin`, or `pin: true` on `run`.
  A pin expires (default 7 days, renewable) so forgotten pins cannot leak
  disk, and total pinned bytes are capped. Weir does not inspect other files
  to decide what to keep.
- **Export:** `log_export` copies a log to a path the user chooses, outside
  garbage collection, for evidence that belongs in an issue, PR, or ticket.
- **When it runs:** at startup, after each write, and on a 5-minute timer.
  Eviction removes the file and its index entry together. A crash mid-write
  leaves a `.tmp` file that the next sweep removes.
- `log_list` returns recent logs with command, exit code, size, score, and age,
  plus a short reason each log is being kept (for example "failed", "pinned",
  "read 3m ago"), so a surprising eviction can be explained.
- Metrics record bytes written, bytes evicted, and the current total, so the
  budget can be checked against real use.
- **Testing:** the clock and the disk-stat call are injected, so eviction order,
  watermarks, the floor, and per-project shares are tested deterministically
  with a fake clock and fake volume sizes.

**2.4 Jobs share the log store (F7).**

*Status: done, with one change from the design below. A job's output is
streamed into the store as it is produced and committed when the job ends,
before the job is marked finished, so `job_wait` returns with the `log_id`. A
failed or cancelled job is stored as failed and kept longer. The in-memory
capture now keeps the first half and the newest half (it used to keep only the
start), and `job_logs` returns the most recent lines and bytes, so a running job
shows its live tail. A finished job's `job_logs` response carries `log_id` and
the `log_query` call for the full output. Lifecycle responses (`job_get`,
`job_wait`, `job_list`, `job_cancel`) carry `log_id` but still never include
captured output.*

*Changed from the design: the log is readable only after the job ends. While
the job runs the in-memory tail is the source, because a half-written gzip log
cannot be read back. A weir crash mid-job therefore loses that job's output:
the job is recorded as interrupted with no log, because its record only gets
its output when it finishes. The
`Ref`/`Unref` hooks in the store turned out to be unnecessary for this, because
a log is committed only when the job is already finished. They are unused and
can be removed.*

Original design:
Job stdout and stderr stream to the same on-disk log format as `run` as they
are produced, instead of living in memory until the job ends. `job_logs` reads
the tail of the file. This also removes the head-only truncation, and logs
survive a weir crash.

### Phase 3: policy that matches the habits we want to break

**3.1 Host-wide search denial.**
`find` already rejects `/`, `/proc`, `/sys`, `/dev`. Extend the default deny
list to `~`, `/Users`, `/home`, and the system root of any mounted volume.
Apply the same check to `rg` and `rg --files` when the path argument resolves
to a denied root, with the message "Ask the user for a narrower path."

**3.2 Per-subcommand flag policy (F5).**
Allow entries gain a flag deny list, for example
`git:status;log;diff!--output,--ext-diff,--no-index` and `rg!--pre,--pre-glob`.
Flags are checked at any position after the subcommand, including `--flag=value`
and combined short forms where relevant. Unknown flags are allowed by default,
so the deny list stays small and legible.
Default recommended config updated in the README.

**3.3 Environment policy (F6).**
- Deny these caller-supplied `env` keys: `PATH`, `LD_*`, `DYLD_*`, `GIT_*`,
  `RIPGREP_CONFIG_PATH`, `DENO_*`, `SHELL`, `HOME`.
- Redact `env` values in telemetry and job records. Keep names only.
- Denied keys return the same Swamp-first style feedback as a denied command.

**3.4 Rule-aware denial messages.**
A denial may carry a configured explanation. Weir reads an optional
`--rules-file` of pattern-to-message entries (JSON). Weir ships no project
text. Example entries a team might write: writes to `/tmp` map to "Put scratch
files under the project's work directory"; `find /` maps to "Host-wide searches
are not allowed. Ask for a narrower path." The default denial text for `find /`
and the other built-in checks is generic and does not need this file.

**3.5 Writes outside the project.**
For allowed commands with a known output flag (`git diff --output`, `rg`
redirection is not possible), reject targets outside the request `cwd` or the
log directory. Deliberately narrow, as part of 3.2.

### Phase 4: housekeeping

**4.1 Module path.** *Done.*
Change `go.mod` line 1 from `module codeberg.org/jhuntwork/weir` to
`module github.com/jhuntwork/weir`. Verified by search: this is the only
`codeberg` reference in the repo, the package is a single `package main` with
no internal imports, and `origin` already points to GitHub, so nothing else
changes. Confirm with `go build`, `go vet`, and `go test -race`. Do this as its
own commit.

**4.2 README and PLAN updates.**
Document the new flags, tools, and recommended config. Record the first
review findings that remain open as known limitations.

**4.3 Integration test with a real Swamp model chain.**
`PLAN.md` lists this as acceptance evidence for jobs and the repo does not
have it. Add it behind a build tag or skip when `swamp` is not installed.

## Order and dependencies

1. 1.3 (finish), then 1.4 if wanted.
2. 4.1 (module path), small and independent. Can go first if preferred.
3. 2.3 (garbage collection and the log store), then 2.1 and 2.2 together, then
   2.4 (depends on 2.1's log format). Always-logging does not ship without
   the disk ceiling.
4. 3.1, 3.2, 3.3, then 3.4 and 3.5.
5. 4.2 and 4.3 last.

Each item ships with a failing test first, run with `-race`, as one commit.

## Working rules for this effort

- Go commands write to `./work/*.log` and are filtered afterward. No pipes from
  command output, no scratch files outside `./work/`.
- Nothing is pushed or opened as a PR without Jeremy's OK.
- Policy items (Phase 3) are ergonomics, not a sandbox. The README keeps saying so.

## Open questions for Jeremy

1. Default log location: per-user state directory with one subdirectory per
   project (as now planned), or inside the project tree by default?
2. ~~Should `run` auto-log every call?~~ Decided: always, provided garbage
   collection (2.3) ships first. See the Phase 2 design goals.
3. For 1.4, accept a startup sweep of stale process groups, or leave orphans as
   a documented limitation?
4. Should the concurrency cap and grace periods be flags, or fixed constants?
5. Land these as separate PRs per phase, or one branch?
