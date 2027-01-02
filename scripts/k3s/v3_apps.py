"""Independent V3 application Pods. Only shared object storage is supported."""
import base64
import re
import subprocess
import tempfile
from pathlib import Path
from urllib.parse import urlsplit

import elastic_services as services
from v3_pool import POOL_SIZES

CA = "/etc/sbi-db/ca.crt"
# v2.102.3 honors DB_SSL for its Repo but the self-hosted CDC seed has its
# own hardcoded setting. Change only the writable container overlay. A new
# image layout or unexpected seed fails closed before running migrations.
REALTIME_BOOT = r'''
seed=/app/lib/realtime-2.102.3/priv/repo/seeds.exs
sed -i 's/"ssl_enforced" => false/"ssl_enforced" => true/' "$seed"
grep -q '"ssl_enforced" => true' "$seed"
exec /usr/bin/tini -s -g -- /app/run.sh /app/bin/server
'''


def issue_certificate(data, host):
    """Postgrex rejects a self-signed leaf. Discard the issuer key at provisioning."""
    if not re.fullmatch(r"[a-z0-9.-]+",host):
        raise ValueError("invalid database DNS")
    with tempfile.TemporaryDirectory() as tmp:
        root = Path(tmp)
        def openssl(*args):
            subprocess.run(["openssl",*args],check=True,cwd=root,stderr=subprocess.DEVNULL)
        openssl("req","-new","-x509","-nodes","-newkey","rsa:3072","-days","366",
                "-keyout","ca.key","-out","ca.crt","-subj","/CN=sbi-db-ca",
                "-addext","basicConstraints=critical,CA:TRUE","-addext","keyUsage=critical,keyCertSign")
        openssl("req","-new","-nodes","-newkey","rsa:3072","-subj","/CN=sbi-db",
                "-keyout","server.key","-out","server.csr")
        (root/"ext").write_text("basicConstraints=critical,CA:FALSE\n"
                                "extendedKeyUsage=serverAuth\nsubjectAltName=DNS:"+host+"\n")
        openssl("x509","-req","-in","server.csr","-CA","ca.crt","-CAkey","ca.key","-CAcreateserial",
                "-days","365","-out","server.crt","-extfile","ext")
        for key in ("server.key","server.crt","ca.crt"):
            data[key]=(root/key).read_bytes()


def _pool_uri(role, raw, host):
    parsed = urlsplit(raw.decode())
    user = "supabase_"+role+"_admin"
    if (parsed.username != user or not re.fullmatch("[a-f0-9]{64}", parsed.password or "")
            or parsed.path != "/postgres"):
        raise ValueError("invalid application database binding")
    # Storage also opens URI-only connections during startup, outside Knex.
    query = "?sslmode=verify-full&sslrootcert="+CA
    return f"postgres://{user}:{parsed.password}@{host}:6432/postgres{query}".encode()


def install(call, name, namespace, owner, origin, config, data, create, node, aliases):
    if not config.get("shared"):
        raise ValueError("independent applications require shared storage")
    host = f"{name}-pg.{namespace}.svc.cluster.local"
    template = dict(containers=[{}],volumes=[])
    services.attach(template,"db-input",name,origin,config,restoring=True)
    for app in template["containers"]:
        role = app["name"]
        ref = name+"-"+role
        secret = ref+"-keys"
        values = {"ca.crt":data["ca.crt"]}
        for env in app["env"]:
            key = env.get("valueFrom",{}).get("secretKeyRef")
            if key and key["name"]=="db-input":
                key["name"] = secret
                values[key["key"]] = data[key["key"]]
            if env["name"]=="DB_HOST":
                env["value"] = host
            if role=="storage" and env["name"]=="GLOBAL_S3_FORCE_PATH_STYLE" and config.get("ossVirtualHost"):
                env["value"] = "false"
        if role=="realtime":
            app["command"]=["sh","-ec",REALTIME_BOOT]
            app["env"].extend(dict(name=k,value=v) for k,v in
                              dict(DB_SSL="true",DB_SSL_CA_CERT=CA,DB_IP_VERSION="ipv4").items())
        else:
            values[role+"URI"] = _pool_uri(role,values[role+"URI"],host)
            limit = POOL_SIZES["supabase_"+role+"_admin"]
            variable = "GOTRUE_DB_MAX_POOL_SIZE" if role=="auth" else "DATABASE_MAX_CONNECTIONS"
            app["env"].append(dict(name=variable,value=str(limit)))
            if role=="storage":
                app["env"].append(dict(name="DATABASE_SSL_ROOT_CERT",valueFrom=dict(
                    secretKeyRef=dict(name=secret,key="ca.crt"))))
        volumes = list(template["volumes"]) if role=="storage" else []
        volumes.append(dict(name="db-ca",secret=dict(secretName=secret,
                        items=[dict(key="ca.crt",path="ca.crt")])))
        app.setdefault("volumeMounts",[]).append(dict(name="db-ca",mountPath="/etc/sbi-db",readOnly=True))
        pod = dict(automountServiceAccountToken=False,enableServiceLinks=False,
                   containers=[app],volumes=volumes)
        if node:
            pod["nodeName"] = node
        if aliases:
            pod["hostAliases"] = aliases
        labels = {"sbi-v3-app":ref}
        create(call,"Secret",secret,owner,immutable=True,
               data={k:base64.b64encode(v).decode() for k,v in values.items()})
        port = services.PORTS[role]
        create(call,"Service",ref,owner,spec=dict(selector=labels,ports=[dict(port=port,targetPort=port)]))
        create(call,"Deployment",ref,owner,spec=dict(replicas=1,strategy=dict(type="Recreate"),
               selector=dict(matchLabels=labels),template=dict(metadata=dict(labels=labels),spec=pod)))
    for role in services.PORTS:
        call("rollout","status","deployment/"+name+"-"+role,"--timeout=180s")


def probe_edits(role,layout,pod):
    patch=[]
    # A newly connected REST process should enter rotation as soon as
    # /ready passes. Preserve the 150 s startup budget and liveness policy.
    if role == "rest" and layout.get("starterRole") == "mixed":
        for i, container in enumerate(pod.get("containers", [])):
            if container.get("name") != "rest":
                continue
            for probe, path, failures, seconds, threshold in (
                    ("startupProbe", "/live", 30, 1, 150),
                    ("readinessProbe", "/ready", 2, 2, 2)):
                cfg = container.get(probe, {})
                http = cfg.get("httpGet", {})
                if (http.get("path"), http.get("port"), cfg.get("periodSeconds"),
                        cfg.get("failureThreshold")) != (path, 3001, 5, failures):
                    continue
                prefix = f"/spec/template/spec/containers/{i}/{probe}"
                patch.append(dict(op="replace", path=prefix+"/periodSeconds", value=seconds))
                if failures != threshold:
                    patch.append(dict(op="replace", path=prefix+"/failureThreshold", value=threshold))
    return patch


def _rest_surge_hint(call, record, obj, seats):
    """Prefer retiring the old peer after a surge on the anchor. Never evict."""
    import capacity
    import compute_nodes
    import topology
    spec = obj["spec"]
    template = spec["template"]["spec"]
    if (record["identity"].get("starterRole") != "mixed" or len(seats) != 2
            or spec.get("replicas") != 2 or spec.get("strategy") != dict(
                type="RollingUpdate", rollingUpdate=dict(maxSurge=1, maxUnavailable=0))):
        return
    spread, = template["topologySpreadConstraints"]
    if (spread.get("matchLabelKeys") != ["pod-template-hash"] or spread.get("minDomains") != 2
            or spread.get("whenUnsatisfiable") != "DoNotSchedule"):
        return
    peer = seats[1]
    node, = [n for n in topology._items(call, "nodes") if n["metadata"]["uid"] == peer["uid"]]
    available = capacity._quantity(node["status"]["allocatable"]["memory"], "memory")
    # Namespace-local running containers alone suffice to prove a shortfall.
    # Do not infer admission from this lower bound or change any requests.
    pods = topology._items(call, "pods", "--field-selector=spec.nodeName="+peer["name"])
    def memory(container):
        return capacity._quantity(container.get("resources", {}).get("requests", {}).get("memory", "0"), "memory")
    used = sum(memory(c) for p in pods if p["status"]["phase"] == "Running"
               and p["spec"]["nodeName"] == peer["name"] for c in p["spec"]["containers"])
    rest, = template["containers"]
    if rest["name"] == "rest" and 0 <= available-used < memory(rest):
        compute_nodes.prefer_removal(call, record["namespace"], record["name"],
                                     {peer["name"]: peer["uid"]}, rest_rollout=obj["metadata"])


def reconnect(controller):
    """Discard sockets to the retired writer once per term, without replaying requests."""
    import json
    from compute import require
    key="supabase-manager.io/writer"
    from concurrent.futures import ThreadPoolExecutor
    def refresh(role):
        if (role == "realtime" and controller.record["identity"].get("starterRole") == "mixed"
                and controller.record.get("database", {}).get("failover", {}).get("leader")):
            if controller.record.get("realtimePair"):
                import realtime_election
                return realtime_election.reconnect(controller)
            import v3_relocate
            return v3_relocate.realtime(controller)
        ref="deployment/"+controller.record["name"]+"-"+role
        obj=controller.owned(ref)
        template=obj["spec"]["template"]
        verify_seats = None
        app = controller.record["identity"]["app"]
        pod = template["spec"]
        if (role in ("auth", "storage") and controller.record["identity"].get("starterRole") == "mixed"
                and ("nodeName" not in pod or obj["spec"].get("replicas",1) != 1)):
            import v3_dual
            v3_dual.check_placement(controller.record, obj, role)
        elif role == "rest" and "nodeName" not in pod and controller.record["identity"].get("starterRole"):
            # Project placement replaces nodeName with an ordered list of pinned seats.
            import compute_nodes
            seats = json.loads(obj["metadata"]["annotations"].get("supabase-manager.io/project-placement","[]"))
            def verify_seats():
                live = {n["name"]:n for n in compute_nodes.discover(controller.call)}
                terms = [dict(matchFields=[dict(key="metadata.name",operator="In",values=[n["name"]])])
                         for n in seats]
                require(len(seats)>=2 and seats[0]==app and
                        all(n=={k:live[n["name"]][k] for k in ("name","ip","uid")} for n in seats) and
                        pod.get("affinity")==dict(nodeAffinity=dict(requiredDuringSchedulingIgnoredDuringExecution=
                            dict(nodeSelectorTerms=terms))), "unexpected managed REST binding")
            verify_seats()
        else:
            require(pod["nodeName"]==app["name"], "unexpected application binding")
        annotations=template["metadata"].get("annotations",{})
        if annotations.get(key)==controller.next:
            return
        if verify_seats:
            try:
                _rest_surge_hint(controller.call, controller.record, obj, seats)
            except (ValueError, RuntimeError, KeyError, TypeError, subprocess.SubprocessError):
                # A stale or unavailable hint must not block the existing
                # writer CAS. Revalidate the placement before proceeding.
                verify_seats()
        # Test the exact resource version, preserving unrelated annotations and changes.
        patch=[dict(op="test",path="/metadata/resourceVersion",value=obj["metadata"]["resourceVersion"]),
               dict(op="add",path="/spec/template/metadata/annotations",value={**annotations,key:controller.next})]
        patch.extend(probe_edits(role,controller.record["identity"],pod))
        # A mixed REST Deployment can publish several readiness changes as
        # the writer moves. Retain the exact CAS even during these updates.
        # Never adopt a new generation, even if the template looks identical.
        attempts = 4 if role=="rest" else 2
        original = obj["metadata"]
        previous_status = obj.get("status")
        def stable(meta):
            return {k:v for k,v in meta.items() if k not in ("resourceVersion","managedFields")}
        for attempt in range(attempts):
            try:
                controller.call("patch",ref,"--type=json","-p",json.dumps(patch))
                return
            except (ValueError, RuntimeError):
                if attempt+1==attempts or not original.get("uid") or not original.get("generation"):
                    raise
                if verify_seats:
                    verify_seats()
                fresh = controller.owned(ref)
                meta = fresh["metadata"]
                version = meta.get("resourceVersion")
                if (not version or version==patch[0]["value"] or meta.get("deletionTimestamp")
                        or stable(meta)!=stable(original) or fresh["spec"]!=obj["spec"]):
                    raise
                if attempt and (not fresh.get("status") or fresh["status"]==previous_status):
                    raise
                previous_status = fresh.get("status")
                patch[0]["value"] = version
    with ThreadPoolExecutor(4) as workers:
        return list(workers.map(refresh,("rest","auth","storage","realtime")))[-1]


def wait_tenant(call,name,*,consecutive=1):
    """After reconnect, TCP readiness can precede a usable tenant CDC session."""
    import ipaddress
    import json
    import core_pg
    svc=json.loads(call("get","service/"+name+"-realtime","-o","json"))
    ip=str(ipaddress.IPv4Address(svc["spec"]["clusterIP"]))
    wait_peer(call,name,ip,consecutive=consecutive)


def wait_peer(call,name,ip,*,consecutive=1):
    import core_pg
    import ipaddress
    ip=str(ipaddress.IPv4Address(ip))
    probe="""fetch('http://'+process.argv[1]+':4000/api/tenants/realtime-dev/health',{
      headers:{Authorization:'Bearer '+process.env.ANON_KEY},signal:AbortSignal.timeout(2500)
    }).then(async r=>console.log(r.ok && (await r.json()).data.healthy))
      .catch(()=>console.log(false))"""
    # A new worker can briefly respond before the tenant reconnects to CDC.
    # Repeat only the read-only health endpoint, never a session refresh or write.
    streak=0
    def ready():
        nonlocal streak
        try:
            healthy=call("exec","deployment/"+name+"-storage","-c","storage","--","node","-e",
                        probe,ip,timeout=6).strip()==b"true"
        except (ValueError,RuntimeError,TimeoutError):
            healthy=False
        streak=streak+1 if healthy else 0
        return streak>=consecutive
    core_pg.wait(ready)
