import json
import tempfile
import unittest
from pathlib import Path
from p8_release import CHECKS, ROOT, summary, validate


class ReleaseGate(unittest.TestCase):
    def test_checks_use_tracked_v3_suites_without_lab_make_targets(self):
        self.assertTrue({"v3-failover-simulation","v3-move-simulation","v3-readers-simulation"} <= CHECKS.keys())
        self.assertTrue({"ha-guards","cache-installer"}.isdisjoint(CHECKS))
        for key,cmd in CHECKS.items():
            with self.subTest(key=key):
                self.assertNotEqual(cmd[0],"make")
                for arg in cmd:
                    if arg.startswith("scripts/"):
                        self.assertTrue((ROOT/arg).exists(),arg)
                if "-p" in cmd:
                    self.assertTrue((ROOT/cmd[cmd.index("-s")+1]/cmd[cmd.index("-p")+1]).is_file())

    def test_historical_checks_can_only_verify_original_evidence(self):
        folder=ROOT/"docs/superpowers/specs"
        recorded=json.loads((folder/"p8-release.json").read_bytes())
        recorded.pop("sealed_at")
        self.assertEqual(summary(folder,verify=True),recorded)
        with self.assertRaisesRegex(ValueError,"incomplete regression suite"):
            summary(folder)
        with tempfile.TemporaryDirectory() as d:
            file=Path(d)/"p8-checks.json"
            file.write_bytes((folder/file.name).read_bytes()+b"\n")
            with self.assertRaisesRegex(ValueError,"incomplete regression suite"):
                summary(Path(d),verify=True)

    def test_incomplete_or_failed_checks(self):
        results = {k:dict(exit_code=0) for k in CHECKS}
        data = dict(status="passed",checks=results)
        validate("checks",data)
        results["schema-rollback"]["exit_code"]=1
        with self.assertRaises(ValueError):
            validate("checks",data)
        del results["schema-rollback"]
        with self.assertRaises(ValueError):
            validate("checks",data)

    def test_lost_orders_or_cleanup(self):
        data = dict(status="passed",cleanup=True,rto_ms=100,rpo_ms=0,
                    primary_partition=dict(no_false_promotion=True,lost_acknowledged_rows=0),
                    primary_kill=dict(acknowledged_rows=10,lost_acknowledged_rows=0),
                    final=dict(verified_orders_per_node=11))
        validate("fault",data)
        with self.assertRaises(ValueError):
            validate("fault",dict(data,cleanup=False))
        data["primary_kill"]["lost_acknowledged_rows"]=1
        with self.assertRaises(ValueError):
            validate("fault",data)

    def test_short_load_is_not_sustained(self):
        stages=[dict(stage=name,index_sha256=sha) for name,sha in zip(
            ("baseline","upgrade","rollback","reapply"),"abab")]
        stages[1].update(duration_s=119,requests=5000,errors=0)
        with self.assertRaises(ValueError):
            validate("manager",dict(status="passed",cleanup=True,stages=stages))

    def test_incomplete_database_audit(self):
        data=dict(status="passed",cleanup=True,duration_s=120,sync_checks=20,
                  writes=dict(transactions=12000,failed=0),reads=dict(transactions=24000,failed=0),
                  verified_orders_per_node=12001)
        validate("load",data)
        with self.assertRaises(ValueError):
            validate("load",dict(data,verified_orders_per_node=12000))
        with self.assertRaises(ValueError):
            validate("load",dict(data,sync_checks=0))

    def test_control_plane_rollback_requires_snapshot_and_healthy_servers(self):
        data = dict(status="passed", cleanup=True)
        for store, count in (("sqlite", 1), ("etcd", 3)):
            data[store] = dict(cleanup=True, post_snapshot_write_absent=True, stages=[
                dict(stage=stage, version=version, ready=count, fresh_lease=True, http=True, writable=True,
                     checkpoint="before", elapsed_s=1)
                for stage, version in (("baseline", "v1.34.5+k3s1"), ("upgrade", "v1.35.2+k3s1"),
                                       ("rollback", "v1.34.5+k3s1"))])
        validate("control", data)
        for key, value in (("ready", 2), ("fresh_lease", False), ("version", "v1.35.2+k3s1"), ("checkpoint", "after"),
                           ("http", False), ("writable", False)):
            with self.subTest(key=key), self.assertRaises(ValueError):
                broken = data["etcd"]["stages"][:]
                broken[-1] = dict(broken[-1], **{key: value})
                validate("control", dict(data, etcd=dict(data["etcd"], stages=broken)))
        data["sqlite"]["post_snapshot_write_absent"] = False
        with self.assertRaises(ValueError):
            validate("control", data)
