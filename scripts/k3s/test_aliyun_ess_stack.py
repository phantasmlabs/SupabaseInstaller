import base64
import unittest

import aliyun_ess_stack as stack
import ess
import ess_identity


PLAN = dict(name="shop", region="cn-hangzhou", zone="cn-hangzhou-a", instanceType="ecs.g7.large",
            imageId="ubuntu_26_04_x64_20G_alibase_20261126.vhd", diskGiB=100,
            workerPublicKey="ssh-rsa AAAA test-key", vpcId="vpc-123", vSwitchId="vsw-123",
            securityGroupId="sg-123", cluster="kube-uid", maxWorkers=2, accountId="123456", anchorIp="10.0.1.3")


class WorkerStack(unittest.TestCase):
    def setUp(self):
        self.doc = stack.template(PLAN)
        self.props = {k: v["Properties"] for k, v in self.doc["Resources"].items()}

    def test_empty_on_creation(self):
        self.assertEqual(self.doc, stack.template(PLAN))
        self.assertEqual(set(self.doc["Outputs"]), {"ScalingGroupId", "ScalingRuleAri", "ScalingConfigurationId",
                                                    "RoleName", "KeyPairName"})
        self.assertEqual(self.props["Workers"]["MinSize"], 0)
        self.assertEqual(self.props["Workers"]["VSwitchId"], PLAN["vSwitchId"])
        self.assertNotIn("DesiredCapacity", self.props["Workers"])
        self.assertEqual(set(self.props["Enable"]), {"ScalingGroupId", "ScalingConfigurationId"})
        self.assertEqual(self.props["WorkerKey"]["PublicKeyBody"], "ssh-rsa AAAA")
        self.assertNotIn("RamRoleName", self.props["Launch"])

    def test_permissions(self):
        role = self.props["Controller"]
        self.assertEqual(role["AssumeRolePolicyDocument"]["Statement"][0]["Principal"],
                         {"Service": ["ecs.aliyuncs.com"]})
        reads, scaling = role["Policies"][0]["PolicyDocument"]["Statement"]
        self.assertTrue(all(action.startswith("ecs:Describe") for action in reads["Action"]))
        self.assertEqual(scaling["Resource"], [{"Fn::Join": ["", [
            "acs:ess:cn-hangzhou:123456:scalinggroup/", {"Fn::GetAtt": ["Workers", "ScalingGroupId"]}]]}])
        self.assertEqual(set(scaling["Action"]), {"ess:" + key for key in ess.Inventory._actions} |
                         {"ess:ExecuteScalingRule", "ess:DetachInstances", "ess:ModifyScalingConfiguration"})

    def test_reject_bad_input(self):
        for key, value in (("cluster", ""), ("maxWorkers", True), ("maxWorkers", 0), ("maxWorkers", 100),
                           ("diskGiB", 501), ("workerPublicKey", "private"), ("accountId", "*"),
                           ("anchorIp", "8.8.8.8"), ("zone", "cn-other-a"), ("imageId", "m-other")):
            with self.subTest(key=key), self.assertRaises(ValueError):
                stack.template(dict(PLAN, **{key: value}))

    def test_preflight_with_rendered_fields(self):
        # Convert ROS attributes to Describe* response shapes and use the
        # actual preflight checks. The stub denies all mutating actions.
        p = PLAN
        ids = dict(groupId="asg-test", configurationId="asc-test",
                   ruleAri="ari:acs:ess:cn-hangzhou:123456:scalingrule/asr-test")
        key = self.props["WorkerKey"]["KeyPairName"]
        cfg = {k: p[k] for k in ("region", "zone", "instanceType", "imageId", "vSwitchId", "securityGroupId")}
        cfg.update(currency="CNY", maxHourlyCents=100, systemDiskGiB=p["diskGiB"], keyPairName=key, profile="lab")
        launch = dict(self.props["Launch"], LifecycleState="Active", ScalingGroupId="asg-test",
                      ScalingConfigurationId="asc-test", KeyPairName=key)
        launch["Tags"] = launch.pop("TagList")
        launch["UserData"] = base64.b64encode(launch["UserData"].encode()).decode()
        self.assertEqual(launch["UserData"], ess_identity.userdata(p["anchorIp"]))
        records = dict(ScalingConfigurations=launch,
                       ScalingGroups=dict(self.props["Workers"], ScalingGroupId="asg-test", LifecycleState="Active",
                                          TotalCapacity=0, EnableDesiredCapacity=False,
                                          ActiveScalingConfigurationId="asc-test"),
                       ScalingRules=dict(self.props["AddOne"], ScalingGroupId="asg-test", ScalingRuleAri=ids["ruleAri"]))

        def fake(argv):
            self.assertTrue(argv[2].startswith("Describe"))
            kind = argv[2][8:]
            if kind == "Images":
                return dict(RequestId="ok", TotalCount=1, Images=dict(Image=[dict(
                    ImageId=p["imageId"], Architecture="x86_64", OSType="linux", ImageOwnerAlias="system",
                    Status="Available", DiskDeviceMappings={"DiskDeviceMapping": []})]))
            if kind == "Price":
                return dict(RequestId="ok", PriceInfo=dict(Price=dict(Currency="CNY", OriginalPrice=1, TradePrice=1)))
            return dict(RequestId="ok", TotalCount=1, **{kind: [records[kind]]})

        provider = ess.ESS(cfg, p["cluster"], ids, fake)
        provider.identity_anchor = p["anchorIp"]
        self.assertEqual(provider.preflight(), 100)
