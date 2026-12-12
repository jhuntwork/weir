# Weir improvements plan

Status: living plan. Branch: `fix/job-cancel-and-concurrency` (local only, nothing pushed).

## Goal: a pit of success

Weir exists so that the right way to run commands is so easy that an agent
falls into it without being told. It does not try to make the wrong way
impossible. A prompt or `AGENTS.md` rule is followed some of the time. A tool
that is more useful than the habit gets used every time.

The habits to displace: guessing an output length and rerunning when the guess
was wrong; pulling whole logs into context or throwing them away and rerunning;
searching the whole machine; leaving long commands unobserved or polling them;
and reaching for a raw command where structured tooling belongs.

There are two mechanisms, in this order of importance:

1. **Make the right path cheaper than the habit.** One call returns a bounded
   view with the start and the end, the full output is always stored, and the
   response gives the exact call to read any part of it. Nothing to guess,
   nothing to rerun.
2. **When a call goes off the road, help and do not just refuse.** Accept the
   habit's intent and do the right thing, saying so. Refuse only when the intent
   is unclear, and then name the exact corrected call.

Weir is not a security tool, and nothing in this plan should be justified by
security. It also only works when it is the agent's way to run commands. If the
harness offers a shell as well, the agent will use the shell.

## How to judge a change

Ask these in order. A change that fails the first two needs a very good reason.

1. **Is the right path cheaper than the habit?** Fewer calls, fewer tokens,
   fewer guesses, no rerun. This is the main test, and most work should pass it.
2. **If the habit still happens, does weir do the work?** Translating
   `cmd | head -20` into a filter beats refusing it. A refusal costs a wasted
   call every time.
3. **Could it block legitimate work?** A false denial costs more than a missed
   habit, because it teaches the user to switch weir off. Be precise, and always
   say how to proceed.
4. **Does it fail open?** Logging, cleanup and bookkeeping must never stop a
   command or hang the server. A guardrail that wedges is worse than none.
5. **Would it only matter if weir were a security tool?** Then it is out of
   scope.
6. **Does it work for any model and harness, with no knowledge of this
   project's files?** The tool carries its own guidance.
7. **Can we see whether it works?** Prefer changes whose effect shows in
   telemetry, such as how often the same command is run again.

## Design stance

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

## Re-evaluation against the goal

Every item from the earlier plan, judged by the questions above. The evidence
comes from probes of the current build, not from reading the plan.

### What the probes showed

- **Shell syntax gets the worst feedback of any habit.** `run` has no shell, so
  the operators reach the command as plain arguments: `ls | head -n 1` fails
  with `ls: |: No such file or directory`, `ls > out.txt` fails the same way,
  and `echo a; echo b` prints `a; echo b`. `cd /tmp && ls` is refused as an
  unknown command `cd`, with advice to search Swamp extensions for "cd". The
  most common habit is met with a message that teaches nothing.
- **The default timeout is a trap.** `--timeout 60` kills a command at 60
  seconds. A `terraform apply` or a long test run is stopped halfway, which is
  what a pit of success must not do.
- **Denial text is not general.** It always recommends searching Swamp
  extensions, even when `swamp` is not in the allowlist, and never offers a
  corrected call.
- **`find` makes the good call harder than the bad one.** `path` is required
  and nothing is excluded by default, while `find ~` is allowed.
- **The `cwd` description was wrong** (said `$HOME`, behavior is the directory
  weir started in). Fixed.

### Decisions

**Done and confirmed. They pass question 1.**

| Item | Why it stays |
|---|---|
| 1.1, 1.2, 1.3 job cancel, graceful stop, concurrent requests | Question 4. A cancel that hangs the server defeats jobs as the easy way to run long work. |
| 2.1, 2.2, 2.3 stored output, head and tail view, `log_query`, `log_list`, store with GC | The core of the pit: one call, the start and the end, an exact next call, no rerun. |
| 2.4 job output in the store | The same promise for jobs, and the newest output of a long job is no longer lost. |
| 4.1 module path, 4.2 README | Done. The README now states the goal and no longer claims "read-only". |

**Cut. They only matter if weir is a security tool (question 5).**

| Item | Reason |
|---|---|
| 3.2 per-subcommand flag policy | Blocks `--output`, `--ext-diff`, `--pre`. A deliberate trick, not a habit. The README says flags are not inspected. |
| 3.3 environment default-deny and deny list | Same. Measured: `GIT_CONFIG_*`, `RIPGREP_CONFIG_PATH`, `HOME` and `GIT_EXTERNAL_DIFF` can make an allowed command run a program. That is a limit to state, not a hole to close. |
| 3.5 writes outside the project | Security-shaped. Operators who want it can use rules (see 3.4). |
| 1.4 orphan sweep after weir is SIGKILLed | Rare, and a startup sweep risks killing the wrong process when a PID is reused. Documented as a limitation. |

**Cut or deferred. No demand yet, and each adds a knob or code to maintain.**

| Item | Decision |
|---|---|
| `intent` (`status`, `inspect`, `full`) | Cut. A model has to guess the right value, which is the habit we are removing. The marker and the next-page call already give a path. |
| `log_pin`, `log_unpin`, `log_export` | Deferred. Failed runs are already kept longer. Add when someone loses evidence. |
| Content-hash deduplication, budget calibrated from use | Deferred until real usage data exists. |
| Secret redaction by pattern in stored logs | Deferred. A pattern list gives false confidence and needs upkeep. The README states the hazard and `--log-dir off` exists. Revisit if secrets turn up in practice. |
| `Ref`/`Unref` in the log store | Dead code since 2.4. Remove. |
| Making the concurrency cap and grace periods flags | Keep as constants. |

**Reshaped. The aim stays, the method changes.**

| Item | Change |
|---|---|
| 3.1 host-wide search denial | Make the good search the easy search first: `find` defaults `path` to `cwd` and skips VCS and vendored directories. Then refuse a search rooted at `/`, `~`, `/Users` or `/home`, and for `rg` too, with the corrected call in the message. |
| 3.4 rule-aware denial messages | Becomes one small rules engine: a pattern on the command, and a message or a rewrite. Shell syntax and host-wide search ship as built-in rules. Operators add their own, so local conventions are enforced at the tool, which is what a prompt cannot do. |

### New items

**N1. Shell syntax: translate, then teach. Highest priority.** Recognize
unquoted shell syntax in a `run` or `job_start` command.

- A trailing pipeline of simple filter commands is run as `filters`, and the
  response says so: `| head -N`, `| tail -N`, `| grep [-i] [-v] [-E] PATTERN`,
  `| wc -l`, `| sort [-n] [-r]`, `| uniq [-c]`. Unsupported flags are refused
  with the exact `filters` form to use.
- `2>&1` is dropped. Stderr is already captured, in order.
- A leading `cd DIR &&` becomes `cwd`.
- Anything else (`;`, `&&` between commands, `||`, redirects to a file, `$(...)`,
  backticks, a trailing `&`, an unsupported pipe stage) is not run. The response
  names the construct and the correct form: one command per call, independent
  calls can be made in parallel, output is stored so there is nothing to
  redirect, a background job is `job_start`.
- Quoted text is never touched, so `rg 'a|b'` and `jq '.a | .b'` work.
- Only translate when the mapping is exact. If in doubt, refuse with the
  corrected call.

**N2. Do not kill long commands. Design first.** `run` should not stop a command
at the timeout. Direction: `run` becomes a job started with a short soft wait. If
the command finishes inside it, the response is as today. If not, the response
says the command is still running as job X and how to follow it with `job_wait`
and `job_logs`. The command keeps its output in the store throughout. This needs
a design for the filters (they apply to a finished output) and for one execution
path shared with jobs. Write that design before any code.

**N3. Denial and error message audit.** Every message ends with a concrete next
call. The Swamp handoff appears only when `swamp` is in the allowlist. Otherwise
the message lists what is allowed.

**N4. Tool descriptions lead with the good path.** The model reads descriptions
first. Put two or three short examples at the top of `run` (filters, `cwd`,
following a `log_query` marker). Good defaults count as part of the pit.

**N5. Telemetry that shows whether the pit works.** Redact `env` values (keep the
names). Add a small report: which rules fire, which commands are refused most,
how often shell syntax is translated, and the rerun rate (the same command run
again within a few minutes). A falling rerun rate is the evidence that stored
output is doing its job.

**N6. Small cleanups.** Strip terminal codes from output that already fits the
budget. Remove `Ref`/`Unref`. Add the integration test with a real Swamp model
chain (4.3), skipped when `swamp` is absent.

### Revised order

1. **N1** shell syntax. It is the most common habit and the most wasted call.
2. **N3 and N4** denial audit and descriptions, with the `find` defaults from 3.1.
3. **3.1** host-wide search rules, on the same engine as N1.
4. **N2** design for not killing long commands, then build it.
5. **N5** telemetry redaction and the report.
6. **3.4** operator rules.
7. **N6** cleanups.

Each item ships with a failing test first, run with `-race`, as one commit.

### Council result (supersedes the revised order above)

Five independent reviewers across three model families read the code and this
plan, then four voted on a synthesis: all approve-with-amendments. They found
that N1 and N2 would land on paths that were broken, and that some breakage did
damage (`mkdir -p out && cd out` created directories named `&&` and `cd`). The
foundations come first. Owner decisions: refuse shell syntax first and translate
later by telemetry; `job_wait` may return bounded output when terminal, opt-in
with `include_output: true`; no default hard timeout; `run`'s default kill stays
until the soft wait ships and is dropped in the same commit; mention matching
running jobs inside the "still running" response only; keep command text in
telemetry with `env` values redacted. Libraries: `mvdan.cc/sh/v3` for parsing
(first dependency); gojq and the Go MCP SDK deferred; stay with Go.

**Update, after Phase 1.** The "refuse first, translate later" decision was
reversed once it was clear that a weir that refuses an agent's first call is a
worse bash for that call, and that the point is to be a better tool than a shell,
not a stricter one. Habits that map exactly onto an option are now translated
and reported (`cd`, `NAME=value`, `git -C`, `2>&1`, here-documents, and pipes into
`head`, `tail`, `wc -l` and `grep`); each is checked against a real `sh`. Allowing
an interpreter such as `python3` is the other half: weir removes the shell, not
the ability to write a loop. `sort` and `uniq` stay refused because they are not
exactly reproducible.

**Update, policy.** The allowlist is no longer required. The default is any
command except the shells, because the allowlist did nothing for habits beyond
the shell names and cost operators setup (the head-to-head needed `apply.sh`,
`ls`, `cat` and the rest listed by hand). `--run-allow` stays for operators who
want a restricted set, and `--run-deny` adds names. Weir does not become the
policy boundary: it prints its mode at startup, and marks `run` and `job_start`
destructive and open-world and its read tools read-only, so a harness that
decides when to ask can see what it is under. Wrappers and interpreters still
reach a shell, and the README says so.

**Phase 0a (done).**
1. Command strings parsed with a POSIX parser; quoting matches `/bin/sh`
   (tested word for word). Shell syntax refused before anything runs.
2. Every refusal gives the corrected call (pipes to `filters`, `cd` to `cwd`,
   `NAME=value` to `env`, `&` to `job_start`).
3. `job_start` timeout optional: omitted inherits, 0 means no limit, negative is
   rejected. A `run` that times out names the `job_start` call.
4. Filters validated before the command starts (including jq compile). A filter
   that fails mid-run never kills a command whose output is stored. A stage that
   stops reading no longer blocks the command. `tail` no longer allocates by
   the requested count.
5. Telemetry: `env` values and inline assignment values redacted, files 0600,
   directory 0700 when weir creates it, and an unusable directory no longer
   stops weir from starting.
6. MCP `instructions` on `initialize`. Denials mention Swamp only when it can be
   used, list what is allowed, and suggest substitutes that exist here.

**Phase 0b (done).**
1. Job manager fails open: a corrupt job file is set aside, an unusable jobs
   directory means jobs run unrecorded, a job that cannot be recorded still runs
   and the caller is told it started, nothing starts once shutdown begins, a
   finished job drops its buffers, and several weirs sharing a jobs directory
   leave each other's live jobs alone (an `flock` per process).
2. The reader never blocks: a request beyond 16 in flight gets an immediate busy
   answer, `job_cancel` has reserved capacity, and `notifications/cancelled` stops
   the request's work and sends no response.
3. Log store: the tail buffer grows with the data, a live writer holds a lock the
   sweep respects, retention counts from commit, ids are unique across projects,
   `log_query` has `stream`, and a missing id no longer advises a rerun.
4. Responses: stderr counts toward the budget, filtered output shows its start and
   end, no response exceeds the wire limit and none loses its log reference, and
   `log_query` returns a page (200 lines or 32 KiB) by default.

**Phase 1 (design, then build).** A slow `run` is never killed and never loses its
handle.

*Design.*
- **Registration before spawn.** `run` registers with the job manager, in memory
  and in state `running` with origin `run`, before its process starts. It shows in
  `job_list` from that moment. A `run` that finishes inside its wait is dropped
  from the registry and never written to disk.
- **Execution outlives the request.** The command runs in a goroutine owned by the
  manager, with a context that does not come from the request. The existing
  pipeline is reused unchanged: filters, stderr budget, drain, stored log.
- **Soft wait.** The handler waits up to `--wait` seconds (default 20, 0 turns it
  off and blocks as before). Finished: the response is exactly what `run` returned
  before. Not finished: the run is adopted. Its record is written, and the response
  says it is still running as job X, shows the last lines, and gives the exact
  `job_wait`, `job_logs` and `job_cancel` calls. A client cancellation during the
  wait still kills the command; after adoption the request is gone and cannot.
- **Timeout.** Default none (`--timeout 0`), as decided. An explicit `timeout` is
  honored, inside or after the wait.
- **Output ownership.** Job records never embed output. The stored log holds it
  (`log_id`), the live tail is a memory ring, and a finished job's `job_logs`
  reads the stored log. With stored output off, output stays in memory for the
  life of the process and is not written to disk, which fixes `--log-dir off`
  leaking through job files.
- **`job_wait` returns the output** (`include_output` defaults to true; it started opt-in and a model that wrote its own call left it out and spent three calls fetching it) once the
  job is terminal: for an adopted run, the response `run` would have given.
- **Limits.** At most 16 adopted runs at once; beyond that `run` refuses before
  spawning. Matching running jobs (same command, same directory) are mentioned
  inside the "still running" response, nowhere else.
- **Shutdown.** Every running job, adopted runs included, is cancelled. The
  "still running" message says jobs end when the weir session ends.
- **Job file cleanup.** Expired summaries are kept for one more retention period,
  then the file and the entry are removed, at startup and every five minutes.

*Build order.* (1) Job records stop embedding output, `job_logs` reads the stored
log, file cleanup. (2) Runs registered and adoptable behind `--wait`, off by
default. (3) Turn the soft wait on, drop the default timeout, add `include_output`,
update the instructions and README, in one commit.

**Phase 1 (done).** All three steps shipped. A slow `run` is handed over to a job
after `--wait` (20 s by default) and is never stopped for taking long; the default
timeout is none; `job_wait` takes `include_output`; the instructions and tool
descriptions say so. Known limits: a run that finishes inside the wait and whose
response the client has already given up on is not listed afterwards (the wait is
shorter than common client timeouts for that reason); at most 32 runs may be
registered at once.

**Phase 2.** Translate only the forms telemetry shows are refused most and that
match `/bin/sh` exactly; `find` defaults; README `jq` snippets; delete
`Ref`/`Unref`.

Success measures: of responses that withheld output, the share followed by
`log_query` on that id within two calls (below 50% means change the response
format); refusals by construct (translate the top three).

## Work items

Detailed specs. The re-evaluation above overrides them. Items it cuts or reshapes
are kept here for the record and marked.

### Phase 1: job lifecycle (done)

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

**1.3 Concurrent request handling (F2). Done.**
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

**1.4 Orphan handling after SIGKILL of weir (F8). Cut.** *Rare, and a startup
sweep can kill the wrong process after PID reuse. Documented as a limitation.*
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
stated. The default budget is 100 lines or 6 KiB (`defaultViewLines`,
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
- The response budget is a server default (100 lines or 6 KiB, raised from
  40 and 4 KiB after a head-to-head run: a 47 line, 2 KB output was trimmed and
  the agent spent a call fetching a line it had already been shown; bytes are
  what cost context, so the line cap only guards against very short lines),
  whichever is hit first, settable per client and per request. Weir cannot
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

*Written before the re-evaluation. 3.2, 3.3 and 3.5 are cut. 3.1 and 3.4 are
reshaped into the rules engine and the N-items.*

**3.1 Host-wide search denial.** *Reshaped: make `find` easy to use well first,
then refuse host-wide roots with the corrected call.*
`find` already rejects `/`, `/proc`, `/sys`, `/dev`. Extend the default deny
list to `~`, `/Users`, `/home`, and the system root of any mounted volume.
Apply the same check to `rg` and `rg --files` when the path argument resolves
to a denied root, with the message "Ask the user for a narrower path."

**3.2 Per-subcommand flag policy (F5).** *Cut. Security, not habit.*
Allow entries gain a flag deny list, for example
`git:status;log;diff!--output,--ext-diff,--no-index` and `rg!--pre,--pre-glob`.
Flags are checked at any position after the subcommand, including `--flag=value`
and combined short forms where relevant. Unknown flags are allowed by default,
so the deny list stays small and legible.
Default recommended config updated in the README.

**3.3 Environment policy (F6).** *Cut, except redacting `env` values in
telemetry (N5). Security, not habit.*
- Deny these caller-supplied `env` keys: `PATH`, `LD_*`, `DYLD_*`, `GIT_*`,
  `RIPGREP_CONFIG_PATH`, `DENO_*`, `SHELL`, `HOME`.
- Redact `env` values in telemetry and job records. Keep names only.
- Denied keys return the same Swamp-first style feedback as a denied command.

**3.4 Rule-aware denial messages.** *Reshaped into a small rules engine that
the built-in rules also use.*
A denial may carry a configured explanation. Weir reads an optional
`--rules-file` of pattern-to-message entries (JSON). Weir ships no project
text. Example entries a team might write: writes to `/tmp` map to "Put scratch
files under the project's work directory"; `find /` maps to "Host-wide searches
are not allowed. Ask for a narrower path." The default denial text for `find /`
and the other built-in checks is generic and does not need this file.

**3.5 Writes outside the project.** *Cut. Operators can write a rule.*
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

**4.2 README and PLAN updates.** *README rewritten around the goal and brought
up to date. Keep it current as features land.*
Document the new flags, tools, and recommended config. Record the first
review findings that remain open as known limitations.

**4.3 Integration test with a real Swamp model chain.**
`PLAN.md` lists this as acceptance evidence for jobs and the repo does not
have it. Add it behind a build tag or skip when `swamp` is not installed.

## Working rules for this effort

- Go commands write to a log file and are filtered afterward, not piped.
- Nothing is pushed or opened as a PR without Jeremy's OK.
- Each item ships with a failing test first, run with `-race`, as one commit.

## Open questions for Jeremy

1. **Default log location.** Today: `$XDG_STATE_HOME/weir/logs`, falling back to
   `~/.local/state/weir/logs`. The alternatives are a prefixed directory under
   `/tmp` (for example `/tmp/weir-<user>`) or inside the project tree.
   - The state directory survives reboots and weir's own retention rules apply.
   - `/tmp` is cleaned by the operating system on its own schedule, so evidence
     can vanish earlier or later than weir intends. It needs a per-user 0700
     directory.
   - `~/.local/state` is not a macOS convention. `~/Library/Caches` is closer
     for disposable data.
2. **N1.** Is translating `cmd | head -N` into a filter right, or should weir
   only teach? Translation is cheaper for the agent. Teaching keeps the agent's
   habit unchanged.
3. **N2.** What should `filters` mean for a command that outlives the soft wait?
4. Separate PRs per phase, or one branch?

## Measured: weir against bash

An agent with `read` plus weir (no bash) and an agent with `read` plus bash were
given the same two prompts in a fresh copy of the same project, through `pi -p`
with the weir tools declared directly. Tasks: run a test suite whose verbose
output is about 5,100 lines with two failures in the middle ("which tests fail
and why"), and run a script that takes 45 seconds, prints a warning halfway and a
summary at the end ("report the summary line and any warnings"). Two models
(claude-sonnet-5.5, three trials per cell; kimi-k3, two). The harness is in
`~/weir-scratch/h2h` (`run-arm.sh`, `summarize.jq`, `trace.jq`), not in this
repository. The provider reports no token counts, so "KB" is the size of tool
results that entered the context.

All 22 sessions gave the right answer. Means per cell:

| model | task | arm | turns | calls | KB read |
|---|---|---|---|---|---|
| sonnet | tests | bash | 3.7 | 2.7 | 2.3 |
| sonnet | tests | weir | 4.0 | 5.0 | 4.8 |
| sonnet | apply | bash | 2.0 | 1.0 | 1.9 |
| sonnet | apply | weir | 3.0 | 2.0 | 3.2 |
| kimi | tests | bash | 4.5 | 5.0 | 27.3 |
| kimi | tests | weir | 4.5 | 4.5 | 3.9 |
| kimi | apply | bash | 2.5 | 1.5 | 2.1 |
| kimi | apply | weir | 3.0 | 2.0 | 3.2 |

What it shows:

- **Weir does not beat bash on a tidy run.** A capable agent with bash reads the
  test file, sees that `-v` is noisy, and runs its own `go test | grep`: two or
  three calls and 2 KB. Weir costs a turn or two more (it explores with `find`,
  and one command per call cannot batch `ls; cat a b c`).
- **Weir bounds the bad run.** One kimi bash session took a 53 KB result into its
  context; the same model with weir peaked at 18 KB before the fixes below and
  4.8 KB after.
- **A slow command costs one extra turn.** Bash blocks for the 45 seconds in one
  call. Weir hands over at 20 seconds, so the agent makes a second call. That is
  the price of never killing a command and of not depending on a client timeout.
- **Neither model wrote shell syntax once it saw the tool list.** No pipe or `&&`
  reached weir in any of the 10 weir sessions that are kept, so the translations
  in this plan were not exercised by these tasks. In the bash arm 9 of 18
  commands carried `2>&1` and 9 carried a pipe. In the weir arm, 7 of 14 `run`
  calls used `merge_stderr` and one used `filters`, taken from the tool
  description without being told to.

What reading the traces changed, each fixed test-first:

- `./apply.sh` failed with "not found in PATH": the allowlist is by name and the
  lookup ignored the path. A weir agent took 8 calls and 5 errors for a one-line
  task. (`9a0df76`)
- A regex with lookahead gave no way forward. (`b6ff34d`)
- A 47-line, 2 KB log was trimmed by a 40-line cap and the agent spent a call on a
  line it had been shown. The default is now 100 lines or 6 KiB (`5df98a0`). That
  alone made a failing test run more expensive, because the first screen filled
  with noise, so output that does not fit now gets a digest of half the budget
  (`e72ade7`).
- A model wrote its own `job_wait` call without `include_output` and spent three
  calls fetching the result it had waited for; the output is now the default.
  The same model asked `log_query` for `lines: "-30"`, which was an error; it now
  means the last 30 lines. (`5085fca`)

What it does not show, and the limits of the measurement: two tasks, one project,
two models, two or three trials each, a provider with no token counts. pi's
default is not to declare MCP tools at all (`exposure: codemode`), and
`--tools read` hid them even so, so a default pi setup cannot choose weir over
bash; the experiment set `exposure: direct` and listed `mcp__weir__*` in
`--tools`. How the weir tools are exposed is a client decision that decides
adoption more than anything here.
