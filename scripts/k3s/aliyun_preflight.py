"""Read-only checks for a K3s server sharing a host with Docker."""
import ipaddress
import json
from pathlib import Path
import shutil
import subprocess
import sys

NETWORKS = tuple(map(ipaddress.ip_network, ("10.42.0.0/16", "10.43.0.0/16")))
PORTS = {"tcp": {2379, 2380, 6443, 6444, 10248, 10249, 10250, 10256, 10257, 10259},
         "udp": {8472}}
ROOTS = ("/opt/sbi", "/etc/rancher", "/var/lib/rancher", "/var/lib/supabase-manager-k3s",
         "/usr/local/bin/k3s", "/etc/kubernetes", "/var/lib/kubelet", "/etc/sbi",
         "/var/lib/sbi", "/opt/supabase-manager", "/var/lib/elastic-pg")


def check_network(cidr):
    net = ipaddress.ip_network(cidr, strict=False)
    if any(net.overlaps(n) for n in NETWORKS):
        raise ValueError("K3s CIDR conflict: " + str(net))


def check_port(proto, number):
    if number in PORTS.get(proto, ()) or 30000 <= number <= 32767:
        raise ValueError("K3s port conflict: %s/%d" % (proto, number))


def check_container(row):
    if row["privileged"] or row["network"] == "host":
        raise ValueError("review privileged or host-network Docker workload")
    for source in row["sources"] or []:
        path = Path(source).resolve()
        if any(path == root or path in root.parents or root in path.parents
               for root in (Path(item).resolve() for item in ROOTS)):
            raise ValueError("Docker bind mount overlaps K3s state")
    for key, bindings in (row["ports"] or {}).items():
        for binding in bindings or []:
            check_port(key.split("/")[1], int(binding["HostPort"]))


def output(*args):
    return subprocess.check_output(args, text=True, timeout=20, stderr=subprocess.DEVNULL).strip()


def inspect_host(run=output):
    for route in json.loads(run("ip","-j","-4","route","show","table","all")):
        if route.get("dst") not in (None, "default", "0.0.0.0/0"):
            check_network(route["dst"])
    for listener in run("ss","-Hlnut").splitlines():
        fields = listener.split()
        check_port(fields[0], int(fields[4].rsplit(":",1)[-1]))
    if not shutil.which("docker"):
        if Path("/var/run/docker.sock").exists():
            raise ValueError("Docker socket present but CLI unavailable")
        return
    def docker(*args):
        return run("docker", "--host=unix:///var/run/docker.sock", *args)
    for ident in docker("network","ls","-q").split():
        for config in json.loads(docker("network","inspect","--format","{{json .IPAM.Config}}",ident)) or []:
            if config.get("Subnet"):
                check_network(config["Subnet"])
    # Inspect only networking and mount metadata. Environment variables may contain credentials.
    fmt = '{{json .HostConfig.Privileged}} {{json .HostConfig.NetworkMode}}'
    fmt += '\n{{json .NetworkSettings.Ports}}\n{{range .Mounts}}{{json .Source}}{{println}}{{end}}'
    for ident in docker("ps","-q").split():
        flags, ports, *sources = docker("inspect","--format",fmt,ident).splitlines()
        privileged, mode = flags.split(" ",1)
        check_container(dict(privileged=json.loads(privileged), network=json.loads(mode),
                             ports=json.loads(ports), sources=[json.loads(x) for x in sources]))


if __name__ == "__main__":
    try:
        inspect_host()
    except (OSError, subprocess.SubprocessError, KeyError, IndexError, TypeError, ValueError) as exc:
        sys.exit(str(exc) if type(exc) is ValueError else "unable to verify host network or Docker")
