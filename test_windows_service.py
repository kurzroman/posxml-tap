"""Richtet den echten Windows-Dienst ein und entfernt ihn wieder.

Verändert das System, läuft deshalb nur mit SERVICE_TEST=1 und BROKER (als Administrator).
"""
import json
import os
import re
import shutil
import socket
import subprocess
import tempfile
import threading
import time
import unittest
from pathlib import Path

from test_posxml_tap import CHANGED, ORIGINAL, free_port, read_all


def sc(*args):
    return subprocess.run(["sc.exe", *args], capture_output=True, text=True, errors="replace")


@unittest.skipUnless(os.environ.get("SERVICE_TEST") == "1", "verändert das System")
class ServiceTest(unittest.TestCase):
    def setUp(self):
        self.assertNotEqual(sc("query", "posxml-tap").returncode, 0, "Dienst existiert schon")
        self.dir = Path(tempfile.mkdtemp(prefix="posxml tap "))  # Leerzeichen im Pfad
        self.addCleanup(shutil.rmtree, self.dir, ignore_errors=True)
        self.exe = self.dir / "posxml-tap.exe"
        shutil.copy(os.environ["BROKER"], self.exe)
        self.addCleanup(self.command, "uninstall")
        self.target = socket.create_server(("127.0.0.1", 0))
        self.target.settimeout(20)
        self.addCleanup(self.target.close)
        self.port = free_port()

    def command(self, *args):
        result = subprocess.run([str(self.exe), "service", *args], capture_output=True,
                                text=True, encoding="utf-8", errors="replace", timeout=60)
        print(result.stdout, result.stderr)
        return result.returncode

    def install(self):
        return self.command("install", "--route",
                            f"{self.port}=127.0.0.1:{self.target.getsockname()[1]}", "--single-amount")

    def book(self):
        def answer():
            t, _ = self.target.accept()
            with t:
                self.received = read_all(t)
                t.sendall(b"<Ok/>")
        thread = threading.Thread(target=answer)
        thread.start()
        with socket.create_connection(("127.0.0.1", self.port), timeout=20) as c:
            c.sendall(ORIGINAL)
            c.shutdown(socket.SHUT_WR)
            self.assertEqual(read_all(c), b"<Ok/>")
        thread.join()
        self.assertEqual(self.received, CHANGED)

    def pid(self):
        return int(re.search(r"PID\s*:\s*(\d+)", sc("queryex", "posxml-tap").stdout)[1])

    def test_install_crash_uninstall(self):
        self.assertEqual(self.install(), 0)
        config = sc("qc", "posxml-tap").stdout
        self.assertIn("AUTO_START", config)
        self.assertIn(r"NT SERVICE\posxml-tap", config)
        self.book()
        self.assertNotEqual(self.install(), 0)  # zweites Einrichten wird abgelehnt

        first = self.pid()
        subprocess.run(["taskkill", "/F", "/PID", str(first)], check=True)
        deadline = time.monotonic() + 40
        while self.pid() in (0, first):
            self.assertLess(time.monotonic(), deadline, "kein Neustart nach Absturz")
            time.sleep(0.5)
        time.sleep(1)
        self.book()

        self.assertEqual(self.command("uninstall"), 0)
        self.assertEqual(sc("query", "posxml-tap").returncode, 1060)
        records = [json.loads(line) for p in (self.dir / "recordings").glob("posxml-*.jsonl")
                   for line in p.read_bytes().splitlines()]
        self.assertEqual([r["text"] for r in records if r.get("direction") == "broker->target"],
                         [CHANGED.decode()] * 2)
        messages = "".join(p.read_text("utf-8") for p in (self.dir / "recordings").glob("service-*.log"))
        self.assertIn("Lausche", messages)
        self.assertIn("Beende", messages)

    def test_failed_start_leaves_nothing_behind(self):
        with socket.create_server(("127.0.0.1", self.port)):
            self.assertNotEqual(self.install(), 0)
        self.assertEqual(sc("query", "posxml-tap").returncode, 1060)


if __name__ == "__main__":
    unittest.main()
