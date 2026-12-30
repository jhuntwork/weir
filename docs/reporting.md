# Reporting

Run `weir report` for an offline report or call the MCP `report` tool.
Both read existing daily metrics and optional transcripts. Neither reruns
commands. A full report may include command text and project paths.
Review it before sharing.

| CLI option | MCP argument | Effect |
| --- | --- | --- |
| `--since YYYY-MM-DD` | `since` | Include this UTC date and later records |
| `--metrics DIR` | `metrics_dir` | Read another metrics directory |
| `--transcripts DIR` | `transcripts_dir` | Inspect one transcript tree |
| `--transcripts ""` | `include_transcripts: false` | Skip transcripts |
| `--behavior-only` | `behavior_only: true` | Show aggregate diagnostics |

The CLI uses Weir’s default metrics directory. Pass `--metrics` if the server
uses a custom `--metrics-dir`. The MCP tool uses its server’s directory.

The full CLI report keeps the former offline script’s Claude Code default
(`~/.claude/projects`). The MCP tool also checks `~/.codex/sessions` and
`~/.pi/agent/sessions`. To migrate a script, replace the Python invocation
with `weir report` and keep its flags. The text layout can differ.

The report covers refusals and recovery, translated requests, repeated
commands, response sizes, and execution costs including follow-up reads.
The transcript comparison weights Bash response sizes by Weir’s observed
mix of commands with at least ten results on each side. Differences in
tasks, tool framing and time periods still affect that comparison.

## Investigate repeated work

Use `weir report --behavior-only` or pass these arguments to the MCP tool.
Choose a UTC start date covered by your retained metrics.

```json
{"behavior_only": true, "since": "2026-12-15"}
```

This mode omits raw commands, paths and identifiers. It skips transcripts
unless you pass `--transcripts DIR` on the CLI or set
`include_transcripts: true` in MCP. With that option,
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
See the [notification experiment](notification-experiment.md) for
measurement rules and proposed targets. Notifications remain disabled.

## Inspect the raw metrics

For the queries below, substitute your metrics directory if you set `--metrics-dir`.

Shell habits still being refused, by kind. Compare rates across similar workloads.

```sh
cat ~/.local/share/weir/metrics/*.jsonl \
  | jq -r 'select((.rejection_reason // "") | startswith("shell.")) | .rejection_reason' \
  | sort | uniq -c | sort -rn
```

Habits that were translated and run, by kind (`cd`, `env`, `merge-stderr`, `stdin`,
`git-C`, `pipe.head`, `pipe.grep`, ...). A habit that is common here is one worth
stating in the instructions.

```sh
cat ~/.local/share/weir/metrics/*.jsonl \
  | jq -r 'select(.translated) | .translated[]' | sort | uniq -c | sort -rn
```

Commands run more than once in the same directory. A repeat may be intentional if the files changed.

```sh
cat ~/.local/share/weir/metrics/*.jsonl \
  | jq -s -r '[.[] | select(.event==null and .tool=="run" and .allowed==true)]
      | group_by(.cwd + "\u0000" + .command)
      | map(select(length > 1) | {command: .[0].command, times: length})
      | sort_by(-.times) | .[] | "\(.times)x  \(.command)"'
```
