"""Verified, reversible V3 service builds. Never rewind PGDATA or application writes."""
import copy
import hashlib
import json
import secrets
import runtime_catalog
import time

import core_pg
import project_lifecycle as life
import project_scaling as scaling
import starter_evolve
import topology
import v3_apps
import v3_backup
import v3_evolve
import runtime_topology as runtime
import v3_recovery
from ssh_deploy import require
from standard_images import SERVICE_PAIRS as PAIRS

BOOT = (v3_apps.REALTIME_BOOT, v3_apps.REALTIME_BOOT.replace("realtime-2.102.3/", "realtime-2.120.3/"))


class ReleaseFailure(ValueError):
    def __init__(self, compensation):
        super().__init__("Release failed: "+compensation)
        self.compensation=compensation


def digest(value):
    return hashlib.sha256(json.dumps(value, sort_keys=True).encode()).hexdigest()


def reader(key):
    return key in ("reader1","reader2","reader3","reader4","reader5")


def role(key):
    return "postgres" if key in ("standby", "standby2") or reader(key) else key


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
        require(obj["spec"]["strategy"]["type"] == "Recreate"
                and (obj["spec"]["replicas"] == 1 or reader(key) and obj["spec"]["replicas"] == 0))
        if key != "postgres" or pod(obj).get("initContainers"):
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
    v3_recovery.verify_bound_writer(call,r)
    def sql(q):
        return core_pg.sql(call,writer,"supabase_admin",q)
    require(sql("SELECT current_setting('server_version_num') WHERE NOT pg_is_in_recovery() "
                "AND current_setting('fsync')='on' AND current_setting('full_page_writes')='on' "
                "AND current_setting('synchronous_commit') IN ('on','remote_apply') "
                "AND NOT EXISTS(SELECT FROM pg_prepared_xacts)") == "170006")
    if r["identity"].get("single"):
        live = v3_recovery.source(call,r)["database"]["failover"]
        require(live == state and not sql("SHOW synchronous_standby_names")
                and sql("SELECT NOT EXISTS (SELECT FROM pg_stat_replication)") == "t",
                "Single writer changed or unexpected replication")
        return
    require(sql("SHOW synchronous_standby_names") == core_pg.SYNC)
    runtime.barrier(call,r)


def voters(call,r):
    layout = r["identity"]
    if layout.get("single"):
        return
    if layout.get("starterRole"):
        pair = layout["witness"] is None
        starter_evolve.guard(call,layout,r["operation"],allow_pair=pair)
        if not pair:
            starter_evolve.live_witness(call,layout)
    else:
        require(not layout.get("witness") and len(layout["replicas"]) == 2)
        require(call("get","--raw=/readyz/etcd").strip()==b"ok")
    v3_recovery.registered_receivers(r)


def inspect(args,call,identity,root,*,readers=None):
    require(root["installed"] and root["operation"] == args.operation == identity[2]
            and root["name"] == args.project and root["namespace"] == args.namespace
            and root["identity"]["cluster"] == args.cluster
            and root["identity"]["namespaceUID"] == args.namespace_uid == identity[0]
            and not root.get("migration") and not root.get("runtimeScaling"))
    evolution = root.get("evolution",{})
    base = args.project+"-pg"
    standbys = {}
    if evolution.get("phase") in (None,"cancelled") and root["identity"].get("single"):
        require(root["identity"]["single"] is True and not root.get("database")
                and not any(root["identity"].get(k) for k in ("readers","replicas","witness","starterRole")),
                "Expected bound V3 single writer")
        r = v3_recovery.source(call,root)
    else:
        require(evolution.get("phase") in (None,"complete"))
        r = runtime.active(root)
        layout = r["identity"]
        require(v3_recovery.bind(r) == v3_recovery.bind(root) and r["installed"] and not r.get("migration")
                and not layout.get("single") and layout["db"] == root["identity"]["db"])
        voters(call,r)
        standbys=runtime.targets(call,r,identity[1])
    s = r["database"]["failover"]
    writer = s["primary"]
    require(v3_evolve.source_binding(call,r) == root["singleBinding"]
            and root["singleBinding"]["deployment/"+base]==identity[1],"service or credential replaced")
    service = v3_evolve._get(call,r,"service/"+base)
    selector = {"sbi-v3-database":args.operation} if r["identity"].get("single") else s["selector"]
    require(service["metadata"]["uid"] == s["serviceUID"] and service["spec"]["selector"] == selector)
    if r["identity"].get("readers"):
        require(readers,"reader journal required")
        standbys.update(readers.objects())
    apps, status = life.inventory(args,call)
    require(status == "running")
    objects = dict(standbys,postgres=v3_evolve._get(call,r,"deployment/"+writer), **apps)
    primary = objects["postgres"]
    require(primary["metadata"]["uid"] == s["uid"] and pod(primary)["nodeName"] == s["anchor"]["name"]
            and pod(primary)["volumes"][0]["hostPath"]["path"] == s["path"])
    require(selector.items() <= primary["spec"]["selector"]["matchLabels"].items())
    for key,obj in objects.items():
        stopped = reader(key) and obj["spec"]["replicas"]==0
        require((stopped or life._healthy(obj)) and not obj["spec"].get("paused") and not obj["metadata"].get("ownerReferences")
                and topology.AUTOSCALE not in obj["metadata"]["annotations"])
    verify_db(call,r)
    import realtime_pair
    realtime_pair.maintenance(call,r,apps["realtime"])
    if r.get("realtimePair"):
        import realtime_events
        require(realtime_events.present(call,r),"Realtime event binding missing")
        pins=realtime_pair.pods(call,r,apps["realtime"])
        realtime_pair.check_wal(realtime_pair.slot_sample(call,r,pins,False))
    return r,objects


def available(call,objects,targets):
    groups = []
    for key,obj in objects.items():
        spec = pod(obj)
        tags = {c["image"] for kind in ("containers","initContainers") for c in spec.get(kind,[])}
        if key in targets:
            tags.add(targets[key])
        groups.append((spec.get("nodeName"),tags))
    return runtime_catalog.evidence(topology._items(call,"nodes"),groups)


def running(call,objects,proof):
    pods = topology._items(call,"pods")
    return {key:runtime_catalog.running(proof,obj,pods) for key,obj in objects.items()}


def fingerprint(r,objects):
    return digest([v3_recovery.bind(r),r["database"]["replication"]["identity"],
                   {k:signature(v) for k,v in objects.items()}])


def controllers(call, objects):
    names = {obj["metadata"]["name"]:k for k,obj in objects.items()}
    result = {}
    for h in topology._items(call,"horizontalpodautoscalers.autoscaling"):
        m, spec = h["metadata"], h["spec"]
        name = spec["scaleTargetRef"]["name"]
        if name not in names and m["name"] not in names:
            continue
        key = names.get(name)
        require(key in scaling.ROLES and key not in result and m["name"] == name,
                "Unexpected autoscaler target or competing controller")
        app = objects[key]["metadata"]
        ann = m["annotations"]
        require(m["uid"] and m["resourceVersion"] and m["namespace"] == app["namespace"]
                and not m.get("deletionTimestamp") and not m.get("ownerReferences")
                and ann[scaling.cluster_join.OWNER] == app["annotations"][scaling.cluster_join.OWNER]
                and ann[scaling.TARGET] == app["uid"] and scaling.capacity.PRESSURE not in ann
                and spec["scaleTargetRef"] == dict(apiVersion="apps/v1",kind="Deployment",name=name)
                and 1 <= spec["minReplicas"] <= objects[key]["spec"]["replicas"] <= spec["maxReplicas"] <= 8,
                "Unbound or unstable autoscaler")
        scaling.capacity.metric_policy(key,spec["metrics"])
        result[key] = h
    require(not result or set(result)==set(scaling.ROLES),"Incomplete project autoscaler pair")
    return result


def hpa_proof(items):
    return {k:scaling._policy_snapshot(v) for k,v in items.items()}


def set_behavior(call, before, behavior, *, dry=False, metrics=None):
    live = scaling._refresh(call,before) if dry else before
    meta = live["metadata"]
    ops = [dict(op="test",path="/metadata/"+k,value=v) for k,v in life._pins(meta).items()]
    ops += [dict(op="test",path="/spec",value=live["spec"]),
            dict(op="replace",path="/spec/behavior",value=behavior)]
    if metrics is not None:
        ops.append(dict(op="replace",path="/spec/metrics",value=metrics))
    reply = json.loads(call("patch","horizontalpodautoscaler/"+meta["name"],"--type=json",
                            "--patch-file=/dev/stdin","-o","json",*(["--dry-run=server"] if dry else []),
                            body=json.dumps(ops).encode()))
    expected = scaling._policy_snapshot(live)
    expected["spec"] = dict(live["spec"],behavior=behavior)
    if metrics is not None:
        expected["spec"]["metrics"]=metrics
    # HPA generation is optional. Only a server increment is legitimate.
    if "generation" in meta and reply["metadata"].get("generation")==meta["generation"]+1:
        expected["metadata"]["generation"] += 1
    require(reply["metadata"]["resourceVersion"] and scaling._policy_snapshot(reply)==expected,
            "Unexpected autoscaler patch result")
    return reply


def paused(h):
    behavior = h["spec"]["behavior"]
    require(set(behavior)=={"scaleUp","scaleDown"} and
            all(rule.get("selectPolicy") in ("Max","Min") for rule in behavior.values()),
            "Already suspended or unmanaged scaling policy")
    return {k:dict(rule,selectPolicy="Disabled") for k,rule in behavior.items()}


def change_scaling(call,objects,original,active,record,freeze,recheck,save):
    if not active:
        return
    try:
        for key,h in original.items():
            life._current(call,objects[key])
            # Start each transition with a new inventory. During a rollout
            # status may change repeatedly and return to its starting value.
            # Compare the full non-status snapshot, then atomically test
            # the UID, resourceVersion and spec of this exact read.
            latest = recheck()
            behavior = paused(h) if freeze else h["spec"]["behavior"]
            active[key] = set_behavior(call,latest[key],behavior)
            record["autoscalers"][key]["paused"] = freeze
            save()
        recheck()
    except Exception:
        record["phase"] = "blocked"
        record["blockedAt"] = "pause" if freeze else "resume"
        save()
        raise ReleaseFailure("blocked")


def scaling_receipt(original):
    return {k:dict(uid=h["metadata"]["uid"],behavior=h["spec"]["behavior"],
                   specHash=digest(h["spec"])) for k,h in original.items()}


def update_apps(args,call,identity,req,journal,*,lease=None):
    """REST and Edge share the same release interlock with or without an HPA."""
    root=journal.read()
    r=runtime.active(root)
    if not lease:
        require(root["identity"].get("single") and not r.get("database") and "pairedController" not in root)
        scaling.stable_writer(args,call,root)
    if r.get("realtimePair"):
        import realtime_pair
        realtime_pair.verify_active(call,r)
    objects,state=life.inventory(args,call)
    require(state=="running" and all(life._healthy(o) and topology.AUTOSCALE not in o["metadata"]["annotations"]
                                     for o in objects.values()))
    original=controllers(call,objects)
    active=dict(original)
    for h in original.values():
        set_behavior(call,h,paused(h),dry=True)
    updates=life._updates(call,objects)
    proof=digest([identity,"update",updates,hpa_proof(original),{k:life._revision(v) for k,v in objects.items()},
                  lease.pin if lease else None])
    deploy=req["action"]=="lifecycleDeploy"
    require(req["operation"]=="update" and req["action"] in ("lifecycleCheck","lifecycleDeploy")
            and set(req)==({"action","operation","proof"} if deploy else {"action","operation"}))
    if deploy:
        require(updates and secrets.compare_digest(req["proof"],proof))
    changes=[]
    expected=dict(objects)
    for role,target in updates.items():
        obj=objects[role]
        ops=life._changes(obj,"update",target,proof)
        desired=copy.deepcopy(obj)
        pod(desired)["containers"][0]["image"]=target
        require(signature(life._patch(call,life._current(call,obj),ops,dry=True))==signature(desired))
        changes.append((obj,ops))
        expected[role]=desired
    result=dict(operation="update",count=len(changes),updates=updates,previous={k:image(objects[k]) for k in updates})
    if not deploy:
        return dict(result,proof=proof)

    def recheck():
        if lease:
            lease.check()
        latest=controllers(call,objects)
        require(hpa_proof(latest)==hpa_proof(active),"Autoscaler changed during update")
        return latest

    def verified(wanted):
        live,status=life.inventory(args,call)
        require(status=="running" and all(life._healthy(v) and signature(v)==signature(wanted[k])
                                         for k,v in live.items()),"Unexpected runtime revision")
        if lease:
            lease.check()
            v3_recovery.verify_bound_writer(call,v3_recovery.source(call,r))
        else:
            scaling.stable_writer(args,call,root)
        return live

    record=dict(phase="applying",autoscalers=scaling_receipt(original),updates=updates,previous=result["previous"])
    def save():
        journal.write(dict(root,runtimeScaling=record))
    recheck()
    if lease:
        lease.begin(root)
    save()
    change_scaling(call,objects,original,active,record,True,recheck,save)
    try:
        life._roll(call,changes,recheck=recheck)
        live=verified(expected)
    except Exception:
        try:
            live=verified(objects)
            change_scaling(call,live,original,active,record,False,recheck,save)
        except Exception:
            record["phase"]="blocked"
            save()
            raise ReleaseFailure("blocked")
        journal.write(root)
        raise ReleaseFailure("verified")
    change_scaling(call,live,original,active,record,False,recheck,save)
    journal.write(root)
    return result


def guard(args,call,identity,req,journal,*,lease=None):
    op = req["operation"]
    deploy = req["action"] == "lifecycleDeploy"
    require(op in ("services","rollback") and req["action"] in ("lifecycleCheck","lifecycleDeploy")
            and set(req) == ({"action","operation","proof"} if deploy else {"action","operation"}))
    root = journal.read()
    live=runtime.active(root)
    readers=None
    if live.get("identity",{}).get("readers"):
        readers=runtime.Readers(call,journal,live)
    if readers or live.get("database",{}).get("failover",{}).get("armed") or "pairedController" in root:
        require(lease,"controller and reader lease required")
    r,objects = inspect(args,call,identity,root,readers=readers)
    previous = root.get("runtimeRelease")
    before = fingerprint(r,objects)
    receivers = [k for k in objects if k in ("standby","standby2") or reader(k)]
    current = {k:image(objects[k]) for k in (*receivers,*PAIRS)}
    require(all(current[k] == current["postgres"] for k in receivers))
    for k,v in current.items():
        edits(objects[k],k,v)
    if op == "rollback":
        require(previous and previous["phase"] == "complete" and previous["after"] == before
                and previous["operation"] == "services" and previous["to"] == current)
        desired = previous["from"]
        require(set(desired)==set(current) and all(desired[k]==desired["postgres"] for k in receivers))
    else:
        require(not previous or previous["phase"] in ("complete","reverted"))
        desired = {k:PAIRS[role(k)][1] for k in current}
    order = list(current) if op == "services" else list(reversed(current))
    targets = {k:desired[k] for k in order if current[k] != desired[k]}
    generations = {k:obj["metadata"]["generation"] for k,obj in objects.items()}
    if deploy:
        require(targets and len(req["proof"])==64)
    original = controllers(call,objects)
    if op=="rollback" and "autoscalerProof" in previous:
        require(previous["autoscalerProof"]==digest(hpa_proof(original)),"Autoscaler policy changed since release")
    active = dict(original)
    for h in original.values():
        set_behavior(call,h,paused(h),dry=True)
    evidence = available(call,objects,targets)
    if op=="rollback" and "catalog" in previous:
        require(previous["catalog"]==evidence["catalog"],"Release catalog changed; review rollback")
    instances = running(call,objects,evidence)
    proof = digest([identity,op,before,generations,targets,previous,evidence,instances,hpa_proof(original),r["identity"],
                    lease.pin if lease else None,readers.pin if readers else None])
    if deploy:
        require(targets and secrets.compare_digest(req["proof"],proof))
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
    result = dict(operation=op,updates=targets,count=len(targets),previous={k:current[k] for k in targets})
    if not deploy:
        return dict(result,proof=proof)
    # The snapshot shares the writer volume. Reserve space for WAL and ongoing writes.
    writer=r["database"]["failover"]["primary"]
    call("exec","deployment/"+writer,"-c","postgres","--","sh","-ec",
         'cd /store; set -- $(du -sk data); size=$1; set -- $(df -Pk . | tail -1); '
         'test "$size" -gt 0 && test "$4" -gt "$((2 * size + 1048576))"')
    if lease:
        lease.begin(root)
    backup = v3_backup.backup(call,r,"runtime-"+secrets.token_hex(8))
    root.setdefault("runtimeBackups", []).append(backup)
    journal.write(root)

    def confirm(expected):
        live = inspect(args,call,identity,root,readers=readers)[1]
        require(fingerprint(r,live) == fingerprint(r,expected))
        return fingerprint(r,live)

    confirm(objects)
    def recheck():
        if lease:
            lease.check()
        require(available(call,objects,targets)==evidence,"Release scope changed")
        if r["identity"].get("witness"):
            voters(call,r)
        latest = controllers(call,objects)
        require(hpa_proof(latest)==hpa_proof(active),"Autoscaler changed during release")
        return latest
    recheck()
    require(running(call,objects,evidence)==instances,"Runtime restarted after preview")
    record = dict(catalog=evidence["catalog"],steps=[],phase="applying",operation=op,backup=backup,before=before,**{"from":current},to=desired)
    if original:
        record["autoscalers"] = scaling_receipt(original)
    root["runtimeRelease"] = record
    journal.write(root)
    def transition(freeze):
        change_scaling(call,objects,original,active,record,freeze,recheck,lambda:journal.write(root))

    transition(True)
    applied = []
    live_objects=dict(objects)
    try:
        if active:
            confirm(objects)
        if readers:
            readers.drain()
        for k,v in targets.items():
            recheck()
            require(running(call,live_objects,evidence)==instances,"runtime changed during rollout")
            obj = objects[k]
            live = life._current(call,obj)
            after = life._patch(call,live,edits(obj,k,v))
            require(signature(after) == signature(planned[k]))
            applied.append((k,after))
            if lease and role(k)=="postgres" and not reader(k):
                lease.restarted.add(obj["metadata"]["name"])
            rollout(call,r,k,obj)
            try:
                live_objects[k]=after
                instances.update(running(call,{k:after},evidence))
            except Exception:
                record["phase"] = "blocked"
                journal.write(root)
                raise
            record["steps"].append(dict(key=k,signature=signature(after),generation=after["metadata"]["generation"]))
            journal.write(root)
        stable_tenant(call,r)
        recheck()
        try:
            require(running(call,dict(objects,**planned),evidence)==instances,"unplanned restart")
        except Exception:
            record["phase"] = "blocked"
            journal.write(root)
            raise
        after = confirm(dict(objects,**planned))
        if readers:
            readers.resume()
    except Exception:
        if record["phase"]=="blocked":
            raise ReleaseFailure("blocked")
        try:
            recheck()
            undo(call,r,objects,applied,root,recheck)
            running(call,objects,evidence)
            stable_tenant(call,r)
            confirm(objects)
            if readers:
                readers.resume()
        except Exception:
            record["phase"] = "blocked"
            record["blockedAt"] = "compensation"
            journal.write(root)
            raise ReleaseFailure("blocked")
        transition(False)
        if previous:
            root["runtimeRelease"] = previous
        else:
            del root["runtimeRelease"]
        journal.write(root)
        raise ReleaseFailure("verified")
    transition(False)
    record["autoscalerProof"] = digest(hpa_proof(active))
    if not r["identity"].get("single"):
        runtime.active(root)["runtimePostgres"]=desired["postgres"]
    record.update(phase="complete" if op=="services" else "reverted",after=after)
    journal.write(root)
    return result


def undo(call,r,objects,applied,root,recheck=None):
    # An unacknowledged PATCH or an external edit must stop compensation.
    verify_db(call,r)
    voters(call,r)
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
        if recheck:
            recheck()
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
    if role(k) == "postgres" and not reader(k):
        verify_db(call,r)
