"""Refresh a dedicated, pre-provisioned nftables set for one ESS cluster."""
import hashlib
import ipaddress
import json
import subprocess

from ecs import require

# The host's firewall owns the ports and interface. This module can only
# replace the contents of the one cluster-specific set, never its rules.
def set_name(cluster):
    return "sbi_ess_" + hashlib.sha256(cluster.encode()).hexdigest()[:16]


def refresh(cluster, anchor, addresses):
    name = set_name(cluster)
    nets = [ipaddress.ip_network(n) for n in ("10.0.0.0/8", "172.16.0.0/12", "192.168.0.0/16")]
    require(len(set(addresses)) == len(addresses) and anchor not in addresses and
            all(any(ipaddress.ip_address(ip) in net for net in nets) for ip in addresses),
            "invalid private ESS peers")
    target = ["inet", "sbi_private", name]
    state = subprocess.run(["nft", "-j", "list", "set", *target], check=True,
                           capture_output=True, timeout=5)
    rows = [obj["set"] for obj in json.loads(state.stdout)["nftables"] if "set" in obj]
    require(len(rows) == 1 and rows[0].get("type") == "ipv4_addr" and
            rows[0].get("name") == name and "timeout" in rows[0].get("flags", []),
            "expected a dedicated expiring ESS firewall set")
    path = " ".join(target)
    commands = "flush set " + path + "\n"
    if addresses:
        elements = ", ".join(str(ipaddress.IPv4Address(ip)) + " timeout 30m" for ip in addresses)
        commands += "add element " + path + " { " + elements + " }\n"
    subprocess.run(["nft", "-f", "-"], input=commands.encode(), check=True,
                   capture_output=True, timeout=5)


def _nft(*args, batch=None):
    return subprocess.run(["nft", *args], input=batch, capture_output=True, text=True,
                          check=True, timeout=8).stdout


def install(cluster, anchor):
    """Install only into the dedicated SBI host chain, with an initially empty set."""
    name = set_name(cluster)
    addr = ipaddress.IPv4Address(anchor)
    require(any(addr in ipaddress.ip_network(n) for n in
                ("10.0.0.0/8", "172.16.0.0/12", "192.168.0.0/16")), "expected private anchor")
    interfaces = json.loads(subprocess.check_output(["ip", "-j", "-4", "addr"], timeout=5))
    devices = [row["ifname"] for row in interfaces if any(
        a["local"] == anchor for a in row.get("addr_info", []))]
    require(devices == ["eth0"], "expected eth0 on the SBI private anchor")
    chain = _nft("list", "chain", "inet", "sbi_private", "protect")
    require("hook input" in chain and name not in chain and
            all(any('iifname "eth0"' in line and port in line and "drop" in line
                    for line in chain.splitlines()) for port in ("6443", "10250", "8472")),
            "missing private host protections or existing ESS lease")
    prefix = f'insert rule inet sbi_private protect iifname "eth0" ip saddr @{name} ip daddr {addr}'
    batch = (f"create set inet sbi_private {name} {{ type ipv4_addr; flags timeout; timeout 30m; }}\n"
             f'{prefix} tcp dport {{ 6443, 10250 }} accept comment "{name}_tcp"\n'
             f'{prefix} udp dport 8472 accept comment "{name}_udp"\n')
    _nft("-c", "-f", "-", batch=batch)
    _nft("-f", "-", batch=batch)


def uninstall(cluster):
    name = set_name(cluster)
    rules = json.loads(_nft("-j", "-a", "list", "chain", "inet", "sbi_private", "protect"))
    commands = []
    for suffix in ("tcp", "udp"):
        handles = [r["rule"]["handle"] for r in rules["nftables"]
                   if r.get("rule", {}).get("comment") == name + "_" + suffix]
        require(len(handles) == 1 and type(handles[0]) is int, "unexpected ESS rule identity")
        commands.append(f"delete rule inet sbi_private protect handle {handles[0]}")
    commands.append("delete set inet sbi_private " + name)
    _nft("-f", "-", batch="\n".join(commands) + "\n")
