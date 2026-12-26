"""Render a private ROS foundation from an authorized Aliyun deployment plan.

An adopted anchor can join the dedicated project group. Its original group is preserved.
"""

import ipaddress

from ecs import matches, require, _FIELDS, _PRIVATE
from elastic_services import STORAGE_TENANT


def _attr(resource, name):
    return {"Fn::GetAtt": [resource, name]}


def _network(p, resources, outputs, prefix):
    old = p["existing"]
    ingress = []
    if old is None:
        resources["Vpc"] = dict(Type="ALIYUN::ECS::VPC", Properties=dict(
            VpcName=prefix, CidrBlock="10.80.0.0/16"))
        outputs["VpcId"] = _attr("Vpc", "VpcId")
        resources["VSwitch"] = dict(Type="ALIYUN::ECS::VSwitch", Properties=dict(
            VSwitchName=prefix, VpcId=outputs["VpcId"], ZoneId=p["zone"], CidrBlock="10.80.1.0/24"))
        outputs["VSwitchId"] = _attr("VSwitch", "VSwitchId")
    else:
        for key, kind in (("instanceId", "i"), ("vpcId", "vpc"), ("vSwitchId", "vsw"),
                          ("securityGroupId", "sg")):
            require(matches(old[key], kind + "-[a-z0-9]+"), "invalid existing " + key)
        address = ipaddress.IPv4Address(old["privateIp"])
        require(any(address in network for network in _PRIVATE), "expected a private anchor")
        outputs.update(VpcId=old["vpcId"], VSwitchId=old["vSwitchId"],
                       DataAId=old["instanceId"], DataAIp=str(address),
                       ExistingSecurityGroupId=old["securityGroupId"])
        for proto, ports in (("tcp", "22/22"), ("tcp", "6443/6443"), ("tcp", "10250/10250"),
                             ("tcp", "2379/2380"), ("udp", "8472/8472"), ("tcp", "19443/19443")):
            ingress.append(dict(IpProtocol=proto, PortRange=ports, NicType="intranet",
                                SourceCidrIp=str(address) + "/32"))
    security = dict(SecurityGroupName=prefix, VpcId=outputs["VpcId"], SecurityGroupType="normal")
    if ingress:
        security["SecurityGroupIngress"] = ingress
    resources["SecurityGroup"] = dict(Type="ALIYUN::ECS::SecurityGroup", Properties=security)
    outputs["SecurityGroupId"] = _attr("SecurityGroup", "SecurityGroupId")


def template(p):
    """No API calls or credentials. Node count must match the quoted topology."""
    nodes = ["data-a", "data-b", "data-c", "app-a", "read-a"]
    count = {"single": 1, "ha": 4, "elastic": 5}.get(p["mode"])
    require(count and sorted(p["nodes"]) == sorted(nodes[int(p["existing"] is not None):count]),
            "unexpected fixed-node topology")
    require(matches(p["name"], r"[a-z0-9][a-z0-9-]{0,19}") and
            matches(p["bucket"], r"[a-z0-9][a-z0-9-]{1,61}[a-z0-9]"), "invalid resource name")
    for field in ("region", "zone", "instanceType"):
        require(matches(p[field], _FIELDS[field]), "invalid ROS " + field)
    require(p["zone"].startswith(p["region"] + "-"), "wrong ROS zone")
    if p["nodes"] or p.get("maxWorkers", 0):
        require(matches(p["imageId"], r"m-[a-z0-9]+|ubuntu_26_04_x64_20G_alibase_[0-9]{8}\.vhd"),
            "invalid ECS image")
    require(type(p["diskGiB"]) is int and 20 <= p["diskGiB"] <= 500, "invalid ROS system disk")
    require(matches(p["publicKey"], r"ssh-rsa [A-Za-z0-9+/]+={0,2}(?: [^\r\n]*)?"),
            "expected an SSH RSA public key")
    prefix = "sbi-" + p["name"]
    resources, outputs = {}, {}
    _network(p, resources, outputs, prefix)
    if not p["nodes"] and p.get("maxWorkers") == 0:
        del resources["SecurityGroup"]
        del outputs["SecurityGroupId"]
    if p.get("attachProjectGroup"):
        require(p["existing"], "no existing host to attach")
        # Attach by ECS API after verifying the live VPC and original membership.
    if p["nodes"]:
        resources["KeyPair"] = dict(Type="ALIYUN::ECS::SSHKeyPair", Properties=dict(
            KeyPairName=prefix + "-nodes", PublicKeyBody=" ".join(p["publicKey"].split()[:2])))
        outputs["KeyPairName"] = _attr("KeyPair", "KeyPairName")
    resources["Bucket"] = dict(Type="ALIYUN::OSS::Bucket", DeletionPolicy="Retain", Properties=dict(
        BucketName=p["bucket"], AccessControl="private", DeletionForce=False,
        VersioningConfiguration={"Status": "Enabled"}))
    outputs["Bucket"] = p["bucket"]
    # Limit object operations to this account and bucket. No console login,
    # policy reuse, version deletion privileges, or access keys inside ROS.
    arn = "acs:oss:*:${ALIYUN::AccountId}:" + p["bucket"]
    statements = [
        dict(Effect="Allow", Resource=[{"Fn::Sub": arn}],
             Action=["oss:ListObjects", "oss:ListMultipartUploads", "oss:GetBucketLocation",
                     "oss:GetBucketVersioning"]),
        dict(Effect="Allow", Resource=[{"Fn::Sub": arn + "/*"}],
             Action=["oss:GetObject", "oss:PutObject", "oss:DeleteObject",
                     "oss:ListParts", "oss:AbortMultipartUpload"]),
        dict(Effect="Allow", Resource=[{"Fn::Sub": arn + "/" + STORAGE_TENANT + "/*"}],
             Action=["oss:GetObjectVersion"]),
    ]
    outputs["StorageUserName"] = prefix + "-storage"
    resources["StorageUser"] = dict(Type="ALIYUN::RAM::User", DependsOn=["Bucket"], Properties=dict(
        UserName=outputs["StorageUserName"], DeletionForce=False,
        Policies=[dict(PolicyName=prefix + "-storage-access", IgnoreExisting=False,
                       PolicyDocument=dict(Version="1", Statement=statements))]))
    for host in p["nodes"]:
        key = host.title().replace("-", "")
        properties = dict(InstanceName=prefix + "-" + host, HostName=host,
                          InstanceType=p["instanceType"], ImageId=p["imageId"], ZoneId=p["zone"],
                          InstanceChargeType="PostPaid", SpotStrategy="NoSpot", HttpTokens="required",
                          InternetChargeType="PayByTraffic", InternetMaxBandwidthOut=0,
                          AllocatePublicIP=False, SystemDiskCategory="cloud_essd",
                          SystemDiskPerformanceLevel="PL1", SystemDiskSize=p["diskGiB"],
                          DeletionProtection=host.startswith("data-"),
                          Tags=[dict(Key="sbi-project", Value=p["name"]), dict(Key="sbi-node", Value=host)])
        for field in ("VpcId", "VSwitchId", "SecurityGroupId", "KeyPairName"):
            properties[field] = outputs[field]
        resources[key] = dict(Type="ALIYUN::ECS::Instance", Properties=properties)
        outputs[key + "Id"] = _attr(key, "InstanceId")
        outputs[key + "Ip"] = _attr(key, "PrivateIp")
    return dict(ROSTemplateFormatVersion="2015-09-01", Resources=resources,
                Outputs={k: {"Value": v} for k, v in outputs.items()})
