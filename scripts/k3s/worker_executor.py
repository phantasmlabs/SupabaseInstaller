"""One-shot, fixed-purpose executor for a verified project's approved service and Function changes."""
import os
from pathlib import Path
import pwd
import socket
import struct
import subprocess
import sys

HERE = Path(__file__).resolve().parent
sys.path.insert(0,str(HERE))
import checkpoint
from installer_host import decode, digest, encode, need
import standard_config
import standard_gateway
import standard_manager_install as manager
import v3_joint_assets
import worker_change as change
import worker_guard as guard
import worker_ledger as ledger

# Go escapes HTML and Python canonicalizes non-ASCII. Even the worst
# one-byte JSON escape needs six bytes. Keep the rest of the frame bounded.
MAX_REQUEST = 6 * change.workloads.WORKER_SOURCE + (16 << 10)


def read_state(scope,call,r,*,tenant_before=None):
    capture = {}
    _,state = guard.snapshot(scope,call,r,True,capture)
    capture["revision"] = state["revision"]
    t = scope["target"]
    # Reuse the joint recovery collector. Never return its secrets or source data.
    assets = v3_joint_assets.collect(call,r,manager.ROOT/"binding",t["tenant"],t["bucket"])
    fn = assets["functions"]
    need(fn["config"]==capture["source"] and fn["sha256"]==state["functions"] and
         fn["previous"]==capture["previous"] and fn["template"]==capture["dep"]["spec"]["template"]["spec"]
         and assets["versions"]["functions"]["uid"]==t["functionsUID"] and
         assets["versions"]["functions"]["generation"]==capture["dep"]["metadata"]["generation"] and
         assets["versions"]["functions"]["annotations"]==capture["dep"]["metadata"]["annotations"],
         "joint recovery source changed")
    b = assets["binding"]
    routes = standard_gateway.upstreams(call,r)
    need(b["api"]==t["api"] and b["site"]==r["identity"]["origin"] and
         all(b[k+"IP"]==routes[k].split(":")[0] for k in ("auth","storage")),
         "changed gateway binding")
    capture["upstreams"] = digest(routes)
    state["assets"] = digest(assets)
    for name,(cm,_) in capture["maps"].items():
        need(assets["inputs"]["configmap/"+name]==dict(uid=cm["metadata"]["uid"],data=cm["data"]),
             "joint recovery inputs disagree")
    # All binding, Storage, other service templates, credentials and variable
    # references are invariant. Compare these independently of the new source.
    capture["assets"] = assets
    realtime = assets["versions"].get("realtime",{})
    if "sbi.local/worker-settings" in realtime.get("annotations",{}):
        import worker_services
        row = worker_services.tenant(call,r)
        if tenant_before is not None:
            need(row==tenant_before,"tenant changed before conditional update")
        else:
            worker_services.check_history(dict(metadata=realtime),"realtime",row)
        capture["tenant"] = digest(row)
    for ref,pin in capture["variables_pin"].items():
        need(digest(assets["inputs"]["secret/"+ref])==pin,"variable pin changed")
    stable = dict(assets)
    del stable["functions"]
    stable["versions"] = {k:v for k,v in assets["versions"].items() if k!="functions"}
    stable["inputs"] = {k:v for k,v in assets["inputs"].items()
                        if not k.startswith("configmap/"+r["name"]+"-fn-") and
                        k not in {"secret/"+ref for ref in capture["variables_pin"]}}
    capture["stable"] = digest(stable)
    return state,capture


def steady(args,call,root,r):
    need(not root.get("migration") and not checkpoint.unresolved(root) and
         r.get("realtimePair",{}).get("phase") in (None,"maintenance","paired"),
         "runtime transition in progress")
    meter = args.starter_state/("meter-upgrade-"+args.operation)
    if meter.exists():
        record = checkpoint.snapshot(meter)
        need(record and record["operation"]==args.operation and record["phase"] in ("complete","reverted"),
             "gateway transition in progress")
    state = r["database"]["failover"]
    svc = standard_config.Reader(call,dict(project="ha.k3s-"+args.operation)).get(
        "service/"+r["name"]+"-pg")
    need(svc["metadata"]["uid"]==state["serviceUID"] and not svc["metadata"].get("deletionTimestamp") and
         svc["metadata"]["annotations"][change.OWNER]==args.operation and
         svc["spec"]["selector"]==state["selector"],"database writer route changed")


def check_grant(scope,current,budget,allow=None,*,sources=None,retained=False):
    if "journal" in current:
        scope=dict(scope,journal=current["journal"])
    with guard.project(scope,exclusive=True) as (args,call,root,r):
        steady(args,call,root,r)
        state,capture = read_state(scope,call,r)
        need(state==ledger.pins(current) and current.get("tenant")==capture.get("tenant"),"unverified project baseline")
        # Signed rollback sources may include ConfigMaps no longer mounted.
        for name,pin in (sources or {}).items():
            need(current_map(call,dict(metadata=dict(name=name)))==pin,"registered function source changed")
        profile = capture["settings"]
        need(not budget or not profile["values"] or profile["budget"]==budget,
             "active budget differs from grant")
        dep = capture["dep"]
        if budget:
            c, = dep["spec"]["template"]["spec"]["containers"]
            change.limits.arguments(c,dict(workerBudget=budget,gateway="envoy"),
                                    profile["values"] or {"workerTimeoutMs":"60000"})
        import worker_services
        fields = worker_services.describe(call,r,allow or [])
        mutations = set(allow or [])-set(change.view.SERVICES)-{"logs","serviceRollback","realtimeRecover"}
        seat = None
        if mutations or allow is None:
            if retained and allow is not None and r["identity"].get("compactMixed") is True and dep["spec"]["replicas"]==2:
                seat = change.handoff_capacity(call,r,dep)
            else:
                seat = change.capacity_check(call,r,dep,dep)
        route = change.route(call,r,dep)
        change.probes(call,r,scope["target"])
        return digest([current["head"],route,seat,fields,capture["upstreams"],dep["metadata"]["resourceVersion"]])


def current_map(call,item):
    name = item["metadata"]["name"]
    raw = call("get","configmap/"+name,"--ignore-not-found","-o","json",timeout=6)
    return digest(decode(raw)) if raw else None


def preview(scope,event,req,call,r,state,capture):
    dep = capture["dep"]
    change.signature(dep)
    proposal = change.build(capture,event,req)
    seat = change.capacity_check(call,r,dep,proposal["want"])
    route = change.route(call,r,dep)
    change.probes(call,r,scope["target"])
    item = proposal["item"]
    existing = current_map(call,item)
    registered = capture["registered"].get(item["metadata"]["name"])
    need(registered is None or registered==existing,"registered immutable source replaced or missing")
    if req["kind"]=="undoFirstDeploy":
        first = capture["first"]
        need(existing==first["references"][first["original"]],"pre-deployment source missing or replaced")
    change.config(call,scope["target"],item,dry=True,expected=existing)
    if proposal["secret"]:
        change.stage_secret(call,proposal["secret"],dry=True)
    change.patch(call,dep,proposal,dry=True)
    need(existing==current_map(call,item),"target changed during review")
    name = dep["metadata"]["name"]
    need(decode(call("get","deployment/"+name,"-o","json",timeout=6))==dep,
         "deployment changed during preview")
    review = dict(head=req["head"],grant=digest(event),actor=req["actor"],kind=req["kind"],name=req["name"],
                  intent=capture["release"],before=proposal["before"],after=proposal["after"],
                  tenant=capture.get("tenant"),seat=seat,route=route,stable=capture["stable"],upstreams=capture["upstreams"],uid=dep["metadata"]["uid"],
                  resourceVersion=dep["metadata"]["resourceVersion"],generation=dep["metadata"]["generation"]+1,
                  original=capture["source"],source=item["metadata"]["name"],checksum=digest(item["data"]),
                  references={name:digest(obj) for name,(obj,_) in capture["maps"].items()},
                  rollout=int(dep["metadata"]["annotations"][change.REVISION])+1,
                  variables={k:v for k,v in capture["variables_pin"].items() if k in proposal["variables"]},
                  existing=existing,target=change.signature(proposal["want"]),revision=state["revision"]+1)
    return review,proposal


def revalidate(scope,args,check,*,tenant_before=None):
    check()
    guard.check_inputs(scope)
    call,root,r = guard.validate(scope,args)
    steady(args,call,root,r)
    state,capture = read_state(scope,call,r,tenant_before=tenant_before)
    return call,r,state,capture


def verify_result(scope,args,review,saved,check):
    call,r,state,capture = revalidate(scope,args,check)
    if "role" in review:
        import worker_services
        return worker_services.verify(scope,call,r,state,capture,review,saved,check)
    need(capture.get("tenant")==review.get("tenant") and capture["variables_pin"]==saved.get("variables",{}),"variable sources changed")
    dep = capture["dep"]
    meta = dep["metadata"]
    # Deployment controllers may increment generation when they publish the
    # new rollout counter. Accept only that exact counter and the reviewed spec.
    need(state["revision"]==review["revision"] and state["functions"]==review["checksum"] and
         capture["source"]==review["source"] and capture["stable"]==review["stable"] and
         capture["upstreams"]==review["upstreams"] and
         meta["uid"]==review["uid"] and meta["generation"] in (review["generation"],review["generation"]+1) and
         meta["annotations"][change.REVISION]==str(review["rollout"]) and
         change.signature(dep)==review["target"],"unreviewed result or unrelated service change")
    source = capture["maps"][capture["source"]][0]
    need(digest(source)==saved["source"] and source["metadata"]["uid"]==saved["uid"] and
         all(current_map(call,dict(metadata=dict(name=k)))==v for k,v in review["references"].items()),
         "replaced or missing rollback source")
    change.no_autoscaler(call,dep)
    route = change.route(call,r,dep)
    need(all(route[k]==review["route"][k] for k in ("service","image")),"route or running image changed")
    change.probes(call,r,scope["target"])
    need(decode(call("get","deployment/"+dep["metadata"]["name"],"-o","json",timeout=6))==dep,
         "concurrent change after rollout")
    check()
    return state,dict(route=route,version=dep["metadata"]["resourceVersion"],
                      configUID=source["metadata"]["uid"],source=digest(source),
                      history=capture["previous"])


def logs(scope,req,call,r,capture,check):
    import v3_function_logs
    dep,name = capture["dep"],req["name"]
    modules = capture["maps"][capture["source"]][1]
    need(capture["managed"] and name in modules,"no reviewed invocation source")
    route = change.route(call,r,dep)
    reader = standard_config.Reader(call,dict(project=scope["binding"]["project"],namespace=r["namespace"],
                        application=r["name"],uid=scope["target"]["functionsUID"]))
    rows = sorted(v3_function_logs._records(reader,dep,{name}),key=v3_function_logs._key,reverse=True)
    need(change.route(call,r,dep)==route and reader.get("deployment/"+dep["metadata"]["name"])==dep,
         "invocation source changed")
    check()
    return dict(binding=scope["binding"],head=req["head"],name=name,
                logs=[dict(at=v["timestamp"],status=int(v["message"][-3:])) for v in rows[:40]])


def execute(files,scope,event,req,check):
    change.intent(req)
    change.permitted(event,req)
    need(scope.get("protocol")==2 and req["binding"]==scope["binding"],"foreign project request")
    log = ledger.Ledger(files,scope)
    need(log.head==req["head"],"stale Worker release")
    scope=log.effective(scope)
    with guard.project(scope,exclusive=True) as (args,call,root,r):
        steady(args,call,root,r)
        state,capture = read_state(scope,call,r)
        need(state==log.current and log.tenant==capture.get("tenant"),
             "unregistered project revision")
        if req["kind"]=="logs":
            return logs(scope,req,call,r,capture,check)
        capture["first"] = log.first_deploy()
        capture["registered"] = log.sources
        # A private per-intent marker distinguishes our rollout from an
        # independently submitted equivalent spec during reconciliation.
        capture["release"] = ledger.signature(log.secret,b"worker-release-v1",
            [log.head,event,dict(req,action="plan",approval=""),capture["dep"]["metadata"]["resourceVersion"]])
        if req["kind"] in ("service","serviceRollback"):
            import worker_services
            return worker_services.execute(files,scope,args,call,root,r,state,capture,req,event,log,check)
        try:
            review,proposal = preview(scope,event,req,call,r,state,capture)
        except change.ProjectSourceLimit as error:
            if req["action"]!="plan" or req["kind"] not in ("deploy","restore","rollback"):
                raise
            check()
            return dict(binding=scope["binding"],head=log.head,action="plan",kind=req["kind"],
                        name=req["name"],revision=capture["revision"],projectBytes=error.actual,
                        limitBytes=change.workloads.WORKER_PROJECT)
        proof,expires = ledger.approval(log.secret,review,req["approval"] or None)
        reply = dict(binding=scope["binding"],head=log.head,action=req["action"],kind=req["kind"],name=req["name"],before=review["before"],
                     after=review["after"],revision=review["revision"])
        check()
        if req["action"]=="plan":
            return dict(reply,approval=proof,expires=expires)
        call,r,latest,again = revalidate(scope,args,check)
        dep = again["dep"]
        item = proposal["item"]
        need(latest==state and again.get("tenant")==log.tenant and again["upstreams"]==review["upstreams"] and dep==capture["dep"] and change.route(call,r,dep)==review["route"]
             and change.capacity_check(call,r,dep,proposal["want"])==review["seat"] and
             current_map(call,item)==review["existing"],"reviewed resource changed")
        ledger.approval(log.secret,review,proof)
        check()
        # Persist before the first mutation. Never replay an uncertain API call.
        guard.before_write(scope,args,call,root)
        log.begin(review,proof)
        saved = change.config(call,scope["target"],item,dry=False,expected=review["existing"])
        need(review["existing"] is None or digest(saved)==review["existing"],"replaced target source")
        variables = dict(review["variables"])
        secret = proposal["secret"]
        if secret:
            variables[secret["metadata"]["name"]] = change.stage_secret(call,secret,dry=False)
        need(sorted(variables)==proposal["variables"],"unregistered variable source")
        log.prepare(saved,variables)
        call,r,latest,again = revalidate(scope,args,check)
        need(latest==state and again.get("tenant")==log.tenant and again["upstreams"]==review["upstreams"] and again["dep"]==dep and change.route(call,r,dep)==review["route"] and
             change.capacity_check(call,r,dep,proposal["want"])==review["seat"],"project changed before patch")
        change.probes(call,r,scope["target"])
        check()
        need(current_map(call,item)==digest(saved),
             "source or project changed before patch")
        for ref,pin in variables.items():
            obj = decode(call("get","secret/"+ref,"-o","json",timeout=6))
            need(not obj["metadata"].get("deletionTimestamp") and obj["immutable"] is True and
                 digest(dict(uid=obj["metadata"]["uid"],data=obj["data"]))==pin,"variable changed before patch")
        ledger.approval(log.secret,review,proof)
        guard.before_write(scope,args,call,root)
        applied = change.patch(call,dep,proposal,dry=False)
        name = dep["metadata"]["name"]
        call("rollout","status","deployment/"+name,"--timeout=100s",timeout=110)
        after,evidence = verify_result(scope,args,review,log.saved,check)
        need(evidence["configUID"]==saved["metadata"]["uid"] and
             applied["metadata"]["generation"]==review["generation"],"unrelated release")
        log.finish(after,evidence)
        need(ledger.Ledger(files,scope).current==after,"unconfirmed release receipt")
        return dict(reply,verified=True)


def parse():
    # The network-facing decoder has no supplementary groups, credentials,
    # Kubernetes connection, state descriptor or caller-specified command.
    need(os.geteuid()>0 and os.getegid()>0 and not os.getgroups(),"privilege drop failed")
    with socket.socket(fileno=0) as conn:
        conn.settimeout(4)
        with conn.makefile("rb") as stream:
            line = stream.readline(MAX_REQUEST+1)
        need(line.endswith(b"\n") and len(line)<=MAX_REQUEST,"invalid frame")
        req = change.intent(decode(line))
        need(len(encode(dict(req,files={}))) <= 128 << 10 and
             (req["kind"]=="deploy" or len(line)<=128 << 10),"oversized Worker envelope")
        sys.stdout.buffer.write(encode(req))


def handle(files,pin,conn):
    pid,uid,_ = struct.unpack("3i",conn.getsockopt(socket.SOL_SOCKET,socket.SO_PEERCRED,12))
    fd = files.lock(True)
    try:
        scope = files.read_scope(pin)
        caller = guard.manager_peer(scope,(pid,uid))
        event = files.access(pin)
        activation = files.confirmed(pin)
        need(scope.get("protocol")==2 and event["action"]=="grant" and
             activation["active"]["services"][guard.units.MANAGER]==caller[2],"unregistered writer")
        def check():
            files.verify_files(scope)
            guard.check_gateway(event)
            need(files.read_scope(pin)==scope and files.access(pin)==event and
                 files.confirmed(pin)==activation and guard.manager_peer(scope,(pid,uid))==caller,
                 "Worker peer, scope or authority changed")
        check()
        account = pwd.getpwnam(files.writer_user)
        need(account.pw_uid>0 and account.pw_gid>0 and account.pw_uid!=uid,"unsafe writer identity")
        data = subprocess.run(["/usr/bin/python3","-IB",str(HERE/"worker_executor.py"),"parse"],
                    stdin=conn,stdout=subprocess.PIPE,stderr=subprocess.DEVNULL,timeout=7,check=True,
                    user=account.pw_uid,group=account.pw_gid,extra_groups=(),close_fds=True,
                    env={"PATH":"/usr/bin:/bin"},cwd="/").stdout
        need(len(data)<=MAX_REQUEST,"excessive intent")
        result = execute(files,scope,event,decode(data),check)
        conn.sendall(encode(result)+b"\n")
    finally:
        os.close(fd)


if __name__=="__main__":
    try:
        if sys.argv[1:]==["parse"]:
            parse()
        else:
            op,pin = sys.argv[1:]
            need(os.geteuid()==0 and len(pin)==64,"unverified change executor")
            with socket.socket(fileno=0) as conn:
                handle(guard.Files(op),pin,conn)
    except Exception:
        sys.exit("Controlled Worker change blocked. Check the project and local receipt before retrying.")
