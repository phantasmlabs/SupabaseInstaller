"""Probe application pools on the disposable K3s shop after commerce measurements."""
import ipaddress
import json
import time

from compute import require
import core_pg
import core_apps_smoke
import v3_pool

# Credentials stay in the Storage container. Only counters return to the host.
TRAFFIC=r"""
const hosts=JSON.parse(process.argv[1])
const work=[['auth',9999,'/admin/users?page=1&per_page=1'],
            ['storage',5000,'/bucket'],
            ['rest',3000,'/p5_12_products?select=id&limit=1']]
async function probe([service,port,path]) {
  const url='http://'+hosts[service]+':'+port+path
  const headers={authorization:'Bearer '+process.env.SERVICE_KEY}
  let success=0
  await Promise.all(Array.from({length:4},async()=>{
    for(let i=0;i<40;i++){
      const res=await fetch(url,{headers,redirect:'error',signal:AbortSignal.timeout(5000)})
      if(!res.ok)throw Error(service)
      const rows=await res.json()
      if(service==='auth' ? rows.users.length!==1 :
         service==='storage' ? !rows.some(r=>r.id==='orders') : rows.length!==1)throw Error(service)
      success++
    }
  }))
  return [service,success]
}
Promise.all(work.map(probe)).then(rows=>console.log(JSON.stringify(Object.fromEntries(rows))))
  .catch(()=>process.exit(1))
"""


def verify(call,record,peaks):
    require(record["name"]=="shop" and record["namespace"]=="lab" and
            record["identity"]["db"]["name"].startswith("sbi-v3-"),"disposable shop only")
    hosts={}
    for role in ("auth","storage","rest"):
        svc=json.loads(call("get","service/shop-"+role,"-o","json"))
        ip=ipaddress.IPv4Address(svc["spec"]["clusterIP"])
        require(ip.is_private,"private service required")
        hosts[role]=str(ip)
    core_apps_smoke.verify(call,"shop-storage",None)
    start=time.monotonic()
    counts=json.loads(call("exec","deployment/shop-storage","-c","storage","--","node","-e",
                           TRAFFIC,json.dumps(hosts),timeout=90))
    require(counts==dict(auth=160,storage=160,rest=160),"incomplete mixed API batch")
    sql="""SELECT json_object_agg(usename,n) FROM (
      SELECT usename,count(*) n FROM pg_stat_activity
      WHERE usename IN ('authenticator','supabase_auth_admin','supabase_storage_admin')
        AND backend_type='client backend' AND client_addr='127.0.0.1' GROUP BY usename
    ) pools"""
    writer=record["database"]["failover"]["primary"]
    backends=json.loads(core_pg.sql(call,writer,"supabase_admin",sql))
    require(backends and all(0<backends.get(role,0)<=limit for role,limit in v3_pool.POOL_SIZES.items()),
            "missing or over-budget service backends")
    time.sleep(6)
    observed=peaks(call,time.monotonic()-start)
    require(0<observed["sbi_pool_backends"]<=v3_pool.MAX_BACKENDS,"invalid Prometheus backend count")
    return dict(success=counts,loopbackBackends=backends,prometheusMax=observed)
