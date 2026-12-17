"""Exercise systemd installation in an isolated tree with a fake service manager."""
import base64
import hmac
import importlib.util
import json
from pathlib import Path
import subprocess
import tempfile
import unittest
from unittest.mock import patch

spec = importlib.util.spec_from_file_location("install", Path(__file__).with_name("install-ha-workloads.py"))
install = importlib.util.module_from_spec(spec)
spec.loader.exec_module(install)


class Workloads(unittest.TestCase):
    def setUp(self):
        tmp = tempfile.TemporaryDirectory()
        self.addCleanup(tmp.cleanup)
        root = Path(tmp.name).resolve()
        install.CONFIG, install.UNITS, install.BASE = (root / name for name in ("config", "units", "base"))
        for path in (install.CONFIG, install.UNITS, install.BASE):
            path.mkdir(mode=0o700)
        self.conf = install.CONFIG / "ha-singleton.conf"
        self.conf.write_text("BRIDGE=ha-task\nRELAY_IMAGE=sha256:" + "a"*64 +
                             "\nTASK_IMAGE=sha256:" + "b"*64 +
                             "\nPG_NAME=pg-a\nS3_NAME=objects.internal\nJOB_NAME=reports\nRUN_ARGUMENT=--run-id=day1\n")
        for name in ("ha-task.env", "ha-scheduler.json", "pg-ca.crt", "realtime.json"):
            path = install.CONFIG / name
            path.write_text("opaque-credential-test-marker")
            path.chmod(0o600)

    def test_install_update_status_stop(self):
        names = ["singleton", "realtime"]
        calls = []
        with patch.object(subprocess, "run", side_effect=lambda cmd, **kwargs: calls.append(cmd)):
            install.manage("install", names)
            self.assertIn("--run-id=day1", calls[0])
            self.assertTrue(all("--check" in args for args in calls[:2]))
            self.assertEqual(calls[-1][:3], ["systemctl", "enable", "--now"])
            for name in names:
                unit = install.unit(name).read_text()
                self.assertIn("/opt/supabase-ha-workloads/" + name + "/scripts/run-ha-" + name + ".py", unit)
                for rel in install.files(name):
                    self.assertEqual((install.BASE / name / rel).read_bytes(), (install.SOURCE / rel).read_bytes())
            install.manage("install", names)
            self.assertEqual(calls[-3][:2], ["systemctl", "stop"])
            install.manage("status", names)
            self.assertEqual(calls[-1][1], "show")
            install.manage("stop", names)
            self.assertEqual(calls[-1][:3], ["systemctl", "disable", "--now"])
            self.assertNotIn("opaque-credential-test-marker", str(calls))

    def test_failed_activation_removes_partial_units(self):
        def run(cmd, **kwargs):
            if cmd[:2] == ["systemctl", "enable"]:
                raise subprocess.CalledProcessError(1, cmd)
        with patch.object(subprocess, "run", side_effect=run) as calls:
            with self.assertRaises(subprocess.CalledProcessError):
                install.manage("install", ["singleton", "realtime"])
        self.assertEqual(calls.call_args_list[-2].args[0][:3], ["systemctl", "disable", "--now"])
        self.assertFalse(list(install.UNITS.iterdir()))
        self.assertFalse(list(install.BASE.rglob("*.py")))

    def test_both_validated_before_changes(self):
        with patch.object(subprocess, "run", side_effect=[None, subprocess.CalledProcessError(1, ["check"])]) as run:
            with self.assertRaises(subprocess.CalledProcessError):
                install.manage("install", ["singleton", "realtime"])
            self.assertEqual(run.call_count, 2)
        self.assertFalse(list(install.UNITS.iterdir()))
        self.assertFalse(list(install.BASE.iterdir()))

    def test_refuse_foreign_unit_and_unsafe_configuration(self):
        install.unit("singleton").write_text("foreign")
        with patch.object(subprocess, "run") as run:
            with self.assertRaises(ValueError):
                install.manage("stop", ["singleton"])
            for suffix in ("JOB_NAME=another", "LD_PRELOAD=/tmp/o", "RUN_ARGUMENT=--extra"):
                original = self.conf.read_text()
                self.conf.write_text(original + suffix)
                with self.assertRaises(ValueError):
                    install.manage("install", ["singleton"])
                self.conf.write_text(original)
            run.assert_not_called()

    def test_realtime_project_token(self):
        rt_spec = importlib.util.spec_from_file_location("rt", install.SOURCE / "scripts/run-ha-realtime.py")
        rt = importlib.util.module_from_spec(rt_spec)
        rt_spec.loader.exec_module(rt)
        def sign(role, exp):
            def encode(data):
                return base64.urlsafe_b64encode(data).decode().rstrip("=")
            claims = {"iss": "supabase-manager", "iat": 1, "exp": exp, "role": role}
            payload = encode(b'{"alg":"HS256"}') + "." + encode(json.dumps(claims).encode())
            return payload + "." + encode(hmac.digest(b"secret", payload.encode(), "sha256"))
        valid = sign("anon", 4102444800)
        rt.validate_anon({"API_JWT_SECRET": "secret", "ANON_KEY": valid})
        for token in [valid + "x", sign("service_role", 4102444800), sign("anon", 2)]:
            with self.assertRaises(RuntimeError):
                rt.validate_anon({"API_JWT_SECRET": "secret", "ANON_KEY": token})

    def test_real_singleton_check_without_engine(self):
        (install.CONFIG / "ha-scheduler.json").write_text('{"user":"ha_job_scheduler","database":"postgres","password":"test"}')
        subprocess.run(["openssl", "req", "-new", "-x509", "-nodes", "-subj", "/CN=Test",
                        "-newkey", "rsa:2048", "-keyout", str(install.CONFIG / "key"),
                        "-out", str(install.CONFIG / "pg-ca.crt")], stderr=subprocess.DEVNULL, check=True)
        install.manage("check", ["singleton"])


if __name__ == "__main__":
    unittest.main()
