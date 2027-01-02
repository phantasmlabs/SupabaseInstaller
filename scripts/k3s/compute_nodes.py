"""Guarded operations on explicitly enrolled, dedicated K3s compute workers.

The caller pins the Node UID and private IP in its operation journal. Never
infer cloud ownership from these labels, an address, or a Kubernetes identity.
"""
import ipaddress
import json
import re

import topology
import workloads

MARK = "supabase-manager.io/compute-drain"
CONTROL = topology.CONTROL + ("node-role.kubernetes.io/etcd", "node-role.kubernetes.io/controlplane")
PRIVATE = tuple(map(ipaddress.ip_network, ("10.0.0.0/8", "172.16.0.0/12", "192.168.0.0/16", "fc00::/7")))
ROLES = {"rest": workloads.REST_IMAGE, "functions": workloads.FUNCTIONS_IMAGE}


def _require(ok, message):
    if not ok:
        raise ValueError(message)


def _eligible(obj):
    labels = obj["metadata"].get("labels", {})
    return bool(labels.get("kubernetes.io/os") == "linux" and labels.get(topology.HOST)
                and not any(t["effect"] in ("NoSchedule", "NoExecute")
                            and t["key"] != "node.kubernetes.io/unschedulable"
                            for t in obj.get("spec", {}).get("taints", [])))


def _node(obj):
    meta = obj["metadata"]
    labels = meta.get("labels", {})
    spec = obj.get("spec", {})
    taints = spec.get("taints", [])
    control = any(k in labels for k in CONTROL) or any(t["key"] in CONTROL for t in taints)
    ips = [ipaddress.ip_address(a["address"]) for a in obj["status"].get("addresses", [])
           if a["type"] == "InternalIP"]
    private = [str(ip) for ip in ips if any(ip in net for net in PRIVATE)]
    ready = topology._ready(obj) and not meta.get("deletionTimestamp")
    cordoned = spec.get("unschedulable", False)
    return dict(name=meta["name"], uid=meta["uid"], ip=private[0] if len(private) == 1 else None,
                ready=ready, control=control, cordoned=cordoned,
                schedulable=bool(ready and _eligible(obj) and not cordoned))


def _inventory(call):
    objects = topology._items(call, "nodes")
    result = [(_node(obj), obj) for obj in objects]
    for field in ("name", "uid"):
        _require(len({item[field] for item, _ in result if item[field]}) == len(result),
                 "ambiguous node identity")
    return result


def discover(call):
    return sorted((item for item, _ in _inventory(call)), key=lambda item: item["name"])


def _pin(call, node, ip, uid, released=False):
    _require(isinstance(node, str) and len(node) <= 253 and all(
        re.fullmatch(workloads.LABEL, s) for s in node.split(".")), "invalid node name")
    inventory = _inventory(call)
    matches = [(item, obj) for item, obj in inventory if item["name"] == node]
    if not matches and released:
        return None, None
    _require(ip and len(matches) == 1 and sum(item["ip"] == ip for item, _ in inventory) == 1,
             "worker unavailable or address ambiguous")
    item, obj = matches[0]
    _require(not item["control"] and item["ip"] == ip and (uid is None or item["uid"] == uid)
             and obj["metadata"]["labels"].get("kubernetes.io/os") == "linux",
             "worker identity mismatch or protected control node")
    _require(released or item["ready"], "worker not Ready")
    return item, obj


def verify(call, node, ip, uid=None):
    return _pin(call, node, ip, uid)[0]


def _binding(namespace, app, uid):
    _require(uid and all(re.fullmatch(workloads.LABEL, s) for s in (namespace, app)),
             "expected namespace, application and pinned UID")
    return namespace + "/" + app + "/" + uid


def _marked(obj, owner):
    mark = obj["metadata"].get("annotations", {}).get(MARK)
    paused = obj["spec"].get("unschedulable", False)
    _require((paused and mark == owner) or (not paused and mark is None), "foreign or stale cordon")
    return paused


def _set(call, obj, owner, paused):
    meta = obj["metadata"]
    ops = [{"op": "test", "path": "/metadata/" + k, "value": meta[k]}
           for k in ("uid", "resourceVersion")]
    key = "/metadata/annotations/" + MARK.replace("/", "~1")
    if paused:
        if "annotations" not in meta:
            ops.append({"op": "add", "path": "/metadata/annotations", "value": {}})
        ops.append({"op": "add", "path": key, "value": owner})
    else:
        ops.append({"op": "remove", "path": key})
    ops.append({"op": "add", "path": "/spec/unschedulable", "value": paused})
    call("patch", "node/" + meta["name"], "--type=json", "--patch-file=/dev/stdin",
         body=json.dumps(ops).encode())


def resume(call, namespace, app, node, ip, uid):
    owner = _binding(namespace, app, uid)
    _, obj = _pin(call, node, ip, uid)
    _require(_eligible(obj), "worker has other scheduling restrictions")
    if _marked(obj, owner):
        _set(call, obj, owner, False)
    item = verify(call, node, ip, uid)
    _require(item["schedulable"], "worker not schedulable")
    return item


def _storage(call, obj):
    name = obj["metadata"]["name"]
    host = obj["metadata"]["labels"][topology.HOST]
    _require(not any(obj["status"].get(key) for key in ("volumesAttached", "volumesInUse")),
             "worker has mounted or attached volumes")
    _require(not any(v["spec"]["nodeName"] == name for v in topology._items(call, "volumeattachments")),
             "worker has a volume attachment")
    for pv in topology._items(call, "persistentvolumes"):
        spec = pv["spec"]
        if "local" not in spec and "hostPath" not in spec:
            continue
        terms = spec.get("nodeAffinity", {}).get("required", {}).get("nodeSelectorTerms", [])
        # Every OR branch must positively exclude this host. Unknown or absent
        # local affinity cannot prove that a detached disk belongs elsewhere.
        _require(terms and all(
            any(e["key"] == topology.HOST and e["operator"] == "In" and host not in e["values"]
                for e in t.get("matchExpressions", [])) or
            any(e["key"] == "metadata.name" and e["operator"] == "In" and name not in e["values"]
                for e in t.get("matchFields", [])) for t in terms), "local persistent volume on worker")


def _owner(obj, kind):
    refs = [r for r in obj["metadata"].get("ownerReferences", []) if r.get("controller")]
    _require(len(refs) == 1 and refs[0]["kind"] == kind and refs[0]["apiVersion"] == "apps/v1",
             "unexpected workload controller")
    return refs[0]


def _inspect(call, namespace, app, obj):
    node = obj["metadata"]["name"]
    _storage(call, obj)
    deployments = {}
    images = dict(ROLES)
    stable = True
    for role in ROLES:
        dep = json.loads(call("get", "deployment/" + app + "-" + role, "-o", "json"))
        meta, spec, status = dep["metadata"], dep["spec"], dep["status"]
        labels = {topology.INSTANCE: app, topology.COMPONENT: role, topology.MANAGER: "supabase-manager"}
        _require(meta["namespace"] == namespace and meta["name"] == app + "-" + role
                 and not meta.get("deletionTimestamp") and not spec.get("paused")
                 and labels.items() <= meta["labels"].items() and spec["selector"] == {"matchLabels": labels},
                 "unmanaged or paused deployment")
        placement = meta.get("annotations", {}).get(topology.PLACEMENT)
        if placement:
            _require(node not in json.loads(placement)["plan"]["nodes"], "protected P2 placement")
        stable &= (spec["replicas"] > 0 and status.get("observedGeneration") == meta["generation"] and
                   all(status.get(k) == spec["replicas"] for k in
                       ("replicas", "readyReplicas", "availableReplicas", "updatedReplicas")))
        deployments[role] = meta
        template=spec.get("template",{}).get("spec",{}).get("containers",[])
        if template and template[0].get("image")!=ROLES[role]:
            import runtime_catalog
            images[role]=runtime_catalog.application(call,dep,role)
    pods = topology._items(call, "pods", "--all-namespaces", "--field-selector", "spec.nodeName=" + node)
    for pod in pods:
        meta, spec = pod["metadata"], pod["spec"]
        labels = meta.get("labels", {})
        role = labels.get(topology.COMPONENT)
        _require(meta["namespace"] == namespace and spec["nodeName"] == node and role in ROLES
                 and labels.get(topology.MANAGER) == "supabase-manager" and labels.get(topology.INSTANCE) == app,
                 "worker hosts other workloads")
        containers = spec["containers"]
        _require(len(containers) == 1 and containers[0]["name"] == role and containers[0]["image"] == images[role]
                 and not spec.get("initContainers") and not spec.get("ephemeralContainers")
                 and all(("configMap" in vol or "secret" in vol or
                          vol.get("emptyDir", {}).get("medium") == "Memory") for vol in spec.get("volumes", [])),
                 "worker hosts a stateful or unknown workload")
        rs = _owner(pod, "ReplicaSet")
        replica = json.loads(call("get", "replicaset/" + rs["name"], "-o", "json"))
        dep = _owner(replica, "Deployment")
        _require(replica["metadata"]["uid"] == rs["uid"] and replica["metadata"]["namespace"] == namespace
                 and dep["uid"] == deployments[role]["uid"] and dep["name"] == deployments[role]["name"],
                 "foreign or replaced deployment")
    return stable, pods


def _peer(call, item, node):
    """An arbitrary ready pod carrying the same labels is not a replacement."""
    pod = item["metadata"]
    role = pod["labels"][topology.COMPONENT]
    selector = ",".join(k + "=" + pod["labels"][k] for k in
                        (topology.INSTANCE, topology.MANAGER, topology.COMPONENT))
    peers = topology._items(call, "pods", "-l", selector)
    rs_uid = _owner(item, "ReplicaSet")["uid"]
    _require(any(not p["metadata"].get("deletionTimestamp") and p["spec"].get("nodeName")
                 and p["spec"]["nodeName"] != node and topology._ready(p)
                 and p["metadata"]["namespace"] == pod["namespace"]
                 and _owner(p, "ReplicaSet")["uid"] == rs_uid for p in peers),
             "last available " + role + " replica; add a peer before draining")


def idle(call, item):
    """Conservatively count established sockets, including idle keep-alives."""
    role = item["metadata"]["labels"][topology.COMPONENT]
    port = {"rest":"0BB8", "functions":"2328"}[role]
    return listener_idle(call,item,role,port)


def listener_idle(call,item,role,port):
    return not listener_states(call,item,role,port)


def listener_states(call,item,role,port,*,timeout=None):
    """Read both address families and require a live listener, including during drain."""
    raw = call("exec","pod/"+item["metadata"]["name"],"-c",role,"--","cat",
               "/proc/net/tcp","/proc/net/tcp6",**({"timeout":timeout} if timeout else {})).decode()
    headers = 0
    listening = False
    busy = {}
    for row in raw.splitlines():
        fields = row.split()
        if fields and fields[0]=="sl":
            headers += 1
            continue
        width={1:8,2:32}.get(headers)
        _require(width and len(fields)>=10 and re.fullmatch(r"[0-9]+:",fields[0])
                 and all(re.fullmatch(r"[0-9A-F]{%d}:[0-9A-F]{4}"%width,x) for x in fields[1:3])
                 and re.fullmatch("[0-9A-F]{2}",fields[3]),"invalid connection sample")
        if fields[1].endswith(":"+port):
            state=fields[3]
            if state=="0A":
                listening=True
            elif state!="06":
                key=("tcp" if headers==1 else "tcp6")+"-"+state
                busy[key]=busy.get(key,0)+1
    _require(headers==2 and listening,"incomplete application connection sample")
    return busy


def can_withdraw(call, namespace, app, node, ip, uid):
    _, obj = _pin(call,node,ip,uid)
    stable, pods = _inspect(call,namespace,app,obj)
    return stable and all(not p["metadata"].get("deletionTimestamp") and topology._ready(p)
                          and idle(call,p) for p in pods)


def drained(call, namespace, app, node, ip, uid):
    owner = _binding(namespace, app, uid)
    _, obj = _pin(call, node, ip, uid)
    if not _marked(obj, owner):
        return False
    stable, pods = _inspect(call, namespace, app, obj)
    return stable and not pods


def drain(call, namespace, app, node, ip, uid):
    """One nonblocking step. Re-run until all replacements are available."""
    owner = _binding(namespace, app, uid)
    _, obj = _pin(call, node, ip, uid)
    paused = _marked(obj, owner)
    stable, pods = _inspect(call, namespace, app, obj)
    if not stable or any(p["metadata"].get("deletionTimestamp") for p in pods):
        return False
    for item in pods:
        _peer(call, item, node)
        if not idle(call,item):
            return False
    if not paused:
        _set(call, obj, owner, True)
        return drained(call, namespace, app, node, ip, uid)
    if not pods:
        return True
    pod = pods[0]["metadata"]
    _, current = _pin(call, node, ip, uid)
    _require(_marked(current, owner), "cordon lost")
    eviction = {"apiVersion": "policy/v1", "kind": "Eviction",
                "metadata": {"name": pod["name"], "namespace": namespace},
                "deleteOptions": {"preconditions": {k: pod[k] for k in ("uid", "resourceVersion")}}}
    path = f"/api/v1/namespaces/{namespace}/pods/{pod['name']}/eviction"
    call("create", "--raw", path, "-f", "-", body=json.dumps(eviction).encode())
    return False


def remove(call, namespace, app, node, ip, uid, *, released=False):
    """Call only after the provider has confirmed this specific ECS is gone."""
    _require(released is True, "provider release not confirmed")
    owner = _binding(namespace, app, uid)
    _, obj = _pin(call, node, ip, uid, released=True)
    if obj is None:
        return True
    _require(_marked(obj, owner), "worker is not parked")
    stable, pods = _inspect(call, namespace, app, obj)
    _require(stable and not pods, "worker must remain fully drained")
    if not obj["metadata"].get("deletionTimestamp"):
        options = {"apiVersion": "v1", "kind": "DeleteOptions",
                   "preconditions": {k: obj["metadata"][k] for k in ("uid", "resourceVersion")}}
        call("delete", "--raw", "/api/v1/nodes/" + node, "-f", "-", body=json.dumps(options).encode())
    return not any(item["name"] == node for item in discover(call))


COST = "controller.kubernetes.io/pod-deletion-cost"


def prefer_removal(call, namespace, app, worker_names, *, rest_rollout=None):
    """Hint ReplicaSet scale-down ordering once per new elastic application pod.

    An optional name->UID map additionally fences node name reuse. Never replace
    an operator's explicit cost or use this hint as evidence that drain is safe.
    A writer change may target only the pinned outgoing REST revision.
    """
    if not worker_names:
        return 0
    _require(all(re.fullmatch(workloads.LABEL, s) for s in (namespace, app)), "invalid application")
    eligible = {item["name"] for item in discover(call)
                if item["name"] in worker_names and not item["control"] and item["ready"] and item["ip"]
                and (not isinstance(worker_names, dict) or worker_names[item["name"]] == item["uid"])}
    if not eligible:
        return 0
    selector = f"{topology.INSTANCE}={app},{topology.MANAGER}=supabase-manager"
    candidates = []
    for pod in topology._items(call, "pods", "-l", selector):
        meta, spec = pod["metadata"], pod["spec"]
        role = meta.get("labels", {}).get(topology.COMPONENT)
        if rest_rollout is not None and role != "rest":
            continue
        if (not topology._ready(pod) or spec.get("nodeName") not in eligible or role not in ROLES or meta.get("namespace") != namespace
                or meta.get("deletionTimestamp") or COST in meta.get("annotations", {})
                or meta["labels"].get(topology.INSTANCE) != app
                or meta["labels"].get(topology.MANAGER) != "supabase-manager"
                or len(spec.get("containers", [])) != 1 or spec["containers"][0]["name"] != role
                or spec["containers"][0]["image"] not in workloads.APP_PAIRS[role]):
            continue
        try:
            rs = _owner(pod, "ReplicaSet")
        except ValueError:
            continue
        candidates.append((role, meta, rs, spec["containers"][0]["image"]))
    if not candidates:
        return 0
    if rest_rollout is not None and len(candidates) != 1:
        return 0
    owners = {}
    for role in {item[0] for item in candidates}:
        name = app + "-" + role
        dep = json.loads(call("get", "deployment/" + name, "-o", "json"))
        meta = dep["metadata"]
        if rest_rollout is not None and any(not meta.get(k) or meta[k] != rest_rollout.get(k)
                                            for k in ("uid", "resourceVersion")):
            return 0
        labels = {topology.INSTANCE: app, topology.MANAGER: "supabase-manager", topology.COMPONENT: role}
        # V3 creates the Deployment with an operation annotation and puts
        # application labels on its Pod template, not the parent object.
        binding = meta if rest_rollout is None else dep["spec"]["template"]["metadata"]
        _require(meta["namespace"] == namespace and meta["name"] == name and not meta.get("deletionTimestamp")
                 and labels.items() <= binding["labels"].items() and dep["spec"]["selector"] == {"matchLabels": labels},
                 "unexpected elastic deployment")
        tag=ROLES[role]
        if any(k==role and image!=tag for k,_,_,image in candidates):
            import runtime_catalog
            tag=runtime_catalog.application(call,dep,role)
        owners[(name, meta["uid"])] = role,tag
    controlled = {}
    for rs in topology._items(call, "replicasets", "-l", selector):
        meta = rs["metadata"]
        if rest_rollout is not None:
            key = "deployment.kubernetes.io/revision"
            revision = rest_rollout.get("annotations", {}).get(key)
            if not revision or meta.get("annotations", {}).get(key) != revision:
                continue
        if meta.get("namespace") != namespace or meta.get("deletionTimestamp"):
            continue
        try:
            dep = _owner(rs, "Deployment")
        except ValueError:
            continue
        controlled[(meta["name"], meta["uid"])] = owners.get((dep["name"], dep["uid"]))
    marked = 0
    for role, meta, rs, image in candidates:
        if controlled.get((rs["name"], rs["uid"])) != (role,image):
            continue
        ops = [{"op": "test", "path": "/metadata/" + k, "value": meta[k]}
               for k in ("uid", "resourceVersion")]
        if "annotations" not in meta:
            ops.append({"op": "add", "path": "/metadata/annotations", "value": {}})
        ops.append({"op": "add", "path": "/metadata/annotations/" + COST.replace("/", "~1"), "value": "-100"})
        call("patch", "pod/" + meta["name"], "--type=json", "--patch-file=/dev/stdin",
             body=json.dumps(ops).encode())
        marked += 1
    return marked
