"""Reserve resources on a dedicated, still-recovering V3 candidate."""
from decimal import Decimal
import json
import re

import compute
from compute import require
import core_pg as pg
import elastic_host
import elastic_pg


def _quantity(value):
    match = re.fullmatch(r'(\d+(?:\.\d+)?)(m|Ki|Mi|Gi|Ti)?', value)
    require(match, "unsupported Kubernetes quantity")
    return Decimal(match[1]) * {None:1, 'm':Decimal('.001'), 'Ki':1024,
                                'Mi':2**20, 'Gi':2**30, 'Ti':2**40}[match[2]]


def _size(resources):
    return (_quantity(resources['cpu'])*1000, _quantity(resources['memory'])/2**20)


def _target(record, target):
    state = record["database"]["failover"]
    layout = record["identity"]
    require(state["phase"] == "watch" and len(state["receiverNames"]) == 2
            and len(state["followers"]) == 2 and target != state["anchor"]["name"]
            and target not in [n["name"] for n in [layout["app"], *layout.get("readers", [])]],
            "only a dedicated standby can be resized")
    node, = [n for n in state["followers"] if n["name"] == target]
    name = state["receiverNames"][state["followers"].index(node)]
    require(node in [layout["db"], *layout["replicas"]] and name != state["primary"],
            "candidate topology changed")
    return node, name


def _deployment(call, record, node, name):
    obj = json.loads(call("get", "deployment/"+name, "-o", "json"))
    meta, spec = obj["metadata"], obj["spec"]
    pod = spec["template"]["spec"]
    require(meta["annotations"][elastic_host.OWNER] == record["operation"]
            and not meta.get("deletionTimestamp") and spec["strategy"]["type"] == "Recreate"
            and pod["nodeName"] == node["name"]
            and pod["volumes"][0]["hostPath"]["path"] == str(elastic_pg.ROOT / record["operation"] / name)
            and pod["containers"][0]["name"] == "postgres", "unexpected standby deployment")
    return obj


def _check(call, record, node, name, resources):
    item, raw = compute.nodes._pin(call, node["name"], node["ip"], node["uid"])
    require(item["schedulable"], "candidate cordoned")
    pods = json.loads(call("get", "pods", "-A", "--field-selector=spec.nodeName="+node["name"],
                           "-o", "json"))["items"]
    cpu, mem = _size(resources["requests"])
    found = 0
    for pod in pods:
        if pod["status"]["phase"] in ("Succeeded", "Failed"):
            continue
        meta = pod["metadata"]
        ours = (meta["namespace"] == record["namespace"] and
                meta.get("labels", {}).get("sbi-standby") == name)
        require(ours or meta["namespace"] == "kube-system", "candidate hosts other workloads")
        found += int(ours)
        for container in pod["spec"]["containers"]:
            if ours and container["name"] == "postgres":
                continue
            req = container.get("resources", {}).get("requests", {})
            cpu += _quantity(req.get("cpu", "0"))*1000
            mem += _quantity(req.get("memory", "0"))/2**20
    capacity = _size(raw["status"]["allocatable"])
    require(found == 1 and cpu <= capacity[0] and mem <= capacity[1], "candidate unavailable or insufficient resources")
    state = record["database"]["failover"]
    require(pg.sql(call, name, "supabase_admin", "SELECT pg_is_in_recovery()") == "t",
            "refusing to restart a writer")
    require(pg.verify_receivers(call, lambda q:pg.sql(call,state["primary"],"supabase_admin",q),
            state["primary"], state["followers"], True, receivers=state["receiverNames"]),
            "both synchronous receivers required")


def check_target(call, record, target, expected=None):
    """Recheck isolation after backup, including the reverse cutover."""
    node, name = _target(record, target)
    obj = _deployment(call, record, node, name)
    spec = obj["spec"]
    current = spec["template"]["spec"]["containers"][0]["resources"]
    require(spec["replicas"] == 1, "candidate not serving")
    if expected:
        require(name == expected["name"] and obj["metadata"]["uid"] == expected["uid"]
                and current == expected["after"], "candidate allocation changed")
    _check(call, record, node, name, current)


def plan(call, record, target, cpu_m, memory_mib):
    require(type(cpu_m) is int and type(memory_mib) is int, "expected integer millicores and MiB")
    node, name = _target(record, target)
    obj = _deployment(call, record, node, name)
    before = obj["spec"]["template"]["spec"]["containers"][0]["resources"]
    cpu, mem = _size(before["requests"])
    require(cpu_m >= cpu and memory_mib >= mem and (cpu_m > cpu or memory_mib > mem),
            "candidate resources must increase")
    allocation = dict(cpu=f"{cpu_m}m" if cpu_m%1000 else str(cpu_m//1000),
                      memory=f"{memory_mib}Mi" if memory_mib%1024 else f"{memory_mib//1024}Gi")
    after = dict(requests=allocation, limits=allocation)
    _check(call, record, node, name, after)
    return dict(name=name, node=node, uid=obj["metadata"]["uid"], before=before, after=after)


def _change(call, record, change, restoring):
    node, name = change["node"], change["name"]
    obj = _deployment(call, record, node, name)
    meta, spec = obj["metadata"], obj["spec"]
    require(meta["uid"] == change["uid"], "candidate deployment replaced")
    if restoring and spec["replicas"] == 0:
        require(name != record["database"]["failover"]["primary"], "writer still bound")
        return
    require(spec["replicas"] == 1 and _target(record, node["name"]) == (node, name),
            "candidate binding changed")
    previous, wanted = (change["after"], change["before"]) if restoring else (change["before"], change["after"])
    current = spec["template"]["spec"]["containers"][0]["resources"]
    if current != wanted:
        require(current == previous, "unexpected resource drift")
        _check(call, record, node, name, wanted)
        ops = [dict(op="test", path="/metadata/resourceVersion", value=meta["resourceVersion"]),
               dict(op="replace", path="/spec/template/spec/containers/0/resources", value=wanted)]
        call("patch", "deployment/"+name, "--type=json", "-p", json.dumps(ops))
    call("rollout", "status", "deployment/"+name, "--timeout=180s")
    live = _deployment(call, record, node, name)
    require(live["metadata"]["uid"] == change["uid"] and
            live["spec"]["template"]["spec"]["containers"][0]["resources"] == wanted,
            "candidate revision changed")
    _check(call, record, node, name, wanted)


def apply(call, record, plan):
    _change(call, record, plan, False)


def restore(call, record, plan):
    _change(call, record, plan, True)
