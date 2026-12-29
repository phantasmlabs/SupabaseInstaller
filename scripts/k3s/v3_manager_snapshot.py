"""Serve the existing topology contract using project-scoped Kubernetes data."""
import json
import os
from pathlib import Path
import tempfile
import time


def metrics(p, locations):
    def quantity(value, scales):
        for suffix, factor in scales:
            if value.endswith(suffix):
                return float(value[:-len(suffix)]) * factor
        return float(value)
    totals = {}
    try:
        data = p.get("pods.metrics.k8s.io")
        for pod in data["items"]:
            node = locations.get(pod["metadata"]["name"])
            if not node:
                continue
            for c in pod["containers"]:
                role = c["name"]
                current = totals.setdefault((node,role), dict(name=node,service=role,cpu=0,memory=0))
                usage = c["usage"]
                current["cpu"] += quantity(usage["cpu"],[("n",1e-9),("u",1e-6),("m",.001)]) * 100
                current["memory"] += quantity(usage["memory"],[("Ki",1024),("Mi",1048576),("Gi",1073741824)]) / 1048576
        return [dict(row,cpu=round(row["cpu"],2),memory=round(row["memory"],1)) for row in totals.values()]
    except (ValueError, KeyError, TypeError):
        return []


def _record(nodes, pod, roles=None):
    node = pod["spec"]["nodeName"]
    status = pod.get("status", {})
    if status.get("phase") in ("Succeeded", "Failed"):
        return False
    workloads = nodes.setdefault(node, {})
    ready = any(c["type"] == "Ready" and c["status"] == "True" for c in status.get("conditions", []))
    for container in status.get("containerStatuses", []):
        key = container["name"]
        if roles is not None and key not in roles:
            continue
        detail = workloads.setdefault(key, dict(role=key,running=0,ready=0))
        running = "running" in container.get("state", {})
        detail["running"] += int(running)
        detail["ready"] += int(running and container.get("ready", False))
    return ready


def _candidate(pod, app, namespace, owner):
    # Pod-only reader: follow both the original and subsequent standby generations.
    # A promoted candidate can keep its old labels. Never infer write authority
    # or synchronous replication from placement or a ready PgBouncer socket.
    meta, spec = pod["metadata"], pod["spec"]
    labels = meta.get("labels", {})
    ref = labels.get("sbi-writer") or labels.get("sbi-standby")
    if (not ref or not ref.startswith(app+"-pg-") or not meta["name"].startswith(ref+"-")
            or meta["namespace"] != namespace or meta.get("deletionTimestamp") or not spec.get("nodeName")):
        return False
    volumes = spec.get("volumes", [])
    return (any(v["name"] == "data" and v.get("hostPath", {}).get("path") ==
                "/var/lib/sbi/elastic-pg/"+owner+"/"+ref for v in volumes)
            and any(v.get("secret", {}).get("secretName") in (app+"-pg-keys",app+"-pg-stream") for v in volumes))


DB_ROLES = ("postgres","pgbouncer","db-metrics")


def live_workloads(call, args):
    """Return only per-node counts from this project's owned deployments."""
    items = json.loads(call("get","deployments,pods","-o","json",timeout=5))["items"]
    allowed = {args.project+"-"+role:(role,) for role in ("auth","rest","storage","functions","realtime")}
    allowed[args.project+"-studio"] = ("studio","meta")
    allowed[args.project+"-pg"] = DB_ROLES
    selectors = {}
    nodes = {}
    for obj in items:
        meta = obj["metadata"]
        if (meta["namespace"] != args.namespace or meta.get("deletionTimestamp") or obj["kind"] != "Deployment"
                or meta.get("annotations",{}).get("supabase-manager.io/elastic-install") != args.operation):
            continue
        name = meta["name"]
        selector = obj["spec"]["selector"].get("matchLabels",{})
        if (name.startswith(args.project+"-pg-") and
                name in (selector.get("sbi-writer"),selector.get("sbi-standby"))):
            allowed[name] = DB_ROLES
        if selector and name in allowed:
            selectors[name] = selector
    for obj in items:
        meta = obj["metadata"]
        if (obj["kind"] != "Pod" or meta["namespace"] != args.namespace or meta.get("deletionTimestamp")
                or not obj["spec"].get("nodeName")):
            continue
        for name, selector in selectors.items():
            if meta["name"].startswith(name+"-") and all(meta.get("labels",{}).get(k)==v for k,v in selector.items()):
                _record(nodes, obj, allowed[name])
                break
    return nodes


def snapshot(p):
    cfg = p.cfg
    if p.get("namespace/kube-system")["metadata"]["uid"] != cfg["cluster"]:
        raise ValueError("cluster mismatch")
    app = cfg["application"]
    pods = p.get("pods")["items"]
    nodes, services, infra = {}, [], []
    primary = None
    pool = "Pool unconfirmed"
    locations = {}
    for role in ("pg", "auth", "rest", "storage", "functions", "realtime", "studio"):
        if role == "studio" and "studio" not in cfg.get("runtimeServices", []):
            continue
        name = app + "-" + role
        dep = p.get("deployment/"+name)
        meta = dep["metadata"]
        if (meta["namespace"] != cfg["namespace"] or meta["name"] != name or
                meta["annotations"]["supabase-manager.io/elastic-install"] != p.id[7:]):
            raise ValueError("foreign deployment")
        selector = dep["spec"]["selector"]["matchLabels"]
        desired = dep["spec"].get("replicas",1)
        instances = []
        for pod in pods:
            m = pod["metadata"]
            if (not selector or m.get("deletionTimestamp") or m["namespace"] != cfg["namespace"]
                    or not all(m.get("labels",{}).get(k)==v for k,v in selector.items())
                    or not m["name"].startswith(name+"-") or not pod["spec"].get("nodeName")):
                continue
            node = pod["spec"]["nodeName"]
            locations[m["name"]] = node
            if _record(nodes, pod):
                instances.append(node)
        if role == "pg":
            # Only the verified V3 single-primary layout uses this projection.
            if cfg.get("singlePrimary") and desired == len(instances) == 1:
                primary = instances[0]
            pools = [n for n in instances if nodes[n].get("pgbouncer",{}).get("ready")]
            if primary in pools:
                pool = "PgBouncer"
            infra.append(dict(role="sql",instances=pools,desired=desired))
        elif role == "studio":
            for key in ("studio","meta"):
                infra.append(dict(role=key,instances=instances,desired=desired))
        else:
            services.append(dict(role=role, desired=desired, ready=len(instances), managed=False, rps=None))
    for pod in pods:
        if pod["metadata"]["name"] not in locations and _candidate(pod,app,cfg["namespace"],p.id[7:]):
            locations[pod["metadata"]["name"]] = pod["spec"]["nodeName"]
            _record(nodes,pod,DB_ROLES)
            primary = None  # Resolve primary and sync status via the live HA controller.
    rows = [dict(name=n,ready=any(c["ready"] for c in w.values()),control=n==cfg.get("controller"),
                 schedulable=any(k in w for k in ("rest","functions")),workloads=list(w.values()))
            for n,w in sorted(nodes.items())]
    return dict(runtime="k3s", cluster=cfg["cluster"], namespace=cfg["namespace"], application=app,
                controller=cfg.get("controller",""), nodes=rows, metrics=metrics(p,locations), infrastructure=infra, services=services,
                at=int(time.time()), signal="hold", reason="Observed Kubernetes workloads", events=[],
                database=dict(primary=primary,replicas=[],pool=pool,phase="single") if primary else None)


def publish(p):
    path = Path(p.cfg["snapshot"])
    while True:
        try:
            state = snapshot(p)
            with tempfile.NamedTemporaryFile(dir=path.parent,delete=False,mode="w") as out:
                json.dump(state,out)
                os.fchmod(out.fileno(),0o640)
            os.replace(out.name,path)
        except Exception as exc:
            print("Snapshot unavailable:",type(exc).__name__, flush=True)
        time.sleep(30)
