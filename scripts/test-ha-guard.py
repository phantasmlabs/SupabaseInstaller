"""Independent DB connections and local EC2/IAM test doubles. No provider calls."""
import importlib.util
from pathlib import Path
import secrets
import sqlite3
import tempfile
import unittest
from unittest.mock import MagicMock, patch

spec = importlib.util.spec_from_file_location("guard", Path(__file__).with_name("ha-guard.py"))
g = importlib.util.module_from_spec(spec)
spec.loader.exec_module(g)


class Guard(unittest.TestCase):
    def setUp(self):
        temp = tempfile.TemporaryDirectory()
        self.addCleanup(temp.cleanup)
        self.root = Path(temp.name).resolve()
        cfg = patch.object(g, "CONFIG", self.root)
        cfg.start()
        self.addCleanup(cfg.stop)
        self.path = self.root / "db"
        self.req = dict(projectId="p", systemId="123", origin="https://test", manifest="a"*64,
                        destination="b"*64, catalog="c"*64, objects=2, pgsodiumSHA256="d"*64,
                        signingSHA256="e"*64, plan="f"*64, clone="/secure/dir", direction="region",
                        seal=None, term="123", attempt="a"*32, nonce="b"*32, fence=None)
        self.control = dict(controller="one", witness="two", clusterId="456", rebuildSHA256="a"*64)
        self.cfg = dict(identity={k: self.req[k] for k in g.IDENTITY}, control=self.control)
        config = self.root / (self.req["plan"] + ".json")
        config.write_bytes(g.encode(self.cfg))
        config.chmod(0o600)
        self.backend = MagicMock()
        self.cloud = self.backend.return_value

    def call(self, op, **args):
        db = sqlite3.connect(self.path)
        try:
            return g.run(db, self.cfg, {**self.req, "operation": op, "challenge": secrets.token_hex(16), **args},
                         self.backend)
        finally:
            db.close()

    def claim(self):
        self.req["fence"] = self.call("acquire")["fence"]
        self.call("fence")

    def proof(self, **change):
        req = dict(self.control, attempt=self.req["attempt"], projectId="p", systemId="123",
                   fence=self.req["fence"], manifestSHA256=self.req["manifest"], nonce="a"*64)
        db = sqlite3.connect(self.path.as_uri() + "?mode=ro", uri=True)
        try:
            return g.proof(db, {**req, **change}, self.backend)
        finally:
            db.close()

    def test_start_activate_and_reject_stale_owner(self):
        self.claim()
        self.assertFalse(self.call("inspect")["verified"])
        for change in [dict(fence="old"), dict(attempt="d"*32), dict(manifest="e"*64)]:
            with self.assertRaises(ValueError):
                self.call("start", **change)
        self.assertTrue(self.call("start")["verified"])
        self.assertTrue(self.proof()["oldRegionDenied"])
        self.assertEqual(self.call("activate")["target"], "active")
        self.assertTrue(self.call("active")["exclusive"])
        self.cloud.verify.assert_called_with(False)
        with self.assertRaises(ValueError):
            self.call("abort")

    def test_loss_of_lease_revokes_target(self):
        self.claim()
        self.call("start")
        self.call("activate")
        self.cloud.lease.side_effect = TimeoutError()
        with sqlite3.connect(self.path) as db:
            with self.assertRaises(ValueError):
                g.monitor(db, self.backend)
            self.assertEqual(db.execute("SELECT phase FROM authority").fetchone()[0], "revoked")
        self.cloud.permission.assert_called_with("target", opened=False, change=True)
        self.assertEqual(self.cloud.deploy.call_args.args[0], "stop")
        self.cloud.lease.side_effect = None
        with self.assertRaises(ValueError):
            self.call("activate")

    def test_replay_and_external_proof_loss(self):
        self.claim()
        self.call("inspect", challenge="1"*32)
        with self.assertRaises(sqlite3.IntegrityError):
            self.call("inspect", challenge="1"*32)
        for mismatch in (dict(controller="other"), dict(attempt="2"*32), dict(fence="wrong"),
                         dict(systemId="99"), dict(manifestSHA256="d"*64)):
            with self.assertRaises(ValueError):
                self.proof(**mismatch)
        self.cloud.instances.side_effect = TimeoutError()
        with self.assertRaises(TimeoutError):
            self.proof()
        with self.assertRaises(TimeoutError):
            self.call("start")
        self.cloud.deploy.assert_not_called()

    def test_failed_start_recover_and_abort(self):
        self.claim()
        self.cloud.deploy.side_effect = TimeoutError()
        with self.assertRaises(TimeoutError):
            self.call("start")
        with self.assertRaises(ValueError):
            self.call("activate")
        self.cloud.deploy.side_effect = None
        self.assertTrue(self.call("start")["verified"])
        self.assertTrue(self.call("abort")["discarded"])
        self.assertTrue(self.call("discarded")["discarded"])
        with self.assertRaises(ValueError):
            self.proof()

    def test_never_abort_after_attempted_grant(self):
        self.claim()
        self.call("start")
        def lost(side, opened=False, change=False):
            if opened and change:
                raise TimeoutError()
        self.cloud.permission.side_effect = lost
        with self.assertRaises(TimeoutError):
            self.call("activate")
        with self.assertRaises(ValueError):
            self.call("abort")
        self.cloud.permission.side_effect = None
        self.assertEqual(self.call("activate")["target"], "active")

    def test_dedicated_ec2_must_be_stopped(self):
        c = g.Cloud.__new__(g.Cloud)
        c.req, c.ec2 = self.req, MagicMock()
        host = "i-" + "f"*17
        c.cfg = {"sourceInstances": [host]}
        row = dict(InstanceId=host, RootDeviceType="ebs", State=dict(Name="running"),
                   Tags=[dict(Key="SupabaseProject", Value="p"), dict(Key="SupabaseFencePlan", Value="bad")])
        c.ec2.describe_instances.return_value = dict(Reservations=[dict(Instances=[row])])
        with self.assertRaises(ValueError):
            c.instances(True)
        c.ec2.stop_instances.assert_not_called()
        row["Tags"][1]["Value"] = self.req["plan"]
        with self.assertRaises(ValueError):
            c.instances(True)
        c.ec2.stop_instances.assert_called_once_with(InstanceIds=[host])
        row["State"]["Name"] = "stopped"
        c.instances()

    def test_database_and_object_catalog_binding(self):
        c = g.Cloud.__new__(g.Cloud)
        c.app = {"s3": {}, "rebuild": {"prefix": "private", "contexts": {"A": "primary"}}}
        c.manifest = {"objects": {}}
        rows = ["123", [[{"name": "test"}]], []]
        c.req = dict(systemId="123", catalog=g.digest(g.encode(rows)))
        storage = g.storage_module()
        with patch.object(g, "storage_module", return_value=storage), patch.object(storage, "S3"), \
                patch.object(g.subprocess, "check_output", return_value=g.encode(rows)):
            c.verify()
            c.req["catalog"] = "other"
            with self.assertRaises(ValueError):
                c.verify()
            c.verify(False)
            c.manifest["objects"] = {"lost": "content"}
            with self.assertRaises(ValueError):
                c.verify()

    def test_iam_explicit_deny_and_effective_permissions(self):
        c = g.Cloud.__new__(g.Cloud)
        c.iam = MagicMock()
        c.users = {"source": "arn:aws:iam::123456789012:user/old"}
        c.cfg = dict(sourceUser="old", sourceObjectARN="arn:aws:s3:::old/guard")
        c.iam.get_user_policy.return_value = {"PolicyDocument": g.DENY}
        decisions = [dict(EvalActionName=action, EvalDecision="explicitDeny") for action in
                     ("s3:PutObject", "s3:DeleteObject")]
        c.iam.simulate_principal_policy.return_value = dict(EvaluationResults=decisions)
        c.permission("source")
        decisions[0]["EvalDecision"] = "allowed"
        with self.assertRaises(ValueError):
            c.permission("source")
        with self.assertRaises(ValueError):
            c.permission("source", True, True)
        c.iam.delete_user_policy.assert_not_called()


if __name__ == "__main__":
    unittest.main()
