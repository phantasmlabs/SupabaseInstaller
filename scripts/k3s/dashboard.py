"""Export only safe, read-only Manager telemetry from a trusted operations host."""
import argparse
import hashlib
import json
import os
import re
from pathlib import Path
import sys
import tempfile
import time

sys.path.insert(0, str(Path(__file__).resolve().parent))
import autoscale
import capacity
import checkpoint
import compute
import compute_nodes
import metrics
import release
import scaling
import topology


def placements(get, ns, name, nodes):
    # Only export counts, never Pod specs, environment variables or addresses.
    counts = {node["name"]: {} for node in nodes}
    selector = f"{topology.INSTANCE}={name},{topology.MANAGER}=supabase-manager"
    pods = topology._items(get, "pods", "-l", selector)
    owner = None
    try:
        pg = json.loads(get("get", "deployment/" + name + "-pg", "--ignore-not-found", "-o", "json") or "{}")
        meta = pg.get("metadata", {})
        op = meta.get("annotations", {}).get("supabase-manager.io/elastic-install", "")
        if (meta.get("namespace") == ns and meta.get("name") == name + "-pg" and
                re.fullmatch("[a-f0-9]{32}", op) and
                pg["spec"]["selector"]["matchLabels"] == {"sbi-elastic-pg": op}):
            extra = topology._items(get, "pods", "-l", "sbi-elastic-pg=" + op)
            pods = pods + extra
            owner = op
    except (ValueError, KeyError, OSError, TypeError):
        pass  # An external database need not have a local Deployment.
    seen = set()
    for pod in pods:
        meta = pod["metadata"]
        uid = meta.get("uid")
        labels = meta.get("labels", {})
        node = pod["spec"].get("nodeName")
        status = pod.get("status", {})
        if (not uid or uid in seen or node not in counts or meta.get("namespace") != ns or
                meta.get("deletionTimestamp") or status.get("phase") != "Running"):
            continue
        if owner and labels.get("sbi-elastic-pg") == owner:
            roles = {"postgres", "auth", "storage", "realtime"}
        elif labels.get(topology.INSTANCE) == name and labels.get(topology.MANAGER) == "supabase-manager":
            roles = {labels.get(topology.COMPONENT)} & {"rest", "functions"}
        else:
            continue
        seen.add(uid)
        for key in ("containerStatuses", "initContainerStatuses"):
            for container in status.get(key, []):
                role = container["name"]
                if role in roles and container.get("state", {}).get("running") is not None:
                    item = counts[node].setdefault(role, dict(role=role, running=0, ready=0))
                    item["running"] += 1
                    item["ready"] += int(container.get("ready") is True)
    for node in nodes:
        node["workloads"] = sorted(counts[node["name"]].values(), key=lambda item: item["role"])


def collect(call, ns, name, policy=None, pool=None, database=None, database_pool=None):
    scaling._identity(ns, name)
    sampled = int(time.time())
    uid = json.loads(call("get", "namespace/kube-system", "-o", "json"))["metadata"]["uid"]
    inventory = compute_nodes.discover(call)
    events = []
    result = dict(namespace=ns, application=name, cluster=uid, events=events,
                  nodes=[{k: node[k] for k in ("name", "ready", "control", "schedulable")}
                         for node in inventory])
    if pool is not None:
        compute.validate(policy)
        digest = hashlib.sha256(json.dumps(policy, sort_keys=True).encode()).hexdigest()
        if (uid, ns, name, digest) != (policy["cluster"], pool["namespace"], pool["name"], pool["identity"]):
            raise ValueError("compute journal mismatch")
        pending = pool.get("pending") or {}
        result["compute"] = dict(min=policy["minNodes"], max=policy["maxNodes"],
                                 pending=pending.get("action", ""), month=pool["month"],
                                 reserved=pool["reserved"], monthly=policy.get("maxMonthlyCents"))
        events.extend(dict(at=int(e["at"]), action=e["action"], node=e["name"], source="compute")
                      for e in pool["events"])
    if database is not None:
        if not database_pool or database["plan"]["pool"] != database_pool:
            raise ValueError("database journal mismatch")
        result["database"] = dict(pool=database_pool, primary=database["primary"],
                                  replicas=database["replicas"], phase=database["phase"],
                                  failures=database["failures"])
        events.extend(dict(at=int(e["at"]), action=e["action"], node=e.get("node") or "", source="database")
                      for e in database["events"])
    events.sort(key=lambda e: e["at"], reverse=True)
    # Reuse the same read responses for status, controller ownership and demand.
    cache = {}
    def get(*args):
        if args[0] != "get":
            raise ValueError("read only")
        if args not in cache:
            cache[args] = call(*args)
        return cache[args]
    obs = capacity.observe(get, ns, name)
    result.update(signal=obs["signal"], reason=obs["reason"], pending=obs["pending"], services=[])
    try:
        state = autoscale.status(get, ns, name)
        for role in metrics.PORTS:
            key = name + "-" + role
            managed = key in state["controllers"]
            result["services"].append(dict(role=role, desired=state[role]["desired"],
                                           ready=state[role]["ready"], managed=managed,
                                           rps=(state.get("rps") or {}).get(role)))
        if name+"-rest" in state["controllers"]:
            obj = next(x for x in topology._items(get, "scaledobjects.keda.sh")
                       if x["metadata"]["name"] == name+"-rest")
            annotations = obj["metadata"]["annotations"]
            budget, size = int(annotations[scaling._BUDGET]), int(annotations[scaling._POOL])
            required = topology._required(obj["spec"]["maxReplicaCount"], size, budget)
            result["connections"] = dict(pool=size, budget=budget, required=required)
    except (ValueError, KeyError, TypeError, StopIteration, OSError):
        result.update(signal="hold", reason="unverified scaling policy or metrics")
    try:
        placements(get, ns, name, result["nodes"])
    except (ValueError, KeyError, TypeError, OSError):
        pass  # Missing inventory must not become a fabricated empty placement.
    result["at"] = sampled
    return result


def publish(folder, result):
    payload = json.dumps(result, allow_nan=False).encode()
    if len(payload) > 262144:
        raise ValueError("snapshot too large")
    with tempfile.NamedTemporaryFile(dir=folder, delete=False) as f:
        try:
            f.write(payload)
            f.flush()
            os.fchmod(f.fileno(), 0o640)
            os.replace(f.name, folder / "status.json")
        finally:
            Path(f.name).unlink(missing_ok=True)


def main():
    parser = argparse.ArgumentParser(allow_abbrev=False)
    for flag in ("namespace", "name", "kubeconfig", "output"):
        parser.add_argument("--"+flag, required=True)
    for flag in ("policy", "compute-state", "database-state", "database-pool"):
        parser.add_argument("--"+flag)
    a = parser.parse_args()
    if bool(a.policy) != bool(a.compute_state) or bool(a.database_state) != bool(a.database_pool):
        parser.error("pair policy with compute-state and database-pool with database-state")
    def read(path):
        data = checkpoint.snapshot(path)
        if not data:
            raise ValueError("missing journal")
        return data
    try:
        record = collect(release.kubectl(a.kubeconfig, a.namespace), a.namespace, a.name,
                         json.loads(Path(a.policy).read_text(), object_pairs_hook=compute.unique) if a.policy else None,
                         read(a.compute_state) if a.compute_state else None,
                         read(a.database_state) if a.database_state else None, a.database_pool)
        publish(Path(a.output), record)
    except (ValueError, TypeError, KeyError, OSError, IndexError):
        sys.exit("Dashboard export failed. Check application ownership, journals and output permissions.")


if __name__ == "__main__":
    main()
