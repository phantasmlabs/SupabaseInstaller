"""Closed set of changes to the bound user Functions deployment. No command or path inputs."""
import base64
import copy
import json
import hmac
import re
import sys
import time

from installer_host import Stop, decode, digest, encode, need
import project_lifecycle
import standard_config
import v3_manager_settings as settings
import v3_worker_limits as limits
import worker_inventory as view
import topology
import workloads

REVISION = "deployment.kubernetes.io/revision"
RELEASE = topology.WORKER_RELEASE
OWNER = settings.OWNER
HEX = r"[a-f0-9]{64}"


class ProjectSourceLimit(Stop):
    def __init__(self, actual):
        super().__init__("project source budget exceeded")
        self.actual = actual


def intent(req):
    need(type(req) is dict and set(req)=={"binding","actor","action","revision","head","kind",
         "name","value","files","approval"} and req["action"] in ("plan","apply") and
         type(req["revision"]) is int and req["revision"]>1 and re.fullmatch(HEX,req["actor"]) and
         re.fullmatch(HEX,req["head"]) and type(req["files"]) is dict and type(req["value"]) is str and
         (req["approval"]=="" if req["action"]=="plan" else re.fullmatch(r"[0-9]{10}\."+HEX,req["approval"])),
         "invalid change envelope")
    kind,name,files = req["kind"],req["name"],req["files"]
    need(type(name) is str and kind in ("deploy","rollback","undoFirstDeploy","configure","settingsRollback",
                                       "service","serviceRollback",*view.EDGE),
         "unknown Worker change")
    if kind in ("service","serviceRollback"):
        import worker_services
        need(name in view.SERVICES and not files and
             (worker_services.valid(name,req["value"]) if kind=="service" else req["value"]==""),
             "invalid service change")
    elif kind in view.VARIABLES:
        value = req["value"]
        need(limits.valid_variable(name) and not files and
             (0<len(value.encode())<=4096 and "\0" not in value if kind=="setVariable" else value==""),
             "invalid variable")
    elif kind in ("enableDispatcher","restoreDispatcher"):
        need(name=="dispatcher" and not files and not req["value"],"invalid dispatcher request")
    elif kind in ("configure","settingsRollback"):
        need(name in view.FIELDS and not files and
             (req["value"]!="" if kind=="configure" else req["value"]==""),"invalid configuration intent")
        limits.limits({name:req["value"]})
    else:
        need(kind!="logs" or req["action"]=="plan","logs are read-only")
        need(re.fullmatch(workloads.LABEL,name) and name not in ("main","health","bgsgs") and
             not req["value"] and (bool(files)==(kind=="deploy")),"invalid user function intent")
        if files:
            validate_modules(files)
    return req


def validate_modules(files):
    need("index.ts" in files and 1<=len(files)<=workloads.WORKER_FILES,"incomplete module set")
    for filename,text in files.items():
        need(re.fullmatch(r"[A-Za-z0-9_][A-Za-z0-9_-]{0,62}\.ts",filename)
             and type(text) is str and text.strip() and "\0" not in text,"invalid module")
    need(workloads.bundle_size(files)<=workloads.WORKER_SOURCE,"oversized function")


def permitted(event,req):
    need(event["action"]=="grant" and event["revision"]==req["revision"],"stale or missing grant")
    kind = req["kind"]
    required = {req["name"]} if kind in ("configure","settingsRollback","service","serviceRollback") else {kind}
    if kind in ("settingsRollback","serviceRollback"):
        required.add(kind)
    if kind=="undoFirstDeploy":
        required.add("rollback")
    need(required<=set(event["allow"]),"operation not granted")


def build(capture,event,req):
    """Derive every byte from reviewed code and the current immutable source."""
    intent(req)
    permitted(event,req)
    dep,source = capture["dep"],capture["source"]
    m = dep["metadata"]
    pod = dep["spec"]["template"]["spec"]
    c, = pod["containers"]
    cm,original = capture["maps"][source]
    app = m["name"].removesuffix("-functions")
    modules = dict(original)
    for files in original.values():
        validate_modules(files)
    values = copy.deepcopy(capture["settings"])
    old = values["values"]
    base = limits.checked(cm["data"],old)
    history = dict(capture["previous"])
    annotations = dict(m["annotations"])
    kind,name = req["kind"],req["name"]
    archive = copy.deepcopy(capture["archive"])
    env = c["env"]
    secret = None
    if kind in view.VARIABLES:
        need(capture["managed"],"enable the managed dispatcher first")
        current = capture["variables"].get(name)
        previous = archive["variables"]
        if kind=="setVariable":
            ref = app+"-wv-"+capture["release"][:20]
            secret = dict(apiVersion="v1",kind="Secret",type="Opaque",immutable=True,
                metadata=dict(name=ref,namespace=m["namespace"],
                    annotations={OWNER:m["annotations"][OWNER],"sbi.local/variable":name}),
                data=dict(value=base64.b64encode(req["value"].encode()).decode()))
            if current:
                old_value = capture["assets"]["inputs"]["secret/"+current]["data"]["value"]
                need(not hmac.compare_digest(old_value,secret["data"]["value"]),"unchanged variable")
        elif kind=="removeVariable":
            need(current,"variable not configured")
            ref = None
        else:
            need(name in previous,"variable has no previous version")
            ref = previous[name]
        need(current!=ref,"unchanged variable")
        previous[name] = current
        need(len(previous)<=32,"variable history full")
        var = limits.VARIABLE+name
        need(not any(e["name"]=="SBI_FN_"+name for e in env),"legacy variable name reserved")
        env = [v for v in env if v["name"]!=var]
        if ref:
            env.append(settings.secret_ref(var,ref,"value"))
        before = "present" if current else "absent"
        after = ("replaced" if current else "present") if ref else "absent"
    elif kind in ("enableDispatcher","restoreDispatcher"):
        originals = limits.variants(sorted(original))
        if kind=="enableDispatcher":
            need(not capture["managed"],"managed dispatcher already active")
            base = limits.managed(base)
            before,after = "original","managed"
        else:
            need(capture["managed"] and not capture["variables"],"active variables require managed dispatcher")
            base, = [s for s in originals if limits.managed(s)==base]
            before,after = "managed","original"
    elif kind in ("deploy","rollback","undoFirstDeploy","delete","restore"):
        deleted = archive["deleted"]
        before = digest(original[name]) if name in original else "absent"
        if kind=="delete":
            need(name in original and len(deleted)<32,"no active function or archive full")
            deleted[name] = [source]+([history.pop(name)] if name in history else [])
            del modules[name]
            after = "absent"
        elif kind=="restore":
            need(name not in original and name in deleted,"restore target was replaced")
            saved = deleted.pop(name)
            modules[name] = capture["maps"][saved[0]][1][name]
            validate_modules(modules[name])
            if len(saved)==2:
                history[name] = saved[1]
            after = digest(modules[name])
        elif kind=="undoFirstDeploy":
            first = capture.get("first")
            need(first and first["name"]==name and first["source"]==source and name not in history and
                 first["after"]==before and first["revision"]==capture["revision"],"no matching first deployment")
            del modules[name]
            after = "absent"
        else:
            if kind=="deploy":
                need(name not in deleted,"restore the archived name first")
                replacement = req["files"]
            else:
                need(name in history and name in original,"no rollback version")
                replacement = capture["maps"][history[name]][1][name]
                validate_modules(replacement)
            need(original.get(name)!=replacement,"unchanged function")
            if name in original:
                history[name] = source
            modules[name] = replacement
            after = digest(replacement)
        need(len(modules)<=8,"too many functions")
        def names(items):
            return "const allowed = new Set("+json.dumps(sorted(items),separators=(",",":"))+")"
        need(base.count(names(original))==1,"unrecognized dispatcher allowlist")
        base = base.replace(names(original),names(modules),1)
    else:
        budget = event["budget"]
        view.check_budget(budget)
        need(not old or values["budget"]==budget,"changing the active concurrency or budget requires review")
        previous = values["previous"]
        if kind=="settingsRollback":
            need(name in previous,"no previous value for this field")
        desired = previous[name] if kind=="settingsRollback" else req["value"]
        before = str(limits.limits(old)[name])
        previous[name] = old.pop(name,"")
        if desired:
            old[name] = desired
        after = str(limits.limits(old)[name])
        need(before!=after,"unchanged Worker setting")
        # Check the effective defaults as well, including a return to the base dispatcher.
        limits.arguments(c,dict(workerBudget=budget,gateway="envoy"),
                         old or {name:after})
        if old:
            values["budget"] = budget
        else:
            values.pop("budget",None)
        annotations[view.SETTINGS] = encode(values).decode()
    # Apply the same budget to replacements, archived restores and rollbacks.
    total = sum(workloads.bundle_size(files) for files in modules.values())
    if total > workloads.WORKER_PROJECT:
        raise ProjectSourceLimit(total)
    data = {fn+"."+module:text for fn,files in modules.items() for module,text in files.items()}
    data["main.index.ts"] = limits.render(base,values["values"])
    limits.checked(data,values["values"])
    need(sum(len(v.encode()) for v in data.values())<=1<<20,"oversized ConfigMap")
    target = app+"-fn-"+digest(data)[:16]
    need((target==source)==(kind in view.VARIABLES),"ambiguous source replacement")
    if archive!=capture["archive"]:
        annotations[limits.ARCHIVE] = encode(archive).decode()
    if kind=="undoFirstDeploy":
        need(target==first["original"],"unrecognized pre-deployment source")
    annotations[limits.HISTORY] = encode(dict(current=target,previous=history)).decode()
    annotations[settings.REV] = str(capture["revision"]+1)
    annotations[RELEASE] = capture["release"]
    item = dict(apiVersion="v1",kind="ConfigMap",immutable=True,data=data,
                metadata=dict(name=target,namespace=m["namespace"],annotations={OWNER:m["annotations"][OWNER]},
                              labels={"app.kubernetes.io/instance":app,"app.kubernetes.io/component":"functions",
                                      "app.kubernetes.io/managed-by":"supabase-manager"}))
    mounts = [v for v in c["volumeMounts"] if v["name"]!="source"]
    need(all(not v["mountPath"].startswith("/home/deno") for v in mounts),"overlapping mount")
    first_mount = next(i for i,v in enumerate(c["volumeMounts"]) if v["name"]=="source")
    mounts[first_mount:first_mount] = workloads._functions("unused",item)[0]["volumeMounts"]
    index, = [i for i,v in enumerate(pod["volumes"]) if v["name"]=="source"]
    args = view.arguments(c,values)
    want = copy.deepcopy(dep)
    want["metadata"]["annotations"] = annotations
    spec = want["spec"]["template"]["spec"]
    spec["volumes"][index]["configMap"]["name"] = target
    spec["containers"][0].update(args=args,volumeMounts=mounts,env=env)
    _,_,variables = limits.archive(want,app)
    ops = []
    for key in (settings.REV,limits.HISTORY,limits.ARCHIVE,view.SETTINGS,RELEASE):
        if annotations.get(key)!=m["annotations"].get(key):
            ops.append(dict(op="add",path="/metadata/annotations/"+key.replace("/","~1"),value=annotations[key]))
    if target!=source:
        ops.append(dict(op="replace",path=f"/spec/template/spec/volumes/{index}/configMap/name",value=target))
    for key,value in (("args",args),("volumeMounts",mounts),("env",env)):
        if c[key]!=value:
            ops.append(dict(op="replace",path="/spec/template/spec/containers/0/"+key,value=value))
    return dict(item=item,want=want,ops=ops,before=before,after=after,secret=secret,variables=sorted(variables))


def stage_secret(call,item,*,dry):
    ref = "secret/"+item["metadata"]["name"]
    need(not call("get",ref,"--ignore-not-found","-o","json",timeout=6),"variable source already exists")
    result = decode(call("create","-f","-","-o","json",*(["--dry-run=server"] if dry else []),
                         body=encode(item),timeout=10))
    meta = result["metadata"]
    need(all(meta[k]==v for k,v in item["metadata"].items()) and not meta.get("ownerReferences") and
         not meta.get("deletionTimestamp") and all(result[k]==item[k] for k in ("data","immutable","type","kind")),
         "variable source changed during admission")
    if not dry:
        need(meta["uid"] and meta["resourceVersion"] and
             decode(call("get",ref,"-o","json",timeout=6))==result,"variable source changed after creation")
        return digest(dict(uid=meta["uid"],data=result["data"]))


def signature(dep):
    m = dep["metadata"]
    need(not m.get("deletionTimestamp") and not m.get("ownerReferences") and m["uid"] and m["resourceVersion"],
         "foreign or terminating Functions deployment")
    # Only the controller's rollout counter may advance during the rollout.
    annotations = {k:v for k,v in m["annotations"].items() if k!=REVISION}
    return digest([m["name"],m["namespace"],m["uid"],m.get("labels"),annotations,dep["spec"]])


def verify_target(obj,change):
    need(signature(obj)==signature(change["want"]) and
         obj["metadata"]["generation"]==change["want"]["metadata"]["generation"]+1,
         "deployment differs from the reviewed patch")


def config(call,target,item,*,dry,expected):
    """Create only a content-addressed immutable source, or reuse a verified identical one."""
    app = target["identity"]
    name = item["metadata"]["name"]
    reader = standard_config.Reader(call,dict(project="ha.k3s-"+app["operation"],
                                            application=app["name"],namespace=app["namespace"]))
    ref = "configmap/"+name
    raw = call("get",ref,"--ignore-not-found","-o","json",timeout=6)
    need((digest(decode(raw)) if raw else None)==expected,"source changed after review")
    if not raw:
        raw = call("create","-f","-","-o","json",*(["--dry-run=server"] if dry else []),
                   body=encode(item),timeout=10)
    obj = decode(raw)
    m = obj["metadata"]
    limits.owned(reader,obj)
    need(m["namespace"]==app["namespace"] and m["name"]==name and not m.get("ownerReferences") and
         (expected is not None or m["annotations"][OWNER]==app["operation"] and
          item["metadata"]["labels"].items()<=m["labels"].items()) and
         obj.get("immutable") is True and obj["data"]==item["data"] and
         name==app["name"]+"-fn-"+digest(obj["data"])[:16],"source collision")
    if not dry:
        need(m["uid"] and m["resourceVersion"] and reader.config(name)==obj,"source changed during creation")
    return obj


def patch(call,dep,change,*,dry):
    # _patch prepends both metadata.uid and resourceVersion test operations.
    obj = project_lifecycle._patch(call,dep,change["ops"],dry=dry)
    verify_target(obj,change)
    need(obj["metadata"]["annotations"][REVISION]==dep["metadata"]["annotations"][REVISION] and
         (dry or obj["metadata"]["resourceVersion"]!=dep["metadata"]["resourceVersion"]),
         "unexpected controller revision or missing write confirmation")
    return obj


def no_autoscaler(call,dep):
    import topology
    for hpa in topology._items(call,"horizontalpodautoscalers.autoscaling"):
        need(hpa["spec"]["scaleTargetRef"]["name"]!=dep["metadata"]["name"],"Functions owned by HPA")


def capacity_check(call,r,dep,desired):
    return _functions_capacity(call,r,dep,desired,handoff=False)


def handoff_capacity(call,r,dep):
    """Existing signed dual placement only. No desired workload or rollout approval."""
    need(r["identity"].get("compactMixed") is True and dep["spec"]["replicas"]==2,
         "expected compact mixed Functions pair")
    seats = _functions_capacity(call,r,dep,dep,handoff=True)
    return dict(mode="management-only",seats=seats)


def _functions_capacity(call,r,dep,desired,*,handoff):
    spec = dep["spec"]
    pod = spec["template"]["spec"]
    c, = pod["containers"]
    strategy = spec["strategy"]
    need(c["name"]=="functions" and not spec.get("paused") and strategy["type"]=="RollingUpdate" and
         strategy["rollingUpdate"]=={"maxUnavailable":0,"maxSurge":1} and
         c["readinessProbe"]["httpGet"]["path"]=="/health" and
         c["readinessProbe"]["httpGet"]["port"] in (9000,"http") and not pod.get("initContainers") and
         pod.get("automountServiceAccountToken") is False and not pod.get("hostNetwork") and
         not pod.get("hostPID") and not pod.get("hostIPC") and (not pod.get("affinity") or spec["replicas"]==2) and
         c["securityContext"]["allowPrivilegeEscalation"] is False and
         c["securityContext"]["readOnlyRootFilesystem"] is True and
         not c["securityContext"].get("privileged") and not c["securityContext"]["capabilities"].get("add") and
         "ALL" in c["securityContext"]["capabilities"]["drop"] and
         pod["securityContext"]["runAsNonRoot"] is True and
         not any("hostPath" in v for v in pod["volumes"]),"unsafe rollout or isolation policy")
    for obj in (dep,desired):
        duration = limits.limits(view.dispatcher(obj)["values"])["workerTimeoutMs"]
        need(pod["terminationGracePeriodSeconds"]*1000>=duration+5000,"insufficient drain time")
    no_autoscaler(call,dep)
    if handoff:
        seat = budgets(call,placement(call,r,dep),dep,handoff=True)
    else:
        seat = surge(call,r,dep)
    no_autoscaler(call,dep)
    need(decode(call("get","deployment/"+dep["metadata"]["name"],"-o","json",timeout=6))==dep,
         "Functions deployment changed while sampling")
    return seat


def _admit(ok,message):
    # Only fixed reasons and resource quantities reach the local journal.
    # Never forward exception contents or host statistics over the socket.
    if not ok:
        print("Rolling update blocked",message,file=sys.stderr,flush=True)
        raise Stop(message)


def _host(call,seat):
    import compute_nodes
    nodes = compute_nodes._inventory(call)
    found = [(n,o) for n,o in nodes if n["name"]==seat["name"]]
    _admit(len(found)==1 and seat["ip"] and sum(n["ip"]==seat["ip"] for n,_ in nodes)==1,
         "missing or ambiguous surge host")
    live,obj = found[0]
    _admit(live["schedulable"] and live["uid"]==seat["uid"] and live["ip"]==seat["ip"],
         "unknown or unavailable surge host")
    for key in ("MemoryPressure","DiskPressure","PIDPressure"):
        _admit([v["status"] for v in obj["status"]["conditions"] if v["type"]==key]==["False"],
             "surge host pressure or missing condition "+key)
    return obj


def _headroom(reading,requested,required):
    cpu,used,free = reading[:3]
    _admit(cpu>0,"invalid surge CPU capacity")
    _admit(used<=cpu*.75,f"surge CPU used {used:.9f} exceeds 75 percent limit {cpu*.75:.9f}")
    _admit(used+requested<=cpu*.90,
         f"surge projected CPU {used+requested:.9f} exceeds 90 percent limit {cpu*.90:.9f}")
    _admit(free>=required,f"surge available memory {free} MiB below required {required} MiB")


def _observe(call,seat,obj,requested,required):
    import mixed_capacity
    # K3s reports cached CPU rates over the preceding kubelet interval. Leave
    # two 10 s ticks for the last local image read to leave that interval.
    # Fixed schedule, independent of values. Never poll until a low reading.
    start = time.time()
    deadline = time.monotonic()+45
    previous = None
    for index,delay in enumerate((21,11),1):
        time.sleep(delay)
        current = _host(call,seat)
        _admit(all(obj["status"][key]==current["status"][key] for key in ("capacity","allocatable")),
             "surge host capacity changed")
        try:
            reading = mixed_capacity.sample(call,current)
        except (KeyError,ValueError,TypeError,OverflowError):
            _admit(False,"invalid, stale or unavailable surge measurement")
        print(f"Functions surge sample {index} cpu_time={reading.cpu_time:.3f} memory_time={reading.memory_time:.3f} "
              f"used={reading.used:.9f} cores={reading.cores:g} request={requested:g} "
              f"free_MiB={reading.free} required_MiB={required}",file=sys.stderr,flush=True)
        _admit(time.monotonic()<=deadline and min(reading.cpu_time,reading.memory_time)>start+10
             and abs(reading.cpu_time-reading.memory_time)<=5,
             "missing timely post-verification capacity sample")
        if previous:
            _admit(reading.cpu_time>previous.cpu_time and reading.memory_time>previous.memory_time,
                 "repeated or regressing surge capacity sample")
        _headroom(reading,requested,required)
        previous = reading
    return current


def placement(call,r,dep):
    """Recognize only the exact Installer placement. No free-form scheduling hints."""
    import project_balance
    import v3_dual
    spec=dep["spec"]
    pod=spec["template"]["spec"]
    c,=pod["containers"]
    role=c["name"]
    layout=r["identity"]
    seats=[layout["db"],*layout["replicas"]]
    if spec["replicas"]==1:
        need(not pod.get("affinity") and project_balance.MARK not in dep["metadata"]["annotations"],
             "unexpected singleton placement")
        seat,=[n for n in seats if n["name"]==pod["nodeName"]]
        return [seat]
    need(spec["replicas"]==2 and layout["starterRole"]=="mixed" and len(seats)==2
         and layout["app"]==layout["db"] and not pod.get("nodeSelector") and "nodeName" not in pod
         and dep["metadata"]["name"]==r["name"]+"-"+role
         and all(len({n[k] for n in seats})==2 for k in ("uid","name","ip")),
         "unregistered mixed placement")
    if role=="realtime":
        import realtime_pair
        state=r["realtimePair"]
        need(state["phase"]=="paired" and dep["metadata"]["uid"]==state["proof"]["uid"] and
             spec==state["dual"]==realtime_pair.registered_template(r,state),"unknown Realtime placement")
    elif role=="functions":
        need(decode(dep["metadata"]["annotations"][project_balance.MARK])==seats and
             all(pod.get(k)==v for k,v in project_balance._layout(dep,seats).items()),
             "Functions placement differs from registered seats")
    else:
        need(role in ("auth","storage") and not pod.get("topologySpreadConstraints"),
             "unexpected dual service")
        v3_dual.check_placement(r,dep,role)
    for seat in seats:
        _host(call,seat)
    return seats


def surge(call,r,dep):
    seats=placement(call,r,dep)
    if len(seats)==1:
        return seat_budget(call,seats[0],dep)
    return budgets(call,seats,dep)


def budgets(call,seats,dep,*,handoff=False):
    # Observe the two registered hosts over the same fixed sampling window.
    from concurrent.futures import ThreadPoolExecutor
    need(len(seats)==2,"expected two surge hosts")
    with ThreadPoolExecutor(2) as workers:
        return list(workers.map(lambda seat:seat_budget(call,seat,dep,handoff=handoff),seats))


def seat_budget(call,seat,dep,*,handoff=False):
    import capacity
    import mixed_capacity
    import topology
    pod = dep["spec"]["template"]["spec"]
    c, = pod["containers"]
    node = seat["name"]
    obj = _host(call,seat)
    requests = c["resources"]["requests"]
    memory = limits.mib(c["resources"].get("limits",{}).get("memory",requests["memory"]))
    requested = capacity._quantity(requests["cpu"],"cpu")
    required = mixed_capacity.RESERVE_MIB + (0 if handoff else memory)
    if c["name"]=="functions":
        obj = _observe(call,seat,obj,requested,required)
    else:
        need(not handoff,"unexpected management handoff workload")
        _headroom(mixed_capacity.read(call,obj),requested,required)
    # Check all bound Pod reservations, not just instantaneous utilization.
    pods = topology._items(call,"pods","--all-namespaces","--field-selector=spec.nodeName="+node)
    active = [p["spec"] for p in pods if p["status"]["phase"] not in ("Failed","Succeeded")]
    available = obj["status"]["allocatable"]
    slots = int(available["pods"])
    _admit(len(active)+1<=slots,f"pod slots exhausted required {len(active)+1} allocatable {slots}")
    for key in ("cpu","memory"):
        def quantity(values):
            return capacity._quantity(values.get(key,"0"),key)
        def reservation(p):
            # Conservatively count all init and sidecar requests.
            return quantity(p.get("overhead",{}))+sum(quantity(item.get("resources",{}).get("requests",{}))
                     for item in p["containers"]+p.get("initContainers",[]))
        # Keep the original CPU and slot checks. Only the memory of the
        # non-existent surge replica is excluded from a management handoff.
        reserved = sum(reservation(p) for p in active)
        if not handoff or key!="memory":
            reserved += reservation(pod)
        _admit(reserved<=quantity(available),
             f"insufficient schedulable {key} required {reserved} allocatable {quantity(available)}")
    return [node,seat["uid"],requests]


def functions_image(call,r,dep,pod,tag,status,*,dual_seats=None):
    import runtime_catalog
    import runtime_image
    import topology
    nodes = topology._items(call,"nodes")
    node, = [obj for obj in nodes if obj["metadata"]["name"]==pod["spec"]["nodeName"]]
    info = node["status"]["nodeInfo"]
    catalog,checksum = runtime_catalog.catalog()
    lock = runtime_catalog.pin(catalog,info["operatingSystem"]+"/"+info["architecture"],tag)
    receipt=r.get("runtimeApps")
    expected=receipt["to"]["functions"] if receipt else workloads.FUNCTIONS_IMAGE
    need(tag==expected and tag in workloads.APP_PAIRS["functions"] and
         (not receipt or receipt["phase"] in ("complete","reverted") and
          receipt["catalog"]==checksum) and status["name"]=="functions" and
         status["imageID"].removeprefix("docker-pullable://")!=lock["config"],"unverified Edge runtime")
    if not runtime_catalog.matches_image(lock,tag,status):
        need(dual_seats is None and dep["spec"]["replicas"]==1,
             "dual Functions requires an official manifest or index; local conversion is singleton-only")
        runtime_image.verify_singleton(r,dep,node,pod,tag,lock,status,"functions")
    if dual_seats is not None:
        # The signed placement pins the current image ID. Both offline targets
        # must be able to reproduce it before we prepare a rollout.
        expected_nodes = {seat["name"]:seat["uid"] for seat in dual_seats}
        full = runtime_catalog.canonical(tag)
        prefix = full.rsplit(":",1)[0]+"@"
        image = prefix + status["imageID"].split("@")[-1]
        selected = [n for n in nodes if n["metadata"]["name"] in expected_nodes]
        need(len(expected_nodes)==len(selected)==2 and
             {n["metadata"]["name"]:n["metadata"]["uid"] for n in selected}==expected_nodes,
             "Functions placement nodes changed")
        for target in selected:
            info = target["status"]["nodeInfo"]
            pin = runtime_catalog.pin(catalog,info["operatingSystem"]+"/"+info["architecture"],tag)
            refs = [row["names"] for row in target["status"].get("images",[]) if full in row["names"]]
            need(runtime_catalog.matches_image(pin,tag,status) and len(refs)==1 and
                 {ref for ref in refs[0] if ref.startswith(prefix)}=={image},
                 "missing or conflicting official Functions digest on "+target["metadata"]["name"])


def route(call,r,dep,port=9000,*,dual_seats=None):
    import standard_gateway
    import topology
    name = dep["metadata"]["name"]
    svc = standard_gateway.owned(call,r,"service",name)
    selector = dep["spec"]["selector"]["matchLabels"]
    need(svc["spec"]["type"]=="ClusterIP" and svc["spec"]["selector"]==selector and
         selector and any(p["port"]==port and p["targetPort"] in (port,"http")
                          for p in svc["spec"]["ports"]),"unexpected Functions route")
    query = ",".join(k+"="+v for k,v in sorted(selector.items()))
    sets = {(m["name"],m["uid"]) for obj in topology._items(call,"replicasets","-l",query)
            if (m:=obj["metadata"])["namespace"]==r["namespace"] and not m.get("deletionTimestamp")
            and m.get("annotations",{}).get(REVISION)==dep["metadata"]["annotations"][REVISION]
            and project_lifecycle._child(m,"Deployment",{(name,dep["metadata"]["uid"])})}
    need(len(sets)==1,"ambiguous active Functions ReplicaSet")
    want = dep["spec"]["template"]["spec"]
    expected, = want["containers"]
    seats=placement(call,r,dep)
    remaining={seat["name"]:seat for seat in seats}
    pods = {}
    for obj in topology._items(call,"pods","-l",query):
        m,p = obj["metadata"],obj["spec"]
        if m.get("deletionTimestamp"):
            continue
        actual, = p["containers"]
        status, = obj["status"]["containerStatuses"]
        need(m["namespace"]==r["namespace"] and project_lifecycle._child(m,"ReplicaSet",sets)
             and topology._ready(obj) and status["ready"] and status["imageID"] and
             p["nodeName"] in remaining and p.get("automountServiceAccountToken") is False and
             not any(p.get(k) for k in ("hostNetwork","hostPID","hostIPC","initContainers","ephemeralContainers")) and
             p.get("securityContext",{})==want.get("securityContext",{}) and
             all(actual.get(k)==expected.get(k) for k in
                 ("name","image","args","command","env","envFrom","resources","volumeMounts","securityContext"))
             and p.get("volumes",[])==want.get("volumes",[]),"unverified function replica")
        if port==9000:
            need(actual["name"]=="functions","foreign Functions container")
            functions_image(call,r,dep,obj,actual["image"],status,dual_seats=dual_seats)
        seat=remaining.pop(p["nodeName"])
        pods[m["uid"]] = [obj["status"]["podIP"],status["imageID"]]
        if len(seats)==2:
            need(m["uid"] and obj["status"]["hostIP"]==seat["ip"] and status["name"]==expected["name"]
                 and status["containerID"] and status["state"]["running"]["startedAt"]
                 and not svc["spec"].get("publishNotReadyAddresses"),"unbound dual replica")
            pods[m["uid"]].extend([seat,status["containerID"],status["state"]["running"]["startedAt"]])
    endpoints = set()
    for obj in topology._items(call,"endpointslices.discovery.k8s.io","-l","kubernetes.io/service-name="+name):
        m = obj["metadata"]
        need(m["namespace"]==r["namespace"] and not m.get("deletionTimestamp") and
             project_lifecycle._child(m,"Service",{(name,svc["metadata"]["uid"])}),
             "unowned endpoint slice")
        for ep in obj["endpoints"]:
            if not ep["conditions"].get("ready") or ep["conditions"].get("terminating"):
                continue
            ref = ep["targetRef"]
            need(ref["kind"]=="Pod" and ref["namespace"]==r["namespace"] and
                 ref["uid"] in pods and pods[ref["uid"]][0] in ep["addresses"],"foreign function endpoint")
            if len(seats)==2:
                need(ref["uid"] not in endpoints and ep["nodeName"]==pods[ref["uid"]][2]["name"]
                     and ep["addresses"]==[pods[ref["uid"]][0]],"ambiguous dual endpoint")
            endpoints.add(ref["uid"])
    need(not remaining and len(pods)==dep["spec"]["replicas"] and endpoints==pods.keys() and
         len({v[1] for v in pods.values()})==1,"incomplete function routing")
    return dict(service=digest([svc["metadata"]["uid"],svc["spec"]]),pods=digest([sorted(sets),pods]),
                image=digest(next(iter(pods.values()))[1]))


def probes(call,r,target):
    import http.client
    import manager_watch
    import standard_gateway
    import time
    host = target["api"][8:]
    anon = standard_gateway.legacy_keys(call,r)[0]
    health = manager_watch.probe(dict(host=host,identity=target["identity"],publicKey=anon),int(time.time()))
    need(health["ok"],"unverified public API")
    # Health is handled by the verified dispatcher before the user function lookup.
    # Do not invoke a business endpoint, even with an invalid user token.
    for headers,expected in (({},401),({"apikey":anon},200)):
        conn = http.client.HTTPSConnection(host,443,timeout=6)
        try:
            conn.request("GET","/functions/v1/health",headers=headers)
            reply = conn.getresponse()
            need(reply.status==expected and (expected==401 or reply.read(16)==b"ok"),
                 "gateway challenge or function health failed")
        finally:
            conn.close()
