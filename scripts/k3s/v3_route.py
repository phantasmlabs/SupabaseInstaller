"""Opt-in V3 eventual reads. Authoritative reads always use the original REST service."""
import ipaddress
import json
import re
import time
from concurrent.futures import ThreadPoolExecutor

import core_pg
import db_promote
import elastic_host
import elastic_services
import workloads
from compute import require


# Every HTTP request resolves its upstream independently. The control port is
# Pod-local only, and an expired controller sample cannot keep a reader online.
PROXY = r"""
const http=require('node:http'), net=require('node:net')
const epoch=require('node:crypto').randomUUID()
const allowed=new Set(JSON.parse(process.env.EVENTUAL_TABLES||'[]'))
const writer={name:'primary',ip:process.env.PRIMARY}
let pool=[], until=0, cursor=0, requests=0
const pending=new Map()
function headers(src){
  const copy={...src}
  for(const h of ['host','connection','keep-alive','transfer-encoding','upgrade','te','trailer',
                  'proxy-authenticate','proxy-authorization','x-http-method-override','x-sbi-read-source'])
    delete copy[h]
  return copy
}
function expire(){
  if(performance.now()>=until){
    for(const p of pool) if(p.agent)p.agent.destroy()
    pool=[]
    for(const [req,peer] of pending) if(peer!==writer) req.destroy(new Error('expired'))
  }
}
setInterval(expire,500).unref()
http.createServer((req,res)=>{
  if(!['GET','HEAD'].includes(req.method) || !/^\/[A-Za-z_][A-Za-z0-9_]*$/.test(req.url.split('?')[0])
    || req.headers['transfer-encoding'] || Number(req.headers['content-length']||0)!==0){
    req.resume()
    return res.writeHead(405).end()
  }
  expire()
  // Never let profile changes, embeds or method overrides bypass the table policy.
  const [path,query]=req.url.split('?')
  const eventual=allowed.has(path.slice(1)) && !req.headers['accept-profile'] &&
    !req.headers['content-profile'] && !req.headers['x-http-method-override'] &&
    !/[()!%]/.test(query||'') && req.url.split('?').length<=2
  if(eventual)requests++
  const peer=eventual && pool.length ? pool[cursor++ % pool.length] : writer
  const out=http.request({host:peer.ip,port:3000,path:req.url,method:req.method,headers:headers(req.headers),
                          agent:peer.agent || false,signal:AbortSignal.timeout(15000)},up=>{
    up.on('error',()=>res.destroy())
    res.writeHead(up.statusCode,{...headers(up.headers),'x-sbi-read-source':peer.name,'cache-control':'no-store'})
    up.pipe(res)
  })
  pending.set(out,peer)
  res.on('close',()=>{pending.delete(out);if(!res.writableFinished)out.destroy()})
  out.on('error',()=>res.headersSent ? res.destroy() : res.writeHead(503).end())
  out.end()
}).listen(3000,'0.0.0.0')
http.createServer(async(req,res)=>{
  try {
    let raw=''
    for await(const buf of req)raw+=buf
    const {routes,retain,ttl,failover}=JSON.parse(raw)
    if(!routes.every(r=>net.isIPv4(r.ip)) || !Array.isArray(retain) || !(ttl>0 && ttl<=20000)) throw Error()
    expire()
    const previous=pool
    // Reuse sockets only within an uninterrupted lease for the same reader Pod.
    pool=failover ? [] : routes.map(({name,ip,uid})=>
      previous.find(p=>p.name===name && p.ip===ip && p.uid===uid) ||
      {name,ip,uid,agent:uid ? new http.Agent({keepAlive:true,maxFreeSockets:8,timeout:15000}) : false})
    const retired=previous.filter(p=>!pool.includes(p))
    until=performance.now()+ttl
    const draining=[]
    for(const [r,p] of pending){
      if(p===writer || pool.includes(p))continue
      if(failover || retain.includes(p.name)) r.destroy(new Error('isolated'))
      draining.push(r)
    }
    // Normal retirement admits no new calls and lets in-flight requests finish.
    while(draining.some(r=>pending.has(r)))await new Promise(resolve=>setTimeout(resolve,25))
    for(const p of retired) if(p.agent)p.agent.destroy()
    res.end(JSON.stringify({epoch,requests,active:pending.size,healthy:pool.map(r=>r.name)}))
  }catch{res.writeHead(400).end()}
}).listen(9091,'127.0.0.1')
"""
PUBLISH = r"""
fetch('http://127.0.0.1:9091/',{method:'POST',body:require('node:fs').readFileSync(0),
  signal:AbortSignal.timeout(19000)}).then(async r=>{
  if(!r.ok)throw Error()
  console.log(await r.text())
}).catch(()=>process.exit(1))
"""

PRIMARY = """
SELECT json_build_object('system',(pg_control_system()).system_identifier::text,
 'timeline',left(pg_walfile_name(pg_current_wal_flush_lsn()),8),
 'flush',pg_current_wal_flush_lsn(),
 'streams',(SELECT json_agg(json_build_array(application_name,host(client_addr)))
 FROM pg_stat_replication JOIN pg_stat_ssl USING(pid)
 WHERE usename='sbi_read_stream' AND sync_state='async' AND state='streaming' AND ssl))
WHERE NOT pg_is_in_recovery() AND current_setting('fsync')='on'
"""


def attach(pod, record):
    name=record["name"]
    dns=f"{name}-pg.{record['namespace']}.svc.cluster.local"
    pod.setdefault("hostAliases",[]).append(dict(ip="127.0.0.1",hostnames=[dns]))
    _,deployment=workloads._pair(record["namespace"],name,"rest",1,workloads._rest(name+"-api",8))
    spec=deployment["spec"]["template"]["spec"]
    app,=spec["containers"]
    app["env"]+=workloads._env(PGRST_DB_PREPARED_STATEMENTS="false",PGRST_DB_CHANNEL_ENABLED="false")
    pod["volumes"].extend(spec["volumes"])
    pod["containers"].append(app)


def manifest(record,address):
    """Canonical router spec, also used by the isolation admission check."""
    owner=record["operation"]
    address=str(ipaddress.IPv4Address(address))
    labels={"sbi-v3-route":owner}
    container=dict(name="route",image=elastic_services.IMAGES["storage"],imagePullPolicy="Never",
        command=["node","-e",PROXY],env=workloads._env(PRIMARY=address),
        securityContext=dict(runAsNonRoot=True,runAsUser=10001,allowPrivilegeEscalation=False,
                             readOnlyRootFilesystem=True,capabilities={"drop":["ALL"]}),
        resources=dict(requests=dict(cpu="50m",memory="48Mi"),limits=dict(memory="192Mi")),
        readinessProbe=dict(tcpSocket=dict(port=3000),periodSeconds=2))
    import v3_reads
    tables=v3_reads.policy(record["identity"].get("readPolicy")).get("eventualTables",[])
    if tables:
        container["env"].extend(workloads._env(EVENTUAL_TABLES=json.dumps(tables)))
    spec=dict(nodeName=record["identity"]["app"]["name"],containers=[container],
              automountServiceAccountToken=False,enableServiceLinks=False)
    return dict(replicas=1,strategy=dict(type="Recreate"),selector=dict(matchLabels=labels),
                template=dict(metadata=dict(labels=labels),spec=spec))


def install(call, record):
    ref=record["name"]+"-read"
    owner=record["operation"]
    primary=json.loads(call("get","service/"+record["name"]+"-rest","-o","json"))
    require(primary["metadata"]["annotations"][elastic_host.OWNER]==owner,"unexpected REST owner")
    spec=manifest(record,primary["spec"]["clusterIP"])
    labels=spec["selector"]["matchLabels"]
    elastic_host.create(call,"Deployment",ref,owner,spec=spec)
    elastic_host.create(call,"Service",ref,owner,spec=dict(selector=labels,ports=[dict(port=3000,targetPort=3000)]))
    call("rollout","status","deployment/"+ref,"--timeout=120s")


def eligible(row, writer, name, ip, budget):
    receiver=row.get("receiver") or {}
    return (row["system"]==writer["system"] and row["recovery"] and row["fsync"]=="on"
            and row["paused"]=="not paused" and receiver.get("state")=="streaming"
            and receiver["timeline"]==int(writer["timeline"],16)
            and [name,ip] in (writer["streams"] or [])
            and db_promote._lsn(writer["flush"])-db_promote._lsn(row["replay"])<=budget)


def sample(call,record,readers,max_lag_bytes=1048576,*,publish=True,expected_route=None):
    start=time.monotonic()
    state=record["database"]["failover"]
    import v3_reads
    tables=v3_reads.policy(record["identity"].get("readPolicy")).get("eventualTables",[])
    ref="deployment/"+record["name"]+"-read"
    dep=json.loads(call("get",ref,"-o","json",timeout=4))
    meta=dep["metadata"]
    require(meta["name"]==record["name"]+"-read" and meta["namespace"]==record["namespace"]
            and meta["annotations"][elastic_host.OWNER]==record["operation"]
            and not meta.get("deletionTimestamp") and dep["spec"]["replicas"]==1,
            "read proxy ownership conflict")
    route,=dep["spec"]["template"]["spec"]["containers"]
    if expected_route is not None:
        require((meta["uid"],meta["generation"])==expected_route,"read proxy revision changed")
    if readers or expected_route is not None:
        expected_tables=[json.dumps(tables)] if tables else []
        require((tables or not readers) and route["command"]==["node","-e",PROXY]
                and [item.get("value") for item in route["env"] if item["name"]=="EVENTUAL_TABLES"]==expected_tables
                and dep["status"]["observedGeneration"]==meta["generation"]
                and all(dep["status"].get(k)==1 for k in ("replicas","readyReplicas","updatedReplicas")),
                "read proxy policy changed or rollout incomplete")
    def bounded(*args,body):
        return call(*args,body=body,timeout=4)
    def inspect(name):
        try:
            require(re.fullmatch(re.escape(record["name"])+r"-ro-[1-9][0-9]*",name),"unexpected reader")
            pods=json.loads(call("get","pods","-l","sbi-read="+name,"-o","json",timeout=4))["items"]
            pod,=pods
            if isinstance(readers,dict) and pod["metadata"]["uid"]!=readers.get(name):
                return None
            if pod["metadata"].get("deletionTimestamp") or not any(
                r["type"]=="Ready" and r["status"]=="True" for r in pod["status"].get("conditions",[])):
                return None
            ip=str(ipaddress.IPv4Address(pod["status"]["podIP"]))
            row=json.loads(core_pg.sql(bounded,name,"supabase_admin",db_promote._STATUS))
            if eligible(row,writer,name,ip,max_lag_bytes):
                return dict(ip=ip,name=name,uid=pod["metadata"]["uid"])
        except (KeyError,ValueError,TypeError,RuntimeError,OSError):
            return None
    routes=[]
    stable=state["phase"]=="watch" and not state.get("failures") and not state.get("suspected") and not record.get("migration")
    if readers and stable:
        try:
            writer=json.loads(core_pg.sql(bounded,state["primary"],"supabase_admin",PRIMARY))
            require(writer["system"]==record["database"]["replication"]["identity"]["system"],"wrong writer")
            with ThreadPoolExecutor(max_workers=8) as threads:
                routes=list(filter(None,threads.map(inspect,readers)))
        except (KeyError,ValueError,TypeError,RuntimeError,OSError):
            routes=[]
    ttl=20000-int((time.monotonic()-start)*1000)
    if ttl<=0:
        routes=[]
        ttl=1
    if not publish:
        return dict(healthy=[route["name"] for route in routes])
    if expected_route is not None:
        require(stable and {route["name"] for route in routes}==set(readers),
                "read membership changed during release")
        # SQL sampling can take seconds. Do not publish to a replacement router.
        latest=json.loads(call("get",ref,"-o","json",timeout=4))
        require((latest["metadata"]["uid"],latest["metadata"]["generation"])==expected_route
                and not latest["metadata"].get("deletionTimestamp")
                and latest["metadata"]["annotations"][elastic_host.OWNER]==record["operation"]
                and latest["spec"]==dep["spec"],"read proxy changed during release")
    payload=dict(routes=routes,retain=list(readers),ttl=ttl,failover=not stable)
    return json.loads(call("exec","-i","deployment/"+record["name"]+"-read","-c","route","--","node","-e",PUBLISH,
                           body=json.dumps(payload).encode(),timeout=25))
