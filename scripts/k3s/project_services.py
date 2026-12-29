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


def workload_edits(obj,key,wanted):
    ops=edits(obj,key,image(wanted)) if image(obj)!=image(wanted) else []
    before,after=obj["spec"]["replicas"],wanted["spec"]["replicas"]
    if before!=after:
        require(key=="realtime" and {before,after}=={0,1},"invalid release scale transition")
        ops.append(dict(op="replace",path="/spec/replicas",value=after))
    require(ops,"missing release operation")
    return ops


def sequence(objects,planned):
    """Keep the writer change inside an acknowledged Realtime outage in either direction."""
    for key,wanted in planned.items():
        if key=="realtime" and "postgres" in planned:
            continue
        if key=="postgres":
            original=objects["realtime"]
            require(original["spec"]["replicas"]==1,"expected a single Realtime VM")
            yield "realtime",dict(original,spec=dict(original["spec"],replicas=0))
        yield key,wanted
        if key=="postgres":
            yield "realtime",planned.get("realtime",original)


def before_patch(call,r,key,live,wanted):
    import realtime_pair
    if key=="realtime" and not wanted["spec"]["replicas"]:
        realtime_pair.before_writer_restart(call,r,live)
    if key=="postgres" or (key=="realtime" and not live["spec"]["replicas"]):
        realtime_pair.empty(call,r)


def revision(obj):
    m=obj["metadata"]
    require(not m.get("deletionTimestamp") and not m.get("ownerReferences"),"unmanaged workload")
    return dict(signature=signature(obj),generation=m["generation"])


def receipt(record,key,before,after,expected,undo,save):
    """Persist the CAS before sending it. Never infer acknowledgement from the live image."""
    intent=dict(key=key,undo=undo,**life._pins(before["metadata"]),before=revision(before),target=signature(expected))
    if after is None:
        require("sending" not in record,"unresolved workload write")
        record["sending"]=intent
    else:
        require(record["sending"]==intent and revision(after)==dict(signature=intent["target"],
                generation=before["metadata"]["generation"]+1) and
                after["metadata"]["resourceVersion"] and after["metadata"]["resourceVersion"]!=intent["resourceVersion"],
                "workload admission changed")
        record["steps"].append(dict(record.pop("sending"),**revision(after),ack=after["metadata"]["resourceVersion"]))
    save()


def pinned_revisions(call,r,expected):
    for obj in expected.values():
        current=v3_evolve._get(call,r,"deployment/"+obj["metadata"]["name"])
        require(revision(current)==revision(obj),"workload revision changed")


def unchanged_instances(call,pinned,evidence,instances,*,exclude=None):
    others={k:v for k,v in pinned.items() if k!=exclude}
    require(running(call,others,evidence)=={k:v for k,v in instances.items() if k!=exclude},
            "unapproved runtime restart")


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


def inspect(args,call,identity,root,*,readers=None,paired=False):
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
    if paired:
        realtime_pair.verify_active(call,r)
        return r,objects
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
        groups.extend((seat,tags) for seat in runtime_catalog.seats(spec))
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


def app_binding(args,call,identity,root):
    r=runtime.active(root)
    require(identity[0]==args.namespace_uid and identity[2]==args.operation and
            v3_recovery.bind(r)==v3_recovery.bind(root) and
            v3_evolve.source_binding(call,r)==root["singleBinding"] and
            root["singleBinding"]["deployment/"+args.project+"-pg"]==identity[1],
            "application release identity conflict")
    live=v3_recovery.source(call,r)
    v3_recovery.verify_bound_writer(call,live)
    if r.get("realtimePair"):
        import realtime_pair
        realtime_pair.verify_active(call,r)
    return digest([v3_recovery.bind(live),root["singleBinding"],live["database"]["replication"]["identity"],
                   runtime.term(r)])


def update_apps(args,call,identity,req,journal,*,lease):
    """REST and Edge share one reviewed image and autoscaler path on all V3 topologies."""
    op=req["operation"]
    deploy=req["action"]=="lifecycleDeploy"
    require(op in ("update","appsRollback") and req["action"] in ("lifecycleCheck","lifecycleDeploy")
            and set(req)==({"action","operation","proof"} if deploy else {"action","operation"}))
    root=journal.read()
    r=runtime.active(root)
    binding=app_binding(args,call,identity,root)
    objects,state=life.inventory(args,call)
    require(state=="running" and all(life._healthy(o) and topology.AUTOSCALE not in o["metadata"]["annotations"]
                                     for o in objects.values()))
    original=controllers(call,objects)
    active=dict(original)
    for h in original.values():
        set_behavior(call,h,paused(h),dry=True)
    apps={k:objects[k] for k in life.workloads.APP_PAIRS}
    def revisions(items):
        return {k:revision(items[k]) for k in apps}
    previous=r.get("runtimeApps")
    reverse=op=="appsRollback"
    if reverse:
        require(previous and previous["binding"]==binding and previous["after"]==revisions(apps)
                and previous["autoscalerProof"]==digest(hpa_proof(original)),"application rollback scope changed")
    updates=life._updates(apps,previous if reverse else None)
    evidence=available(call,apps,updates)
    if reverse:
        require(previous["catalog"]==evidence["catalog"],"application release catalog changed")
    instances=running(call,apps,evidence)
    proof=digest([identity,op,updates,hpa_proof(original),{k:life._revision(v) for k,v in objects.items()},
                  lease.pin,binding,previous,evidence,instances])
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
    result=dict(operation=op,count=len(changes),updates=updates,previous={k:image(objects[k]) for k in updates})
    if not deploy:
        return dict(result,proof=proof)

    record=dict(phase="applying",operation=op,steps=[],autoscalers=scaling_receipt(original),updates=updates,
                previous=result["previous"],catalog=evidence["catalog"],binding=binding)
    pinned=dict(apps)
    def save():
        journal.write(dict(root,runtimeScaling=record))

    def recheck():
        lease.check()
        require(record["phase"]=="applying" and "sending" not in record,"unknown application write result")
        latest=controllers(call,objects)
        require(hpa_proof(latest)==hpa_proof(active) and available(call,apps,updates)==evidence,
                "autoscaler or platform changed during release")
        return latest

    def pin_apps(exclude=None):
        live,status=life.inventory(args,call)
        require(status=="running" and revisions(live)==revisions(pinned) and
                all(revision(v)==revision(objects[k]) for k,v in live.items() if k not in apps),
                "application revision changed")
        unchanged_instances(call,pinned,evidence,instances,exclude=exclude)
        require(app_binding(args,call,identity,root)==binding,"writer or application binding changed")

    def app_receipt(before,after,undo):
        key,=[k for k,v in apps.items() if v["metadata"]["name"]==before["metadata"]["name"]]
        if after is None:
            pin_apps(key if undo else None)
            require(revision(pinned[key])==revision(before),"application revision changed")
        receipt(record,key,before,after,(objects if undo else expected)[key],undo,save)
        if after is not None:
            pinned[key]=after

    def verify_step(after):
        try:
            recheck()
            key,=[k for k,v in apps.items() if v["metadata"]["name"]==after["metadata"]["name"]]
            instances.update(running(call,{key:after},evidence))
            pin_apps()
        except Exception:
            record["phase"]="blocked"
            save()
            raise

    def verified(wanted):
        recheck()
        live,status=life.inventory(args,call)
        require(status=="running" and revisions(live)==revisions(pinned)
                and all(life._healthy(v) and signature(v)==signature(wanted[k]) for k,v in live.items())
                and running(call,pinned,evidence)==instances and app_binding(args,call,identity,root)==binding,
                "unexpected runtime revision")
        return live

    recheck()
    lease.begin(root,validate=pin_apps)
    save()
    change_scaling(call,objects,original,active,record,True,recheck,save)
    try:
        life._roll(call,changes,recheck=recheck,receipt=app_receipt,verify=verify_step)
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
    r["runtimeApps"]=dict(phase="reverted" if reverse else "complete",after=revisions(live),
        binding=binding,catalog=evidence["catalog"],autoscalerProof=digest(hpa_proof(active)),
        **{"from":{k:image(apps[k]) for k in apps},"to":{k:image(live[k]) for k in apps}})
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
    import realtime_pair
    require(not live.get("realtimePair",{}).get("parked"),"finish Realtime recovery first")
    bridge=(realtime_pair.RuntimePair(call,root,args.cluster)
            if live.get("realtimePair",{}).get("phase")=="paired" else None)
    r,physical = inspect(args,call,identity,root,readers=readers,paired=bool(bridge))
    objects=dict(physical)
    if bridge:
        objects["realtime"]=bridge.virtual(physical["realtime"])
    previous = root.get("runtimeRelease")
    before = fingerprint(r,objects)
    receivers = [k for k in objects if k in ("standby","standby2") or reader(k)]
    current = {k:image(objects[k]) for k in (*receivers,*PAIRS)}
    require(all(current[k] == current["postgres"] for k in receivers))
    require(r.get("runtimePostgres",current["postgres"])==current["postgres"],"registered writer build changed")
    for k,v in current.items():
        edits(objects[k],k,v)
    if op == "rollback":
        require(previous and previous["phase"] == "complete" and previous["after"] == before
                and previous["operation"] == "services" and previous["to"] == current
                and previous.get("realtimeMaintenance",False) is bool(bridge))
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
    evidence = available(call,physical,targets)
    if op=="rollback" and "catalog" in previous:
        require(previous["catalog"]==evidence["catalog"],"Release catalog changed; review rollback")
    instances = running(call,physical,evidence)
    proof = digest([identity,op,before,generations,targets,previous,evidence,instances,hpa_proof(original),r["identity"],
                    lease.pin if lease else None,readers.pin if readers else None,
                    [bridge.source,bridge.pin] if bridge else None])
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
        if k=="realtime" and bridge:
            bridge.dry(r,physical[k],expected)
        else:
            require(signature(life._patch(call,obj,ops,dry=True)) == signature(expected))
        planned[k] = expected
    if "postgres" in targets:
        obj=objects["realtime"]
        offline=dict(obj,spec=dict(obj["spec"],replicas=0))
        if bridge:
            realtime_pair.change(call,r,"deployment",physical["realtime"],offline["spec"],dry=True)
        else:
            realtime_pair.before_writer_restart(call,r,obj)
            require(signature(life._patch(call,obj,workload_edits(obj,"realtime",offline),dry=True))
                    ==signature(offline),"Realtime drain admission changed")
    result = dict(operation=op,updates=targets,count=len(targets),previous={k:current[k] for k in targets})
    if bridge:
        result["realtimeMaintenance"]=True
    if not deploy:
        return dict(result,proof=proof)
    # The snapshot shares the writer volume. Reserve space for WAL and ongoing writes.
    writer=r["database"]["failover"]["primary"]
    call("exec","deployment/"+writer,"-c","postgres","--","sh","-ec",
         'cd /store; set -- $(du -sk data); size=$1; set -- $(df -Pk . | tail -1); '
         'test "$size" -gt 0 && test "$4" -gt "$((2 * size + 1048576))"')
    def validate():
        pinned_revisions(call,r,physical)
        unchanged_instances(call,physical,evidence,instances)
        require(hpa_proof(controllers(call,physical))==hpa_proof(original) and
                available(call,physical,targets)==evidence,"runtime scope changed before maintenance")
        verify_db(call,r)
        voters(call,r)
        require(v3_evolve.source_binding(call,r)==root["singleBinding"],"release source changed")
        if readers:
            require(readers.inventory()==readers.pin,"reader journal changed before maintenance")
    if lease:
        lease.begin(root,validate=validate)
    else:
        validate()
    backup = v3_backup.backup(call,dict(r,runtimePostgres=current["postgres"]),"runtime-"+secrets.token_hex(8))
    root.setdefault("runtimeBackups", []).append(backup)
    journal.write(root)
    if bridge:
        require(running(call,physical,evidence)==instances,"runtime changed before Realtime maintenance")
        # Runtime and explicit membership changes share the same reservation.
        # The bridge can only edit the peer subrecord under this exact lease.
        membership=journal
        if "pairedController" in root:
            import project_runtime
            membership=project_runtime.MemberJournal(lease)
        objects["realtime"]=bridge.park(membership,membership.read(),backup)
        root=journal.read()
        r=runtime.active(root)
        instances.update(running(call,{"realtime":objects["realtime"]},evidence))

    def confirm(expected):
        live = inspect(args,call,identity,root,readers=readers)[1]
        require(fingerprint(r,live) == fingerprint(r,expected))
        return fingerprint(r,live)

    confirm(objects)
    def recheck():
        if lease:
            lease.check()
        require(available(call,physical,targets)==evidence,"Release scope changed")
        if r["identity"].get("witness"):
            voters(call,r)
        latest = controllers(call,objects)
        require(hpa_proof(latest)==hpa_proof(active),"Autoscaler changed during release")
        return latest
    recheck()
    require(running(call,objects,evidence)==instances,"Runtime restarted after preview")
    record = dict(catalog=evidence["catalog"],steps=[],phase="applying",operation=op,backup=backup,before=before,**{"from":current},to=desired)
    if bridge:
        record["realtimeMaintenance"]=True
    if original:
        record["autoscalers"] = scaling_receipt(original)
    root["runtimeRelease"] = record
    journal.write(root)
    def transition(freeze):
        change_scaling(call,objects,original,active,record,freeze,recheck,lambda:journal.write(root))

    transition(True)
    applied = []
    live_objects=dict(objects)
    def save():
        journal.write(root)
    def step(key,before,after,expected,reverse=False):
        receipt(record,key,before,after,expected,reverse,save)
        if after is not None:
            live_objects[key]=after
    def verify_live():
        try:
            recheck()
            pinned_revisions(call,r,live_objects)
            unchanged_instances(call,live_objects,evidence,instances)
        except Exception:
            record["phase"]="blocked"
            save()
            raise
    def confirmed(key,after):
        try:
            instances.update(running(call,{key:after},evidence))
        except Exception:
            record["phase"]="blocked"
            save()
            raise
        verify_live()
    def routes(withdraw):
        def validate(found):
            require({k:revision(v) for k,v in found.items()}==
                    {k:revision(v) for k,v in live_objects.items() if reader(k)},"read slot changed")
            verify_live()
        record["routeIntent"]="drain" if withdraw else "resume"
        save()
        if withdraw:
            readers.drain(validate)
        else:
            readers.resume(validate)
        del record["routeIntent"]
        save()

    try:
        if active:
            confirm(objects)
        if readers:
            routes(True)
        for k,wanted in sequence(objects,planned):
            verify_live()
            obj = live_objects[k]
            before_patch(call,r,k,obj,wanted)
            if k in ("postgres","realtime"):
                verify_live()
            live = life._current(call,obj)
            ops=workload_edits(obj,k,wanted)
            step(k,live,None,wanted)
            after = life._patch(call,live,ops)
            step(k,live,after,wanted)
            applied.append((k,live,after))
            if lease and role(k)=="postgres" and not reader(k):
                lease.restarted.add(obj["metadata"]["name"])
            rollout(call,r,k,after)
            confirmed(k,after)
        stable_tenant(call,r)
        verify_live()
        after = confirm(dict(objects,**planned))
        if readers:
            routes(False)
        verify_live()
    except Exception:
        if "sending" in record or "routeIntent" in record or record["phase"]=="blocked":
            record["phase"]="blocked"
            save()
            raise ReleaseFailure("blocked")
        try:
            recheck()
            def reverse(key,before,after,wanted):
                if after is None:
                    unchanged_instances(call,live_objects,evidence,instances,exclude=key)
                step(key,before,after,wanted,True)
            undo(call,r,objects,applied,root,recheck,reverse,confirmed)
            unchanged_instances(call,live_objects,evidence,instances)
            stable_tenant(call,r)
            confirm(objects)
            if readers and readers.withdrawn:
                routes(False)
            verify_live()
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
        if bridge:
            bridge.resume(membership,objects["realtime"]["spec"])
        raise ReleaseFailure("verified")
    transition(False)
    record["autoscalerProof"] = digest(hpa_proof(active))
    runtime.active(root)["runtimePostgres"]=desired["postgres"]
    record.update(phase="complete" if op=="services" else "reverted",after=after)
    journal.write(root)
    if bridge:
        bridge.resume(membership,planned.get("realtime",objects["realtime"])["spec"])
    return result


def undo(call,r,objects,applied,root,recheck=None,reverse=None,confirmed=None):
    # An unacknowledged PATCH or an external edit must stop compensation.
    verify_db(call,r)
    voters(call,r)
    require(v3_evolve.source_binding(call,r) == root["singleBinding"])
    expected = dict(objects,**{key:after for key,_,after in applied})
    pinned_revisions(call,r,expected)
    for key,obj,after in reversed(applied):
        if recheck:
            recheck()
        pinned_revisions(call,r,expected)
        # The same Realtime Deployment appears twice. Only our own ACK can
        # advance the expected generation when unwinding the second step.
        require(signature(expected[key])==signature(after),"different compensation generation")
        before_patch(call,r,key,expected[key],obj)
        live = v3_evolve._get(call,r,"deployment/"+after["metadata"]["name"])
        require(revision(live)==revision(expected[key]),"compensation target changed")
        if reverse:
            reverse(key,live,None,obj)
        restored = life._patch(call,live,workload_edits(live,key,obj))
        if reverse:
            reverse(key,live,restored,obj)
        require(signature(restored) == signature(obj))
        expected[key]=restored
        rollout(call,r,key,restored)
        if confirmed:
            confirmed(key,restored)


def stable_tenant(call,r):
    # A new Realtime VM can briefly answer before its CDC connection settles.
    # Require a sustained healthy interval with the same running container.
    name = r["name"]
    def sample():
        app = v3_evolve._get(call,r,"deployment/"+name+"-realtime")
        require(life._healthy(app))
        if r.get("realtimePair",{}).get("parked"):
            import realtime_pair
            realtime_pair.maintenance(call,r,app)
            peer,=realtime_pair.pods(call,r,app).values()
            v3_apps.wait_peer(call,name,peer["ip"])
        else:
            v3_apps.wait_tenant(call,name)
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
    if k=="realtime" and not obj["spec"]["replicas"]:
        import realtime_pair
        realtime_pair.empty(call,r)
        return
    call("rollout","status","deployment/"+obj["metadata"]["name"],"--timeout=120s")
    if role(k) == "postgres" and not reader(k):
        verify_db(call,r)
