"""Run with python3 -m unittest discover -s scripts."""
import runpy
import unittest
from pathlib import Path

report = runpy.run_path(str(Path(__file__).with_name("weir-report.py")))


def render(commands, calls):
    rep = report["Report"]()
    report["report_costs"](rep, commands, [dict(c, event="call") for c in calls])
    return rep.text()


class ExecutionCosts(unittest.TestCase):
    def test_sequence_and_handover(self):
        commands = [
            dict(job_id="a", sequence_id="s", step=1, log_id="one", output_bytes_pre=100),
            dict(job_id="a", sequence_id="s", step=2, log_id="two", output_bytes_pre=50),
        ]
        calls = [
            dict(tool="run", job_id="a", response_bytes=10, outcome="running",
                 client="client", server_version="1.2"),
            dict(tool="job_wait", job_id="a", log_id="two", outcome="succeeded", response_bytes=40),
            dict(tool="log_query", log_id="one", response_bytes=12),
            dict(tool="log_query", log_id="one", response_bytes=8),
        ]
        result = render(commands, calls[::-1])
        self.assertIn("client, Weir 1.2", result)
        self.assertIn("3 follow-ups adding 60 bytes", result)
        self.assertIn("Stored run logs read: 1 of 2", result)
        self.assertIn("Raw output 150 bytes, responses 70 bytes", result)
        self.assertIn("without observed completion: 1", render(commands, calls[:1]))
        self.assertIn("Comparable executions: 0", render(commands[1:], calls))

    def test_unknown_and_zero(self):
        result = render([dict(job_id="a", empty_output=True), dict(job_id="b")], [
            dict(tool="run", job_id="a", response_bytes=20),
            dict(tool="run", job_id="b", response_bytes=30),
            dict(tool="run", response_bytes=10),
            dict(tool="log_query", log_id="unknown", response_bytes=7),
        ])
        self.assertIn("Unlinked starts: 1 (10 bytes)", result)
        self.assertIn("Unmatched follow-ups: 1 (7 bytes)", result)
        self.assertIn("Missing command data: 1", result)
        self.assertIn("raw minus responses -20 bytes", result)

    def test_job_and_ambiguous_log(self):
        calls = [
            dict(tool="job_start", job_id="a", response_bytes=5),
            dict(tool="job_logs", job_id="a", log_id="log", response_bytes=10),
            dict(tool="log_query", log_id="log", response_bytes=20),
        ]
        self.assertIn("35 bytes total", render([], calls))
        result = render([dict(job_id="other", log_id="log")], calls)
        self.assertIn("Unmatched follow-ups: 1 (20 bytes)", result)
        self.assertIn("15 bytes total", result)
