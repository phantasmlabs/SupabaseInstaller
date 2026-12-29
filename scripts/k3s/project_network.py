"""Private join flows and opt-in Alibaba Cloud security group reconciliation."""
import ipaddress
import json
import os
import re
import subprocess
import time

from cluster_join import _private, SERVERS
from ssh_deploy import CheckFailure


def check(ok, message):
    if not ok:
        raise CheckFailure(message)


def flows(nodes, target):
    """(destination, source, protocol, ports) for this join only, with VXLAN and metrics."""
    host = target["host"]
    role = target.get("role", "worker")
    _private(host)
    check(role in ("worker", *SERVERS), "Unknown node role.")
    result = []
    for node in nodes:
        peer = node["ip"]
        _private(peer)
        check(peer != host, "Target is already in this cluster.")
        for dst, src, server, source_server in (
                (peer, host, node["control"], role in SERVERS),
                (host, peer, role in SERVERS, node["control"])):
            result.append((dst, src, "udp", "8472/8472"))
            if server and dst == peer:
                result.append((dst, src, "tcp", "6443/6443"))
            if server and source_server:
                result.append((dst, src, "tcp", "2379/2380"))
            if source_server:
                result.append((dst, src, "tcp", "10250/10250"))
    return sorted(result)


def ecs(action, **params):
    region = os.environ["SBI_REGION"]
    role = os.environ["SBI_RAM_ROLE"]
    command = ["aliyun", "ecs", action, "--profile", "sbi-join-net",
               "--region", region, "--RegionId", region]
    for k, v in params.items():
        command.extend(["--"+k, v])
    try:
        if action == "DescribeInstances" and "PrivateIpAddresses" in params:
            subprocess.run(["aliyun", "configure", "set", "--profile", "sbi-join-net",
                            "--mode", "EcsRamRole", "--ram-role-name", role, "--region", region],
                           check=True, capture_output=True, timeout=10, stdin=subprocess.DEVNULL)
        p = subprocess.run(command, check=True, capture_output=True, timeout=12, stdin=subprocess.DEVNULL)
        return json.loads(p.stdout)
    except (OSError, subprocess.SubprocessError, ValueError) as exc:
        if action == "AuthorizeSecurityGroup" and b"Forbidden.RAM" in (getattr(exc, "stderr", b"") or b""):
            raise CheckFailure("RAM denied private ingress. Check the project resource group and allowed peer IPs. Preview again before joining.") from exc
        raise CheckFailure(f"Aliyun {action} failed. Verify the project RAM role and dedicated security groups, then preview again.") from exc


def covers(rule, src, proto, ports):
    if rule["IpProtocol"].lower() not in ("all", proto):
        return False
    cidr = rule.get("SourceCidrIp")
    if cidr and ipaddress.ip_address(src) not in ipaddress.ip_network(cidr, strict=False):
        return False
    start, end = map(int, rule["PortRange"].split("/"))
    lo, hi = map(int, ports.split("/"))
    if start != -1 and (start > hi or end < lo):
        return False
    check(rule["Policy"].lower() == "accept", "A deny rule overlaps cluster traffic. Review the private network policy.")
    return bool(cidr and not rule.get("DestCidrIp") and rule.get("SourcePortRange") in (None, "", "-1/-1")
                and (start == -1 or start <= lo <= hi <= end))


def configured():
    return bool(os.getenv("SBI_JOIN_ALIYUN_GROUPS") or os.getenv("SBI_JOIN_ALIYUN_RESOURCE_GROUP"))


def plan(nodes, target, api=ecs):
    # Root-owned service configuration only. Never accept group IDs from HTTP.
    config = os.getenv("SBI_JOIN_ALIYUN_GROUPS")
    scope = os.getenv("SBI_JOIN_ALIYUN_RESOURCE_GROUP")
    if not configured():
        return None
    pairs = [s.split(":") for s in config.split(",")] if config else []
    allowed = dict(pairs)
    check(len(pairs) == len(allowed) == len(set(allowed.values())) and
          all(re.fullmatch("i-[a-z0-9]+", k) and re.fullmatch("sg-[a-z0-9]+", v)
              for k, v in pairs), "Invalid dedicated group bindings.")
    required = flows(nodes, target)
    ips = sorted({flow[0] for flow in required})
    check(1 < len(ips) <= 50, "Check project network topology.")
    response = api("DescribeInstances", PrivateIpAddresses=json.dumps(ips), PageSize="50")
    entries = response["Instances"]["Instance"]
    check(response["TotalCount"] == len(entries), "Ambiguous private address inventory.")
    scoped = set()
    if scope:
        groups = api("DescribeSecurityGroups", ResourceGroupId=scope, PageSize="50")
        scoped = {g["SecurityGroupId"] for g in groups["SecurityGroups"]["SecurityGroup"]
                  if g.get("ResourceGroupId") == scope and not g.get("ServiceManaged")}
        check(groups["TotalCount"] == len(scoped) and scoped and (not config or scoped == set(allowed.values())),
              "Project group membership changed. Check the dedicated RAM resource group.")
    owners, rules, vpcs = {}, {}, set()
    for item in entries:
        attr = item["VpcAttributes"]
        ip = attr["PrivateIpAddress"]["IpAddress"][0]
        if ip not in ips:
            continue
        iid = item["InstanceId"]
        check(ip not in owners, "Ambiguous ECS private address.")
        if not config:
            candidates = scoped.intersection(item["SecurityGroupIds"]["SecurityGroupId"])
            check(len(candidates) <= 1, "Ambiguous dedicated group for this instance.")
            if candidates:
                allowed[iid] = candidates.pop()
        owners[ip] = [iid, allowed.get(iid)]
        vpcs.add(attr["VpcId"])
        if iid in allowed:
            check(item["Status"] == "Running" and allowed[iid] in item["SecurityGroupIds"]["SecurityGroupId"],
                  "Dedicated security group binding changed. Refresh inventory.")
    if target["host"] not in owners or not owners[target["host"]][1]:
        return None  # Unmanaged SSH hosts retain mandatory connectivity checks.
    check(len(vpcs) == 1 and all(owners.get(ip, [None,None])[1] for ip in ips),
          "Automated rules require dedicated groups in the same VPC for every peer.")
    vpc = vpcs.pop()
    for ip, (iid, group) in owners.items():
        members = api("DescribeInstances", SecurityGroupId=group)
        check(members["TotalCount"] == 1 and members["Instances"]["Instance"][0]["InstanceId"] == iid,
              "Shared or detached security group. Network changes blocked.")
        data = api("DescribeSecurityGroupAttribute", SecurityGroupId=group, Direction="ingress")
        check(data["VpcId"] == vpc and data["SecurityGroupId"] == group, "Unexpected security group identity.")
        rules[ip] = data["Permissions"]["Permission"]
    missing = [[dst, src, proto, ports] for dst, src, proto, ports in required
               if not any([covers(r, src, proto, ports) for r in rules[dst]])]
    return dict(owners=owners, vpc=vpc, scope=scope, missing=missing,
                peers=sorted(n["uid"] for n in nodes), role=target.get("role","worker"))


def apply(expected, nodes, target, api=ecs):
    pending = plan(nodes, target, api)
    check(expected and pending == expected, "Private network plan changed. Preview again.")
    while pending["missing"]:
        dst = pending["missing"][0][0]
        params = {}
        changes = [r for r in pending["missing"] if r[0] == dst]
        for i, (_, src, proto, ports) in enumerate(changes, 1):
            for key, value in dict(SourceCidrIp=src+"/32", IpProtocol=proto, PortRange=ports,
                                   Policy="accept", Priority="100", Description="sbi-private-join").items():
                params[f"Permissions.{i}.{key}"] = value
        api("AuthorizeSecurityGroup", SecurityGroupId=pending["owners"][dst][1], **params)
        wanted = dict(pending, missing=[r for r in pending["missing"] if r[0] != dst])
        for delay in (0, 1, 2, 4):
            if delay:
                time.sleep(delay)
            pending = plan(nodes, target, api)
            if pending == wanted:
                break
        check(pending == wanted, "Could not verify private rules. Refresh the plan before joining.")


def notice(network, target, report):
    missing = network["missing"] if network else []
    for address, port, error in report.get("timeouts", []):
        if not any(dst == address and src == target["host"] and proto == "tcp"
                   and int(ports.split("/")[0]) <= port <= int(ports.split("/")[1])
                   for dst, src, proto, ports in missing):
            raise CheckFailure(error)
    warning = report.get("warning", "")
    if not missing:
        return warning
    def label(proto, ports):
        lo, hi = ports.split("/")
        return proto.upper()+" "+(lo if lo == hi else lo+"-"+hi)
    ports = ", ".join(sorted({label(proto, p) for _, _, proto, p in missing}))
    return (f"Join adds {len(missing)} private /32 rules ({ports}). " + warning).strip()[:256]
