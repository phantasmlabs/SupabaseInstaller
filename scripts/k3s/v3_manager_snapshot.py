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


def snapshot(p):
    cfg = p.cfg
    if p.get("namespace/kube-system")["metadata"]["uid"] != cfg["cluster"]:
        raise ValueError("cluster mismatch")
    app = cfg["application"]
    pods = p.get("pods")["items"]
    nodes, services, infra = {}, [], []
    primary = None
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
            ready = any(c["type"] == "Ready" and c["status"] == "True" for c in pod["status"].get("conditions", []))
            if ready:
                instances.append(node)
            workloads = nodes.setdefault(node, {})
            for container in pod["status"].get("containerStatuses", []):
                key = container["name"]
                detail = workloads.setdefault(key, dict(role=key,running=0,ready=0))
                detail["running"] += int("running" in container["state"])
                detail["ready"] += int(container["ready"])
        if role == "pg":
            # Only the verified V3 single-primary layout uses this projection.
            if cfg.get("singlePrimary") and desired == len(instances) == 1:
                primary = instances[0]
            infra.append(dict(role="sql",instances=instances,desired=desired))
        elif role == "studio":
            for key in ("studio","meta"):
                infra.append(dict(role=key,instances=instances,desired=desired))
        else:
            services.append(dict(role=role, desired=desired, ready=len(instances), managed=False, rps=None))
    rows = [dict(name=n,ready=any(c["ready"] for c in w.values()),control=n==cfg.get("controller"),
                 schedulable=any(k in w for k in ("rest","functions")),workloads=list(w.values()))
            for n,w in sorted(nodes.items())]
    return dict(runtime="k3s", cluster=cfg["cluster"], namespace=cfg["namespace"], application=app,
                controller=cfg.get("controller",""), nodes=rows, metrics=metrics(p,locations), infrastructure=infra, services=services,
                at=int(time.time()), signal="hold", reason="Observed Kubernetes workloads", events=[],
                database=dict(primary=primary,replicas=[],pool="PgBouncer",phase="single") if primary else None)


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
