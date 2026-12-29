import json
import unittest
from unittest.mock import Mock

import project_ess_cloud as adapter
import test_ess


class Provision(unittest.TestCase):
    def setUp(self):
        self.fixture = f = test_ess.GroupTest()
        f.setUp()
        self.cfg = f.cfg
        self.writes = []
        self.commit = Mock()

    def cli(self, args):
        action = args[2]
        if action.startswith("Describe"):
            return self.fixture.run_cli(args)
        params = {k[2:]:v for k,v in zip(args,args[1:]) if k.startswith("--")}
        self.writes.append((action, params))
        f = self.fixture
        reply = dict(RequestId="req")
        if action == "ModifyScalingConfiguration":
            f.config["InstanceType"] = params["InstanceTypes.1"]
        elif action == "CreateScalingGroup":
            f.group.update(ScalingGroupName=params["ScalingGroupName"], LifecycleState="Inactive")
            f.rows["ScalingGroups"] = [f.group]
            reply.update(ScalingGroupId="asg-test")
        elif action == "CreateScalingConfiguration":
            self.assertEqual(json.loads(params["Tags"]), f.cloud.tags())
            f.config.update(UserData=params["UserData"], ImageId=params["ImageId"], InstanceType=params["InstanceType"])
            reply.update(ScalingConfigurationId="asc-test")
        elif action == "EnableScalingGroup":
            self.assertEqual(params["ScalingConfigurationId"],"asc-test")
            self.assertFalse(any(k.startswith(("ScalingRule","InstanceId","DesiredCapacity")) for k in params))
            f.group.update(LifecycleState="Active")
        elif action == "CreateScalingRule":
            f.rows["ScalingRules"] = [f.rule]
            reply.update(ScalingRuleAri=test_ess.GROUP["ruleAri"])
        elif action == "DeleteScalingGroup":
            self.assertEqual(params["ForceDelete"],"false")
        else:
            self.fail("unexpected mutation "+action)
        return reply

    def unbound(self):
        f = self.fixture
        image = "ubuntu_26_04_x64_20G_alibase_20260501.vhd"
        self.cfg.update(ess={}, ecs=dict(self.cfg["ecs"], imageId=image))
        f.f.image.update(ImageId=image, ImageOwnerAlias="system", Architecture="x86_64",
                         DiskDeviceMappings={"DiskDeviceMapping":[]})
        f.rows.update(ScalingGroups=[], ScalingRules=[])

    def test_create_empty(self):
        self.unbound()
        plan = adapter.preview(self.cfg,"default",self.cli)
        self.assertFalse(self.writes)
        adapter.deploy(self.cfg,plan,self.commit,self.cli)
        self.commit.assert_called_once_with(dict(ecs=self.cfg["ecs"],ess=test_ess.GROUP))
        self.assertEqual(self.writes[0][1]["MinSize"],"0")
        self.assertEqual(self.writes[1][1]["InternetMaxBandwidthOut"],"0")
        with self.assertRaises(ValueError):
            adapter.deploy(self.cfg,plan,self.commit,self.cli)
        self.assertEqual(len(self.writes),4)

    def test_failed_commit_never_deletes_existing_group(self):
        plan = adapter.preview(self.cfg,"ecs.c7.large",self.cli)
        self.commit.side_effect = RuntimeError
        with self.assertRaises(RuntimeError):
            adapter.deploy(self.cfg,plan,self.commit,self.cli)
        self.assertEqual([a for a,_ in self.writes],["ModifyScalingConfiguration"]*2)
        self.assertEqual(self.fixture.config["InstanceType"],"ecs.g7.large")

    def test_failed_commit_rolls_back_created_group(self):
        self.unbound()
        plan = adapter.preview(self.cfg,"default",self.cli)
        self.commit.side_effect = RuntimeError
        with self.assertRaises(RuntimeError):
            adapter.deploy(self.cfg,plan,self.commit,self.cli)
        self.assertEqual(self.writes[-1][0],"DeleteScalingGroup")

    def test_change_only_profile(self):
        self.assertIn("ecs.c7.large",[r["label"] for r in adapter.templates(self.cfg,self.cli)])
        plan = adapter.preview(self.cfg,"ecs.c7.large",self.cli)
        adapter.deploy(self.cfg,plan,self.commit,self.cli)
        self.commit.assert_called_once_with(dict(ecs=plan["ecs"],ess=test_ess.GROUP))
        self.assertEqual(len(self.writes),1)
        self.assertEqual(self.writes[0][1]["ScalingConfigurationId"],"asc-test")

    def test_block_drift_or_activity(self):
        plan = adapter.preview(self.cfg,"ecs.c7.large",self.cli)
        self.fixture.group["TotalCapacity"] = 1
        with self.assertRaises(ValueError):
            adapter.deploy(self.cfg,plan,self.commit,self.cli)
        self.fixture.group["TotalCapacity"] = 0
        self.fixture.config["Tags"] = []
        with self.assertRaises(ValueError):
            adapter.deploy(self.cfg,plan,self.commit,self.cli)
        self.assertFalse(self.writes)
        self.commit.assert_not_called()

    def test_spoof_and_reprice(self):
        plan = adapter.preview(self.cfg,"ecs.c7.large",self.cli)
        plan["ecs"]["securityGroupId"] = "sg-other"
        with self.assertRaises(ValueError):
            adapter.deploy(self.cfg,plan,self.commit,self.cli)
        plan = adapter.preview(self.cfg,"ecs.c7.large",self.cli)
        self.fixture.f.prices.update(OriginalPrice="1.16")
        with self.assertRaises(ValueError):
            adapter.deploy(self.cfg,plan,self.commit,self.cli)
        self.assertFalse(self.writes)

    def test_manager_creates_then_redeploys_pinned_group_across_restart(self):
        import compute
        import checkpoint
        from pathlib import Path
        from tempfile import TemporaryDirectory
        from unittest.mock import patch
        self.unbound()
        self.cfg["join"]["knownHosts"] = "ecs-identity"
        compute.validate(self.cfg)
        control = compute.compute_control.ESSControl()
        with TemporaryDirectory() as tmp, patch.object(adapter, "_runner", return_value=self.cli):
            path = Path(tmp).resolve()/"state"

            def send(action, **fields):
                with checkpoint.locked(path) as journal:
                    pool = compute.Pool(None, journal, self.cfg, "sbi-app", "app")
                    if journal.read() is None:
                        pool.pause(True, 1)
                    req = dict(cluster=self.cfg["cluster"], namespace="sbi-app", application="app",
                               action=action, **fields)
                    return control.handle(pool, self.cfg, req)["ess"]

            view = send("essStatus")
            self.assertFalse(view["configured"])
            with self.assertRaises(ValueError):
                send("essPlan", **dict(view["policy"], enabled=True))
            for label in ("default", "ecs.c7.large", "ecs.g7.large"):
                preview = send("essPlan", **dict(view["policy"], template=label))["preview"]
                applied = send("essApply", approval=preview["approval"])
                control = compute.compute_control.ESSControl()
                view = send("essStatus")
                self.assertTrue(view["configured"])
                self.assertEqual(view["policy"], applied["policy"])
                self.assertEqual(view["policy"]["template"], label)
                self.assertFalse(view["policy"]["enabled"])
            self.assertEqual([x[0] for x in self.writes].count("CreateScalingGroup"), 1)
