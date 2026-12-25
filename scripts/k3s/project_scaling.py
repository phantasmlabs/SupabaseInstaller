"""Bound V3 CPU scaling for REST and Functions. No instance or node lifecycle API."""
import json
import secrets
import time

import aliyun_auto as auto
from aliyun_console import read
import cluster_join
from ecs import require
import topology
import v3_pool
import workloads
from project_balance import FLOOR, _healthy


POOL = "supabase-manager.io/managed-rest-pool"
TARGET = "supabase-manager.io/scaling-target"
PLACEMENT = "supabase-manager.io/project-placement"
DEFAULT = dict(enabled=False, minReplicas=1, maxReplicas=3, cpuPercent=70, maxWorkers=0, budgetCents=0)
ROLES = ("rest", "functions")


def validate(policy):
    require(type(policy) is dict and policy.keys() == DEFAULT.keys()
            and all(type(policy[k]) is type(v) for k, v in DEFAULT.items())
            and 1 <= policy["minReplicas"] <= policy["maxReplicas"] <= 8
            and 30 <= policy["cpuPercent"] <= 90
            and policy["maxWorkers"] == policy["budgetCents"] == 0,
            "Invalid scaling policy. New instances require separate approval.")


class Controller:
    """The socket owner holds its existing mutex around all requests."""

    def __init__(self, console):
        self.args = console.args
        self.path = self.args.state/"scaling.json"
        self.binding = dict(console.binding, namespaceUID=self.args.namespace_uid)

    def request(self, req):
        state = read(self.path) if self.path.exists() else dict(binding=self.binding, policy=DEFAULT)
        require(state["binding"] == self.binding, "Project binding changed")
        validate(state["policy"])
        action = req["action"]
        if action == "scalingPlan":
            policy = {k:v for k,v in req.items() if k != "action"}
            validate(policy)
            proof = cluster_join._guard(self.args, "scalingCheck", policy=policy)
            require(isinstance(proof, str) and len(proof) == 64, "Scaling preflight failed")
            state["proof"] = proof
            state["preview"] = dict(policy, approval=secrets.token_hex(32), expires=int(time.time())+900)
            auto.save(self.path, state)
        elif action == "scalingApply":
            plan = state.get("preview")
            require(set(req) == {"action", "approval"} and plan and time.time() < plan["expires"]
                    and secrets.compare_digest(req["approval"], plan["approval"]), "Preview expired or changed")
            policy = {k:plan[k] for k in DEFAULT}
            validate(policy)
            require(cluster_join._guard(self.args, "scalingDeploy", policy=policy,
                                        proof=state["proof"]) is True, "Scaling not confirmed")
            state = dict(binding=self.binding, policy=policy)
            auto.save(self.path, state)
        else:
            require(req == {"action":"scalingStatus"}, "Unsupported scaling action")
            if state["policy"]["enabled"] and getattr(self.args,"guard_socket",None):
                minimum = cluster_join._guard(self.args,"placementMinimum")
                require(type(minimum) is int and 1 <= minimum <= state["policy"]["maxReplicas"],
                        "Missing or conflicting application autoscalers")
                if minimum != state["policy"]["minReplicas"]:
                    state = dict(binding=self.binding, policy=dict(state["policy"], minReplicas=minimum))
                    auto.save(self.path,state)
        result = dict(policy=state["policy"])
        if state.get("preview", {}).get("expires", 0) > time.time():
            result["preview"] = state["preview"]
        return result


def _manifest(args, name, deployment_uid, policy):
    return dict(apiVersion="autoscaling/v2", kind="HorizontalPodAutoscaler",
                metadata=dict(name=name, namespace=args.namespace, annotations={
                    cluster_join.OWNER: args.operation, TARGET: deployment_uid}),
                spec=dict(scaleTargetRef=dict(apiVersion="apps/v1", kind="Deployment", name=name),
                          minReplicas=policy["minReplicas"], maxReplicas=policy["maxReplicas"],
                          metrics=[dict(type="Resource", resource=dict(name="cpu", target=dict(
                              type="Utilization", averageUtilization=policy["cpuPercent"])))],
                          behavior=dict(scaleDown=dict(stabilizationWindowSeconds=300,
                              policies=[dict(type="Pods", value=1, periodSeconds=60)]),
                              scaleUp=dict(stabilizationWindowSeconds=15,
                              policies=[dict(type="Pods", value=1, periodSeconds=30)]))))


def _pool_change(obj, project, policy):
    """Only adopt the installer default on transaction-pooled V3 deployments."""
    if not policy["enabled"]:
        return None
    spec, meta = obj["spec"], obj["metadata"]
    app, = spec["template"]["spec"]["containers"]
    env = {e["name"]: e for e in app["env"]}
    if (app.get("image") != workloads.REST_IMAGE or app["name"] != "rest"
            or env.get("PGRST_DB_URI") != workloads._secret_env(project+"-api", "PGRST_DB_URI")
            or any(env.get(key, {}).get("value") != "false"
                   for key in ("PGRST_DB_PREPARED_STATEMENTS", "PGRST_DB_CHANNEL_ENABLED"))):
        return None
    current = env["PGRST_DB_POOL"]["value"]
    marker = meta["annotations"].get(POOL)
    if current != (marker or "8"):
        return None  # Operator override, including changes after our last rollout.
    target = str(v3_pool.rest_pool_per_replica(max(spec["replicas"], policy["maxReplicas"])))
    if current == target:
        return None
    require(spec["strategy"]["rollingUpdate"].get("maxUnavailable") == 0
            and app.get("readinessProbe") and not spec.get("paused"),
            "REST needs a zero-unavailable rolling update with readiness checks")
    require(_healthy(obj), "Wait for the existing REST rollout to finish")
    index = app["env"].index(env["PGRST_DB_POOL"])
    return obj, index, target


def _set_pool(call, obj, index, target, marker, dry=False):
    meta = obj["metadata"]
    ops = [dict(op="test",path="/metadata/"+k,value=meta[k]) for k in ("uid","resourceVersion")]
    ops.append(dict(op="replace",path=f"/spec/template/spec/containers/0/env/{index}/value",value=target))
    path = "/metadata/annotations/"+POOL.replace("/", "~1")
    ops.append(dict(op="remove",path=path) if marker is None else dict(op="add",path=path,value=marker))
    extra = ["--dry-run=server"] if dry else []
    return json.loads(call("patch","deployment/"+meta["name"],"--type=json","--patch-file=/dev/stdin",
                           "-o","json",*extra,body=json.dumps(ops).encode()))


def _roll_pool(call, change):
    before, index, target = change
    name = "deployment/"+before["metadata"]["name"]
    # A resourceVersion test rejects changes between validation and the patch.
    changed = _set_pool(call, before, index, target, target)

    def pinned():
        current = json.loads(call("get",name,"-o","json"))
        meta = current["metadata"]
        require(meta["uid"] == before["metadata"]["uid"] and not meta.get("deletionTimestamp")
                and current["spec"]["template"] == changed["spec"]["template"]
                and meta["annotations"].get(POOL) == target
                and meta["annotations"].get(cluster_join.OWNER) == before["metadata"]["annotations"][cluster_join.OWNER],
                "REST changed during deployment")
        return current

    try:
        call("rollout","status",name,"--timeout=42s")
        pinned()
    except Exception:
        current = pinned()
        old = before["spec"]["template"]["spec"]["containers"][0]["env"][index]["value"]
        _set_pool(call, current, index, old, before["metadata"]["annotations"].get(POOL))
        raise


def _bound(args, call, nodes, policy, changes=None):
    controllers = topology._items(call, "horizontalpodautoscalers.autoscaling")
    result = {}
    for role in ROLES:
        name = args.project + "-" + role
        obj = json.loads(call("get", "deployment/"+name, "-o", "json"))
        meta, spec = obj["metadata"], obj["spec"]
        annotations = meta.get("annotations", {})
        require(meta["name"] == name and meta["namespace"] == args.namespace
                and meta["uid"] and not meta.get("deletionTimestamp")
                and annotations.get(cluster_join.OWNER) == args.operation
                and topology.AUTOSCALE not in annotations, "Application is not managed by this project")
        if policy["enabled"]:
            pod = spec["template"]["spec"]
            require(spec["replicas"] > 0 and not spec.get("paused")
                    and all(c["resources"]["requests"]["cpu"] not in ("0", "0m", "") for c in pod["containers"]),
                    "Application stopped or CPU requests missing")
            if role == "rest":
                peak = max(spec["replicas"], policy["maxReplicas"])
                require(v3_pool.fits_rest_budget(spec, peak), "PgBouncer client budget exceeded")
            if PLACEMENT in annotations:
                hosts = json.loads(annotations[PLACEMENT])
                require(1 <= len(hosts) <= policy["minReplicas"] and all(
                    any(n["name"] == h["name"] and n["uid"] == h["uid"] and n["ip"] == h["ip"]
                        and n["ready"] for n in nodes) for h in hosts),
                    "Preserve at least one replica on every enrolled application host")
            else:
                require(any(n["name"] == pod.get("nodeName") and n["ready"] for n in nodes),
                        "Unknown application placement")
        desired = _manifest(args, name, meta["uid"], policy)
        mine = [h for h in controllers if h["metadata"]["name"] == name or
                h["spec"]["scaleTargetRef"]["name"] == name]
        require(len(mine) <= 1, "Multiple autoscalers target this application")
        current = mine[0] if mine else None
        if current:
            m = current["metadata"]
            require(m["name"] == name and m["namespace"] == args.namespace and not m.get("ownerReferences")
                    and not m.get("deletionTimestamp") and current["spec"]["scaleTargetRef"] == desired["spec"]["scaleTargetRef"]
                    and desired["metadata"]["annotations"].items() <= m.get("annotations", {}).items(),
                    "Refusing to change an unrelated autoscaler")
            if FLOOR in m["annotations"] and current["spec"]["minReplicas"] == policy["minReplicas"]:
                desired["metadata"]["annotations"][FLOOR] = m["annotations"][FLOOR]
        # HPA writes replica counts and status continuously. Pin the template and
        # policy, not these volatile fields, between preview and confirmation.
        pool = None
        if role == "rest" and changes is not None:
            change = _pool_change(obj, args.project, policy)
            if change:
                changes.append(change)
                pool = change[2]
        result[name] = (desired, current, auto.digest([spec["template"], annotations.get(PLACEMENT),
                                                       annotations.get(POOL),pool]))
    return result


def _write(call, desired, current, enable, dry):
    name = desired["metadata"]["name"]
    extra = ["--dry-run=server"] if dry else []
    if not current:
        if enable:
            reply = call("create", "-f", "-", "-o", "json", *extra, body=json.dumps(desired).encode())
            if not dry:
                return json.loads(reply)["metadata"]["uid"]
        return
    meta = current["metadata"]
    pins = {k:meta[k] for k in ("uid", "resourceVersion")}
    if not enable:
        path = "/apis/autoscaling/v2/namespaces/"+meta["namespace"]+"/horizontalpodautoscalers/"+name
        options = dict(apiVersion="v1", kind="DeleteOptions", preconditions=pins)
        # With an explicit DeleteOptions body the API can ignore query-only dryRun.
        if dry:
            options["dryRun"] = ["All"]
        call("delete", "--raw", path+("?dryRun=All" if dry else ""), "-f", "-", body=json.dumps(options).encode())
        return
    ops = [dict(op="test", path="/metadata/"+k, value=v) for k,v in pins.items()]
    ops.append(dict(op="replace", path="/spec", value=desired["spec"]))
    floor = desired["metadata"]["annotations"].get(FLOOR)
    if floor != meta["annotations"].get(FLOOR):
        path = "/metadata/annotations/"+FLOOR.replace("/", "~1")
        ops.append(dict(op="remove",path=path) if floor is None else dict(op="add",path=path,value=floor))
    call("patch", "horizontalpodautoscaler/"+name, "--type=json", "--patch-file=/dev/stdin", *extra,
         body=json.dumps(ops).encode())
    return meta["uid"]


def guard(args, call, nodes, identity, req):
    """Only project_node_guard invokes this with the verified local K3s binding."""
    deploy = req["action"] == "scalingDeploy"
    require((deploy or req["action"] == "scalingCheck") and
            set(req) == ({"action","policy","proof"} if deploy else {"action","policy"})
            and identity[0] == args.namespace_uid and identity[2] == args.operation, "Wrong scaling target")
    policy = req["policy"]
    validate(policy)
    changes = []
    objects = _bound(args, call, nodes, policy, changes)
    proof = auto.digest([identity, policy, [
        [desired, template, current and [current["metadata"]["uid"],current["metadata"]["annotations"].get(FLOOR),current["spec"]]]
        for desired, current, template in objects.values()]])
    require(not deploy or proof == req["proof"], "Workload changed since preview")
    if policy["enabled"]:
        # Never enable a controller on a cluster with no resource metrics API.
        metrics = json.loads(call("get","--raw","/apis/metrics.k8s.io/v1beta1/namespaces/"+args.namespace+"/pods"))
        require(all(any(c["name"] == role and c.get("usage",{}).get("cpu")
                        for pod in metrics["items"] if pod["metadata"]["name"].startswith(args.project+"-"+role+"-")
                        for c in pod["containers"]) for role in ROLES), "Missing project CPU samples")
    for desired, current, _ in objects.values():
        _write(call, desired, current, policy["enabled"], True)
    for obj, index, target in changes:
        _set_pool(call, obj, index, target, target, dry=True)
    if not deploy:
        return proof
    changed = []
    try:
        for name, (desired, current, _) in objects.items():
            uid = _write(call, desired, current, policy["enabled"], False)
            changed.append((name, uid))
        for change in changes:
            _roll_pool(call, change)
    except Exception:
        # Roll back acknowledged writes only. Never remove a replacement or
        # overwrite a concurrent edit while recovering a partially applied pair.
        for name, uid in reversed(changed):
            desired, before, _ = objects[name]
            if not policy["enabled"] and before is None:
                continue
            now = _bound(args, call, nodes, policy)[name][1]
            if policy["enabled"]:
                require(now and uid == now["metadata"]["uid"]
                        and all(now["spec"].get(k) == desired["spec"][k]
                                for k in ("minReplicas", "maxReplicas", "metrics")),
                        "Autoscaler changed during recovery")
            else:
                require(now is None, "Autoscaler replaced during recovery")
            restore = dict(desired, spec=before["spec"]) if before else desired
            if before:
                restore["metadata"]["annotations"].pop(FLOOR, None)
                if FLOOR in before["metadata"]["annotations"]:
                    restore["metadata"]["annotations"][FLOOR] = before["metadata"]["annotations"][FLOOR]
            _write(call, restore, now, before is not None, False)
        raise
    return True
