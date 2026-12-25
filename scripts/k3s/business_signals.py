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
COMMANDS = {"storage": ("storageQueue", "node", "-e", BACKLOG),
            "realtime": ("realtimeConnections", "/app/bin/realtime", "rpc", CONNECTIONS)}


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


def collect(call, name, ns, deployments, members, signals, advertised):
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
    for role,(key,*cmd) in COMMANDS.items():
        if key in signals or key in advertised:
            continue
        pods = ready(role, {"sbi-v3-app":name+"-"+role})
        if not pods:
            continue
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
