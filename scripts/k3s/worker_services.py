"""One approved setting at a time on the bound mixed pair.

Auth and Storage use a guarded surge. Realtime uses its single existing
tenant and never starts a competing replication consumer.
"""
from copy import deepcopy
from pathlib import Path
import re
import sys

import business_signals
import capacity
import core_pg
import elastic_services
from installer_host import decode, digest, encode, need
import realtime_pair
import runtime_catalog
import runtime_image
import standard_images
import topology
import v3_apps
import v3_dual
import v3_recovery
import v3_pool
import worker_change as change
import worker_ledger as ledger
import worker_realtime as recovery

HISTORY = "sbi.local/worker-settings"
RT = "realtime.maxConcurrentUsers"
ENV = {"auth.emailRate":("GOTRUE_RATE_LIMIT_EMAIL_SENT","2"),
       "auth.rateLimits.tokenRefresh":("GOTRUE_RATE_LIMIT_TOKEN_REFRESH","150"),
       "storage.fileLimit":("FILE_SIZE_LIMIT",None)}
ROLLING = dict(type="RollingUpdate",rollingUpdate=dict(maxSurge=1,maxUnavailable=0))


def valid(name,value):
    limit = 50 if name=="storage.fileLimit" else 100000 if name==RT else 1000000
    return (name in change.view.SERVICES and type(value) is str and
            bool(re.fullmatch("[1-9][0-9]{0,6}",value)) and int(value)<=limit)


# The join limit is a column of the live tenant. MAX_CONNECTIONS is not a
# substitute. Bind the row, other fields and MVCC version without exporting
# the tenant record or any credential, including into the private ledger.
TENANT = """external_id='realtime-dev' AND suspend IS FALSE AND NOT pg_is_in_recovery()
            AND (SELECT count(*) FROM _realtime.tenants)=1"""
FINGERPRINT = """encode(sha256(convert_to((to_jsonb(t)-'updated_at'-'max_concurrent_users')::text,
                  'UTF8')),'hex')"""
CACHE = 'Realtime.Tenants.Cache.get_tenant_by_external_id("realtime-dev")'
INVALIDATE = 'Realtime.Tenants.Cache.invalidate_tenant_cache("realtime-dev")'


def tenant(call,r):
    result = decode(realtime_pair.sql(call,r,f"""BEGIN READ ONLY; SET LOCAL search_path=pg_catalog;
        SELECT json_build_array(id::text,xmin::text,max_concurrent_users::text,{FINGERPRINT})
        FROM _realtime.tenants t WHERE {TENANT}; COMMIT;"""))
    ident,version,value,fingerprint = result
    need(re.fullmatch(r"[a-f0-9]{8}(?:-[a-f0-9]{4}){3}-[a-f0-9]{12}",ident) and
         re.fullmatch("[0-9]{1,10}",version) and re.fullmatch(change.HEX,fingerprint) and
         valid(RT,value),"ambiguous Realtime tenant")
    return dict(id=ident,version=version,value=value,fingerprint=fingerprint)


def cache(call,pin,row,*,invalidate=False,paired=False):
    if "members" in pin:
        need(len(pin["members"])==2,"incomplete cache update")
        values={cache(call,p,row,invalidate=invalidate,paired=True) for p in pin["members"].values()}
        need(len(values)==1,"inconsistent Realtime cache defaults")
        return values.pop()
    # Constant expressions only. No operator-controlled text enters RPC.
    expr = (INVALIDATE+"; " if invalidate else "")+"t = "+CACHE+""";
true = Realtime.Crypto.decrypt!(t.jwt_secret) == System.fetch_env!("API_JWT_SECRET")
limit = Application.fetch_env!(:realtime, :tenant_max_concurrent_users)
IO.write(t.id <> ":" <> Integer.to_string(t.max_concurrent_users) <> ":" <> Integer.to_string(limit))"""
    raw = call("exec","pod/"+pin["name"],"-c","realtime","--",*business_signals.realtime_rpc(expr,paired),timeout=8)
    ident,limit,default = raw.decode().strip().split(":")
    need(ident==row["id"] and limit==row["value"] and valid(RT,default),"Realtime cache or tenant changed")
    return default


def set_limit(call,r,pin,prior,value,seed):
    # Read and validate again here, even if the caller already did so.
    row = tenant(call,r)
    need(row==prior and valid(RT,value) and row["value"]!=value,"concurrent tenant change")
    # Reuse the complete registered signing and database comparison in
    # the same psql transaction as the only DML. A changed connection,
    # missing marker or mismatched system must abort before the UPDATE.
    identity = v3_recovery.verify_bound_writer(call,r).strip().removesuffix(";")
    result = realtime_pair.sql(call,r,fr"""BEGIN; SET LOCAL search_path=pg_catalog;
        SET LOCAL lock_timeout='1s'; SET LOCAL statement_timeout='3s';
        {identity}
        \gset
        \if :accepted
        LOCK TABLE _realtime.tenants IN SHARE ROW EXCLUSIVE MODE NOWAIT;
        LOCK TABLE _realtime.extensions IN SHARE MODE NOWAIT;
        UPDATE _realtime.tenants t SET max_concurrent_users={int(value)},updated_at=timezone('utc',now())
        WHERE {TENANT} AND id='{row["id"]}'::uuid AND xmin::text='{row["version"]}'
          AND max_concurrent_users={int(row["value"])} AND {FINGERPRINT}='{row["fingerprint"]}'
          AND {recovery.condition(seed)}
        RETURNING id::text;
        \else
        SELECT 1/0;
        \endif
        COMMIT;""")
    need(result==row["id"],"Realtime tenant compare-and-set failed")
    new = tenant(call,r)
    need(new["version"]!=row["version"] and new==dict(row,version=new["version"],value=value),
         "unexpected Realtime result")
    cache(call,pin,new,invalidate=True)
    return new


def history(meta,role):
    records = decode(meta["annotations"].get(HISTORY,"{}"))
    need(type(records) is dict,"invalid service history")
    for name,item in records.items():
        need(name.startswith(role+".") and valid(name,item["current"]) and valid(name,item["previous"])
             and item["current"]!=item["previous"] and type(item["explicit"]) is bool and
             set(item)==({"current","previous","explicit","tenant"} if name==RT else {"current","previous","explicit"})
             and (item["explicit"] or (name in ENV and ENV[name][1]==item["previous"])),
             "invalid rollback pointer")
    return records


def value_of(dep,name,row):
    if name==RT:
        return row["value"],True
    c, = dep["spec"]["template"]["spec"]["containers"]
    items = c["env"]
    values = {e["name"]:e for e in items}
    key,default = ENV[name]
    need(not c.get("envFrom") and len(values)==len(items),"ambiguous service environment")
    if key not in values:
        need(default,"service setting missing")
        return default,False
    entry = values[key]
    value = entry["value"]
    need(set(entry)=={"name","value"},"indirect service setting")
    if name=="storage.fileLimit":
        need(re.fullmatch("[1-9][0-9]{0,8}",value) and int(value)%1048576==0,"unsupported Storage file limit")
        value = str(int(value)//1048576)
    need(valid(name,value),"service value out of range")
    return value,True


def check_history(dep,role,row):
    saved = history(dep["metadata"],role)
    for field,record in saved.items():
        need(value_of(dep,field,row)[0]==record["current"] and
             (field!=RT or record["tenant"]==digest([row["id"],row["fingerprint"]])),
             "service or tenant no longer matches its receipt")
    return saved


def describe(call,r,allow):
    fields = sorted(set(allow).intersection(change.view.SERVICES))
    services,previous = {},[]
    for role in sorted({f.split(".")[0] for f in fields}):
        dep = v3_dual.owned(call,r,"deployment",r["name"]+"-"+role)
        row = tenant(call,r) if role=="realtime" else None
        saved = check_history(dep,role,row)
        for name in fields:
            if name.startswith(role+"."):
                services[name] = value_of(dep,name,row)[0]
                if name in saved and "serviceRollback" in allow:
                    previous.append(name)
    return dict(services=services,servicePrevious=previous) if services else {}


def proposal(dep,req,row,revision,release):
    name = req["name"]
    role = name.split(".")[0]
    recovering = req["kind"]==recovery.KIND
    saved = history(dep["metadata"],role) if recovering else check_history(dep,role,row)
    before,explicit = value_of(dep,name,row)
    if req["kind"]=="serviceRollback":
        need(name in saved,"no reviewed rollback for this field")
        after,present = saved[name]["previous"],saved[name]["explicit"]
    else:
        after,present = req["value"],True
    need(valid(name,after) and (before!=after or recovering),"invalid or unchanged service setting")
    if recovering:
        need(name==RT and saved[name]["current"]==after,"unregistered recovery limit")
        record = saved[name]
    else:
        record = dict(current=after,previous=before,explicit=explicit)
    if name==RT:
        record["tenant"] = digest([row["id"],row["fingerprint"]])
    saved[name] = record
    want,ops = deepcopy(dep),[]
    annotations = want["metadata"]["annotations"]
    for key,value in ((HISTORY,encode(saved).decode()),(change.settings.REV,str(revision)),(change.RELEASE,release)):
        annotations[key] = value
        ops.append(dict(op="add",path="/metadata/annotations/"+key.replace("/","~1"),value=value))
    if name!=RT:
        spec = want["spec"]
        key = ENV[name][0]
        c, = spec["template"]["spec"]["containers"]
        entries = c["env"]
        index = next((i for i,e in enumerate(entries) if e["name"]==key),len(entries))
        path = "/spec/template/spec/containers/0/env/"
        if present:
            entry = dict(name=key,value=str(int(after)*1048576) if role=="storage" else after)
            if explicit:
                entries[index] = entry
                ops.append(dict(op="replace",path=path+str(index),value=entry))
            else:
                entries.append(entry)
                ops.append(dict(op="add",path=path+"-",value=entry))
        else:
            entries.pop(index)
            ops.append(dict(op="remove",path=path+str(index)))
        if spec.get("minReadySeconds",0)<10:
            # Require multiple consecutive readiness probes before scale-down.
            spec["minReadySeconds"] = 10
            ops.append(dict(op="add",path="/spec/minReadySeconds",value=10))
        # Preserve the required anti-affinity and one-at-a-time dual strategy.
        if spec["replicas"]==1 and spec["strategy"]!=ROLLING:
            spec["strategy"] = ROLLING
            ops.append(dict(op="replace",path="/spec/strategy",value=ROLLING))
    return dict(want=want,ops=ops,before=before,after=after)


def deployment(call,r,role):
    if role=="realtime":
        obj = realtime_pair.owned(call,r,"deployment")
        if r.get("realtimePair"):
            realtime_pair.verify_active(call,r)
            need(obj["spec"]==r["realtimePair"]["dual"],"unverified Realtime pair")
        else:
            need(obj["spec"]["replicas"]==1,"unregistered Realtime pair")
        need(obj["spec"]["strategy"]=={"type":"Recreate"} and not obj["spec"].get("paused"),
             "transitioning Realtime")
    else:
        obj,_ = v3_dual._inspect(call,r,role)
        v3_dual.stable(obj,role)
    spec = obj["spec"]
    c, = spec["template"]["spec"]["containers"]
    need(spec["replicas"] in (1,2) and c["name"]==role and
         c["image"] in (*standard_images.SERVICE_PAIRS[role],elastic_services.IMAGES[role]) and
         obj["status"]["observedGeneration"]==obj["metadata"]["generation"] and
         all(obj["status"][k]==spec["replicas"] for k in ("readyReplicas","availableReplicas","replicas","updatedReplicas")),
         "unsupported service topology or runtime")
    change.no_autoscaler(call,obj)
    return obj


def image_check(tag,node,status,r,dep,member):
    info = node["status"]["nodeInfo"]
    platform = info["operatingSystem"]+"/"+info["architecture"]
    if tag==elastic_services.IMAGES["auth"] and tag not in standard_images.SERVICE_PAIRS["auth"]:
        # The earliest single-seat GoTrue build predates the release matrix.
        # Only its exact official index in the checked kit can authorize exec.
        refs = (Path(__file__).parent/"standard_airgap/sources.lock").read_text().splitlines()
        repo = runtime_catalog.canonical(tag)
        index, = [v.split("@")[1] for v in refs if v.startswith(repo+"@")]
        image = status["imageID"].removeprefix("docker-pullable://")
        expected = repo.rsplit(":",1)[0]+"@"+index
        need(re.fullmatch("sha256:"+change.HEX,index) and platform in ("linux/amd64","linux/arm64")
             and image in (expected,expected.removeprefix("docker.io/")),"unregistered legacy application image")
    else:
        lock = runtime_catalog.pin(runtime_catalog.catalog()[0],platform,tag)
        if status["name"]=="storage" and not runtime_catalog.matches_image(lock,tag,status):
            runtime_image.verify_singleton(r,dep,node,member,tag,lock,status,"storage")
        else:
            runtime_catalog.verify_image(lock,tag,status)


def drain(call,r,dep,role):
    c, = dep["spec"]["template"]["spec"]["containers"]
    port = elastic_services.PORTS[role]
    pod = dep["spec"]["template"]["spec"]
    need(pod["terminationGracePeriodSeconds"]>=30 and c["readinessProbe"]["httpGet"]["path"]==
         ("/health" if role=="auth" else "/status") and not c.get("lifecycle"),"unverified drain conditions")
    seats=change.placement(call,r,dep)
    members=[p for p in topology._items(call,"pods","-l","sbi-v3-app="+dep["metadata"]["name"])
             if not p["metadata"].get("deletionTimestamp")]
    need(len(members)==len(seats),"unexpected service replica count")
    nodes=topology._items(call,"nodes")
    ids=[]
    for seat in seats:
        host=seat["name"]
        node,=[n for n in nodes if n["metadata"]["name"]==host]
        need(node["metadata"]["uid"]==seat["uid"],"service host replaced")
        member,=[p for p in members if p["spec"]["nodeName"]==host]
        ids.append(member["metadata"]["uid"])
        check_listener(call,r,dep,role,c,port,host,node,member)
    budget = v3_pool.POOL_SIZES["supabase_"+role+"_admin"]
    sample = capacity._pool_sample(call,r["namespace"],r["name"],r["operation"],extra_clients=budget)
    writer = r["database"]["failover"]["primary"]
    need(not sample["waiting"] and core_pg.sql(call,writer,"supabase_admin",
         f"""SELECT count(*)<={budget//2} AND coalesce(bool_and(state IS NOT DISTINCT FROM 'idle'
               AND xact_start IS NULL),true) AND NOT pg_is_in_recovery()
             FROM pg_stat_activity WHERE usename='supabase_{role}_admin'""")=="t",
         "busy service or database pool")
    if role=="storage":
        env = {e["name"]:e.get("value") for e in c["env"]}
        if any(k in env for k in ("PG_QUEUE_ENABLE","ENABLE_QUEUE_EVENTS","PG_QUEUE_CONNECTION_URL","QUEUE_BACKEND")):
            need(business_signals.storage_jobs(call,r["name"],dep,writer)==0,"busy or unknown Storage queue")
    return dict(node=change.surge(call,r,dep),writer=sample["uid"],pod=ids[0] if len(ids)==1 else ids)


def check_listener(call,r,dep,role,c,port,host,node,member):
    status, = member["status"]["containerStatuses"]
    need(member["metadata"]["namespace"]==r["namespace"] and member["spec"]["nodeName"]==host and
         member["spec"]["containers"]==[c] and status["name"]==role and status["ready"],"unbound surge source")
    image_check(c["image"],node,status,r,dep,member)
    import compute_nodes
    busy=compute_nodes.listener_states(call,member,role,format(port,"04X"),timeout=6)
    # Emit only family, state and count. Never log client IPs, ports or source.
    if busy:
        need(role in v3_dual.LIMITS,"unregistered listener")
        # The socket API returns a generic failure. Keep the bounded diagnostic
        # in the root service journal even if the request handler exits.
        print(f"{role} listener busy seat={digest(host)[:12]} states={sorted(busy.items())}",
              file=sys.stderr,flush=True)
        need(False,"service listener busy")


def writer_check(call,r):
    # Worker guard independently verifies the protected controller and its lease.
    layout = r["identity"]
    state = r["database"]["failover"]
    import mixed_topology
    mixed_topology.election(call,r)
    need(layout["starterRole"] in ("mixed","standby") and
         layout["app"]==layout["db"] and layout["config"]["shared"] and
         (layout["witness"] is None or (layout["starterRole"]=="mixed" and state["phase"]=="watch"
          and not state.get("suspected") and not state.get("failures"))) and
         bool(state.get("armed"))==(layout["witness"] is not None),"unregistered application seat")
    v3_recovery.source(call,r)
    need(core_pg.sql(call,state["primary"],"supabase_admin",
         """SELECT NOT pg_is_in_recovery() AND current_setting('fsync')='on'
         AND current_setting('full_page_writes')='on'
         AND current_setting('synchronous_commit') IN ('on','remote_apply')""")=="t","unsafe writer durability")


def inspect(call,r,dep,role,after=None):
    writer_check(call,r)
    route = change.route(call,r,dep,elastic_services.PORTS[role])
    if role!="realtime":
        seat=drain(call,r,dep,role) if after is not None else None
        if seat is not None:
            need(change.route(call,r,dep,elastic_services.PORTS[role])==route,
                 "service endpoint changed while checking idle connections")
        return route,seat,None
    pins = realtime_pair.pods(call,r,dep)
    need(realtime_pair.endpoints(call,r,realtime_pair.owned(call,r,"service"),pins),
         "Realtime endpoints changed during inspection")
    realtime_pair.check_wal(realtime_pair.slot_sample(call,r,pins,False))
    row = tenant(call,r)
    members={k:dict(p,default=cache(call,p,row,paired=len(pins)==2)) for k,p in pins.items()}
    if len(members)==2:
        need(pins==r["realtimePair"]["members"] and len({v["default"] for v in members.values()})==1,
             "conflicting Realtime peers")
        pin=dict(members=members)
    else:
        pin,=members.values()
    if after is not None:
        clients = realtime_pair.clients(call,pins)
        if int(after)<int(row["value"]):
            need(clients+max(1,clients//5)<int(after),"insufficient Realtime client headroom")
    return route,pin,row


def unchanged(capture,dep,role):
    assets = capture["assets"]
    m = dep["metadata"]
    need(assets["versions"][role]==dict(uid=m["uid"],generation=m["generation"],
         template=digest(dep["spec"]["template"]),annotations=m["annotations"]),
         "joint recovery and live service differ")
    return digest(dict(assets,versions={k:v for k,v in assets["versions"].items() if k!=role}))


def result_dep(call,r,state,capture,review,*,intermediate=False):
    role = review["role"]
    dep = deployment(call,r,role)
    m = dep["metadata"]
    extra = int(not intermediate and review["restoreStrategy"])
    generation = review["generation"]+extra
    allowed = (generation,) if role=="realtime" else (generation,generation+1)
    need((role=="realtime" or review.get("tenant")==capture.get("tenant")) and
         m["uid"]==review["uid"] and m["generation"] in allowed and
         m["annotations"][change.REVISION]==str(review["rollout"]) and
         state["revision"]==review["revision"] and capture["upstreams"]==review["upstreams"] and
         capture["source"]==review["source"] and unchanged(capture,dep,role)==review["stable"] and
         change.signature(dep)==review["temporary" if intermediate else "target"],
         "unreviewed service rollout or unrelated asset change")
    return dep


def verified_route(call,r,dep,review):
    route = change.route(call,r,dep,elastic_services.PORTS[review["role"]])
    need(all(route[k]==review["route"][k] for k in ("service","image")) and
         (route==review["route"] if review["role"]=="realtime" else route["pods"]!=review["route"]["pods"]),
         "unverified service endpoint or image")
    return route


def verify(scope,call,r,state,capture,review,saved,check):
    role = review["role"]
    dep = result_dep(call,r,state,capture,review)
    route = verified_route(call,r,dep,review)
    row = None
    if role=="realtime":
        _,pin,row = inspect(call,r,dep,role)
        rewritten = review["before"]!=review["after"]
        need(digest(row)==saved["tenant"] and pin==review["seat"] and
             (row["version"]!=review["row"]["version"])==rewritten and
             row==dict(review["row"],version=row["version"],value=review["after"]),"unverified tenant update")
        need(recovery.proof(call,r,dep,pin,route,row,recovering=False)==review["seed"],
             "Realtime seed changed during verification")
        v3_apps.wait_tenant(call,r["name"])
    else:
        writer_check(call,r)
        v3_dual._healthy(call,r,role,dep["spec"]["replicas"]==2)
    check_history(dep,role,row)
    need(value_of(dep,review["name"],row)[0]==review["after"],"service value not applied")
    source = capture["maps"][capture["source"]][0]
    need(digest(source)==saved["source"] and source["metadata"]["uid"]==saved["uid"] and
         {k:digest(v) for k,(v,_) in capture["maps"].items()}==review["references"],
         "Functions or rollback sources changed")
    change.probes(call,r,scope["target"])
    need(deployment(call,r,role)==dep and verified_route(call,r,dep,review)==route and
         (row is None or tenant(call,r)==row),"service changed during verification")
    check()
    evidence = dict(route=route,version=dep["metadata"]["resourceVersion"],
                    configUID=source["metadata"]["uid"],source=digest(source))
    if row:
        evidence["tenant"] = digest(row)
    return state,evidence


def execute(files,scope,args,call,root,r,state,capture,req,event,log,check,*,restore_row=None):
    import worker_executor as writer
    role = req["name"].split(".")[0]
    dep = deployment(call,r,role)
    m = dep["metadata"]
    stable = unchanged(capture,dep,role)
    row = tenant(call,r) if role=="realtime" else None
    recovering = req["kind"]==recovery.KIND
    need(recovering==(restore_row is not None) and
         (not recovering or req["name"]==RT and row==restore_row and RT in event["allow"] and
          (req["action"]=="plan" or req["approval"] or recovery.AUTO in event["allow"])),
         "unapproved tenant restoration")
    plan = proposal(dep,req,row,state["revision"]+1,capture["release"])
    change.probes(call,r,scope["target"])
    change.patch(call,dep,plan,dry=True)
    route,seat,observed = inspect(call,r,dep,role,plan["after"])
    need(row==observed and deployment(call,r,role)==dep,"service changed during review")
    target = deepcopy(plan["want"])
    for key in ("strategy","minReadySeconds"):
        if key in dep["spec"]:
            target["spec"][key] = dep["spec"][key]
        else:
            target["spec"].pop(key,None)
    restore = target["spec"]!=plan["want"]["spec"]
    review = dict(role=role,head=log.head,grant=digest(event),actor=req["actor"],kind=req["kind"],
                  name=req["name"],tenant=capture.get("tenant"),intent=capture["release"],before=plan["before"],after=plan["after"],
                  seat=seat,route=route,row=row,stable=stable,upstreams=capture["upstreams"],uid=m["uid"],
                  resourceVersion=m["resourceVersion"],generation=m["generation"]+1,
                  rollout=int(m["annotations"][change.REVISION])+int(role!="realtime"),
                  source=capture["source"],references={k:digest(v) for k,(v,_) in capture["maps"].items()},
                  temporary=change.signature(plan["want"]),target=change.signature(target),
                  restoreStrategy=restore,revision=state["revision"]+1)
    if role=="realtime":
        review["seed"] = recovery.proof(call,r,dep,seat,route,row,recovering=recovering)
        if recovering:
            need(req["expectedBoot"] is None or review["seed"]["boot"]==req["expectedBoot"],
                 "Realtime changed during recovery handoff")
            recovery.authorized(log,history(m,role)[RT],row,review["seed"])
        elif log.tenant:
            need(log.tenant==digest(row)==capture.get("tenant") and
                 log.realtime and log.realtime.get("seed")==review["seed"],"registered tenant or CDC extension changed")
    proof,expires = ledger.approval(log.secret,review,req["approval"] or None)
    reply = dict(binding=scope["binding"],head=log.head,action=req["action"],kind=req["kind"],name=req["name"],
                 before=review["before"],after=review["after"],revision=review["revision"])
    check()
    if req["action"]=="plan":
        return dict(reply,approval=proof,expires=expires)

    call,r,latest,again = writer.revalidate(scope,args,check,tenant_before=restore_row)
    if role=="realtime":
        need(recovery.proof(call,r,dep,seat,route,row,recovering=recovering)==review["seed"],
             "Realtime startup evidence changed before authorization")
    need(latest==state and again.get("tenant")==capture.get("tenant") and again["upstreams"]==review["upstreams"] and
         inspect(call,r,dep,role,plan["after"])==(route,seat,row) and deployment(call,r,role)==dep,"service review expired")
    writer.guard.before_write(scope,args,call,root)
    ledger.approval(log.secret,review,proof)
    check()
    log.begin(review,proof)
    if role!="realtime":
        log.prepare(capture["maps"][capture["source"]][0])
    writer.guard.before_write(scope,args,call,root)
    change.patch(call,dep,plan,dry=False)
    resource = "deployment/"+m["name"]
    call("rollout","status",resource,"--timeout=90s",timeout=100)
    updated = None
    if restore or role=="realtime":
        call,r,latest,again = writer.revalidate(scope,args,check,tenant_before=row)
        live = result_dep(call,r,latest,again,review,intermediate=True)
        verified_route(call,r,live,review)
        if role=="realtime":
            # First register the reviewed intent on this exact Deployment.
            # Only then change the same tenant, without a rollout or reseed.
            need(inspect(call,r,live,role,plan["after"])==(route,seat,row) and
                 deployment(call,r,role)==live,"Realtime writer, sessions or tenant changed")
            check()
            need(recovery.proof(call,r,live,seat,route,row,recovering=recovering)==review["seed"],
                 "Realtime startup evidence changed before restoration")
            writer.guard.before_write(scope,args,call,root)
            updated = row if plan["after"]==row["value"] else set_limit(call,r,seat,row,plan["after"],review["seed"])
            log.prepare(capture["maps"][capture["source"]][0],tenant=digest(updated))
        else:
            # Restore Recreate only after the new replica serves healthy
            # requests. This metadata/spec patch never changes the Pod template.
            writer_check(call,r)
            v3_dual._healthy(call,r,role,dep["spec"]["replicas"]==2)
            change.probes(call,r,scope["target"])
            final = deepcopy(live)
            ops = []
            for key in ("strategy","minReadySeconds"):
                if live["spec"].get(key)==dep["spec"].get(key):
                    continue
                if key in dep["spec"]:
                    final["spec"][key] = dep["spec"][key]
                    ops.append(dict(op="replace",path="/spec/"+key,value=dep["spec"][key]))
                else:
                    del final["spec"][key]
                    ops.append(dict(op="remove",path="/spec/"+key))
            patch = dict(want=final,ops=ops)
            need(change.signature(final)==review["target"],"strategy restoration drift")
            change.patch(call,live,patch,dry=True)
            check()
            change.patch(call,live,patch,dry=False)
            call("rollout","status",resource,"--timeout=30s",timeout=40)
    after,evidence = writer.verify_result(scope,args,review,log.saved,check)
    need(updated is None or evidence["tenant"]==digest(updated),"tenant changed after compare-and-set")
    log.finish(after,evidence)
    need(ledger.Ledger(files,scope).current==after,"unconfirmed service receipt")
    return dict(reply,verified=True)
