"""Strict, read-only projection of the bound user Functions Deployment."""
from installer_host import decode, need
import project_worker
import standard_config
import v3_worker_limits as limits


def grants(access):
    need(access in ("install", "names", "versions", "revoke"), "unsupported Worker access")
    return {"names": ["functions.list"], "versions": ["functions.list", "functions.versions"]}.get(access, [])


def inventory(call, target, versions):
    identity = target["identity"]
    app, ns = identity["name"], identity["namespace"]
    reader = standard_config.Reader(call, dict(application=app, namespace=ns,
        project="ha.k3s-"+identity["operation"]))
    ref = "deployment/"+app+"-functions"
    dep = reader.get(ref)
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
    need(c["name"]=="functions" and c["command"]==["/usr/local/bin/edge-runtime"] and
         c["args"]==limits.BASE and len(env)==len(c["env"]) and not c.get("envFrom") and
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
            need(cm["metadata"]["uid"] and cm["metadata"]["creationTimestamp"],"missing source identity")
            maps[name] = cm, project_worker.sources(cm)
        return maps[name]

    current, files = load(source)
    data = current["data"]
    values = decode(annotations.get(limits.MARK,"{}"))
    limits.checked(data,values)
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
    need(reader.get(ref) == dep, "function revision changed")
    # Exclude status and resourceVersion from the persistent pin. They are
    # checked above for races within a read, but can change between reads.
    proof = dict(generation=m["generation"],annotations=annotations,template=template,
                 sources={name:[cm["metadata"]["uid"],cm["metadata"]["creationTimestamp"],
                                project_worker.digest(cm["data"])] for name,(cm,_) in maps.items()})
    return rows, project_worker.digest(data), project_worker.digest(proof)


def reply(snapshot, request):
    """Only the unprivileged process parses a client request. No generic Worker dispatch."""
    need(request == dict(snapshot["binding"],action="inventory"),
         "unexpected project Worker command")
    return snapshot
