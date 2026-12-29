"""Opt in to per-application Prometheus scaling. KEDA exclusively owns both HPAs."""
import argparse
import json
import math
from pathlib import Path
import sys
import time
from urllib.parse import urlencode

sys.path.insert(0, str(Path(__file__).resolve().parent))
import metrics
import release
import scaling
import topology

KEY = topology.AUTOSCALE


def require(ok, reason):
    if not ok:
        raise ValueError(reason)


def get(call, ref):
    obj = json.loads(call("get", ref, "-o", "json"))
    require(not obj["metadata"].get("deletionTimestamp"), "terminating resource: " + ref)
    return obj


def patch(call, ref, obj, changes):
    conditions = [{"op": "test", "path": "/metadata/" + k, "value": obj["metadata"][k]}
                  for k in ("uid", "resourceVersion")]
    call("patch", ref, "--type=json", "--patch-file=/dev/stdin",
         body=json.dumps(conditions + changes).encode())


def apply(call, manifest):
    raw = json.dumps(manifest).encode()
    cmd = ("apply", "--server-side", "--field-manager=sbi-autoscale", "-f", "-")
    call(*cmd, "--dry-run=server", body=raw)
    call(*cmd, body=raw)


def wait(check, seconds=90):
    end = time.monotonic() + seconds
    while True:
        try:
            return check()
        except ValueError:
            if time.monotonic() >= end:
                raise
            time.sleep(3)


def signals(call, ns, name):
    values = {}
    for role in metrics.PORTS:
        path = f"/api/v1/namespaces/{ns}/services/http:{name}-prometheus:9090/proxy/api/v1/query?"
        response = json.loads(call("get", "--raw", path + urlencode({"query": metrics.query(name, role)})))
        result = response["data"]["result"]
        require(len(result) == 1, "missing or ambiguous " + role + " signal")
        rate = float(result[0]["value"][1])
        require(math.isfinite(rate) and rate >= 0, "invalid RPS")
        values[role] = round(rate, 3)
    return values


def labels(name, role):
    return {topology.INSTANCE: name, topology.COMPONENT: role, topology.MANAGER: "supabase-manager"}


def binding(call, name, role):
    target = name + "-" + role
    dep = get(call, "deployment/" + target)
    svc = get(call, "service/" + target)
    direct, proxy = labels(name, role), metrics.selector(name)
    for obj in (dep, svc):
        require(direct.items() <= obj["metadata"]["labels"].items(), "foreign workload: " + target)
    spec = svc["spec"]
    port = metrics.PORTS[role]
    require(spec["type"] == "ClusterIP" and not spec.get("externalIPs") and len(spec["ports"]) == 1
            and spec["ports"][0]["port"] == port and dep["spec"]["selector"] == {"matchLabels": direct},
            "unexpected private service: " + target)
    route = (spec["selector"], spec["ports"][0]["targetPort"])
    owner = dep["metadata"].get("annotations", {}).get(KEY)
    require(route == (direct, "http") or (owner and route == (proxy, port)), "foreign routing: " + target)
    if owner is not None:
        require(owner == svc["metadata"]["uid"], "service identity changed: " + target)
    return dep, svc, bool(owner), route == (proxy, port)


def claim(call, name, role, enable):
    dep, svc, owned, routed = binding(call, name, role)
    if owned != enable:
        require(not routed, "restore direct Service routing before unlocking")
        op = {"op": "remove", "path": "/metadata/annotations/" + KEY.replace("/", "~1")}
        if enable:
            op.update(op="add", value=svc["metadata"]["uid"])
        patch(call, "deployment/" + name + "-" + role, dep, [op])


def route(call, name, role, enable):
    _, svc, owned, routed = binding(call, name, role)
    if routed != enable:
        require(owned, "missing workload lock")
        patch(call, "service/" + name + "-" + role, svc, [
            {"op": "replace", "path": "/spec/selector",
             "value": metrics.selector(name) if enable else labels(name, role)},
            {"op": "replace", "path": "/spec/ports/0/targetPort",
             "value": metrics.PORTS[role] if enable else "http"}])


def enable(call, ns, name, policy):
    scaling.preflight(call, policy)
    for role in metrics.PORTS:
        binding(call, name, role)
    monitoring = metrics.render(ns, name)
    for item in monitoring["items"]:
        meta = item["metadata"]
        ref = item["kind"].lower() + "/" + meta["name"]
        raw = call("get", ref, "--ignore-not-found", "-o", "json")
        if raw:
            old = json.loads(raw)
            require(meta["labels"].items() <= old["metadata"].get("labels", {}).items()
                    and not old["metadata"].get("deletionTimestamp"), "foreign monitoring resource: " + ref)
    apply(call, monitoring)
    for suffix in ("meter", "prometheus"):
        call("rollout", "status", "deployment/" + name + "-" + suffix, "--timeout=180s")
    wait(lambda: signals(call, ns, name))
    scaling.preflight(call, policy)
    for role in metrics.PORTS:
        claim(call, name, role, True)
    # After an interrupted change, enable and disable both accept a partially
    # switched pair. Never release the lock while an HPA may still be active.
    apply(call, policy)
    wait(lambda: scaling.controllers(call, ns, name, ready=True))
    for role in metrics.PORTS:
        route(call, name, role, True)


def disable(call, ns, name):
    owned = scaling.controllers(call, ns, name)
    for role in metrics.PORTS:
        _, _, claimed, _ = binding(call, name, role)
        require(name + "-" + role not in owned or claimed, "unclaimed controller")
    for role in metrics.PORTS:
        route(call, name, role, False)
    for target in owned:
        call("delete", "scaledobject.keda.sh/" + target, "--wait=true", "--timeout=35s")
    wait(lambda: require(not scaling.controllers(call, ns, name), "waiting for HPA cleanup"))
    for role in metrics.PORTS:
        call("rollout", "status", "deployment/" + name + "-" + role, "--timeout=180s")
        claim(call, name, role, False)


def status(call, ns, name):
    result = {"controllers": scaling.controllers(call, ns, name)}
    for role in metrics.PORTS:
        dep, _, owned, routed = binding(call, name, role)
        result[role] = dict(desired=dep["spec"]["replicas"], ready=dep.get("status", {}).get("readyReplicas", 0),
                            locked=owned, metered=routed)
    if result["controllers"]:
        try:
            result["rps"] = signals(call, ns, name)
        except ValueError:
            result["rps"] = None
    return result


def main():
    parser = argparse.ArgumentParser(description=__doc__, allow_abbrev=False)
    parser.add_argument("action", choices=["enable", "status", "disable"])
    for flag in ("kubeconfig", "namespace", "name"):
        parser.add_argument("--" + flag, required=True)
    for flag in ("pool", "budget", "rest-min", "rest-max", "rest-rps", "functions-min", "functions-max",
                 "functions-rps", "stabilization"):
        parser.add_argument("--" + flag, type=int, default=argparse.SUPPRESS)
    args = vars(parser.parse_args())
    action, ns, name = args.pop("action"), args.pop("namespace"), args.pop("name")
    try:
        call = release.kubectl(args.pop("kubeconfig"), ns)
        if action == "enable":
            require("pool" in args and "budget" in args, "specify --pool and --budget")
            enable(call, ns, name, scaling.render(ns, name, **args))
        elif args:
            parser.error("policy flags are for enable only")
        elif action == "disable":
            disable(call, ns, name)
        print(json.dumps(status(call, ns, name), sort_keys=True))
    except (ValueError, OSError, TypeError, KeyError) as error:
        parser.error(str(error))


if __name__ == "__main__":
    main()
