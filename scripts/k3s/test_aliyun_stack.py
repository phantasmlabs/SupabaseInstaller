import copy
import json
import unittest

from aliyun_stack import template


class StackTest(unittest.TestCase):
    def plan(self, mode="elastic", adopt=False):
        nodes = ["data-a", "data-b", "data-c", "app-a", "read-a"]
        old = dict(instanceId="i-original", privateIp="192.168.2.3", securityGroupId="sg-original",
                   vpcId="vpc-existing", vSwitchId="vsw-existing") if adopt else None
        return dict(name="shop", region="cn-wulanchabu", zone="cn-wulanchabu-a", mode=mode,
                    imageId="m-123", instanceType="ecs.g7.xlarge", publicKey="ssh-rsa AAAA private-comment",
                    diskGiB=100, bucket="sbi-shop-lab", existing=old,
                    nodes=nodes[int(adopt):{"single": 1, "ha": 4, "elastic": 5}[mode]])

    def test_all_layouts_deterministic_and_private(self):
        for mode in ("single", "ha", "elastic"):
            for existing in (True, False):
                with self.subTest(mode=mode, existing=existing):
                    plan = self.plan(mode, existing)
                    original = copy.deepcopy(plan)
                    stack = template(plan)
                    self.assertEqual(original, plan)
                    self.assertEqual(template(plan), stack)
                    resources = stack["Resources"]
                    outputs = stack["Outputs"]
                    self.assertNotIn("private-comment", json.dumps(stack))
                    self.assertNotIn("0.0.0.0/0", json.dumps(stack))
                    self.assertEqual(resources["Bucket"]["DeletionPolicy"], "Retain")
                    self.assertEqual(resources["Bucket"]["Properties"]["AccessControl"], "private")
                    self.assertEqual(outputs["Bucket"]["Value"], plan["bucket"])
                    hosts = []
                    for key, resource in resources.items():
                        if resource["Type"] != "ALIYUN::ECS::Instance":
                            continue
                        props = resource["Properties"]
                        hosts.append(props["HostName"])
                        self.assertEqual(props["DeletionProtection"], props["HostName"].startswith("data-"))
                        self.assertFalse(props["AllocatePublicIP"])
                        self.assertEqual(props["InternetMaxBandwidthOut"], 0)
                        self.assertEqual(props["InstanceChargeType"], "PostPaid")
                        self.assertEqual(props["SystemDiskPerformanceLevel"], "PL1")
                        self.assertEqual(props["SystemDiskSize"], 100)
                        self.assertEqual(props["HttpTokens"], "required")
                        for name in ("VpcId", "VSwitchId", "SecurityGroupId", "KeyPairName"):
                            self.assertEqual(props[name], outputs[name]["Value"])
                        self.assertEqual(outputs[key + "Ip"]["Value"], {"Fn::GetAtt": [key, "PrivateIp"]})
                        self.assertEqual(outputs[key + "Id"]["Value"], {"Fn::GetAtt": [key, "InstanceId"]})
                    self.assertEqual(hosts, plan["nodes"])
                    self.assertEqual("Vpc" in resources, not existing)
                    self.assertEqual("VSwitch" in resources, not existing)

    def test_adopt_never_enrolls_or_edits_original_resources(self):
        stack = template(self.plan(adopt=True))
        resources = stack["Resources"]
        self.assertNotIn("DataA", resources)
        self.assertNotIn("sg-original", json.dumps(resources))
        self.assertNotIn("i-original", json.dumps(resources))
        self.assertEqual(stack["Outputs"]["ExistingSecurityGroupId"]["Value"], "sg-original")
        self.assertEqual(stack["Outputs"]["DataAId"]["Value"], "i-original")
        self.assertEqual(stack["Outputs"]["DataAIp"]["Value"], "192.168.2.3")
        rules = resources["SecurityGroup"]["Properties"]["SecurityGroupIngress"]
        self.assertEqual({r["SourceCidrIp"] for r in rules}, {"192.168.2.3/32"})
        self.assertTrue(all(r["NicType"] == "intranet" for r in rules))

    def test_invalid_resources(self):
        for changes in (dict(publicKey="-----BEGIN PRIVATE KEY-----"), dict(publicKey=""),
                        dict(bucket="bucket*"), dict(diskGiB=True), dict(diskGiB=501),
                        dict(mode="bogus"), dict(nodes=["data-a"]), dict(nodes=["app-a"] * 4)):
            with self.subTest(changes=changes), self.assertRaises(ValueError):
                template(dict(self.plan(adopt=True), **changes))
        for ip in ("0.0.0.0", "127.0.0.1", "1.1.1.1", "169.254.169.254", "10.0.0.1/8"):
            plan = self.plan(adopt=True)
            plan["existing"]["privateIp"] = ip
            with self.assertRaises(ValueError):
                template(plan)

    def test_storage_is_private_and_scoped(self):
        stack = template(self.plan())
        self.assertNotIn("AccessKey", json.dumps(stack))
        props = stack["Resources"]["StorageUser"]["Properties"]
        self.assertNotIn("LoginProfile", props)
        self.assertEqual(props["UserName"], stack["Outputs"]["StorageUserName"]["Value"])
        policy, = props["Policies"]
        self.assertFalse(policy["IgnoreExisting"])
        bucket, objects, versions = policy["PolicyDocument"]["Statement"]
        arn = "acs:oss:*:${ALIYUN::AccountId}:sbi-shop-lab"
        self.assertEqual(bucket["Resource"], [{"Fn::Sub": arn}])
        self.assertEqual(set(bucket["Action"]),{"oss:ListObjects","oss:ListMultipartUploads",
                                               "oss:GetBucketLocation","oss:GetBucketVersioning"})
        self.assertEqual(versions,dict(Effect="Allow",Resource=[{"Fn::Sub":arn+"/stub/*"}],
                                       Action=["oss:GetObjectVersion"]))
        self.assertEqual(objects["Resource"], [{"Fn::Sub": arn + "/*"}])
        self.assertEqual(set(objects["Action"]), {"oss:GetObject", "oss:PutObject", "oss:DeleteObject",
                                                  "oss:ListParts", "oss:AbortMultipartUpload"})

    def test_existing_bucket_policy_never_infers_a_shared_tenant(self):
        from aliyun_permissions import joint_storage
        arn = "acs:oss:*:123456:example"
        self.assertEqual(joint_storage("123456","example"),dict(Version="1",Statement=[
            dict(Effect="Allow",Action=["oss:GetBucketVersioning"],Resource=[arn])]))
        self.assertEqual(joint_storage("123456","example","shop")["Statement"][1],
                         dict(Effect="Allow",Action=["oss:GetObjectVersion"],Resource=[arn+"/shop/*"]))
        for fields in [("*","example",None),("123456","*","shop"),("123456","example","../other"),
                       ("123456","example","*"),("123456","example","")]:
            with self.assertRaises(ValueError):
                joint_storage(*fields)
