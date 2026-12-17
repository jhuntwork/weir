#!/usr/bin/env python3
"""Report on how agents use weir, from weir's metrics and Claude Code transcripts.

Usage:
  python3 scripts/weir-report.py [--since YYYY-MM-DD] [--metrics DIR] [--transcripts DIR]

Reads:
  weir metrics   $XDG_DATA_HOME/weir/metrics (default ~/.local/share/weir/metrics),
                 one JSONL file a day, command records and, on newer versions, separate tool call records.
  transcripts    ~/.claude/projects, Claude Code session files. They include original requests,
                 responses and Bash calls for comparison.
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
from datetime import datetime, timedelta, timezone
from statistics import median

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
    return f"{100 * n / d:.2f}%" if d else "-"


def dist(values):
    """median, p90, max and mean of a list of sizes, as one line."""
    if not values:
        return "none"
    v = sorted(values)
    n = len(v)
    return (f"n={n} median={fmt_bytes(int(median(v)))} p90={fmt_bytes(v[(9 * n - 1) // 10])} "
            f"max={fmt_bytes(v[-1])} mean={fmt_bytes(sum(v) // n)}")


def fmt_bytes(n):
    return f"{n} B" if n < 1024 else f"{n / 1024:.1f} KiB"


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

def window(rows):
    times = [r["ts"] for r in rows if r.get("ts")]
    if not times:
        return "unknown"
    return f"{min(times, key=parse_ts)} to {max(times, key=parse_ts)}"


def json_rows(path, issues):
    with open(path, "rb") as f:
        for line in f:
            try:
                row = json.loads(line)
            except (ValueError, UnicodeError):
                issues["invalid JSON"] += 1
                continue
            if not isinstance(row, dict):
                issues["non-object"] += 1
                continue
            yield row


def load_metrics(directory, since, issues):
    records = []
    for path in sorted(glob.glob(os.path.join(directory, "*.jsonl"))):
        for row in json_rows(path, issues):
            try:
                ts = parse_ts(row["ts"])
                if ts.tzinfo is None or not row.get("tool") or not isinstance(row.get("allowed"), bool):
                    raise ValueError
            except (KeyError, AttributeError, TypeError, ValueError):
                issues["invalid timestamp, tool or allowed flag"] += 1
                continue
            row["ts"] = ts.astimezone(timezone.utc).isoformat().replace("+00:00", "Z")
            if not since or row["ts"][:10] >= since:
                records.append(row)
    return sorted(records, key=lambda r: parse_ts(r["ts"]))


def successful(r):
    code = r.get("exit_code")
    return (r["allowed"] and not r.get("rejection_reason")
            and (code == 0 or code in r.get("ok_exit", [])))


def report_failures(rep, records):
    rep.section("Refusals and recovery")
    denied = [r for r in records if not r["allowed"]]
    errors = [r for r in records if r["allowed"] and r.get("rejection_reason")]
    for label, rows in [("Denied", denied), ("Allowed with errors", errors)]:
        rep.add(f"{label} {len(rows)} of {len(records)} ({pct(len(rows), len(records))}). "
                f"Reasons: {top(Counter(r.get('rejection_reason') or 'unknown' for r in rows))}")
    exits = [r for r in records if r["allowed"] and not r.get("rejection_reason")
             and r.get("tool") == "run" and "exit_code" in r]
    rep.add(f"Unaccepted exit codes on {sum(not successful(r) for r in exits)} of {len(exits)} "
            "runs with recorded exits and no rejection reason.")
    following = {}
    outcomes = Counter()
    for r in reversed(records):
        session = r.get("session")
        nxt = following.get(session)
        following[session] = r
        if r["allowed"]:
            continue
        if not session or not r.get("cwd") or not command_name(r):
            outcomes["missing identity"] += 1
        elif not nxt:
            outcomes["no next record"] += 1
        elif (nxt.get("cwd") == r["cwd"] and command_name(nxt) == command_name(r)
              and parse_ts(nxt["ts"]) - parse_ts(r["ts"]) < timedelta(minutes=2)
              and successful(nxt)):
            outcomes["possible recovery"] += 1
        else:
            outcomes["no match"] += 1
    rep.add("Next command in same session, same directory and program, accepted exit within 2 min: "
            + top(outcomes))


def report_output(rep, runs):
    # Go omits zero counts. Restrict to explicit pairs to avoid treating legacy
    # records or missing measurements as zero-byte output.
    pairs = [r for r in runs if "output_bytes_pre" in r and "output_bytes_post" in r]
    rep.add(f"Explicit byte pairs on {len(pairs)} of {len(runs)} runs ({window(pairs)}). "
            "Missing or omitted zero counts excluded.")
    if pairs:
        before = sum(r["output_bytes_pre"] for r in pairs)
        after = sum(r["output_bytes_post"] for r in pairs)
        smaller = sum(r["output_bytes_pre"] > r["output_bytes_post"] for r in pairs)
        rep.add(f"Command output {before:,} bytes, initial views {after:,} bytes "
                f"({pct(before - after, before)} reduction, {smaller} smaller views). "
                "Excludes response framing and later reads.")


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
    rep.add(window(calls))
    for client in sorted({c.get("client") or "unknown" for c in calls}):
        group = [c for c in calls if (c.get("client") or "unknown") == client]
        rep.add(f"{client} ({window(group)}): {top(Counter(c['tool'] for c in group), 20)}")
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
    rep.add(f"Per session: median {median(counts):g} calls, max {counts[-1]}; text returned {dist(per_session)}")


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

    def add_costs(label, t):
        rep.add(f"{label}: {t['starts']} starts, {t['initial']:,} initial bytes, "
                f"{t['calls']} follow-ups adding {t['later']:,} bytes, "
                f"{t['initial'] + t['later']:,} bytes total. "
                f"Stored run logs read: {t['queried']} of {t['logs']} ({pct(t['queried'], t['logs'])}).")
        rep.add(f"  Missing command data: {t['unknown']}. Handovers without observed completion: "
                f"{t['pending']}. Comparable executions: {t['measured']}.")
        if t["measured"]:
            rep.add(f"  Raw output {t['raw']:,} bytes, responses {t['returned']:,} bytes "
                    f"({pct(t['returned'], t['raw'])} of raw), "
                    f"raw minus responses {t['raw'] - t['returned']:+,} bytes.")

    for (client, version), t in sorted(groups.items()):
        add_costs(f"{client}, Weir {version}", t)
    # Totals, so the overall figure is not added up by hand. A client's
    # subtotal is shown only when it has more than one version.
    clients = collections.defaultdict(Counter)
    for (client, _), t in groups.items():
        clients[client].update(t)
    if len(groups) > 1:
        rep.add("Totals:")
        for client, t in sorted(clients.items()):
            if sum(c == client for c, _ in groups) > 1:
                add_costs(f"{client}, all versions", t)
        add_costs("All clients", sum(groups.values(), Counter()))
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
    rep.add(window(records))
    rep.add(f"{len(records)} records, {days[0]} to {days[-1]}. By day: "
            + ", ".join(f"{d} {n}" for d, n in sorted(Counter(r['ts'][:10] for r in records).items())))
    rep.add(f"Tools: {top(Counter(r.get('tool') for r in records))}")
    rep.add(f"Projects: {top(Counter(r.get('cwd') for r in runs), 10)}")
    rep.add(f"Commands: {top(Counter(command_name(r) for r in runs), 15)}")

    report_failures(rep, records)

    rep.section("Structured calls")
    seqs = Counter(r["sequence_id"] for r in runs if r.get("sequence_id"))
    rep.add(f"Translated shell habits: {top(Counter(t for r in records for t in r.get('translated', [])))}")
    rep.add(f"Sequences: {len(seqs)}, steps each: "
            + ", ".join(f"{k}:{v}" for k, v in sorted(Counter(seqs.values()).items())))
    rep.add(f"Filters: {top(Counter((f.get('type') or 'unknown') for r in runs for f in r.get('filters', [])))}")
    ok_exit = [r for r in runs if "ok_exit" in r]
    rep.add(f"ok_exit: {len(ok_exit)} runs; lists {top(Counter(json.dumps(r['ok_exit']) for r in ok_exit), 5)}; "
            f"broad lists (3+ codes) on {top(Counter(r.get('executable') for r in ok_exit if len(r['ok_exit']) > 2), 5)}")

    rep.section("Output and time")
    rep.add(f"Truncated views: {sum(1 for r in runs if r.get('truncated'))} of {len(runs)} runs")
    rep.add(f"max_lines 0 (line limit disabled) asked for: {top(Counter(r.get('executable') for r in runs if r.get('requested_max_lines') == 0), 5)}")
    timed = [r for r in runs if "requested_timeout" in r]
    rep.add(f"timeout set on {len(timed)} runs ({pct(len(timed), len(runs))}); values {top(Counter(r['requested_timeout'] for r in timed), 6)}")
    slow = [r for r in runs if r.get("duration_ms", 0) > SOFT_WAIT_MS]
    rep.add(f"Runs past the soft wait (~20s): {len(slow)}; {top(Counter(r.get('executable') for r in slow), 5)}")
    report_output(rep, runs)

    rep.section("Reruns (same command and cwd within 10 min)")
    last, reruns = {}, []
    skipped = 0
    for r in runs:
        # Records with stdin_sha256 can be compared by their stdin. Older records
        # of interpreters cannot: their script was not recorded.
        if not successful(r) or not r.get("command"):
            continue
        if command_name(r) in STDIN_INTERPRETERS and not r.get("stdin_sha256"):
            skipped += 1
            continue
        key = (r.get("session"), r.get("command"), r.get("cwd"), r.get("stdin_sha256"))
        if key in last and parse_ts(r["ts"]) - parse_ts(last[key]["ts"]) < RERUN_WINDOW:
            reruns.append((r, last[key]))
        last[key] = r
    changed = [r for r, p in reruns
               if any(r.get(k) != p.get(k) for k in ("filters", "requested_max_lines", "requested_max_bytes"))]
    rep.add(f"{len(reruns)} successful repeats, {sum(not r.get('session') for r, _ in reruns)} "
            f"without session IDs. Excluded {skipped} interpreter runs without stdin digests.")
    rep.add(f"After truncation: {sum(bool(p.get('truncated')) for _, p in reruns)}. "
            f"Changed filters or bounds: {len(changed)}.")
    reads = [r for r, _ in reruns if command_name(r) in {"cat", "rg", "grep", "head", "tail", "ls", "wc"}]
    rep.add(f"Repeated inspection commands (cat, rg, grep, head, tail, ls, wc): {len(reads)} ({top(Counter(command_name(r) for r in reads))}). "
            "Files may have changed between reads.")
    rep.add(f"Most repeated: {top(Counter(r.get('command', '')[:60] for r, _ in reruns), 6)}")
    rep.add("Build and test loops after edits are expected here; a rerun of a read-only command is the habit to watch.")


# --- Claude Code transcripts --------------------------------------------------

def text_of(content):
    if isinstance(content, list):
        return "".join(x.get("text", "") for x in content if isinstance(x, dict))
    return content or ""


def load_transcripts(directory, since, issues):
    """Tool calls, in order per session file, each with its result.

    A resumed or continued session can repeat earlier messages in a new file,
    and a result can land in another file than its call, so calls are kept
    once by id and results are matched by id across all files."""
    calls = []
    by_id = {}
    undated, dated = set(), set()
    results = {}
    for path in sorted(glob.glob(os.path.join(directory, "**", "*.jsonl"), recursive=True)):
        for e in json_rows(path, issues):
            msg = e.get("message")
            content = msg.get("content") if isinstance(msg, dict) else None
            if not isinstance(content, list):
                continue
            ts = e.get("timestamp", "")
            for c in content:
                if not isinstance(c, dict):
                    continue
                if c.get("type") == "tool_use":
                    if c.get("name") != "Bash" and not str(c.get("name")).startswith("mcp__weir__"):
                        continue
                    if not isinstance(c.get("id"), str) or not isinstance(c.get("input"), dict):
                        issues["invalid tool call"] += 1
                        continue
                    try:
                        if parse_ts(ts).tzinfo is None:
                            raise ValueError
                    except (AttributeError, TypeError, ValueError):
                        undated.add(c["id"])
                        continue
                    dated.add(c["id"])
                    if (since and ts[:10] < since) or c.get("id") in by_id:
                        continue
                    call = {"file": path, "ts": ts, "name": c.get("name", ""),
                            "input": c.get("input") or {}, "result": None, "error": False}
                    by_id[c.get("id")] = call
                    calls.append(call)
                elif c.get("type") == "tool_result":
                    results.setdefault(c.get("tool_use_id"), c)
    if undated - dated:
        issues["unique calls without valid timestamps"] += len(undated - dated)
    for id_, call in by_id.items():
        r = results.get(id_)
        if r is not None:
            call["result"] = text_of(r.get("content"))
            call["error"] = bool(r.get("is_error"))
    return calls


# Tools whose subcommands do different work, so `git diff` and `git status` are
# compared separately.
SUBCOMMAND_TOOLS = {"git", "go", "gh", "cargo", "npm", "swamp"}
BY_COMMAND_MINIMUM = 10


def program_of(command):
    """The program a command line runs, after any leading `cd DIR &&` and
    `NAME=value` words, with its subcommand for SUBCOMMAND_TOOLS."""
    text = command or ""
    while m := re.match(r"\s*cd\s+(\"[^\"]*\"|'[^']*'|\S+)\s*(&&|;)", text):
        text = text[m.end():]
    words = text.split()
    while words and re.match(r"[A-Za-z_][A-Za-z0-9_]*=", words[0]):
        words.pop(0)
    if not words:
        return None
    name = os.path.basename(words[0])
    if name not in SUBCOMMAND_TOOLS:
        return name
    rest = iter(words[1:])
    for w in rest:
        if w in ("-C", "-c"):  # git -C DIR, git -c KEY=VALUE
            next(rest, None)
        elif not w.startswith("-"):
            return f"{name} {w}"
    return name


def report_by_command(rep, bash, runs):
    """Bash and weir response sizes for the same commands (issue #49): a drop
    within one command cannot come from a different mix of work."""
    rep.section("Transcripts: Bash and weir run, by command")

    def sizes(calls):
        out = collections.defaultdict(list)
        for c in calls:
            name = program_of(c["input"].get("command"))  # a steps-only run has none
            if name and c["result"] is not None:
                out[name].append(len(c["result"].encode()))
        return out

    b, w = sizes(bash), sizes(runs)
    shared = sorted((n for n in b.keys() & w.keys()
                     if len(b[n]) >= BY_COMMAND_MINIMUM and len(w[n]) >= BY_COMMAND_MINIMUM),
                    key=lambda n: (-(len(b[n]) + len(w[n])), n))
    rep.add(f"Single commands (not steps) with at least {BY_COMMAND_MINIMUM} calls on each side. "
            "Sizes are UTF-8 bytes of transcript results, each tool's framing included.")
    if not shared:
        rep.add("No command has enough calls on both sides.")
        return

    def short(v):
        return (f"n={len(v):<4} median={fmt_bytes(int(median(v))):>8} "
                f"mean={fmt_bytes(sum(v) // len(v)):>8}")

    width = max(len(n) for n in shared)
    for n in shared[:20]:
        rep.add(f"  {n:{width}}  Bash {short(b[n])}  weir {short(w[n])}")
    if len(shared) > 20:
        rep.add(f"  ... and {len(shared) - 20} more")
    in_b, in_w = sum(len(b[n]) for n in shared), sum(len(w[n]) for n in shared)
    rep.add(f"{len(shared)} commands, covering {in_b} of {sum(map(len, b.values()))} Bash calls "
            f"and {in_w} of {sum(map(len, w.values()))} weir runs. "
            f"Median smaller with weir for {sum(median(w[n]) < median(b[n]) for n in shared)} of them.")
    # Weight each command's Bash mean by how often weir ran it, so both means
    # describe the same mix of commands.
    weir_mean = sum(sum(w[n]) for n in shared) / in_w
    bash_mean = sum(len(w[n]) / in_w * sum(b[n]) / len(b[n]) for n in shared)
    rep.add(f"Over these commands, weir mean {fmt_bytes(int(weir_mean))} against a Bash mean of "
            f"{fmt_bytes(int(bash_mean))} weighted to weir's command mix "
            f"(weir returns {pct(weir_mean, bash_mean)} of it).")


def report_transcripts(rep, calls):
    weir = [c for c in calls if c["name"].startswith("mcp__weir__")]
    bash = [c for c in calls if c["name"] == "Bash"]
    for c in weir:
        c["tool"] = c["name"][len("mcp__weir__"):]

    rep.section("Transcripts: weir calls")
    if not weir:
        rep.add("No weir calls found.")
    else:
        rep.add(window(weir))
        sessions = {c["file"] for c in weir}
        rep.add(f"{len(weir)} calls in {len(sessions)} session files: {top(Counter(c['tool'] for c in weir), 12)}")
        rep.add(f"Errors: {top(Counter(c['tool'] for c in weir if c['error']))}")
        rep.add("Response sizes (UTF-8 bytes in transcript results):")
        by_tool = collections.defaultdict(list)
        for c in weir:
            if c["result"] is not None:
                by_tool[c["tool"]].append(len(c["result"].encode()))
        for tool, sizes in sorted(by_tool.items(), key=lambda kv: -len(kv[1])):
            rep.add(f"  {tool:12} {dist(sizes)}")
        rep.add(f"  {'all':12} {dist([s for v in by_tool.values() for s in v])}")

        rep.section("Transcripts: previous non-query Weir response before log_query")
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
    rep.add(f"{len(bash)} Bash calls ({window(bash)})")
    rep.add(f"Response sizes: {dist([len(c['result'].encode()) for c in bash if c['result'] is not None])}")
    if weir:
        rep.add(f"Weir calls: {window(weir)}. The periods and the work differ, so the totals are "
                "not like for like; the next section compares the same commands.")
    report_by_command(rep, bash, [c for c in weir if c["tool"] == "run"])
    rep.section("Claude request habits")
    rep.add("Pattern matches in original requests before translation. Workloads and dates differ.")
    runs = [c for c in weir if c["tool"] == "run"]
    shared = {c["file"] for c in bash} & {c["file"] for c in runs}
    groups = [("Bash", bash), ("Weir run", runs)]
    if shared:
        rep.add(f"{len(shared)} transcript files contain both tools. Subsets below overlap the totals.")
        groups += [(label + " in shared files", [c for c in group if c["file"] in shared])
                   for label, group in groups]
    for label, group in groups:
        if not group:
            continue
        inputs = [c["input"] for c in group if c["input"].get("command") or c["input"].get("steps")]
        if len(inputs) != len(group):
            rep.add(f"{label}: excluded {len(group) - len(inputs)} requests without commands.")
        if not inputs:
            continue
        commands = [[step.get("command") or "" for step in arg.get("steps") or [arg]]
                    for arg in inputs]
        rep.add(f"{label} ({len(inputs)} requests, {window(group)}): " + ", ".join(
            f"{name} {pct(sum(any(re.search(pattern, cmd) for cmd in cmds) for cmds in commands), len(inputs))}"
            for name, pattern in BASH_HABITS))
        if label == "Weir run":
            for field in ("steps", "filters", "cwd", "merge_stderr"):
                count = sum(bool(arg.get(field) or any(step.get(field) for step in (arg.get("steps") or [])))
                            for arg in inputs)
                rep.add(f"  Explicit {field}: {count} ({pct(count, len(inputs))})")


def main():
    data_home = os.environ.get("XDG_DATA_HOME") or os.path.expanduser("~/.local/share")
    ap = argparse.ArgumentParser(description=__doc__.splitlines()[0])
    ap.add_argument("--since", type=lambda d: datetime.strptime(d, "%Y-%m-%d").date().isoformat(),
                    help="only data from this day on (YYYY-MM-DD)")
    ap.add_argument("--metrics", default=os.path.join(data_home, "weir", "metrics"))
    ap.add_argument("--transcripts", default=os.path.expanduser("~/.claude/projects"),
                    help='Claude Code projects directory; "" to skip')
    args = ap.parse_args()

    for directory in (args.metrics, args.transcripts):
        if directory and not os.path.isdir(directory):
            print(f"Warning: missing directory {directory}", file=sys.stderr)
    rep = Report()
    rep.add("# weir usage report" + (f" since {args.since}" if args.since else ""))
    issues = Counter()
    report_metrics(rep, load_metrics(args.metrics, args.since, issues))
    rep.add("Skipped metric rows: " + top(issues))
    if args.transcripts:
        issues.clear()
        report_transcripts(rep, load_transcripts(args.transcripts, args.since, issues))
        rep.add("Skipped transcript rows: " + top(issues))
    sys.stdout.write(rep.text())


if __name__ == "__main__":
    main()
