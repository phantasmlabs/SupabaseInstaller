"""Private, bounded V3 PostgreSQL and PgBouncer telemetry."""
import json
import secrets

import elastic_services
import metrics

IMAGE = elastic_services.IMAGES["storage"]  # Pinned image already includes Node and pg.
PROMETHEUS = metrics.PROMETHEUS
PORT = 9187
ROLE = "v3_monitor"

# Telemetry only. Admission still checks every registered receiver against
# its live Pod. Local base backups are senders, never network replicas.
REPLICAS = """SELECT r.* FROM pg_stat_replication r JOIN pg_stat_ssl s USING(pid)
 WHERE s.ssl AND r.client_addr IS NOT NULL AND r.state='streaming'
   AND ((r.usename='sbi_stream' AND r.application_name IN ('sbi_b','sbi_c'))
     OR (r.usename='sbi_read_stream' AND r.sync_state='async'))"""

EXPORTER = r"""
const {Client} = require('pg')
const fs = require('node:fs')
const read = key => fs.readFileSync('/monitor/'+key,'utf8').trim()
const ssl = {ca:read('ca.crt'),servername:process.env.DB_DNS,rejectUnauthorized:true}
const budget = Number(process.env.BACKENDS)
async function query(port, user, key, database, collect) {
  const client = new Client({host:'127.0.0.1',port,user,password:read(key),database,ssl,
    application_name:'sbi_metrics', connectionTimeoutMillis:1000,query_timeout:1500})
  client.on('error',()=>{})
  try {
    await client.connect()
    return await collect(client)
  } finally { await client.end().catch(()=>{}) }
}
const pg = () => query(5432,'v3_monitor','monitor.password','postgres',async client=>{
  const {rows:[row]} = await client.query(`
    WITH replicas AS (""" + REPLICAS + r""")
    SELECT xact_commit+xact_rollback AS transactions_total,
           xact_rollback AS rollbacks_total, blks_hit AS cache_hits_total,
           blks_read AS blocks_read_total, deadlocks AS deadlocks_total,
           current_setting('max_connections')::int AS max_connections,
           (current_setting('superuser_reserved_connections')::int +
            coalesce(current_setting('reserved_connections',true)::int,0)) AS reserved_connections,
           (SELECT count(*) FROM pg_stat_activity WHERE backend_type='client backend'
              AND pid<>pg_backend_pid()) AS connections,
           (SELECT count(*) FROM pg_stat_activity WHERE state='active' AND wait_event_type='Lock') AS lock_waiting,
           (SELECT count(*) FROM replicas) AS streaming_replicas,
           (SELECT count(*) FROM replicas WHERE sync_state IN ('sync','quorum')) AS synchronous_replicas,
           (SELECT max(pg_wal_lsn_diff(pg_current_wal_lsn(),replay_lsn))
              FROM replicas) AS replay_lag_bytes
    FROM pg_stat_database WHERE datname=current_database()`)
  return row
})
const pool = () => query(6432,'v3_stats','stats.password','pgbouncer',async client=>{
  const pools = (await client.query('SHOW POOLS')).rows.filter(r=>r.database==='postgres')
  const stat = (await client.query('SHOW STATS')).rows.find(r=>r.database==='postgres')
  const sum = k=>pools.reduce((n,r)=>n+Number(r[k]),0)
  const active = sum('sv_active')
  const backends = active+sum('sv_idle')+sum('sv_used')+sum('sv_tested')+sum('sv_login')
  return {waiting:sum('cl_waiting'),clients:sum('cl_active')+sum('cl_waiting'),
    backends,active_backends:active,backend_limit:budget,saturation_ratio:active/budget,
    transactions_total:stat ? stat.total_xact_count : null,
    wait_seconds_total:stat ? Number(stat.total_wait_time)/1e6 : null}
})
async function sample(source,collect) {
  const prefix = 'sbi_'+source+'_'
  try {
    const lines = []
    for (const [key,value] of Object.entries(await collect())) {
      if (value===null) continue // No replica or pool data is not a zero lag sample.
      if (!Number.isFinite(Number(value))) throw Error()
      const name = prefix+key
      lines.push('# TYPE '+name+' '+(key.endsWith('_total')?'counter':'gauge'),name+' '+value)
    }
    return [prefix+'up 1',...lines].join('\n')
  } catch { return prefix+'up 0' }
}
// Fixed schedule, independent of HTTP volume. Never serve stale healthy values.
let body='', at=0
async function refresh(){
  body=(await Promise.all([sample('pg',pg),sample('pool',pool)])).join('\n')+'\n'
  at=Date.now()
  setTimeout(refresh,2500)
}
refresh()
require('node:http').createServer((req,res)=>{
  if (req.method!=='GET'||req.url!=='/metrics') return res.writeHead(404).end()
  if (Date.now()-at>10000) return res.writeHead(503).end()
  res.writeHead(200,{'Content-Type':'text/plain; version=0.0.4'}).end(body)
}).listen(9187,'0.0.0.0')
"""


def attach(pod, name, namespace, data):
    """Add only the two read-only logins and the public CA to this container."""
    import v3_pool
    metrics._validate(namespace, name)
    if not data.get("stats.password") or not data.get("ca.crt"):
        raise ValueError("pool stats login and database CA required")
    if "monitor.password" not in data:
        password = secrets.token_hex(32)
        data["monitor.password"] = password.encode()
        data["roles.sql"] += (
            f"\nCREATE ROLE {ROLE} LOGIN CONNECTION LIMIT 1 PASSWORD '{password}'; "
            f"GRANT pg_read_all_stats TO {ROLE};\n").encode()
    keys = ["ca.crt", "monitor.password", "stats.password"]
    pod["volumes"].append(dict(name="monitor", secret=dict(secretName=name+"-pg-keys",
        items=[dict(key=k, path=k) for k in keys])))
    pod["containers"].append(dict(name="db-metrics", image=IMAGE, imagePullPolicy="Never",
        command=["node", "-e", EXPORTER],
        env=[dict(name="DB_DNS", value=f"{name}-pg.{namespace}.svc.cluster.local"),
             dict(name="BACKENDS", value=str(v3_pool.MAX_BACKENDS))],
        securityContext=dict(runAsNonRoot=True, runAsUser=10001, allowPrivilegeEscalation=False,
                             readOnlyRootFilesystem=True, capabilities={"drop":["ALL"]}),
        resources=dict(requests=dict(cpu="25m", memory="48Mi"), limits=dict(cpu="250m", memory="128Mi")),
        ports=[dict(containerPort=PORT)],
        volumeMounts=[dict(name="monitor", mountPath="/monitor", readOnly=True)]))


def install(call, name, namespace, owner, create, node, aliases):
    """Reuse private Prometheus image, restricted pod spec and ephemeral retention."""
    metrics._validate(namespace,name)
    role = "db-prom"
    config = {"global":{"scrape_interval":"3s","scrape_timeout":"2s"},
              "scrape_configs":[{"job_name":name+"-db","static_configs":[
                  {"targets":[f"{name}-pg.{namespace}.svc.cluster.local:{PORT}"]}]}]}
    ref = name+"-"+role
    dep = metrics._deployment(namespace,name,role)["spec"]
    pod = dep["template"]["spec"]
    if node:
        pod["nodeName"] = node
    if aliases:
        pod["hostAliases"] = aliases
    create(call,"ConfigMap",ref,owner,immutable=True,data={"prometheus.yml":json.dumps(config)})
    create(call,"Service",ref,owner,spec=metrics._service(namespace,name,role,9090,role,False)["spec"])
    create(call,"Deployment",ref,owner,spec=dep)
    call("rollout","status","deployment/"+ref,"--timeout=180s")


def wait_ready(call, name, attempts=15):
    """Require recent samples from both sources, including on a repeated install."""
    import time
    from urllib.parse import quote
    path = "http://127.0.0.1:9090/api/v1/query?query="
    selector = '{job="'+name+'-db",__name__=~"sbi_(pg|pool)_up"}'
    query = selector+'[10s]'
    for attempt in range(attempts):
        if attempt:
            time.sleep(2)
        result = json.loads(call("exec","deployment/"+name+"-db-prom","--","/bin/wget",
                                 "-T","3","-qO-",path+quote(query,safe=""),timeout=10))
        if result.get("status")=="success":
            rows = result["data"]["result"]
            if {r["metric"]["__name__"] for r in rows if r["values"][-1][1]=="1"}=={"sbi_pg_up","sbi_pool_up"}:
                return
    raise ValueError("missing fresh PostgreSQL or PgBouncer metrics")
