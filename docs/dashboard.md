# Local dashboard

Run `weir dashboard` in a separate terminal and open
[127.0.0.1:8787](http://127.0.0.1:8787/). Stop it with Ctrl+C.
Use `--port` to change the port or `--metrics-dir` to match a custom
server metrics directory. One dashboard covers all sessions writing there.

![Weir dashboard with 24 hours of sample data](dashboard.png)

## Reading the metrics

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
could discard the same bytes. See the [reuse benchmark](execution-reuse.md)
for a comparison with both rerunning a command and saving its output.

The version table groups records by the Weir version that wrote them.
It compares average response bytes per call, raised or disabled byte limits
per run, log queries, accepted nonzero exits with broad lists and overlapping
waits per timed repeat. The [behavior report](reporting.md#investigate-repeated-work)
explains the matching rules. Older records without a version appear as
`Unknown`. Compare similar workloads before attributing a change to a release.

The server binds to IPv4 loopback. Other local users can see client names,
executable names and statistics. It omits arguments, working directories,
environment variables and command output.
