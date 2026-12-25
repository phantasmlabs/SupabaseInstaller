"""Exercise elastic reads on dedicated nodes using HTTP demand and real WAL."""
import json
from pathlib import Path
import sys
import tempfile
import time

sys.path.insert(0,str(Path(__file__).resolve().parent))
import checkpoint
from compute import require
import core_pg
import v3
import v3_smoke


def verify(call,args,journal,existing=0):
    def sql(query,target="shop-pg"):
        return core_pg.sql(call,target,"supabase_admin",query)
    if not existing:
        sql("CREATE TABLE orders(id int PRIMARY KEY); GRANT SELECT ON orders TO anon; INSERT INTO orders VALUES (1)")
    sql("CREATE TABLE catalog_items AS SELECT id FROM orders; GRANT SELECT ON catalog_items TO anon")
    call("rollout","restart","deployment/shop-rest")
    call("rollout","status","deployment/shop-rest","--timeout=90s")
    initial=existing or 1
    address=json.loads(call("get","service/shop-read","-o","json"))["spec"]["clusterIP"]
    def client(code):
        return call("exec","deployment/shop-storage","-c","storage","--","node","-e",
            "const url='http://"+address+":3000/catalog_items?order=id';"+code,timeout=25)
    def expect(source,rows):
        raw=client("""fetch(url).then(async r=>console.log(JSON.stringify(
          [r.status,r.headers.get('x-sbi-read-source'),await r.json()])))""")
        require(json.loads(raw)==[200,source,[dict(id=i+1) for i in range(rows)]],"wrong read result "+raw.decode()[:140])
    def load():
        client("""Promise.all(Array.from({length:24},async ()=>{
            const r=await fetch(url);if(!r.ok)process.exit(1);await r.text()
        })).catch(()=>process.exit(1))""")
    expect("primary",initial)
    require(client("""fetch(url,{method:'POST'}).then(r=>console.log(r.status))""").strip()==b'405',"write accepted")
    with tempfile.TemporaryDirectory() as root,checkpoint.locked(Path(root)/"readers") as readers:
        def until(label,success,busy=True):
            start=time.monotonic()
            last=None
            while time.monotonic()-start<150:
                if busy:
                    load()
                state=v3.readers_tick(call,journal.read(),readers)
                view=[(m["name"],m["phase"]) for m in state["members"]],state["healthy"]
                if view!=last:
                    print(label,view,state["rps"],"connections",sql("SELECT count(*) FROM pg_stat_activity WHERE backend_type='client backend'"),flush=True)
                    last=view
                if success(state):
                    return
                time.sleep(.6)
            raise RuntimeError(label+" timed out")
        ref="shop-ro-1"
        online=lambda state:state["healthy"]==[ref]
        until("scale up",online)
        expect(ref,initial)
        require(client("""fetch(url.replace('catalog_items','orders')).then(r=>console.log(r.headers.get('x-sbi-read-source')))""").strip()==b'primary',"orders served stale")
        require(sql("SELECT pg_is_in_recovery() AND current_setting('transaction_read_only')='on'",ref)=="t","reader not read-only")
        require(sql("SELECT count(*) FROM pg_stat_replication WHERE sync_state='quorum'")=="2","quorum lost")
        sql("SELECT pg_wal_replay_pause()",ref)
        sql(f"INSERT INTO orders VALUES ({initial+1}); INSERT INTO catalog_items VALUES ({initial+1}); CREATE TABLE backlog AS SELECT md5(i::text) FROM generate_series(1,10000)i")
        until("isolate",lambda state:not state["healthy"])
        expect("primary",initial+1)
        require(sql("SELECT count(*) FROM orders",ref)==str(initial),"expected stale replica")
        sql("SELECT pg_wal_replay_resume()",ref)
        until("rejoin",online)
        expect(ref,initial+1)
        until("drain",lambda state:not state["members"],False)
        expect("primary",initial+1)
        if not existing:
            until("second up",online)
            expect(ref,initial+1)
            until("second drain",lambda state:not state["members"],False)
            expect("primary",initial+1)
        require(sql("SELECT count(*) FROM orders")==str(initial+1),"confirmed write missing")
        require(not json.loads(call("get","pods","-l","sbi-read="+ref,"-o","json"))["items"],"reader leaked")
        require(sql("SELECT count(*) FROM pg_stat_replication WHERE sync_state='quorum'")=="2","quorum changed")
        print("V3 reads passed: HTTP scale-out, paused WAL, primary fallback, replay, safe scale-in",flush=True)


def with_hpa(call,args,journal):
    from types import SimpleNamespace
    import compute_nodes
    import project_scaling as scaling
    record=journal.read()
    cfg=SimpleNamespace(project="shop",namespace="lab",cluster=args.authorize_cluster,
        namespace_uid=record["identity"]["namespaceUID"],operation=record["operation"])
    identity=[cfg.namespace_uid,record["database"]["failover"]["uid"],cfg.operation]
    def configure(enabled):
        policy=dict(scaling.DEFAULT,enabled=enabled,maxReplicas=2)
        def apply(action,**extra):
            writer=scaling.stable_writer(cfg,call,journal.read())
            return scaling.guard(cfg,call,compute_nodes.discover(call),identity,
                                 dict(action=action,policy=policy,**extra),writer=writer)
        apply("scalingDeploy",proof=apply("scalingCheck"))
    def ready():
        rows=json.loads(call("get","hpa","-o","json"))["items"]
        return len(rows)==2 and all((h.get("status",{}).get("currentMetrics") or [{}])[0]
            .get("resource",{}).get("current",{}).get("averageUtilization") is not None for h in rows)
    print("nodes",len(compute_nodes.discover(call)),"cloud cost 0",scaling.check_database(call,"shop-pg"))
    configure(True)
    verify(call,args,journal)
    v3_smoke.lab.wait(ready,seconds=60)
    configure(False)
    require(not call("get","hpa","-o","name").strip(),"HPA cleanup failed")


if __name__=="__main__":
    if sys.argv[1:]==["--cpu"]:
        v3_smoke.run(with_hpa,readers=1,version=v3_smoke.lab.NEW,ssh_hosts={},
                     cpu_metrics="rancher/mirrored-metrics-server:v0.8.0")
    else:
        v3_smoke.run(verify,readers=1)
