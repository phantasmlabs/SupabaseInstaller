"""Dedicated Aliyun ESS compute group. No direct ECS creation, stop or deletion."""
import argparse
from concurrent.futures import ThreadPoolExecutor
import base64
import hashlib
import json
import re
import sys
import subprocess
from pathlib import Path

if __name__ == "__main__":
    sys.path.insert(0, str(Path(__file__).resolve().parent))

import ecs
from scaling_group import ScalingGroup
from ecs import require, matches


PUBLIC_IMAGE = r"ubuntu_26_04_x64_20G_alibase_[0-9]{8}\.vhd"


def _exact(row, key, expected):
    """Allow a singleton list from ESS 2022, but never accept a second alternative."""
    fields = [row[k] for k in (key, key + "s") if k in row]
    return bool(fields) and all(v == expected or v == [expected] for v in fields)


def _pl1(c):
    # CreateScalingConfiguration defaults ordinary ESSD to PL1 when omitted.
    return (c.get("SystemDiskCategory") == "cloud_essd"
            and c.get("SystemDiskCategories", ["cloud_essd"]) == ["cloud_essd"]
            and c.get("SystemDiskPerformanceLevel", "PL1") == "PL1"
            and not c.get("SystemDiskProvisionedIops") and not c.get("SystemDiskBurstingEnabled"))


def _plus_one(rule, group):
    return (rule.get("ScalingGroupId") == group and rule.get("ScalingRuleType") == "SimpleScalingRule"
            and type(rule.get("AdjustmentValue")) is int and rule["AdjustmentValue"] == 1
            and rule.get("AdjustmentType") == "QuantityChangeInCapacity")


def _group_issues(g):
    issues = []
    if g.get("LifecycleState") != "Active":
        issues.append("group inactive; keep disabled until review")
    if not _exact(g, "HealthCheckType", "NONE"):
        issues.append("disable ESS automatic health replacement")
    if g.get("EnableDesiredCapacity") is not False:
        issues.append("disable desired capacity")
    if g.get("ScalingPolicy") != "release":
        issues.append("set ScalingPolicy=release")
    if g.get("MinSize") != 0:
        issues.append("set MinSize=0")
    if any(g.get(k) for k in ("LaunchTemplateId", "WarmPoolCapacity", "MaxInstanceLifetime", "AutoRebalance")):
        issues.append("remove launch template, warm pool, lifetime or auto-rebalance")
    return issues


class Inventory:
    _actions = frozenset({"DescribeScalingGroups", "DescribeScalingRules", "DescribeScalingConfigurations",
                          "DescribeScalingInstances", "DescribeScalingActivities"})

    def __init__(self, profile, region, group, cluster, run=None):
        require(matches(profile, ecs._FIELDS["profile"]) and matches(region, ecs._FIELDS["region"])
                and matches(group, r"asg-[a-z0-9]+") and matches(cluster, r"[A-Za-z0-9-]{1,64}"),
                "invalid ESS inventory arguments")
        self.cfg = dict(profile=profile, region=region)
        self.group = group
        self.cluster = cluster
        self.run = run or ecs._cli

    def api(self, action, **params):
        require(action in self._actions, "unsupported ESS action")
        region = self.cfg["region"]
        argv = ["aliyun", "ess", action, "--profile", self.cfg["profile"], "--region", region,
                "--force", "--version", "2022-02-22", "--RegionId", region]
        for k, v in params.items():
            argv.extend(["--" + k, str(v)])
        result = self.run(argv)
        require(isinstance(result, dict) and result.get("RequestId") and not result.get("Code"),
                "unconfirmed ESS " + action)
        return result

    def rows(self, kind, **params):
        # DescribeScalingGroups rejects PageSize=100. Never accept a truncated
        # inventory or a moving total when checking a paid operation.
        rows, total = [], None
        for number in range(1, 11):
            page = self.api("Describe" + kind, PageNumber=number, PageSize=10, **params)
            chunk = page.get(kind, [])
            count = page.get("TotalCount")
            require(type(count) is int and 0 <= count <= 100 and total in (None, count)
                    and page.get("PageNumber", number) == number and isinstance(chunk, list)
                    and len(chunk) == min(10, count - len(rows))
                    and all(isinstance(r, dict) for r in chunk), "incomplete ESS " + kind)
            total = count
            rows.extend(chunk)
            if len(rows) == total:
                return rows
        raise ValueError("incomplete ESS " + kind)

    def group_row(self):
        rows = self.rows("ScalingGroups", **{"ScalingGroupIds.1": self.group})
        require(len(rows) == 1 and rows[0].get("ScalingGroupId") == self.group,
                "expected one visible ESS group; verify region, group ID and RAM scope")
        return rows[0]

    def tags(self):
        return {"sbi-managed-by": "k3s-ess-v1", "sbi-cluster": self.cluster}

    def owns_tags(self, entries):
        if not isinstance(entries, list) or not all(isinstance(t, dict) and isinstance(t.get("Key"), str)
                and isinstance(t.get("Value"), str) for t in entries):
            return False
        tags = {t["Key"]: t["Value"] for t in entries}
        return len(tags) == len(entries) and self.tags().items() <= tags.items()

    def diagnose(self, max_workers=2):
        """Read the empty group's prerequisites even before an image or a rule exists."""
        group = self.group_row()
        issues = _group_issues(group)
        args = dict(ScalingGroupId=self.group)
        rules = self.rows("ScalingRules", **args)
        configs = self.rows("ScalingConfigurations", **args)
        members = self.rows("ScalingInstances", **args)
        if group.get("TotalCapacity") != 0 or members:
            issues.append("group is not empty; reconcile membership first")
        require(type(max_workers) is int and 1 <= max_workers <= 99, "invalid worker limit")
        if group.get("MaxSize") != max_workers:
            issues.append(f"expected MaxSize={max_workers} for the initial lab")
        valid_rule = (len(rules) == 1 and _plus_one(rules[0], self.group)
                      and matches(rules[0].get("ScalingRuleAri"), "ari:acs:ess:" + re.escape(self.cfg["region"]) +
                                  r":[0-9]+:scalingrule/asr-[a-z0-9]+"))
        if not valid_rule:
            issues.append("expected one SimpleScalingRule QuantityChangeInCapacity +1")
        active = [c for c in configs if c.get("ScalingGroupId") == self.group and
                  c.get("ScalingConfigurationId") == group.get("ActiveScalingConfigurationId") and
                  c.get("LifecycleState") == "Active"]
        if len(active) != 1 or not group.get("ActiveScalingConfigurationId"):
            issues.append("select one active worker configuration")
        else:
            c = active[0]
            if c.get("RamRoleName"):
                issues.append("remove worker RAM role")
            if c.get("InternetMaxBandwidthOut") != 0:
                issues.append("set InternetMaxBandwidthOut=0")
            if not c.get("KeyPairName"):
                issues.append("set worker key pair")
            if not matches(c.get("ImageId"), ecs._FIELDS["imageId"]):
                issues.append("public image requires verified SSH staging" if matches(c.get("ImageId"), PUBLIC_IMAGE)
                              else "select a private worker image")
            if not _pl1(c):
                issues.append("select ordinary cloud_essd PL1 without AutoPL or provisioned IOPS")
            if not self.owns_tags(c.get("Tags")):
                issues.append("set both worker ownership tags")
        result = dict(readOnly=True, group=self.group, state=group.get("LifecycleState"),
                      members=len(members), rules=len(rules), issues=issues)
        if valid_rule:
            result["ruleAri"] = rules[0]["ScalingRuleAri"]
        if not rules and not members and group.get("TotalCapacity") == 0:
            result["suggestedRule"] = dict(RegionId=self.cfg["region"], ScalingGroupId=self.group,
                                           ScalingRuleName="sbi-workers-plus-one", ScalingRuleType="SimpleScalingRule",
                                           AdjustmentType="QuantityChangeInCapacity", AdjustmentValue=1)
        return result


class IdentityPending(ValueError):
    """The short-lived worker responder is not reachable yet."""


class ESS(ecs.ECS, Inventory, ScalingGroup):
    image_pattern = ecs._FIELDS["imageId"] + "|" + PUBLIC_IMAGE
    _actions = Inventory._actions | {"ExecuteScalingRule", "RemoveInstances"}

    def __init__(self, spec, cluster, group, run=None):
        super().__init__(spec, cluster, run)
        require(isinstance(group, dict) and set(group) == {"groupId", "configurationId", "ruleAri"}
                and matches(group["groupId"], r"asg-[a-z0-9]+")
                and matches(group["configurationId"], r"asc-[a-z0-9]+")
                and matches(group["ruleAri"], "ari:acs:ess:" + re.escape(spec["region"]) +
                            r":[0-9]+:scalingrule/asr-[a-z0-9]+"), "invalid ESS configuration")
        self.stage_public = bool(matches(spec["imageId"], PUBLIC_IMAGE))
        self.group = group["groupId"]
        self.config = group["configurationId"]
        self.rule = group["ruleAri"]
        self.identity_anchor = None
        self._verified_keys = {}

    def _call(self, action, **params):
        require(action in ("DescribeInstances", "DescribePrice", "DescribeImages", "DescribeDisks"),
                "direct ECS mutation disabled for ESS")
        return super()._call(action, **params)

    @staticmethod
    def node_name(ident):
        return "sbi-" + hashlib.sha256(ecs._instance_id(ident).encode()).hexdigest()[:16]

    def _name_matches(self, row, hostname):
        # The private image sets this OS hostname before SSH is enabled.
        # ESS generates the ECS display name independently.
        return hostname == self.node_name(row["InstanceId"])

    def verify_image(self):
        if not self.stage_public:
            return super().verify_image()
        image_id = self.cfg["imageId"]
        rows = ecs._rows(self._call("DescribeImages", ImageId=image_id), "Images", "Image")
        expected = dict(ImageId=image_id, ImageOwnerAlias="system", Architecture="x86_64",
                        OSType="linux", Status="Available")
        require(len(rows) == 1 and expected.items() <= rows[0].items()
                and rows[0].get("DiskDeviceMappings") == {"DiskDeviceMapping": []},
                "unverified ESS Ubuntu system image")

    def has_pin(self, worker):
        return (worker["id"], worker["ip"]) in self._verified_keys

    def worker_key(self, ident, ip):
        if not self.identity_anchor:
            return self.console_key(ident)
        import ess_identity
        # The responder is transient. Reuse the same pin for observation only.
        pair = (ecs._instance_id(ident), ip)
        if pair not in self._verified_keys:
            try:
                self._verified_keys[pair] = ess_identity.fetch(
                    ident, ip, self.cfg["region"], self.rule.split(":")[4])
            except ConnectionError as exc:
                raise IdentityPending("waiting for worker identity") from exc
            except (OSError, subprocess.SubprocessError) as exc:
                raise ValueError("worker identity verification unavailable") from exc
        return self._verified_keys[pair]

    def console_key(self, ident):
        """Use only the host key block for the specific, already verified ESS member."""
        require(self.stage_public and ecs._instance_id(ident), "expected public worker")
        result = super()._call("GetInstanceConsoleOutput", InstanceId=ident, RemoveSymbols="true")
        # The two response variants can become available at different times.
        # Only retry an empty response for this exact member, never a bad key.
        if result.get("InstanceId") == ident and result.get("ConsoleOutput") in (None, ""):
            result = super()._call("GetInstanceConsoleOutput", InstanceId=ident)
        value = result.get("ConsoleOutput")
        require(result.get("InstanceId") == ident and isinstance(value, str)
                and 0 < len(value) <= 4_000_000, "missing worker boot console")
        log = base64.b64decode(value, validate=True).decode("utf8", "replace")
        start, end = "-----BEGIN SSH HOST KEY KEYS-----", "-----END SSH HOST KEY KEYS-----"
        require(log.count(start) == log.count(end) == 1 and log.index(start) < log.index(end),
                "missing or ambiguous cloud-init host keys")
        block = log.split(start)[1].split(end)[0]
        keys = re.findall(r"(?m)^(?:\[[^\]\r\n]+\] *)?(?:cloud-init\[\d+\]: *)?ssh-ed25519 ([A-Za-z0-9+/]{68})(?=\s|$)", block)
        require(len(keys) == 1 and base64.b64decode(keys[0], validate=True).startswith(
            b"\x00\x00\x00\x0bssh-ed25519\x00\x00\x00 "), "unverified cloud-init Ed25519 host key")
        return "ssh-ed25519 " + keys[0]

    def check_group(self):
        g = self.group_row()
        issues = _group_issues(g)
        require(not issues, "unsafe ESS group: " + "; ".join(issues))
        require(g.get("ActiveScalingConfigurationId") == self.config
                and _exact(g, "VSwitchId", self.cfg["vSwitchId"]), "unexpected ESS configuration or switch")
        return g

    def preflight(self):
        # Independent reads only. Never reuse a quote across the reservation boundary.
        with ThreadPoolExecutor(max_workers=4) as reads:
            rules = reads.submit(self.rows, "ScalingRules", ScalingGroupId=self.group)
            config = reads.submit(self.rows, "ScalingConfigurations", ScalingGroupId=self.group,
                                  **{"ScalingConfigurationIds.1": self.config})
            image = reads.submit(self.verify_image)
            price = reads.submit(super().quote)
            group = self.check_group()
            require(group["TotalCapacity"] < group["MaxSize"], "ESS group full")
            rules = rules.result()
            cfg, = config.result()
            image.result()
            cents = price.result()
        require(len(rules) == 1 and rules[0].get("ScalingRuleAri") == self.rule
                and _plus_one(rules[0], self.group), "expected one dedicated ESS +1 rule with configured ARI")
        c = self.cfg
        expected = dict(ScalingGroupId=self.group, ScalingConfigurationId=self.config,
                        LifecycleState="Active", ImageId=c["imageId"],
                        KeyPairName=c["keyPairName"],
                        InternetMaxBandwidthOut=0, SpotStrategy="NoSpot", SystemDiskCategory="cloud_essd",
                        SystemDiskSize=c["systemDiskGiB"])
        require(_pl1(cfg) and expected.items() <= cfg.items() and not any(cfg.get(k) for k in
                ("DataDisks", "RamRoleName", "CustomPriorities", "InstancePatternInfos", "ImageFamily"))
                and _exact(cfg, "InstanceType", c["instanceType"])
                and _exact(cfg, "SecurityGroupId", c["securityGroupId"]),
                "ESS launch configuration drift")
        require(self.owns_tags(cfg.get("Tags")), "wrong ESS cluster tags")
        if self.stage_public:
            import ess_identity
            required = ess_identity.userdata(self.identity_anchor) if self.identity_anchor else ""
            require((cfg.get("UserData") or "") in (required, base64.b64decode(required).decode())
                    and not cfg.get("PasswordInherit"),
                    "unexpected ESS boot script or inherited password")
        return cents

    def quote(self):
        return self.preflight()

    def _tags(self, operation, hostname):
        super()._tags(operation, hostname)
        return self.tags()

    def token(self, op, action):
        return hashlib.sha256(f"{self.cluster}/{self.group}/{op}/{action}".encode()).hexdigest()

    def submit(self, operation):
        self.preflight()
        answer = self.api("ExecuteScalingRule", ScalingRuleAri=self.rule,
                          ClientToken=self.token(operation, "up"))
        activity = answer.get("ScalingActivityId")
        require(matches(activity, r"asa-[a-z0-9]+"), "unconfirmed ESS activity")
        return activity

    def members(self):
        rows = self.rows("ScalingInstances", ScalingGroupId=self.group)
        members = {}
        for row in rows:
            ident = ecs._instance_id(row["InstanceId"])
            require(ident not in members and row["ScalingGroupId"] == self.group
                    and row["CreationType"] == "AutoCreated" and row["ScalingConfigurationId"] == self.config,
                    "unexpected ESS membership")
            members[ident] = row
        return members

    def resolve(self, activity):
        rows = self.rows("ScalingActivities", **{"ScalingActivityIds.1": activity})
        if not rows:
            return None
        row, = rows
        require(row["ScalingActivityId"] == activity and row["ScalingGroupId"] == self.group,
                "wrong ESS activity")
        if row["StatusCode"] in ("InProgress", "Pending", "Waiting"):
            return None
        require(row["StatusCode"] == "Successful" and row["ScalingInstanceNumber"] == 1,
                "ESS creation failed or partial")
        found = [i for i, m in self.members().items() if m["ScalingActivityId"] == activity]
        require(len(found) <= 1, "ambiguous ESS activity")
        return found[0] if found else None

    def check_inventory(self, workers):
        members = self.members()
        require(set(members) == {w["id"] for w in workers}, "ESS inventory drift")
        for w in workers:
            info = self.inspect_worker(w, members)
            require(info and info["status"] == "Running" and info["ip"] == w["ip"], "ESS worker drift")

    def inspect_worker(self, worker, members=None):
        ident = ecs._instance_id(worker["id"])
        member = (self.members() if members is None else members).get(ident)
        rows = ecs._rows(self._call("DescribeInstances", InstanceIds=json.dumps([ident])), "Instances", "Instance")
        if member is None and not rows:
            return None
        # ESS membership may disappear before ECS, or refer to the removal
        # activity during teardown. Only wait after a confirmed removal ID.
        if worker.get("removal") and (member is None or member.get("ScalingActivityId") == worker["removal"]):
            return dict(status="Pending", id=ident, ip="")
        require(member and member["ScalingActivityId"] == worker["activity"], "ESS activity changed")
        if not rows:
            return dict(status="Pending", id=ident, ip="")
        info = self._worker(rows[0], worker["operation"], worker["name"], ident)
        if member["LifecycleState"] != "InService" or member["HealthStatus"] != "Healthy":
            info["status"] = "Pending"
        return info

    def remove_worker(self, worker):
        if worker.get("removal"):
            rows = self.rows("ScalingActivities", **{"ScalingActivityIds.1": worker["removal"]})
            if rows:
                activity, = rows
                require(activity["ScalingGroupId"] == self.group and
                        activity["ScalingActivityId"] == worker["removal"] and
                        activity["StatusCode"] in ("Pending", "Waiting", "InProgress", "Successful"),
                        "ESS removal failed; reconcile manually")
            return self.inspect_worker(worker) is None
        self.check_group()
        info = self.inspect_worker(worker)
        if info is None:
            return True
        require(info["ip"] == worker["ip"], "ESS address changed")
        if info["status"] != "Running":
            return False
        self.verify_disks(worker["id"])
        result = self.api("RemoveInstances", ScalingGroupId=self.group, RemovePolicy="release",
                          IgnoreInvalidInstance="false", ClientToken=self.token(worker["operation"], "down"),
                          **{"InstanceIds.1": worker["id"]})
        require(matches(result.get("ScalingActivityId"), r"asa-[a-z0-9]+"), "unconfirmed ESS removal")
        worker["removal"] = result["ScalingActivityId"]
        return False


if __name__ == "__main__":
    parser = argparse.ArgumentParser(description="Read-only initial ESS inventory", allow_abbrev=False)
    for option in ("profile", "region", "group-id", "cluster-uid"):
        parser.add_argument("--" + option, required=True)
    parser.add_argument("--max-workers", type=int, default=2)
    args = parser.parse_args()
    try:
        report = Inventory(args.profile, args.region, args.group_id, args.cluster_uid).diagnose(args.max_workers)
    except (OSError, ValueError, KeyError, TypeError) as exc:
        parser.error(str(exc))
    print(json.dumps(report))
    sys.exit(1 if report["issues"] else 0)
