"""Revisioned user dispatcher limits. Never touch the system Edge deployment."""
import json
import re

import project_worker as worker
from project_worker import require
import workloads

LIMITS = {"workerTimeoutMs":(1000,3600000,60000), "memoryLimitMb":(16,4096,150)}
MARK = "supabase-manager.io/worker-limits"
HISTORY = "sbi.local/function-history"
ARCHIVE = "sbi.local/worker-archive"
VARIABLE = "SBI_WV_"
BASE = ["start","--main-service","/home/deno/functions/main"]


def limits(values):
    require(isinstance(values,dict) and values.keys() <= LIMITS.keys())
    result = {}
    for key,(lo,hi,default) in LIMITS.items():
        raw = values.get(key,"")
        require(isinstance(raw,str) and (not raw or re.fullmatch("[1-9][0-9]{0,6}",raw)))
        result[key] = int(raw) if raw else default
        require(lo <= result[key] <= hi)
    return result


def valid_variable(name):
    return (isinstance(name,str) and re.fullmatch("[A-Z][A-Z0-9_]{0,62}",name)
            and not name.startswith(("SUPABASE_","SB_","SBI_","DENO_","HA_","AWS_","KUBERNETES_","POSTGRES_"))
            and name not in ("PATH","HOME","LD_PRELOAD","LD_LIBRARY_PATH","JWT_SECRET","DATABASE_URL"))


def archive(dep,app):
    def unique(pairs):
        value = dict(pairs)
        require(len(value)==len(pairs))
        return value
    meta = dep["metadata"]
    saved = json.loads(meta["annotations"].get(ARCHIVE,'{"variables":{},"deleted":{}}'),object_pairs_hook=unique)
    require(set(saved)=={"deleted","variables"} and type(saved["deleted"]) is dict and
            type(saved["variables"]) is dict and len(saved["deleted"])<=32 and len(saved["variables"])<=32)
    for name,refs in saved["deleted"].items():
        require(re.fullmatch(workloads.LABEL,name) and name not in ("health","main","bgsgs") and
                type(refs) is list and len(refs) in (1,2) and len(set(refs))==len(refs) and
                all(re.fullmatch(re.escape(app)+"-fn-[a-f0-9]{16}",ref) for ref in refs))
    active = {}
    c, = dep["spec"]["template"]["spec"]["containers"]
    for item in c.get("env",[]):
        if item["name"].startswith(VARIABLE):
            key = item["name"][len(VARIABLE):]
            ref = item["valueFrom"]["secretKeyRef"]["name"]
            require(key not in active and item==dict(name=VARIABLE+key,
                valueFrom=dict(secretKeyRef=dict(name=ref,key="value"))))
            active[key] = ref
    previous = saved["variables"]
    require(active.keys()<=previous.keys())
    refs = {}
    for key in previous:
        require(valid_variable(key) and active.get(key)!=previous[key])
        for ref in (active.get(key),previous[key]):
            if ref is not None:
                require(re.fullmatch(re.escape(app)+"-wv-[a-f0-9]{20}",ref) and ref not in refs)
                refs[ref] = key
    require(not any(e["name"].removeprefix("SBI_FN_") in active for e in c.get("env",[]) if e["name"].startswith("SBI_FN_")))
    return saved,active,refs


def managed(source):
    # Preserve the precise verifier of the enrolled dispatcher, including the
    # legacy HS256-only verifier. Expose only explicitly bound user variables.
    import v3_function_logs
    standard = "envVars:[]"
    legacy = 'envVars:Object.entries(Deno.env.toObject()).filter(([k])=>/^SBI_FN_[A-Z][A-Z0-9_]{0,62}$/.test(k)).map(([k,v])=>[k.slice(7),v])'
    prefix = "SBI_WV_" if standard in source else "SBI_(?:FN|WV)_"
    needle = standard if standard in source else legacy
    require(source.count(needle)==1)
    return v3_function_logs.instrument(source.replace(needle,legacy.replace("SBI_FN_",prefix)))


def variants(names):
    source = workloads.DISPATCHER.replace("__NAMES__",json.dumps(names,separators=(",",":")))
    config = dict(kind="ConfigMap",metadata=dict(name="x"*16),data={"main.index.ts":source})
    worker.enable_dispatcher([config])
    return (source,config["data"]["main.index.ts"])


def checked(data, values):
    names = sorted(worker.sources(dict(data=data)))
    require(len(names)<=8 and all(n+".index.ts" in data for n in names))
    originals = variants(names)
    for candidate in (*originals,*map(managed,originals)):
        if render(candidate,values) == data["main.index.ts"]:
            return candidate
    raise ValueError("unrecognized Edge dispatcher")


def render(source, values):
    for key,value in limits(values).items():
        token = key+":"+str(LIMITS[key][2])
        require(source.count(token)==1)
        source = source.replace(token,key+":"+str(value))
    return source


def mib(raw):
    match = re.fullmatch(r"([1-9][0-9]{0,8})(Ki|Mi|Gi|)",raw)
    require(match)
    return int(match[1])*{"":1,"Ki":1024,"Mi":1<<20,"Gi":1<<30}[match[2]]//(1<<20)


def arguments(c, cfg, values):
    if not values:
        return BASE
    budget = cfg["workerBudget"]
    count = budget["parallelism"]
    require(type(count) is int and 1 <= count <= 100)
    params = limits(values)
    for name in ("totalMs","idleMs"):
        timeout = budget[name]
        require(type(timeout) is int and timeout > params["workerTimeoutMs"])
        if cfg.get("gateway")=="envoy":
            require(timeout <= {"totalMs":410000,"idleMs":160000}[name])
    resources = c["resources"]
    # Without a hard limit, never allocate more than the reserved request.
    memory = mib(resources.get("limits",{}).get("memory",resources["requests"]["memory"]))
    require(params["memoryLimitMb"]*count + 96 <= memory)
    return BASE+["--max-parallelism",str(count)]


def owned(p,config):
    meta = config["metadata"]
    owner = meta.get("annotations",{}).get("supabase-manager.io/elastic-install")
    labels = meta.get("labels",{})
    require(not meta.get("deletionTimestamp") and not config.get("binaryData"))
    require(owner==p.id[7:] or (owner is None and labels.get("app.kubernetes.io/instance")==p.cfg["application"]
            and labels.get("app.kubernetes.io/component")=="functions"
            and labels.get("app.kubernetes.io/managed-by")=="supabase-manager"))


def source(p,dep):
    pod = dep["spec"]["template"]["spec"]
    c, = pod["containers"]
    index, = [i for i,v in enumerate(pod["volumes"]) if v["name"]=="source"]
    name = pod["volumes"][index]["configMap"]["name"]
    config = p.config(name)
    owned(p,config)
    data = config["data"]
    values = json.loads(dep["metadata"]["annotations"].get(MARK,"{}"))
    require(isinstance(values,dict) and all(values.values()))
    require(c["name"]=="functions" and dep["metadata"]["name"]==p.cfg["application"]+"-functions")
    require(c["args"]==arguments(c,p.cfg,values) and c["command"]==["/usr/local/bin/edge-runtime"])
    require([m["subPath"] for m in c["volumeMounts"] if m["mountPath"]=="/home/deno/functions/main/index.ts"
             and m["name"]=="source" and m.get("readOnly")]==["main.index.ts"])
    return c,index,name,data,values,checked(data,values)


def update(p,dep,edits,annotations):
    require(p.cfg.get("functionWrite") is True and p.cfg.get("workerBudget"))
    c,index,current,data,values,base = source(p,dep)
    pointers = json.loads(annotations.get(HISTORY,'{}'))
    require(not pointers or pointers["current"]==current)
    limits(edits)
    values.update(edits)
    values = {k:v for k,v in values.items() if v}
    args = arguments(c,p.cfg,values)
    new = dict(data,**{"main.index.ts":render(base,values)})
    target = p.cfg["application"]+"-fn-"+worker.digest(new)[:16]
    item = dict(apiVersion="v1",kind="ConfigMap",immutable=True,data=new,
                metadata=dict(name=target,namespace=p.cfg["namespace"],
                              annotations={"supabase-manager.io/elastic-install":p.id[7:]},
                              labels={"app.kubernetes.io/instance":p.cfg["application"],
                                      "app.kubernetes.io/component":"functions",
                                      "app.kubernetes.io/managed-by":"supabase-manager"}))
    if not p.call("get","configmap/"+target,"--ignore-not-found","-o","json",timeout=5):
        p.call("create","-f","-",body=json.dumps(item).encode(),timeout=5)
    saved = p.config(target)
    require(saved["data"]==new)
    owned(p,saved)
    if pointers:
        annotations[HISTORY] = json.dumps(dict(pointers,current=target))
    annotations[MARK] = json.dumps(values,sort_keys=True)
    return [dict(op="replace",path=f"/spec/template/spec/volumes/{index}/configMap/name",value=target),
            dict(op="replace",path="/spec/template/spec/containers/0/args",value=args)]


def applied(p,dep):
    if MARK not in dep["metadata"]["annotations"]:
        return True
    c,_,name,_,_,_ = source(p,dep)
    labels = dep["spec"]["selector"]["matchLabels"]
    listing = json.loads(p.call("get","pods","-l",",".join(k+"="+v for k,v in labels.items()),"-o","json",timeout=5))
    require(not listing.get("metadata",{}).get("continue"))
    pods = listing["items"]
    if len(pods)!=dep["spec"]["replicas"]:
        return False
    for pod in pods:
        spec = pod["spec"]
        actual, = spec["containers"]
        if (pod["metadata"].get("deletionTimestamp") or pod["metadata"]["namespace"]!=p.cfg["namespace"]
                or not labels.items() <= pod["metadata"]["labels"].items()
                or not any(x["type"]=="Ready" and x["status"]=="True" for x in pod["status"].get("conditions",[]))
                or any(actual[k]!=c[k] for k in ("name","command","args","image","resources"))
                or actual.get("env")!=c.get("env")
                or [v["configMap"]["name"] for v in spec["volumes"] if v["name"]=="source"]!=[name]
                or [m for m in actual["volumeMounts"] if m["name"]=="source"]!=[m for m in c["volumeMounts"] if m["name"]=="source"]):
            return False
    return True
