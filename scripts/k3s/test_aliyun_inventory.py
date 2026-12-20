import unittest

from aliyun_inventory import discover

REGION = "cn-wulanchabu"
TYPE = "ecs.g7.xlarge"
IMAGE = "ubuntu_26_04_x64_20G_alibase_20261212.vhd"


class DiscoveryTest(unittest.TestCase):
    def setUp(self):
        self.calls = []
        self.account = "1234567891234567"
        self.anchor = dict(InstanceId="i-host", Status="Running", RegionId=REGION, ZoneId=REGION+"-b",
                           InstanceNetworkType="vpc", OSType="linux", SecurityGroupIds=dict(SecurityGroupId=["sg-abc"]),
                           VpcAttributes=dict(VpcId="vpc-abc", VSwitchId="vsw-abc",
                                              PrivateIpAddress=dict(IpAddress=["10.1.1.3"])))
        self.stock = dict(InstanceType=TYPE, SystemDisk="cloud_essd")
        self.images = [dict(ImageId=IMAGE, Status="Available", OSType="linux",
                            Architecture="x86_64", ImageOwnerAlias="system")]
        self.price = dict(Currency="CNY", OriginalPrice="1.141", TradePrice="1.11")

    def run_cli(self, argv):
        self.calls.append(argv)
        action = argv[2]
        args = dict(zip(argv[3::2], argv[4::2]))
        self.assertEqual(args["--profile"], "test")
        self.assertEqual(args["--region"], REGION)
        if action == "GetCallerIdentity":
            self.assertEqual(argv[1], "sts")
            return dict(RequestId="req", AccountId=self.account)
        self.assertEqual(argv[1], "ecs")
        self.assertEqual(args["--RegionId"], REGION)
        if action == "DescribeInstances":
            self.assertEqual(args["--InstanceIds"], '["i-host"]')
            return dict(RequestId="req", Instances=dict(Instance=[self.anchor]), TotalCount=1)
        if action == "DescribeAvailableResource":
            kind = args["--DestinationResource"]
            stock = dict(Status="Available", StatusCategory="WithStock", Value=self.stock[kind])
            if kind == getattr(self, "override_kind", None):
                stock.pop("StatusCategory")
                stock.update(self.override)
            group = dict(Type=kind, SupportedResources=dict(SupportedResource=[stock]))
            zones = [dict(ZoneId=REGION+"-"+z, RegionId=REGION, Status="Available",
                          AvailableResources=dict(AvailableResource=[group])) for z in ("b", "a")]
            return dict(RequestId="req", AvailableZones=dict(AvailableZone=zones))
        if action == "DescribeImages":
            page = int(args["--PageNumber"])
            return dict(RequestId="req", RegionId=REGION, PageNumber=page, TotalCount=len(self.images),
                        Images=dict(Image=self.images[(page-1)*100:page*100]))
        if action == "DescribePrice":
            self.assertEqual(args["--SystemDisk.PerformanceLevel"], "PL1")
            self.assertEqual(args["--SystemDisk.Size"], "100")
            self.assertEqual(args["--InternetMaxBandwidthOut"], "0")
            return dict(RequestId="req", PriceInfo=dict(Price=self.price))
        self.fail(action)

    def plan(self, **kwargs):
        return discover("test", REGION, TYPE, 100, run=self.run_cli, **kwargs)

    def test_new_private_and_pagination(self):
        self.images += [dict(ImageId="other"+str(i)) for i in range(99)]
        newest = IMAGE.replace("1212", "1213")
        self.images.append(dict(self.images[0], ImageId=newest))
        self.assertEqual(self.plan(), dict(accountId=self.account, zone=REGION+"-a", imageId=newest,
                                           hourlyCents=115, existing=None))
        self.assertEqual([c[2] for c in self.calls].count("DescribeImages"), 2)

    def test_hangzhou_disk_capacity_without_stock_category(self):
        self.override_kind = "SystemDisk"
        self.override = dict(Min=20, Max=2048)
        self.assertEqual(self.plan()["zone"], REGION+"-a")
        for change in (dict(Max=99), dict(Min=101), dict(Status="SoldOut"),
                       dict(StatusCategory="SoldOut"), dict(Max=None), dict(Max=0)):
            self.override = dict({"Min": 20, "Max": 2048}, **change)
            with self.subTest(change=change), self.assertRaises(ValueError):
                self.plan()
        self.override_kind = "InstanceType"
        self.override = dict(Min=20, Max=2048)
        with self.assertRaises(ValueError):
            self.plan()

    def test_adopt(self):
        actual = self.plan(instance_id="i-host")
        self.assertEqual(actual["zone"], REGION+"-b")
        self.assertEqual(actual["existing"], dict(instanceId="i-host", vpcId="vpc-abc", vSwitchId="vsw-abc",
                                                   securityGroupId="sg-abc", privateIp="10.1.1.3"))
        with self.assertRaises(ValueError):
            self.plan(instance_id="i-host", zone=REGION+"-a")

    def test_fail_closed(self):
        for target, key, value in [(self.anchor, "InstanceId", "i-other"), (self.anchor, "Status", "Stopped"),
                                  (self.anchor["SecurityGroupIds"], "SecurityGroupId", ["sg-a", "sg-b"]),
                                  (self.anchor["VpcAttributes"]["PrivateIpAddress"], "IpAddress", ["8.8.8.8"]),
                                  (self.stock, "SystemDisk", "cloud_ssd"), (self.stock, "InstanceType", TYPE+"2"),
                                  (self.images[0], "ImageOwnerAlias", "self"), (self.images[0], "Architecture", "arm64"),
                                  (self.images[0], "Status", "Unavailable"), (self.price, "Currency", "USD")]:
            with self.subTest(key=key):
                old, target[key] = target[key], value
                with self.assertRaises(ValueError):
                    self.plan(instance_id="i-host")
                target[key] = old
        self.account = None
        with self.assertRaises(ValueError):
            self.plan()
