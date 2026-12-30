# Measuring execution reuse

The dashboard observes log reads. Whether an agent would otherwise have
rerun a command depends on its tools and decisions. Use two different
experiments to separate those questions.

## Fixed inspection benchmark

On Linux or macOS, run the installed binary from any directory. The
benchmark uses the system's `sh`, `tail`, `grep` and `sed` for the shell
comparisons. The producer and MCP server run from the same Weir binary.
No checkout, Go toolchain, Python interpreter, network or model is needed.

```sh
weir benchmark --trials 7
```

The default is five trials per workload and method. Each trial uses a
fresh temporary directory for generated files, logs, metrics and job state.
Results go to standard output as CSV.

Each trial generates 10,000 lines and requests the last 60, a numbered
search result and lines 512–514. Weir checks that all three methods
return the same requested lines and verifies the number of producer starts.
It also compares the recorded wire bytes with the actual sizes of the
three MCP tool replies, including their trailing newlines.

- **rerun** pipes the producer to tail, grep and sed in separate runs.
- **saved** redirects the first run to a file and reads it three times.
- **weir** requests a tail filter and uses two log queries on the stored output.

Weir shuffles method order and reports medians. Work is the number
of square roots computed per line. Wall time includes the three requests
after server initialization. CPU time includes child processes and Weir
startup and shutdown, excluding the benchmark driver. CPU time is a resource
proxy. Measuring energy would require separate hardware counters.

### Local example

Seven trials per method and workload on one Linux host produced the
following medians. Timing depends on hardware, filesystem and load.

| Work | Method | Starts | Wall ms | CPU ms | Text bytes | MCP reply bytes |
| ---: | --- | ---: | ---: | ---: | ---: | ---: |
| 0 | rerun | 3 | 17.5 | 24.0 | 836 | — |
| 0 | saved | 1 | 12.1 | 12.3 | 836 | — |
| 0 | weir | 1 | 11.4 | 19.8 | 986 | 1,285 |
| 200 | rerun | 3 | 32.1 | 40.1 | 1,088 | — |
| 200 | saved | 1 | 18.5 | 18.7 | 1,088 | — |
| 200 | weir | 1 | 18.2 | 30.4 | 1,238 | 1,537 |

The two approaches that retained output took similar wall time. Saving
output in a file used less CPU than Weir in both workloads.
Weir included
150 extra text bytes for log references and metadata. Shell text counts
are stdout only. A native harness may add its own framing. The benchmark
does not measure that overhead, token usage or how often agents choose
to rerun a command.

## Matched agent trials

Use the following procedure to evaluate actual behavior independently of
the scripted benchmark.

1. Freeze the model, harness version, reasoning settings, instructions and
   repository revision. Prepare a reproducible test failure, a large diff
   review and a log investigation with known answers. Include a short task
   requiring only one command. Define correctness checks before running.
2. For each task, create two clean worktrees at the same commit with the
   same fixtures. Use fresh agent sessions with identical prompts and budgets.
   Randomize which runs first. In one enable native shell tools and disable
   Weir. In the other enable Weir and disable native shell tools. Keep all
   unrelated permissions and tools identical. Allow the shell agent to use
   pipes and save output. Do not instruct either agent how to inspect it.
3. Start with ten pairs per task. Log the seed, order, task, outcome, elapsed
   time, command and tool counts, cumulative subprocess CPU time and actual
   result text bytes on each side. Count producer executions separately
   from retrievals. Record full transport bytes only if available for both
   harnesses. Keep raw traces local and remove secrets from summaries.
4. Capture input, cached input and output tokens from the model usage
   records for the entire task, including tool definitions and follow-ups.
   Record actual billed cost when available. Mark unavailable values missing.
   Never convert output reduction to a token or dollar claim.
5. Compare correctness first and retain failed or timed-out trials. Report
   paired differences and their spread by task, including results where
   the shell saved output. Check order and cache effects. Treat differences
   smaller than run-to-run variability as inconclusive.

### Historical Pi comparison

An earlier experiment used one project and two tasks. In fresh copies of
the project, Pi had file read access plus either Bash or directly exposed
Weir tools. The tests task asked which two tests failed and why in about
5,100 lines of output. The apply task asked for the summary and warnings
from a 45-second script.

The table gives means for Claude Sonnet 5.5 and Kimi K3. KB measures tool
result text entering context. The provider supplied no token counts.

| Model | Task | Tool | Turns | Calls | KB read |
| --- | --- | --- | ---: | ---: | ---: |
| sonnet | tests | bash | 3.7 | 2.7 | 2.3 |
| sonnet | tests | weir | 4.0 | 5.0 | 4.8 |
| sonnet | apply | bash | 2.0 | 1.0 | 1.9 |
| sonnet | apply | weir | 3.0 | 2.0 | 3.2 |
| kimi | tests | bash | 4.5 | 5.0 | 27.3 |
| kimi | tests | weir | 4.5 | 4.5 | 3.9 |
| kimi | apply | bash | 2.5 | 1.5 | 2.1 |
| kimi | apply | weir | 3.0 | 2.0 | 3.2 |

Both tools produced correct answers in all reported sessions. Sonnet read
less text with Bash on the tests task, while Kimi read less with Weir.
One Kimi Bash session brought 53 KB into context. On the 45-second task,
Weir handed the command over to a job after 20 seconds, adding a wait call
for both models.

Treat these results as exploratory. The original notes list three trials
per Sonnet condition and two per Kimi condition, which account for 20 of
the 22 reported sessions. The harness and traces are outside this repository.
Use the matched procedure above for comparisons with current versions.
