"""Compare matched commerce fixtures in an isolated V3 lab. Docker by default."""
import argparse
from contextlib import contextmanager, nullcontext
from concurrent.futures import ThreadPoolExecutor
import ipaddress
import json
import math
from pathlib import Path
import subprocess
import sys
import tempfile
import time

sys.path.insert(0,str(Path(__file__).resolve().parent))
import checkpoint
from compute import require
import core_pg
import p8_control as lab
import v3
import v3_capacity as load
import v3_smoke

# Two independent, identically seeded sets avoid deleting or rewinding sales.
def fixture(prefix):
    return load.SEED.replace("p5_",prefix).replace("now()-i*", "timestamptz '2026-01-01 00:00:00+00'-i*")


def disk_sample(raw):
    import re
    ops=millis=0
    for row in raw.splitlines():
        fields=row.split()
        if len(fields)>=14 and re.fullmatch(r"(?:[vs]d[a-z]+|nvme[0-9]+n[0-9]+)",fields[2]):
            ops+=int(fields[3])+int(fields[7])
            millis+=int(fields[6])+int(fields[10])
    return ops,millis


def component_usage(call, hosts):
    # Read cumulative counters directly. Kubelet summary snapshots can lag a short stage.
    pods=json.loads(call("get","pods","-o","json"))["items"]
    ids={}
    for pod in pods:
        host=pod["spec"].get("nodeName")
        if host not in hosts:
            continue
        for status in pod["status"].get("containerStatuses",[]):
            if not status.get("ready"):
                continue
            cid=status["containerID"].split("://")[-1]
            key=host.rsplit("-",1)[-1]+"/"+status["name"]
            ids[cid]=(key,cid)
    def values(host):
        raw=lab.docker("exec",host,"sh","-ec",r"""
find /sys/fs/cgroup -name cpu.stat -exec awk '$1=="usage_usec"{print FILENAME,$2}' {} +
""")
        import re
        result={}
        for line in raw.splitlines():
            path,value=line.rsplit(None,1)
            match=re.search(r"([0-9a-f]{64})(?:[.]scope)?/cpu[.]stat$",path)
            if match and match[1] in ids:
                key,cid=ids[match[1]]
                result[cid]=(key,int(value))
        return result
    with ThreadPoolExecutor(len(hosts)) as pool:
        return {cid:row for result in pool.map(values,hosts) for cid,row in result.items()}


def database_counters(call,writer):
    wal=int(core_pg.sql(call,writer,"supabase_admin",
        "SELECT pg_wal_lsn_diff(pg_current_wal_insert_lsn(),'0/0')::bigint"))
    raw=call("exec","deployment/"+writer,"-c","db-metrics","--","node","-e",
             "fetch('http://127.0.0.1:9187/metrics').then(r=>r.text()).then(console.log)")
    metrics={k:float(v) for k,v in (line.split() for line in raw.decode().splitlines()
                                    if line.startswith("sbi_"))}
    require(metrics.get("sbi_pool_up")==metrics.get("sbi_pg_up")==1,"missing DB metrics")
    return dict(wal=wal,wait=metrics["sbi_pool_wait_seconds_total"],lag=metrics.get("sbi_pg_replay_lag_bytes"))


def counters(call,args,writer):
    db=database_counters(call,writer)
    if getattr(args,"target",None):
        require(db["lag"] is not None,"missing replay lag")
        return dict(**args.target.resources(),**db)
    return dict(**host_counters(call,args),**db)


def host_counters(call,args,*,components_enabled=True):
    hosts=[args.database_node,args.application_node,*args.replica_node,*getattr(args,"reader_node",[])]
    if getattr(args,"meter_node",None):
        hosts.append(args.meter_node)
    components=component_usage(call,hosts) if components_enabled and getattr(args,"meter_node",None) else {}
    def usage(host):
        data=lab.docker("exec",host,"sh","-ec",
             """cd /sys/fs/cgroup
awk '$1=="usage_usec"{print $2}' cpu.stat
awk '$1=="nr_throttled"{n=$2}END{print n+0}' cpu.stat
cat memory.current
awk '{for(i=1;i<=NF;i++) if($i~/^wbytes=/){split($i,a,"=");n+=a[2]}}END{printf "%.0f\\n",n}' io.stat""")
        return list(map(int,data.split()))
    with ThreadPoolExecutor(len(hosts)) as pool:
        readings=list(pool.map(usage,hosts))
        cpu,_,memory,disk=map(sum,zip(*readings))
        nodes={h.rsplit("-",1)[-1]:row[:2] for h,row in zip(hosts,readings)}
        require(len(nodes)==len(hosts),"duplicate node label")
    # The K3s nodes share a Docker Linux VM. Sample its physical disks once.
    io=lab.docker("exec",args.database_node,"cat","/proc/diskstats")
    operations,elapsed=disk_sample(io)
    return dict(components=components,nodes=nodes,operations=operations,ioMillis=elapsed,cpu=cpu,memory=memory,disk=disk)


def peaks(call,seconds):
    from urllib.parse import quote
    selector='{job="shop-db",__name__=~"sbi_(pool_(waiting|clients|backends)|pg_replay_lag_bytes)"}'
    url="http://127.0.0.1:9090/api/v1/query?query="+quote(
        f"{selector}[{max(6,math.ceil(seconds))}s]",safe="")
    result=json.loads(call("exec","deployment/shop-db-prom","--","/bin/wget",
                           "-T","3","-qO-",url,timeout=10))
    require(result["status"]=="success","missing Prometheus data")
    # A range selector retains each metric name. max_over_time would drop
    # __name__ and collide for metrics sharing the same job and instance.
    values={}
    for row in result["data"]["result"]:
        key=row["metric"]["__name__"]
        samples=[float(value) for _,value in row["values"]]
        require(key not in values and samples and all(math.isfinite(v) and v>=0 for v in samples),
                "ambiguous or missing samples")
        values[key]=max(samples)
    require(set(values)=={"sbi_pool_clients","sbi_pool_backends","sbi_pool_waiting","sbi_pg_replay_lag_bytes"}
            and all(math.isfinite(v) and v>=0 for v in values.values()),"incomplete pool or WAL samples")
    return values


def stage_resources(start,end,*,target=False):
    wait=end["wait"]-start["wait"]
    wal=end["wal"]-start["wal"]
    require(math.isfinite(wait) and wait>=0 and wal>=0,"invalid database counters")
    values=dict(**host_delta(start,end),poolWaitSeconds=wait,walBytes=wal,endReplayLagBytes=end["lag"])
    if target:
        values["writerDiskAwaitMs"]=values.pop("vmDiskAwaitMs")
    return values


def report(result, start, end, hourly):
    return verified_report(result,stage_resources(start,end),hourly)


def verified_report(result,resources,hourly):
    stages=result["stages"]
    total=sum(row["success"] for row in stages)
    seconds=sum(row.get("measuredSeconds",row["seconds"]) for row in stages)
    measured=sum(row.get("measuredSuccess",row["success"]) for row in stages)
    require(total>=measured>0 and seconds>0,"invalid window")
    return dict(result,**resources,windowSeconds=seconds,
                replicaCatalogShare=sum(s["sources"]["replica"] for s in stages)/sum(s["catalog"] for s in stages),
                estimatedCostPer1000=None if hourly is None else hourly*seconds/3600*1000/measured)


def host_delta(start,end):
    delta={key:end[key]-start[key] for key in ("cpu","disk")}
    require(min(delta.values())>=0,"host counter reset")
    operations=end.get("operations",0)-start.get("operations",0)
    elapsed=end.get("ioMillis",0)-start.get("ioMillis",0)
    require(operations>=0 and elapsed>=0,"disk counter reset")
    nodes={}
    for host,(cpu,throttled) in start.get("nodes",{}).items():
        after,count=end["nodes"][host]
        require(after>=cpu and ((count is None and throttled is None) or
                (count is not None and throttled is not None and count>=throttled)),"node CPU counters reset")
        nodes[host]=dict(cpuSeconds=(after-cpu)/1e6,throttledPeriods=None if count is None else count-throttled)
    components={}
    for cid,(key,cpu) in start.get("components",{}).items():
        if cid not in end["components"]:
            continue
        label,after=end["components"][cid]
        require(label==key and after>=cpu,"component CPU reset")
        components[key]=components.get(key,0)+(after-cpu)/1e6
    return dict(componentCpuSeconds=components,nodes=nodes,vmDiskAwaitMs=elapsed/operations if operations else None,
                cpuSeconds=delta["cpu"]/1e6,endMemoryBytes=end["memory"],diskWriteBytes=delta["disk"])


LEVELS=(12,48,96)
CLI_SPLIT="p5b_cli_remote_96_"
WARM_SPLIT="p5b_warm_remote_96_"
OLD_SPLIT="p5b_pool8_remote_96_"
REPLICATION="p5_repl_remote_96_"


def capacity_summary(summary,environment):
    """Compare only matched steady windows. Unknown rates stay unset."""
    primary,split=(summary[key]["stages"] for key in ("primary","split"))
    require(summary["drained"] and len(primary)==len(split)==len(LEVELS)
            and len(summary["requestedSecondsPerStage"])==len(LEVELS),"incomplete capacity run")
    comparisons=[]
    for n,seconds,a,b in zip(LEVELS,summary["requestedSecondsPerStage"],primary,split):
        for row in (a,b):
            require(row["concurrency"]==n and row["measuredSeconds"]==seconds
                    and row["client"]=="dedicated" and row["inventory"]
                    and row["orders"]==row["verified_orders"] and not row["failed"] and not row["timeouts"]
                    and row["measuredSuccess"]>0,
                    "unverified or mismatched capacity window")
            for kind in ("catalog","buy"):
                latency=row["requestLatency"].get(kind,{})
                p95,p99=latency.get("p95_ms"),latency.get("p99_ms")
                require(all(type(v) in (float,int) and math.isfinite(v) for v in (p95,p99))
                        and 0<p95<=p99,"missing or invalid latency percentiles")
        require(a["writerPool"]==b["writerPool"] and a["replicaCatalogShare"]==0
                and 0<b["replicaCatalogShare"]<=1,"invalid routing control")
        comparisons.append(dict(concurrency=n,seconds=seconds,
            throughputDeltaPct=round(100*(b["measuredSuccess"]/a["measuredSuccess"]-1),2),
            replicaCatalogShare=b["replicaCatalogShare"],
            **{f"{kind}P{pct}DeltaMs":round(b["requestLatency"][kind][f"p{pct}_ms"]
                                          -a["requestLatency"][kind][f"p{pct}_ms"],2)
               for kind in ("catalog","buy") for pct in (95,99)},
            costPer1000AtHourlyRateOne={path:1000*seconds/(3600*r["measuredSuccess"])
                                       for path,r in (("primary",a),("split",b))}))
    return dict(environment=environment,comparisons=comparisons,
                requests=sum(r["requests"] for r in primary+split),
                verifiedOrders=sum(r["verified_orders"] for r in primary+split))


def reader_streams(sql,names):
    """Check the same streaming WAL senders span the primary-only control."""
    streams=json.loads(sql("""
        SELECT coalesce(json_agg(json_build_array(application_name,pid,backend_start)
                                 ORDER BY application_name),'[]'::json)
        FROM pg_stat_replication JOIN pg_stat_ssl USING(pid)
        WHERE usename='sbi_read_stream' AND sync_state='async' AND state='streaming' AND ssl"""))
    require([row[0] for row in streams]==sorted(names) and streams,"reader streams changed")
    return streams


def tables(split,diagnose=False):
    prefix="p5b_" if split else "p5_"
    return [prefix+str(n)+"_" for n in LEVELS]+([prefix+"remote_96_"] if diagnose else [])


def owned_target(path):
    """Check the same prerequisites for a dry check and a measured run."""
    from v3_capacity_target import Target
    target=Target(json.loads(path.read_text()),[p+"products" for p in tables(True)])
    db=database_counters(target.call,target.writer)
    require(all(isinstance(db[k],(float,int)) and math.isfinite(db[k]) and db[k]>=0
                for k in ("lag","wal","wait")),"missing writer counters")
    peaks(target.call,20)
    target.guard()
    target.check_idle()
    return target


def step_tables(count):
    return {n:f"p5b_step_{n}_12_" for n in range(1,count)}


def verify_replay(call,sql,client,reader,tick,targets):
    # Use a separate marker column value after inventory and receipts are verified.
    import re
    require(targets and all(re.fullmatch("shop-ro-[1-5]",name) for name in targets),
            "unrecognized replica")
    probe=load.CLIENT.split("const writes=")[0]+"""
async function get(){
 const r=await fetch(read+'p5b_12_products?id=eq.1&select=name',
   {headers:users[0].headers,signal:AbortSignal.timeout(3500)})
 const rows=await r.json()
 if(!r.ok || rows.length!==1 || rows[0].name!==opts.marker)throw Error('stale data')
 return r.headers.get('x-sbi-read-source')
}
Promise.all(Array.from({length:10},get)).then(v=>console.log(JSON.stringify(v))).catch(()=>process.exit(1))
"""
    def wait_for(expected,marker):
        deadline=time.monotonic()+90
        while sorted(tick()["healthy"])!=expected:
            require(time.monotonic()<deadline,"replica isolation or catch-up timeout")
            time.sleep(.5)
        sources=client(probe,dict(reader=reader,marker=marker))
        require(set(sources)==set(expected or ["primary"]),"unexpected read sources")
        return sources
    def cycle(withdraw,previous,marker,backlog=False):
        paused=[]
        try:
            for target in withdraw:
                core_pg.sql(call,target,"supabase_admin","SELECT pg_wal_replay_pause()")
                paused.append(target)
                lab.wait(lambda:core_pg.sql(call,target,"supabase_admin",
                         "SELECT pg_get_wal_replay_pause_state()")=="paused",seconds=15)
            sql(f"UPDATE public.p5b_12_products SET name='{marker}' WHERE id=1;" +
                ("CREATE TABLE p5_backlog AS SELECT md5(i::text) FROM generate_series(1,80000)i" if backlog else ""))
            for target in withdraw:
                require(core_pg.sql(call,target,"supabase_admin",
                        "SELECT name FROM public.p5b_12_products WHERE id=1")==previous,"missing stale marker")
            remaining=[name for name in targets if name not in withdraw]
            sources=wait_for(remaining,marker)
        finally:
            for target in paused:
                core_pg.sql(call,target,"supabase_admin","SELECT pg_wal_replay_resume()")
        return sources,wait_for(targets,marker)

    individual=[]
    previous="SKU-1"
    if len(targets) in (3,4,5):
        for i,name in enumerate(targets,1):
            marker=f"resumed-{i}"
            sources,rejoined=cycle([name],previous,marker)
            individual.append(dict(paused=name,serving=sources,rejoined=rejoined,marker=marker))
            previous=marker
            print("verified independent withdrawal and replay",name,flush=True)
    fallback,rejoined=cycle(targets,previous,"replayed",backlog=True)
    print("verified pause, primary fallback and replay",targets,flush=True)
    return dict(fallback=fallback,rejoined=rejoined,individual=individual)


def stream_client(args,ledger,primary,prefix,options):
    # The regular kubectl wrapper captures the entire response in RAM. Write a
    # round at a time to the exclusive local file, even if the client exits early.
    ledger.flush()
    offset=ledger.tell()
    command=(["kubectl","--kubeconfig",args.target.kubeconfig] if getattr(args,"target",None)
             else ["docker","exec",args.application_node,"kubectl"])
    cmd=[*command,"-n","lab","exec","pod/shop-load",
         "-c","load","--","node","-e",load.CLIENT.replace("p5_",prefix),primary,
         json.dumps(dict(options,stream=prefix))]
    result=subprocess.run(cmd,stdout=ledger,timeout=180+options["seconds"])
    require(result.returncode==0,"streaming client failed, inspect the partial ledger")
    return offset


def compare(call,args,journal,seconds,hourly,ledger,*,progress=None,dedicated_only=False,isolate=False,reader_call=None,pool_control=False,steady=None,reader_steps=False):
    record=journal.read()
    if progress is None:
        progress={"completed":[]}
    target=getattr(args,"target",None)
    require(record["namespace"]=="lab" and record["name"]=="shop" and
            (args.database_node.startswith("sbi-v3-") or
             (target is journal and steady and not isolate and not pool_control)),"disposable shop lab only")
    writer=record["database"]["failover"]["primary"]
    def sql(query):
        return core_pg.sql(call,writer,"supabase_admin",query)
    def address(role):
        obj=json.loads(call("get","service/shop-"+role,"-o","json"))
        ip=ipaddress.IPv4Address(obj["spec"]["clusterIP"])
        require(ip.is_private,"private service required")
        return str(ip)
    primary,reader=address("rest"),address("read")
    # Run the original P5 burst first. Use its own tables so it cannot change
    # either measured starting state.
    if seconds and not steady:
        progress["current"]=dict(path="burst")
        burst=load.run(call,record,observation=progress["current"],ledger=ledger)
        progress["burst"]=burst
        del progress["current"]
    else:
        burst=None
    if burst:
        print("burst",burst["verified_orders"],flush=True)
    diagnose=bool(getattr(args,"meter_node",None))
    require(not dedicated_only or (diagnose and 0<seconds<=30),"dedicated comparison needs a 1–30 second window")
    if diagnose:
        import elastic_services
        pod=dict(apiVersion="v1",kind="Pod",metadata=dict(name="shop-load",namespace="lab"),
            spec=dict(nodeName=args.meter_node,automountServiceAccountToken=False,enableServiceLinks=False,
              containers=[dict(name="load",image=elastic_services.IMAGES["storage"],imagePullPolicy="Never",
                command=["node","-e","setInterval(()=>{},30000)"],
                securityContext=dict(runAsNonRoot=True,runAsUser=10001,allowPrivilegeEscalation=False,
                                     readOnlyRootFilesystem=True,capabilities={"drop":["ALL"]}),
                env=[dict(name="AUTH_JWT_SECRET",valueFrom=dict(secretKeyRef=dict(name="shop-api",key="PGRST_JWT_SECRET")))])]))
        if target:
            target.create_load(pod,steady)
        else:
            call("create","-f","-",body=json.dumps(pod).encode())
        call("wait","pod/shop-load","--for=condition=Ready","--timeout=90s")
    require(not isolate or dedicated_only,"isolation requires a separate client")
    interval=v3.READER_POLL_SECONDS if isolate or steady else 1
    require(not pool_control or (isolate and record.get("initialRestPool")==16),
            "pool control requires a new isolated split installation")
    fixtures=tables(False,diagnose and not steady)+tables(True,diagnose and not steady)
    if reader_steps:
        require(not target and steady and 1<=steady[0]<=15,"reader steps require a short local window")
        fixtures.extend(step_tables(len(args.reader_node)).values())
    if steady:
        fixtures.extend(f"p5_burst_{n}_" for n in LEVELS)
    if diagnose and not steady:
        fixtures.append("p5_control_remote_96_")
    if isolate and reader_call:
        fixtures.append(CLI_SPLIT)
    if pool_control:
        fixtures.append(OLD_SPLIT)
    for prefix in fixtures+([WARM_SPLIT,REPLICATION] if isolate else []):
        sql(fixture(prefix))
    call("rollout","restart","deployment/shop-rest")
    call("rollout","status","deployment/shop-rest","--timeout=90s")
    def writer_pool():
        spec=json.loads(call("get","deployment/shop-rest","-o","json"))["spec"]
        app,=spec["template"]["spec"]["containers"]
        size,=[int(e["value"]) for e in app["env"] if e["name"]=="PGRST_DB_POOL"]
        require(spec["replicas"]==1 and app["name"]=="rest","unexpected REST layout")
        if steady:
            prepared,=[e["value"] for e in app["env"] if e["name"]=="PGRST_DB_PREPARED_STATEMENTS"]
            require(prepared=="false","REST statement policy changed")
        return size
    initial=writer_pool()
    require(initial==record.get("initialRestPool",16 if target else 8),"installed REST pool mismatch")
    def client(script,options,remote=False):
        target=("pod/shop-load","-c","load") if remote else ("deployment/shop-storage","-c","storage")
        return json.loads(call("exec",*target,"--","node","-e",
                         script,primary,json.dumps(options),timeout=180+seconds*6))
    def measure(split,*,single=None,short=False):
        try:
            return measure_stages(split,single=single,short=short)
        except Exception:
            stage=progress.get("current",{})
            if stage.get("table") and stage.get("phase")!="initialCounters":
                try:
                    if target:
                        target.guard()
                    batches=load.failure_batches(ledger,stage["table"],stage["concurrency"])
                    stage["settlement"]=load.reconcile_failure(sql,stage["table"],batches)
                except Exception as err:
                    stage["settlement"]=dict(status="unresolved",error=type(err).__name__)
            raise

    def measure_stages(split,*,single=None,short=False):
        stages=[]
        plan=zip(LEVELS+((96,) if diagnose else ()),tables(split,diagnose))
        if short:
            plan=[(n,f"p5_burst_{n}_") for n in LEVELS]
        elif steady:
            plan=[(12,single)] if single else zip(LEVELS,tables(split))
        elif single:
            plan=[(96,single)]
        elif dedicated_only:
            plan=[(96,tables(split,True)[-1])]
        for n,prefix in plan:
            if target:
                target.guard()
            remote=bool(steady) or "remote_" in prefix
            duration=0 if short else steady[LEVELS.index(n)] if steady else seconds
            options=dict(stages=[n],seconds=duration,diagnose=diagnose,ledger=True,fixedWindow=bool(duration))
            if split:
                options["reader"]=reader
            current=dict(table=prefix,concurrency=n,secondsRequested=duration,path="burst" if short else "split" if split else "primary",
                         phase="initialCounters",
                         verification="pending",client="dedicated" if remote else "storage")
            progress["current"]=current
            start=counters(call,args,writer)
            stamp=time.monotonic()
            def observe():
                # Allow one exporter refresh even for a sub-second request burst.
                time.sleep(2.6)
                current["phase"]="finalCounters"
                end=counters(call,args,writer)
                current["resources"]=stage_resources(start,end,target=bool(target))
                current["phase"]="prometheus"
                current["prometheusMax"]=peaks(call,time.monotonic()-stamp)
                current["phase"]="databaseAudit"
                audit=json.loads(sql(("SET statement_timeout='120s';\n" if steady else "")+load.AUDIT.replace("p5_",prefix)))
                current["database"]={key:audit[key] for key in ("orders","inventory","history")}
                return audit

            try:
                current["phase"]="load"
                if steady:
                    offset=stream_client(args,ledger,primary,prefix,options)
                else:
                    result=client(load.CLIENT.replace("p5_",prefix),options,remote)
                    ledger.write(json.dumps(dict(table=prefix,requests=result["ledger"],stage=result["stages"][0]))+"\n")
                    ledger.flush()
                    current["load"]=result["stages"][0]
            except Exception:
                # The client can exit after the server has committed. Observe
                # the database and host once, without retrying the workload.
                try:
                    observe()
                except Exception as sample_error:
                    current["observationError"]=dict(phase=current["phase"],error=type(sample_error).__name__)
                current["phase"]="load"
                raise
            audit=observe()
            current["phase"]="ledger"
            if steady:
                ledger.seek(offset)
                result=load.streamed_result(ledger,prefix,n,observation=current)
                ledger.seek(0,2)
            row,=result["stages"]
            current["phase"]="reconcile"
            verified=load.check(result,audit,comparison=True,stage=n)
            if not steady:
                keys=[key for _,_,_,key,_ in result["ledger"] if key]
                require(len(result["ledger"])==row["requests"]
                        and len(set(keys))==len(keys)==audit["orders"],
                        "order ledger mismatch")
            current["phase"]="resourcesAndRouting"
            stats=verified_report(verified,current["resources"],hourly)
            if target:
                target.guard()
            stats.pop("stages")
            require(row["measuredSuccess"]>0,"empty window")
            require(not split or stats["replicaCatalogShare"]>0,"no catalog request reached a replica")
            if steady:
                stats["preparedRest"]=False
                if split:
                    import v3_route
                    online=len(row["readerHits"])
                    stats["readerSocketsPerPod"]=v3_route.socket_limit(record,online)
                    stats["readerQueuedSocketsPerPod"]=v3_route.queued_socket_limit(record,online)
                else:
                    stats["readerSocketsPerPod"]=stats["readerQueuedSocketsPerPod"]=None
            stages.append(dict(row,client=current["client"],prometheusMax=current["prometheusMax"],
                               writerPool=writer_pool(),**stats))
            progress["completed"].append(dict(stages[-1],table=prefix))
            del progress["current"]
            print(prefix,json.dumps(stages[-1]),flush=True)
        if steady:
            return dict(stages=stages,verified_orders=sum(r["orders"] for r in stages))
        if single:
            return stages[0]
        local=[row for row in stages if row["client"]=="storage"]
        result=dict(stages=local,verified_orders=sum(r["orders"] for r in local))
        if diagnose:
            result["dedicatedClient96"]=stages[-1]
        return result

    if steady:
        # A Ready Pod does not imply that the service endpoint and the new
        # schema are already visible from the load node. No writes or retries
        # of measured requests are permitted during this preflight.
        progress["current"]=dict(path="burst",phase="endpoint")
        probe=load.READY.replace("p5_products","p5_burst_12_products")
        require(client(probe,{},True) is True,"load node cannot read the fixture")
        burst=measure(False,short=True)
        print("burst",burst["verified_orders"],flush=True)
    baseline=measure(False)
    # Only the generated catalog is allowed to go to a replica.
    with tempfile.TemporaryDirectory() as tmp, checkpoint.locked(Path(tmp)/"readers") as readers:
        def tick():
            if target:
                return target.observe()
            return v3.readers_tick(reader_call or call,record,readers)
        warm=load.CLIENT.split("const writes=")[0]+"""
Promise.all(Array.from({length:16},async()=>{
 for(let i=0;i<opts.warmRequests;i++){
 const res=await fetch(read+'p5b_12_products?limit=1',{headers:users[0].headers,signal:AbortSignal.timeout(3500)})
 if(!res.ok)throw Error(String(res.status))
 await res.text()
 }
})).then(()=>console.log('true')).catch(()=>process.exit(1))
"""
        deadline=time.monotonic()+210*len(args.reader_node)
        intermediate={}
        steps=step_tables(len(args.reader_node)) if reader_steps else {}
        while True:
            state=tick()
            print("warmup",state["healthy"],state.get("rps"),flush=True)
            count=len(state["healthy"])
            if count in steps and count not in intermediate:
                expected=sorted(state["healthy"])
                streams=reader_streams(sql,expected)
                with ThreadPoolExecutor(1) as pool:
                    job=pool.submit(measure,True,single=steps[count])
                    while not job.done():
                        require(sorted(tick()["healthy"])==expected,"reader changed during step")
                        time.sleep(interval)
                    row,=job.result()["stages"]
                require(streams==reader_streams(sql,expected) and sorted(row["readerHits"])==expected
                        and row["sources"]["primary"]==0,"incomplete read split during step")
                intermediate[count]=row
            if len(state["healthy"])==len(args.reader_node):
                require(intermediate.keys()==steps.keys(),"missing reader step")
                break
            require(time.monotonic()<deadline,"reader did not become ready")
            # Admission compares demand against upRps * active readers. Keep
            # the original per-reader warm-up pressure at the 3–5 node steps.
            client(warm,dict(reader=reader,warmRequests=48*max(1,len(state["healthy"]))))
            time.sleep(.5)
        with ThreadPoolExecutor(1) as pool:
            def monitored(offload,single=None,*,cli=False):
                job=pool.submit(measure,offload,single=single)
                while not job.done():
                    current=v3.readers_tick(call,record,readers) if cli else tick()
                    if not offload or isolate:
                        require(sorted(current["healthy"])==sorted(state["healthy"]),"reader changed during control")
                    time.sleep(interval)
                return job.result()
            if diagnose and not steady and 0<seconds<=30:
                baseline["primaryWithReaders96"]=monitored(False,"p5_control_remote_96_")
            split=monitored(True)
            if isolate:
                if reader_call:
                    # Same readers, load generator and window. Bracket the CLI
                    # control with two TLS samples to expose warm-up effects.
                    split["cli96"]=monitored(True,CLI_SPLIT,cli=True)
                if pool_control:
                    # Change only the writer's client pool in this disposable lab.
                    for size in (8,initial):
                        call("set","env","deployment/shop-rest",f"PGRST_DB_POOL={size}")
                        call("rollout","status","deployment/shop-rest","--timeout=90s")
                        require(writer_pool()==size and sorted(tick()["healthy"])==sorted(state["healthy"]),
                                "REST or reader changed during pool comparison")
                        if size==8:
                            split["previousPool96"]=monitored(True,OLD_SPLIT)
                split["warm96"]=monitored(True,WARM_SPLIT)
                # No reader requests in this window. Let the normal lease expire.
                # No changes to the controller, routing policy or reader processes.
                before=reader_streams(sql,state["healthy"])
                baseline["replicationOnly96"]=measure(False,single=REPLICATION)
                require(before==reader_streams(sql,state["healthy"]),"reader restarted during control")
                baseline["replicationOnly96"]["continuousStreams"]=len(before)
        replay=None if target else verify_replay(call,sql,client,reader,tick,sorted(state["healthy"]))
        deadline=time.monotonic()+150*len(args.reader_node)
        while tick()["members"]:
            require(time.monotonic()<deadline,"reader did not drain")
            time.sleep(1)
        require(not json.loads(call("get","pods","-l","sbi-read","-o","json"))["items"],
                "reader pods still running")
        require(sql("SELECT count(*) FROM pg_stat_replication WHERE sync_state='quorum'")=="2",
                "synchronous quorum changed")
    return dict(intermediate=intermediate,readerPollSeconds=interval,burst=burst,primary=baseline,split=split,replay=replay,hourlyCost=hourly,requestedSecondsPerStage=steady or seconds,readPolicy=record["identity"]["readPolicy"],drained=True)


def failed_report(progress,hourly,error):
    # Never serialize command lines, environment, tokens or exception messages.
    stage=progress.get("current")
    if stage:
        stage["verification"]="failed"
        row=stage.get("load",{})
        successes=row.get("measuredSuccess",0)
        stage["estimatedCostPer1000"]=(hourly*row["measuredSeconds"]/3.6/successes
            if hourly is not None and successes>0 else None)
    return dict(status="failed",error=type(error).__name__,hourlyCost=hourly,**progress)


def partial_load(path,stage):
    # If the client or telemetry failed before verification, recover only
    # complete rounds from this stage. Never synthesize a missing histogram.
    if not stage.get("table") or "load" in stage:
        return
    counts=dict(requests=0,failed=0,timeouts=0)
    with path.open() as ledger:
        for line in ledger:
            try:
                item=json.loads(line)
                if item["table"]!=stage["table"]:
                    continue
                if "stages" in item:
                    stage["load"],=item["stages"]
                    return
                if "stage" in item:
                    stage["load"]=item["stage"]
                    return
                statuses=[row[4] for row in item["requests"]]
            except (ValueError,TypeError,KeyError,IndexError):
                break
            counts["requests"]+=len(statuses)
            counts["failed"]+=sum(x!="ok" for x in statuses)
            counts["timeouts"]+=statuses.count("timeout")
    stage["partialLedger"]=counts


@contextmanager
def finish_load(target,progress):
    failed=False
    try:
        yield
    except BaseException:
        failed=True
        raise
    finally:
        if target is not None and target.load_uid:
            try:
                target.cleanup()
            except Exception as exc:
                progress["cleanup"]={"status":"failed","error":type(exc).__name__}
                if not failed:
                    raise


@contextmanager
def record_failures(output,hourly):
    progress={"completed":[]}
    try:
        yield progress
    except Exception as exc:
        try:
            partial_load(output.with_suffix(".orders.jsonl"),progress.get("current",{}))
        except (OSError,UnicodeError):
            progress["ledgerUnavailable"]=True
        with output.open("x") as out:
            json.dump(failed_report(progress,hourly,exc),out,indent=2,allow_nan=False)
        raise


if __name__=="__main__":
    parser=argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--local-reads",action="store_true",help="Exercise the local K3s TLS client for reader observations")
    parser.add_argument("--diagnose",action="store_true",help="Repeat both 96-client stages from a separate worker")
    parser.add_argument("--isolate",action="store_true",help="Use watch cadence, repeat split, then test primary with replication alone")
    parser.add_argument("--dedicated-only",action="store_true",help="Measure only the three independent 96-client paths (1–30 seconds)")
    parser.add_argument("--bind-images",action="store_true",help="Mount the temporary image archive directory read-only on each lab node")
    parser.add_argument("--pool-control",action="store_true",help="Repeat split with the previous writer pool in the isolated lab")
    parser.add_argument("--services",action="store_true",help="Exercise Auth, Storage and REST together after the comparison")
    parser.add_argument("--move",action="store_true",help="After drain, perform planned migration and reverse with the commerce tables, then probe service pools")
    parser.add_argument("--reader-steps",action="store_true",help="Local only: measure 12 clients at each intermediate reader count, 30s cooldown")
    parser.add_argument("--readers",type=int,choices=range(1,6),default=1)
    parser.add_argument("--seconds",type=int,default=0,help="Equal measurement window per stage on both paths. Zero runs 20 requests per client.")
    parser.add_argument("--steady-seconds",type=int,nargs=3,metavar=("N12","N48","N96"),
                        help="Stream matched 12/48/96-client windows from a dedicated worker, 1–3600 seconds each")
    parser.add_argument("--target-lab",type=Path,help="Owned disposable lab/shop JSON. Seeds the empty project and restarts REST.")
    parser.add_argument("--hourly-cost",type=float,help="Total hourly rate for all lab nodes in your chosen currency")
    mode=parser.add_mutually_exclusive_group(required=True)
    mode.add_argument("--output",type=Path)
    mode.add_argument("--check-only",action="store_true",
                      help="Check the owned lab without creating a Pod, seeding tables or restarting REST.")
    options=parser.parse_args()
    if options.check_only:
        if not options.target_lab or any((options.seconds,options.steady_seconds,options.move,
                options.services,options.bind_images,options.local_reads,options.pool_control,
                options.diagnose,options.dedicated_only,options.reader_steps,options.isolate,
                options.hourly_cost is not None,options.readers!=1)):
            parser.error("--check-only requires --target-lab and no load options")
        checked=owned_target(options.target_lab)
        print(json.dumps(dict(mode="check-only",project="lab/shop",readers=len(checked.args.reader_node),
                              nodes=len(checked.members),loadStarted=False)))
        sys.exit(0)
    if options.reader_steps:
        require(not options.target_lab and options.readers>1 and options.steady_seconds and
                1<=options.steady_seconds[0]<=15,"reader steps require 2–5 local readers and 1–15 seconds at 12 clients")
    if options.target_lab:
        require(options.steady_seconds and not (options.services or options.move or options.local_reads
                or options.bind_images or options.pool_control),"target lab is only for steady capacity testing")
    if options.steady_seconds:
        require(not (options.seconds or options.isolate or options.dedicated_only or options.diagnose)
                and all(1<=s<=3600 for s in options.steady_seconds),
                "steady mode requires three 1–3600 second windows and no diagnostic mode")
        options.diagnose=True
    require(not options.pool_control or options.isolate,"--pool-control requires --isolate")
    if options.isolate:
        options.dedicated_only=True
    if options.dedicated_only:
        options.diagnose=True
        require(0<options.seconds<=30,"--dedicated-only requires --seconds 1–30")
    require(0<=options.seconds<=300 and (options.hourly_cost is None or
            math.isfinite(options.hourly_cost) and options.hourly_cost>=0),"invalid duration or hourly cost")
    require(not options.output.exists() and options.output.parent.is_dir(),"choose a new report path")
    receipts=options.output.with_suffix(".orders.jsonl")
    require(receipts!=options.output and not receipts.exists(),"choose a new ledger path")
    movement=options.output.with_suffix(".move.json")
    require(not options.move or (not movement.exists() and movement!=options.output),"choose a new migration path")
    def run(call,args,journal):
        transport=nullcontext((None,None))
        if options.local_reads:
            import v3_reader_lab
            transport=v3_reader_lab.observations(call,args)
        target=getattr(args,"target",None)
        with record_failures(options.output,options.hourly_cost) as progress:
            with finish_load(target,progress),receipts.open("x+") as ledger,transport as (read,stats):
                summary=compare(call,args,journal,options.seconds,options.hourly_cost,ledger,progress=progress,
                                dedicated_only=options.dedicated_only,isolate=options.isolate,reader_call=read,
                                pool_control=options.pool_control,steady=options.steady_seconds,reader_steps=options.reader_steps)
                if stats:
                    summary["observations"]=stats
                if options.steady_seconds:
                    summary["capacity"]=capacity_summary(summary,"owned-lab" if options.target_lab else "docker-shared-vm")
            if target is not None:
                require(target.load_uid is None,"load cleanup incomplete")
                summary["loadPodRemoved"]=True
        with options.output.open("x") as out:
            json.dump(summary,out,indent=2,allow_nan=False)
        if options.move:
            import v3_move_smoke
            moves=v3_move_smoke.verify(call,args,journal)
            with movement.open("x") as out:
                json.dump(moves,out,indent=2,allow_nan=False)
        if options.services or options.move:
            import v3_pool_traffic
            print("API pools",json.dumps(v3_pool_traffic.verify(call,journal.read(),peaks)),flush=True)
    routed=tables(True,options.diagnose and not options.steady_seconds)+([WARM_SPLIT] if options.isolate else [])
    if options.isolate and options.local_reads:
        routed.append(CLI_SPLIT)
    if options.pool_control:
        routed.append(OLD_SPLIT)
    if options.reader_steps:
        routed.extend(step_tables(options.readers).values())
    allowed=[p+"products" for p in routed]
    if options.target_lab:
        lab_target=owned_target(options.target_lab)
        run(lab_target.call,lab_target.args,lab_target)
    else:
        v3_smoke.run(run,meter_worker=options.diagnose,bind_images=options.bind_images,readers=options.readers,
                     reader_policy=dict(eventualTables=allowed,cooldown=30 if options.reader_steps else 60))
