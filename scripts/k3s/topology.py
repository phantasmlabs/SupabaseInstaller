"""Read and pin an application placement on an existing K3s cluster.

No node or database mutation. A control-plane role is inventory information,
not evidence of etcd quorum, database failover safety or independent hosts.
"""

from copy import deepcopy
import json


WORKER_RELEASE = "sbi.local/worker-release"
AUTOSCALE = "supabase-manager.io/autoscale"
PLACEMENT = "supabase-manager.io/placement"
# Allow time for kube-proxy to observe endpoint removal before termination.
DRAIN = {"preStop": {"sleep": {"seconds": 5}}}
HOST = "kubernetes.io/hostname"
ZONE = "topology.kubernetes.io/zone"
CONTROL = ("node-role.kubernetes.io/control-plane", "node-role.kubernetes.io/master")
INSTANCE = "app.kubernetes.io/instance"
COMPONENT = "app.kubernetes.io/component"
MANAGER = "app.kubernetes.io/managed-by"


def _require(ok, message):
    if not ok:
        raise ValueError(message)


def _items(call, kind, *args):
    response = json.loads(call("get", kind, *args, "-o", "json"))
    _require(isinstance(response, dict) and isinstance(response.get("items"), list)
             and not response.get("metadata", {}).get("continue"), "incomplete " + kind + " inventory")
    return response["items"]


def _ready(resource):
    return [c["status"] for c in resource.get("status", {}).get("conditions", [])
            if c["type"] == "Ready"] == ["True"]


def _inventory(call):
    controls = []
    identities = {}
    workers = {}
    for node in _items(call, "nodes"):
        meta = node["metadata"]
        name, uid = meta["name"], meta["uid"]
        labels = meta.get("labels", {})
        spec = node.get("spec", {})
        _require(name and uid and name not in identities, "invalid or duplicate node identity")
        identities[name] = uid
        ready = _ready(node) and not meta.get("deletionTimestamp")
        if any(role in labels for role in CONTROL):
            _require(ready, "control-plane node not Ready: " + name)
            controls.append(name)
        if (ready and labels.get(HOST) and labels.get("kubernetes.io/os") == "linux"
                and not spec.get("unschedulable")
                and not any(t["effect"] in ("NoSchedule", "NoExecute") for t in spec.get("taints", []))):
            workers[name] = {"host": labels[HOST], "zone": labels.get(ZONE, "")}
    _require(controls, "unable to identify a Ready K3s control plane")
    _require(len(set(identities.values())) == len(identities), "ambiguous node UID")
    return sorted(controls), identities, workers


def _required(target, pool, budget):
    _require(type(target) is int and 1 <= target <= 100, "target must be 1..100")
    _require(type(pool) is int and 1 <= pool <= 100000, "pool must be 1..100000")
    # During a rolling update, terminating pods may retain their connections.
    # Cover a complete old generation and a new one, including LISTEN clients.
    required = 2 * target * (pool + 1)
    _require(type(budget) is int and budget >= required, f"need {required} available connections")
    return required


def _check(snapshot, inventory, expanding=False):
    controls, identities, workers = inventory
    selected = snapshot["nodes"]
    target = snapshot["target"]
    required = _required(target, snapshot["pool"], snapshot["budget"])
    _require(snapshot["required"] == required and len(selected) == len(set(selected)) == target,
             "invalid placement plan")
    previous = snapshot["controlPlane"]
    _require(previous and (set(previous) <= set(controls) if expanding else previous == controls),
             "control-plane membership changed")
    bound = sorted(set(selected) | set(previous))
    _require(snapshot["identities"] == {n: identities.get(n) for n in bound}
             and all(n in identities for n in bound), "node missing or replaced")
    _require(all(n in workers for n in selected), "application node no longer schedulable")
    _require(snapshot["domains"] == {n: workers[n] for n in selected}
             and len({workers[n]["host"] for n in selected}) == target, "placement domains changed")


def plan(call, target, pool, budget, previous=None):
    """Prefer new zones, then workers, without moving previously selected seats."""
    required = _required(target, pool, budget)
    inventory = _inventory(call)
    controls, identities, workers = inventory
    selected = []
    if previous is not None:
        _require(target >= previous["target"], "implicit downsizing is forbidden")
        _require(pool == previous["pool"], "change the connection pool separately")
        _check(previous, inventory, expanding=True)
        selected.extend(previous["nodes"])

    while len(selected) < target:
        hosts = {workers[n]["host"] for n in selected}
        zones = {workers[n]["zone"] for n in selected}
        candidates = [n for n, d in workers.items() if d["host"] not in hosts]
        _require(candidates, "not enough Ready schedulable Linux nodes with distinct hostnames")

        def rank(name):
            zone = workers[name]["zone"]
            return (not zone or zone in zones, not zone, name in controls, name)

        selected.append(min(candidates, key=rank))
    return {"target": target, "pool": pool, "budget": budget, "required": required,
            "nodes": selected, "controlPlane": controls,
            "identities": {n: identities[n] for n in sorted(set(selected) | set(controls))},
            "domains": {n: workers[n] for n in selected}}


def recheck(call, plan):
    """Refuse stale plans instead of silently substituting another machine."""
    _check(plan, _inventory(call))


def place(manifest, plan):
    """Constrain both P1 workloads; retain P1's unmodified rollback manifest."""
    result = deepcopy(manifest)
    deployments = [item for item in result["items"] if item["kind"] == "Deployment"]
    _require(len(deployments) == 2 and {d["metadata"]["labels"][COMPONENT] for d in deployments}
             == {"rest", "functions"}, "expected P1 application pair")
    for deployment in deployments:
        spec = deployment["spec"]
        spec["replicas"] = plan["target"]
        pod = spec["template"]["spec"]
        # A metadata.name field selector takes one value. OR the node terms.
        terms = [{"matchFields": [{"key": "metadata.name", "operator": "In", "values": [n]}]}
                 for n in plan["nodes"]]
        pod["affinity"] = {"nodeAffinity": {"requiredDuringSchedulingIgnoredDuringExecution":
                                            {"nodeSelectorTerms": terms}}}
        # Count only pods in this revision. The old generation remains live
        # during maxSurge updates and must not distort the new distribution.
        pod["topologySpreadConstraints"] = [{
            "topologyKey": HOST, "minDomains": plan["target"], "maxSkew": 1,
            "nodeAffinityPolicy": "Honor", "nodeTaintsPolicy": "Honor",
            "whenUnsatisfiable": "DoNotSchedule", "matchLabelKeys": ["pod-template-hash"],
            "labelSelector": deepcopy(spec["selector"]),
        }]
    return result


def verify(call, name, plan):
    """Verify a completed rollout, excluding old pods already being drained."""
    recheck(call, plan)
    selector = f"{INSTANCE}={name},{MANAGER}=supabase-manager"
    running = {"rest": [], "functions": []}
    for pod in _items(call, "pods", "-l", selector):
        meta = pod["metadata"]
        labels = meta["labels"]
        component = labels.get(COMPONENT)
        if meta.get("deletionTimestamp") or component not in running:
            continue
        _require(labels.get(INSTANCE) == name and labels.get(MANAGER) == "supabase-manager"
                 and pod["status"].get("phase") == "Running" and _ready(pod),
                 "application pod not Ready")
        running[component].append(pod["spec"]["nodeName"])
    for component, names in running.items():
        _require(sorted(names) == sorted(plan["nodes"]), component + " placement differs from plan")

def preserve_release(call, manifest, bindings):
    """Keep a code release from silently undoing an existing P2 placement."""
    if not any(bindings):
        return manifest
    _require(len(bindings) == 2 and bindings[0] == bindings[1], "incomplete placement; resume evolution first")
    plan = json.loads(bindings[0])["plan"]
    recheck(call, plan)
    for deployment in manifest["items"]:
        if deployment["kind"] != "Deployment":
            continue
        spec = deployment["spec"]
        _require(spec["replicas"] == plan["target"], "specify the current P2 replica counts")
        if deployment["metadata"]["labels"][COMPONENT] == "rest":
            env = spec["template"]["spec"]["containers"][0]["env"]
            _require([v["value"] for v in env if v["name"] == "PGRST_DB_POOL"] == [str(plan["pool"])],
                     "unexpected P2 connection pool")
    result = place(manifest, plan)
    for dep in result["items"]:
        if dep["kind"] == "Deployment":
            dep["metadata"] = dict(dep["metadata"], annotations={PLACEMENT: bindings[0]})
            dep["spec"]["template"]["spec"]["containers"][0]["lifecycle"] = DRAIN
    return result

def node_get(call,address,port,path,*,timeout,limit):
    """One bounded request from the node to an already verified Pod IP."""
    import http.client
    transport=getattr(call,"node_http",None)
    if transport is None:
        conn=http.client.HTTPConnection(address,port,timeout=timeout)
        try:
            conn.request("GET",path,headers={"Connection":"close"})
            reply=conn.getresponse()
            status=reply.status
            raw=reply.read(limit+1)
        finally:
            conn.close()
    else:
        status,raw=transport(address,port,path,timeout,limit)
    if status!=200 or not isinstance(raw,bytes) or len(raw)>limit:
        raise ValueError("invalid or oversized node HTTP response")
    return raw
