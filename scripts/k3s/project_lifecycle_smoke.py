"""Opt-in real V3 upgrade / failed acceptance / rollback on two isolated K3s nodes."""
import copy
import json
from pathlib import Path
import tempfile
from types import SimpleNamespace

import core_apps_smoke
import core_pg
import project_services as services
import runtime_topology
import v3_smoke
import workloads

TARGET = {key:pair[1] for key,pair in workloads.APP_PAIRS.items()}


class AcceptanceFailure(Exception):
    pass


def verify(call, args, journal):
    def get(ref):
        return json.loads(call("get", ref, "-o", "json"))

    def sql(query):
        return core_pg.sql(call, "shop-pg", "supabase_admin", query)

    def specs():
        return {d["metadata"]["name"]:d["spec"] for d in get("deployments")["items"]}

    def immutable():
        return {v["metadata"]["uid"]:v.get("data") for kind in ("secrets","configmaps")
                for v in get(kind)["items"] if v["metadata"]["name"].startswith("shop-")}

    ns = get("namespace/lab")["metadata"]["uid"]
    bound = SimpleNamespace(project="shop", namespace="lab", namespace_uid=ns,
                            operation=journal.read()["operation"], cluster=args.authorize_cluster)
    identity = (ns, get("deployment/shop-pg")["metadata"]["uid"], bound.operation)
    sql("CREATE TABLE orders(id int primary key); GRANT SELECT ON orders TO anon; INSERT INTO orders VALUES (1)")
    call("rollout","restart","deployment/shop-rest")
    call("rollout","status","deployment/shop-rest","--timeout=90s")
    baseline = specs()
    original = immutable()
    db = "SELECT system_identifier, pg_postmaster_start_time() FROM pg_control_system()"
    fingerprint = sql(db)
    session = None
    hosts = [get("service/shop-"+role)["spec"]["clusterIP"] for role in TARGET]
    probe = """
    const [rest,fn,rows]=JSON.parse(require('fs').readFileSync(0,'utf8'))
    ;(async()=>{
      const res=await fetch('http://'+rest+':3000/orders?select=id&order=id')
      if(JSON.stringify(await res.json())!==JSON.stringify(rows))throw Error('REST')
      const url='http://'+fn+':9000/customer'
      if((await fetch(url)).status!==401)throw Error('authorization')
      const response=await fetch(url,{headers:{Authorization:'Bearer '+process.env.ANON_KEY}})
      if(await response.text()!=='customer-ok')throw Error('worker')
      console.log('ok')
    })().catch(e=>console.log(e.message))
    """

    def check(upgraded, rows):
        nonlocal session
        expected = copy.deepcopy(baseline)
        if upgraded:
            for role, image in TARGET.items():
                expected["shop-"+role]["template"]["spec"]["containers"][0]["image"] = image
        assert specs() == expected and immutable() == original and sql(db) == fingerprint
        session = core_apps_smoke.verify(call, "shop-storage", session)
        answer = call("exec","-i","deployment/shop-storage","-c","storage","--","node","-e",probe,
                      body=json.dumps([*hosts,[dict(id=i) for i in range(1,rows+1)]]).encode())
        assert answer.strip() == b"ok", answer[:50]
        print("verified REST, customer function, identity, configuration and rows",rows,flush=True)

    check(False,1)

    def reject(*argv, **kwargs):
        result = call(*argv, **kwargs)
        if argv[:3] == ("rollout","status","deployment/shop-functions"):
            sql("INSERT INTO orders VALUES (2)")
            check(True,2)
            raise AcceptanceFailure()
        return result

    def upgrade(execute,op="update"):
        def run(current,**fields):
            lease=runtime_topology.Lease(current,journal,journal.read())
            try:
                return services.update_apps(bound,current,identity,dict(operation=op,**fields),journal,lease=lease)
            finally:
                if not journal.read().get("runtimeScaling"):
                    lease.finish()
        plan=run(call,action="lifecycleCheck")
        assert plan["updates"]=={key:pair[1 if op=="update" else 0] for key,pair in workloads.APP_PAIRS.items()}
        run(execute,action="lifecycleDeploy",proof=plan["proof"])

    try:
        upgrade(reject)
    except services.ReleaseFailure as error:
        assert error.compensation=="verified" and isinstance(error.__context__,AcceptanceFailure)
    else:
        raise AssertionError("failure not injected")
    check(False,2)
    print("rollback verified",flush=True)
    upgrade(call)
    sql("INSERT INTO orders VALUES (3)")
    check(True,3)
    upgrade(call,"appsRollback")
    check(False,3)
    print("upgrade and reviewed rollback verified",flush=True)


if __name__ == "__main__":
    with tempfile.TemporaryDirectory() as root:
        fn = Path(root)/"customer"
        fn.mkdir()
        (fn/"index.ts").write_text('Deno.serve(() => new Response("customer-ok"))')
        v3_smoke.run(app_verify=verify, register_images=True, extra_images=tuple(TARGET.values()), functions_dir=root)
