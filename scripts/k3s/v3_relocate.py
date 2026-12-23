"""Relocate V3 application Pods without redeploying the database or copying secrets."""
from concurrent.futures import ThreadPoolExecutor
import hashlib
import json

from compute import require
from elastic_host import OWNER

ROLES = ("rest", "functions", "auth", "storage", "realtime", "db-prom")


def _objects(call, refs):
    rows = json.loads(call("get", *sorted(refs), "-o", "json"))["items"]
    result = {row["kind"].lower()+"/"+row["metadata"]["name"]:row for row in rows}
    require(len(rows)==len(refs) and set(result)==refs and
            all(not row["metadata"].get("deletionTimestamp") for row in rows),
            "missing or terminating application binding")
    return result


def _digest(value):
    return hashlib.sha256(json.dumps(value, sort_keys=True, separators=(",",":")).encode()).hexdigest()


def _inspect(call, record, target, nodes):
    layout = record["identity"]
    prefix = record["name"]+"-"
    refs = {"deployment/"+prefix+r for r in ROLES}
    namespace = "namespace/"+record["namespace"]
    cluster = "namespace/kube-system"
    control = _objects(call, {namespace,cluster,*("node/"+n["name"] for n in nodes)})
    for key,field in ((namespace,"namespaceUID"),(cluster,"cluster")):
        require(control[key]["metadata"]["uid"]==layout[field]==target[field],"project identity changed")
    for n in nodes:
        obj = control["node/"+n["name"]]
        require(obj["metadata"]["uid"]==n["uid"] and not obj["spec"].get("unschedulable") and
                any(c["type"]=="Ready" and c["status"]=="True" for c in obj["status"]["conditions"]),
                "application node unavailable or replaced")

    deployments = _objects(call,refs)
    inputs = {"service/"+prefix+r for r in ROLES}
    inputs.update("secret/"+prefix+k for k in ("api","auth-keys","realtime-keys","storage-keys","s3","pg-keys"))
    for obj in deployments.values():
        for volume in obj["spec"]["template"]["spec"].get("volumes",[]):
            if "configMap" in volume:
                inputs.add("configmap/"+volume["configMap"]["name"])
    resources = _objects(call,inputs)
    bindings = {}
    for ref,obj in {**deployments,**resources}.items():
        meta = obj["metadata"]
        require(meta["namespace"]==record["namespace"] and meta["annotations"][OWNER]==record["operation"],
                "application resource ownership changed")
        entry = bindings[ref] = dict(uid=meta["uid"])
        if ref.startswith("deployment/"):
            spec = obj["spec"]
            selector = resources["service/"+meta["name"]]["spec"]["selector"]
            require(selector and selector==spec["selector"]["matchLabels"] and spec["replicas"]>0,
                    "application routing or scale changed")
            if ref=="deployment/"+prefix+"realtime":
                require(spec["replicas"]==1 and spec["strategy"]["type"]=="Recreate",
                        "Realtime must stay single active")
            # Position is the only mutable part of a resumed relocation.
            template = spec["template"]
            pod = dict(template["spec"])
            pod.pop("nodeName")
            entry["template"] = _digest(dict(template,spec=pod))
        elif ref.startswith("service/"):
            entry["service"] = _digest(obj["spec"])
        else:
            require(obj.get("immutable") is True, "application credentials or config mutable")
    require(bindings["secret/"+prefix+"pg-keys"]["uid"]==record["keysUID"],"database keys replaced")
    return bindings,deployments


def capture(call,record,target):
    source=record["identity"]["app"]
    bindings,deployments=_inspect(call,record,target,[source,target["app"]])
    require(all(d["spec"]["template"]["spec"]["nodeName"]==source["name"]
                for d in deployments.values()), "unexpected source application placement")
    return bindings


def move(call,record,target,bindings,*,rollback=False):
    source,dest=record["identity"]["app"],target["app"]
    if rollback:
        source,dest=dest,source
    # A failed destination need not be Ready to move workloads back.
    current,deployments=_inspect(call,record,target,[dest])
    require(current==bindings,"application binding changed")
    def node(obj):
        return obj["spec"]["template"]["spec"]["nodeName"]
    require(all(node(obj) in (source["name"],dest["name"]) for obj in deployments.values()),
            "application moved outside the planned pair")

    def apply(ref):
        obj=deployments[ref]
        if node(obj)!=dest["name"]:
            # Status can change continuously while clients reconnect. Compare
            # the binding and complete desired spec atomically, not status.
            ops=[dict(op="test",path="/spec",value=obj["spec"]),
                 dict(op="test",path="/metadata/annotations/"+OWNER.replace("/","~1"),value=record["operation"]),
                 dict(op="test",path="/metadata/uid",value=bindings[ref]["uid"]),
                 dict(op="replace",path="/spec/template/spec/nodeName",value=dest["name"])]
            call("patch",ref,"--type=json","--patch-file=/dev/stdin",body=json.dumps(ops).encode())
        call("rollout","status",ref,"--timeout=180s",timeout=195)

    with ThreadPoolExecutor(max_workers=4) as pool:
        list(pool.map(apply,sorted(deployments)))
    current,deployments=_inspect(call,record,target,[dest])
    require(current==bindings and all(node(obj)==dest["name"] for obj in deployments.values()),
            "application rollout binding changed")


def realtime(controller):
    """Follow a fenced writer on a mixed pair using the original singleton only."""
    import compute
    import topology
    import v3_apps

    state = controller.s
    layout = controller.record["identity"]
    source, target = state["anchor"], state["leader"]
    require(layout.get("starterRole") == "mixed" and layout.get("witness") and
            state["phase"] in ("route", "finish") and state.get("fenceUID") and
            compute.pin(source) != compute.pin(target) and
            {compute.pin(source), compute.pin(target)} ==
            {compute.pin(layout["db"]), *map(compute.pin, layout["replicas"])},
            "Realtime needs a fenced mixed-node election")
    # The database fence alone does not prove that an isolated host has
    # stopped its WebSockets. Never force-delete an unreachable old Pod.
    for node in (source, target):
        live = controller.get("node/"+node["name"])
        require(live["metadata"]["uid"] == node["uid"] and topology._ready(live)
                and not live["metadata"].get("deletionTimestamp"),
                "Realtime needs both pinned hosts online for ordered handoff")

    name = controller.record["name"]+"-realtime"
    ref = "deployment/"+name
    labels = {"sbi-v3-app":name}
    key = "supabase-manager.io/writer"
    dest = target["name"]
    # Already provisioned standbys can have an A-only HBA and no B image.
    # Keep the singleton on A for that revision instead of widening privileges.
    if dest != layout["db"]["name"]:
        import v3
        writer = controller.owned("deployment/"+controller.next)
        db, = [c for c in writer["spec"]["template"]["spec"]["containers"] if c["name"]=="postgres"]
        raw, = [e["value"] for e in db["env"] if e["name"]=="RULES"]
        clients = [r for r in raw.splitlines() if r.startswith("hostssl postgres supabase_admin ")]
        if clients == [v3.client_rules(layout)[-1]]:
            dest = layout["db"]["name"]
        else:
            require(clients == [v3.writer_clients(layout,dest)[-1]],"unverified Realtime client network")

    def binding():
        writer = controller.owned("service/"+controller.base)
        require(writer["metadata"]["uid"] == state["serviceUID"] and
                writer["spec"]["selector"] == {"sbi-writer":controller.next},
                "Realtime writer binding changed")
        service = controller.owned("service/"+name)
        dep = controller.owned(ref)
        spec = dep["spec"]
        template = spec["template"]
        require(spec["replicas"] == 1 and spec["strategy"]["type"] == "Recreate" and
                not spec.get("paused") and spec["selector"] == dict(matchLabels=labels)
                and service["spec"]["selector"] == labels and
                template["metadata"]["labels"].get("sbi-v3-app") == name and
                template["spec"]["nodeName"] in (source["name"], target["name"]),
                "Realtime must stay single active on the elected pair")
        return dep, service["metadata"]["uid"]

    def pods():
        return json.loads(controller.call("get","pods","-l","sbi-v3-app="+name,"-o","json"))["items"]

    dep, service_uid = binding()
    template = dep["spec"]["template"]
    annotations = template["metadata"].get("annotations", {})
    if annotations.get(key) != controller.next:
        active = pods()
        require(len(active) <= 1 and all(p["spec"]["nodeName"] == template["spec"]["nodeName"]
                                        for p in active), "ambiguous Realtime placement")
        # One CAS updates the node and the term together. Recreate drains the
        # previous ReplicaSet before starting the next. A lost reply is resumable.
        ops = [dict(op="test",path="/metadata/resourceVersion",value=dep["metadata"]["resourceVersion"]),
               dict(op="replace",path="/spec/template/spec/nodeName",value=dest),
               dict(op="add",path="/spec/template/metadata/annotations",
                    value={**annotations,key:controller.next})]
        controller.call("patch",ref,"--type=json","-p",json.dumps(ops))
    else:
        require(template["spec"]["nodeName"] == dest, "Realtime term on wrong node")

    def routed():
        current = pods()
        if len(current) != 1:
            return False
        pod = current[0]
        meta = pod["metadata"]
        if (meta.get("deletionTimestamp") or not topology._ready(pod) or
                pod["spec"]["nodeName"] != dest or meta.get("annotations", {}).get(key) != controller.next):
            return False
        endpoints = controller.get("endpoints/"+name)
        return [a["targetRef"]["uid"] for subset in endpoints.get("subsets", [])
                for a in subset.get("addresses", [])] == [meta["uid"]]

    controller.wait(routed)
    v3_apps.wait_tenant(controller.call, controller.record["name"])
    current, uid = binding()
    spec = current["spec"]["template"]
    require(current["metadata"]["uid"] == dep["metadata"]["uid"] and service_uid == uid and
            spec["spec"]["nodeName"] == dest and spec["metadata"]["annotations"][key] == controller.next
            and routed(), "Realtime handoff changed during verification")
