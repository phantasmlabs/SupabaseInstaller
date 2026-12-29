"""Local V3 single, real CPU scaling through the project guard, no cloud lifecycle."""
import ipaddress
import json
from pathlib import Path
import sys
import time
from types import SimpleNamespace

sys.path.insert(0,str(Path(__file__).resolve().parent))
import compute_nodes
from compute import require
import core_pg
import project_scaling as scaling
import v3_smoke

# Use fresh connections to distribute requests across Service endpoints.
CLIENT=r"""
const http=require('node:http')
async function run(url){
  const stop=Date.now()+12000
  let count=0
  await Promise.all(Array.from({length:5},async()=>{
    while(Date.now()<stop){
      await new Promise((resolve,reject)=>{
        const req=http.get(url,{agent:false,timeout:5000},res=>{
          let text=''
          res.on('data',d=>text+=d)
          res.on('error',reject)
          res.on('end',()=>res.statusCode===200 && text.trim()===(url.includes('/health')?'ok':'[{"id":1}]')?resolve():reject())
        })
        req.on('error',reject)
        req.on('timeout',()=>req.destroy())
      })
      count++
    }
  }))
  return count
}
Promise.all(JSON.parse(process.argv[1]).map(run)).then(r=>console.log(JSON.stringify(r))).catch(()=>process.exit(1))
"""


def verify(call,args,journal,join):
    import v3_single_recovery_smoke
    v3_single_recovery_smoke.verify(call,args,journal,join)
    record=journal.read()
    cfg=SimpleNamespace(project="shop",namespace="lab",cluster=args.authorize_cluster,
        namespace_uid=record["identity"]["namespaceUID"],operation=record["operation"])
    require(record["identity"].get("single") and args.database_node.startswith("sbi-v3-"),
            "disposable single required")
    def get(ref):
        return json.loads(call("get",ref,"-o","json"))
    def configure(enabled):
        policy=dict(scaling.DEFAULT,enabled=enabled,maxReplicas=2,cpuPercent=30)
        def apply(action,**extra):
            writer=scaling.stable_writer(cfg,call,journal.read())
            identity=[cfg.namespace_uid,get("deployment/"+writer)["metadata"]["uid"],cfg.operation]
            return scaling.guard(cfg,call,compute_nodes.discover(call),identity,
                                 dict(action=action,policy=policy,**extra),writer=writer)
        apply("scalingDeploy",proof=apply("scalingCheck"))
    def addresses():
        result=[]
        for role,path in (("rest",":3000/hpa_orders?select=id"),("functions",":9000/health")):
            ip=ipaddress.IPv4Address(get("service/shop-"+role)["spec"]["clusterIP"])
            require(ip.is_private,"private service required")
            result.append("http://"+str(ip)+path)
        return result
    def ready(count):
        live={}
        for role in scaling.ROLES:
            name="shop-"+role
            deployment=get("deployment/"+name)
            hpa=get("hpa/"+name)
            state=hpa.get("status",{})
            if (deployment["spec"]["replicas"]!=count or
                deployment.get("status",{}).get("availableReplicas")!=count or
                state.get("currentReplicas")!=count or state.get("desiredReplicas")!=count or
                not state.get("currentMetrics")):
                return None
            endpoints={a["targetRef"]["uid"] for group in get("endpoints/"+name).get("subsets",[])
                       for a in group.get("addresses",[])}
            if len(endpoints)!=count:
                return None
            live[role]=endpoints
        return live
    def traffic():
        data=json.loads(call("get","--raw=/api/v1/nodes/"+args.database_node+"/proxy/stats/summary"))
        return {p["podRef"]["uid"]:p["network"]["rxBytes"] for p in data["pods"]
                if p["podRef"]["namespace"]=="lab" and "rxBytes" in p.get("network",{})}
    core_pg.sql(call,"shop-pg","supabase_admin",
        "CREATE TABLE hpa_orders(id int PRIMARY KEY); GRANT SELECT ON hpa_orders TO anon; INSERT INTO hpa_orders VALUES(1)")
    call("rollout","restart","deployment/shop-rest")
    call("rollout","status","deployment/shop-rest","--timeout=90s")
    urls=addresses()
    def load():
        return json.loads(call("exec","deployment/shop-storage","-c","storage","--","node","-e",
                               CLIENT,json.dumps(urls),timeout=40))
    # Require current samples for both new and old Pods before policy preview.
    def samples():
        try:
            data=json.loads(call("get","--raw=/apis/metrics.k8s.io/v1beta1/namespaces/lab/pods"))
            names={m["metadata"]["name"] for m in data["items"]}
            pods=get("pods")["items"]
            workers=[p["metadata"]["name"] for p in pods
                     if p["metadata"]["name"].startswith(("shop-rest-","shop-functions-"))]
            return len(workers)==2 and set(workers)<=names
        except RuntimeError:
            return False
    v3_smoke.lab.wait(samples,seconds=120)
    configure(True)
    try:
        v3_smoke.lab.wait(lambda:ready(1),seconds=100)
        start=time.monotonic()
        while not ready(2):
            require(time.monotonic()-start<210,"HPA did not grow both roles")
            print("requests",load(),flush=True)
        print("two replicas ready per service",round(time.monotonic()-start,2),flush=True)
        members=ready(2)
        before=traffic()
        counts=load()
        load()
        after=traffic()
        require(members and members==ready(2),"replicas changed during attribution")
        for role,uids in members.items():
            growth=[after[uid]-before[uid] for uid in uids]
            require(min(growth)>65536,"insufficient per-pod traffic evidence")
            print(role,"received bytes",growth,flush=True)
        require(min(counts)>0,"no service requests")
        idle=time.monotonic()
        v3_smoke.lab.wait(lambda:ready(1),seconds=480)
        print("one replica per service",round(time.monotonic()-idle,2),flush=True)
    finally:
        configure(False)
    require(not call("get","hpa","-o","name").strip(),"HPA policy remained")
    print("CPU HPA verified, policies withdrawn",flush=True)
    if getattr(args,"reader_node",None):
        import v3_evolve_smoke
        v3_evolve_smoke.verify(call,args,journal,join,routine=True)


if __name__=="__main__":
    import argparse
    parser=argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--evolve",action="store_true",help="After HPA withdrawal, rehearse single to elastic")
    v3_smoke.run(verify,evolving=True,version=v3_smoke.lab.NEW,readers=int(parser.parse_args().evolve),
                 cpu_metrics="rancher/mirrored-metrics-server:v0.8.0")
