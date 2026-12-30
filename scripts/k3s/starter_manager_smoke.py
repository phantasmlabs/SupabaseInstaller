"""V3 single to starter, no external servers or host kubeconfig."""
import argparse
import json
import sys
import time
from itertools import product
from pathlib import Path

sys.path.insert(0, str(Path(__file__).resolve().parent))
import core_pg
import p8_control as lab
import v3_smoke
from compute import require


def verify(call, args, journal, join, *, pause_witness=False, observe=None, faults=None):
    def sql(name, query):
        return core_pg.sql(call, name, "supabase_admin", query)
    b, w = args.replica_node
    def sample(stage):
        stats=lab.docker("exec",b,"sh","-ec","""
cd /sys/fs/cgroup
cat memory.max memory.peak memory.current
awk '$1=="inactive_file" || $1=="anon" {print $2}' memory.stat
awk '$1=="oom" || $1=="oom_kill" {print $2}' memory.events
if [ -s /run/working-set ]; then sort -rn /run/working-set | head -1; else echo 0; fi
""")
        limit,peak,current,anon,inactive,oom,killed,high=map(int,stats.split())
        print(stage,"MiB",dict(limit=limit>>20,peak=peak>>20,working=(current-inactive)>>20,
                                 anon=anon>>20,workingPeak=high,oom=oom,kills=killed),flush=True)
        require(not oom and not killed, "out of memory")
    def traffic(expected):
        count = 1 if faults else 20
        pods=json.loads(call("get","pods","-o","json"))["items"]
        for node,role in product((args.database_node,b),("rest","functions")):
            pod,=[p for p in pods if p["metadata"]["name"].startswith("shop-"+role+"-")
                  and p["spec"]["nodeName"]==node and not p["metadata"].get("deletionTimestamp")]
            url="http://"+pod["status"]["podIP"]+(":3000/starter_orders?order=id.desc&limit=1" if role=="rest" else ":9000/health")
            body=lab.docker("exec",args.database_node,"sh","-ec",
                            'for i in $(seq 1 "$2");do wget -q -T 5 -O- "$1"; echo; done',"check",url,str(count))
            replies=body.strip().splitlines()
            require(len(replies)==count and all((json.loads(x)==[{"id":expected}] if role=="rest" else x=="ok")
                                             for x in replies), "mixed endpoint mismatch: "+node+"/"+role)
        print("REST and Functions verified on A and B, latest order",expected,flush=True)
    def orders(name,expected,standby=False):
        # The primary key is unique. Check the complete 1..N range, including
        # after the former primary has rejoined as a replica.
        query="SELECT count(*), min(id), max(id) FROM starter_orders"
        if standby:
            query+=" WHERE pg_is_in_recovery()"
        return sql(name,query)==f"{expected}|1|{expected}"
    sql("shop-pg", "CREATE TABLE starter_orders(id int PRIMARY KEY); INSERT INTO starter_orders SELECT generate_series(1,100); GRANT SELECT ON starter_orders TO anon; NOTIFY pgrst,'reload schema'")
    join("mixed")
    if faults:
        # etcd membership has just changed. Only poll a read-only readiness
        # endpoint before the first placement transaction. Never replay apply.
        def api_ready():
            try:
                return call("get","--raw=/readyz").strip()==b"ok"
            except RuntimeError:
                return False
        lab.wait(api_ready,60)
    sample("import")
    print("two nodes joined", flush=True)
    import starter_evolve
    import v3_evolve
    import v3
    from types import SimpleNamespace
    from unittest.mock import patch
    import cluster_join
    import project_balance
    before = journal.read()
    cfg = SimpleNamespace(cluster=args.authorize_cluster,project="shop",namespace="lab",
                          namespace_uid=before["identity"]["namespaceUID"],operation=before["operation"],
                          server=before["identity"]["db"]["ip"],kubeconfig="lab")
    with patch.object(cluster_join.release,"kubectl",return_value=call):
        peer, = [n for n in cluster_join.status(cfg) if n["name"]==b]
        project_balance.preflight(cfg)
        project_balance.apply(cfg,peer)
        project_balance.verify_mixed(cfg,before["identity"]["db"],peer)
        print("REST and Functions endpoints distributed",flush=True)
    traffic(100)
    if faults and not faults.entry_controller:
        faults.pod(call,args,before)
    sample("applications")
    starter_evolve.start(call, journal, b, None, role="mixed", preview=True)
    require(before == journal.read(), "preview changed journal")
    starter_evolve.start(call, journal, b, None, role="mixed")
    live = v3_evolve.active(journal)

    def state():
        return live.read()["database"]["failover"]

    def arm(generation):
        try:
            v3.reconcile(call, live)
        except (ValueError, RuntimeError) as error:
            if faults and str(error) not in ("configured synchronous receivers must be ready",
                    "probe inconclusive while Kubernetes reports a healthy writer"):
                raise
            print("waiting", str(error)[:100], flush=True)
            return False
        if faults:
            faults.transition(state())
        return state()["generation"] == generation and bool(state().get("armed"))

    try:
        v3.reconcile(call,live)
    except ValueError as exc:
        require("independent witness required" in str(exc), "unexpected controller error")
    else:
        raise ValueError("automatic failover allowed without a witness")
    require(not state().get("armed"), "armed without a witness")
    require(sql("shop-pg", "SHOW synchronous_commit") in ("on","remote_apply"), "unsafe durability")
    sql("shop-pg", "INSERT INTO starter_orders VALUES (101)")
    peer, = state()["receiverNames"]
    lab.wait(lambda: orders(peer,101,standby=True))
    require(sql(peer,"SHOW shared_buffers")=="48MB" and sql(peer,"SHOW work_mem")=="1MB", "missing compact settings")
    traffic(101)
    if observe:
        observe("pair",call,args,live.read())
    if faults:
        faults.pair(call,live.read())
    sample("synchronous")
    print("two-node synchronous replication verified, adding witness", flush=True)
    join("witness")
    before = journal.read()
    require(not starter_evolve.start(call,journal,b,w,role="mixed",preview=True)["freeze"],"unexpected freeze")
    require(before == journal.read(), "witness preview changed journal")
    starter_evolve.start(call, journal, b, w, role="mixed")
    require(state() == before["evolution"]["ha"]["database"]["failover"], "failover state replaced")
    def heartbeat():
        if not faults.voters_ready(call,live.read()):
            return False
        try:
            starter_evolve.live_witness(call,live.read()["identity"])
        except RuntimeError as exc:
            if not str(exc).startswith("kubectl failed: get --raw=/apis/coordination.k8s.io/"):
                raise
            return False
        except ValueError as exc:
            if str(exc)!="witness heartbeat expired":
                raise
            return False
        return True
    if faults:
        lab.wait(heartbeat,60)
    lab.wait(lambda: arm(0), 120)
    if pause_witness:
        # A stale cached Ready status must never substitute for a live voter.
        # Keep A and B running so the two-voter majority can answer API reads.
        print("pausing witness to check lease expiry", flush=True)
        lab.docker("pause",w)
        try:
            time.sleep(27)
            try:
                v3.reconcile(call,live)
            except ValueError as exc:
                require(any(message in str(exc) for message in
                        ("witness heartbeat expired", "starter voter unavailable")),
                        "unexpected witness error: "+str(exc))
                print("voter check rejected",str(exc),flush=True)
                if faults:
                    faults.event("witness-unavailable",generation=state()["generation"])
            else:
                raise ValueError("automatic controller accepted an absent witness")
            require(state()["generation"]==0 and state()["phase"]=="watch",
                    "unexpected transition without witness")
        finally:
            lab.docker("unpause",w)
        if faults:
            lab.wait(heartbeat,120)
            faults.event("voters-recovered",generation=state()["generation"])
        lab.wait(lambda: arm(0),120)
        starter_evolve.live_witness(call, live.read()["identity"])
    print("101 rows replicated, stopping writer", flush=True)
    if faults:
        faults.stop_writer(call,live.read())
    else:
        call("scale", "deployment/shop-pg", "--replicas=0")
    started = time.monotonic()
    lab.wait(lambda: arm(1), 240)
    require(state()["anchor"]["name"] == b, "wrong writer")
    writer = state()["primary"]
    require(orders(writer,101), "order range mismatch after takeover")
    require(sql(writer, "SHOW synchronous_commit") in ("on","remote_apply") and
            sql(writer, "SHOW shared_buffers")=="48MB", "unsafe promoted writer")
    sql(writer, "INSERT INTO starter_orders VALUES (102)")
    old, = state()["receiverNames"]
    lab.wait(lambda: orders(old,102,standby=True))
    for role in ("rest","functions","realtime"):
        call("rollout","status","deployment/shop-"+role,"--timeout=120s")
    traffic(102)
    if observe:
        observe("promoted",call,args,live.read())
    if faults:
        faults.promoted(call,live.read())
    sample("promoted")
    print("takeover, rejoin and 102 rows confirmed", round(time.monotonic()-started,1), flush=True)


if __name__ == "__main__":
    parser = argparse.ArgumentParser()
    parser.add_argument("--mixed-mib", type=int, default=2048)
    parser.add_argument("--pause-witness", action="store_true")
    options = parser.parse_args()
    from functools import partial
    v3_smoke.run(partial(verify,pause_witness=options.pause_witness),
                 evolving=True, starter=True, mixed_mib=options.mixed_mib)
