"""Read-only local V3 benchmark sampler. Unix timestamps, one JSON object per sample.

Run on the K3s server. --db names the primary Deployment. Never log pod
specs, process command lines, query text, client addresses or credentials.
"""
import argparse
import http.client
import ipaddress
import json
import re
import select
import subprocess
import time
from pathlib import Path

# Reuse a single read-only session. Do not enable timing or change global settings.
SQL = """
SELECT json_build_object(
 'primary',NOT pg_is_in_recovery(), 'sync_commit',current_setting('synchronous_commit'),
 'active',count(*), 'running',count(*) FILTER (WHERE wait_event IS NULL),
 'sync_wait',count(*) FILTER (WHERE wait_event='SyncRep'),
 'wal_wait',count(*) FILTER (WHERE wait_event LIKE 'WAL%'),
 'lock_wait',count(*) FILTER (WHERE wait_event_type='Lock'),
 'io_wait',count(*) FILTER (WHERE wait_event_type='IO'),
 'sync_streams',(SELECT count(*) FROM pg_stat_replication WHERE sync_state IN ('sync','quorum') AND state='streaming'),
 'max_replay_us',(SELECT max(extract(epoch FROM replay_lag)*1000000)::bigint FROM pg_stat_replication),
 'wal',(SELECT json_build_array(wal_bytes,wal_write,wal_sync,wal_write_time,wal_sync_time) FROM pg_stat_wal),
 'wal_timing',current_setting('track_wal_io_timing'),
 'tx',(SELECT xact_commit+xact_rollback FROM pg_stat_database WHERE datname=current_database())
) FROM pg_stat_activity WHERE backend_type='client backend' AND state='active' AND pid<>pg_backend_pid();
"""


class Database:
    def __init__(self, cmd, db):
        self.cmd = cmd + ["exec","-i","deployment/"+db,"-c","postgres","--","psql","-XAtqw",
                          "-h","/tmp","-U","supabase_admin","-d","postgres","-v","ON_ERROR_STOP=1"]
        self.proc = None

    def read(self):
        if self.proc is None:
            self.proc = subprocess.Popen(self.cmd, stdin=subprocess.PIPE, stdout=subprocess.PIPE,
                                         stderr=subprocess.DEVNULL, bufsize=0)
            self.proc.stdin.write(b"SET default_transaction_read_only=on; SET statement_timeout='1s';\n")
        self.proc.stdin.write(SQL.encode())
        if not select.select([self.proc.stdout], [], [], 3)[0]:
            raise TimeoutError()
        return json.loads(self.proc.stdout.readline(4096))

    def close(self):
        if self.proc:
            self.proc.stdin.close()
            try:
                self.proc.wait(timeout=1)
            except subprocess.TimeoutExpired:
                self.proc.kill()
                self.proc.wait()
            self.proc.stdout.close()
            self.proc = None


def exporter(ip):
    addr = ipaddress.ip_address(ip)
    if not addr.is_private or addr.is_loopback or addr.is_link_local or addr.is_unspecified:
        raise ValueError()
    conn = http.client.HTTPConnection(str(addr),9187,timeout=1)
    try:
        conn.request("GET","/metrics")
        reply = conn.getresponse()
        if reply.status != 200:
            raise ValueError()
        lines = reply.read(32768).decode().splitlines()
        values = {k:float(v) for line in lines if (match:=re.fullmatch(
            r"sbi_((?:pool|pg)_[a-z_]+) ([0-9.eE+-]+)",line)) for k,v in [match.groups()]}
        if "pool_up" not in values:
            raise ValueError()
        return values
    finally:
        conn.close()


def inventory(items, project, db):
    out = {"apps":{}, "hpa":{}, "pods":{}}
    ips = []
    for item in items:
        name = item["metadata"]["name"]
        if not name.startswith(project+"-"):
            continue
        spec, status = item["spec"], item.get("status",{})
        if item["kind"] == "Pod":
            containers = status.get("containerStatuses",[])
            out["pods"][name] = [spec.get("nodeName"),status.get("phase"),
                                 bool(containers) and all(c["ready"] for c in containers),
                                 sum(c["restartCount"] for c in containers)]
            if (re.fullmatch(re.escape(db)+r"-[a-z0-9]+-[a-z0-9]+",name) and not item["metadata"].get("deletionTimestamp")
                    and any(c["name"]=="db-metrics" and c["ready"] for c in containers)):
                ips.append(status.get("podIP"))
        elif item["kind"] == "Deployment":
            out["apps"][name] = [spec["replicas"],status.get("readyReplicas",0)]
        elif item["kind"] == "HorizontalPodAutoscaler":
            cpu = next((m["resource"]["current"].get("averageUtilization")
                        for m in status.get("currentMetrics",[]) if m.get("resource",{}).get("name")=="cpu"),None)
            out["hpa"][name] = [spec.get("minReplicas",1),spec["maxReplicas"],status.get("currentReplicas"),
                                status.get("desiredReplicas"),cpu,status.get("lastScaleTime")]
    return out,ips[0] if len(ips) == 1 else None


def host():
    cpu = list(map(int,Path("/proc/stat").read_text().splitlines()[0].split()[1:9]))
    disks = {}
    for line in Path("/proc/diskstats").read_text().splitlines():
        fields = line.split()
        if re.fullmatch(r"(?:[vsh]d[a-z]+|nvme\d+n\d+|xvd[a-z]+)",fields[2]):
            disks[fields[2]] = [int(fields[n]) for n in (3,5,6,7,9,10,12)]
    return {"cpu_ticks":cpu,"disk":disks,
            "available_kib":int(re.search(r"MemAvailable:\s+(\d+)",Path("/proc/meminfo").read_text())[1])}


def sample(args, cmd, db):
    timestamp = time.time()
    row = {"time":round(timestamp,3),"errors":[]}

    def collect(key, fn):
        try:
            row[key] = fn()
        except (OSError, ValueError, KeyError, TypeError, subprocess.SubprocessError, http.client.HTTPException):
            row["errors"].append(key)
            if key == "pg":
                db.close()

    collect("host",host)
    collect("pg",db.read)
    def cluster():
        def get(kind):
            return json.loads(subprocess.check_output(cmd + ["get",kind,"-o","json"],
                              stderr=subprocess.DEVNULL,timeout=4))["items"]
        info,ip = inventory(get("pods,deployments,hpa"),args.project,args.db)
        if ip:
            collect("metrics",lambda: exporter(ip))
        else:
            row["errors"].append("metrics")
        return info
    collect("cluster",cluster)

    def usage():
        raw = subprocess.check_output(cmd+["get","--raw","/apis/metrics.k8s.io/v1beta1/namespaces/"+args.namespace+"/pods"],
                                      stderr=subprocess.DEVNULL,timeout=3)
        return {p["metadata"]["name"]:[p["timestamp"],p["window"],
                {c["name"]:[c["usage"]["cpu"],c["usage"]["memory"]] for c in p["containers"]}]
                for p in json.loads(raw)["items"] if p["metadata"]["name"].startswith(args.project+"-")}
    collect("usage",usage)
    row["elapsed_ms"] = round(1000*(time.time()-timestamp))
    return row


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--project",default="testserver")
    parser.add_argument("--namespace")
    parser.add_argument("--db")
    parser.add_argument("--duration",type=int,default=120)
    parser.add_argument("--interval",type=float,default=5)
    args = parser.parse_args()
    args.namespace = args.namespace or "sbi-"+args.project
    args.db = args.db or args.project+"-pg"
    if not (0 <= args.duration <= 86400 and 2 <= args.interval <= 3600 and all(
            re.fullmatch("[a-z0-9][a-z0-9-]{0,62}",x) for x in (args.project,args.namespace,args.db))):
        parser.error("invalid project, namespace, database name or time bounds")
    cmd = ["k3s","kubectl","-n",args.namespace,"--request-timeout=3s"]
    db = Database(cmd[:-1],args.db)
    try:
        start = time.monotonic()
        while True:
            before = time.monotonic()
            print(json.dumps(sample(args,cmd,db),separators=(",",":"),allow_nan=False),flush=True)
            if before + args.interval > start + args.duration + .05:
                break
            time.sleep(max(0,before+args.interval-time.monotonic()))
    finally:
        db.close()


if __name__ == "__main__":
    main()
