"""Expand an existing private K3s release without moving its database or Services."""
import argparse
from contextlib import nullcontext
from copy import deepcopy
import hashlib
import json
from pathlib import Path
import secrets
import sys

sys.path.insert(0, str(Path(__file__).resolve().parent))
import checkpoint
import release
import topology
import workloads

KEY = topology.PLACEMENT
FIELDS = ("affinity", "topologySpreadConstraints")
DRAIN = topology.DRAIN
COMPONENTS = ("rest", "functions")


def require(ok, msg):
    if not ok:
        raise ValueError(msg)


def encode(data):
    return json.dumps(data, sort_keys=True, separators=(",", ":"))


def digest(data):
    return hashlib.sha256(encode(data).encode()).hexdigest()


def read(call, ref):
    obj = json.loads(call("get", ref, "-o", "json"))
    require(not obj["metadata"].get("deletionTimestamp"), "resource being deleted")
    return obj


def fetch(call, ns, name):
    identity = {"namespace": read(call, "namespace/" + ns)["metadata"]["uid"]}
    pair = []
    for component in COMPONENTS:
        base = name + "-" + component
        dep = read(call, "deployment/" + base)
        svc = read(call, "service/" + base)
        require(topology.AUTOSCALE not in dep["metadata"].get("annotations", {}),
                "disable K3s autoscaling before changing topology")
        labels = {topology.INSTANCE: name, topology.MANAGER: "supabase-manager", topology.COMPONENT: component}
        spec = deepcopy(dep["spec"])
        require(all(obj["metadata"]["labels"].items() >= labels.items() for obj in (dep, svc))
                and spec["selector"] == {"matchLabels": labels} and svc["spec"]["selector"] == labels
                and svc["spec"]["type"] == "ClusterIP" and not svc["spec"].get("externalIPs")
                and not spec.get("paused")
                and spec["strategy"]["rollingUpdate"] == {"maxUnavailable": 0, "maxSurge": 1},
                "expected a private rolling P1 release")
        pod = spec["template"]["spec"]
        require(len(pod["containers"]) == 1 and pod["containers"][0]["name"] == component
                and pod["containers"][0]["image"] == (workloads.REST_IMAGE if component == "rest" else workloads.FUNCTIONS_IMAGE)
                and not pod.get("nodeName") and not pod.get("nodeSelector"), "unknown pod policy")
        require(pod["containers"][0].pop("lifecycle", None) in (None, DRAIN), "custom lifecycle hook")
        spec.pop("replicas")
        for field in FIELDS:
            pod.pop(field, None)
        identity[component] = [dep["metadata"]["uid"], svc["metadata"]["uid"], digest(spec), digest(svc["spec"])]
        pair.append(dep)
    return identity, pair


def layout(dep):
    pod = dep["spec"]["template"]["spec"]
    return {"lifecycle": pod["containers"][0].get("lifecycle"), "replicas": dep["spec"]["replicas"], "placement": dep["metadata"].get("annotations", {}).get(KEY),
            **{key: pod.get(key) for key in FIELDS}}


def prepare(call, ns, name, target, budget):
    identity, pair = fetch(call, ns, name)
    before = [layout(d) for d in pair]
    require(before[0]["placement"] == before[1]["placement"], "partial transition; resume original operation")
    previous = json.loads(before[0]["placement"])["plan"] if before[0]["placement"] else None
    require(target > max(b["replicas"] for b in before), "expansion requires more nodes than current replicas")
    if previous:
        placed = topology.place({"items": pair}, previous)["items"]
        require([layout(d) for d in placed] == before, "previous placement drift")
    else:
        require(all(b["affinity"] is None for b in before), "unmanaged node affinity")
    for d in pair:
        status, count = d["status"], d["spec"]["replicas"]
        require(count > 0 and status.get("observedGeneration") == d["metadata"]["generation"]
                and all(status.get(key) == count for key in ("replicas", "updatedReplicas", "availableReplicas")),
                "finish the current release first")
    env = pair[0]["spec"]["template"]["spec"]["containers"][0]["env"]
    pool, = [int(v["value"]) for v in env if v["name"] == "PGRST_DB_POOL"]
    plan = topology.plan(call, target, pool, budget, previous)
    return dict(namespace=ns, name=name, identity=identity, before=before, plan=plan,
                operation=secrets.token_hex(16), phase="planned")


def desired(record, pair):
    result = [layout(d) for d in topology.place({"items": pair}, record["plan"])["items"]]
    for value in result:
        value["lifecycle"] = DRAIN
        value["placement"] = encode({"id": record["operation"], "plan": record["plan"]})
    return result


def current(call, record):
    identity, pair = fetch(call, record["namespace"], record["name"])
    require(identity == record["identity"], "cluster or release changed; refusing mutation")
    after = desired(record, pair)
    for i, d in enumerate(pair):
        require(layout(d) in (record["before"][i], after[i]), "another operation changed placement")
    return pair, after


def patch(call, dep, target):
    meta = dep["metadata"]
    ops = [{"op": "test", "path": "/metadata/" + k, "value": meta[k]} for k in ("uid", "resourceVersion")]
    paths = {"lifecycle": "/spec/template/spec/containers/0/lifecycle", "replicas": "/spec/replicas", "placement": "/metadata/annotations/" + KEY.replace("/", "~1")}
    paths.update({k: "/spec/template/spec/" + k for k in FIELDS})
    old = layout(dep)
    for field, path in paths.items():
        if old[field] != target[field]:
            ops.append({"op": "remove", "path": path} if target[field] is None else
                       {"op": "add", "path": path, "value": target[field]})
    if len(ops) > 2:
        call("patch", "deployment/" + meta["name"], "--field-manager=sbi-k3s", "--type=json",
             "--patch-file=/dev/stdin", body=encode(ops).encode())


def transition(call, journal, record, undo):
    def mark(phase):
        record["phase"] = phase
        journal.write(record)
    mark("reverting" if undo else "expanding")
    for i in ([1, 0] if undo else [0, 1]):
        if not undo:
            topology.recheck(call, record["plan"])
        pair, after = current(call, record)
        goal = record["before"] if undo else after
        if not undo and i:
            require(layout(pair[0]) == goal[0], "first workload changed")
        patch(call, pair[i], goal[i])
        call("rollout", "status", "deployment/" + pair[i]["metadata"]["name"], "--timeout=180s")
    pair, after = current(call, record)
    require([layout(d) for d in pair] == (record["before"] if undo else after), "unexpected rollout state")
    if not undo:
        topology.verify(call, record["name"], record["plan"])
    mark("reverted" if undo else "expanded")


def run(call, journal, args):
    record = checkpoint.snapshot(args.state) if args.action == "status" else journal.read()
    if args.action == "plan":
        require(record is None, "use a new state directory")
        record = prepare(call, args.namespace, args.name, args.target, args.budget)
        journal.write(record)
    else:
        require(record and (record["name"], record["namespace"]) == (args.name, args.namespace),
                "missing or mismatched checkpoint")
        if args.action == "status":
            return record
        phase = record["phase"]
        if phase == "reverted":
            require(args.action == "rollback", "already reverted")
            return record
        if phase == "planned":
            require(args.action == "apply", "apply the saved plan first")
        if args.action == "rollback" or phase == "reverting":
            require(args.action != "apply", "resume rollback first")
            transition(call, journal, record, True)
        elif phase == "expanded":
            pair, after = current(call, record)
            require([layout(d) for d in pair] == after, "completed placement changed")
            topology.verify(call, args.name, record["plan"])
        else:
            require(phase in ("planned", "expanding"), "invalid operation phase")
            if phase == "planned":
                topology.recheck(call, record["plan"])
                pair, _ = current(call, record)
                require([layout(d) for d in pair] == record["before"], "stale plan")
            try:
                transition(call, journal, record, False)
            except (ValueError, OSError, KeyError, TypeError) as err:
                try:
                    transition(call, journal, record, True)
                except (ValueError, OSError, KeyError, TypeError) as recovery:
                    raise ValueError(f"expansion failed ({err}); rollback incomplete ({recovery}); resume") from None
                raise ValueError(f"expansion failed ({err}); original placement restored") from None
    return record


def main():
    parser = argparse.ArgumentParser(description=__doc__, allow_abbrev=False)
    parser.add_argument("action", choices=["plan", "apply", "resume", "rollback", "status"])
    for key in ("state", "namespace", "name"):
        parser.add_argument("--" + key, required=True)
    parser.add_argument("--kubeconfig")
    parser.add_argument("--target", type=int)
    parser.add_argument("--budget", type=int, help="available PostgreSQL connections after other workloads")
    args = parser.parse_args()
    if args.action != "status" and not args.kubeconfig:
        parser.error("explicit --kubeconfig required")
    if (args.action == "plan") != (args.target is not None and args.budget is not None) or (
            args.action != "plan" and (args.target is not None or args.budget is not None)):
        parser.error("specify --target and --budget only when planning")
    try:
        workloads.render(args.namespace, args.name, "unused")
        call = release.kubectl(args.kubeconfig, args.namespace) if args.action != "status" else None
        with (nullcontext() if args.action == "status" else checkpoint.locked(args.state)) as journal:
            result = run(call, journal, args)
            print(encode({k: result[k] for k in ("phase", "operation", "namespace", "name", "plan")}))
    except (ValueError, OSError, KeyError, TypeError) as error:
        parser.error(str(error))


if __name__ == "__main__":
    main()
