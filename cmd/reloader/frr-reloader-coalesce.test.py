#!/usr/bin/env python3
"""Fault-injection tests for frr-reloader.sh SIGHUP coalescing.

The production script hardcodes /usr/lib/frr/frr-reload.py.  The harness
substitutes only that path with a fake reload helper, then verifies the
transformed script is otherwise byte-identical to the committed file.
"""

import json
import os
from pathlib import Path
import signal
import subprocess
import tempfile
import textwrap
import time
import unittest

SCRIPT = Path(__file__).with_name("frr-reloader.sh")
RELOAD_PATH = "/usr/lib/frr/frr-reload.py"

FAKE_RELOAD = r'''#!/usr/bin/env python3
import json
import os
from pathlib import Path
import sys
import time

log = Path(os.environ["RELOAD_LOG"])
control = Path(os.environ["CONTROL_DIR"])
mode = "test" if "--test" in sys.argv else "reload" if "--reload" in sys.argv else "other"

def record(event):
    with log.open("a") as stream:
        stream.write(json.dumps({"event": event, "mode": mode, "pid": os.getpid(), "time": time.monotonic()}) + "\n")

record("start")
time.sleep(float(os.environ.get("FAKE_RELOAD_SLEEP", "0.2")))
rc_file = control / ("test_rc" if mode == "test" else "reload_rc")
rc = int(rc_file.read_text()) if rc_file.exists() else 0
record("end")
sys.exit(rc)
'''

FAKE_VTYSH = "#!/bin/sh\nexit 0\n"


def events(log_path):
    if not log_path.exists():
        return []
    return [json.loads(line) for line in log_path.read_text().splitlines() if line]


def reload_starts(log_path):
    return [e for e in events(log_path) if e["event"] == "start" and e["mode"] == "reload"]


def max_concurrent_reloads(log_path):
    intervals = []
    starts = {}
    for event in events(log_path):
        if event["mode"] != "reload":
            continue
        if event["event"] == "start":
            starts[event["pid"]] = event["time"]
        elif event["event"] == "end" and event["pid"] in starts:
            intervals.append((starts.pop(event["pid"]), event["time"]))
    peak = 0
    for start, end in intervals:
        overlap = sum(1 for other_start, other_end in intervals if other_start <= start < other_end)
        peak = max(peak, overlap)
    return peak


class ReloaderHarness:
    def __init__(self, test_case, script_text, workdir):
        self.test_case = test_case
        self.workdir = Path(workdir)
        self.shared = self.workdir / "shared"
        self.shared.mkdir()
        self.control = self.workdir / "control"
        self.control.mkdir()
        self.log = self.workdir / "reload.jsonl"
        self.stdout = self.workdir / "reloader.log"
        fake_bin = self.workdir / "bin"
        fake_bin.mkdir()
        fake_reload = self.workdir / "frr-reload.py"
        fake_reload.write_text(FAKE_RELOAD)
        fake_reload.chmod(0o755)
        vtysh = fake_bin / "vtysh"
        vtysh.write_text(FAKE_VTYSH)
        vtysh.chmod(0o755)
        self.script = self.workdir / "frr-reloader.sh"
        self.script.write_text(script_text)
        self.env = dict(os.environ)
        self.env.update(
            {
                "SHARED_VOLUME": str(self.shared),
                "PATH": f"{fake_bin}:{self.env['PATH']}",
                "RELOAD_LOG": str(self.log),
                "CONTROL_DIR": str(self.control),
                "FAKE_RELOAD_SLEEP": "0.2",
            }
        )
        self.process = None

    def start(self):
        self.stdout_handle = self.stdout.open("w")
        self.process = subprocess.Popen(
            ["bash", str(self.script)],
            env=self.env,
            stdout=self.stdout_handle,
            stderr=subprocess.STDOUT,
        )
        deadline = time.monotonic() + 5
        while time.monotonic() < deadline:
            if (self.shared / "reloader.pid").exists():
                return
            self.test_case.assertIsNone(self.process.poll(), "reloader exited during startup")
            time.sleep(0.01)
        self.test_case.fail("reloader did not write its pid file")

    def hup(self, count=1, interval=0):
        for _ in range(count):
            os.kill(self.process.pid, signal.SIGHUP)
            if interval:
                time.sleep(interval)

    def wait_for_reloads(self, count, timeout=5):
        deadline = time.monotonic() + timeout
        while time.monotonic() < deadline:
            if len(reload_starts(self.log)) >= count:
                return
            time.sleep(0.01)
        self.test_case.fail(f"timed out waiting for {count} reloads: {self.stdout.read_text()}")

    def stop(self):
        if self.process is not None and self.process.poll() is None:
            self.process.send_signal(signal.SIGTERM)
        try:
            self.process.wait(timeout=5)
        except subprocess.TimeoutExpired:
            self.process.kill()
            self.process.wait(timeout=5)
            self.test_case.fail("reloader did not exit on SIGTERM")
        if hasattr(self, "stdout_handle"):
            self.stdout_handle.close()

    def bash_process_count(self):
        count = 0
        expected = [b"bash", str(self.script).encode()]
        for entry in Path("/proc").iterdir():
            if not entry.name.isdigit():
                continue
            try:
                cmdline = (entry / "cmdline").read_bytes()
            except (FileNotFoundError, PermissionError, ProcessLookupError):
                continue
            if cmdline.split(b"\0")[:2] == expected:
                count += 1
        return count


class CoalescingTests(unittest.TestCase):
    @classmethod
    def setUpClass(cls):
        cls.original = SCRIPT.read_text()
        if cls.original.count(RELOAD_PATH) != 2:
            raise unittest.SkipTest("unexpected frr-reload.py path count")

    def make_harness(self, workdir, sleep="0.2"):
        fake_reload = Path(workdir) / "frr-reload.py"
        transformed = self.original.replace(RELOAD_PATH, str(fake_reload))
        self.assertEqual(
            transformed.replace(str(fake_reload), RELOAD_PATH),
            self.original,
            "only the hardcoded reload path may differ from production",
        )
        harness = ReloaderHarness(self, transformed, workdir)
        harness.env["FAKE_RELOAD_SLEEP"] = sleep
        self.addCleanup(harness.stop)
        return harness

    def test_idle_burst_leaves_at_most_one_follow_up(self):
        with tempfile.TemporaryDirectory() as workdir:
            harness = self.make_harness(workdir)
            harness.start()
            harness.hup(20)
            time.sleep(1.5)
            self.assertEqual(harness.bash_process_count(), 1)
            harness.stop()
            starts = reload_starts(harness.log)
            self.assertGreaterEqual(len(starts), 1)
            self.assertLessEqual(len(starts), 2, harness.stdout.read_text())
            self.assertEqual(max_concurrent_reloads(harness.log), 1)

    def test_burst_during_reload_has_no_background_waiters(self):
        with tempfile.TemporaryDirectory() as workdir:
            harness = self.make_harness(workdir, sleep="0.8")
            harness.start()
            harness.hup(1)
            harness.wait_for_reloads(1)
            peak_bash = 0
            for _ in range(20):
                harness.hup(1)
                time.sleep(0.05)
                peak_bash = max(peak_bash, harness.bash_process_count())
            time.sleep(2.5)
            harness.stop()
            self.assertEqual(peak_bash, 1, "no background flock waiters")
            self.assertLessEqual(len(reload_starts(harness.log)), 3, harness.stdout.read_text())
            self.assertEqual(max_concurrent_reloads(harness.log), 1)

    def test_continuous_hups_coalesce(self):
        with tempfile.TemporaryDirectory() as workdir:
            harness = self.make_harness(workdir, sleep="0.2")
            harness.start()
            peak_bash = 0
            for _ in range(40):
                harness.hup(1)
                time.sleep(0.05)
                peak_bash = max(peak_bash, harness.bash_process_count())
            time.sleep(2.0)
            harness.stop()
            starts = len(reload_starts(harness.log))
            self.assertGreaterEqual(starts, 2)
            self.assertLessEqual(starts, 20, f"40 HUPs caused {starts} reloads")
            self.assertEqual(peak_bash, 1, "no background flock waiters")

    def test_failed_test_recovers_without_queue_growth(self):
        with tempfile.TemporaryDirectory() as workdir:
            harness = self.make_harness(workdir, sleep="0.2")
            (harness.control / "test_rc").write_text("1")
            harness.start()
            harness.hup(10)
            time.sleep(1.5)
            status = (harness.shared / ".status").read_text()
            self.assertIn("failure", status)
            self.assertEqual(len(reload_starts(harness.log)), 0)
            (harness.control / "test_rc").write_text("0")
            harness.hup(1)
            harness.wait_for_reloads(1)
            time.sleep(0.5)
            harness.stop()
            self.assertIn("success", (harness.shared / ".status").read_text())
            self.assertEqual((harness.shared / "last-error").read_text().strip(), "")


if __name__ == "__main__":
    unittest.main(verbosity=2)
