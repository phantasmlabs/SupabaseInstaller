import importlib.util
from pathlib import Path
import secrets
import sqlite3
import tempfile
import unittest
from unittest.mock import patch


spec = importlib.util.spec_from_file_location("guard", Path(__file__).with_name("ha-migration-guard.py"))
g = importlib.util.module_from_spec(spec)
spec.loader.exec_module(g)
digest = g.site.digest


class Migration(unittest.TestCase):
    def setUp(self):
        td = tempfile.TemporaryDirectory()
        self.addCleanup(td.cleanup)
        self.root = Path(td.name).resolve()
        self.pin = digest(b"keys")
        key = self.root / "key"
        key.write_bytes(b"keys")
        self.cfg = dict(planFile=str(self.root/"plan"), replicationSHA256=self.pin, previousAttempt=None,
                        storageSHA256=None, gateways={"source": ["supabase-before.service"],
                        "target": ["supabase-after.service"]}, deployUnit="supabase-deploy.service",
                        replicationUnit="supabase-replication.service", cutover=str(self.root),
                        signingFile=str(key), pgsodiumFile=str(key), targetOrigin="https://target.private",
                        healthPath="/health")
        self.plan = dict(projectId="project", systemId="123", direction="to-cluster", origin="https://example.org",
                         signingSHA256=self.pin, pgsodiumSHA256=self.pin, serviceFile=str(key), storage=None)
        self.enroll()
        self.active = {"supabase-before.service", "supabase-replication.service"}
        self.primary = dict(systemId="123", primary=True, clients=0, prepared=0, version=17)
        self.target = dict(self.primary, replicas=2, manifest="d"*64)
        self.fail = None
        for ref, name, side in [(g.site, "probe", lambda *args: b"ok"), (g.site, "command", self.command),
                                (g, "database", lambda cfg, side: self.primary if side == "source" else self.target)]:
            mock = patch.object(ref, name, side_effect=side)
            mock.start()
            self.addCleanup(mock.stop)

    def enroll(self):
        raw = g.site.encode(self.plan)
        Path(self.cfg["planFile"]).write_bytes(raw)
        self.r = dict(self.plan, plan=digest(raw), attempt=secrets.token_hex(16), fence=None)

    def command(self, args):
        unit = args[-1]
        action = args[1]
        if action in ("enable", "start"):
            self.active.add(unit)
        elif action in ("stop", "mask"):
            self.active.discard(unit)
        elif action == "show":
            return (b"ActiveState=active\nUnitFileState=enabled" if unit in self.active else
                    b"ActiveState=inactive\nUnitFileState=masked")
        elif action == "is-active":
            g.check(unit in self.active)
        else:
            self.assertEqual(action, "unmask")
        if self.fail == action:
            self.fail = None
            raise TimeoutError()

    def run_op(self, op):
        self.r.update(operation=op, challenge=secrets.token_hex(16))
        return g.Guard(self.cfg, self.r, self.root).run()

    def isolate(self):
        self.run_op("acquire")
        self.run_op("isolate")

    def stage(self):
        self.isolate()
        self.r["fence"] = self.run_op("drain")["fence"]
        self.assertEqual(self.active, {"supabase-replication.service"})
        path = self.root / ("clone-" + secrets.token_hex(12))
        path.mkdir()
        self.r.update(clone=str(path), manifest=self.target["manifest"],
                      seal=("a"*64 if self.cfg["storageSHA256"] else None))
        pg = dict(self.plan, phase="isolated", pgMajor=17, manifestSHA256=self.r["manifest"],
                  sourceServiceSHA256=self.pin, storageSeal=self.r["seal"], storagePlan=self.cfg["storageSHA256"])
        (path / "migration.json").write_bytes(g.site.encode(pg))
        self.assertTrue(self.run_op("start")["verified"])
        self.assertEqual(self.run_op("inspect")["target"], "isolated")

    def test_forward_retry_and_replay(self):
        self.stage()
        self.fail = "enable"
        with self.assertRaises(TimeoutError):
            self.run_op("activate")
        with self.assertRaises(ValueError):
            self.run_op("abort")
        self.assertEqual(self.run_op("activate")["target"], "active")
        self.assertTrue(self.run_op("active")["caughtUp"])
        with self.assertRaises(ValueError):
            g.Guard(self.cfg, self.r, self.root).run()
        self.assertNotIn("supabase-before.service", self.active)

    def test_reverse_with_storage(self):
        path = self.root / "objects-plan"
        path.write_bytes(b"{}")
        self.plan.update(direction="to-standalone", storage=str(path))
        self.cfg["storageSHA256"] = digest(b"{}")
        self.target["replicas"] = 0
        self.enroll()
        self.stage()
        self.assertRaises(FileNotFoundError, self.run_op, "activate")
        self.assertNotIn("supabase-after.service", self.active)
        journal = self.root/"storage"/"storage.sqlite"
        journal.parent.mkdir(mode=0o700)
        meta = dict(self.plan, phase="handed-off", plan=self.cfg["storageSHA256"], seal=self.r["seal"],
                    postgresManifest=self.r["manifest"])
        db = sqlite3.connect(journal)
        db.execute("CREATE TABLE migration (id INTEGER, meta TEXT)")
        db.execute("INSERT INTO migration VALUES (1,?)", (g.site.encode(meta),))
        db.commit()
        db.close()
        journal.chmod(0o600)
        self.assertEqual(self.run_op("activate")["seal"], "a"*64)

    def test_drain_requires_empty_sessions_and_live_replication(self):
        self.isolate()
        self.primary["clients"] = 1
        with self.assertRaises(ValueError):
            self.run_op("drain")
        self.primary["clients"] = 0
        self.active.clear()
        with self.assertRaises(ValueError):
            self.run_op("drain")
        self.active.add("supabase-replication.service")
        self.assertTrue(self.run_op("drain")["drained"])

    def test_failed_readiness_and_abort(self):
        self.stage()
        for key, drift in [("manifest", "a"*64), ("replicas", 1), ("primary", False)]:
            with patch.dict(self.target, {key: drift}), self.assertRaises(ValueError):
                self.run_op("activate")
        self.assertTrue(self.run_op("abort")["discarded"])
        self.assertEqual(self.run_op("discarded")["source"], "active")
        self.assertEqual(self.active, {"supabase-before.service", "supabase-replication.service"})
        with self.assertRaises(ValueError):
            self.run_op("start")

    def test_exclusive_attempt_and_binding(self):
        self.isolate()
        with patch.dict(self.r, attempt="b"*32), self.assertRaises(ValueError):
            self.run_op("acquire")
        with patch.dict(self.cfg, healthPath="/invalid"), self.assertRaises(ValueError):
            self.run_op("inspect")
        with patch.dict(self.r, direction="region"), self.assertRaises(ValueError):
            self.run_op("acquire")


if __name__ == "__main__":
    unittest.main()
