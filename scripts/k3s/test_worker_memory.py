import shlex
import subprocess
import tempfile
import unittest
from pathlib import Path

import ssh_deploy as ssh


class MemoryCheck(unittest.TestCase):
    def run_probe(self, role, counters):
        with tempfile.TemporaryDirectory() as tmp:
            info = Path(tmp)/"meminfo"
            info.write_text(counters)
            script = ssh.memory_check(role).replace("/proc/meminfo", shlex.quote(str(info)))
            return subprocess.run(["bash", "-euc", script+"cat"], capture_output=True, input=b"payload")

    def probe(self, role, total, available):
        return self.run_probe(role, f"MemTotal: {total} kB\nMemAvailable: {available} kB\nSwapFree: 8388608 kB\n")

    def test_exact_thresholds_preserve_archive_and_reject_one_kib_short(self):
        for role, (code, label, minimum, budget) in ssh.MEMORY.items():
            t, a = minimum * 1024, budget * 1024
            with self.subTest(role=role):
                result = self.probe(role, t, a)
                self.assertEqual((result.returncode,result.stdout), (0,b"payload"))
                floor = ssh.SMALL_MIXED[2]*1024 if role=="mixed" else t
                for total, available, expected in [(floor-1,min(floor-1,a),"larger host"),(t,a-1,"Free 1 MiB")]:
                    result = self.probe(role, total, available)
                    expected_code = ssh.SMALL_MIXED[0] if role=="mixed" and total<t else code
                    self.assertEqual(result.returncode, expected_code)
                    message = ssh.memory_error(expected_code, result.stdout)
                    self.assertIn(label.lower(), message.lower())
                    self.assertIn(expected, message)
                    self.assertLessEqual(len(message),256)

    def test_busy_large_host_and_nominal_2g(self):
        self.assertEqual(self.probe("worker",1850*1024,1150*1024).returncode,0)
        self.assertEqual(self.probe("mixed",1850*1024,1150*1024).returncode,0)
        result = self.probe("worker",8192*1024,768*1024)
        self.assertIn("Free 256 MiB",ssh.memory_error(result.returncode,result.stdout))
        self.assertIn("3145728",ssh.checks(False,"worker"))
        self.assertIn("20971520",ssh.checks(False,"worker"))
        self.assertNotIn("3145728",ssh.checks(True,"worker"))

    def test_compact_mixed_boundary_preserves_large_host_policy(self):
        for total,free in [(1664,1024),(1690,1274),(1690,1294),(1750,1408),(1850,1450),(2048,1500),(3072,2304)]:
            self.assertEqual(self.probe("mixed",total*1024,free*1024).returncode,0)
        self.assertEqual(self.probe("mixed",3072*1024,1500*1024).returncode,103)

    def test_compact_low_memory_warns_only_in_preview(self):
        for available in (1024,1152,1274,1294):
            with tempfile.TemporaryDirectory() as tmp:
                info=Path(tmp)/"meminfo"
                info.write_text(f"MemTotal: {1690*1024} kB\nMemAvailable: {available*1024} kB\n")
                def run(script):
                    script=script.removeprefix(ssh.CLEAN).replace("/proc/meminfo",shlex.quote(str(info)))
                    return subprocess.check_output(["bash","-ec",script.replace("hostname |","echo worker |")]).decode().strip()
                report={}
                self.assertEqual(ssh.preflight(run,worker=True,role="mixed",report=report),"worker")
                self.assertEqual(bool(report.get("warning")),available<1152)
                self.assertEqual(ssh.preflight(run,worker=True,role="mixed"),"worker")
                self.assertEqual(self.probe("mixed",1690*1024,available*1024).stdout,b"payload")

    def test_missing_or_untrusted_measurements(self):
        for data in ("", "MemTotal: 123 kB\n", "MemTotal: 1 kB\nMemAvailable: 2 kB\n",
                     "MemTotal: broken kB\nMemAvailable: 1 kB\n", "MemTotal: 2222222 kB\nMemAvailable: 1111111 MB\n"):
            self.assertEqual(self.run_probe("worker", data).returncode,99)
        for data in (b"RAM 999 10\nprivate",b"RAM 9 100",b"RAM 9999999 9999999",b"private"):
            self.assertEqual(ssh.memory_error(100,data),ssh.CHECKS[99])
