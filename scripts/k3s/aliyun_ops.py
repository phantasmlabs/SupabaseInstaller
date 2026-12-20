"""Bound V3 maintenance via Cloud Assistant. Never submit a stack or change capacity."""
import fcntl
import inspect
import json
import os
from pathlib import Path
import shlex
import stat
import time
import uuid

import aliyun_auto as auto
import aliyun_delivery
import aliyun_inventory
import ecs
import ess
from ecs import require, matches


ROLES = ("rest", "functions", "auth", "storage", "realtime", "db-prom")


def _host(name, cluster, action, roles):
    """Self-contained body sent to a previously installed anchor. Return counters only."""
    import json
    import secrets
    import subprocess
    import aliyun_host as host
    import checkpoint
    import elastic_pg
    import topology
    import v3_metrics
    import workloads
    from ecs import require

    ns = "sbi-" + name
    call = host.release.kubectl(host.KUBE, ns)
    bootstrap = checkpoint.snapshot(host.CONFIG / name / "bootstrap")
    state = checkpoint.snapshot(host.STATES / name)
    owner = state["operation"]
    meta = json.loads(call("get", "ns/" + ns, "-o", "json"))["metadata"]
    require(bootstrap["identity"]["cluster"] == cluster == state["identity"]["cluster"] ==
            json.loads(call("get", "ns/kube-system", "-o", "json"))["metadata"]["uid"]
            and bootstrap["uid"] == meta["uid"] == state["identity"]["namespaceUID"]
            and not meta.get("deletionTimestamp") and meta["labels"]["sbi-aliyun-owner"] == bootstrap["operation"]
            and owner == bootstrap["v3Operation"] and state["installed"] and state["name"] == name
            and state["namespace"] == ns, "unmanaged project")

    def deployment(role):
        dep = json.loads(call("get", "deployment/" + name + "-" + role, "--ignore-not-found", "-o", "json") or b"null")
        if dep:
            m = dep["metadata"]
            require(m["annotations"][elastic_pg.OWNER] == owner and m["namespace"] == ns
                    and m["name"] == name + "-" + role and not m.get("deletionTimestamp"), "foreign deployment")
        return dep

    def count(dep):
        if not dep:
            return (0, 1)
        status = dep.get("status", {})
        ready = status.get("availableReplicas", 0) if status.get("observedGeneration") == dep["metadata"]["generation"] else 0
        return ready, dep["spec"]["replicas"]

    if action == "restart":
        dep = deployment("rest")
        m, spec = dep["metadata"], dep["spec"]
        app, = spec["template"]["spec"]["containers"]
        ready, desired = count(dep)
        require(ready == desired > 0 and dep["status"].get("updatedReplicas") == desired
                and not spec.get("paused") and app["image"] == workloads.REST_IMAGE and app["name"] == "rest"
                and spec["strategy"]["type"] == "RollingUpdate"
                and spec["strategy"]["rollingUpdate"]["maxUnavailable"] == 0
                and not state.get("migration")
                and state.get("database", {}).get("failover", {}).get("phase", "watch") == "watch",
                "REST rollout is not safe")
        # resourceVersion and UID preconditions guard against replacement after inspection.
        nonce = secrets.token_hex(16)
        key = "supabase-manager.io/console-restart"
        patch = dict(metadata=dict(uid=m["uid"], resourceVersion=m["resourceVersion"]),
                     spec=dict(template=dict(metadata=dict(annotations={key: nonce}))))
        ref = "deployment/" + name + "-rest"
        call("patch", ref, "--type=merge", "-p", json.dumps(patch))
        call("rollout", "status", ref, "--timeout=180s")
        current = deployment("rest")
        require(current["metadata"]["uid"] == m["uid"] and count(current) == (desired, desired)
                and current["spec"]["template"]["metadata"]["annotations"][key] == nonce,
                "REST restart not confirmed")

    nodes = topology._items(call, "nodes")
    services = {role: count(deployment(role)) for role in roles}
    db = False
    if services["db-prom"][0]:
        try:
            v3_metrics.wait_ready(call, name, attempts=1)
            db = True
        except (ValueError, KeyError, IndexError, TypeError):
            pass
    watch = not state["identity"].get("replicas") or subprocess.run(
        ["systemctl", "is-active", "--quiet", "sbi-aliyun-ha-" + name + ".service"],
        capture_output=True, timeout=10).returncode == 0
    ready_nodes = sum(topology._ready(n) and not bool(n["metadata"].get("deletionTimestamp")) for n in nodes)
    return dict(nodes=len(nodes), readyNodes=ready_nodes, services=services, database=db, watch=watch)


def _command(name, cluster, action):
    require(matches(name, r"[a-z][a-z0-9-]{0,18}[a-z0-9]") and matches(cluster, r"[A-Za-z0-9-]{1,64}")
            and action in ("inspect", "restart"), "invalid maintenance target")
    return ("#!/bin/bash\nset -eu\numask 077\nexport PATH=/usr/local/bin:/usr/bin:/bin\n"
            "exec /usr/bin/python3 -I -B - " + shlex.join([name, cluster, action]) + " 2>/dev/null <<'PY'\n"
            "import sys,json\nsys.path.insert(0,'/opt/sbi/scripts/k3s')\n" + inspect.getsource(_host) +
            f"\nprint(json.dumps(_host(*sys.argv[1:], {ROLES!r})))\nPY\n")


def _capacity(plan, done, run):
    maximum = plan["maxWorkers"]
    if not maximum:
        require("workers" not in done, "unexpected worker pool")
        return 0, "disabled"
    group = done["workers"]
    cli = ess.Inventory(plan["profile"], plan["region"], group["ScalingGroupId"], done["cluster"], run)
    row = cli.group_row()
    size = row["TotalCapacity"]
    require(type(size) is int and 0 <= size <= 100000, "invalid ESS capacity")
    members = cli.rows("ScalingInstances", ScalingGroupId=cli.group)
    config = group["ScalingConfigurationId"]
    active = (not ess._group_issues(row) and row["MaxSize"] == maximum and size == len(members) <= maximum
              and row["ActiveScalingConfigurationId"] == config
              and all(m.get("ScalingGroupId") == cli.group and m.get("CreationType") == "AutoCreated"
                      and m.get("ScalingConfigurationId") == config and m.get("HealthStatus") == "Healthy"
                      and m.get("LifecycleState") == "InService" for m in members))
    return size, "active" if active else "drift"


def _summarize(report, plan, workers, group):
    # Never forward untrusted cloud output, event text or application configuration.
    def number(x):
        require(type(x) is int and 0 <= x <= 100000, "invalid maintenance count")
        return x
    nodes, ready = number(report["nodes"]), number(report["readyNodes"])
    require(ready <= nodes, "invalid readiness")
    issues, services = [], []
    if ready != nodes or nodes != auto.COUNT[plan["mode"]] + workers:
        issues.append("nodes")
    if group == "drift":
        issues.append("ess")
    for role in ROLES:
        actual, desired = report["services"][role]
        services.append(dict(name=role, ready=number(actual), desired=number(desired)))
        if not desired or actual != desired:
            issues.append(role)
    for key in ("database", "watch"):
        if report[key] is not True:
            issues.append(key)
    return dict(nodes=nodes, readyNodes=ready, services=services, workers=workers, maxWorkers=plan["maxWorkers"],
                groupState=group, healthy=not issues, issues=issues, checkedAt=int(time.time()))


def operate(root, action, run=ecs._cli):
    root = Path(root).absolute()
    info = root.lstat()
    require(root.resolve() == root and stat.S_ISDIR(info.st_mode) and info.st_uid == os.geteuid()
            and stat.S_IMODE(info.st_mode) == 0o700, "private state required")
    with (root / "lock").open("r") as lock:
        fcntl.flock(lock.fileno(), fcntl.LOCK_EX | fcntl.LOCK_NB)
        plan, base, done = (json.loads((root / file).read_text()) for file in ("plan.json", "base.json", "done.json"))
        require(done["installed"] is True and done["instances"] == plan["nodes"]
                and base["token"] == str(uuid.uuid5(uuid.NAMESPACE_URL, auto.digest([plan, "base", plan["template"]])))
                and matches(base["id"], r"[A-Za-z0-9-]{1,80}"), "deployment changed")
        script = _command(plan["name"], done["cluster"], action)
        client = aliyun_inventory._Inventory(plan["profile"], plan["region"], plan["instanceType"], plan["diskGiB"], run)
        require(client.account() == plan["accountId"], "Aliyun account changed")
        stack = auto.api(plan, run, "ros", "GetStack", StackId=base["id"])
        require(stack["StackId"] == base["id"] and stack["StackName"] == "sbi-" + plan["name"] + "-base"
                and stack["Status"] == "CREATE_COMPLETE", "wrong deployment stack")
        outputs = {o["OutputKey"]: o["OutputValue"] for o in stack["Outputs"]}
        ident = ecs._instance_id(outputs["DataAId"])
        require(len(outputs) == len(stack["Outputs"]) and outputs["Bucket"] == plan["bucket"]
                and (not plan["existing"] or ident == plan["instanceId"]), "wrong anchor")
        workers, group = _capacity(plan, done, run)
        result = aliyun_delivery.Assistant(plan, run).execute(ident, script, timeout=420)
        return _summarize(json.loads(result), plan, workers, group)
