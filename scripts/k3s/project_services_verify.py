"""Acceptance assertions for the private two-node service release lab."""
import json
from pathlib import Path
import tempfile
from types import SimpleNamespace
from unittest.mock import patch
import core_apps_smoke
import core_pg
import project_services as services
import v3_apps
import v3_recovery


def exercise(call,args,journal,*,coordinated=False):
    import checkpoint
    import cluster_join
    import project_node_guard
    import project_control
    import project_starter
    import socket
    from concurrent.futures import ThreadPoolExecutor
    with tempfile.TemporaryDirectory(dir="/tmp") as tmp, ThreadPoolExecutor(1) as pool:
        path = Path(tmp).resolve()/"state"
        with checkpoint.locked(path) as state:
            state.write(journal.read())
        client = SimpleNamespace(guard_socket=Path(tmp)/"guard.sock")
        def serve(listener,bound):
            with listener.accept()[0] as conn, conn.makefile("rb") as stream:
                req = json.loads(stream.readline(65537))
                result = project_node_guard.handle(bound,req)
                conn.sendall(json.dumps(result).encode()+b"\n")
        def request(bound,action,**params):
            if action in ("lifecycleCheck","lifecycleDeploy"):
                params["control"]=project_control.local()
            job = pool.submit(serve,listener,bound)
            try:
                return cluster_join._guard(client,action,**params)
            finally:
                job.result()
        with socket.socket(socket.AF_UNIX) as listener, patch.object(project_starter,"_state",return_value=path), \
             patch.object(cluster_join.release,"kubectl",return_value=call):
            listener.bind(str(client.guard_socket))
            listener.listen()
            listener.settimeout(10)
            _exercise(call,args,SimpleNamespace(read=lambda:checkpoint.snapshot(path)),request,coordinated)


def _exercise(call,args,journal,request,coordinated):
    def get(ref):
        return json.loads(call("get",ref,"-o","json"))

    def sql(statement):
        return core_pg.sql(call,"shop-pg","supabase_admin",statement)

    root = journal.read()
    r = v3_recovery.source(call,root.get("evolution",{}).get("ha",root))
    system = r["database"]["replication"]["identity"]["system"]
    with tempfile.TemporaryDirectory() as repo:
        v3_recovery.verify_writer(call,r,Path(repo),system,initialize=True)
    bound = SimpleNamespace(project="shop",namespace="lab",operation=r["operation"],
                            namespace_uid=root["identity"]["namespaceUID"],cluster=args.authorize_cluster)
    bound.server = root["identity"]["db"]["ip"]
    bound.kubeconfig = "disposable"
    sql("CREATE TABLE orders(id int primary key); GRANT SELECT ON orders TO anon; INSERT INTO orders VALUES (1)")
    call("rollout","restart","deployment/shop-rest")
    call("rollout","status","deployment/shop-rest","--timeout=90s")
    session = None
    def config():
        return {v["metadata"]["uid"]:v.get("data") for kind in ("secrets","configmaps")
                for v in get(kind)["items"] if v["metadata"]["name"].startswith("shop-")}
    original = config()
    refs = r.get("expansion",{}).get("refs",[])
    if coordinated:
        import project_scaling
        for role in project_scaling.ROLES:
            name = "shop-"+role
            dep = get("deployment/"+name)
            obj = project_scaling._manifest(bound,name,dep["metadata"]["uid"],project_scaling.DEFAULT)
            call("create","-f","-",body=json.dumps(obj).encode())
    def policies():
        return {h["metadata"]["uid"]:h["spec"] for h in get("hpa")["items"]}
    expected = policies()
    def specs():
        return {v["metadata"]["name"]:v["spec"] for v in get("deployments")["items"]}
    initial = specs()
    hosts = [get("service/shop-"+k)["spec"]["clusterIP"] for k in ("rest","functions")]
    probe = """
    const [rest,fn,count]=JSON.parse(require('fs').readFileSync(0,'utf8'))
    ;(async()=>{
      const res=await fetch('http://'+rest+':3000/orders?select=id&order=id')
      const rows=await res.json()
      if(rows.length!==count || !rows.every((row,i)=>row.id===i+1))throw Error('REST')
      const url='http://'+fn+':9000/customer'
      if((await fetch(url)).status!==401)throw Error('authorization')
      const response=await fetch(url,{headers:{Authorization:'Bearer '+process.env.ANON_KEY}})
      if(await response.text()!=='customer-ok')throw Error('worker')
      console.log('ok')
    })().catch(e=>console.log(e.message))
    """
    def check(count,new):
        nonlocal session
        services.verify_db(call,r)
        assert config()==original and policies()==expected
        live = specs()
        if not new:
            assert live == initial
        for key in (*("standby","standby2")[:len(refs)],*services.PAIRS):
            name = refs[("standby","standby2").index(key)] if key.startswith("standby") else "shop-"+("pg" if key=="postgres" else key)
            assert live[name]["template"]["spec"]["containers"][0]["image"] == services.PAIRS[services.role(key)][int(new)]
        v3_apps.wait_tenant(call,"shop")
        session = core_apps_smoke.verify(call,"shop-storage",session)
        answer = call("exec","-i","deployment/shop-storage","-c","storage","--","node","-e",probe,
                      body=json.dumps([*hosts,count]).encode())
        assert answer.strip()==b"ok",answer[:50]
        assert all(core_pg.sql(call,ref,"supabase_admin","SELECT count(*) FROM orders")==str(count) for ref in refs)
        print("Business checks passed, rows", count, "new release",new,flush=True)

    def apply(op):
        plan = request(bound,"lifecycleCheck",operation=op)
        print("Preview",op,plan["updates"],flush=True)
        assert plan["count"]==4+len(refs)
        result = request(bound,"lifecycleDeploy",operation=op,proof=plan["proof"])
        assert result.get("operation")==op and result["updates"]==plan["updates"], (
            result.get("compensation"),journal.read().get("runtimeRelease",{}).get("blockedAt"))
        print("Applied",op,flush=True)

    check(1,False)
    apply("services")
    sql("INSERT INTO orders VALUES (2)")
    check(2,True)
    apply("rollback")
    sql("INSERT INTO orders VALUES (3)")
    check(3,False)
    if coordinated:
        assert len(expected)==2 and journal.read()["runtimeRelease"]["phase"]=="reverted"
        print("PASS: coordinated upgrade, rollback and HPA restoration")
        return
    apply("services")
    sql("INSERT INTO orders VALUES (4)")
    check(4,True)
    # Exercise compensation after a real image switch and a failed health check.
    class FailedHealthCheck(Exception):
        pass
    rollout = services.rollout
    def fail_once(call,record,key,obj):
        rollout(call,record,key,obj)
        if key == "realtime" and services.image(get("deployment/shop-realtime")) == services.PAIRS[key][0]:
            raise FailedHealthCheck()
    with patch.object(services,"rollout",fail_once):
        try:
            apply("rollback")
        except FailedHealthCheck:
            pass
        else:
            raise AssertionError("missing failure")
    receipt = journal.read()
    assert receipt["runtimeRelease"]["phase"] == "complete"
    assert len({b["sha256"] for b in receipt["runtimeBackups"]}) == 4
    check(4,True)
    print("Failed rollout compensated and verified",flush=True)
    print("V3 service upgrade, rollback and re-upgrade verified",flush=True)
