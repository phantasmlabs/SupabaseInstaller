import tempfile
import unittest
from pathlib import Path
from unittest.mock import Mock, patch

import compute
import cores
from test_ecs import CONFIG


class Enrollment(unittest.TestCase):
    def setUp(self):
        self.node = dict(name="a", uid="original", ip="10.0.0.1", control=True, schedulable=True, ready=True)
        self.cfg = compute.initial_policy("cluster", [self.node])
        self.plan = dict(anchorZone="cn-hangzhou-h", servers=[CONFIG, dict(CONFIG, zone="cn-hangzhou-j")],
                         join=dict(server="https://10.0.0.1:6443", digest="a"*64,
                                   tokenFile="/a", identityFile="/b", knownHosts="/c"), maxMonthlyCents=200000)
        self.clouds, self.reserve = cores.prepare(self.cfg, self.plan)
        for cloud in self.clouds:
            cloud.inventory = Mock(return_value=[])
            cloud.verify_image = Mock()
            cloud.quote = Mock(return_value=100)
            cloud.ensure = Mock(return_value=dict(id="i-abc"))
        tmp = tempfile.TemporaryDirectory()
        self.addCleanup(tmp.cleanup)
        lock = compute.checkpoint.locked(Path(tmp.name)/"state")
        self.journal = lock.__enter__()
        self.addCleanup(lock.__exit__, None, None, None)
        self.call = Mock(side_effect=lambda *args: b"ok" if args[1] == "--raw=/readyz" else
                         b'{"metadata":{"labels":{"node-role.kubernetes.io/etcd":"","node-role.kubernetes.io/control-plane":""}}}')
        self.pool().pause(True, 1)

    def pool(self):
        return compute.Pool(self.call, self.journal, self.cfg, "test", "shop")

    def step(self, now):
        with patch.object(compute.nodes, "discover", return_value=[self.node]), patch.object(compute, "credentials"):
            return cores.step(self.pool(), self.plan, self.clouds, self.reserve, now)

    def test_reject_bad_plan(self):
        for change in [dict(maxMonthlyCents=self.reserve-1), dict(anchorZone=CONFIG["zone"]),
                       dict(join=dict(self.plan["join"], server="https://10.0.0.9:6443"))]:
            with self.assertRaises(ValueError):
                cores.prepare(self.cfg, dict(self.plan, **change))

    def test_no_spend_on_drift_or_expired_intent(self):
        self.assertEqual(self.step(10), "reserved")
        with self.assertRaisesRegex(ValueError, "incomplete"):
            self.pool().pause(False, 100)
        with self.assertRaisesRegex(ValueError, "expired"):
            self.step(1811)
        self.plan["maxMonthlyCents"] += 1
        with self.assertRaisesRegex(ValueError, "changed"):
            self.step(1820)
        self.clouds[0].ensure.assert_not_called()

    def test_reconcile_lost_creation_after_expiration(self):
        self.step(10)
        member = self.pool().data["coreBuild"]["members"][0]
        self.clouds[0].inventory.return_value = [dict(operation=member["operation"], hostname=member["name"], id="i-abc")]
        self.assertEqual(self.step(4000), "created")
        self.clouds[0].ensure.assert_not_called()
        self.clouds[0].inspect = Mock(return_value=dict(status="Running", ip=self.node["ip"]))
        with self.assertRaisesRegex(ValueError, "reused"):
            self.step(4001)
        self.clouds[1].ensure.assert_not_called()

    def test_no_growth_on_orphan_or_revocation(self):
        self.clouds[1].inventory.return_value = [{}]
        with self.assertRaisesRegex(ValueError, "unrecorded"):
            self.step(10)
        pool = self.pool()
        pool.data["purchases"] = False
        pool.save()
        with self.assertRaisesRegex(ValueError, "revoked"):
            self.step(20)
        self.clouds[0].ensure.assert_not_called()

    def test_second_image_must_pass_before_first_purchase(self):
        self.clouds[1].verify_image.side_effect = ValueError("bad image")
        with self.assertRaisesRegex(ValueError, "bad image"):
            self.step(10)
        self.assertNotIn("coreBuild", self.pool().data)
        self.clouds[0].ensure.assert_not_called()

    def test_uncertain_bootstrap_retries_only_same_instance(self):
        self.step(10)
        self.step(20)
        self.clouds[0].inspect = Mock(return_value=dict(status="Running", ip="10.0.0.2"))
        with patch.object(compute, "join_worker", side_effect=[compute.BootstrapUncertain(), None]) as join:
            self.assertEqual(self.step(30), "bootstrap-uncertain")
            self.assertEqual(self.step(40), "joining")
            self.assertEqual(join.call_args_list[0], join.call_args_list[1])
        self.clouds[0].ensure.assert_called_once()
        self.clouds[1].ensure.assert_not_called()
