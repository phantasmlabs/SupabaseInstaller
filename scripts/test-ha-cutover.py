"""Local cutover tests. Never invoke databases, S3, DNS or service managers."""
from argparse import Namespace
import importlib.util
import json
from pathlib import Path
import tempfile
import unittest

spec = importlib.util.spec_from_file_location("cutover", Path(__file__).with_name("ha-cutover.py"))
m = importlib.util.module_from_spec(spec)
spec.loader.exec_module(m)


class CutoverTests(unittest.TestCase):
    def setUp(self):
        tmp = tempfile.TemporaryDirectory()
        self.addCleanup(tmp.cleanup)
        self.root = Path(tmp.name).resolve()
        self.opts = Namespace(plan=self.root / "plan", state=self.root / "run", confirm="bee",
                              adapter=self.root / "site")
        self.opts.state.mkdir(mode=0o700)
        self.opts.adapter.write_text("#!/bin/sh\nexit 1\n")
        self.opts.adapter.chmod(0o700)
        self.identity = dict(projectId="bee", systemId="123", direction="to-cluster",
                             origin="https://db.example.org", signingSHA256="a"*64, pgsodiumSHA256="b"*64)
        self.storage = dict(projectId="bee", systemId="123", source=dict(kind="file"), target=dict(kind="s3"))
        self.cfg = dict(self.identity, storage=str(self.root / "objects"), serviceFile=str(self.root / "service"),
                        service="replication", binDir="/usr/bin")
        Path(self.cfg["storage"]).write_bytes(m.canonical(self.storage))
        Path(self.cfg["serviceFile"]).write_bytes(b"service")
        self.opts.plan.write_bytes(m.canonical(self.cfg))
        self.calls, self.bad, self.fail = [], {}, None
        self.route = "source"
        self.handed = False
        self.cancelled = False

    def site(self, cmd, payload=None):
        if payload:
            action = payload["action"]
            self.calls.append(action)
            if action in ("drain", "fence"):
                self.route = "closed"
            if action == "switch":
                self.route = "target"
            if action == "abort" and payload["direction"] != "region":
                self.route = "source"
            result = dict(payload, source="active" if self.route == "source" else "fenced",
                          target="active" if self.route == "target" else "isolated",
                          route=self.route, healthy=True, fence="epoch-1", drained=True, verified=True,
                          discarded=True, caughtUp=True, credentialsVerified=True, oldRegionDenied=True,
                          externalFence=True)
            result.update(self.bad.get(action, {}))
        elif cmd[3].endswith("storage.py"):
            action = cmd[4]
            self.calls.append(action)
            if action == "handoff":
                self.assertIn("--postgres-receipt", cmd)
                self.handed = True
            phase = "handed-off" if self.handed else ("copying" if action == "precopy" else "sealed")
            if action == "cancel":
                self.cancelled = True
            if self.cancelled:
                phase = "cancelled"
            result = dict(plan=m.sha(m.canonical(self.storage)), seal="e"*64, postgresManifest=m.sha(b"db"),
                          phase=phase)
        else:
            self.assertTrue(cmd[3].endswith("postgres.py"))
            action = "copy"
            self.calls.append(action)
            dest = Path(cmd[cmd.index("--output")+1])
            (dest / "pgdata").mkdir(parents=True)
            if self.fail == "partial":
                self.fail = None
                raise TimeoutError()
            (dest / "pgdata" / "backup_manifest").write_bytes(b"db")
            result = dict(self.identity, phase="isolated", pgMajor=17, sourceServiceSHA256=m.sha(b"service"),
                          manifestSHA256=m.sha(b"db"))
            if self.cfg["storage"]:
                self.assertIn("--storage-state", cmd)
                result.update(storageSeal="e"*64, storagePlan=m.sha(m.canonical(self.storage)))
            (dest / "migration.json").write_bytes(m.canonical(result))
        if action == self.fail:
            self.fail = None
            raise TimeoutError()
        return result

    def go(self, action):
        self.opts.action = action
        return m.execute(self.opts, self.site)["phase"]

    def test_lost_handoff_and_switch_never_roll_back(self):
        self.assertEqual(self.go("stage"), "ready")
        self.assertEqual(self.route, "closed")
        for action in ("handoff", "switch"):
            self.fail = action
            with self.assertRaises(TimeoutError):
                self.go("commit")
            self.assertEqual(self.go("status"), action)
            with self.assertRaises(m.Blocked):
                self.go("abort")
        self.assertEqual(self.go("commit"), "active")
        self.assertEqual(self.calls.count("handoff"), 1)
        self.assertEqual(self.calls.count("switch"), 1)
        self.assertEqual(self.route, "target")

    def test_stale_fence_and_wrong_identity_allow_abort_before_commit(self):
        self.bad["start"] = dict(signingSHA256="c"*64)
        with self.assertRaises(m.Blocked):
            self.go("stage")
        self.bad.clear()
        self.assertEqual(self.go("stage"), "ready")
        self.bad["inspect"] = dict(fence="epoch-2")
        with self.assertRaises(m.Blocked):
            self.go("commit")
        self.assertEqual(self.go("abort"), "aborted")
        self.assertEqual(self.route, "source")
        self.assertNotIn("handoff", self.calls)
        with self.assertRaises(m.Blocked):
            self.go("commit")

    def test_lost_cancel_rechecks_terminal_seal_before_reopening(self):
        self.assertEqual(self.go("stage"), "ready")
        self.fail = "cancel"
        with self.assertRaises(TimeoutError):
            self.go("abort")
        self.assertEqual(self.route, "closed")
        self.assertEqual(self.go("abort"), "aborted")
        self.assertEqual(self.route, "source")
        self.assertEqual(self.calls.count("cancel"), 1)

    def test_partial_database_is_quarantined_and_plan_pinned(self):
        self.fail = "partial"
        with self.assertRaises(TimeoutError):
            self.go("stage")
        self.assertEqual(self.go("stage"), "ready")
        self.assertEqual(len(list(self.opts.state.glob("clone-*"))), 2)
        self.opts.adapter.write_text("#!/bin/sh\nexit 0\n")
        with self.assertRaises(m.Blocked):
            self.go("commit")
        self.assertNotIn("handoff", self.calls)

    def test_reverse_without_storage_and_lost_copy_receipt(self):
        self.identity["direction"] = "to-standalone"
        self.cfg.update(self.identity, storage=None)
        self.opts.plan.write_bytes(m.canonical(self.cfg))
        self.fail = "copy"
        with self.assertRaises(TimeoutError):
            self.go("stage")
        self.assertEqual(self.go("stage"), "ready")
        self.assertEqual(self.calls.count("copy"), 1)
        self.assertEqual(self.go("commit"), "active")
        self.assertNotIn("handoff", self.calls)

    def regional(self):
        root = self.root / "recovery"
        (root / "pgdata").mkdir(parents=True)
        cfg = dict(self.identity, direction="region", recovery=str(root), manifestSHA256="9"*64, destination="d"*64)
        self.opts.plan.write_bytes(m.canonical(cfg))
        (root / "isolated.json").write_bytes(m.canonical(dict(cfg, catalog="8"*64, objects=5, phase="isolated")))
        return root

    def test_regional_rebuild_requires_independent_fence_and_credentials(self):
        self.regional()
        for k in ("externalFence", "oldRegionDenied", "credentialsVerified"):
            self.bad["fence"] = {k: False}
            with self.assertRaises(m.Blocked):
                self.go("stage")
        self.bad.clear()
        self.assertEqual(self.go("stage"), "ready")
        self.assertEqual(self.go("commit"), "active")
        self.assertNotIn("copy", self.calls)
        self.assertNotIn("drain", self.calls)
        self.bad["inspect"] = dict(oldRegionDenied=False)
        with self.assertRaises(m.Blocked):
            self.go("commit")

    def test_region_abort_keeps_route_closed(self):
        self.regional()
        self.go("stage")
        self.assertEqual(self.go("abort"), "aborted")
        self.assertEqual(self.route, "closed")

    def test_real_adapter_subprocess_with_local_receipts(self):
        self.regional()
        self.opts.adapter.write_text("""#!/usr/bin/env python3
import json,sys
q=json.load(sys.stdin)
print(json.dumps(dict(q,externalFence=True,oldRegionDenied=True,credentialsVerified=True,drained=True,
                      target="isolated",source="fenced",route="closed",healthy=True,fence="epoch-1",
                      verified=True,caughtUp=True)))
""")
        self.opts.action = "stage"
        self.assertEqual(m.execute(self.opts)["phase"], "ready")


if __name__ == "__main__":
    unittest.main()
