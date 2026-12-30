# Job completion notification experiment

## Question

Can a completion event reduce calls and text returned to the agent while
preserving access to the result? Keep the experiment off by default. The
current implementation collects a baseline and provides a recording hook.
It does not send notifications.

## Design

1. Run the same build with the same wait guidance in both arms. Start with
   one client that supports push. Record the client version and Weir build
   with each trial. Keep a separate metrics directory for each arm.
2. In the control, use normal waits. In the treatment, send one terminal
   event with the job ID and state. Leave output in Weir. Retain the usual
   wait and log tools and fall back to them if the channel is unavailable.
   Never include command arguments, environment, paths or output in events.
3. Randomize the order of paired sessions. Match on workload, duration,
   output size, client version and explicit start versus handed-over run.
   Include quick and slow successes, failures, empty output and sequences.
   Exercise cancellation, disconnect, duplicate delivery, rejected writes,
   unsupported clients and disabled metrics separately as compatibility tests.
4. Use isolated sessions with jobs whose results the agent must retrieve.
   Check the final answer against a known result. Include at least 100
   successful or failed completions per arm across at least ten sessions
   per arm before making a rollout decision. These are pilot targets.
   Extend the trial if differences are small or workloads are unbalanced.
5. Allow ten minutes after the last completion. Make an ordinary call such
   as `job_list` in each arm to establish the end of observation. Run
   `report` with `behavior_only: true` and the relevant `metrics_dir`.
   Keep all trial records, including starts and late responses. Compare
   matched sessions as well as totals. Do not pool unrelated production runs.

## Proposed decision criteria

| Measure | Pilot target |
| --- | --- |
| Concurrent waits | Zero treatment jobs with more than one simultaneous wait in the single-agent trial |
| Wait calls per eligible job | At least 50% fewer than control |
| Follow-up and notification text bytes per eligible job | At least 10% fewer than control |
| Result response within ten minutes | No decline from control and no missing required results in the scripted trials |
| Retrieval latency | Median no higher than control and p95 no more than one second above control |
| Correctness and compatibility | All expected results correct, no duplicate terminal events, no delivery to the wrong session, all fallback tests pass |

When a control value is zero, require zero in treatment for that metric.
Stop on any privacy leak, incorrect result or failed fallback. If targets
are missed, keep notifications disabled and inspect the affected trials.
A lower byte count alone is insufficient.

## Reading the measurements

- A `job_finished` row records the terminal transition of a background job.
  `peak_waiters` counts simultaneous waits registered on that job, with zero
  omitted. Inline runs do not generate completion rows. Older metrics lack
  this coverage. A crash can leave no terminal record. Reconcile the trial
  manifest with completion counts before comparing arms.
- The report uses the latest metric timestamp as the observation cutoff.
  Eligible jobs succeeded or failed at least ten minutes earlier. Cancelled
  jobs and recent completions are separate. Wait counts and follow-up text
  cover linked calls from the start of the sample through ten minutes after
  completion, including waits before completion. They exclude the initial
  command response. Compare complete samples. These bytes omit protocol
  framing, model inputs and tool schemas.
- First result means the first recorded terminal `job_wait` with output enabled,
  terminal `job_logs`, or successful `log_query` linked by an unambiguous log
  ID after completion. Status queries, errors and cancelled calls do not
  qualify. The latency distribution includes late results and excludes jobs
  without a result response. Check coverage alongside latency. A response
  proves neither receipt nor comprehension.
- The future adapter calls `RecordJobNotification` for `sent`, `send_failed`
  and explicit `acknowledged` events. Supply the text byte count for a
  successful write and zero otherwise. A transport write alone cannot prove
  client delivery. If a client offers no receipt, report delivery as unknown.
  A later read is an association, not proof the event caused the read.
  Test the adapter with a controlled recipient before enabling a pilot.
