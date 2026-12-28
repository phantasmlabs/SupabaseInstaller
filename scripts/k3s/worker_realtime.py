"""Reapply one signed limit only after a provable self-hosted Realtime seed.

There is no Manager RPC for this operation. The timer requires separate
authority and never accepts an operator-supplied tenant, limit or command.
"""
from datetime import datetime
import os
from pathlib import Path
import re
import sys

HERE = Path(__file__).resolve().parent
sys.path.insert(0,str(HERE))
from installer_host import decode, digest, need
import project_lifecycle
import project_services
import realtime_pair
import worker_guard as guard
import worker_ledger as ledger

AUTO = "realtimeRecover"
KIND = "recoverRealtime"
ROLE = "realtime"
# Match the single CDC extension as well as the tenant. Keep all credential,
# authorization, transport, migration and other limit fields in the comparison.
# Only the generated row IDs, timestamps and the managed value may differ.
ATTRS = """encode(sha256(convert_to(jsonb_build_array(
   to_jsonb(t)-ARRAY['id','inserted_at','updated_at','max_concurrent_users'],
   to_jsonb(e)-ARRAY['id','inserted_at','updated_at'])::text,'UTF8')),'hex')"""
EXTENSION = """e.tenant_external_id=t.external_id AND e.type='postgres_cdc_rls'
    AND e.inserted_at=e.updated_at AND abs(extract(epoch FROM e.inserted_at-t.inserted_at))<=1
    AND (SELECT count(*) FROM _realtime.extensions)=1"""


def attributes(call,r,row):
    import worker_services as services
    data = decode(realtime_pair.sql(call,r,f"""BEGIN READ ONLY; SET LOCAL search_path=pg_catalog;
       SELECT json_build_array(t.id::text,t.xmin::text,t.max_concurrent_users::text,
            extract(epoch FROM t.inserted_at)::bigint,extract(epoch FROM t.updated_at)::bigint,
            {ATTRS}, e.id::text, e.xmin::text)
       FROM _realtime.tenants t JOIN _realtime.extensions e ON {EXTENSION}
       WHERE t.external_id='realtime-dev' AND t.name='realtime-dev' AND t.suspend IS FALSE
          AND NOT pg_is_in_recovery() AND (SELECT count(*) FROM _realtime.tenants)=1;
       COMMIT;"""))
    ident,xmin,value,created,modified,signature,extension,version = data
    need([ident,xmin,value]==[row["id"],row["version"],row["value"]] and
         type(created) is int and type(modified) is int and 0<created<=modified and
         re.fullmatch(services.change.HEX,signature) and re.fullmatch("[a-f0-9-]{36}",extension)
         and re.fullmatch("[0-9]{1,10}",version),"ambiguous Realtime seed or CDC registration")
    return dict(attributes=signature,created=created,modified=modified,extension=extension,version=version)


def condition(proof):
    # Executed in the same statement as the conditional tenant write.
    need(re.fullmatch("[a-f0-9]{64}",proof["attributes"]) and
         re.fullmatch("[a-f0-9-]{36}",proof["extension"]) and
         re.fullmatch("[0-9]{1,10}",proof["version"]),"invalid extension pin")
    return f"""EXISTS (SELECT FROM _realtime.extensions e WHERE {EXTENSION}
          AND e.id::text='{proof["extension"]}' AND e.xmin::text='{proof["version"]}'
          AND {ATTRS}='{proof["attributes"]}')"""


def timestamp(raw):
    need(re.fullmatch(r"\d{4}-\d\d-\d\dT\d\d:\d\d:\d\d(?:\.\d{1,9})?Z",raw),"invalid startup timestamp")
    # CRI uses nanoseconds. Ecto's seed timestamps are whole UTC seconds.
    return int(datetime.fromisoformat(raw[:19]+"+00:00").timestamp())


def startup(raw,start,data):
    lines = raw.decode("utf-8","replace").splitlines()
    stamps = [timestamp(line.split(" ",1)[0]) for line in lines
              if re.fullmatch(r"\S+ \d\d:\d\d:\d\d\.\d{3} \[info\] Tenant set-up successfully",line)]
    need(len(stamps)==1 and start<=data["created"]<=data["modified"]<=stamps[0]<=start+180,
         "missing or inconsistent official startup evidence")


def boot(pod):
    status, = pod["status"]["containerStatuses"]
    need(status["name"]==ROLE and status["ready"] and status["containerID"] and
         not pod["metadata"].get("deletionTimestamp"),"Realtime not serving")
    start = timestamp(status["state"]["running"]["startedAt"])
    return digest([pod["metadata"]["uid"],status["containerID"],start]),start


def proof(call,r,dep,seat,route,row,*,recovering):
    import worker_services as services
    m = dep["metadata"]
    spec = dep["spec"]["template"]["spec"]
    c, = spec["containers"]
    paired=bool(r.get("realtimePair"))
    if paired:
        need(not recovering and dep["spec"]==r["realtimePair"]["dual"]==
             realtime_pair.paired_template(r,r["realtimePair"]["single"]),
             "paired members never seed a replacement tenant")
        if "members" in seat:
            members=seat["members"]
            need({k:{a:b for a,b in pin.items() if a!="default"} for k,pin in members.items()}==
                 r["realtimePair"]["members"] and len(members)==2,"Realtime member drift")
            proofs={k:proof(call,r,dep,p,route,row,recovering=False) for k,p in members.items()}
            stable=[{k:v for k,v in p.items() if k not in ("boot","start")} for p in proofs.values()]
            need(stable[0]==stable[1],"Realtime processes disagree")
            return dict(stable[0],boots={k:p["boot"] for k,p in proofs.items()})
    else:
        project_services.edits(dep,ROLE,c["image"])
    env = {v["name"]:v for v in c["env"]}
    need(len(env)==len(c["env"]) and not c.get("envFrom") and not c.get("args") and
         not c.get("lifecycle") and not spec.get("initContainers") and not spec.get("hostNetwork") and
         "SELF_HOST_TENANT_NAME" not in env and env["SEED_SELF_HOST"]["value"]==("false" if paired else "true") and
         env["DB_HOST"]["value"]==r["name"]+"-pg."+r["namespace"]+".svc.cluster.local" and
         env["DB_USER"]["value"]=="supabase_admin" and env["DB_NAME"]["value"]=="postgres" and
         env["DB_PORT"]["value"]=="5432" and
         env["DB_SSL_CA_CERT"]["value"]==services.v3_apps.CA,"unverified Realtime bootstrap")
    for var,key in (("API_JWT_SECRET","PGRST_JWT_SECRET"),("DB_ENC_KEY","realtimeKey"),
                    ("DB_PASSWORD","admin"),("SECRET_KEY_BASE","base")):
        need(env[var]==services.change.settings.secret_ref(var,r["name"]+"-realtime-keys",key),
             "Realtime credential source changed")
    pod = decode(call("get","pod/"+seat["name"],"-o","json",timeout=6))
    meta = pod["metadata"]
    status, = pod["status"]["containerStatuses"]
    need(meta["uid"]==seat["uid"] and meta["namespace"]==r["namespace"] and
         status["containerID"]==seat["container"] and services.valid(services.RT,seat["default"]),
         "Realtime process changed")
    run,start = boot(pod)
    parent, = [v for v in meta["ownerReferences"] if v.get("controller")]
    need(parent["kind"]=="ReplicaSet" and re.fullmatch("[a-z0-9-]{1,253}",parent["name"]),"foreign ReplicaSet")
    rs = decode(call("get","replicaset/"+parent["name"],"-o","json",timeout=6))["metadata"]
    revision = m["annotations"][services.change.REVISION]
    need(rs["uid"]==parent["uid"] and rs["namespace"]==r["namespace"] and not rs.get("deletionTimestamp")
         and rs["annotations"][services.change.REVISION]==revision
         and project_lifecycle._child(rs,"Deployment",{(m["name"],m["uid"])}),"Realtime controller changed")
    data = attributes(call,r,row)
    if recovering:
        raw = call("logs","pod/"+seat["name"],"-c",ROLE,"--timestamps=true","--limit-bytes=524288",timeout=8)
        startup(raw,start,data)
    # updated_at changes on an approved write. The full row pin (including
    # xmin) lives in the prepared and verified receipts.
    del data["modified"]
    return dict(data,boot=run,start=start,default=seat["default"],
                binding=digest([m["uid"],dep["spec"],revision,rs["uid"],route["service"],route["image"]]))


def authorized(log,saved,row,proof):
    original = log.realtime
    need(original and log.tenant and original.get("seed") and original["name"]=="realtime.maxConcurrentUsers",
         "no signed Realtime baseline")
    prior,old = original["seed"],original["row"]
    need(saved["current"]==original["after"] and saved["tenant"]==digest([old["id"],old["fingerprint"]])
         and row["id"]!=old["id"] and row["value"]==proof["default"]
         and all(proof[k]==prior[k] for k in ("attributes","binding","default"))
         and proof["boot"]!=prior["boot"] and proof["start"]>prior["start"]
         and type(log.realtime_at) is int and proof["start"]>=log.realtime_at
         and proof["created"]>prior["created"] and proof["extension"]!=prior["extension"],
         "not an unmodified restart of the registered tenant")


def recover(files,scope,event,log,check,*,automatic=False,approval=None,expected_boot=None):
    """Run under the host authorization lock and the normal project/backup locks."""
    import worker_executor as writer
    import worker_services as services
    need(event["action"]=="grant" and services.RT in event["allow"] and
         (not automatic or AUTO in event["allow"] and approval is None and expected_boot) and
         scope.get("protocol")==2 and scope.get("realtimeRecovery")==1 and
         log.realtime and log.realtime.get("seed") and log.tenant,
         "no authority or registered Realtime seed")
    scope=log.effective(scope)
    with guard.project(scope,exclusive=True) as (args,call,root,r):
        writer.steady(args,call,root,r)
        row = services.tenant(call,r)
        state,capture = writer.read_state(scope,call,r,tenant_before=row)
        need(state==log.current and capture.get("tenant")==digest(row),"unregistered project or tenant")
        check()
        if log.tenant==digest(row):
            need(not approval and not automatic,"tenant already recovered")
            # A host inspection must not report success for an unchanged row
            # with a different CDC registration or a different serving process.
            dep = services.deployment(call,r,ROLE)
            route,seat,live = services.inspect(call,r,dep,ROLE)
            services.check_history(dep,ROLE,live)
            need(live==row and live["value"]==log.realtime["after"] and
                 route==log.realtime["route"] and seat==log.realtime["seat"] and
                 proof(call,r,dep,seat,route,row,recovering=False)==log.realtime["seed"] and
                 services.deployment(call,r,ROLE)==dep,"Realtime registration changed")
            check()
            return dict(state="current",revision=state["revision"])
        need(row["id"]!=log.realtime["row"]["id"],"in-place tenant modification")
        actor = digest(["systemd" if automatic else "host",os.getuid(),scope["manifest"]])
        req = dict(kind=KIND,name=services.RT,value=log.realtime["after"],head=log.head,actor=actor,
                   expectedBoot=expected_boot,
                   action="apply" if automatic or approval else "plan",approval=approval or "")
        capture["release"] = ledger.signature(log.secret,b"worker-realtime-recovery-v1",
                                             [log.head,event,actor,row,req["value"]])
        return services.execute(files,scope,args,call,root,r,state,capture,req,event,log,check,restore_row=row)


def candidate(files,pin):
    # The common timer path takes only a shared Worker lock. It never reads
    # the database or serializes other inventory readers behind a writer.
    import installer_standard
    import release
    try:
        fd = files.lock(False)
    except guard.WorkerBusy:
        # Skip just this tick. Never carry a stale observation past a writer.
        print("Realtime check deferred: Worker locked.")
        return
    try:
        scope = files.read_scope(pin)
        event = files.access(pin)
        if event["action"]!="grant" or AUTO not in event["allow"]:
            return
        need(scope.get("realtimeRecovery")==1,"unregistered recovery timer")
        log = ledger.Ledger(files,scope)
        if not log.realtime:
            return
        need(log.realtime.get("seed"),"missing signed seed")
        caller = guard.manager_peer(scope)
        need(files.confirmed(pin)["active"]["services"][guard.units.MANAGER]==caller[2],
             "unregistered Manager instance")
        guard.check_inputs(scope)
        identity = scope["target"]["identity"]
        call = release.kubectl(str(installer_standard.KUBE),identity["namespace"])
        pods = decode(call("get","pods","-l","sbi-v3-app="+identity["name"]+"-realtime","-o","json",timeout=6))
        if "boots" in log.realtime["seed"]:
            expected=log.realtime["seed"]["boots"]
            need(len(pods["items"])==len(expected)==2 and
                 {p["spec"]["nodeName"]:boot(p)[0] for p in pods["items"]}==expected,
                 "paired process changed, refuse automatic reseeding")
            return
        pod, = pods["items"]
        current,_ = boot(pod)
        if current!=log.realtime["seed"]["boot"]:
            return event,log.head,caller,current
    finally:
        os.close(fd)


def run(files,pin,*,automatic=False,approval=None,manifest=None):
    if automatic:
        observed = candidate(files,pin)
        if observed is None:
            return
    try:
        fd = files.lock(True)
    except guard.WorkerBusy:
        if not automatic:
            raise
        print("Realtime recovery deferred: Worker locked.")
        return
    try:
        scope = files.read_scope(pin)
        event = files.access(pin)
        need(scope.get("realtimeRecovery")==1 and (automatic or manifest==scope["manifest"]),
             "unregistered recovery executable")
        activation = files.confirmed(pin)
        caller = guard.manager_peer(scope)
        need(activation["active"]["services"][guard.units.MANAGER]==caller[2],"Manager instance changed")
        log = ledger.Ledger(files,scope)
        def check():
            files.verify_files(scope)
            guard.check_gateway(event)
            need(files.read_scope(pin)==scope and files.access(pin)==event and files.confirmed(pin)==activation and
                 guard.manager_peer(scope)==caller,"recovery authority changed")
        if automatic:
            need(observed[:3]==(event,log.head,caller),"Worker changed during recovery handoff")
        check()
        return recover(files,scope,event,log,check,automatic=automatic,approval=approval,
                       expected_boot=observed[3] if automatic else None)
    finally:
        os.close(fd)


if __name__=="__main__":
    try:
        op,pin = sys.argv[1:]
        need(os.geteuid()==0 and re.fullmatch("[a-f0-9]{64}",pin),"invalid host authority")
        result = run(guard.Files(op),pin,automatic=True)
        if result and result.get("verified"):
            print("Verified recovery of Realtime configuration at revision",result["revision"])
    except BlockingIOError:
        sys.exit("Worker busy. No concurrent recovery allowed.")
    except Exception:
        sys.exit("Realtime recovery stopped. Check registration, authority and the latest signed receipt.")
