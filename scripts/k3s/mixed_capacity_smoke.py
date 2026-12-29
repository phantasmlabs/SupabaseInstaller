"""Opt-in nested K3s lab. Measure the Docker host cgroups, not the enclosing VM."""
import json
from pathlib import Path
import sys
import time

sys.path.insert(0, str(Path(__file__).resolve().parent))
import p8_control as lab
import starter_manager_smoke
import v3_smoke
from compute import require


def measure(node):
    def read():
        vals = lab.docker("exec",node,"sh","-ec","""
cd /sys/fs/cgroup
cat memory.max memory.current
awk '$1=="inactive_file" {print $2}' memory.stat
cat cpu.max
awk '$1=="usage_usec" {print $2}' cpu.stat
awk '$1=="oom_kill" {print $2}' memory.events
""")
        return list(map(int,vals.split()))
    start = time.monotonic()
    old = read()
    time.sleep(1)
    limit,current,inactive,quota,period,used,killed = read()
    cpu = (used-old[5]) / (time.monotonic()-start) / 1e6
    free = (limit-current+inactive)>>20
    print(node, quota/period, "cores", limit>>20,"MiB",free,"MiB free",round(cpu,2),"cores used",flush=True)
    require(killed==0, "OOM kill")
    return quota/period, cpu, free


def observe(stage,call,args,record):
    import mixed_capacity
    a = args.database_node
    b, w = args.replica_node
    if stage=="pair":
        policy=mixed_capacity.Policy()
        real=lambda obj: measure(obj["metadata"]["name"])
        roles = mixed_capacity.tick(call,record,policy,sample=real)
        require(set(roles)=={"auth","storage"}, "insufficient headroom")
    else:
        measure(w)
    import v3_dual_smoke
    import v3_manager_snapshot
    from types import SimpleNamespace
    for role in ("auth","storage"):
        call("rollout","status","deployment/shop-"+role,"--timeout=120s")
    args.session=v3_dual_smoke.verify(call,args,record,getattr(args,"session",None))
    scope=SimpleNamespace(namespace=args.namespace,project=args.name,operation=record["operation"])
    inventory=v3_manager_snapshot.live_workloads(call,scope)
    for node in (a,b):
        print("Manager",node,sorted(inventory[node]),flush=True)
        for role in ("auth","storage","postgres","pgbouncer","db-metrics"):
            require(inventory[node][role]["ready"]==1,"incorrect inventory "+role)
    def endpoints(role):
        data=json.loads(call("get","endpoints/shop-"+role,"-o","json"))
        return [a["nodeName"] for s in data["subsets"] for a in s["addresses"]]
    for role in ("auth","storage"):
        require(sorted(endpoints(role))==sorted([a,b]),"missing dual endpoints")
    require(endpoints("realtime")==[b if stage=="promoted" else a],"wrong realtime seat")
    pods=json.loads(call("get","pods","-o","json"))["items"]
    pools=[p["spec"]["nodeName"] for p in pods if not p["metadata"].get("deletionTimestamp")
           and any(c["name"]=="pgbouncer" and c["ready"] for c in p["status"].get("containerStatuses",[]))]
    require(sorted(pools)==sorted([a,b]),"missing pools")
    print(stage,"Auth/Storage and PgBouncer on both nodes, Realtime",endpoints("realtime"),flush=True)
    measure(b)
    if stage=="pair":
        # Exercise the production rollouts with deterministic pressure readings.
        def pressure(obj):
            return 2, (1.95 if obj["metadata"]["name"]==b else .2), 900
        for expected in (["auth","storage"],["auth"]):
            require(mixed_capacity.tick(call,record,policy,sample=pressure)==expected,"unexpected pressure plan")
        require(endpoints("storage")==[a],"failed to drain secondary Storage")
        require(mixed_capacity.tick(call,record,policy,sample=real)==["auth"],"missed cooldown")
        policy.blocked_until=0
        require(mixed_capacity.tick(call,record,policy,sample=real)==["auth","storage"],"failed to recover")
        print("Injected pressure, real Storage scale-in, cooldown and recovery passed",flush=True)


def run(call,args,journal,join):
    starter_manager_smoke.verify(call,args,journal,join,observe=observe)


if __name__=="__main__":
    v3_smoke.run(run,evolving=True,starter=True,mixed_mib=2048,witness_mib=1024,witness_cpus=1,
                 version=lab.NEW,ssh_hosts={})
