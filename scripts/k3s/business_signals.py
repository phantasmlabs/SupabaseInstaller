"""Read-only V3 observations. Never used as HPA input or promotion evidence."""
from datetime import datetime, timezone
import json
import re
import subprocess

import metrics
import topology
from compute import require

# Count connections queued for accept on the Storage HTTP listener, not active
# transfers, configured concurrency, or optional pg-boss jobs.
BACKLOG = r"""
const fs = require('fs')
const queues = []
for (const family of ['tcp','tcp6']) {
  const path = '/proc/net/'+family
  if (family==='tcp6' && !fs.existsSync(path)) continue
  for (const line of fs.readFileSync(path,'utf8').trim().split('\n')) {
    const fields=line.trim().split(/\s+/)
    if (fields[1]?.endsWith(':1388') && fields[3]==='0A') {
      const q=fields[4].split(':')[1]
      if (!/^[0-9A-F]{8}$/i.test(q)) throw Error()
      queues.push(parseInt(q,16))
    }
  }
}
if (!queues.length) throw Error()
console.log(queues.reduce((a,b)=>a+b))
"""
# Only the local tenant count may leave the Realtime container.
CONNECTIONS = '''counts = Realtime.UsersCounter.local_tenant_counts()
true = is_map(counts) and (Map.keys(counts) -- ["realtime-dev"]) == []
IO.puts(Map.get(counts, "realtime-dev", 0))'''
COMMANDS = {"storage": ("storageBacklog", "node", "-e", BACKLOG),
            "realtime": ("realtimeConnections", "/app/bin/realtime", "rpc", CONNECTIONS)}


def realtime_rpc(expr,paired):
    if not paired:
        return ("/app/bin/realtime","rpc",expr)
    # kubectl exec does not inherit the cookie exported in the server's
    # bootstrap shell. Keep it inside the Pod, including for local RPC.
    return ("sh","-ec",'''test -s /tmp/rt/cookie
export RELEASE_COOKIE="$(cat /tmp/rt/cookie)"
export ERL_AFLAGS="-proto_dist inet_tls -ssl_dist_optfile /tmp/rt/tls.conf +S 2"
exec /app/bin/realtime rpc "$1"''',"rpc",expr)


def storage_jobs(call, name, deployment, writer):
    """Count due application jobs once on the project writer, never per Pod.

    The official Storage binary can disable pg-boss or use a separate queue
    database. In either case the project writer is not proof of a zero queue.
    """
    import core_pg
    pod=deployment["spec"]["template"]["spec"]
    container,=pod["containers"]
    items=container.get("env",[])
    env={i["name"]:i for i in items}
    require(container["name"]=="storage" and len(items)==len(env),"invalid Storage configuration")
    if (container.get("envFrom") or "PG_QUEUE_CONNECTION_URL" in env or "PG_QUEUE_V2_SCHEMA" in env
            or "MULTI_TENANT" in env or "QUEUE_BACKEND" in env
            or env.get("PG_QUEUE_ENABLE",env.get("ENABLE_QUEUE_EVENTS",{})).get("value")!="true"):
        return None
    require(env["DATABASE_URL"]["valueFrom"]["secretKeyRef"]==dict(name=name+"-storage-keys",key="storageURI"),
            "unbound Storage database")
    def read(sql):
        return core_pg.sql(call,writer,"supabase_admin",
            "BEGIN READ ONLY; SET LOCAL statement_timeout='1500ms'; SET LOCAL ROLE supabase_storage_admin; "+
            "SET LOCAL search_path=pg_catalog; "+sql+"; COMMIT;")
    schema=read("""SELECT n.nspname FROM pg_class c JOIN pg_namespace n ON n.oid=c.relnamespace
        WHERE c.relname='job' AND n.nspname IN ('pgboss_v10','pgboss_v12') AND c.relkind IN ('p','r')
        AND c.relowner=current_user::regrole AND n.nspowner=current_user::regrole
        AND NOT pg_is_in_recovery()""")
    if not schema:
        return None
    require(schema in ("pgboss_v10","pgboss_v12"),"ambiguous Storage queue schema")
    value=read(f"""SELECT count(*) FROM {schema}.job WHERE state IN ('created','retry') AND start_after<=now()
        HAVING NOT pg_is_in_recovery() AND coalesce(bool_and(name IN (
        'backup-object','bucket:created','bucket:deleted','object-deleted','object:admin:delete',
        'object:admin:delete-all-before','object:created','object:deleted','object:updated','webhooks',
        'delete-iceberg-resources','reconcile-iceberg-catalog','sync-iceberg-catalog-ids')),true)""")
    require(re.fullmatch("[0-9]{1,12}",value),"invalid Storage queue count")
    return int(value)


def rest_window(logs, now):
    elapsed = errors = total = 0
    for data in logs:
        # Limit both bytes and rows. A truncated window is not a healthy sample.
        lines = data.splitlines()
        if len(lines) > 10000 or len(data) >= 1048576:
            return {}
        for line in lines:
            if b" SBI_REST " not in line:
                continue
            row = re.fullmatch(rb"(\S+) SBI_REST (?:-|[0-9a-fA-F.:\[\]]+:3000) ([0-9]{1,12}) ([0-5][0-9]{0,2})", line)
            if not row:
                return {}
            raw = re.sub(r"\.([0-9]{1,9})Z$",lambda m:"."+m[1].ljust(6,"0")[:6]+"Z",row[1].decode())
            stamp = datetime.fromisoformat(raw.replace("Z","+00:00"))
            status = int(row[3])
            if not -5 <= (now-stamp).total_seconds() <= 60 or 0 < status < 100:
                return {}
            elapsed += int(row[2])
            errors += status >= 500 or status == 0
            total += 1
    if not total:
        return {}
    return dict(restLatencyMs=round(elapsed/total,3), gatewayErrors=round(100*errors/total,3))


def collect(call, name, ns, deployments, members, signals, advertised,writer=None):
    bound = {}
    def ready(role, labels):
        ref = name+"-"+role
        dep = deployments.get(ref)
        if not dep or dep["spec"]["selector"] != {"matchLabels":labels}:
            return []
        pods = members[ref]
        if not 0 < len(pods) == dep["spec"]["replicas"] or len(pods)>2:
            return []
        for pod in pods:
            m = pod["metadata"]
            require(all(m["labels"].get(k)==v for k,v in labels.items()) and m["uid"] and
                    m["namespace"]==ns and not pod["spec"].get("hostNetwork"),"Unexpected business Pod binding")
            if not topology._ready(pod):
                return []
        for pod in pods:
            m = pod["metadata"]
            bound[m["name"]] = m["uid"]
        return [p["metadata"]["name"] for p in pods]

    result = {}
    unavailable = (ValueError, RuntimeError, OSError, subprocess.SubprocessError)
    if writer and ready("storage",{"sbi-v3-app":name+"-storage"}):
        try:
            jobs=storage_jobs(call,name,deployments[name+"-storage"],writer)
        except (OSError,RuntimeError,subprocess.SubprocessError):
            jobs=None
        if jobs is not None:
            result["storageJobs"]=jobs
    for role,(key,*cmd) in COMMANDS.items():
        if key in signals or key in advertised:
            continue
        pods = ready(role, {"sbi-v3-app":name+"-"+role})
        if not pods:
            continue
        if role=="realtime":
            template=deployments[name+"-realtime"]["spec"]["template"]
            cmd=realtime_rpc(CONNECTIONS,"supabase-manager.io/realtime-pair" in
                             template["metadata"].get("annotations",{}))
        try:
            values = [call("exec","pod/"+p,"-c",role,"--",*cmd,timeout=5).strip() for p in pods]
        except unavailable:
            continue
        if all(re.fullmatch(rb"[0-9]{1,10}",v) for v in values):
            result[key] = sum(map(int,values))
    if not {"restLatencyMs","gatewayErrors"}.intersection(advertised):
        pods = ready("demand",metrics._labels(name,"demand"))
        if len(pods)==2:
            try:
                logs = [call("logs","pod/"+p,"-c","meter","--timestamps=true","--since=50s",
                             "--tail=10001","--limit-bytes=1048577",timeout=4) for p in pods]
                result.update(rest_window(logs,datetime.now(timezone.utc)))
            except unavailable:
                pass
    if bound:
        page = json.loads(call("get","pods","-o","json",timeout=5))
        live = {p["metadata"]["name"]:p["metadata"]["uid"] for p in page["items"]
                if p["metadata"]["namespace"]==ns and not p["metadata"].get("deletionTimestamp") and topology._ready(p)}
        require(not page.get("metadata",{}).get("continue") and all(live.get(k)==v for k,v in bound.items()),
                "Business Pod changed during collection")
    signals.update(result)
    # 067 used storageQueue for the external metric, falling back to the TCP
    # backlog only when the metric was not advertised. Preserve the configured
    # alert's unit. pg-boss ready jobs always have their own signal and limit.
    if "storageQueue" not in advertised and "storageBacklog" in result:
        signals.setdefault("storageQueue",result["storageBacklog"])
