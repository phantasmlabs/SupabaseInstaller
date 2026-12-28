"""Compatibility helpers for the existing social login adapter."""
import ipaddress

import topology

CONTROL = topology.CONTROL + ("node-role.kubernetes.io/etcd", "node-role.kubernetes.io/controlplane")

PRIVATE = tuple(map(ipaddress.ip_network, ("10.0.0.0/8", "172.16.0.0/12", "192.168.0.0/16", "fc00::/7")))

def _eligible(obj):
    labels = obj["metadata"].get("labels", {})
    return bool(labels.get("kubernetes.io/os") == "linux" and labels.get(topology.HOST)
                and not any(t["effect"] in ("NoSchedule", "NoExecute")
                            and t["key"] != "node.kubernetes.io/unschedulable"
                            for t in obj.get("spec", {}).get("taints", [])))

def _node(obj):
    meta = obj["metadata"]
    labels = meta.get("labels", {})
    spec = obj.get("spec", {})
    taints = spec.get("taints", [])
    control = any(k in labels for k in CONTROL) or any(t["key"] in CONTROL for t in taints)
    ips = [ipaddress.ip_address(a["address"]) for a in obj["status"].get("addresses", [])
           if a["type"] == "InternalIP"]
    private = [str(ip) for ip in ips if any(ip in net for net in PRIVATE)]
    ready = topology._ready(obj) and not meta.get("deletionTimestamp")
    cordoned = spec.get("unschedulable", False)
    return dict(name=meta["name"], uid=meta["uid"], ip=private[0] if len(private) == 1 else None,
                ready=ready, control=control, cordoned=cordoned,
                schedulable=bool(ready and _eligible(obj) and not cordoned))
