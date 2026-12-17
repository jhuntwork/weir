"""Run with python3 -m unittest discover -s scripts."""
import json
import runpy
import tempfile
import unittest
from collections import Counter
from pathlib import Path

report = runpy.run_path(str(Path(__file__).with_name("weir-report.py")))
BASE = dict(ts="2026-12-15T00:00:00Z", session="a", cwd="/a", tool="run",
            command="rg word", allowed=True, exit_code=0)


class ReportTests(unittest.TestCase):
    def render(self, function, rows):
        rep = report["Report"]()
        report[function](rep, rows)
        return rep.text()

    def test_recovery(self):
        denied = dict(BASE, allowed=False)
        retry = dict(BASE, exit_code=1, ok_exit=[1])
        error = dict(BASE, rejection_reason="invalid_filter", session="b")
        result = self.render("report_failures", [denied, error, retry])
        for fragment in ("Denied 1", "Allowed with errors 1", "possible recovery 1"):
            self.assertIn(fragment, result)
        for change in (dict(cwd="/b"), dict(session="b"), dict(exit_code=2),
                       dict(ts="2026-12-15T00:02:00Z"), dict(command="ls")):
            self.assertNotIn("possible recovery", self.render(
                "report_failures", [denied, dict(retry, **change)]))

    def test_byte_pairs(self):
        rows = [dict(output_bytes_pre=100, output_bytes_post=20),
                dict(output_bytes_pre=900, output_bytes_post=900), dict(output_bytes_pre=50)]
        result = self.render("report_output", rows)
        self.assertIn("2 of 3", result)
        self.assertIn("8.00% reduction", result)

    def test_bad_rows_and_since(self):
        with tempfile.TemporaryDirectory() as directory:
            data = [BASE, dict(BASE, ts="2026-12-14T23:59:59Z"), {}, []]
            Path(directory, "sample.jsonl").write_text("bad\n" + "\n".join(map(json.dumps, data)))
            issues = Counter()
            rows = report["load_metrics"](directory, "2026-12-15", issues)
            self.assertEqual(rows, [BASE])
            self.assertEqual(sum(issues.values()), 3)

    def test_repeats(self):
        rows = [BASE, dict(BASE, session="b"), dict(BASE, requested_max_bytes=10),
                dict(BASE, exit_code=1), dict(BASE, stdin_sha256="different")]
        result = self.render("report_metrics", rows)
        self.assertIn("1 successful repeats", result)
        self.assertIn("Changed filters or bounds: 1", result)

    def test_request_patterns_without_bash(self):
        call = dict(file="a", name="mcp__weir__run", ts=BASE["ts"], error=False,
                    result="é", input={"steps": [{"command": "ls | head", "cwd": "/a"}]})
        result = self.render("report_transcripts", [call])
        for fragment in ("median=2 B", "| head/tail 100.00%", "Explicit cwd: 1"):
            self.assertIn(fragment, result)

    def test_program_of(self):
        for command, want in [
                ("rg -n foo src", "rg"), ("cd /x && git -C y status --short", "git status"),
                ("cd '/a b' && FOO=1 go test ./...", "go test"), ("git -c k=v log", "git log"),
                ("/usr/bin/cat f | head", "cat"), ("git", "git"), ("", None), (None, None)]:
            self.assertEqual(report["program_of"](command), want, command)

    def test_by_command(self):
        # Issue #49: Bash and weir compared on the same commands, Bash weighted
        # to weir's mix. rg: Bash 100 B, weir 50 B; git status: Bash 1000 B, weir 1000 B.
        def calls(name, command, size, n):
            return [dict(name=name, file="f", ts=BASE["ts"], error=False,
                         input={"command": command}, result="x" * size)] * n
        bash = calls("Bash", "rg foo", 100, 10) + calls("Bash", "git status", 1000, 30) \
            + calls("Bash", "cat f", 10, 50)
        weir = calls("mcp__weir__run", "rg foo", 50, 30) + calls("mcp__weir__run", "git status", 1000, 10) \
            + calls("mcp__weir__run", "cat f", 5, 9) \
            + [dict(calls("mcp__weir__run", "", 5, 1)[0], input={"steps": [{"command": "ls"}]})]
        result = self.render("report_transcripts", bash + weir)
        self.assertRegex(result, r"git status  Bash n=30 +median= *1000 B")
        self.assertNotIn("cat  Bash", result)  # 9 weir runs: too few
        self.assertIn("2 commands, covering 40 of 90 Bash calls and 40 of 49 weir runs", result)
        self.assertIn("Median smaller with weir for 1 of them", result)
        # weir mean (30*50 + 10*1000)/40 = 287; Bash weighted 0.75*100 + 0.25*1000 = 325.
        self.assertIn("weir mean 287 B against a Bash mean of 325 B", result)
        self.assertIn("Weir calls: 2026-12-15T00:00:00Z", result)

    def test_undated_duplicates(self):
        tool = dict(type="tool_use", name="Bash", id="a", input={"command": "ls"})
        row = dict(message={"content": [tool]})
        with tempfile.TemporaryDirectory() as directory:
            data = [row, dict(row, timestamp=BASE["ts"]), dict(message={"content": [dict(tool, id="b")]})]
            Path(directory, "sample.jsonl").write_text("\n".join(map(json.dumps, data)))
            issues = Counter()
            calls = report["load_transcripts"](directory, None, issues)
            self.assertEqual(len(calls), 1)
            self.assertEqual(sum(issues.values()), 1)
