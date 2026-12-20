import unittest
import base64
from unittest.mock import Mock, patch

import compute
import ess
import test_ecs as fixtures

GROUP = dict(groupId="asg-test", configurationId="asc-test",
             ruleAri="ari:acs:ess:cn-hangzhou:123456:scalingrule/asr-test")


class GroupTest(unittest.TestCase):
    def setUp(self):
        self.f = fixtures.ECSTest()
        self.f.setUp()
        self.cloud = ess.ESS(fixtures.CONFIG, fixtures.CLUSTER, GROUP, self.run_cli)
        self.commands = []
        common = dict(ScalingGroupId="asg-test")
        tags = self.cloud.tags()
        self.f.worker["Tags"]["Tag"] = [dict(TagKey=k, TagValue=v) for k, v in tags.items()]
        self.group = dict(common, LifecycleState="Active", ActiveScalingConfigurationId="asc-test",
                          MinSize=0, MaxSize=2, HealthCheckType="NONE", EnableDesiredCapacity=False, TotalCapacity=0, ScalingPolicy="release", VSwitchIds=["vsw-123"])
        self.rule = dict(common, ScalingRuleAri=GROUP["ruleAri"], ScalingRuleType="SimpleScalingRule",
                         AdjustmentType="QuantityChangeInCapacity", AdjustmentValue=1)
        self.config = dict(common, ScalingConfigurationId="asc-test", LifecycleState="Active",
                           InstanceType="ecs.g7.large", ImageId="m-123", KeyPairName="lab-key",
                           SecurityGroupId="sg-123", InternetMaxBandwidthOut=0, SpotStrategy="NoSpot",
                           SystemDiskCategory="cloud_essd", SystemDiskPerformanceLevel="PL1", SystemDiskSize=40,
                           Tags=[dict(Key=k, Value=v) for k, v in tags.items()])
        self.activity = dict(common, ScalingActivityId="asa-grow", StatusCode="InProgress", ScalingInstanceNumber=1)
        self.member = dict(common, ScalingConfigurationId="asc-test", CreationType="AutoCreated",
                           InstanceId=fixtures.ID, ScalingActivityId="asa-grow", LifecycleState="InService",
                           HealthStatus="Healthy")
        self.rows = dict(ScalingGroups=[self.group], ScalingRules=[self.rule], ScalingConfigurations=[self.config],
                         ScalingActivities=[self.activity], ScalingInstances=[])
        self.cfg = dict(ess=GROUP, ecs=fixtures.CONFIG, cluster=fixtures.CLUSTER, workers=[], minNodes=1, maxNodes=3,
                        anchor=dict(name="server", ip="10.0.0.1", uid="uid1"), maxMonthlyCents=200000,
                        join=dict(server="https://10.0.0.1:6443", digest="a"*64, tokenFile="/token",
                                  identityFile="/key", knownHosts="/hosts"))
        self.w = dict(operation=fixtures.OP, name=self.cloud.node_name(fixtures.ID), id=fixtures.ID,
                      ip="10.1.2.3", activity="asa-grow", uid="worker1")

    def run_cli(self, argv):
        if argv[1] == "ecs":
            self.assertTrue(argv[2].startswith("Describe"))
            return self.f.fake(argv)
        self.assertEqual(argv[:2], ["aliyun", "ess"])
        action = argv[2]
        self.commands.append(argv)
        if action.startswith("Describe"):
            key = action[8:]
            return dict(RequestId="req", TotalCount=len(self.rows[key]), **{key: self.rows[key]})
        return dict(RequestId="req", ScalingActivityId={"ExecuteScalingRule":"asa-grow",
                                                       "RemoveInstances":"asa-shrink"}[action])

    def visible(self):
        self.activity["StatusCode"] = "Successful"
        self.rows["ScalingInstances"].append(self.member)
        self.f.instances.append(self.f.worker)

    def test_inventory_before_enablement(self):
        inventory = ess.Inventory("private-lab", "cn-hangzhou", GROUP["groupId"],
                                  fixtures.CLUSTER, self.run_cli)
        self.group.pop("HealthCheckType")
        self.group.update(HealthCheckTypes=["ECS"], LifecycleState="Inactive",
                          EnableDesiredCapacity=True, ScalingPolicy="forceRelease")
        self.config.update(RamRoleName="sensitive-controller-name", InternetMaxBandwidthOut=20,
                           KeyPairName=None, ImageId="ubuntu.vhd", SystemDiskPerformanceLevel=None, Tags=[])
        self.rows["ScalingRules"] = []
        report = inventory.diagnose()
        self.assertTrue(report["readOnly"])
        self.assertEqual(report["suggestedRule"]["ScalingGroupId"], GROUP["groupId"])
        self.assertEqual(report["suggestedRule"]["AdjustmentValue"], 1)
        for expected in ("inactive", "automatic health", "desired capacity", "ScalingPolicy",
                         "RAM role", "worker key pair", "private worker image", "PL1",
                         "InternetMaxBandwidthOut", "ownership tags", "SimpleScalingRule"):
            self.assertIn(expected, " ".join(report["issues"]))
        self.assertNotIn("sensitive-controller-name", str(report))
        with self.assertRaises(ValueError):
            inventory.api("ExecuteScalingRule")
        self.assertTrue(all(a[2].startswith("Describe") for a in self.commands))

    def test_ambiguous_rule_not_recreated_or_executed(self):
        self.assertEqual(self.cloud.diagnose()["ruleAri"], GROUP["ruleAri"])
        self.rows["ScalingRules"].append(dict(self.rule, AdjustmentValue=-1))
        report = self.cloud.diagnose()
        self.assertNotIn("suggestedRule", report)
        self.assertNotIn("ruleAri", report)
        with self.assertRaisesRegex(ValueError, "dedicated ESS"):
            self.cloud.submit(fixtures.OP)
        self.assertTrue(all(a[2].startswith("Describe") for a in self.commands))

    def test_identity_setup_only_empty_and_idempotent(self):
        import ess_identity
        image = "ubuntu_26_04_x64_20G_alibase_20261126.vhd"
        self.cfg["join"]["knownHosts"] = "ecs-identity"
        self.cfg["ecs"] = dict(fixtures.CONFIG, imageId=image)
        compute.validate(self.cfg)
        cloud = compute.provider(self.cfg)
        self.config.update(ImageId=image)
        self.f.image.update(ImageId=image, ImageOwnerAlias="system", Architecture="x86_64",
                            DiskDeviceMappings={"DiskDeviceMapping": []})
        updates = []

        def cli(argv):
            if argv[2] != "ModifyScalingConfiguration":
                return self.run_cli(argv)
            self.assertEqual(argv[-4:-1], ["--ScalingConfigurationId", cloud.config, "--UserData"])
            self.config["UserData"] = argv[-1]
            updates.append(argv)
            return dict(RequestId="ok")

        cloud.run = cli
        with self.assertRaises(ValueError):
            ess_identity.install(cloud, "asc-other")
        with patch.dict(self.group, TotalCapacity=1), self.assertRaises(ValueError):
            ess_identity.install(cloud, cloud.config)
        with patch.dict(self.config, UserData="foreign"), self.assertRaises(ValueError):
            ess_identity.install(cloud, cloud.config)
        with self.assertRaises(ValueError):
            cloud.api("ModifyScalingConfiguration")
        self.assertFalse(updates)
        self.assertEqual(ess_identity.install(cloud, cloud.config), "installed and verified")
        self.assertEqual(ess_identity.install(cloud, cloud.config), "already installed")
        self.assertEqual(len(updates), 1)
        self.assertEqual(self.config["UserData"], ess_identity.userdata("10.0.0.1"))

    def test_signed_worker_requires_exact_boot_script(self):
        import ess_identity
        image = "ubuntu_26_04_x64_20G_alibase_20261126.vhd"
        cloud = ess.ESS(dict(fixtures.CONFIG, imageId=image), fixtures.CLUSTER, GROUP, self.run_cli)
        anchor = "10.0.0.1"
        data = ess_identity.userdata(anchor)
        self.config.update(ImageId=image, UserData=data)
        self.f.image.update(ImageId=image, ImageOwnerAlias="system", Architecture="x86_64",
                            DiskDeviceMappings={"DiskDeviceMapping": []})
        with self.assertRaises(ValueError):
            cloud.preflight()
        cloud.identity_anchor = anchor
        cloud.preflight()
        self.config["UserData"] = base64.b64decode(data).decode()
        cloud.preflight()
        for bad in ("", data+"x", ess_identity.userdata("10.0.0.2")):
            self.config["UserData"] = bad
            with self.assertRaises(ValueError):
                cloud.preflight()
        with patch.object(ess_identity, "fetch", side_effect=[ValueError("bad signature"), "pin"]) as fetch, \
                patch.object(cloud, "console_key") as console:
            with self.assertRaises(ValueError):
                cloud.worker_key(fixtures.ID, "10.0.0.2")
            for _ in range(2):
                self.assertEqual(cloud.worker_key(fixtures.ID, "10.0.0.2"), "pin")
            fetch.assert_called_with(fixtures.ID, "10.0.0.2", "cn-hangzhou", "123456")
            self.assertEqual(fetch.call_count, 2)
            console.assert_not_called()

    def test_worker_connect_timeout_does_not_cache_a_pin(self):
        import ess_identity
        self.cloud.identity_anchor = "10.0.0.1"
        with patch.object(ess_identity.socket, "create_connection", side_effect=TimeoutError()), \
                patch.object(ess_identity.time, "monotonic", side_effect=[0, 6]), \
                patch.object(self.cloud, "console_key") as console:
            with self.assertRaises(ess.IdentityPending):
                self.cloud.worker_key(self.w["id"], self.w["ip"])
            self.assertFalse(self.cloud.has_pin(self.w))
            console.assert_not_called()
        with patch.object(ess_identity, "fetch", return_value="verified"):
            self.assertEqual(self.cloud.worker_key(self.w["id"], self.w["ip"]), "verified")

    def test_public_image_is_ess_only(self):
        image = "ubuntu_26_04_x64_20G_alibase_20261126.vhd"
        spec = dict(fixtures.CONFIG, imageId=image)
        with self.assertRaises(ValueError):
            fixtures.ecs.ECS(spec, fixtures.CLUSTER)
        cloud = ess.ESS(spec, fixtures.CLUSTER, GROUP, self.run_cli)
        self.config.update(ImageId=image)
        self.f.image.update(ImageId=image, ImageOwnerAlias="system", Architecture="x86_64",
                            DiskDeviceMappings={"DiskDeviceMapping": []})
        cloud.preflight()
        self.f.image.update(ImageOwnerAlias="marketplace")
        with self.assertRaisesRegex(ValueError, "unverified"):
            cloud.preflight()

    def test_plural_fields_and_empty_inventory(self):
        for field in ("InstanceType", "SecurityGroupId"):
            self.config[field+"s"] = [self.config.pop(field)]
        self.cloud.preflight()
        self.config["SecurityGroupId"] = "sg-other"
        with self.assertRaises(ValueError):
            self.cloud.preflight()
        with patch.object(self.cloud, "api", return_value=dict(TotalCount=0)):
            self.assertEqual(self.cloud.members(), {})
        with patch.object(self.cloud, "api", return_value=dict(TotalCount=1)):
            with self.assertRaises(ValueError):
                self.cloud.members()

    def test_small_pages_and_drift(self):
        pages = [dict(TotalCount=11, PageNumber=1, ScalingInstances=[{}]*10),
                 dict(TotalCount=11, PageNumber=2, ScalingInstances=[{}])]
        with patch.object(self.cloud, "api", side_effect=pages) as api:
            self.assertEqual(len(self.cloud.rows("ScalingInstances")), 11)
            self.assertEqual([c.kwargs["PageSize"] for c in api.call_args_list], [10, 10])
        for change in (dict(TotalCount=12), dict(PageNumber=1), dict(ScalingInstances=[])):
            with patch.object(self.cloud, "api", side_effect=[pages[0], dict(pages[1], **change)]):
                with self.assertRaises(ValueError):
                    self.cloud.rows("ScalingInstances")

    def test_check_without_load_is_read_only(self):
        import json
        from tempfile import TemporaryDirectory
        from pathlib import Path
        with TemporaryDirectory() as temp:
            policy = Path(temp) / "policy"
            policy.write_text(json.dumps(self.cfg))
            state = Path(temp) / "state"
            args = ["compute", "ess-check", "--namespace", "shop-private", "--name", "shop",
                    "--policy", str(policy), "--state", str(state), "--kubeconfig", "/fake"]
            def get(*args):
                self.assertEqual(args[0], "get")
                return json.dumps({"metadata":{"uid":fixtures.CLUSTER}}).encode() if "namespace/kube-system" in args else b""
            with patch.object(compute.sys, "argv", args), patch.object(compute, "provider", return_value=self.cloud), \
                    patch.object(compute.release, "kubectl", return_value=get), patch.object(compute, "credentials"), \
                    patch.object(compute.nodes, "discover", return_value=[dict(self.cfg["anchor"], control=True, ready=True)]), \
                    patch("builtins.print") as output:
                compute.main()
                self.assertTrue(json.loads(output.call_args.args[0])["preview"])
                self.assertFalse(state.exists())
                self.assertTrue(self.commands and all(cmd[2].startswith("Describe") for cmd in self.commands))

    def test_selection(self):
        compute.validate(self.cfg)
        self.assertIsInstance(compute.provider(self.cfg), ess.ESS)
        for cfg in (dict(self.cfg, ess=None), dict(self.cfg, ess=dict(GROUP, ruleAri="bad")),
                    dict(self.cfg, ecsTemplates={"extra":fixtures.CONFIG})):
            with self.assertRaises(ValueError):
                compute.validate(cfg)
        with self.assertRaises(ValueError):
            self.cloud._call("RunInstances")

    def test_group_health_response_forms(self):
        self.group.pop("HealthCheckType")
        with self.assertRaises(ValueError):
            self.cloud.check_group()
        self.group["HealthCheckTypes"] = ["NONE"]
        self.assertEqual(self.cloud.check_group(), self.group)
        for values in (["ECS"], ["NONE", "ECS"], [], None):
            with patch.dict(self.group, HealthCheckType="NONE", HealthCheckTypes=values), self.assertRaises(ValueError):
                self.cloud.check_group()

    def test_console_pin(self):
        self.cfg["join"]["knownHosts"] = "ecs-console"
        with self.assertRaises(ValueError):
            compute.validate(self.cfg)
        self.cfg["ecs"] = dict(fixtures.CONFIG, imageId="ubuntu_26_04_x64_20G_alibase_20261126.vhd")
        compute.validate(self.cfg)
        cloud = compute.provider(self.cfg)
        key = base64.b64encode(b"\x00\x00\x00\x0bssh-ed25519\x00\x00\x00 " + bytes(range(32))).decode()
        block = "-----BEGIN SSH HOST KEY KEYS-----\nssh-ed25519 " + key + " root@test\n-----END SSH HOST KEY KEYS-----"
        reply = dict(RequestId="req", InstanceId=fixtures.ID)
        cloud.run = Mock(return_value=reply)
        for text in ("", block*2, block.replace("ssh-ed25519", "ssh-rsa"), block):
            reply["ConsoleOutput"] = base64.b64encode(text.encode()).decode()
            if text == block:
                self.assertEqual(cloud.console_key(fixtures.ID), "ssh-ed25519 " + key)
                self.assertEqual(cloud.run.call_args.args[0][-4:-2], ["--RemoveSymbols", "true"])
            else:
                with self.assertRaises(ValueError):
                    cloud.console_key(fixtures.ID)
        with self.assertRaises(ValueError):
            cloud.console_key("i-other")
        empty = dict(reply, ConsoleOutput="")
        cloud.run = Mock(side_effect=[empty, reply])
        self.assertEqual(cloud.console_key(fixtures.ID), "ssh-ed25519 " + key)
        self.assertNotIn("--RemoveSymbols", cloud.run.call_args.args[0])
        for first in (dict(empty, InstanceId="i-other"), dict(reply, ConsoleOutput="????")):
            cloud.run = Mock(side_effect=[first, reply])
            with self.assertRaises(ValueError):
                cloud.console_key(fixtures.ID)
            self.assertEqual(cloud.run.call_count, 1)
        cloud.run = Mock(side_effect=[empty, dict(reply, InstanceId="i-other")])
        with self.assertRaises(ValueError):
            cloud.console_key(fixtures.ID)

    def test_essd_default_and_autopl(self):
        self.config.pop("SystemDiskPerformanceLevel")
        self.cloud.preflight()
        for changes in (dict(SystemDiskCategories=["cloud_auto"]), dict(SystemDiskCategory="cloud_auto"),
                        dict(SystemDiskPerformanceLevel="PL0"), dict(SystemDiskPerformanceLevel=None),
                        dict(SystemDiskProvisionedIops=10), dict(SystemDiskBurstingEnabled=True)):
            with patch.dict(self.config, changes), self.assertRaises(ValueError):
                self.cloud.submit(fixtures.OP)
        self.assertTrue(all(a[2].startswith("Describe") for a in self.commands))

    def test_preflight_blocks_drift(self):
        for obj, key, bad in ((self.rule, "AdjustmentValue", 2), (self.config, "ImageId", "m-other"),
                              (self.group, "MinSize", 1), (self.config, "InternetMaxBandwidthOut", 1),
                              (self.config, "Tags", []), (self.group, "TotalCapacity", 2)):
            with patch.dict(obj, {key:bad}), self.assertRaises(ValueError):
                self.cloud.submit(fixtures.OP)
        self.assertTrue(all(a[2].startswith("Describe") for a in self.commands))

    def test_activity_and_ownership(self):
        self.visible()
        self.cloud.check_inventory([self.w])
        for key, bad in (("CreationType", "Attached"), ("ScalingActivityId", "asa-other"),
                         ("ScalingGroupId", "asg-other")):
            with patch.dict(self.member, {key:bad}), self.assertRaises(ValueError):
                self.cloud.remove_worker(self.w)
        with self.assertRaises(ValueError):
            self.cloud.check_inventory([])
        with patch.dict(self.activity, StatusCode="Failed"), self.assertRaises(ValueError):
            self.cloud.resolve("asa-grow")
        with patch.dict(self.f.worker, DeletionProtection=True), self.assertRaises(ValueError):
            self.cloud.remove_worker(self.w)
        self.assertFalse(any(a[2] == "RemoveInstances" for a in self.commands))

    def test_removal_waits_for_both_cloud_views(self):
        self.visible()
        retiring = dict(self.w, removal="asa-shrink")
        with patch.dict(self.member, ScalingActivityId="asa-shrink"):
            self.assertEqual(self.cloud.inspect_worker(retiring)["status"], "Pending")
        with patch.dict(self.member, ScalingActivityId="asa-unrelated"), self.assertRaises(ValueError):
            self.cloud.inspect_worker(retiring)
        self.rows["ScalingInstances"].clear()
        with self.assertRaises(ValueError):
            self.cloud.inspect_worker(self.w)
        self.assertEqual(self.cloud.inspect_worker(retiring)["status"], "Pending")
        self.f.instances.clear()
        self.assertIsNone(self.cloud.inspect_worker(retiring))

    def test_reconcile_and_drain(self):
        journal = Mock()
        journal.read.return_value = None
        def pool():
            return compute.Pool(Mock(), journal, self.cfg, "ns", "shop", self.cloud)
        import copy
        journal.write.side_effect = lambda data: setattr(journal.read, "return_value", copy.deepcopy(data))
        p = pool()
        p.start("creating", dict(operation=fixtures.OP, name=fixtures.HOST, started=10), 10)
        self.assertEqual(p.advance(11), "provisioning")
        self.assertEqual(pool().advance(12), "provisioning")
        self.visible()
        self.assertEqual(pool().advance(13), "joining")
        with patch.object(compute, "join_worker"), patch.object(compute.nodes, "verify",
                return_value=dict(uid="worker1", schedulable=True)):
            self.assertEqual(pool().advance(14), "joining-complete")
        p = pool()
        p.start("releasing", p.data["workers"][0], 15)
        with patch.object(compute.nodes, "drained", return_value=False), self.assertRaises(ValueError):
            pool().advance(16)
        with patch.object(compute.nodes, "drained", return_value=True):
            self.assertEqual(pool().advance(17), "releasing")
            self.activity.update(ScalingActivityId="asa-shrink")
            self.assertEqual(pool().advance(18), "releasing")
        self.rows["ScalingInstances"].clear()
        self.f.instances.clear()
        with patch.object(compute.nodes, "remove", return_value=True):
            self.assertEqual(pool().advance(19), "removing-complete")
        self.assertEqual(pool().data["workers"], [])
        mutations = [a for a in self.commands if not a[2].startswith("Describe")]
        self.assertEqual([a[2] for a in mutations], ["ExecuteScalingRule", "RemoveInstances"])
        self.assertEqual(mutations[1][-2:], ["--InstanceIds.1", fixtures.ID])
        self.assertNotEqual(self.cloud.token(fixtures.OP, "up"), self.cloud.token(fixtures.OP, "down"))
