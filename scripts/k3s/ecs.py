"""A private, one-worker ECS adapter. The caller owns approvals and the durable journal."""
import hashlib
import ipaddress
import json
import re
import subprocess
from decimal import Decimal, InvalidOperation, ROUND_CEILING

_FIELDS = {
    "profile": r"[A-Za-z0-9][A-Za-z0-9_.-]{0,63}",
    "region": r"[a-z0-9][a-z0-9-]{1,62}",
    "zone": r"[a-z0-9][a-z0-9-]{1,78}",
    "vSwitchId": r"vsw-[a-z0-9]{1,60}",
    "securityGroupId": r"sg-[a-z0-9]{1,60}",
    "imageId": r"m-[a-z0-9]{1,60}",
    "instanceType": r"ecs\.[a-z0-9][a-z0-9.-]{1,100}",
    "keyPairName": r"[A-Za-z][A-Za-z0-9_.-]{1,127}",
    "currency": r"CNY|USD",
}
_PRIVATE = tuple(ipaddress.ip_network(s) for s in ("10.0.0.0/8", "172.16.0.0/12", "192.168.0.0/16"))


def require(ok, message):
    if not ok:
        raise ValueError(message)


def matches(value, pattern):
    return isinstance(value, str) and re.fullmatch(pattern, value)


def _cli(argv):
    # Never forward provider diagnostics, credentials or response bodies to logs.
    try:
        proc = subprocess.run(argv, stdin=subprocess.DEVNULL, stdout=subprocess.PIPE,
                              stderr=subprocess.DEVNULL, timeout=60, check=True)
        return json.loads(proc.stdout, parse_float=Decimal)
    except (OSError, subprocess.SubprocessError, ValueError):
        raise ValueError("ECS " + argv[2] + " failed or uncertain; reconcile with the same operation") from None


def _rows(result, plural, singular):
    group = result.get(plural)
    rows = group.get(singular) if isinstance(group, dict) else None
    require(isinstance(rows, list) and all(isinstance(row, dict) for row in rows)
            and type(result.get("TotalCount")) is int and result["TotalCount"] == len(rows)
            and len(rows) <= 1 and not result.get("NextToken"),
            "incomplete or ambiguous ECS " + plural)
    return rows


def _instance_id(value):
    require(matches(value, r"i-[a-z0-9]{1,62}"), "invalid ECS instance ID")
    return value


class ECS:
    image_pattern = _FIELDS["imageId"]
    cluster_tag = "sbi-cluster"
    protected = False

    def __init__(self, config, cluster, run=None):
        require(isinstance(config, dict) and set(config) == set(_FIELDS) | {"maxHourlyCents", "systemDiskGiB"},
                "unexpected ECS configuration fields")
        for key, pattern in _FIELDS.items():
            require(matches(config[key], self.image_pattern if key == "imageId" else pattern), "invalid ECS " + key)
        require(config["zone"].startswith(config["region"] + "-"), "unexpected ECS zone")
        require(type(config["maxHourlyCents"]) is int and 0 < config["maxHourlyCents"] <= 10**9,
                "invalid ECS hourly limit")
        require(type(config["systemDiskGiB"]) is int and 20 <= config["systemDiskGiB"] <= 2048,
                "invalid ECS system disk size")
        require(matches(cluster, r"[a-zA-Z0-9][a-zA-Z0-9-]{0,63}"), "invalid cluster UID")
        self.cfg = dict(config)
        self.cluster = cluster
        self.run = run or _cli

    def _call(self, action, **params):
        region = self.cfg["region"]
        argv = ["aliyun", "ecs", action, "--profile", self.cfg["profile"], "--region", region]
        if action not in ("StopInstance", "DeleteInstance"):
            params["RegionId"] = region
        for key, value in params.items():
            argv.extend(["--" + key, str(value)])
        result = self.run(argv)
        require(isinstance(result, dict) and result.get("RequestId") and not result.get("Code"),
                "unconfirmed ECS " + action + " response")
        return result

    def _spec(self):
        c = self.cfg
        return {"ZoneId": c["zone"], "Amount": 1, "ImageId": c["imageId"],
                "InstanceType": c["instanceType"], "SpotStrategy": "NoSpot",
                "SystemDisk.Category": "cloud_essd", "SystemDisk.PerformanceLevel": "PL1",
                "SystemDisk.Size": c["systemDiskGiB"], "InternetChargeType": "PayByTraffic",
                "InternetMaxBandwidthOut": 0}

    def quote(self):
        info = self._call("DescribePrice", ResourceType="instance", PriceUnit="Hour",
                          Period=1, InstanceNetworkType="vpc", **self._spec())
        try:
            price = info["PriceInfo"]["Price"]
            prices = [Decimal(str(price[k])) for k in ("OriginalPrice", "TradePrice")]
            require(price["Currency"] == self.cfg["currency"] and
                    all(d.is_finite() and 0 <= d <= 10**7 for d in prices),
                    "unexpected ECS currency or price")
            cents = int((max(prices) * 100).to_integral_value(rounding=ROUND_CEILING))
        except (TypeError, KeyError, InvalidOperation):
            raise ValueError("invalid ECS hourly quote") from None
        require(0 < cents <= self.cfg["maxHourlyCents"], "ECS price exceeds limit or is unavailable")
        return cents

    def _tags(self, operation, hostname):
        require(matches(operation, r"[a-f0-9]{32}") and matches(hostname, r"sbi-[a-f0-9]{16}"),
                "invalid worker operation or name")
        return {"sbi-managed-by": "k3s-compute-v1", "sbi-cluster": self.cluster, "sbi-operation": operation}

    def _lookup(self, operation, hostname, instance_id=None):
        self._tags(operation, hostname)
        params = ({"InstanceName": hostname} if instance_id is None
                  else {"InstanceIds": json.dumps([_instance_id(instance_id)])})
        found = _rows(self._call("DescribeInstances", **params), "Instances", "Instance")
        if not found:
            return None
        return self._worker(found[0], operation, hostname, instance_id)

    def inventory(self):
        """Detect unjournaled workers before growth. Never adopt or release from this list."""
        query = {"Tag.1.Key": self.cluster_tag, "Tag.1.Value": self.cluster, "MaxResults": 100}
        results, seen, tokens = [], set(), set()
        while True:
            page = self._call("DescribeInstances", **query)
            try:
                rows = page["Instances"]["Instance"]
                require(isinstance(rows, list) and len(rows) <= 100, "incomplete ECS inventory")
                for row in rows:
                    operation, = [tag["TagValue"] for tag in row["Tags"]["Tag"]
                                  if tag["TagKey"] == "sbi-operation"]
                    worker = self._worker(row, operation, row["HostName"])
                    keys = {operation, worker["id"], row["HostName"]}
                    require(not seen.intersection(keys), "duplicate ECS worker identity")
                    seen.update(keys)
                    results.append(dict(worker, operation=operation, hostname=row["HostName"]))
            except (KeyError, TypeError):
                raise ValueError("unverified ECS inventory") from None
            token = page.get("NextToken")
            if not token:
                total = page.get("TotalCount", 0)
                require(type(total) is int and total in (0, len(results)), "incomplete ECS inventory")
                return results
            require(matches(token, r"[A-Za-z0-9+/=_:.~-]{1,4096}") and token not in tokens
                    and rows and len(tokens) < 100, "ambiguous ECS pagination")
            tokens.add(token)
            query["NextToken"] = token

    def _name_matches(self, row, hostname):
        return row["HostName"] == row["InstanceName"] == hostname

    def _worker(self, row, operation, hostname, instance_id=None):
        tags = self._tags(operation, hostname)
        c = self.cfg
        try:
            ident = _instance_id(row["InstanceId"])
            actual = row["Tags"]["Tag"]
            labels = {i["TagKey"]: i["TagValue"] for i in actual}
            require(len(labels) == len(actual) and tags.items() <= labels.items()
                    and (instance_id is None or instance_id == ident)
                    and self._name_matches(row, hostname)
                    and row["RegionId"] == c["region"] and row["ZoneId"] == c["zone"]
                    and row["InstanceChargeType"] == "PostPaid" and row["SpotStrategy"] == "NoSpot"
                    and row["InstanceType"] == c["instanceType"] and row["ImageId"] == c["imageId"]
                    and row["KeyPairName"] == c["keyPairName"] and row["DeletionProtection"] is self.protected,
                    "ECS worker ownership or specification mismatch")
            vpc = row["VpcAttributes"]
            require(vpc["VSwitchId"] == c["vSwitchId"]
                    and row["SecurityGroupIds"]["SecurityGroupId"] == [c["securityGroupId"]]
                    and row["InternetMaxBandwidthOut"] == 0 and not row["PublicIpAddress"]["IpAddress"]
                    and not row.get("EipAddress", {}).get("IpAddress"), "unexpected ECS network")
            status = row["Status"]
            require(status in ("Pending", "Starting", "Running", "Stopping", "Stopped"),
                    "unexpected ECS status")
            ips = vpc["PrivateIpAddress"]["IpAddress"]
            require(isinstance(ips, list) and len(ips) <= 1 and (ips or status in ("Pending", "Starting")),
                    "expected a single ECS private address")
            if ips:
                require(isinstance(ips[0], str) and any(ipaddress.IPv4Address(ips[0]) in net for net in _PRIVATE),
                        "expected RFC1918 address")
            return {"id": ident, "ip": ips[0] if ips else "", "status": status}
        except (TypeError, KeyError, AttributeError, ipaddress.AddressValueError):
            raise ValueError("incomplete ECS identity") from None

    def inspect(self, operation, hostname, instance_id):
        return self._lookup(operation, hostname, _instance_id(instance_id))

    def verify_image(self):
        c = self.cfg
        images = _rows(self._call("DescribeImages", ImageId=c["imageId"]), "Images", "Image")
        try:
            image = images[0]
            mapping, = image["DiskDeviceMappings"]["DiskDeviceMapping"]
            require(image["ImageId"] == c["imageId"] and image["ImageOwnerAlias"] == "self"
                    and image["Status"] == "Available" and image["OSType"] == "linux"
                    and mapping["Type"] == "system" and 0 < int(mapping["Size"]) <= c["systemDiskGiB"],
                    "expected an available private Linux system-only image")
        except (TypeError, IndexError, KeyError, ValueError):
            raise ValueError("unverified ECS system-only image") from None

    def ensure(self, operation, hostname):
        # Read before retry so a lost create acknowledgement cannot cause adoption by name alone.
        existing = self._lookup(operation, hostname)
        if existing:
            return existing
        c = self.cfg
        self.verify_image()
        self.quote()
        tags = {}
        for index, (key, value) in enumerate(self._tags(operation, hostname).items(), 1):
            tags[f"Tag.{index}.Key"] = key
            tags[f"Tag.{index}.Value"] = value
        token = hashlib.sha256(f"{self.cluster}/{operation}".encode()).hexdigest()
        response = self._call("RunInstances", ClientToken=token, HostName=hostname, InstanceName=hostname,
                              InstanceChargeType="PostPaid", VSwitchId=c["vSwitchId"],
                              SecurityGroupId=c["securityGroupId"], KeyPairName=c["keyPairName"],
                              HttpTokens="required", **({"DeletionProtection":"true"} if self.protected else {}), **tags, **self._spec())
        try:
            ident, = response["InstanceIdSets"]["InstanceIdSet"]
        except (KeyError, TypeError, ValueError):
            raise ValueError("unconfirmed ECS creation; keep the same operation") from None
        return {"id": _instance_id(ident), "ip": "", "status": "Pending"}

    def release(self, operation, hostname, instance_id, expected_ip=None):
        """Only after durable drain. Poll again until disappearance is observed."""
        row = self.inspect(operation, hostname, instance_id)
        if not row:
            return True
        require(expected_ip is None or row["ip"] == expected_ip, "ECS worker address changed")
        if row["status"] not in ("Running", "Stopped"):
            return False
        self.verify_disks(instance_id)
        if row["status"] == "Running":
            self._call("StopInstance", InstanceId=instance_id, ForceStop="false", StoppedMode="KeepCharging")
        else:
            self._call("DeleteInstance", InstanceId=instance_id, Force="false")
        return False

    def verify_disks(self, instance_id):
        # Ask for both lifecycles explicitly. Omitting DeleteWithInstance can
        # hide system or data disks on endpoints applying the default filter.
        def attached(delete):
            return _rows(self._call("DescribeDisks", InstanceId=instance_id, DiskType="all",
                                    DeleteWithInstance=delete), "Disks", "Disk")
        disks = attached("true")
        require(not attached("false") and disks and disks[0].get("Type") == "system" and disks[0].get("InstanceId") == instance_id
                and disks[0].get("DeleteWithInstance") is True and disks[0].get("Category") == "cloud_essd"
                and disks[0].get("Size") == self.cfg["systemDiskGiB"], "ECS disk ownership changed")
