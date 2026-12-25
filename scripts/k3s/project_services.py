"""Verified, reversible V3 service builds. Never rewind PGDATA or application writes."""
import copy
import hashlib
import json
import secrets
import time

import core_pg
import elastic_pg
import project_lifecycle as life
import starter_evolve
import topology
import v3_apps
import v3_backup
import v3_evolve
import v3_expand
import v3_recovery
from ssh_deploy import require
from standard_images import SERVICE_PAIRS as PAIRS

BOOT = (v3_apps.REALTIME_BOOT, v3_apps.REALTIME_BOOT.replace("realtime-2.102.3/", "realtime-2.120.3/"))


def digest(value):
    return hashlib.sha256(json.dumps(value, sort_keys=True).encode()).hexdigest()


def role(key):
    return "postgres" if key == "standby" else key


def pod(obj):
    return obj["spec"]["template"]["spec"]


def image(obj):
    return pod(obj)["containers"][0]["image"]


def edits(obj, key, target):
    kind = role(key)
    options = PAIRS[kind]
    app = pod(obj)["containers"][0]
    require(app["name"] == kind and app["imagePullPolicy"] == "Never"
            and image(obj) in options and target in options)
    prefix = "/spec/template/spec/"
    changes = {"containers/0/image":target}
    if key == "realtime":
        require(app["command"] == ["sh","-ec",BOOT[options.index(image(obj))]]
                and any(v.get("name") == "DB_SSL" and v.get("value") == "true" for v in app["env"]))
        changes["containers/0/command/2"] = BOOT[options.index(target)]
    if kind == "postgres":
        require(obj["spec"]["strategy"]["type"] == "Recreate" and obj["spec"]["replicas"] == 1)
        if key == "standby":
            init, = pod(obj)["initContainers"]
            require(init["name"] == "prepare" and init["image"] == image(obj) and init["imagePullPolicy"] == "Never")
            changes["initContainers/0/image"] = target
    return [dict(op="replace",path=prefix+k,value=v) for k,v in changes.items()]


def signature(obj):
    m = obj["metadata"]
    return digest([m["name"],m["uid"],m["namespace"],m.get("labels"),obj["spec"],
                   {k:v for k,v in m["annotations"].items() if k != "deployment.kubernetes.io/revision"}])


def verify_db(call, r):
    state = r["database"]["failover"]
    writer = state["primary"]
    system = r["database"]["replication"]["identity"]["system"]
    v3_recovery.check(call,r)
    keys = v3_evolve._get(call,r,"secret/"+writer+"-keys")
    api = v3_evolve._get(call,r,"secret/"+r["name"]+"-api")
    require(api["immutable"] and api["data"]["PGRST_JWT_SECRET"] == keys["data"]["PGRST_JWT_SECRET"])
    def sql(q):
        return core_pg.sql(call,writer,"supabase_admin",q)
    require(sql(v3_recovery.identity_sql(r,keys,system)) == "t")
    require(sql("SELECT current_setting('server_version_num') WHERE NOT pg_is_in_recovery() "
                "AND current_setting('fsync')='on' AND current_setting('full_page_writes')='on' "
                "AND current_setting('synchronous_commit') IN ('on','remote_apply') "
                "AND NOT EXISTS(SELECT FROM pg_prepared_xacts)") == "170006")
    require(sql("SHOW synchronous_standby_names") == core_pg.SYNC)
    v3_expand._barrier(call,r,True)


def inspect(args,call,identity,root):
    require(root["installed"] and root["operation"] == args.operation == identity[2]
            and root["name"] == args.project and root["namespace"] == args.namespace
            and root["identity"]["cluster"] == args.cluster
            and root["identity"]["namespaceUID"] == args.namespace_uid == identity[0]
            and not root.get("migration") and root["evolution"]["phase"] == "complete")
    r = root["evolution"]["ha"]
    layout = r["identity"]
    require(v3_recovery.bind(r) == v3_recovery.bind(root) and r["installed"] and not r.get("migration")
            and layout.get("starterRole") in ("mixed","standby") and layout["witness"] is None
            and not layout.get("readers") and layout["db"] == root["identity"]["db"])
    starter_evolve.guard(call,layout,args.operation,allow_pair=True)
    db = r["database"]
    s = db["failover"]
    ref, = s["receiverNames"]
    writer = args.project+"-pg"
    require(s["primary"] == writer and s["phase"] == "watch" and s["generation"] == 0
            and not s.get("armed") and not s.get("failures") and db["replication"]["synchronous"]
            and s["uid"] == identity[1] and s["anchor"] == layout["db"]
            and s["followers"] == layout["replicas"] and r["expansion"]["refs"] == [ref]
            and s["path"] == str(elastic_pg.ROOT/args.operation))
    require(v3_evolve.source_binding(call,r) == root["singleBinding"])
    service = v3_evolve._get(call,r,"service/"+writer)
    require(service["metadata"]["uid"] == s["serviceUID"] and service["spec"]["selector"] ==
            s["selector"] == {"sbi-v3-database":args.operation})
    stream = v3_evolve._get(call,r,"secret/"+writer+"-stream")
    require(stream["metadata"]["uid"] == db["replication"]["uid"] and stream["immutable"])
    apps, status = life.inventory(args,call)
    require(status == "running")
    objects = dict(standby=v3_expand._candidate(call,r,ref,s["followers"][0]),
                   postgres=v3_evolve._get(call,r,"deployment/"+writer), **apps)
    primary = objects["postgres"]
    require(primary["metadata"]["uid"] == s["uid"] and pod(primary)["nodeName"] == s["anchor"]["name"]
            and pod(primary)["volumes"][0]["hostPath"]["path"] == s["path"]
            and objects["standby"]["metadata"]["uid"] == r["expansion"]["uids"][ref])
    names = {obj["metadata"]["name"] for obj in objects.values()}
    require(not any(h["spec"]["scaleTargetRef"]["name"] in names for h in topology._items(call,"hpa")))
    for obj in objects.values():
        require(life._healthy(obj) and not obj["spec"].get("paused") and not obj["metadata"].get("ownerReferences")
                and topology.AUTOSCALE not in obj["metadata"]["annotations"])
    verify_db(call,r)
    return r,objects


def available(call,objects,targets):
    nodes = {n["metadata"]["name"]:n for n in topology._items(call,"nodes")}
    for key,target in targets.items():
        obj = objects[key]
        seats = [nodes[pod(obj)["nodeName"]]] if pod(obj).get("nodeName") else list(nodes.values())
        for node in seats:
            tags = {n for entry in node["status"]["images"] for n in entry["names"]}
            require(all(tag in tags or "docker.io/"+tag in tags for tag in (image(obj),target)),
                    "Stage both releases on all eligible nodes first")


def fingerprint(r,objects):
    return digest([v3_recovery.bind(r),r["database"]["replication"]["identity"],
                   {k:signature(v) for k,v in objects.items()}])


def guard(args,call,identity,req,journal):
    op = req["operation"]
    deploy = req["action"] == "lifecycleDeploy"
    require(op in ("services","rollback") and req["action"] in ("lifecycleCheck","lifecycleDeploy")
            and set(req) == ({"action","operation","proof"} if deploy else {"action","operation"}))
    root = journal.read()
    r,objects = inspect(args,call,identity,root)
    previous = root.get("runtimeRelease")
    before = fingerprint(r,objects)
    current = {k:image(objects[k]) for k in ("standby",*PAIRS)}
    require(current["standby"] == current["postgres"])
    for k,v in current.items():
        edits(objects[k],k,v)
    if op == "rollback":
        require(previous and previous["phase"] == "complete" and previous["after"] == before
                and previous["operation"] == "services" and previous["to"] == current)
        desired = previous["from"]
        require(set(desired)==set(current) and desired["standby"]==desired["postgres"])
    else:
        require(not previous or previous["phase"] in ("complete","reverted"))
        desired = {k:PAIRS[role(k)][1] for k in current}
    order = list(current) if op == "services" else list(reversed(current))
    targets = {k:desired[k] for k in order if current[k] != desired[k]}
    generations = {k:obj["metadata"]["generation"] for k,obj in objects.items()}
    proof = digest([identity,op,before,generations,targets,previous])
    if deploy:
        require(targets and secrets.compare_digest(req["proof"],proof))
    available(call,objects,targets)
    planned = {}
    for k,v in targets.items():
        obj = objects[k]
        ops = edits(obj,k,v)
        expected = copy.deepcopy(obj)
        for edit in ops:
            part = expected
            *path,field = edit["path"].strip("/").split("/")
            for name in path:
                part = part[int(name) if isinstance(part,list) else name]
            part[int(field) if isinstance(part,list) else field] = edit["value"]
        require(signature(life._patch(call,obj,ops,dry=True)) == signature(expected))
        planned[k] = expected
    result = dict(operation=op,updates=targets,count=len(targets))
    if not deploy:
        return dict(result,proof=proof)
    # The snapshot shares the writer volume. Reserve space for WAL and ongoing writes.
    call("exec","deployment/"+r["name"]+"-pg","-c","postgres","--","sh","-ec",
         'cd /store; set -- $(du -sk data); size=$1; set -- $(df -Pk . | tail -1); '
         'test "$size" -gt 0 && test "$4" -gt "$((2 * size + 1048576))"')
    backup = v3_backup.backup(call,r,"runtime-"+secrets.token_hex(8))
    root.setdefault("runtimeBackups", []).append(backup)
    journal.write(root)

    def confirm(expected):
        live = inspect(args,call,identity,root)[1]
        require(fingerprint(r,live) == fingerprint(r,expected))
        return fingerprint(r,live)

    confirm(objects)
    available(call,objects,targets)
    record = dict(phase="applying",operation=op,backup=backup,before=before,**{"from":current},to=desired)
    root["runtimeRelease"] = record
    journal.write(root)
    applied = []
    try:
        for k,v in targets.items():
            obj = objects[k]
            live = life._current(call,obj)
            after = life._patch(call,live,edits(obj,k,v))
            require(signature(after) == signature(planned[k]))
            applied.append((k,after))
            rollout(call,r,k,obj)
        stable_tenant(call,r)
        after = confirm(dict(objects,**planned))
    except Exception:
        try:
            undo(call,r,objects,applied,root)
            stable_tenant(call,r)
            confirm(objects)
        except Exception:
            record["phase"] = "blocked"
            journal.write(root)
            raise
        if previous:
            root["runtimeRelease"] = previous
        else:
            del root["runtimeRelease"]
        journal.write(root)
        raise
    record.update(phase="complete" if op=="services" else "reverted",after=after)
    journal.write(root)
    return result


def undo(call,r,objects,applied,root):
    # An unacknowledged PATCH or an external edit must stop compensation.
    verify_db(call,r)
    starter_evolve.guard(call,r["identity"],r["operation"],allow_pair=True)
    require(v3_evolve.source_binding(call,r) == root["singleBinding"])
    expected = dict(objects,**dict(applied))
    def pinned(obj):
        live = v3_evolve._get(call,r,"deployment/"+obj["metadata"]["name"])
        require(signature(live) == signature(obj) and
                live["metadata"]["generation"] == obj["metadata"]["generation"])
        return live
    for obj in expected.values():
        pinned(obj)
    for key,after in reversed(applied):
        obj = objects[key]
        live = pinned(after)
        restored = life._patch(call,live,edits(live,key,image(obj)))
        require(signature(restored) == signature(obj))
        rollout(call,r,key,obj)


def stable_tenant(call,r):
    # A new Realtime VM can briefly answer before its CDC connection settles.
    # Require a sustained healthy interval with the same running container.
    name = r["name"]
    def sample():
        v3_apps.wait_tenant(call,name)
        app = v3_evolve._get(call,r,"deployment/"+name+"-realtime")
        require(life._healthy(app))
        labels = app["spec"]["selector"]["matchLabels"]
        selector = ",".join(k+"="+v for k,v in sorted(labels.items()))
        pods = topology._items(call,"pods","-l",selector)
        require(len(pods) == app["spec"]["replicas"] and all(topology._ready(p) for p in pods))
        return sorted((p["metadata"]["uid"],c["containerID"],c["restartCount"])
                      for p in pods for c in p["status"]["containerStatuses"])
    initial = sample()
    for _ in range(3):
        time.sleep(5)
        require(sample() == initial, "Realtime restarted during verification")


def rollout(call,r,k,obj):
    call("rollout","status","deployment/"+obj["metadata"]["name"],"--timeout=120s")
    if role(k) == "postgres":
        verify_db(call,r)
