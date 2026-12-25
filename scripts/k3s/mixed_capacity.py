"""Independent, fail-closed placement loop. Never hold the database controller lock."""
import json
from datetime import datetime, timezone
import os
from pathlib import Path
import sys
import time
import math
import topology

sys.path.insert(0,str(Path(__file__).resolve().parent))
import capacity
import starter_evolve
import v3_dual
from compute import require


class Policy:
    def __init__(self, fixed=None):
        self.fixed = {} if fixed is None else fixed
        require(isinstance(self.fixed,dict) and self.fixed.keys() <= v3_dual.LIMITS.keys()
                and all(type(n) is int and n in (1,2) for n in self.fixed.values()),
                "invalid mixed replica policy")
        self.reason = "initializing"
        self.blocked_until = 0
        self.hot = 0

    def plan(self, active, readings, now):
        require(len(readings)==2 and all(cores>0 and used>=0 and free>=0 for cores,used,free in readings), "invalid capacity sample")
        require(active <= v3_dual.LIMITS.keys() and all(type(v) in (int,float) and math.isfinite(v)
                for row in readings for v in row), "invalid capacity sample")
        forced = {role for role,n in self.fixed.items() if n==2}
        single = set(self.fixed)-forced
        allowed = set(v3_dual.LIMITS)-single
        free = min(x[2] for x in readings)-384
        reserve = sum(v3_dual.LIMITS[r][2] for r in forced-active)
        self.reason = "capacity available"
        hot = readings[1][1] >= readings[1][0]*.90 or readings[1][2] < 320
        self.hot = self.hot + 1 if hot else 0
        if forced-active:
            require(free>=reserve and now>=self.blocked_until and not hot and
                    all(used<=cores*.75 for cores,used,_ in readings),
                    "fixed replicas exceed headroom or cooldown")
        if single & active:
            require(readings[0][2]>=384+256 and readings[0][1]<=readings[0][0]*.9,
                    "single seat lacks rollout capacity")
        active = (active-single) | forced
        free -= reserve
        if readings[1][2]<192 or self.hot>=2:
            self.blocked_until=now+120
            self.hot=0
            self.reason = "secondary pressure; fixed seats retained" if forced else "secondary pressure"
            candidates = active-forced
            return forced if readings[1][2]<192 else active-({"storage"} if "storage" in candidates else candidates)
        if hot or now<self.blocked_until or readings[1][1]>readings[1][0]*.75:
            self.reason = "cooldown" if now<self.blocked_until else "secondary load"
            return active
        chosen=set(active)
        for role,(_,_,limit) in v3_dual.LIMITS.items():
            if role in allowed-active and free>=limit:
                chosen.add(role)
                free-=limit
        if chosen!=allowed:
            self.reason = "insufficient memory headroom"
        return chosen


def read(call,obj):
    name=obj["metadata"]["name"]
    status=obj["status"]
    raw=json.loads(call("get","--raw=/api/v1/nodes/"+name+"/proxy/stats/summary",timeout=7))["node"]
    require(raw["nodeName"]==name, "node binding changed")
    for key in ("cpu","memory"):
        measured=datetime.fromisoformat(raw[key]["time"].replace("Z","+00:00"))
        age=(datetime.now(timezone.utc)-measured).total_seconds()
        require(-5<=age<=45,"stale resource sample")
    cpu=capacity._quantity(status["capacity"]["cpu"],"cpu")
    available=raw["memory"]["availableBytes"]
    usage=raw["cpu"]["usageNanoCores"]
    require(type(available) is int and type(usage) is int and
            0<=available<=capacity._quantity(status["capacity"]["memory"],"memory") and usage>=0,
            "invalid usage")
    free=available>>20
    if any(c["type"] in ("MemoryPressure","DiskPressure","PIDPressure") and c["status"]!="False"
           for c in status["conditions"]):
        free=0
    return cpu,usage/1e9,free


def configured(raw,operation):
    if raw is None:
        return Policy()
    def unique(pairs):
        require(len(pairs)==len(dict(pairs)), "duplicate policy key")
        return dict(pairs)
    data = json.loads(raw,object_pairs_hook=unique)
    require(isinstance(data,dict) and set(data)=={"operation","replicas"} and data["operation"]==operation
            and isinstance(data["replicas"],dict), "policy binding mismatch")
    return Policy(data["replicas"])


def exclusive(call,record):
    targets = {record["name"]+"-"+r for r in (*v3_dual.LIMITS,"realtime")}
    for hpa in topology._items(call,"horizontalpodautoscalers.autoscaling"):
        target = hpa["spec"]["scaleTargetRef"]
        require(target["kind"].lower()!="deployment" or target["name"] not in targets,
                "conflicting application autoscaler")


def unchanged(before,pair):
    require(pair is not None,"controller busy or topology unavailable")
    _,after=pair
    for key in ("identity","operation","keysUID","name","namespace"):
        require(before[key]==after[key],"placement identity changed")
    old,new=(r["database"]["failover"] for r in (before,after))
    require(not after.get("migration") and not new.get("failures") and
            all(old[k]==new[k] for k in ("phase","generation","uid","serviceUID","selector","anchor","followers",
                                           "receiverNames","primary")), "controller transition")


def tick(call,record,policy,sample=None,*,refresh=None):
    layout=record["identity"]
    if layout.get("starterRole")!="mixed" or record["database"]["failover"]["phase"]!="watch":
        policy.reason = "not a stable mixed pair"
        return None
    exclusive(call,record)
    nodes=starter_evolve.checked_voters(call,layout,record["operation"],allow_pair=True)
    if layout["witness"]:
        starter_evolve.live_witness(call,layout)
    readings=[]
    for n in (layout["db"],layout["replicas"][0]):
        obj=nodes[n["name"]][1]
        readings.append(sample(obj) if sample else read(call,obj))
    active=set()
    bound={}
    for role in v3_dual.LIMITS:
        obj=v3_dual.owned(call,record,"deployment",record["name"]+"-"+role)
        v3_dual.check_placement(record,obj,role)
        bound[role]=(obj["metadata"]["uid"],obj["spec"])
        if obj["spec"]["replicas"]==2:
            active.add(role)
    desired=policy.plan(active,readings,time.monotonic())
    if desired!=active:
        def guard():
            import v3_recovery
            v3_recovery.source(call,record)
            exclusive(call,record)
            if refresh:
                unchanged(record,refresh())
        return v3_dual.reconcile(call,record,desired,bound=bound,guard=guard)
    return sorted(active)


def current(args):
    import checkpoint
    import cluster_join
    import project_starter
    import starter_controller
    root=checkpoint.snapshot(project_starter._state(args))
    project_starter._bound(args,root)
    evolution=root.get("evolution",{})
    if evolution.get("phase")!="complete" or evolution["ha"]["identity"].get("starterRole")!="mixed":
        return None
    call,_,_=cluster_join._cluster(args)
    record=evolution["ha"]
    if root.get("pairedController"):
        member=starter_controller.Member(call,root["pairedController"],record["identity"]["db"]["name"])
        member._load()
        if member.state["busy"]:
            return None
        record=member.state["record"]
    require((record["namespace"],record["name"],record["operation"],record["identity"]["namespaceUID"])==
            (args.namespace,args.project,args.operation,args.namespace_uid),"mixed project changed")
    return call,record


def watch(project):
    import checkpoint
    import project_starter
    from types import SimpleNamespace
    args=SimpleNamespace(kubeconfig="/etc/rancher/k3s/k3s.yaml",**{
        k:os.environ["SBI_JOIN_"+k.upper()] for k in
        ("cluster","namespace","namespace_uid","operation","project","server")})
    require(args.project==project,"wrong mixed project")
    policy=configured(os.environ.get("SBI_MIXED_REPLICAS"),args.operation)
    previous=None
    while True:
        try:
            with checkpoint.runtime_reader(project_starter._state(args)):
                pair=current(args)
                result=tick(*pair,policy,refresh=lambda:current(args)) if pair else None
            result=(result,policy.reason if pair else "controller busy or topology unavailable")
            if result!=previous:
                print("Mixed dual services",result,flush=True)
            previous=result
            time.sleep(20)
        except Exception as error:
            policy.hot=0
            reason = str(error) if type(error) is ValueError and str(error) in (
                "fixed replicas exceed headroom or cooldown","single seat lacks rollout capacity",
                "conflicting application autoscaler","stale resource sample","JWT or database CA mismatch",
                "synchronous peer unavailable","application rollout pending","custom resource or pool policy",
                "application changed during placement","controller transition","placement identity changed",
                "controller busy or topology unavailable","conflicting application controller") else type(error).__name__
            print("Placement deferred",reason,flush=True)
            time.sleep(45)


if __name__=="__main__":
    watch(sys.argv[1])
