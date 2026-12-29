"""Exhaustive finite checks of the cold-start gates. No live CLI or SSH."""
from itertools import permutations, product
import json
import unittest
from unittest.mock import Mock, patch

import compute
import ess_cycle
import ess_identity
import ess_peak
import test_ess


class ColdStartProperties(unittest.TestCase):
    def setUp(self):
        self.lab = test_ess.GroupTest()
        self.lab.setUp()

    def test_signed_overlay_keeps_ledger_binding(self):
        cfg = self.lab.cfg
        cfg["ecs"] = dict(cfg["ecs"], imageId="ubuntu_26_04_x64_20G_alibase_20261126.vhd")
        cfg["join"]["knownHosts"] = "ecs-console"
        original = json.dumps(cfg, sort_keys=True)
        ledger = Mock()
        ledger.read.return_value = None
        def open_pool():
            return compute.Pool(Mock(), ledger, cfg, "lab", "app", compute.provider(cfg, signed_identity=True))
        ledger.read.return_value = open_pool().data
        ledger.read.return_value["reserved"] = 86304
        for mode in (True, False, True):
            cloud = compute.provider(cfg, signed_identity=mode)
            self.assertEqual(cloud.identity_anchor, cfg["anchor"]["ip"] if mode else None)
            self.assertEqual(open_pool().data["reserved"], 86304)
            self.assertEqual(json.dumps(cfg, sort_keys=True), original)
        for field in ("cluster", "maxMonthlyCents", "maxNodes"):
            with patch.dict(cfg, {field: "other" if field == "cluster" else cfg[field]+1}):
                with self.assertRaises(ValueError):
                    open_pool()

    def test_tags_are_order_independent_and_unambiguous(self):
        tags = self.lab.config["Tags"]
        for extra in ([], [dict(Key="env",Value="test")], tags[:1],
                      [dict(Key="sbi-cluster",Value="other")], [{}], [None]):
            for ordered in permutations(tags+extra):
                self.assertEqual(self.lab.cloud.owns_tags(list(ordered)), not extra or extra[0] == dict(Key="env",Value="test"))

    def test_preflight_rejects_every_nonempty_drift_subset(self):
        f = self.lab
        tags = f.config["Tags"]
        changes = [(f.config,"Tags",[dict(Key="sbi-cluster", Value="other")]+tags),
                   (f.config,"SystemDiskPerformanceLevel","PL0"), (f.group,"TotalCapacity",2),
                   (f.rule,"AdjustmentValue",2), (f.config,"InternetMaxBandwidthOut",1),
                   (f.config,"RamRoleName","controller"), (f.group,"MinSize",1)]
        from contextlib import ExitStack
        for mask in product((False, True), repeat=len(changes)):
            if not any(mask):
                continue
            with ExitStack() as stack:
                for (obj,key,value), enabled in zip(changes,mask):
                    if enabled:
                        stack.enter_context(patch.dict(obj,{key:value}))
                with self.assertRaises(ValueError):
                    f.cloud.submit("a"*32)
        self.assertTrue(all(cmd[2].startswith("Describe") for cmd in f.commands))

    def test_activation_requires_three_consecutive_valid_windows(self):
        for events in product((0,1,2), repeat=6):
            # 0 = below target, 1 = high, 2 = changed meter identity
            snapshots = [(0, {"a":0,"b":0},0,0)]
            count = generation = 0
            for t, event in enumerate(events,1):
                count += 401 if event else 400
                generation += event == 2
                snapshots.append((t, {"a":count,"b"+str(generation) if generation else "b":0},100*t,25*t))
            with patch.object(ess_peak,"threshold",return_value=400), patch.object(ess_peak,"counters",side_effect=snapshots):
                detector = ess_peak.Detector(None,"lab","app")
                for i,event in enumerate(events):
                    if event == 2:
                        with self.assertRaises(ValueError):
                            detector.poll()
                    else:
                        detector.poll()
                    self.assertEqual(detector.streak >= 3, i >= 2 and events[i-2:i+1] == (1,1,1))

    def test_one_reservation_per_approved_total(self):
        for rate, previous, offset in product((1,116,10**9),(0,86304,10**12),(-1,0,1)):
            pool = Mock(cfg=dict(maxNodes=2,minNodes=1,workers=[],proactive=True,ecs=dict(maxHourlyCents=rate)),
                        data=dict(workers=[],pending=None,reserved=previous,month=compute.timestamp(100),
                                  events=[dict(action="removing-complete")]))
            total = previous+744*rate+offset
            if offset:
                with self.assertRaises(ValueError):
                    ess_cycle.ceiling(pool,total,100)
            else:
                pool.data["reserved"] = ess_cycle.ceiling(pool,total,100)
                with self.assertRaises(ValueError):
                    ess_cycle.ceiling(pool,total,100)

    @patch.object(ess_identity.time, "sleep")
    @patch.object(ess_identity.socket, "create_connection")
    @patch.object(ess_identity, "verify", side_effect=ValueError("bad signature"))
    def test_only_connection_refusal_is_retried(self, verify, connect, sleep):
        from unittest.mock import MagicMock
        for failures in range(5):
            conn = MagicMock()
            conn.__enter__.return_value.recv.side_effect = [b"{", b"}\n"]
            connect.side_effect = [ConnectionRefusedError()]*failures+[conn]
            with self.assertRaisesRegex(ValueError, "bad signature"):
                ess_identity.fetch("i-test","10.1.1.2","region","owner")
            self.assertEqual(sleep.call_count, failures)
            self.assertEqual(connect.call_count, failures+1)
            verify.assert_called_once()
            for mock in (connect, sleep, verify):
                mock.reset_mock()

    def test_signed_cold_start_retries_without_rebuy_or_console(self):
        lab = self.lab
        cfg = lab.cfg
        cfg["join"]["knownHosts"] = "ecs-console"
        image = "ubuntu_26_04_x64_20G_alibase_20261126.vhd"
        cfg["ecs"] = dict(cfg["ecs"], imageId=image)
        cloud = compute.provider(cfg, signed_identity=True)
        cloud.run = lab.run_cli
        lab.config.update(ImageId=image, UserData=ess_identity.userdata(cfg["anchor"]["ip"]))
        lab.f.worker.update(ImageId=image)
        lab.f.image.update(ImageId=image, ImageOwnerAlias="system", Architecture="x86_64",
                           DiskDeviceMappings={"DiskDeviceMapping": []})
        journal = Mock()
        journal.read.return_value = None
        pool = compute.Pool(Mock(),journal,cfg,"ns","shop",cloud)
        pool.start("creating", dict(operation=lab.w["operation"],name="pending",started=10),10)
        self.assertEqual(pool.advance(11),"provisioning")
        lab.visible()
        self.assertEqual(pool.advance(12),"joining")
        with patch.object(ess_identity,"fetch",side_effect=[ConnectionRefusedError(),ValueError("bad signature"),
                                                            "ssh-ed25519 test"]), \
             patch.object(cloud,"console_key") as console, patch.object(compute,"join_worker") as join, \
             patch.object(compute.nodes,"verify",return_value=dict(uid="worker1",schedulable=True)):
            self.assertEqual(pool.advance(13),"joining")
            with self.assertRaisesRegex(ValueError,"bad signature"):
                pool.advance(14)
            join.assert_not_called()
            self.assertEqual(pool.advance(15),"joining-complete")
            join.assert_called_once()
            console.assert_not_called()
        self.assertEqual([cmd[2] for cmd in lab.commands if not cmd[2].startswith("Describe")],
                         ["ExecuteScalingRule"])
        for interval,action in product(range(5,61),("joining","provisioning","paused","blocked","releasing","hold")):
            self.assertEqual(compute.poll_delay(cloud,action,interval),
                             1 if action in ("joining","provisioning") else interval)
            self.assertEqual(compute.poll_delay(lab.cloud,action,interval),interval)
