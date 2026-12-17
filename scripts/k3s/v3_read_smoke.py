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
        call("rollout","restart","deployment/shop-rest")
        call("rollout","status","deployment/shop-rest","--timeout=90s")
    initial=existing or 1
    address=json.loads(call("get","service/shop-read","-o","json"))["spec"]["clusterIP"]
    def client(code):
        return call("exec","deployment/shop-storage","-c","storage","--","node","-e",
            "const url='http://"+address+":3000/orders?order=id';"+code,timeout=25)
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
                    print(label,view,state["rps"],flush=True)
                    last=view
                if success(state):
                    return
                time.sleep(.6)
            raise RuntimeError(label+" timed out")
        ref="shop-ro-1"
        online=lambda state:state["healthy"]==[ref]
        until("scale up",online)
        expect(ref,initial)
        require(sql("SELECT pg_is_in_recovery() AND current_setting('transaction_read_only')='on'",ref)=="t","reader not read-only")
        require(sql("SELECT count(*) FROM pg_stat_replication WHERE sync_state='quorum'")=="2","quorum lost")
        sql("SELECT pg_wal_replay_pause()",ref)
        sql(f"INSERT INTO orders VALUES ({initial+1}); CREATE TABLE backlog AS SELECT md5(i::text) FROM generate_series(1,10000)i")
        until("isolate",lambda state:not state["healthy"])
        expect("primary",initial+1)
        require(sql("SELECT count(*) FROM orders",ref)==str(initial),"expected stale replica")
        sql("SELECT pg_wal_replay_resume()",ref)
        until("rejoin",online)
        expect(ref,initial+1)
        until("drain",lambda state:not state["members"],False)
        expect("primary",initial+1)
        require(not json.loads(call("get","pods","-l","sbi-read="+ref,"-o","json"))["items"],"reader leaked")
        require(sql("SELECT count(*) FROM pg_stat_replication WHERE sync_state='quorum'")=="2","quorum changed")
        print("V3 reads passed: HTTP scale-out, paused WAL, primary fallback, replay, safe scale-in",flush=True)


if __name__=="__main__":
    v3_smoke.run(verify,readers=1)
