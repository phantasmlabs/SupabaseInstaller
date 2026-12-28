"""Mixed-node Auth and Storage share one immutable configuration and writer per project."""
import base64
import ipaddress
import topology
from copy import deepcopy
import json

import core_pg
import elastic_services
from compute import require
from elastic_host import OWNER
import v3_pool

# Requests are for steady use. Reserve the limits in the mixed-node admission policy.
LIMITS = {"auth": (48, 50, 128), "storage": (96, 75, 192)}
POOL = {"auth": "GOTRUE_DB_MAX_POOL_SIZE", "storage": "DATABASE_MAX_CONNECTIONS"}
S3 = ("GLOBAL_S3_ENDPOINT", "GLOBAL_S3_BUCKET", "REGION", "AWS_ACCESS_KEY_ID", "AWS_SECRET_ACCESS_KEY")


def owned(call, record, kind, name):
    obj = json.loads(call("get", kind+"/"+name, "-o", "json"))
    meta = obj["metadata"]
    require(meta["name"] == name and meta["namespace"] == record["namespace"] and meta["uid"]
            and meta["annotations"][OWNER] == record["operation"] and not meta.get("deletionTimestamp"),
            "application or database resource replaced")
    return obj


def _nodes(record):
    layout = record["identity"]
    return [layout["app"]["name"], layout["replicas"][0]["name"]]


def _affinity(record, role):
    # Deny co-location even if one node is cordoned. Never place on the witness.
    terms = [dict(matchFields=[dict(key="metadata.name", operator="In", values=[name])])
             for name in _nodes(record)]
    label = {"sbi-v3-app": record["name"]+"-"+role}
    separate = dict(labelSelector=dict(matchLabels=label), topologyKey="kubernetes.io/hostname")
    return dict(nodeAffinity=dict(requiredDuringSchedulingIgnoredDuringExecution=dict(
                    nodeSelectorTerms=terms)),
                podAntiAffinity=dict(requiredDuringSchedulingIgnoredDuringExecution=[separate]))


def check_placement(record, obj, role):
    spec = obj["spec"]
    pod = spec["template"]["spec"]
    if spec["replicas"] == 1:
        require(pod.get("nodeName") == _nodes(record)[0] and not pod.get("affinity"),
                "unexpected single application seat")
    else:
        require(spec["replicas"] == 2 and "nodeName" not in pod and pod.get("affinity") == _affinity(record, role),
                "unexpected mixed application seats")


def _writer(call, record):
    import starter_evolve
    layout = record["identity"]
    db = record["database"]
    state = db["failover"]
    require(layout.get("starterRole") == "mixed" and layout["db"] == layout["app"]
            and layout["config"].get("shared") and db["replication"].get("synchronous")
            and state["phase"] == "watch" and not state.get("failures") and not record.get("migration"),
            "stable synchronous mixed pair required")
    starter_evolve.guard(call, layout, record["operation"], allow_pair=True)
    route = owned(call, record, "service", record["name"]+"-pg")
    writer = owned(call, record, "deployment", state["primary"])
    require(route["metadata"]["uid"] == state["serviceUID"] and route["spec"]["selector"] == state["selector"]
            and writer["metadata"]["uid"] == state["uid"]
            and writer["spec"]["template"]["spec"]["nodeName"] == state["anchor"]["name"]
            and state["anchor"]["name"] in _nodes(record), "writer binding changed")
    query = """SELECT NOT pg_is_in_recovery() AND current_setting('fsync')='on'
        AND current_setting('full_page_writes')='on'
        AND current_setting('synchronous_commit') IN ('on','remote_apply')
        AND current_setting('synchronous_standby_names')='""" + core_pg.SYNC + """'
        AND EXISTS (SELECT FROM pg_stat_replication JOIN pg_stat_ssl USING(pid) WHERE ssl AND usename='sbi_stream'
                    AND state='streaming' AND sync_state IN ('sync','quorum'))"""
    require(core_pg.sql(call, state["primary"], "supabase_admin", query) == "t", "synchronous peer unavailable")


def _inspect(call, record, role):
    import v3_apps
    name = record["name"]
    ref = name+"-"+role
    labels = {"sbi-v3-app": ref}
    obj = owned(call, record, "deployment", ref)
    check_placement(record, obj, role)
    svc = owned(call, record, "service", ref)["spec"]
    spec = obj["spec"]
    pod = spec["template"]["spec"]
    require(svc["selector"] == labels == spec["selector"]["matchLabels"] and not spec.get("paused")
            and not svc.get("publishNotReadyAddresses") and not pod.get("initContainers")
            and not pod.get("hostNetwork") and not pod.get("nodeSelector"), "application routing changed")
    container, = pod["containers"]
    env = {e["name"]:e for e in container["env"]}
    require(container["name"] == role and len(env) == len(container["env"])
            and container["readinessProbe"]["httpGet"]["port"] == elastic_services.PORTS[role],
            "unverified application readiness")
    def secret(resource):
        obj = owned(call, record, "secret", resource)
        require(obj.get("immutable") is True, "mutable shared configuration")
        return obj["data"]

    def binding(var, resource, key):
        value = env[var]["valueFrom"]["secretKeyRef"]
        require(value["name"] == resource and value["key"] == key and not value.get("optional"),
                "application credential binding changed")

    keys = ref+"-keys"
    data = secret(keys)
    binding("GOTRUE_DB_DATABASE_URL" if role == "auth" else "DATABASE_URL", keys, role+"URI")
    binding("GOTRUE_JWT_SECRET" if role == "auth" else "AUTH_JWT_SECRET", keys, "PGRST_JWT_SECRET")
    uri = base64.b64decode(data[role+"URI"], validate=True)
    host = name+"-pg."+record["namespace"]+".svc.cluster.local"
    require(uri == v3_apps._pool_uri(role, uri, host) and data["ca.crt"] and data["PGRST_JWT_SECRET"],
            "unverified writer pool")
    if role == "storage":
        require(env["STORAGE_BACKEND"]["value"] == "s3", "shared object storage required")
        s3 = secret(name+"-s3")
        for field in S3:
            binding(field, name+"-s3", field)
            require(s3[field], "missing shared storage credential")
    budget = v3_pool.POOL_SIZES["supabase_"+role+"_admin"]
    require(0 < int(env[POOL[role]]["value"]) * spec["replicas"] <= budget, "unsafe database pool size")
    # Do not intervene while key rotation is in its temporary bridge phase.
    # Both replicas inherit a single revision on the unchanged Deployment.
    jwt_var, jwt_field = ("GOTRUE_JWT_KEYS", "jwtKeys") if role == "auth" else ("JWT_JWKS", "jwtJwks")
    revision = None
    if jwt_var in env:
        revision = env[jwt_var]["valueFrom"]["secretKeyRef"]["name"]
        binding(jwt_var, revision, jwt_field)
        require(revision.startswith(name+"-jwt-") and secret(revision)[jwt_field], "unverified JWT revision")
    return obj, (data["PGRST_JWT_SECRET"], data["ca.crt"], revision)


def _desired(record, spec, role, dual):
    if (spec["replicas"] == 2) == dual:
        return spec
    result = deepcopy(spec)
    pod = result["template"]["spec"]
    container, = pod["containers"]
    result["replicas"] = 2 if dual else 1
    if dual:
        pod.pop("nodeName")
        pod["affinity"] = _affinity(record, role)
        memory, cpu, limit = LIMITS[role]
        container["resources"] = dict(requests=dict(cpu=f"{cpu}m",memory=f"{memory}Mi"),
                                      limits=dict(memory=f"{limit}Mi"))
        # The original A pod stays until B is ready. One updated pod at a time.
        result["strategy"] = dict(type="RollingUpdate", rollingUpdate=dict(maxSurge=0, maxUnavailable=1))
    else:
        pod.pop("affinity")
        pod["nodeName"] = _nodes(record)[0]
        container["resources"] = dict(requests=dict(cpu="150m",memory="256Mi"))
        result["strategy"] = dict(type="RollingUpdate", rollingUpdate=dict(maxSurge=1, maxUnavailable=0))
    entry, = [e for e in container["env"] if e["name"] == POOL[role]]
    entry["value"] = str(v3_pool.POOL_SIZES["supabase_"+role+"_admin"] // result["replicas"])
    return result


def _patch(call, record, obj, spec):
    meta = obj["metadata"]
    ops = [dict(op="test", path="/metadata/uid", value=meta["uid"]),
           dict(op="test", path="/metadata/annotations/"+OWNER.replace("/", "~1"), value=record["operation"]),
           dict(op="test", path="/spec", value=obj["spec"]),
           dict(op="replace", path="/spec", value=spec)]
    if "resourceVersion" in meta:
        ops.insert(1,dict(op="test",path="/metadata/resourceVersion",value=meta["resourceVersion"]))
    call("patch", "deployment/"+meta["name"], "--type=json", "--patch-file=/dev/stdin", body=json.dumps(ops).encode())


def _endpoint(call,record,role,address):
    ref=address["targetRef"]
    name=record["name"]+"-"+role
    require(role in LIMITS and ref["kind"]=="Pod" and ref["namespace"]==record["namespace"]
            and ref["name"].startswith(name+"-") and ref["uid"],"unexpected service endpoint")
    host=address["nodeName"]
    seat,=[n for n in [record["identity"]["app"],*record["identity"]["replicas"]] if n["name"]==host]
    node=json.loads(call("get","node/"+host,"-o","json"))
    pod=json.loads(call("get","pod/"+ref["name"],"-o","json"))
    m=pod["metadata"]
    ip=ipaddress.IPv4Address(address["ip"])
    network=ipaddress.IPv4Network(node["spec"]["podCIDR"])
    c,=pod["spec"]["containers"]
    status,=pod["status"]["containerStatuses"]
    require(node["metadata"]["uid"]==seat["uid"] and not node["metadata"].get("deletionTimestamp")
            and topology._ready(node) and network.prefixlen>0 and network.is_private and ip in network
            and not (ip.is_loopback or ip.is_link_local or ip.is_unspecified or ip.is_multicast)
            and m["name"]==ref["name"] and m["namespace"]==ref["namespace"] and m["uid"]==ref["uid"]
            and not m.get("deletionTimestamp") and m["labels"]["sbi-v3-app"]==name
            and pod["spec"]["nodeName"]==host and not pod["spec"].get("hostNetwork")
            and pod["status"]["hostIP"]==seat["ip"] and pod["status"]["podIP"]==str(ip)
            and topology._ready(pod) and c["name"]==status["name"]==role and status["ready"]
            and status["containerID"] and status["state"]["running"]["startedAt"],"application endpoint identity changed")
    return str(ip),status["containerID"],status["state"]["running"]["startedAt"]


def _healthy(call, record, role, dual):
    ref = record["name"]+"-"+role
    call("rollout", "status", "deployment/"+ref, "--timeout=120s", timeout=135)
    expected = set(_nodes(record)[:2 if dual else 1])
    def endpoints():
        subsets=json.loads(call("get","endpoints/"+ref,"-o","json")).get("subsets",[])
        return sorted((a for s in subsets for a in s.get("addresses",[])),key=lambda a:a["nodeName"])
    def ready():
        addresses=endpoints()
        if len(addresses) != len(expected) or {a.get("nodeName") for a in addresses} != expected:
            return False
        pins=[_endpoint(call,record,role,a) for a in addresses]
        require(len({pin[0] for pin in pins})==len(expected),"duplicate application address")
        # The API proxy retains idle sockets and conflicts with Worker admission.
        for ip,_,_ in pins:
            topology.node_get(call,ip,elastic_services.PORTS[role],"/health" if role=="auth" else "/status",
                              timeout=6,limit=65536)
        require(addresses==endpoints() and pins==[_endpoint(call,record,role,a) for a in addresses],
                "application restarted or route changed during probe")
        return True
    core_pg.wait(ready)


def stable(obj,role):
    import topology
    spec,meta,status=obj["spec"],obj["metadata"],obj["status"]
    count=spec["replicas"]
    require(meta["resourceVersion"] and not meta.get("ownerReferences") and topology.AUTOSCALE not in meta["annotations"],
            "conflicting application controller")
    require(status.get("observedGeneration")==meta["generation"] and
            all(status.get(k)==count for k in ("replicas","availableReplicas","readyReplicas","updatedReplicas")),
            "application rollout pending")
    c,=spec["template"]["spec"]["containers"]
    memory,cpu,limit=LIMITS[role]
    expected = (dict(requests=dict(cpu=f"{cpu}m",memory=f"{memory}Mi"),limits=dict(memory=f"{limit}Mi"))
                if count==2 else dict(requests=dict(cpu="150m",memory="256Mi")))
    pool,=[e["value"] for e in c["env"] if e["name"]==POOL[role]]
    rolling = dict(type="RollingUpdate",rollingUpdate=dict(maxSurge=0 if count==2 else 1,
                                                           maxUnavailable=1 if count==2 else 0))
    require((spec["strategy"]==rolling or count==1 and spec["strategy"]==dict(type="Recreate"))
            and c["resources"]==expected and int(pool)*count==v3_pool.POOL_SIZES["supabase_"+role+"_admin"],
            "custom resource or pool policy")


def reconcile(call, record, roles, *, bound=None, guard=None):
    """Called under the project placement lock after resource admission, with the active HA record."""
    roles = set(roles)
    require(roles <= LIMITS.keys(), "invalid dual application")
    _writer(call, record)
    observed = {role:_inspect(call, record, role) for role in LIMITS}
    require(observed["auth"][1] == observed["storage"][1], "JWT or database CA mismatch")
    # Preflight the entire batch before changing either service. Never let
    # the background capacity policy invalidate a Worker receipt.
    for role,(obj,_) in observed.items():
        require((obj["spec"]["replicas"]==2)==(role in roles)
                or topology.WORKER_RELEASE not in obj["metadata"]["annotations"],
                "Worker-managed placement requires a signed change")
    def verify():
        guard()
        _writer(call,record)
        for name in LIMITS:
            live,identity=_inspect(call,record,name)
            require((live["metadata"]["uid"],live["spec"])==bound[name] and identity==observed[name][1],
                    "application changed during placement")
            stable(live,name)
            observed[name]=(live,identity)
    # Release capacity before growing. Roll back only a revision we actually wrote.
    for role in sorted(LIMITS, key=lambda role: role in roles):
        obj = observed[role][0]
        dual = role in roles
        spec = _desired(record, obj["spec"], role, dual)
        if spec == obj["spec"]:
            continue
        if bound is not None:
            verify()
            obj=observed[role][0]
        _patch(call, record, obj, spec)
        try:
            _healthy(call, record, role, dual)
        except Exception as exc:
            if bound is not None:
                if isinstance(exc,ValueError):
                    raise
                guard()
                _writer(call,record)
            live = owned(call, record, "deployment", obj["metadata"]["name"])
            require(live["metadata"]["uid"] == obj["metadata"]["uid"] and live["spec"] == spec,
                    "deployment changed, refusing to overwrite")
            _patch(call, record, live, obj["spec"])
            _healthy(call, record, role, not dual)
            raise
        if bound is not None:
            bound[role]=(obj["metadata"]["uid"],spec)
            verify()
        else:
            _writer(call,record)
    return sorted(roles)
