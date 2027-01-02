"""Lifecycle of one bound V3 application's Deployments. Never edit database or source objects."""
import hashlib
import json
import re
import secrets
import time

import cluster_join
import topology
import workloads
from project_balance import _healthy
from ssh_deploy import require

MARK = "supabase-manager.io/suspended"
RESTART = "supabase-manager.io/restart"
ROLES = ("auth", "storage", "realtime", "rest", "functions")
ALLOWED = {"running": ("stop", "restart", "clean", "delete"),
           "stopped": ("start", "clean", "delete"), "deleted": ("restore", "clean")}


def request(console, req):
    """Called under the same mutex as membership and scaling. No durable bearer tokens."""
    args = console.args
    op = req["operation"]
    if req["action"] == "lifecyclePlan":
        fields={"envoyTotal","envoyIdle"} if op=="envoyConfigure" else set()
        require(set(req) == {"action", "operation"}|fields)
        options={k:req[k] for k in fields}
        console.lifecycle_plan = None
        result = cluster_join._guard(args, "lifecycleCheck", operation=op,control=console.control,**options)
        if "pairBlocked" in result:
            require(op=="realtimePair" and set(result)=={"operation","pairBlocked"}
                    and result["operation"]==op and result["pairBlocked"] in ("cpu","memory","sample"))
            return result
        if "idleCDCBlocked" in result:
            require(op=="realtimeRepair" and set(result)=={"operation","idleCDCBlocked"}
                    and result["operation"]==op and result["idleCDCBlocked"] in ("cpu","memory","sample"))
            return result
        token = secrets.token_hex(32)
        console.lifecycle_plan = (op, token, time.monotonic()+120, result.pop("proof"),options)
        return dict(result, approval=token)
    require(req["action"] == "lifecycleApply" and
            set(req) == ({"action", "operation", "approval", "confirmation"} if op == "delete"
                         else {"action", "operation", "approval"}))
    if op == "delete":
        require(req["confirmation"] == args.project)
    plan = getattr(console, "lifecycle_plan", None)
    require(plan and plan[0] == op and time.monotonic() < plan[2]
            and secrets.compare_digest(plan[1], req["approval"]))
    console.lifecycle_plan = None
    return cluster_join._guard(args, "lifecycleDeploy", operation=op, proof=plan[3],control=console.control,**plan[4])


def inventory(args, call):
    apps, states = {}, set()
    for role in ROLES:
        name = args.project+"-"+role
        obj = json.loads(call("get", "deployment/"+name, "-o", "json"))
        meta, spec = obj["metadata"], obj["spec"]
        require(meta["name"] == name and meta["namespace"] == args.namespace and meta["uid"]
                and meta["annotations"][cluster_join.OWNER] == args.operation
                and not meta.get("deletionTimestamp") and not meta.get("ownerReferences")
                and not spec.get("paused"))
        container, = spec["template"]["spec"]["containers"]
        require(container["name"] == role)
        marker = meta["annotations"].get(MARK)
        if marker is None:
            require(spec["replicas"] > 0)
            states.add("running")
        else:
            saved = json.loads(marker)
            require(saved["state"] in ("deleted", "stopped") and saved["uid"] == meta["uid"]
                    and type(saved["count"]) is int and saved["count"] > 0 and spec["replicas"] == 0)
            states.add(saved["state"])
        apps[role] = obj
    state, = states
    return apps, state


def _pins(meta):
    return {k:meta[k] for k in ("uid", "resourceVersion")}


def _child(meta, kind, parents):
    refs = meta.get("ownerReferences", [])
    return len(refs) == 1 and refs[0].get("controller") is True and refs[0]["kind"] == kind and (
        refs[0]["name"], refs[0]["uid"]) in parents


def _artifacts(args, call, apps):
    owned = {(v["metadata"]["name"], v["metadata"]["uid"]) for v in apps.values()}
    sets = {(m["name"], m["uid"]) for rs in topology._items(call, "replicasets")
            if (m := rs["metadata"])["namespace"] == args.namespace and _child(m, "Deployment", owned)}
    targets = {}
    for pod in topology._items(call, "pods"):
        m = pod["metadata"]
        if (m["namespace"] == args.namespace and not m.get("deletionTimestamp")
                and _child(m, "ReplicaSet", sets) and pod["status"]["phase"] in ("Succeeded", "Failed")
                and re.fullmatch("[a-z0-9][a-z0-9.-]+", m["name"])):
            targets[m["name"]] = _pins(m)
    return targets


def _updates(apps, previous=None):
    """Only a catalogued pair, or the original images of the last verified update."""
    current={}
    for role,pair in workloads.APP_PAIRS.items():
        spec=apps[role]["spec"]["template"]["spec"]
        app,=spec["containers"]
        require(app["name"]==role and app["image"] in pair and app["imagePullPolicy"]=="Never"
                and not spec.get("initContainers") and not spec.get("ephemeralContainers"),
                "unsupported application runtime")
        current[role]=app["image"]
    if previous is not None:
        require(previous["phase"]=="complete" and current==previous["to"] and current.keys()==previous["from"].keys(),
                "no matching application revision")
        wanted=previous["from"]
        require(all(wanted[k] in workloads.APP_PAIRS[k] for k in current),"unknown rollback image")
        return {k:wanted[k] for k in reversed(current) if wanted[k]!=current[k]}
    return {k:pair[1] for k,pair in workloads.APP_PAIRS.items() if current[k]!=pair[1]}


def _patch(call, obj, ops, dry=False):
    m = obj["metadata"]
    tests = [dict(op="test", path="/metadata/"+k, value=v) for k,v in _pins(m).items()]
    return json.loads(call("patch", "deployment/"+m["name"], "--type=json", "--patch-file=/dev/stdin",
                           "-o", "json", *(["--dry-run=server"] if dry else []),
                           body=json.dumps(tests+ops).encode()))


def _changes(obj, op, target, nonce):
    meta, spec = obj["metadata"], obj["spec"]
    if op == "restart":
        annotations = spec["template"]["metadata"].get("annotations", {})
        return [dict(op="add", path="/spec/template/metadata/annotations", value={**annotations, RESTART:nonce})]
    if op == "update":
        return [dict(op="replace", path="/spec/template/spec/containers/0/image", value=target)]
    key = "/metadata/annotations/"+MARK.replace("/", "~1")
    saved = json.loads(meta["annotations"][MARK]) if MARK in meta["annotations"] else dict(
        count=spec["replicas"], uid=meta["uid"])
    if op in ("start", "restore"):
        return [dict(op="remove", path=key), dict(op="replace", path="/spec/replicas", value=saved["count"])]
    saved["state"] = "stopped" if op == "stop" else "deleted"
    return [dict(op="add", path=key, value=json.dumps(saved)), dict(op="replace", path="/spec/replicas", value=0)]


def _revision(obj):
    m = obj["metadata"]
    return [obj["spec"], {k:m.get(k) for k in ("name","namespace","uid","generation","labels",
                                             "annotations","ownerReferences","deletionTimestamp")}]


def _current(call, expected):
    # Status-only updates are frequent during sequential rollouts. Pin the fresh RV
    # only after proving that the identity, revision and complete spec still match.
    obj = json.loads(call("get", "deployment/"+expected["metadata"]["name"], "-o", "json"))
    require(_revision(obj) == _revision(expected))
    return obj


def _roll(call, changes, *, recheck=None,receipt=None,verify=None):
    applied = []
    try:
        for obj, ops in changes:
            if recheck:
                recheck()
            current=_current(call,obj)
            if receipt:
                receipt(current,None,False)
            after = _patch(call, current, ops)
            if receipt:
                receipt(current,after,False)
            applied.append((obj, after))
            call("rollout", "status", "deployment/"+obj["metadata"]["name"], "--timeout=90s")
            if verify:
                verify(after)
    except Exception:
        # Roll back only our own revision, never overwrite a concurrent edit.
        for before, after in reversed(applied):
            if recheck:
                recheck()
            name = before["metadata"]["name"]
            live = json.loads(call("get", "deployment/"+name, "-o", "json"))
            def annotations(obj):
                return {k:v for k,v in obj["metadata"]["annotations"].items()
                        if k != "deployment.kubernetes.io/revision"}
            require(live["metadata"]["uid"] == after["metadata"]["uid"]
                    and live["metadata"]["generation"]==after["metadata"]["generation"]
                    and live["metadata"].get("labels")==after["metadata"].get("labels")
                    and live["metadata"].get("ownerReferences")==after["metadata"].get("ownerReferences")
                    and not live["metadata"].get("deletionTimestamp")
                    and annotations(live) == annotations(after) and live["spec"] == after["spec"])
            undo = [dict(op="replace", path="/spec", value=before["spec"])]
            if annotations(before) != annotations(after):
                key = "/metadata/annotations/"+MARK.replace("/", "~1")
                undo.append(dict(op="add", path=key, value=annotations(before)[MARK])
                            if MARK in annotations(before) else dict(op="remove", path=key))
            if receipt:
                receipt(live,None,True)
            restored=_patch(call, live, undo)
            if receipt:
                receipt(live,restored,True)
            if recheck:
                call("rollout","status","deployment/"+name,"--timeout=90s")
            if verify:
                verify(restored)
        raise


def guard(args, call, identity, req):
    require(identity[0] == args.namespace_uid and identity[2] == args.operation)
    apps, state = inventory(args, call)
    if req == {"action":"lifecycleStatus"}:
        return state
    deploy = req["action"] == "lifecycleDeploy"
    require(set(req) == ({"action","operation","proof"} if deploy else {"action","operation"})
            and req["action"] in ("lifecycleCheck","lifecycleDeploy"))
    op = req["operation"]
    require(op in ALLOWED[state])
    if op != "clean":
        require("supabase-manager.io/realtime-pair" not in
                apps["realtime"]["spec"]["template"]["metadata"].get("annotations",{}),
                "Realtime maintenance required")
        require(all(topology.AUTOSCALE not in o["metadata"]["annotations"] for o in apps.values()))
        names = {o["metadata"]["name"] for o in apps.values()}
        require(not any(h["spec"]["scaleTargetRef"]["name"] in names for h in topology._items(call,"hpa")))
        require(all(_healthy(o) if state == "running" else not o.get("status",{}).get("replicas")
                    for o in apps.values()))
    pods = _artifacts(args, call, apps) if op == "clean" else {}
    pins = {role:_revision(o) for role,o in apps.items()}
    proof = hashlib.sha256(json.dumps([args.cluster, args.project, identity, op, pins, pods],
                                      sort_keys=True).encode()).hexdigest()
    if deploy:
        require(secrets.compare_digest(req["proof"], proof))
    changes = [] if op=="clean" else [(obj,_changes(obj,op,None,proof)) for obj in apps.values()]
    for obj, ops in changes:
        _patch(call, _current(call, obj), ops, dry=True)
    if deploy:
        for name, pins in pods.items():
            path = "/api/v1/namespaces/"+args.namespace+"/pods/"+name
            options = dict(apiVersion="v1", kind="DeleteOptions", preconditions=pins)
            call("delete", "--raw", path, "-f", "-", body=json.dumps(options).encode())
    result = dict(operation=op, count=len(pods)+len(changes))
    if not deploy:
        return dict(result, proof=proof)
    _roll(call, changes)
    return result
