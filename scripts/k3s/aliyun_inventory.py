"""Read-only Aliyun planning. No access keys, credentials or full API responses in plans."""
import ipaddress
import json

import ecs
from ecs import matches, require
from ess import PUBLIC_IMAGE


class _Inventory:
    # Reuse the worker's PL1 price calculation before network IDs exist.
    _call = ecs.ECS._call
    _spec = ecs.ECS._spec
    quote = ecs.ECS.quote

    def __init__(self, profile, region, instance_type, disk_gib, run):
        self.cfg = dict(profile=profile, region=region, instanceType=instance_type,
                        systemDiskGiB=disk_gib, currency="CNY", maxHourlyCents=10**9)
        self.run = run
        for key in ("profile", "region", "instanceType"):
            require(matches(self.cfg[key], ecs._FIELDS[key]), "invalid ECS " + key)
        require(type(disk_gib) is int and 20 <= disk_gib <= 2048, "invalid system disk size")

    def account(self):
        result = self.run(["aliyun", "sts", "GetCallerIdentity", "--profile", self.cfg["profile"],
                           "--region", self.cfg["region"]])
        require(isinstance(result, dict) and result.get("RequestId") and not result.get("Code")
                and matches(result.get("AccountId"), r"[0-9]{6,32}"), "unconfirmed Aliyun account")
        return result["AccountId"]

    def anchor(self, ident, attached=None):
        result = self._call("DescribeInstances", InstanceIds=json.dumps([ecs._instance_id(ident)]))
        rows = ecs._rows(result, "Instances", "Instance")
        require(len(rows) == 1, "existing ECS not found")
        row = rows[0]
        require(row["InstanceId"] == ident and row["RegionId"] == self.cfg["region"]
                and row["Status"] == "Running" and row["OSType"] == "linux"
                and row["InstanceNetworkType"] == "vpc", "expected running Linux VPC instance")
        vpc = row["VpcAttributes"]
        groups = row["SecurityGroupIds"]["SecurityGroupId"]
        if attached:
            require(matches(attached, ecs._FIELDS["securityGroupId"]) and isinstance(groups, list)
                    and len(groups) == 2 and groups.count(attached) == 1, "wrong project security group")
            groups = [g for g in groups if g != attached]
        ips = vpc["PrivateIpAddress"]["IpAddress"]
        require(matches(vpc["VpcId"], r"vpc-[a-z0-9]{1,60}")
                and matches(vpc["VSwitchId"], ecs._FIELDS["vSwitchId"])
                and isinstance(groups, list) and len(groups) == 1
                and matches(groups[0], ecs._FIELDS["securityGroupId"])
                and isinstance(ips, list) and len(ips) == 1 and isinstance(ips[0], str)
                and any(ipaddress.IPv4Address(ips[0]) in net for net in ecs._PRIVATE),
                "expected one ECS security group and private IP")
        return row["ZoneId"], dict(instanceId=ident, vpcId=vpc["VpcId"], vSwitchId=vpc["VSwitchId"],
                                   securityGroupId=groups[0], privateIp=ips[0])

    def zones(self, kind, expected, zone):
        response = self._call("DescribeAvailableResource", DestinationResource=kind,
                              InstanceType=self.cfg["instanceType"], ResourceType="instance",
                              InstanceChargeType="PostPaid", SpotStrategy="NoSpot",
                              IoOptimized="optimized", **({"ZoneId": zone} if zone else {}))
        result = set()
        for item in response["AvailableZones"]["AvailableZone"]:
            name = item["ZoneId"]
            require(item["RegionId"] == self.cfg["region"] and matches(name, ecs._FIELDS["zone"])
                    and name.startswith(self.cfg["region"] + "-"), "unexpected inventory zone")
            if (zone and name != zone) or item["Status"] != "Available":
                continue
            for group in item["AvailableResources"]["AvailableResource"]:
                if group["Type"] != kind:
                    continue
                for stock in group["SupportedResources"]["SupportedResource"]:
                    if (stock["Value"] == expected and stock["Status"] == "Available"
                            and (stock.get("StatusCategory") == "WithStock"
                                 or (kind == "SystemDisk" and "StatusCategory" not in stock
                                     and type(stock.get("Min")) is int and type(stock.get("Max")) is int
                                     and 0 < stock["Min"] <= stock["Max"]))):
                        if kind == "SystemDisk" and not (stock.get("Min", 0) <= self.cfg["systemDiskGiB"]
                                                          <= (stock.get("Max") or 2048)):
                            continue
                        result.add(name)
        return result

    def image(self):
        seen, valid, total = set(), [], None
        for page in range(1, 21):
            data = self._call("DescribeImages", PageNumber=page, PageSize=100, ImageOwnerAlias="system",
                              Architecture="x86_64", OSType="linux", InstanceType=self.cfg["instanceType"])
            items = data["Images"]["Image"]
            count = data["TotalCount"]
            require(type(count) is int and total in (None, count) and 0 <= count <= 2000
                    and data["RegionId"] == self.cfg["region"] and data["PageNumber"] == page
                    and isinstance(items, list) and len(items) == min(100, count - len(seen)),
                    "incomplete ECS image inventory")
            total = count
            for item in items:
                ident = item["ImageId"]
                require(isinstance(ident, str) and ident not in seen, "ambiguous ECS image inventory")
                seen.add(ident)
                if (matches(ident, PUBLIC_IMAGE) and item["ImageOwnerAlias"] == "system"
                        and item["Architecture"] == "x86_64" and item["OSType"] == "linux"
                        and item["Status"] == "Available" and item.get("IsSupportCloudinit") is not False):
                    valid.append(ident)
            if len(seen) == total:
                break
        require(valid, "no compatible public Ubuntu 26.04 x86_64 image")
        return max(valid)


def discover(profile, region, instance_type, disk_gib, instance_id=None, zone=None, run=None):
    cloud = _Inventory(profile, region, instance_type, disk_gib, run or ecs._cli)
    if zone is not None:
        require(matches(zone, ecs._FIELDS["zone"]) and zone.startswith(region + "-"), "invalid zone")
    try:
        account = cloud.account()
        existing = None
        if instance_id is not None:
            actual, existing = cloud.anchor(instance_id)
            require(matches(actual, ecs._FIELDS["zone"]) and actual.startswith(region + "-")
                    and zone in (None, actual), "existing ECS zone mismatch")
            zone = actual
        available = cloud.zones("InstanceType", instance_type, zone) & cloud.zones("SystemDisk", "cloud_essd", zone)
        require(available, "no available zone with requested ECS type and ESSD")
        zone = min(available)
        image = cloud.image()
        cloud.cfg.update(zone=zone, imageId=image)
        return dict(accountId=account, zone=zone, imageId=image, hourlyCents=cloud.quote(), existing=existing)
    except (KeyError, TypeError, AttributeError, ipaddress.AddressValueError):
        raise ValueError("incomplete Aliyun inventory response") from None
