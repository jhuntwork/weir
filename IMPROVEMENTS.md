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

**Design goals (decided with Jeremy).** Pipes and filters are the usual way an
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
Every `run` writes full stdout and stderr to
`<log-dir>/<UTC-timestamp>-<command>-<shortid>.log`, then returns the filtered
and bounded view plus: the log path, total lines, total bytes, and whether the
response was truncated. A wrong `head` length no longer needs a rerun.

Response shape, tuned for token spend:
- Default budget is small (start at 40 lines or 4 KiB, whichever is hit
  first). Callers can raise it per request.
- When output exceeds the budget, return the first lines, the last lines, and
  every stderr line (bounded), with a marker such as
  `[... 1,812 lines omitted; log: work/logs/20261211T160037Z-terraform-a1b2.log]`.
  Errors usually sit at the end, and a head-only view is what causes reruns.
- Strip ANSI escapes and collapse carriage-return progress output in the
  response. The log keeps the raw bytes.
- Collapse runs of identical lines in the response (`line (x214)`). The log
  keeps every line.
- Include exit code, duration, and line and byte totals on every response.
- Output that fits the budget is returned whole with no omission marker, so
  the common small case costs no extra tokens.
- New flag `--log-dir`, default `./work` relative to the request `cwd` when
  that directory exists, otherwise the weir state directory.
- Stdout and stderr go to one file with a stream marker, so order is kept.
- The stream budget (`--max-stream-bytes`) still applies to what is held in
  memory. The on-disk log has its own cap (`--max-log-bytes`, default 64 MiB),
  and the response says when the log itself was cut.
- Open question: whether a log written under `./work/` counts as the shared
  state that `CLAUDE.md` requires. Assumed yes.

**2.2 `log_query` tool.**
Apply the existing filters (`grep`, `grep_v`, `head`, `tail`, `sort`, `uniq`,
`wc`, `jq`) to a saved log by path, with the same bounds as `run`. Only paths
inside the log directory are accepted. Replaces rerunning a command to see a
different slice.
Also supports an exact line range (`lines: "1200-1260"`), a match with
surrounding context (`grep` plus `context: 5`), and the gap marker from 2.3, so
the agent can fetch precisely the part the `run` response omitted and nothing
else.

**2.3 Log lifecycle and garbage collection.**
This lands before 2.1, because always-logging is only acceptable with a
bounded store.
- **Tiered retention by value of the evidence:**
  - Success where the full output fit the response: keep 1 hour. The caller
    already saw all of it.
  - Success where output was cut from the response: keep 24 hours.
  - Non-zero exit, timeout, or cancelled: keep 7 days.
  - Defaults are flags (`--log-ttl-fit`, `--log-ttl-cut`, `--log-ttl-fail`).
- **Hard disk ceiling** (`--log-max-total`, default 256 MiB). When exceeded,
  evict oldest-first within the lowest tier first, so successes go before
  failures. The ceiling is enforced after every write, not only on a timer.
- **Per-log cap** (`--max-log-bytes`, default 32 MiB). Past the cap, keep the
  first 8 MiB and a rolling last 8 MiB, and record the gap with a marker line
  and byte count. A runaway command cannot fill the disk, and both the start
  and the end remain.
- **Compression:** gzip logs older than 10 minutes. `log_query` reads them
  transparently. Text compresses roughly 10x, which makes the ceiling hold
  several times more evidence.
- **No empty logs:** commands that produce no output write no file. The
  response still carries the exit code and duration.
- **Pinning:** a log is never evicted while a non-terminal job references it.
  `log_pin` / `log_unpin` let the agent keep a log that backs a finding in
  `HANDOFF.md` past its TTL, with a cap on total pinned bytes.
- **When it runs:** at startup, after each write, and on a 5-minute timer.
  Eviction removes the file and its index entry together. A crash mid-write
  leaves a `.tmp` file that the next sweep removes.
- `log_list` returns recent logs with command, exit code, size, tier, and age.
- Metrics record bytes written, bytes evicted, and the current total, so the
  ceiling can be checked against real use.

**2.4 Jobs share the log store (F7).**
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
A denial may cite the project rule it conflicts with. Weir reads an optional
`--rules-file` (for example `CLAUDE.md`) and a small `weir-rules.json` mapping
patterns to the quoted rule line. Examples: writes to `/tmp` map to "Put logs
and scratch files in `./work/`"; `find /` maps to "Never run `find /` or other
host-wide searches. Ask instead." Keep this optional and data-driven so weir
stays free of hardcoded project text.

**3.5 Writes outside the project.**
For allowed commands with a known output flag (`git diff --output`, `rg`
redirection is not possible), reject targets outside the request `cwd` or the
log directory. Deliberately narrow, as part of 3.2.

### Phase 4: housekeeping

**4.1 Module path.**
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

1. Is `./work/` the right default log location, or should logs live in the
   weir state directory and be linked from `./work/`?
2. ~~Should `run` auto-log every call?~~ Decided: always, provided garbage
   collection (2.3) ships first. See the Phase 2 design goals.
3. For 1.4, accept a startup sweep of stale process groups, or leave orphans as
   a documented limitation?
4. Should the concurrency cap and grace periods be flags, or fixed constants?
5. Land these as separate PRs per phase, or one branch?
