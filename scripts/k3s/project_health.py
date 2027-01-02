"""Read-only cluster observations. Never elect, enroll, reconcile or change routing."""
import http.client
import json
import re
import time

import checkpoint
import cluster_join
from compute import require
import compute_nodes
import core_pg
import project_starter
import runtime_topology
import standard_entry
import starter_controller
import v3_evolve
import v3_recovery


def linearizable():
    client = http.client.HTTPConnection("127.0.0.1",2381,timeout=2)
    try:
        client.request("GET","/readyz/linearizable_read")
        response = client.getresponse()
        return response.status == 200 and response.read(16).strip() == b"ok"
    except (OSError,http.client.HTTPException):
        return None
    finally:
        client.close()


def probe(args, root, now, out=None):
    # Only consume a local, operator-provisioned monitor receipt. No URL from
    # a client or a cluster object is fetched by this privileged process.
    # A dedicated guard sees its own bind mount. Host-side Installer checks
    # must use that same directory, not a co-located project's probe state.
    path = getattr(args,"starter_state",cluster_join.STARTER_STATE)/("probe-"+args.operation+".json")
    if not path.exists():
        return "unknown"
    value = cluster_join._root_json(path)
    expiry = value.pop("certificateExpires",None)
    require(expiry is None or type(expiry) is int and value["at"] < expiry <= value["at"]+86400*3650,
            "invalid probe certificate")
    host = project_starter.entry_binding(args,root,preview=True)[0]
    require(value == dict(identity=v3_recovery.bind(root),host=host,at=value["at"],ok=value["ok"])
            and type(value["ok"]) is bool and type(value["at"]) is int and value["at"] <= now+2,
            "foreign probe")
    if out is not None:
        out["externalAt"] = value["at"]
    if now-value["at"] > 60:
        return "stale"
    if expiry is not None and out is not None:
        out["externalCertificateDays"] = (expiry-now)//86400
    return "ready" if value["ok"] else "failed"


def controller(call,root,r,out):
    layout = r["identity"]
    binding = root.get("pairedController")
    if not binding:
        out["controller"] = "disabled" if not layout.get("witness") and layout.get("starterRole") else "unknown"
        return
    require(binding == dict(starter_controller._binding(r),uid=binding["uid"]) and binding["uid"],
            "controller binding changed")
    member = starter_controller.Member(call,binding,layout["db"]["name"])
    member._load()  # no mirror, no election, no CAS
    state = member.state
    current = state["record"]
    require(checkpoint._binding(current)==checkpoint._binding(r) and current["keysUID"]==r["keysUID"]
            and runtime_topology.same_observation(r,current), "controller journal conflict")
    if not state["holder"]:
        require(state["term"]==0 and not state["busy"], "missing controller holder")
        out["controller"] = "vacant"
        return
    owner=state["holder"]
    if "maintenance" in state:
        pin=state["maintenance"]
        receipt=root["runtimeMaintenance"]
        require(state["busy"] and owner=="maintenance/"+receipt["nonce"]
                and pin==dict(holder=receipt["binding"]["holder"],nonce=receipt["nonce"])
                and receipt["binding"]["controller"]==binding and state["term"]==receipt["binding"]["election"],
                "foreign maintenance holder")
        owner=pin["holder"]
    holder, nonce = owner.split("/")
    require(holder in (layout["db"]["name"],layout["replicas"][0]["name"])
            and re.fullmatch("[a-f0-9]{32}",nonce) and state["term"]>0, "foreign controller")
    observed=member.obj["metadata"]["annotations"].get(starter_controller.KEY+"-observed")
    if observed is not None:
        require(re.fullmatch("[0-9]{1,11}",observed),"invalid controller timestamp")
        out["heartbeat"]=int(observed)
    out.update(controller="busy" if state["busy"] else "recorded",holder=holder,term=state["term"])
    # Only the redacted fields in out are exposed by the health API. Release
    # callers also bind the exact holder instance and immutable Secret scope.
    return member


def writer(call,r,state,system):
    name = r["name"]+"-pg"
    route = v3_evolve._get(call,r,"service/"+name)
    dep = v3_evolve._get(call,r,"deployment/"+state["primary"])
    selector = state["selector"]
    require(selector and route["metadata"]["uid"]==state["serviceUID"] and route["spec"]["selector"]==selector
            and dep["metadata"]["uid"]==state["uid"] and dep["spec"]["replicas"]==1
            and dep["spec"]["template"]["spec"]["nodeName"]==state["anchor"]["name"],
            "writer identity conflict")
    endpoints = json.loads(call("get","endpoints/"+name,"-o","json"))
    addresses = [a for s in endpoints.get("subsets",[]) for a in s.get("addresses",[])]
    require(len(addresses)==1 and not any(s.get("notReadyAddresses") for s in endpoints["subsets"]),
            "ambiguous write route")
    target = addresses[0]["targetRef"]
    pod = json.loads(call("get","pod/"+target["name"],"-o","json"))
    m = pod["metadata"]
    require(target["kind"]=="Pod" and target["uid"]==m["uid"] and target["namespace"]==r["namespace"]
            and not m.get("deletionTimestamp") and pod["spec"]["nodeName"]==state["anchor"]["name"]
            and pod["status"]["podIP"]==addresses[0]["ip"] and all(m["labels"].get(k)==v for k,v in selector.items()),
            "foreign writer endpoint")
    owner, = m["ownerReferences"]
    require(owner["kind"]=="ReplicaSet" and owner["controller"],"unexpected writer owner")
    rs = json.loads(call("get","replicaset/"+owner["name"],"-o","json"))["metadata"]
    parent, = rs["ownerReferences"]
    require(rs["uid"]==owner["uid"] and parent["kind"]=="Deployment" and parent["controller"]
            and parent["uid"]==state["uid"] and parent["name"]==state["primary"],"writer owner changed")
    actual = core_pg.sql(call,state["primary"],"supabase_admin",
        "SELECT system_identifier FROM pg_control_system() WHERE NOT pg_is_in_recovery() "
        "AND current_setting('transaction_read_only')='off' AND current_setting('fsync')='on' "
        "AND current_setting('synchronous_commit') IN ('on','remote_apply')")
    require(actual==system and actual.isdigit(),"writer system mismatch")
    return state["anchor"]["name"]


def sample(args,call,root,*,read=linearizable,out=None):
    now = int(time.time())
    if out is None:
        out = {}
    out.update(at=now,blocked="identity")
    if root["identity"].get("single"):
        project_starter._bound(args,root)
    else:
        require(root["identity"]["replicas"] and root["identity"]["db"]["ip"]==args.server
                and (root["name"],root["namespace"],root["operation"])==(args.project,args.namespace,args.operation)
                and (root["identity"]["cluster"],root["identity"]["namespaceUID"])==(args.cluster,args.namespace_uid),
                "foreign project")
    evolution = root.get("evolution",{})
    require(evolution.get("phase") in (None,"cancelled","complete"),"transition in progress")
    r = evolution["ha"] if evolution.get("phase")=="complete" else root
    require(r["installed"] and v3_recovery.bind(r)==v3_recovery.bind(root),"project changed")
    v3_recovery.check(call,r)
    layout = r["identity"]
    out["blocked"] = "quorum"
    inventory = compute_nodes._inventory(call)
    pins = [layout["db"],*layout.get("replicas",[])]
    if layout.get("witness"):
        pins.append(layout["witness"])
    voters = {n["name"]:n for n,obj in inventory if "node-role.kubernetes.io/etcd" in obj["metadata"]["labels"]}
    if layout.get("starterRole") or layout.get("single"):
        require(len(voters)==len(pins) and all(all(voters[p["name"]][k]==p[k] for k in ("ip","uid"))
                for p in pins),"unregistered voter")
    require(voters, "no registered etcd voters")
    proof = read()
    quorum = "unknown" if proof is None else "ready" if proof and call("get","--raw=/readyz/etcd").strip()==b"ok" else "failed"
    out.update(quorum=quorum,voters=len(voters),blocked="external")
    out.update(external=probe(args,root,now,out),blocked="gateway")
    out.update(gateway=standard_entry.status(call,root)["phase"],blocked="controller")
    controller(call,root,r,out)
    out["blocked"] = "writer"
    if layout.get("single"):
        state,_ = v3_evolve._guard(call,r)
        state["selector"] = {"sbi-v3-database":r["operation"]}
        out.update(writer=writer(call,r,state,state["system"]),sync=0,expected=0)
    else:
        db = r["database"]
        state = db["failover"]
        v3_recovery.registered_receivers(r)
        require(state["phase"]=="watch" and not r.get("migration"),"writer transition")
        require(layout.get("witness") or not layout.get("starterRole") or not state.get("armed"),
                "pair cannot be armed")
        out.update(writer=writer(call,r,state,db["replication"]["identity"]["system"]),
                   expected=len(state["followers"]))
        out["blocked"] = "sync"
        v3_recovery.check_streams(call,r,lambda q: core_pg.sql(call,state["primary"],"supabase_admin",q))
        out["sync"] = out["expected"]
    out.pop("blocked")
    return out


def observe(args,call):
    out = dict(at=int(time.time()),blocked="identity")
    try:
        path = project_starter._state(args)
        root = checkpoint.snapshot(path)
        sample(args,call,root,out=out)
        try:
            out["operations"]=telemetry(call,root)
        except (KeyError,TypeError,ValueError,RuntimeError,OSError,IndexError):
            out["inventoryUnavailable"]=True
        if not runtime_topology.same_observation(root,checkpoint.snapshot(path)):
            return dict(at=out["at"],blocked="identity")
    except (KeyError,TypeError,ValueError,RuntimeError,OSError,IndexError):
        # Stop at the first failed boundary. Never convert partial results to
        # an election decision, nor disclose SQL or a raw exception.
        out.setdefault("blocked","identity")
    return out


def resources(call, record):
    """Return only owned replicas and UID-matched ready service endpoints."""
    import capacity
    import topology
    name,ns,owner = record["name"],record["namespace"],record["operation"]
    page = json.loads(call("get","deployments,replicasets,pods,services,horizontalpodautoscalers.autoscaling,endpointslices.discovery.k8s.io",
                           "-o","json",timeout=8))
    require(not page.get("metadata",{}).get("continue"),"partial inventory")
    items = [o for o in page["items"] if o["metadata"]["namespace"]==ns and not o["metadata"].get("deletionTimestamp")]
    def owned(kind):
        return {o["metadata"]["name"]:o for o in items if o["kind"]==kind and
                o["metadata"].get("annotations",{}).get(cluster_join.OWNER)==owner}
    services = owned("Service")
    deployments = owned("Deployment")
    sets = {o["metadata"]["uid"]:capacity._owner(o,"Deployment") for o in items if o["kind"]=="ReplicaSet"}
    pods = [o for o in items if o["kind"]=="Pod"]
    endpoints = {}
    for o in items:
        if o["kind"]!="EndpointSlice":
            continue
        m=o["metadata"]
        service=m.get("labels",{}).get("kubernetes.io/service-name")
        if service not in services:
            continue
        ref, = [r for r in m["ownerReferences"] if r.get("controller")]
        require(ref["kind"]=="Service" and ref["uid"]==services[service]["metadata"]["uid"],"foreign endpoint slice")
        # Kubernetes can serialize the empty slice of a drained Service as null.
        entries = o.get("endpoints")
        if entries is None:
            continue
        require(isinstance(entries,list),"invalid endpoint list")
        for ep in entries:
            if ep["conditions"].get("ready") and not ep["conditions"].get("terminating"):
                target=ep["targetRef"]
                require(target["kind"]=="Pod" and target["namespace"]==ns,"foreign endpoint")
                endpoints.setdefault(service,set()).add(target["uid"])
    grouped, advertised = {}, set()
    rows, signals, verified = [],{},set()
    for dep,obj in sorted(deployments.items()):
        if not dep.startswith(name+"-"):
            continue
        role = dep[len(name)+1:]
        members = [p for p in pods if sets.get(capacity._owner(p,"ReplicaSet"))==obj["metadata"]["uid"]]
        grouped[dep] = members
        instances = []
        for pod in members:
            meta = pod["metadata"]
            verified.add(meta["uid"])
            routes = sorted(k for k,v in endpoints.items() if meta["uid"] in v)
            containers=[]
            for c in pod.get("status",{}).get("containerStatuses",[]):
                digest = re.search(r"sha256:[a-f0-9]{64}$", c.get("imageID",""))
                containers.append(dict(name=c["name"],ready=c["ready"],restarts=c["restartCount"],
                                       digest=digest[0] if digest else ""))
            instances.append(dict(node=pod["spec"].get("nodeName",""),pod=meta["name"],ready=topology._ready(pod),
                                  services=routes,containers=containers))
        rows.append(dict(name=dep,desired=obj["spec"]["replicas"],pods=instances))
    for service,uids in endpoints.items():
        if service in deployments:
            require(uids<=verified,"unowned service endpoint")
    require(rows and len(rows)<=64 and len(verified)<=128,"invalid inventory")
    try:
        api=json.loads(call("get","--raw","/apis/custom.metrics.k8s.io/v1beta1",timeout=3))
        available={o["name"] for o in api["resources"]}
        for role,(metric,key) in [*capacity.OBSERVATIONS.items(),("rest",("sbi_rest_latency_ms","restLatencyMs")),
                                  ("rest",("sbi_gateway_errors_percent","gatewayErrors"))]:
            dep=deployments.get(name+"-"+role)
            if not dep or "pods/"+metric not in available:
                continue
            advertised.add(key)
            members=grouped[name+"-"+role]
            if not members or len(members)!=dep["spec"]["replicas"] or not all(topology._ready(p) for p in members):
                continue
            values=capacity.business_samples(call,ns,name,role,members,metric,dep["spec"]["selector"]["matchLabels"])
            signals[key]=round(max(values) if key in ("restLatencyMs","gatewayErrors") else sum(values),3)
    except (ValueError,KeyError,RuntimeError,TypeError,OSError):
        signals={}
    import business_signals
    writer=record.get("database",{}).get("failover",{}).get("primary",name+"-pg")
    business_signals.collect(call,name,ns,deployments,grouped,signals,advertised,writer)
    missing=False
    legacy=False
    for obj in items:
        if obj["kind"]!="HorizontalPodAutoscaler":
            continue
        target=obj["spec"]["scaleTargetRef"]["name"]
        if target not in deployments:
            continue
        if not any(c["type"]=="ScalingActive" and c["status"]=="True" for c in obj.get("status",{}).get("conditions",[])):
            missing=True
        role=target.removeprefix(name+"-")
        if role not in capacity.BUSINESS:
            continue
        try:
            cpu,demand,combined=capacity.metric_policy(role,obj["spec"]["metrics"])
            if demand is None:
                continue
            legacy|=not combined
            if capacity.BUSINESS[role][1] not in signals:
                missing=True
            elif combined:
                metric=capacity.pressure_metric(role,cpu,demand)["pods"]["metric"]
                values=capacity.business_samples(call,ns,name,role,grouped[target],metric["name"],
                                                 selector_labels=metric["selector"]["matchLabels"])
                missing|=len(set(values))!=1
        except (ValueError,KeyError,RuntimeError,TypeError,IndexError,OSError):
            missing=True
    result=dict(workloads=rows,signals=signals,metricsMissing=missing,legacyMetrics=legacy)
    ref=name+"-realtime"
    if ref in deployments or record.get("realtimePair"):
        import realtime_pair
        try:
            result["realtime"]=realtime_pair.observation(call,record,deployments[ref],grouped[ref],
                                                          services[ref],endpoints.get(ref,set()))
        except (ValueError,KeyError,RuntimeError,TypeError,IndexError,OSError):
            result["realtime"]=dict(phase="unverified")
    return result


def node_disks(call):
    from datetime import datetime, timezone
    from concurrent.futures import ThreadPoolExecutor
    def inventory():
        return {n["name"]:n["uid"] for n,_ in compute_nodes._inventory(call)}
    pins=inventory()
    require(pins and all(uid and re.fullmatch("[a-z0-9][a-z0-9.-]{0,252}", n)
                         for n,uid in pins.items()),"invalid disk inventory")
    def read(name):
        try:
            obj=json.loads(call("get","--raw=/api/v1/nodes/"+name+"/proxy/stats/summary",timeout=3))["node"]
        except (ValueError,KeyError,TypeError,RuntimeError,OSError):
            return name,None
        require(obj["nodeName"]==name,"foreign disk sample")
        fs=obj.get("fs") or {}
        try:
            stamp=datetime.fromisoformat(fs["time"].replace("Z","+00:00"))
            age=(datetime.now(timezone.utc)-stamp).total_seconds()
            free,total=fs["availableBytes"],fs["capacityBytes"]
            if -5<=age<=60 and type(free) is int and type(total) is int and 0<=free<=total and total:
                return name,round(100*free/total,1)
        except (KeyError,TypeError,ValueError,AttributeError):
            pass
        return name,None
    with ThreadPoolExecutor(max_workers=4) as pool:
        result=dict(pool.map(read,sorted(pins)))
    require(inventory()==pins,"disk inventory changed")
    return result


def telemetry(call,root):
    import shutil
    import v3_pool
    import v3_metrics
    record=root.get("evolution",{}).get("ha") or root
    result=resources(call,record)
    result["nodeDisks"]=node_disks(call)
    # Only the managed gateway's public certificate is sampled.
    import standard_gateway,ssl,subprocess
    chain=standard_gateway.TLS_ROOT/root["operation"]/"fullchain.pem"
    if chain.is_file() and not chain.is_symlink():
        try:
            expiry=subprocess.run(["openssl","x509","-noout","-enddate","-in",str(chain)],
                capture_output=True,text=True,check=True,timeout=3).stdout.strip()
            result["certificateDays"]=int((ssl.cert_time_to_seconds(expiry.removeprefix("notAfter="))-time.time())//86400)
        except (ValueError,OSError,subprocess.SubprocessError):
            result["certificateDays"]=-1
    writer=record.get("database",{}).get("failover",{}).get("primary",record["name"]+"-pg")
    raw=core_pg.sql(call,writer,"supabase_admin","""SELECT json_build_array(
        current_setting('max_connections')::int, current_setting('superuser_reserved_connections')::int+
        coalesce(current_setting('reserved_connections',true)::int,0),
        count(*) FILTER (WHERE usename NOT IN ('authenticator','supabase_auth_admin','supabase_storage_admin')),
        (SELECT count(*) FROM pg_stat_replication), count(*),
        (SELECT max(pg_wal_lsn_diff(pg_current_wal_flush_lsn(),replay_lsn)) FROM ("""+v3_metrics.REPLICAS+""") replicas))
        FROM pg_stat_activity WHERE backend_type='client backend' HAVING NOT pg_is_in_recovery()""")
    maximum,reserved,direct,streams,used,lag=json.loads(raw)
    disk=shutil.disk_usage("/")
    result.update(used=used,usable=maximum-reserved,lagBytes=lag,diskFree=round(100*disk.free/disk.total,1))
    try:
        result["peak"]=v3_pool.backend_budget(maximum,reserved,direct,streams)["peak"]
    except ValueError:
        result["overBudget"]=True
    return result
