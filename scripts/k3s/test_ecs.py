import json
import subprocess
import unittest
from unittest.mock import patch

import ecs


CONFIG = dict(profile="private-lab", region="cn-hangzhou", zone="cn-hangzhou-i", vSwitchId="vsw-123",
              securityGroupId="sg-123", imageId="m-123", instanceType="ecs.g7.large",
              keyPairName="lab-key", systemDiskGiB=40, maxHourlyCents=115, currency="CNY")
OP = "1" * 32
HOST = "sbi-" + "f" * 16
ID = "i-123"
CLUSTER = "a1b2-c3d4"


def group(name, rows):
    return {"TotalCount": len(rows), name + "s": {name: rows}}


class ECSTest(unittest.TestCase):
    def setUp(self):
        self.calls = []
        self.ecs = ecs.ECS(CONFIG, CLUSTER, self.fake)
        self.prices = dict(OriginalPrice="1.141", TradePrice=1.1, Currency="CNY")
        self.image = dict(ImageId="m-123", ImageOwnerAlias="self", Status="Available", OSType="linux",
                          DiskDeviceMappings=dict(DiskDeviceMapping=[dict(Type="system", Size="30")]))
        self.disks = [dict(Type="system", InstanceId=ID, Category="cloud_essd", Size=40, DeleteWithInstance=True)]
        self.worker = dict(InstanceName=HOST, HostName=HOST, InstanceId=ID, InstanceChargeType="PostPaid",
                           InstanceType="ecs.g7.large", ImageId="m-123", KeyPairName="lab-key",
                           RegionId="cn-hangzhou", ZoneId="cn-hangzhou-i", Status="Running",
                           DeletionProtection=False, SpotStrategy="NoSpot", InternetMaxBandwidthOut=0,
                           PublicIpAddress=dict(IpAddress=[]), SecurityGroupIds=dict(SecurityGroupId=["sg-123"]),
                           VpcAttributes=dict(VSwitchId="vsw-123", PrivateIpAddress=dict(IpAddress=["10.1.2.3"])),
                           Tags=dict(Tag=[dict(TagKey=k, TagValue=v) for k, v in
                                          self.ecs._tags(OP, HOST).items()]))
        self.instances = []

    def fake(self, argv):
        action = argv[2]
        opts = dict(zip(argv[3::2], argv[4::2]))
        self.calls.append((action, opts))
        self.assertEqual(argv[:2], ["aliyun", "ecs"])
        self.assertEqual(opts["--profile"], CONFIG["profile"])
        self.assertEqual(opts["--region"], CONFIG["region"])
        result = {"RequestId": "r1"}
        if action == "DescribeImages":
            result.update(group("Image", [self.image]))
        elif action == "DescribeInstances":
            result.update(group("Instance", self.instances))
        elif action == "DescribePrice":
            result.update(PriceInfo={"Price": self.prices})
        elif action == "RunInstances":
            result.update(InstanceIdSets={"InstanceIdSet": [ID]})
        elif action == "DescribeDisks":
            self.assertEqual(opts["--DiskType"], "all")
            result.update(group("Disk", [disk for disk in self.disks if
                                         str(disk["DeleteWithInstance"]).lower() == opts["--DeleteWithInstance"]]))
            self.assertEqual(opts["--InstanceId"], ID)
        else:
            self.assertIn(action, ("StopInstance", "DeleteInstance"))
        return result

    def test_core_protection_and_inventory_isolation(self):
        from cores import CoreECS
        core = CoreECS(CONFIG, CLUSTER, 0, self.fake)
        core.ensure(OP, HOST)
        opts = self.calls[-1][1]
        self.assertEqual(opts["--DeletionProtection"], "true")
        self.assertIn("sbi-core-0", opts.values())
        self.assertNotIn("sbi-cluster", opts.values())
        self.instances = [self.worker]
        with self.assertRaises(ValueError):
            core.inventory()
        self.worker.update(DeletionProtection=True, Tags=dict(Tag=[
            dict(TagKey=k, TagValue=v) for k,v in core._tags(OP, HOST).items()]))
        self.assertEqual(core.inventory()[0]["id"], ID)
        self.assertEqual(self.calls[-1][1]["--Tag.1.Key"], "sbi-core-0")
        with self.assertRaises(ValueError):
            self.ecs.inspect(OP, HOST, ID)
        with self.assertRaises(ValueError):
            core.release(OP, HOST, ID)
        self.assertFalse(any(a in ("DeleteInstance", "StopInstance") for a,_ in self.calls))

    def test_create_lost_ack_and_reconcile(self):
        self.assertEqual(self.ecs.quote(), 115)
        self.assertEqual(self.ecs.ensure(OP, HOST), dict(id=ID, ip="", status="Pending"))
        create = self.calls[-1][1]
        self.assertEqual(create["--InternetMaxBandwidthOut"], "0")
        self.assertEqual(create["--InstanceChargeType"], "PostPaid")
        self.assertEqual(create["--Amount"], "1")
        self.assertEqual(create["--Tag.3.Value"], OP)
        self.assertEqual(create["--Tag.2.Value"], CLUSTER)
        self.assertEqual(create["--Tag.1.Value"], "k3s-compute-v1")
        self.assertEqual(create["--HostName"], HOST)
        self.assertNotIn("--Password", create)
        self.assertNotIn("--UserData", create)
        self.assertEqual(len(create["--ClientToken"]), 64)
        # A repeated create before the ECS listing has caught up must replay the same token and body.
        self.ecs.ensure(OP, HOST)
        self.assertEqual(create, self.calls[-1][1])
        self.instances.append(self.worker)
        self.assertEqual(self.ecs.ensure(OP, HOST)["ip"], "10.1.2.3")
        self.assertEqual(self.calls[-1][0], "DescribeInstances")
        self.assertEqual(self.ecs.inspect(OP, HOST, ID)["status"], "Running")
        self.assertEqual(json.loads(self.calls[-1][1]["--InstanceIds"]), [ID])

    def test_inventory_rejects_truncated_and_repeated_pages(self):
        empty = dict(group("Instance", []), TotalCount=1)
        with patch.object(self.ecs, "_call", return_value=empty), self.assertRaises(ValueError):
            self.ecs.inventory()
        page = dict(group("Instance", [self.worker]), NextToken="token")
        with patch.object(self.ecs, "_call", return_value=page) as call, self.assertRaises(ValueError):
            self.ecs.inventory()
        self.assertEqual(call.call_args.kwargs["NextToken"], "token")

    def test_inventory_does_not_blindly_accept_unmanaged_nodes(self):
        self.instances.append(self.worker)
        self.assertEqual(self.ecs.inventory(), [dict(id=ID, ip="10.1.2.3", hostname=HOST,
                                                       operation=OP, status="Running")])
        self.assertEqual(self.calls[-1][1]["--Tag.1.Value"], CLUSTER)
        self.instances.append(self.worker)
        with self.assertRaises(ValueError):
            self.ecs.inventory()
        self.instances.pop()
        self.worker["Tags"]["Tag"].pop()
        with self.assertRaises(ValueError):
            self.ecs.inventory()
        self.assertTrue(all(action == "DescribeInstances" for action, _ in self.calls))

    def test_price_multiplication_rounds_up_and_rejects_bad_currency(self):
        for invalid in (dict(OriginalPrice="1.1501"), dict(TradePrice=1.16), dict(TradePrice=-1),
                        dict(Currency="USD"), dict(OriginalPrice="NaN"), dict(TradePrice=None)):
            before = self.prices
            self.prices = dict(self.prices, **invalid)
            with self.assertRaises(ValueError):
                self.ecs.ensure(OP, HOST)
            self.prices = before
        self.assertFalse(any(action == "RunInstances" for action, _ in self.calls))

    def test_image_preflight_blocks_unbudgeted_disks(self):
        self.image["DiskDeviceMappings"]["DiskDeviceMapping"].append({"Type": "data", "Size": "20"})
        with self.assertRaises(ValueError):
            self.ecs.ensure(OP, HOST)
        self.assertEqual(self.calls[-1][0], "DescribeImages")

    def test_release_stops_then_deletes_only_pinned_instance(self):
        self.instances.append(self.worker)
        for state, action in (("Running", "StopInstance"), ("Stopping", "DescribeInstances"),
                              ("Stopped", "DeleteInstance")):
            self.worker["Status"] = state
            self.assertFalse(self.ecs.release(OP, HOST, ID, expected_ip="10.1.2.3"))
            self.assertEqual(self.calls[-1][0], action)
            if action == "StopInstance":
                self.assertEqual(self.calls[-1][1]["--ForceStop"], "false")
            elif action == "DeleteInstance":
                self.assertEqual(self.calls[-1][1]["--Force"], "false")
        self.instances.clear()
        self.assertTrue(self.ecs.release(OP, HOST, ID))
        self.assertEqual(self.calls[-1][0], "DescribeInstances")

    def test_changed_asset_never_stopped_or_released(self):
        for changed in (dict(RegionId="cn-beijing"), dict(InstanceId="i-other"), dict(Tags={"Tag": []}),
                        dict(DeletionProtection=True), dict(HostName="db"), dict(KeyPairName="different"),
                        dict(InstanceChargeType="PrePaid"), dict(SpotStrategy="SpotAsPriceGo"),
                        dict(EipAddress={"IpAddress": "8.8.8.8"}), dict(InternetMaxBandwidthOut=1),
                        dict(PublicIpAddress={"IpAddress": ["8.8.8.8"]})):
            self.instances = [dict(self.worker, **changed)]
            with self.assertRaises(ValueError):
                self.ecs.release(OP, HOST, ID)
        self.instances = [self.worker]
        with self.assertRaises(ValueError):
            self.ecs.release(OP, HOST, ID, expected_ip="10.1.2.4")
        system = self.disks[0]
        for added in (dict(Type="data"), dict(DeleteWithInstance=False), dict(InstanceId="i-other")):
            self.disks = [dict(system, **added)]
            with self.assertRaises(ValueError):
                self.ecs.release(OP, HOST, ID)
        for delete in (True, False):
            self.disks = [system, dict(system, Type="data", DeleteWithInstance=delete)]
            with self.assertRaises(ValueError):
                self.ecs.release(OP, HOST, ID)
        self.assertTrue(all(action.startswith("Describe") for action, _ in self.calls))

    def test_untrusted_configuration_rejected(self):
        for bad in (dict(profile="--help"), dict(keyPairName="unsafe name"), dict(zone="cn-other-i"),
                    dict(maxHourlyCents=True), dict(currency="CAD"), dict(systemDiskGiB=0),
                    dict(accessKeySecret="forbidden")):
            with self.assertRaises(ValueError):
                ecs.ECS(dict(CONFIG, **bad), CLUSTER, self.fake)
        for bad in (None, "", "--help", "i-*"):
            with self.assertRaises(ValueError):
                self.ecs.release(OP, HOST, bad)
        self.assertFalse(self.calls)

    def test_incomplete_responses_not_absence(self):
        for result in (dict(), {"Instances": {}}, group("Instance", []) | {"NextToken": "next"},
                       group("Instance", []) | {"TotalCount": 5}):
            provider = ecs.ECS(CONFIG, CLUSTER, lambda argv: dict(result, RequestId="r"))
            with self.assertRaises(ValueError):
                provider.release(OP, HOST, ID)

    def test_cli_errors_never_echo_profile_or_child_output(self):
        with patch("ecs.subprocess.run", side_effect=subprocess.TimeoutExpired("secret", 60)):
            with self.assertRaisesRegex(ValueError, "uncertain") as captured:
                ecs.ECS(CONFIG, CLUSTER).quote()
            self.assertNotIn("secret", str(captured.exception))
            self.assertNotIn(CONFIG["profile"], str(captured.exception))


if __name__ == "__main__":
    unittest.main()
