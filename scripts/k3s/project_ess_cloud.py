"""Project-scoped ESS configuration operations. No worker lifecycle permissions."""
from concurrent.futures import ThreadPoolExecutor
from decimal import Decimal
import hashlib
import json
import subprocess
import time

import ecs
import ess
import ess_identity
from ecs import require

# Gated by live quotes for the anchor's zone. No arbitrary cloud fields from HTTP.
CANDIDATES = ("ecs.u1-c1m2.large", "ecs.u1-c1m4.large", "ecs.u1-c1m2.xlarge",
              "ecs.c7.large", "ecs.g7.large", "ecs.g7.xlarge")


def _runner(seconds):
    deadline = time.monotonic() + seconds

    def run(argv):
        timeout = min(8, deadline - time.monotonic())
        require(timeout > 0, "ESS configuration timeout")
        try:
            raw = subprocess.run(argv, stdin=subprocess.DEVNULL, stdout=subprocess.PIPE,
                                 stderr=subprocess.DEVNULL, timeout=timeout, check=True)
            return json.loads(raw.stdout, parse_float=Decimal)
        except (ValueError, OSError, subprocess.SubprocessError):
            raise ValueError("ESS preflight or configuration request failed: " + argv[2]) from None
    return run


class _Setup(ess.Inventory):
    _actions = ess.Inventory._actions | {
        "CreateScalingGroup", "CreateScalingConfiguration", "CreateScalingRule",
        "EnableScalingGroup", "ModifyScalingConfiguration", "DeleteScalingGroup",
    }

    def __init__(self, cfg, run):
        self.cfg, self.cluster, self.run = cfg["ecs"], cfg["cluster"], run
        self.group = cfg["ess"].get("groupId")
        self.maximum = cfg["maxNodes"] - cfg["minNodes"]
        require(1 <= self.maximum <= 99, "invalid worker ceiling")
        self.name = "sbi-workers-" + _digest([self.cluster, self.cfg["vSwitchId"]])[:20]

    def empty(self, new=False):
        row = self.group_row()
        require(row.get("TotalCapacity") == 0 and row.get("MinSize") == 0
                and row.get("MaxSize") == self.maximum and row.get("EnableDesiredCapacity") is False
                and ess._exact(row, "VSwitchId", self.cfg["vSwitchId"])
                and not self.rows("ScalingInstances", ScalingGroupId=self.group), "unsafe or occupied ESS group")
        if new:
            require(row.get("ScalingGroupName") == self.name, "unexpected ESS ownership")
        return row

    def change(self, binding, kind, expected):
        configs = self.rows("ScalingConfigurations", ScalingGroupId=self.group,
                            **{"ScalingConfigurationIds.1":binding["configurationId"]})
        require(len(configs)==1 and configs[0].get("ScalingGroupId")==self.group and
                configs[0].get("ScalingConfigurationId")==binding["configurationId"] and
                self.owns_tags(configs[0].get("Tags")), "configuration ownership changed")
        if ess._exact(configs[0], "InstanceType", kind):
            return
        require(ess._exact(configs[0], "InstanceType", expected), "configuration changed concurrently")
        group = self.empty()
        require(not ess._group_issues(group) and group.get("ActiveScalingConfigurationId") == binding["configurationId"],
                "active configuration changed")
        self.api("ModifyScalingConfiguration", ScalingConfigurationId=binding["configurationId"],
                 **{"InstanceTypes.1":kind})

    def create(self, cfg, spec):
        response = self.api("CreateScalingGroup", ScalingGroupName=self.name, MinSize=0,
                            MaxSize=self.maximum, HealthCheckType="NONE", ScalingPolicy="release",
                            VSwitchId=spec["vSwitchId"])
        group = response.get("ScalingGroupId")
        require(ecs.matches(group, "asg-[a-z0-9]+"), "unconfirmed ESS group")
        self.group = group
        self.empty(new=True)
        launch = dict(ScalingGroupId=group, ScalingConfigurationName=self.name, ImageId=spec["imageId"],
                      KeyPairName=spec["keyPairName"], SecurityGroupId=spec["securityGroupId"],
                      InstanceType=spec["instanceType"], SpotStrategy="NoSpot", InternetMaxBandwidthOut=0,
                      Tags=json.dumps(self.tags(), separators=(",", ":")),
                      **{"SystemDisk.Category":"cloud_essd", "SystemDisk.PerformanceLevel":"PL1",
                         "SystemDisk.Size":spec["systemDiskGiB"]})
        if ecs.matches(spec["imageId"], ess.PUBLIC_IMAGE):
            launch["UserData"] = ess_identity.userdata(cfg["anchor"]["ip"])
        config = self.api("CreateScalingConfiguration", **launch)["ScalingConfigurationId"]
        require(ecs.matches(config, "asc-[a-z0-9]+"), "unconfirmed ESS configuration")
        row = self.empty(new=True)
        require(row["LifecycleState"] == "Inactive" and not ess._group_issues(dict(row, LifecycleState="Active"))
                and not self.rows("ScalingRules", ScalingGroupId=group), "unsafe group activation")
        # No desired capacity, attached machines, scheduled tasks or launch rules on enable.
        self.api("EnableScalingGroup", ScalingGroupId=group, ScalingConfigurationId=config)
        self.empty(new=True)
        rule = self.api("CreateScalingRule", ScalingGroupId=group, ScalingRuleName=self.name+"-add",
                        ScalingRuleType="SimpleScalingRule", AdjustmentType="QuantityChangeInCapacity",
                        AdjustmentValue=1)
        return dict(groupId=group, configurationId=config, ruleAri=rule["ScalingRuleAri"])


def _digest(data):
    return hashlib.sha256(json.dumps(data, sort_keys=True).encode()).hexdigest()


class WorkerQuote(ecs.ECS):
    image_pattern = ess.ESS.image_pattern


def _spec(cfg, label, run):
    spec = cfg["ecs"]
    if label == "default":
        return dict(spec)
    require(label in CANDIDATES and label != spec["instanceType"], "unknown worker profile")
    quote = WorkerQuote(dict(spec, instanceType=label, maxHourlyCents=10**9), cfg["cluster"], run)
    return dict(spec, instanceType=label, maxHourlyCents=quote.quote())


def templates(cfg, run=None):
    run = run or _runner(8)

    def quote(label):
        try:
            spec = _spec(cfg, label, run)
        except ValueError:
            return None
        return dict(label=label, instanceType=spec["instanceType"], hourlyCents=spec["maxHourlyCents"])
    with ThreadPoolExecutor(max_workers=len(CANDIDATES)+1) as executor:
        return list(filter(None, executor.map(quote, ("default", *CANDIDATES))))


def _verify(cfg, run):
    cloud = ess.ESS(cfg["ecs"], cfg["cluster"], cfg["ess"], run)
    if cloud.stage_public:
        cloud.identity_anchor = cfg["anchor"]["ip"]
    cloud.check_inventory([])
    require(cloud.preflight() <= cfg["ecs"]["maxHourlyCents"], "worker price changed")
    _Setup(cfg, run).empty()


def preview(cfg, label, run=None):
    run = run or _runner(25)
    spec = _spec(cfg, label, run)
    request = _Setup(cfg, run)
    if cfg["ess"]:
        _verify(cfg, run)
    else:
        # Unbound must be an explicit empty dict. Never adopt a same-name group.
        require(cfg["ess"] == {} and not request.rows("ScalingGroups", **{"ScalingGroupNames.1":request.name}),
                "resolve existing project group before provisioning")
        require(ecs.matches(spec["imageId"], ess.PUBLIC_IMAGE), "expected signed Ubuntu worker")
        ess_identity.userdata(cfg["anchor"]["ip"])
        probe = WorkerQuote(spec, cfg["cluster"], run)
        probe.stage_public = True
        ess.ESS.verify_image(probe)
        probe.quote()
    return dict(ecs=spec, ess=dict(cfg["ess"]), proof=_digest([cfg["cluster"], cfg["anchor"], cfg["ecs"],
                request.maximum, cfg["ess"], spec]))


def deploy(cfg, plan, commit, run=None):
    """Commit the effective binding under the caller's ledger lock, or compensate."""
    live = run or _runner(48)
    label = plan["ecs"]["instanceType"]
    if label == cfg["ecs"]["instanceType"]:
        label = "default"
    require(preview(cfg, label, live) == plan, "stale ESS plan")
    setup = _Setup(cfg, live)
    spec, binding = plan["ecs"], plan["ess"]
    if binding and label == "default":
        commit(dict(ecs=spec, ess=binding))
        return
    try:
        if binding:
            setup.change(binding, label, cfg["ecs"]["instanceType"])
        else:
            binding = setup.create(cfg, spec)
        _verify(dict(cfg, ecs=spec, ess=binding), live)
        commit(dict(ecs=spec, ess=binding))
    except Exception:
        setup.run = run or _runner(17)
        if cfg["ess"]:
            # Restore only this bound configuration while the group is still empty.
            setup.change(cfg["ess"], cfg["ecs"]["instanceType"], label)
            _verify(cfg, setup.run)
        elif setup.group:
            setup.empty(new=True)
            setup.api("DeleteScalingGroup", ScalingGroupId=setup.group, ForceDelete="false")
        raise
