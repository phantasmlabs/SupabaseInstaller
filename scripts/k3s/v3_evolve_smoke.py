"""Local V3 single to elastic HA, rollback and resume, without a host kubeconfig."""
from pathlib import Path
import json
import sys
sys.path.insert(0,str(Path(__file__).resolve().parent))
import core_apps_smoke
import core_pg
import p8_control as lab
import v3
import v3_smoke
from compute import require


def verify(call,args,journal,join,*,routine=False):
    def sql(q):
        return core_pg.sql(call,"shop-pg","supabase_admin",q)
    def get(ref):
        return json.loads(call("get",ref,"-o","json"))
    def ids():
        return [get(ref)["metadata"]["uid"] for ref in ("secret/shop-pg-keys","secret/shop-api",
                "secret/shop-s3","service/shop-pg","service/shop-rest")]
    require(len(get("nodes")["items"])==1,"expected a single server")
    original=ids()
    sql("CREATE TABLE orders(id int PRIMARY KEY); GRANT SELECT,INSERT ON orders TO anon; INSERT INTO orders SELECT generate_series(1,100)")
    call("rollout","restart","deployment/shop-rest")
    call("rollout","status","deployment/shop-rest","--timeout=120s")
    url="http://"+get("service/shop-rest")["spec"]["clusterIP"]+":3000/orders"
    def read(n):
        return json.loads(lab.docker("exec",args.database_node,"wget","-T","4","-qO-",url+"?order=id"))==[dict(id=i) for i in range(1,n+1)]
    def write(n):
        lab.docker("exec",args.database_node,"wget","-T","6","-qO-","--header=Content-Type: application/json",
                    "--post-data="+json.dumps({"id":n}),url)
        require(read(n),"REST mismatch")
    lab.wait(lambda:read(100))
    import v3_apps
    v3_apps.wait_tenant(call,"shop")
    session=core_apps_smoke.verify(call,"shop-storage",None)
    join()
    import v3_evolve as upgrade
    before=journal.read()
    preview=upgrade.run(call,args,journal,preview=True)
    def writer_pool():
        app,=get("deployment/shop-rest")["spec"]["template"]["spec"]["containers"]
        size,=[int(e["value"]) for e in app["env"] if e["name"]=="PGRST_DB_POOL"]
        return size
    require(preview.get("restPool")==dict(before=8,after=16) and writer_pool()==8,"unexpected pool preview")
    require(journal.read()==before,"preview changed state")
    from unittest.mock import patch
    import v3_expand
    activate=v3_expand.activate
    reached=[]
    def fail(*params):
        activate(*params)
        reached.append(True)
        raise RuntimeError("injected before commit")
    with patch.object(v3_expand,"activate",fail):
        try:
            upgrade.run(call,args,journal)
        except RuntimeError as e:
            if str(e)!="injected before commit":
                raise
    require(reached and journal.read()["evolution"]["phase"]=="cancelled","missing rollback")
    require(ids()==original and not sql("SHOW synchronous_standby_names"),"unsafe rollback")
    require(writer_pool()==8,"rollback did not restore the REST pool")
    lab.wait(lambda:read(100))
    write(101)
    print("injected failure rolled back, original writer verified",flush=True)
    import v3_reads
    with patch.object(v3_reads,"install",side_effect=RuntimeError("interrupted after commit")):
        try:
            upgrade.run(call,args,journal)
        except RuntimeError as error:
            require(str(error)=="interrupted after commit","unexpected interruption")
    require(journal.read()["evolution"]["phase"]=="committed","commit marker lost")
    try:
        upgrade.rollback(call,journal)
    except ValueError:
        pass
    else:
        raise RuntimeError("unsafe post-commit rollback")
    require(sql("SHOW synchronous_standby_names")==core_pg.SYNC,"sync disabled")
    upgrade.resume(call,journal)
    upgrade.run(call,args,journal)
    live=upgrade.active(journal)
    require(writer_pool()==16,"evolved split writer did not use its REST quota")
    require(ids()==original and sql("SHOW synchronous_standby_names")==core_pg.SYNC,"identity or quorum changed")
    lab.wait(lambda:read(101))
    write(102)
    def armed():
        try:
            v3.reconcile(call,live)
            return bool(live.read()["database"]["failover"].get("armed"))
        except (RuntimeError,ValueError):
            return False
    lab.wait(armed,seconds=45)
    state=live.read()["database"]["failover"]
    require(state["armed"],"HA controller did not arm")
    for peer in state["receiverNames"]:
        lab.wait(lambda:core_pg.sql(call,peer,"supabase_admin","SELECT count(*) FROM orders WHERE pg_is_in_recovery()")=="102")
    print("two synchronized standbys verified 102 orders",flush=True)
    v3_apps.wait_tenant(call,"shop",consecutive=3)
    core_apps_smoke.verify(call,"shop-storage",session)
    print("verified 102 orders, credentials, original REST, auth and storage, HA armed",flush=True)


    import v3_read_smoke
    v3_read_smoke.verify(call,args,live,existing=102)
    if routine:
        require(ids()==original,"credentials or services changed")
        print("routine evolution passed: 102 orders, stable endpoints and reader cycle",flush=True)
        return
    call("scale","deployment/shop-pg","--replicas=0")
    import time
    deadline=time.monotonic()+210
    while True:
        require(time.monotonic()<deadline,"automatic takeover timeout")
        try:
            v3.reconcile(call,live)
        except (RuntimeError,ValueError) as error:
            print("retry",str(error)[:90],flush=True)
            time.sleep(.5)
        state=live.read()["database"]["failover"]
        if state["generation"]==1 and state.get("armed"):
            break
    require(state["anchor"]["name"]!=args.database_node,"writer did not change")
    lab.wait(lambda:read(103))
    write(104)
    for peer in state["receiverNames"]:
        lab.wait(lambda:core_pg.sql(call,peer,"supabase_admin","SELECT count(*) FROM orders WHERE pg_is_in_recovery()")=="104")
    require(ids()==original,"credentials or services changed")
    print("evolved V3 passed: 104 orders, 2 replicas, former primary rejoined",flush=True)


if __name__=="__main__":
    import argparse
    from functools import partial
    parser=argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--routine",action="store_true",help="Finish after the reader cycle without stopping the writer")
    v3_smoke.run(partial(verify,routine=parser.parse_args().routine),readers=1,evolving=True)
