# Storage and retention

Weir stores [command output](tools.md#stored-output) separately from metrics.
Disabling logs leaves metrics enabled.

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
trimmed before others, so one noisy project does not push out another's logs. A single log is
capped at a quarter of the budget, and at most 16 MiB: past that it keeps its
first and last part, with a marker for the gap.

Logs hold whatever a command printed, including any secrets. Weir does not
redact them. Use `--log-dir off` for an environment where that is a problem.

## Metrics

**--metrics-dir**, **--metrics-retention**: where weir records one JSON line per
command attempt, including denied ones, and how long to keep them. Defaults to
`$XDG_DATA_HOME/weir/metrics` (or `~/.local/share/weir/metrics`) and 30 days.

### Command and call records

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

### Privacy and file permissions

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
