"""Closed set of changes to the bound user Functions deployment. No command or path inputs."""
import copy
import json
import re

from installer_host import decode, digest, encode, need
import project_lifecycle
import standard_config
import v3_manager_settings as settings
import v3_worker_limits as limits
import worker_inventory as view
import workloads

REVISION = "deployment.kubernetes.io/revision"
RELEASE = "sbi.local/worker-release"
OWNER = settings.OWNER
HEX = r"[a-f0-9]{64}"


def intent(req):
    need(type(req) is dict and set(req)=={"binding","actor","action","revision","head","kind",
         "name","value","files","approval"} and req["action"] in ("plan","apply") and
         type(req["revision"]) is int and req["revision"]>1 and re.fullmatch(HEX,req["actor"]) and
         re.fullmatch(HEX,req["head"]) and type(req["files"]) is dict and type(req["value"]) is str and
         (req["approval"]=="" if req["action"]=="plan" else re.fullmatch(r"[0-9]{10}\."+HEX,req["approval"])),
         "invalid change envelope")
    kind,name,files = req["kind"],req["name"],req["files"]
    need(type(name) is str and kind in ("deploy","rollback","undoFirstDeploy","configure","settingsRollback"),
         "unknown Worker change")
    if kind in ("configure","settingsRollback"):
        need(name in view.FIELDS and not files and
             (req["value"]!="" if kind=="configure" else req["value"]==""),"invalid configuration intent")
        limits.limits({name:req["value"]})
    else:
        need(re.fullmatch(workloads.LABEL,name) and name not in ("main","health","bgsgs") and
             not req["value"] and (bool(files)==(kind=="deploy")),"invalid user function intent")
        if files:
            validate_modules(files)
    return req


def validate_modules(files):
    need("index.ts" in files and 1<=len(files)<=16,"incomplete module set")
    size = 0 if len(files)==1 else 5
    for filename,text in files.items():
        need(re.fullmatch(r"[A-Za-z0-9_][A-Za-z0-9_-]{0,62}\.ts",filename)
             and type(text) is str and text.strip() and "\0" not in text,"invalid module")
        size += len(text.encode())+(len(filename)+2 if len(files)>1 else 0)
    need(size<=workloads.MAX_SOURCE,"oversized function")


def permitted(event,req):
    need(event["action"]=="grant" and event["revision"]==req["revision"],"stale or missing grant")
    kind = req["kind"]
    required = {req["name"]} if kind in ("configure","settingsRollback") else {kind}
    if kind=="settingsRollback":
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
    if kind in ("deploy","rollback","undoFirstDeploy"):
        before = digest(original[name]) if name in original else "absent"
        if kind=="undoFirstDeploy":
            first = capture.get("first")
            need(first and first["name"]==name and first["source"]==source and name not in history and
                 first["after"]==before and first["revision"]==capture["revision"],"no matching first deployment")
            del modules[name]
            after = "absent"
        else:
            if kind=="deploy":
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
    data = {fn+"."+module:text for fn,files in modules.items() for module,text in files.items()}
    data["main.index.ts"] = limits.render(base,values["values"])
    limits.checked(data,values["values"])
    target = app+"-fn-"+digest(data)[:16]
    need(target!=source,"ambiguous source replacement")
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
    spec["containers"][0].update(args=args,volumeMounts=mounts)
    ops = []
    for key in (settings.REV,limits.HISTORY,view.SETTINGS,RELEASE):
        if annotations.get(key)!=m["annotations"].get(key):
            ops.append(dict(op="add",path="/metadata/annotations/"+key.replace("/","~1"),value=annotations[key]))
    ops.append(dict(op="replace",path=f"/spec/template/spec/volumes/{index}/configMap/name",value=target))
    for key,value in (("args",args),("volumeMounts",mounts)):
        if c[key]!=value:
            ops.append(dict(op="replace",path="/spec/template/spec/containers/0/"+key,value=value))
    return dict(item=item,want=want,ops=ops,before=before,after=after)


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
    import capacity
    import compute_nodes
    import mixed_capacity
    import topology
    spec = dep["spec"]
    pod = spec["template"]["spec"]
    c, = pod["containers"]
    strategy = spec["strategy"]
    need(not spec.get("paused") and strategy["type"]=="RollingUpdate" and
         strategy["rollingUpdate"]=={"maxUnavailable":0,"maxSurge":1} and
         c["readinessProbe"]["httpGet"]["path"]=="/health" and
         c["readinessProbe"]["httpGet"]["port"] in (9000,"http") and not pod.get("initContainers") and
         pod.get("automountServiceAccountToken") is False and not pod.get("hostNetwork") and
         not pod.get("hostPID") and not pod.get("hostIPC") and not pod.get("affinity") and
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
    # The supported two-seat layout pins Functions to a known host. Do not
    # silently assume another node can accept the additional replica.
    node = pod["nodeName"]
    seat, = [n for n in [r["identity"]["db"],*r["identity"]["replicas"]] if n["name"]==node]
    live,obj = next((n,o) for n,o in compute_nodes._inventory(call) if n["name"]==node)
    need(live["schedulable"] and live["uid"]==seat["uid"] and live["ip"]==seat["ip"],
         "unknown or unavailable Functions host")
    cpu,used,free = mixed_capacity.read(call,obj)
    requests = c["resources"]["requests"]
    memory = limits.mib(c["resources"].get("limits",{}).get("memory",requests["memory"]))
    need(used+capacity._quantity(requests["cpu"],"cpu")<=cpu*.90 and used<=cpu*.75 and free>=384+memory,
         "no capacity for surge replica")
    # Check all bound Pod reservations, not just instantaneous utilization.
    pods = topology._items(call,"pods","--all-namespaces","--field-selector=spec.nodeName="+node)
    active = [p["spec"] for p in pods if p["status"]["phase"] not in ("Failed","Succeeded")]
    available = obj["status"]["allocatable"]
    need(len(active)+1<=int(available["pods"]),"pod slots exhausted")
    for key in ("cpu","memory"):
        def quantity(values):
            return capacity._quantity(values.get(key,"0"),key)
        def reservation(p):
            # Conservatively count all init and sidecar requests.
            return quantity(p.get("overhead",{}))+sum(quantity(item.get("resources",{}).get("requests",{}))
                     for item in p["containers"]+p.get("initContainers",[]))
        need(sum(reservation(p) for p in active)+reservation(pod)<=quantity(available),
             "insufficient schedulable capacity")
    return [node,live["uid"],requests]


def route(call,r,dep):
    import standard_gateway
    import topology
    name = dep["metadata"]["name"]
    svc = standard_gateway.owned(call,r,"service",name)
    selector = dep["spec"]["selector"]["matchLabels"]
    need(svc["spec"]["type"]=="ClusterIP" and svc["spec"]["selector"]==selector and
         selector and any(p["port"]==9000 and p["targetPort"] in (9000,"http")
                          for p in svc["spec"]["ports"]),"unexpected Functions route")
    query = ",".join(k+"="+v for k,v in sorted(selector.items()))
    sets = {(m["name"],m["uid"]) for obj in topology._items(call,"replicasets","-l",query)
            if (m:=obj["metadata"])["namespace"]==r["namespace"] and not m.get("deletionTimestamp")
            and m.get("annotations",{}).get(REVISION)==dep["metadata"]["annotations"][REVISION]
            and project_lifecycle._child(m,"Deployment",{(name,dep["metadata"]["uid"])})}
    need(len(sets)==1,"ambiguous active Functions ReplicaSet")
    want = dep["spec"]["template"]["spec"]
    expected, = want["containers"]
    pods = {}
    for obj in topology._items(call,"pods","-l",query):
        m,p = obj["metadata"],obj["spec"]
        if m.get("deletionTimestamp"):
            continue
        actual, = p["containers"]
        status, = obj["status"]["containerStatuses"]
        need(m["namespace"]==r["namespace"] and project_lifecycle._child(m,"ReplicaSet",sets)
             and topology._ready(obj) and status["ready"] and status["imageID"] and
             p["nodeName"]==want["nodeName"] and p.get("automountServiceAccountToken") is False and
             not any(p.get(k) for k in ("hostNetwork","hostPID","hostIPC","initContainers","ephemeralContainers")) and
             p["securityContext"]==want["securityContext"] and
             all(actual.get(k)==expected.get(k) for k in
                 ("name","image","args","command","env","envFrom","resources","volumeMounts","securityContext"))
             and [v for v in p["volumes"] if v["name"]=="source"]==
                 [v for v in want["volumes"] if v["name"]=="source"],"unverified function replica")
        pods[m["uid"]] = [obj["status"]["podIP"],status["imageID"]]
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
            endpoints.add(ref["uid"])
    need(len(pods)==dep["spec"]["replicas"] and endpoints==pods.keys() and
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
