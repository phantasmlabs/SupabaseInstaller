import importlib.util
import json
import os
from pathlib import Path
import tempfile
import unittest

spec = importlib.util.spec_from_file_location("backup", Path(__file__).with_name("install-ha-backup.py"))
m = importlib.util.module_from_spec(spec)
spec.loader.exec_module(m)


class Apply(unittest.TestCase):
    def setUp(self):
        temp = tempfile.TemporaryDirectory()
        self.addCleanup(temp.cleanup)
        root = Path(temp.name).resolve()
        m.CONFIG, m.UNITS, m.REPO = [root / p for p in ("config", "units", "repo")]
        self.id = "a"*32
        self.cfg = m.CONFIG / self.id
        self.repo = m.REPO / self.id
        for d in (self.cfg, self.repo, m.UNITS):
            d.mkdir(mode=0o700, parents=True)
        self.marker = self.repo / ".ha-repository"
        self.marker.write_text(self.id + "/123")
        self.marker.chmod(0o600)
        (self.cfg / "pg_service.conf").touch(mode=0o600)
        self.policy = dict(serverId=self.id, revision=1, enabled=True, systemId="123",
                           identity="SYSTEM_ID=123\n", timeUTC="02:00",
                           timerDropIn="[Timer]\nOnCalendar=\nOnCalendar=*-*-* 02:00:00 UTC\n")
        self.calls = []

    def deploy(self, **changes):
        p = m.validate(json.dumps({**self.policy, **changes}), self.id)
        m.apply(p, os.geteuid(), lambda *args: self.calls.append(args))

    def test_enable_disable_and_stale_revision(self):
        self.deploy()
        instance = "supabase-ha-backup@" + self.id + ".timer"
        self.assertEqual(self.calls[-2], ("enable", "--now", instance))
        self.assertEqual((m.UNITS / (instance + ".d") / "override.conf").read_text(), self.policy["timerDropIn"])
        self.assertEqual((self.cfg / "identity").read_text(), self.policy["identity"])
        self.marker.unlink()
        self.calls.clear()
        self.deploy(revision=2, enabled=False)
        self.assertEqual(self.calls, [("disable", "--now", instance), ("daemon-reload",)])
        with self.assertRaises(ValueError):
            self.deploy()

    def test_rejected_before_mutation(self):
        for change in (dict(serverId="b"*32), dict(revision=True), dict(timerDropIn="[Service]\n"),
                       dict(identity="SYSTEM_ID=123\nPATH=/tmp\n"), dict(revision=0)):
            with self.assertRaises(ValueError):
                self.deploy(**change)
        self.marker.write_text("other/123")
        with self.assertRaises(ValueError):
            self.deploy()
        self.assertEqual(self.calls, [])
        self.assertFalse((self.cfg / "policy.json").exists())

    def test_resume_after_interruption(self):
        def fail(*args):
            raise RuntimeError()
        with self.assertRaises(RuntimeError):
            m.apply(self.policy, os.geteuid(), fail)
        with self.assertRaises(ValueError):
            self.deploy(enabled=False)
        self.deploy()
        self.assertEqual(self.calls[-1][0], "is-active")


if __name__ == "__main__":
    unittest.main()
