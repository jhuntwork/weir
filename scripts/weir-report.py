#!/usr/bin/env python3
"""Report on how agents use weir, from weir's metrics and Claude Code transcripts.

Usage:
  python3 scripts/weir-report.py [--since YYYY-MM-DD] [--metrics DIR] [--transcripts DIR]

Reads:
  weir metrics   $XDG_DATA_HOME/weir/metrics (default ~/.local/share/weir/metrics),
                 one JSONL file a day, one record per run, find or refusal.
  transcripts    ~/.claude/projects, Claude Code session files. They hold what the
                 metrics do not: log_query and job calls, the size of every
                 response, and the Bash calls from before weir, as a baseline.
                 Pass --transcripts "" to skip them.

The output is plain text, one section per question. Numbers are signals to look
into, not verdicts: a rerun can be the right call, and a long response can be
what the agent needed.
"""

import argparse
import collections
import glob
import json
import os
import re
import sys
from datetime import datetime, timedelta

Counter = collections.Counter

SOFT_WAIT_MS = 20_000
RERUN_WINDOW = timedelta(minutes=10)
# Interpreters that read a script on stdin: the same command text can be a
# different program each time, so without a stdin digest it is not a rerun.
STDIN_INTERPRETERS = {"python3", "python", "node", "deno", "ruby", "perl"}

BASH_HABITS = [
    ("| head/tail", r"\|\s*(head|tail)\b"),
    ("cd ... &&", r"^\s*cd\s"),
    ("2>&1", r"2>&1"),
    ("| grep", r"\|\s*grep\b"),
    ("sleep", r"\bsleep\b"),
]


def parse_ts(s):
    return datetime.fromisoformat(s.replace("Z", "+00:00"))


def pct(n, d):
    return f"{100 * n / d:.0f}%" if d else "-"


def dist(values):
    """median, p90, max and mean of a list of sizes, as one line."""
    if not values:
        return "none"
    v = sorted(values)
    n = len(v)
    return (f"n={n} median={fmt_bytes(v[n // 2])} p90={fmt_bytes(v[int(n * 0.9)])} "
            f"max={fmt_bytes(v[-1])} mean={fmt_bytes(sum(v) // n)}")


def fmt_bytes(n):
    return f"{n} B" if n < 1024 else f"{n / 1024:.1f} KB"


def top(counter, k=8):
    return ", ".join(f"{key} {n}" for key, n in counter.most_common(k)) or "none"


class Report:
    def __init__(self):
        self.lines = []

    def section(self, title):
        self.lines.append("")
        self.lines.append(f"## {title}")

    def add(self, text=""):
        self.lines.append(text)

    def text(self):
        return "\n".join(self.lines).strip() + "\n"


# --- weir metrics -----------------------------------------------------------

def load_metrics(directory, since):
    records = []
    for path in sorted(glob.glob(os.path.join(directory, "*.jsonl"))):
        day = os.path.basename(path)[:10]
        if since and day < since:
            continue
        with open(path, errors="replace") as f:
            for line in f:
                try:
                    records.append(json.loads(line))
                except json.JSONDecodeError:
                    pass
    return records


def command_name(r):
    """The program a record ran. A refusal record has no executable, so it is
    read from the command text."""
    if r.get("executable"):
        return r["executable"]
    words = (r.get("command") or "").split()
    return os.path.basename(words[0]) if words else None


def report_calls(rep, calls):
    """Call records: one per answered tools/call, with the size of the answer."""
    rep.section("Weir metrics: calls")
    if not calls:
        rep.add("No call records (weir before session and response_bytes were recorded).")
        return
    sessions = Counter(c.get("session") for c in calls)
    clients = Counter(f"{c.get('client') or '?'} {c.get('client_version') or ''}".strip() for c in calls)
    rep.add(f"{len(calls)} calls in {len(sessions)} sessions. Clients: {top(clients, 5)}")
    rep.add(f"Errors: {top(Counter(c.get('tool') for c in calls if c.get('is_error')))}; "
            f"cancelled: {sum(1 for c in calls if c.get('cancelled'))}")
    views = [v for c in calls for v in c.get("step_views", [])]
    if views:
        rep.add("Sequence steps in returned answers: " + top(Counter(v["view"] for v in views)))
        rep.add("Reasons for summaries or pointers: " + top(Counter(
            v["reason"] for v in views if v.get("reason"))))
    rep.add("Response sizes (bytes of text weir returned):")
    by_tool = collections.defaultdict(list)
    for c in calls:
        if not c.get("cancelled"):
            by_tool[c.get("tool")].append(c.get("response_bytes", 0))
    for tool, sizes in sorted(by_tool.items(), key=lambda kv: -len(kv[1])):
        rep.add(f"  {tool:12} {dist(sizes)}")
    rep.add(f"  {'all':12} {dist([s for v in by_tool.values() for s in v])}")
    per_session = [sum(c.get("response_bytes", 0) for c in calls if c.get("session") == s) for s in sessions]
    counts = sorted(sessions.values())
    rep.add(f"Per session: median {counts[len(counts) // 2]} calls, max {counts[-1]}; text returned {dist(per_session)}")


def report_costs(rep, runs, calls):
    """Count each response once, including reads in a later session."""
    rep.section("Execution costs in the selected window")
    starts = [c for c in calls if c["tool"] in {"run", "job_start"}]
    jobs = {c["job_id"]: c for c in starts if c.get("job_id")}
    steps = collections.defaultdict(list)
    owners = collections.defaultdict(set)
    for row in runs + calls:
        job = row.get("job_id")
        if not job:
            continue
        if row.get("log_id"):
            owners[row["log_id"]].add(job)
        if row.get("event") != "call":
            steps[job].append(row)

    # Log IDs can outlive a session. Never guess between two possible owners.
    reads = collections.defaultdict(list)
    unmatched = []
    for c in calls:
        if c["tool"] == "log_query":
            candidates = owners.get(c.get("log_id"), set())
            job = next(iter(candidates)) if len(candidates) == 1 else None
        elif c["tool"] in {"job_wait", "job_get", "job_logs", "job_cancel"}:
            job = c.get("job_id")
        else:
            continue
        if job in jobs:
            reads[job].append(c)
        else:
            unmatched.append(c)

    def size(c):
        return 0 if c.get("cancelled") else c.get("response_bytes", 0)

    missing = [c for c in starts if not c.get("job_id")]
    rep.add(f"Starts with job IDs: {len(jobs)} of {len(starts)}. "
            f"Unlinked starts: {len(missing)} ({sum(map(size, missing)):,} bytes). "
            f"Unmatched follow-ups: {len(unmatched)} ({sum(map(size, unmatched)):,} bytes).")
    groups = collections.defaultdict(Counter)
    for job, start in jobs.items():
        group = (start.get("client") or "unknown", start.get("server_version") or "unknown")
        totals = groups[group]
        commands = steps[job]
        follow = reads[job]
        initial = size(start)
        later = sum(map(size, follow))
        totals.update(starts=1, initial=initial, later=later, calls=len(follow))
        logs = {r["log_id"] for r in commands if r.get("log_id")}
        queried = {c.get("log_id") for c in follow if c["tool"] == "log_query"
                   and not c.get("is_error") and not c.get("cancelled")}
        totals.update(logs=len(logs), queried=len(logs & queried))
        if not commands or any("output_bytes_pre" not in r and not r.get("empty_output")
                               for r in commands):
            totals["unknown"] += 1
            continue
        if any(r.get("sequence_id") for r in commands):
            numbers = sorted(r.get("step", 0) for r in commands)
            if numbers != list(range(1, len(commands) + 1)):
                totals["unknown"] += 1
                continue
        if start.get("outcome") == "running" and not any(
                not c.get("cancelled") and c.get("outcome") in {"succeeded", "failed", "cancelled"}
                and c["tool"] in {"job_wait", "job_get", "job_logs"} for c in follow):
            totals["pending"] += 1
            continue
        totals.update(measured=1, raw=sum(r.get("output_bytes_pre", 0) for r in commands),
                      returned=initial + later)

    for (client, version), t in sorted(groups.items()):
        rep.add(f"{client}, Weir {version}: {t['starts']} starts, {t['initial']:,} initial bytes, "
                f"{t['calls']} follow-ups adding {t['later']:,} bytes, "
                f"{t['initial'] + t['later']:,} bytes total. "
                f"Stored run logs read: {t['queried']} of {t['logs']}.")
        rep.add(f"  Missing command data: {t['unknown']}. Handovers without observed completion: "
                f"{t['pending']}. Comparable executions: {t['measured']}.")
        if t["measured"]:
            rep.add(f"  Raw output {t['raw']:,} bytes, responses {t['returned']:,} bytes, "
                    f"raw minus responses {t['raw'] - t['returned']:+,} bytes.")
    rep.add("Follow-ups count log queries and job calls linked to starts in this window. "
            "Response bytes include formatting. Later reads outside the window are unknown.")


def report_metrics(rep, records):
    calls = [r for r in records if r.get("event") == "call"]
    records = [r for r in records if r.get("event") != "call"]
    rep.section("Weir server versions")
    for label, rows in (("Commands", records), ("Calls", calls)):
        versions = Counter(r.get("server_version") or "unknown" for r in rows)
        rep.add(f"{label}: {top(versions, len(versions))}")
    report_calls(rep, calls)
    runs = [r for r in records if r.get("tool") == "run"]
    report_costs(rep, runs, calls)
    days = sorted({r["ts"][:10] for r in records})
    rep.section("Weir metrics")
    if not records:
        rep.add("No records.")
        return
    rep.add(f"{len(records)} records, {days[0]} to {days[-1]}. By day: "
            + ", ".join(f"{d} {n}" for d, n in sorted(Counter(r['ts'][:10] for r in records).items())))
    rep.add(f"Tools: {top(Counter(r.get('tool') for r in records))}")
    rep.add(f"Projects: {top(Counter(r.get('cwd') for r in runs), 10)}")
    rep.add(f"Commands: {top(Counter(command_name(r) for r in runs), 15)}")

    rep.section("Refusals and recovery")
    refused = [(i, r) for i, r in enumerate(records) if not r.get("allowed") or r.get("rejection_reason")]
    rep.add(f"{len(refused)} of {len(records)} records ({pct(len(refused), len(records))}). "
            f"Reasons: {top(Counter(r.get('rejection_reason') for _, r in refused))}")
    recovered = 0
    for i, r in refused:
        nxt = records[i + 1] if i + 1 < len(records) else None
        ok = (nxt is not None and nxt.get("allowed") and not nxt.get("rejection_reason")
              and command_name(nxt) == command_name(r)
              and parse_ts(nxt["ts"]) - parse_ts(r["ts"]) < timedelta(minutes=2))
        recovered += ok
        mark = "recovered" if ok else "NOT recovered"
        rep.add(f"  {r['ts'][:16]} {r.get('rejection_reason')}: {r.get('command', '')[:80]}  [{mark}]")
    rep.add(f"Recovered by the next call (same command name, within 2 min): {recovered} of {len(refused)}.")

    rep.section("Structured calls")
    seqs = Counter(r["sequence_id"] for r in runs if r.get("sequence_id"))
    rep.add(f"Translated shell habits: {top(Counter(t for r in records for t in r.get('translated', [])))}")
    rep.add(f"Sequences: {len(seqs)}, steps each: "
            + ", ".join(f"{k}:{v}" for k, v in sorted(Counter(seqs.values()).items())))
    rep.add(f"Filters: {top(Counter(f.get('type') for r in runs for f in r.get('filters', [])))}")
    ok_exit = [r for r in runs if "ok_exit" in r]
    rep.add(f"ok_exit: {len(ok_exit)} runs; lists {top(Counter(json.dumps(r['ok_exit']) for r in ok_exit), 5)}; "
            f"broad lists (3+ codes) on {top(Counter(r.get('executable') for r in ok_exit if len(r['ok_exit']) > 2), 5)}")

    rep.section("Output and time")
    rep.add(f"Truncated views: {sum(1 for r in runs if r.get('truncated'))} of {len(runs)} runs")
    rep.add(f"max_lines 0 (no bound) asked for: {top(Counter(r.get('executable') for r in runs if r.get('requested_max_lines') == 0), 5)}")
    timed = [r for r in runs if "requested_timeout" in r]
    rep.add(f"timeout set on {len(timed)} runs ({pct(len(timed), len(runs))}); values {top(Counter(r['requested_timeout'] for r in timed), 6)}")
    slow = [r for r in runs if r.get("duration_ms", 0) > SOFT_WAIT_MS]
    rep.add(f"Runs past the soft wait (~20s): {len(slow)}; {top(Counter(r.get('executable') for r in slow), 5)}")
    pre_post = [r for r in runs if "output_lines_pre" in r]
    if pre_post and all(r.get("output_lines_pre") == r.get("output_lines_post") for r in pre_post):
        rep.add("output_lines_pre always equals output_lines_post, so output reduction cannot be measured from metrics.")

    rep.section("Reruns (same command and cwd within 10 min)")
    last, reruns = {}, []
    skipped = 0
    for r in runs:
        # Records with stdin_sha256 can be compared by their stdin. Older records
        # of interpreters cannot: their script was not recorded.
        if r.get("executable") in STDIN_INTERPRETERS and not r.get("stdin_sha256"):
            skipped += 1
            continue
        key = (r.get("command"), r.get("cwd"), r.get("stdin_sha256"))
        if key in last and parse_ts(r["ts"]) - parse_ts(last[key]["ts"]) < RERUN_WINDOW:
            reruns.append((r, last[key]))
        last[key] = r
    changed = [r for r, p in reruns
               if r.get("filters") != p.get("filters") or r.get("requested_max_lines") != p.get("requested_max_lines")]
    rep.add(f"{len(reruns)} reruns, matching stdin by its digest; {skipped} interpreter runs from before "
            f"stdin_sha256 was recorded left out. "
            f"After a truncated view: {sum(1 for _, p in reruns if p.get('truncated'))}. "
            f"With different filters or max_lines (a guess at the output size): {len(changed)}.")
    rep.add(f"Most repeated: {top(Counter(r.get('command', '')[:60] for r, _ in reruns), 6)}")
    rep.add("Build and test loops after edits are expected here; a rerun of a read-only command is the habit to watch.")


# --- Claude Code transcripts --------------------------------------------------

def text_of(content):
    if isinstance(content, list):
        return "".join(x.get("text", "") for x in content if isinstance(x, dict))
    return content or ""


def load_transcripts(directory, since):
    """Tool calls, in order per session file, each with its result.

    A resumed or continued session can repeat earlier messages in a new file,
    and a result can land in another file than its call, so calls are kept
    once by id and results are matched by id across all files."""
    calls = []
    by_id = {}
    results = {}
    for path in sorted(glob.glob(os.path.join(directory, "**", "*.jsonl"), recursive=True)):
        with open(path, errors="replace") as f:
            for line in f:
                try:
                    e = json.loads(line)
                except json.JSONDecodeError:
                    continue
                msg = e.get("message")
                content = msg.get("content") if isinstance(msg, dict) else None
                if not isinstance(content, list):
                    continue
                ts = e.get("timestamp", "")
                for c in content:
                    if not isinstance(c, dict):
                        continue
                    if c.get("type") == "tool_use":
                        if (since and ts[:10] < since) or c.get("id") in by_id:
                            continue
                        call = {"file": path, "ts": ts, "name": c.get("name", ""),
                                "input": c.get("input") or {}, "result": None, "error": False}
                        by_id[c.get("id")] = call
                        calls.append(call)
                    elif c.get("type") == "tool_result":
                        results.setdefault(c.get("tool_use_id"), c)
    for id_, call in by_id.items():
        r = results.get(id_)
        if r is not None:
            call["result"] = text_of(r.get("content"))
            call["error"] = bool(r.get("is_error"))
    return calls


def report_transcripts(rep, calls):
    weir = [c for c in calls if c["name"].startswith("mcp__weir__")]
    bash = [c for c in calls if c["name"] == "Bash"]
    for c in weir:
        c["tool"] = c["name"][len("mcp__weir__"):]

    rep.section("Transcripts: weir calls")
    if not weir:
        rep.add("No weir calls found.")
    else:
        sessions = {c["file"] for c in weir}
        rep.add(f"{len(weir)} calls in {len(sessions)} session files: {top(Counter(c['tool'] for c in weir), 12)}")
        rep.add(f"Errors: {top(Counter(c['tool'] for c in weir if c['error']))}")
        rep.add("Response sizes (bytes of text the agent read):")
        by_tool = collections.defaultdict(list)
        for c in weir:
            if c["result"] is not None:
                by_tool[c["tool"]].append(len(c["result"]))
        for tool, sizes in sorted(by_tool.items(), key=lambda kv: -len(kv[1])):
            rep.add(f"  {tool:12} {dist(sizes)}")
        rep.add(f"  {'all':12} {dist([s for v in by_tool.values() for s in v])}")

        rep.section("Transcripts: what led to log_query")
        why = Counter()
        prev = {}
        for c in weir:
            if c["tool"] == "log_query":
                p = prev.get(c["file"])
                r = (p or {}).get("result") or ""
                if p is None:
                    kind = "unknown"
                elif re.search(r"\d+\. `.*log_query", r):
                    kind = "a sequence step's pointer"
                elif "truncated=true" in r:
                    kind = "a truncated view"
                elif "Still running" in r or p["tool"].startswith("job"):
                    kind = "a job or handover"
                elif "full_output=log_query" in r:
                    kind = "a full_output pointer"
                else:
                    kind = "other"
                why[kind] += 1
            else:
                prev[c["file"]] = c
        queries = [c for c in weir if c["tool"] == "log_query"]
        per_log = Counter(c["input"].get("id") for c in queries)
        rep.add(f"{len(queries)} log_query calls over {len(per_log)} logs. After: {top(why)}")
        rep.add(f"Queries per log: " + ", ".join(f"{k}x:{v}" for k, v in sorted(Counter(per_log.values()).items())))
        rep.add(f"Selectors used: {top(Counter(','.join(sorted(k for k in c['input'] if k != 'id')) or '(none)' for c in queries))}")

        rep.section("Transcripts: jobs")
        waits = Counter(c["input"].get("id") for c in weir if c["tool"] == "job_wait")
        rep.add(f"job_wait calls per job: " + ", ".join(f"{k}x:{v}" for k, v in sorted(Counter(waits.values()).items())))
        rep.add(f"job_wait timeouts: {top(Counter(str(c['input'].get('timeout')) for c in weir if c['tool'] == 'job_wait'), 6)}")

    rep.section("Transcripts: Bash, for comparison")
    if not bash:
        rep.add("No Bash calls in this period.")
        return
    days = sorted({c["ts"][:10] for c in bash if c["ts"]})
    rep.add(f"{len(bash)} Bash calls, {days[0] if days else '?'} to {days[-1] if days else '?'}")
    rep.add(f"Response sizes: {dist([len(c['result']) for c in bash if c['result'] is not None])}")
    habits = Counter()
    for c in bash:
        cmd = c["input"].get("command", "")
        for name, pattern in BASH_HABITS:
            if re.search(pattern, cmd):
                habits[name] += 1
    rep.add("Habits weir replaces: " + ", ".join(f"{n} {pct(habits[n], len(bash))}" for n, _ in BASH_HABITS))


def main():
    data_home = os.environ.get("XDG_DATA_HOME") or os.path.expanduser("~/.local/share")
    ap = argparse.ArgumentParser(description=__doc__.splitlines()[0])
    ap.add_argument("--since", help="only data from this day on (YYYY-MM-DD)")
    ap.add_argument("--metrics", default=os.path.join(data_home, "weir", "metrics"))
    ap.add_argument("--transcripts", default=os.path.expanduser("~/.claude/projects"),
                    help='Claude Code projects directory; "" to skip')
    args = ap.parse_args()

    rep = Report()
    rep.add("# weir usage report" + (f" since {args.since}" if args.since else ""))
    report_metrics(rep, load_metrics(args.metrics, args.since))
    if args.transcripts:
        report_transcripts(rep, load_transcripts(args.transcripts, args.since))
    sys.stdout.write(rep.text())


if __name__ == "__main__":
    main()
