"""Local, isolated migration and reverse switchover with fresh writes."""
import sys
import subprocess
from pathlib import Path
sys.path.insert(0,str(Path(__file__).resolve().parent))
import json
import core_pg
import core_failover
import v3_smoke
import v3_move
import v3
import p8_control as lab
from compute import require


def verify(call,args,journal):
    def current():
        return journal.read()["database"]["failover"]
    def sql(q):
        return core_pg.sql(call,current()["primary"],"supabase_admin",q)
    sql("CREATE TABLE orders(id int PRIMARY KEY); GRANT SELECT,INSERT ON orders TO anon; INSERT INTO orders SELECT generate_series(1,100)")
    call("rollout","restart","deployment/shop-rest")
    call("rollout","status","deployment/shop-rest","--timeout=90s")
    url="http://"+json.loads(call("get","service/shop-rest","-o","json"))["spec"]["clusterIP"]+":3000/orders"
    def post(n):
        lab.docker("exec",args.application_node,"wget","-T","4","-qO-","--header=Content-Type: application/json",
                   "--post-data="+json.dumps({"id":n}),url)
    def read(n):
        return json.loads(lab.docker("exec",args.application_node,"wget","-T","3","-qO-",url+"?order=id"))==[dict(id=i) for i in range(1,n+1)]
    lab.wait(lambda:read(100))
    # Simulate an interruption after the durable HBA change but before stop.
    target=args.replica_node[0]
    v3_move.begin(call,journal,target,1000,1024)
    while journal.read()["migration"]["phase"]!="freeze":
        v3.reconcile(call,journal)
    v3_move.gate(core_failover.Controller(call,journal.read(),journal),True)
    v3_move.cancel(call,journal)
    lab.wait(lambda:read(100))
    require(current()["generation"]==0 and not journal.read().get("migration"),"cancel changed writer")
    print("cancel restored original writer and standby resources",flush=True)
    for i,target in enumerate([args.replica_node[0],args.database_node]):
        if i:
            m=v3_move.begin(call,journal,rollback=True)
        else:
            m=v3_move.begin(call,journal,target,1000,1024)
        print("planned",m["kind"],target,flush=True)
        while journal.read().get("migration"):
            phase=v3.reconcile(call,journal)
            print(phase,flush=True)
            if phase=="stop":
                try:
                    post(9999)
                except subprocess.CalledProcessError:
                    pass
                else:
                    raise RuntimeError("write not blocked")
                require(sql("SELECT count(*) FROM orders WHERE id=9999")=="0","unexpected write")
        s=current()
        require(s["anchor"]["name"]==target and s["armed"],"wrong leader")
        lab.wait(lambda:read(100+i))
        post(101+i)
        require(read(101+i),"REST data mismatch")
        for peer in s["receiverNames"]:
            lab.wait(lambda: core_pg.sql(call,peer,"supabase_admin",f"SELECT count(*) FROM orders WHERE pg_is_in_recovery() AND id BETWEEN 1 AND {101+i}")==str(101+i))
        print("verified",101+i,"orders on three nodes",flush=True)
    print("P3 migration and rollback passed",flush=True)


if __name__=="__main__":
    v3_smoke.run(verify)
