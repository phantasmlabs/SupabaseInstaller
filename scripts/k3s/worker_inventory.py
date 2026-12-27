"""Strict, read-only projection of the bound user Functions Deployment."""
from installer_host import decode, need
import project_worker
import standard_config
import v3_worker_limits as limits


SETTINGS = "sbi.local/dispatcher-settings"
FIELDS = ("memoryLimitMb","workerTimeoutMs")
SERVICES = ("auth.emailRate","auth.rateLimits.tokenRefresh","storage.fileLimit","realtime.maxConcurrentUsers")
VARIABLES = ("setVariable","removeVariable","rollbackVariable")
EDGE = ("delete","restore","enableDispatcher","restoreDispatcher","logs",*VARIABLES)
WRITES = ("deploy","rollback","undoFirstDeploy","settingsRollback",*FIELDS,*SERVICES,"serviceRollback","realtimeRecover",*EDGE)


def grants(access,allow=None,budget=None):
    if access=="grant":
        need(type(allow) is list and allow and all(a in WRITES for a in allow) and
             allow==sorted(set(allow)),"unknown, duplicate or empty Worker grant")
        fields = set(allow).intersection(FIELDS)
        need(fields or "settingsRollback" not in allow,"configuration rollback needs a field")
        need(set(allow).intersection(SERVICES) or "serviceRollback" not in allow,"service rollback needs a field")
        need("realtimeRecover" not in allow or "realtime.maxConcurrentUsers" in allow,
             "automatic recovery requires the Realtime field grant")
        need("undoFirstDeploy" not in allow or "rollback" in allow,"withdrawal needs rollback permission")
        if fields:
            check_budget(budget)
        else:
            need(budget is None,"unexpected configuration budget")
        return ["functions.list","functions.versions"]+allow
    need(allow is None and budget is None,"unexpected write grant")
    need(access in ("install", "names", "versions", "revoke"), "unsupported Worker access")
    return {"names": ["functions.list"], "versions": ["functions.list", "functions.versions"]}.get(access, [])


def check_budget(budget):
    need(type(budget) is dict and set(budget)=={"parallelism","totalMs","idleMs"} and
         all(type(n) is int for n in budget.values()) and 1<=budget["parallelism"]<=100 and
         0<budget["totalMs"]<=410000 and 0<budget["idleMs"]<=160000,"invalid approved gateway budget")


def dispatcher(dep):
    # The server-only settings reader in older schema-68 kits cannot validate
    # generic Worker budgets. Keep this independent from its write mechanism.
    annotations = dep["metadata"]["annotations"]
    need(limits.MARK not in annotations,"conflicting generic Worker settings")
    settings = decode(annotations.get(SETTINGS,'{"values":{},"previous":{}}'))
    values = settings["values"]
    previous = settings["previous"]
    need(set(settings)==({"values","previous","budget"} if values else {"values","previous"})
         and type(previous) is dict and set(previous)<=set(FIELDS) and all(values.values()),
         "invalid Worker settings")
    limits.limits(previous)
    limits.limits(values)
    if values:
        check_budget(settings["budget"])
    return settings


def arguments(container,settings):
    return limits.arguments(container,dict(workerBudget=settings.get("budget"),gateway="envoy"),settings["values"])


def inventory(call, target, versions, *, capture=None):
    identity = target["identity"]
    app, ns = identity["name"], identity["namespace"]
    reader = standard_config.Reader(call, dict(application=app, namespace=ns,
        project="ha.k3s-"+identity["operation"]))
    deployment_ref = "deployment/"+app+"-functions"
    dep = reader.get(deployment_ref)
    m, s, status = dep["metadata"], dep["spec"], dep["status"]
    annotations = m["annotations"]
    need(m["uid"] == target["functionsUID"] and m["namespace"] == ns and
         m["name"] == app+"-functions" and not m.get("deletionTimestamp") and
         annotations["supabase-manager.io/elastic-install"] == identity["operation"] and
         status["observedGeneration"] == m["generation"] and s["replicas"] > 0 and
         all(status[k] == s["replicas"] for k in ("replicas","readyReplicas","availableReplicas","updatedReplicas")),
         "foreign or unconverged Functions deployment")
    template = s["template"]
    labels = template["metadata"]["labels"]
    need(s["selector"]["matchLabels"].items() <= labels.items() and
         all(labels["app.kubernetes.io/"+k] == v for k,v in
             (("instance", app), ("component", "functions"), ("managed-by", "supabase-manager"))),
         "foreign Functions selector")
    c, = template["spec"]["containers"]
    env = {e["name"]:e for e in c["env"]}
    settings = dispatcher(dep)
    need(c["name"]=="functions" and c["command"]==["/usr/local/bin/edge-runtime"] and
         c["args"]==arguments(c,settings) and len(env)==len(c["env"]) and not c.get("envFrom") and
         env.get("HA_VERIFY_JWT",{"value":"true"}).get("value")=="true" and
         env["HA_EDGE_JWT_SECRET"]["valueFrom"]["secretKeyRef"]==
         {"name":app+"-api","key":"PGRST_JWT_SECRET"},
         "unverified Functions dispatcher or authentication")
    source, = [v["configMap"]["name"] for v in template["spec"]["volumes"] if v["name"]=="source"]
    maps = {}
    def load(name):
        if name not in maps:
            cm = reader.config(name)
            limits.owned(reader,cm)
            need(cm["metadata"]["uid"] and cm["metadata"]["creationTimestamp"] and
                 not cm["metadata"].get("ownerReferences"),"missing or foreign source identity")
            maps[name] = cm, project_worker.sources(cm)
        return maps[name]

    current, files = load(source)
    data = current["data"]
    base = limits.checked(data,settings["values"])
    originals = limits.variants(sorted(files))
    managed = base not in originals
    archive,variables,refs = limits.archive(dep,app)
    need(not variables or managed,"variable injection without reviewed dispatcher")
    for key,group in archive["deleted"].items():
        need(key not in files and all("index.ts" in load(v)[1][key] for v in group),"invalid deletion archive")
    variables_pin = {}
    for ref,key in refs.items():
        obj = reader.get("secret/"+ref)
        meta = obj["metadata"]
        need(meta["uid"] and meta["name"]==ref and meta["namespace"]==ns and not meta.get("deletionTimestamp")
             and meta["annotations"]["supabase-manager.io/elastic-install"]==identity["operation"]
             and meta["annotations"]["sbi.local/variable"]==key and not meta.get("ownerReferences") and
             obj.get("immutable") is True and obj["type"]=="Opaque" and set(obj["data"])=={"value"},
             "unregistered variable source")
        variables_pin[ref] = project_worker.digest(dict(uid=meta["uid"],data=obj["data"]))
    mounts = [v for v in c["volumeMounts"] if v["name"]=="source"]
    need(len(mounts)==len(data) and all(v.get("readOnly") is True for v in mounts) and
         {v["subPath"]:v["mountPath"] for v in mounts} ==
         {k:"/home/deno/functions/"+k.replace(".","/",1) for k in data},
         "Functions mount mismatch")
    previous = {}
    if limits.HISTORY in annotations:
        history = decode(annotations[limits.HISTORY])
        need(set(history)=={"current","previous"} and history["current"]==source and
             isinstance(history["previous"],dict) and history["previous"].keys() <= files.keys(),
             "stale function history")
        previous = history["previous"]
    def version(ref,name):
        cm, modules = load(ref)
        need("index.ts" in modules[name], "rollback source missing")
        return dict(sha256=project_worker.digest(modules[name]),deployedAt=cm["metadata"]["creationTimestamp"])

    rows = []
    for name in sorted(files):
        row = dict(name=name)
        if versions:
            row["current"] = version(source,name)
        if name in previous:
            old = version(previous[name],name)
            if versions:
                row["previous"] = old
        rows.append(row)
    for cm,_ in maps.values():
        need(reader.config(cm["metadata"]["name"]) == cm, "function source changed")
    need(reader.get(deployment_ref) == dep, "function revision changed")
    if capture is not None:
        capture.update(dep=dep,source=source,maps=maps,previous=previous,settings=settings,
                       managed=managed,archive=archive,variables=variables,variables_pin=variables_pin)
    # Exclude status and resourceVersion from the persistent pin. They are
    # checked above for races within a read, but can change between reads.
    proof = dict(generation=m["generation"],annotations=annotations,template=template,
                 sources={name:[cm["metadata"]["uid"],cm["metadata"]["creationTimestamp"],
                                project_worker.digest(cm["data"])] for name,(cm,_) in maps.items()})
    if variables_pin:
        proof["variables"] = variables_pin
    return rows, project_worker.digest(data), project_worker.digest(proof)


def reply(snapshot, request):
    """Only the unprivileged process parses a client request. No generic Worker dispatch."""
    need(request == dict(snapshot["binding"],action="inventory"),
         "unexpected project Worker command")
    return snapshot
