"""Withdraw a project worker. The caller stops only the pinned agent between drain and finish."""
import json
import time

import cluster_join as join
import compute_nodes as compute
import project_balance as balance
import topology
from ssh_deploy import require


def _owner(args, worker, idle=False):
    prefix = "idle/" if idle else "project/"
    return prefix+args.operation+"/"+compute._binding(args.namespace, args.project, worker["uid"])


def _idle(args,worker,obj):
    return obj["metadata"].get("annotations",{}).get(compute.MARK)==_owner(args,worker,True)


def _marked(args,worker,obj):
    return compute._marked(obj,_owner(args,worker,_idle(args,worker,obj)))


def _dependencies(call,args,worker,pair):
    # Catch inactive deployments as well: they may rely on this host later.
    managed = {obj["metadata"]["uid"] for obj,_ in pair.values()}
    name = worker["name"]
    for kind in ("deployments","statefulsets"):
        for item in topology._items(call,kind,"--all-namespaces"):
            if kind=="deployments" and item["metadata"]["uid"] in managed:
                continue
            pod = item["spec"]["template"]["spec"]
            require(name!=pod.get("nodeName") and name not in json.dumps(pod.get("affinity",{}))
                    and name not in pod.get("nodeSelector",{}).values()
                    and name not in json.dumps(item["metadata"].get("annotations",{})),
                    "Other workload bound to this worker")


def _pin(call, args, worker, *, offline=False):
    require(worker["uid"] and worker["ip"] != args.server, "Protected or unpinned node")
    item, obj = compute._pin(call, worker["name"], worker["ip"], worker["uid"], released=offline)
    require(obj and obj["metadata"]["labels"].get(join.ROLE,"worker")=="worker"
            and obj["metadata"]["labels"].get(join.PROJECT) == args.operation
            and obj["metadata"]["labels"].get(topology.HOST) == worker["name"]
            and not obj["metadata"].get("deletionTimestamp"), "Worker ownership changed")
    return item, obj


def _seat(worker):
    return {k:worker[k] for k in ("name", "uid", "ip")}


def _check(args, worker):
    call, _, _ = join._cluster(args)
    item, obj = _pin(call, args, worker)
    parked = _marked(args,worker,obj)
    require(parked or item["schedulable"], "Worker not schedulable")
    _, pair, seats = balance._inspect(args, _seat(worker) if parked else None)
    require(seats[0]["ip"] == args.server,
            "Worker outside project placement")
    _dependencies(call,args,worker,pair)
    balance._budget(pair,len(seats))
    stable, pods = compute._inspect(call, args.namespace, args.project, obj)
    require(stable and (parked or all(not p["metadata"].get("deletionTimestamp") for p in pods)),
            "Wait for rollouts to finish")
    idle = _idle(args,worker,obj) if parked else _seat(worker) not in seats[1:]
    require(not idle or not pods,"Unmanaged worker placement")
    return call, pair, [s for s in seats if s != _seat(worker)], parked, idle


def preflight(args, worker):
    _check(args, worker)
    return True


def _excluded(args, worker):
    call, _, seats = balance._inspect(args)
    require(seats[0]["ip"] == args.server and all(
        s["name"] != worker["name"] and s["ip"] != worker["ip"] and s["uid"] != worker["uid"]
        for s in seats), "Worker still serving traffic")
    return call


def _empty(call, args, worker):
    _, obj = _pin(call, args, worker, offline=True)
    require(_marked(args,worker,obj), "Cordon changed")
    stable, pods = compute._inspect(call, args.namespace, args.project, obj)
    return stable and not pods


def _park(call,args,worker,paused,idle=False):
    _, obj = _pin(call, args, worker)
    owner = _owner(args,worker,idle)
    require(compute._marked(obj, owner) != paused and compute._eligible(obj),
            "Unexpected cordon or scheduling restrictions")
    compute._set(call,obj,owner,paused)


def _move(call,args,role,pair,layout,changed):
    previous, hpa = pair[role]
    obj = balance._get(call,args,"deployment",role)
    require(balance._unchanged(obj,previous,hpa),"Concurrent application release")
    if hpa:
        balance._floor(call,args,role,hpa,hpa["spec"].get("minReplicas",1))
    balance._nodes(call,args,layout)
    annotation = obj["metadata"]["annotations"].get(balance.MARK)
    src = json.loads(annotation) if annotation else [layout[0]]
    if src != layout:
        # Preserve current scale, including HPA decisions. The rolling update
        # migrates the replicas without using eviction or forced pod deletion.
        updated = balance._patch(call,obj,layout,None)
        changed[role] = updated, src
        balance._wait(call,args,role,updated,layout)


def rollback(args, worker):
    call, pair, seats, parked, idle = _check(args, worker)
    require(parked, "Not a pending withdrawal")
    _park(call,args,worker,False,idle)
    if idle:
        return True
    restored = seats + [_seat(worker)]
    try:
        for role in balance.ROLES:
            _move(call,args,role,pair,restored,{})
        balance._inspect(args)
    except Exception:
        _park(call,args,worker,True,idle)
        raise
    return True


def drain(args, worker):
    call, pair, seats, parked, idle = _check(args,worker)
    if not parked:
        _park(call,args,worker,True,idle)
    changed = {}
    try:
        for role in balance.ROLES:
            _, obj = _pin(call,args,worker)
            require(_marked(args,worker,obj), "Cordon changed")
            _move(call,args,role,pair,seats,changed)
        deadline = time.monotonic()+90
        while not _empty(call,args,worker):
            require(time.monotonic()<deadline, "Worker still draining")
            time.sleep(2)
        _excluded(args,worker)
        return True
    except Exception:
        if parked:
            # This is a resumed withdrawal. Keep the original cordon and
            # prior progress so retry can continue from either role.
            raise
        _park(call,args,worker,False,idle)
        errors = []
        for role in reversed(changed):
            try:
                previous, src = changed[role]
                obj = balance._get(call,args,"deployment",role)
                require(balance._unchanged(obj,previous,pair[role][1]),"Replaced application")
                reverted = balance._patch(call,obj,src,None)
                balance._wait(call,args,role,reverted,src)
            except Exception:
                errors.append(role)
        if errors:
            _park(call,args,worker,True,idle)
            raise ValueError("Reconcile application placement: "+",".join(errors))
        raise


def finish(args, worker):
    call, _, _ = join._cluster(args)
    deadline = time.monotonic()+90
    while True:
        _, obj = _pin(call,args,worker,offline=True)
        require(_marked(args,worker,obj), "Cordon changed")
        if any(c["type"]=="Ready" and c["status"]=="Unknown"
               for c in obj["status"].get("conditions",[])):
            break
        require(time.monotonic()<deadline,"Agent still reporting")
        time.sleep(3)
    call = _excluded(args,worker)
    require(_empty(call,args,worker),"Worker no longer empty")
    _, obj = _pin(call,args,worker,offline=True)
    require(_marked(args,worker,obj) and any(
        c["type"]=="Ready" and c["status"]=="Unknown" for c in obj["status"]["conditions"]),
        "Agent restarted or cordon changed")
    return join.forget_released(call,args,dict(action="forgetReleased",node=worker["name"],
                                              host=worker["ip"],uid=worker["uid"]),
                                expected=obj["metadata"]["resourceVersion"])
