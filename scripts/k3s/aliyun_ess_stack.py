"""Build a zero-capacity ESS worker stack. No credential generation or API calls."""
import base64
import hashlib

import ecs
import ess
import ess_identity
from ecs import matches, require


def _attr(resource, key):
    return {"Fn::GetAtt": [resource, key]}


def _role(name, region, account, group):
    # RemoveInstances maps to the DetachInstances RAM action. Both mutating
    # operations are authorized against the scaling group, not an ECS ARN.
    arn = {"Fn::Join": ["", [f"acs:ess:{region}:{account}:scalinggroup/", group]]}
    rules = [
        dict(Effect="Allow", Resource=["*"],
             Action=["ecs:DescribePrice", "ecs:DescribeInstances", "ecs:DescribeImages", "ecs:DescribeDisks"]),
        dict(Effect="Allow", Resource=[arn],
             Action=["ess:" + action for action in sorted(ess.Inventory._actions)] +
                    ["ess:ExecuteScalingRule", "ess:DetachInstances", "ess:ModifyScalingConfiguration"]),
    ]
    return dict(RoleName=name, IgnoreExisting=False,
                AssumeRolePolicyDocument=dict(Version="1", Statement=[
                    dict(Effect="Allow", Action="sts:AssumeRole", Principal={"Service": ["ecs.aliyuncs.com"]})]),
                Policies=[dict(PolicyName=name, PolicyDocument=dict(Version="1", Statement=rules))])


def template(p):
    """Create a controller role and empty group for a verified cluster."""
    for field in ("region", "zone", "instanceType", "vSwitchId", "securityGroupId"):
        require(matches(p.get(field), ecs._FIELDS[field]), "invalid ESS " + field)
    for field, pattern in (("accountId", r"[0-9]{1,32}"), ("cluster", r"[A-Za-z0-9-]{1,64}"),
                           ("name", r"[A-Za-z0-9-]{1,63}"), ("vpcId", r"vpc-[a-z0-9]+"),
                           ("workerPublicKey", r"ssh-rsa [A-Za-z0-9+/]+={0,2}(?: [^\r\n]*)?"),
                           ("imageId", ess.PUBLIC_IMAGE)):
        require(matches(p.get(field), pattern), "invalid ESS " + field)
    require(p["zone"].startswith(p["region"] + "-"), "wrong ESS zone")
    require(type(p.get("maxWorkers")) is int and 1 <= p["maxWorkers"] <= 99, "invalid ESS capacity")
    require(type(p.get("diskGiB")) is int and 20 <= p["diskGiB"] <= 500, "invalid ESS disk size")
    # ROS encodes UserData on submission. Do not double-encode the signed
    # challenge responder or fall back to console logs on missing identity.
    script = base64.b64decode(ess_identity.userdata(p.get("anchorIp"))).decode()
    require(len(script.encode()) <= 16384, "ESS user data exceeds ROS limit")
    suffix = hashlib.sha256(p["cluster"].encode()).hexdigest()[:12]
    name = "sbi-" + p["name"][:30] + "-" + suffix
    group = _attr("Workers", "ScalingGroupId")
    key = _attr("WorkerKey", "KeyPairName")
    config = _attr("Launch", "ScalingConfigurationId")
    tags = [{"Key": "sbi-managed-by", "Value": "k3s-ess-v1"},
            {"Key": "sbi-cluster", "Value": p["cluster"]}]
    resources = {
        "WorkerKey": dict(Type="ALIYUN::ECS::SSHKeyPair", Properties=dict(
            KeyPairName=name + "-worker", PublicKeyBody=" ".join(p["workerPublicKey"].split()[:2]))),
        "Workers": dict(Type="ALIYUN::ESS::ScalingGroup", Properties=dict(
            ScalingGroupName=name, VSwitchId=p["vSwitchId"], MinSize=0, MaxSize=p["maxWorkers"],
            HealthCheckType="NONE", ScalingPolicy="release")),
        "Launch": dict(Type="ALIYUN::ESS::ScalingConfiguration", Properties=dict(
            ScalingGroupId=group, ScalingConfigurationName=name, KeyPairName=key, ImageId=p["imageId"],
            InstanceType=p["instanceType"], SecurityGroupId=p["securityGroupId"],
            InternetMaxBandwidthOut=0, SpotStrategy="NoSpot", SystemDiskCategory="cloud_essd",
            SystemDiskSize=p["diskGiB"], SystemDiskPerformanceLevel="PL1", TagList=tags, UserData=script)),
        # ScalingRuleAris would execute a rule during enablement. Never pass it,
        # InstanceIds or DesiredCapacity, including during stack retries.
        "Enable": dict(Type="ALIYUN::ESS::ScalingGroupEnable", Properties=dict(
            ScalingGroupId=group, ScalingConfigurationId=config)),
        "AddOne": dict(Type="ALIYUN::ESS::ScalingRule", DependsOn=["Enable"], Properties=dict(
            ScalingGroupId=group, ScalingRuleName=name + "-add", ScalingRuleType="SimpleScalingRule",
            AdjustmentType="QuantityChangeInCapacity", AdjustmentValue=1)),
        "Controller": dict(Type="ALIYUN::RAM::Role",
                           Properties=_role(name, p["region"], p["accountId"], group)),
    }
    if "controllerInstanceId" in p:
        resources["ControllerBinding"] = dict(Type="ALIYUN::ECS::RamRoleAttachment",
            DependsOn=["Controller", "AddOne"], Properties=dict(
                InstanceIds=[ecs._instance_id(p["controllerInstanceId"])], RamRoleName=_attr("Controller", "RoleName")))
    outputs = dict(ScalingGroupId=group, ScalingConfigurationId=config, KeyPairName=key,
                   ScalingRuleAri=_attr("AddOne", "ScalingRuleAri"), RoleName=_attr("Controller", "RoleName"))
    return dict(ROSTemplateFormatVersion="2015-09-01", Resources=resources,
                Outputs={key: {"Value": value} for key, value in outputs.items()})
