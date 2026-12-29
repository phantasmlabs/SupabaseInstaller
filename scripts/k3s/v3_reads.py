"""Elastic, disposable hot standbys. No election, node deletion or primary mutation."""
import base64
import ipaddress
import json
import math
import re
import secrets
import time
from urllib.parse import urlsplit

import compute
from compute import require
import core_pg
import elastic_host
import elastic_pg
import v3_pool


def policy(overrides=None):
    settings=dict(upRps=100,downRps=20,upSamples=2,downSamples=5,cooldown=60,maxLagBytes=1048576)
    if overrides is not None:
        require(isinstance(overrides,dict) and overrides.keys()<=settings.keys()|{"eventualTables"},"invalid read policy")
        settings.update({k:v for k,v in overrides.items() if k!="eventualTables"})
    require(all(type(x) is int and 0<=x<=2**40 for x in settings.values())
            and settings["upRps"]>settings["downRps"]
            and min(settings["upSamples"],settings["downSamples"])>=2
            and settings["cooldown"]>0,"unsafe read policy")
    if overrides is not None and "eventualTables" in overrides:
        tables=overrides["eventualTables"]
        require(type(tables) is list and len(tables)<=64 and all(
            type(t) is str and re.fullmatch("[a-z][a-z0-9_]{0,62}",t)
            and not set(t.split("_")) & {"auth","users","orders","order","balances","balance","wallet","wallets",
                                         "rpc","assets","payments","sessions","tokens","pg","sbi"}
            for t in tables) and len(set(tables))==len(tables),"unsafe eventual read tables")
        settings["eventualTables"]=sorted(tables)
    return settings


def bootstrap(data):
    require("reader.pass" not in data,"reader credentials already initialized")
    password=secrets.token_hex(32).encode()
    verifier=core_pg.verifier(password,secrets.token_bytes(16))
    data["reader.pass"]=b"*:*:*:sbi_read_stream:"+password+b"\n"
    data["roles.sql"]+=(
        f"\nCREATE ROLE sbi_read_stream LOGIN REPLICATION NOSUPERUSER PASSWORD '{verifier}';\n").encode()


def hba(layout):
    peers=layout["readers"]
    require(1<=len(peers)<=5,"one to five read nodes required")
    nodes=[layout["app"],layout["db"],*layout["replicas"],*peers]
    for key in ("ip","uid","name"):
        require(len({n[key] for n in nodes})==len(nodes),"read nodes must be dedicated")
    networks=[ipaddress.ip_network(layout["cidr"])]
    rules=[]
    for peer in peers:
        network=ipaddress.ip_network(peer["cidr"])
        require(network.version==4 and network.is_private and network.prefixlen>0
                and not any(network.overlaps(n) for n in networks),"invalid reader Pod CIDR")
        networks.append(network)
        rules.append(f"hostssl replication sbi_read_stream {network} scram-sha-256")
    return rules


def install(call,record,data):
    import v3_route
    name=record["name"]
    user=urlsplit(data["PGRST_DB_URI"].decode()).username
    users=[r for r in data["pool.users"].splitlines() if r.startswith(b'"authenticator" ')]
    require(user=="authenticator" and len(users)==1,"missing read pool identity")
    config=data["pool.ini"].split(b"[users]")[0].replace(
        b"listen_addr = 0.0.0.0",b"listen_addr = 127.0.0.1").replace(
        b"pool_mode = session",b"pool_mode = transaction").replace(
        b"stats_users = v3_stats",b"")
    require(b"listen_addr = 127.0.0.1" in config and b"pool_mode = transaction" in config,
            "invalid read pool settings")
    keys={"ca":data["ca.crt"],"pass":data["reader.pass"],"sodium":data["sodium"],
          "pool.users":users[0]+b"\n","pool.ini":config,
          "server.crt":data["server.crt"],"server.key":data["server.key"]}
    elastic_host.create(call,"Secret",name+"-ro-keys",record["operation"],immutable=True,
                        data={k:base64.b64encode(v).decode() for k,v in keys.items()})
    v3_route.install(call,record)


def manifest(record,member,address):
    import v3_route
    name=record["name"]
    stream=member["name"]
    host=name+"-pg."+record["namespace"]+".svc.cluster.local"
    source=(f"host={host} hostaddr={ipaddress.ip_address(address)} port=5432 user=sbi_read_stream "
            f"application_name={stream} sslmode=verify-full sslrootcert=/replica/ca passfile=/tmp/pass")
    labels={"sbi-read":stream}
    secret=name+"-ro-keys"
    def volume(key,items):
        return dict(name=key,secret=dict(secretName=secret,items=[dict(key=k,path=k) for k in items]))
    store=dict(name="data",mountPath="/store")
    env=[dict(name="OWNER",value=record["operation"])]
    image=elastic_pg.reviewed_image(record)
    prepare=dict(name="prepare",image=image,imagePullPolicy="Never",
                 command=["sh","-ec",core_pg.INIT],volumeMounts=[store],env=env,
                 securityContext=dict(runAsUser=0,allowPrivilegeEscalation=False,
                     capabilities={"drop":["ALL"],"add":["CHOWN","FOWNER","DAC_OVERRIDE"]}))
    boot=core_pg.BASE_BACKUP+r"""
test -f data/standby.signal
test "$(LC_ALL=C pg_controldata data | awk '/Database system identifier/ {print $NF}')" = "$SYSTEM_ID"
printf '%s\n' 'local all postgres,supabase_admin trust' 'host postgres authenticator 127.0.0.1/32 scram-sha-256' > /tmp/read-hba
exec postgres -D data -k /tmp -c listen_addresses=127.0.0.1 -c ssl=off -c max_connections=100 \
 -c config_file=/etc/postgresql/postgresql.conf -c data_directory=/store/data -c hba_file=/tmp/read-hba \
 -c default_transaction_read_only=on -c hot_standby=on -c wal_receiver_timeout=5s
"""
    def security(uid,gid):
        return dict(runAsUser=uid,runAsGroup=gid,runAsNonRoot=True,allowPrivilegeEscalation=False,
                    capabilities={"drop":["ALL"]})
    db=dict(name="postgres",image=image,imagePullPolicy="Never",
            command=["sh","-ec",boot],securityContext=security(100,101),
            env=env+[dict(name="SOURCE",value=source),
                     dict(name="SYSTEM_ID",value=record["database"]["replication"]["identity"]["system"])],
            resources=dict(requests=dict(cpu="250m",memory="256Mi")),
            volumeMounts=[store,dict(name="replica",mountPath="/replica",readOnly=True)],
            readinessProbe={"exec":{"command":["sh","-ec",
                'test "$(psql -XAtq -h /tmp -U postgres -c "SELECT pg_is_in_recovery()")" = t']},
                "periodSeconds":2,"timeoutSeconds":2})
    pool=dict(name="pgbouncer",image=v3_pool.IMAGE,imagePullPolicy="Never",
              command=["/usr/bin/pgbouncer","/pool/pool.ini"],
              securityContext=dict(**security(70,70),readOnlyRootFilesystem=True),
              resources=dict(requests=dict(cpu="50m",memory="32Mi")),
              volumeMounts=[dict(name="pool",mountPath="/pool",readOnly=True)])
    pod=dict(nodeName=member["node"]["name"],automountServiceAccountToken=False,enableServiceLinks=False,
             initContainers=[prepare],containers=[db,pool],
             volumes=[dict(name="data",emptyDir={}),volume("replica",["pass","ca","sodium"]),
                      volume("pool",["pool.ini","pool.users","server.crt","server.key"])])
    v3_route.attach(pod,record)
    return dict(replicas=1,strategy=dict(type="Recreate"),selector=dict(matchLabels=labels),
                template=dict(metadata=dict(labels=labels),spec=pod))


def demand(state,observed,settings,now):
    """Return +1, -1 or 0. A reset or missing sample cannot satisfy a window."""
    count=observed["requests"]
    require(type(count) is int and count>=0 and math.isfinite(now),"invalid read counter")
    previous=state.get("sample")
    state["sample"]=dict(epoch=observed["epoch"],count=count,time=now)
    n=len(state["members"])
    if (not previous or previous["epoch"]!=observed["epoch"] or count<previous["count"]
            or not 0<now-previous["time"]<=60):
        state.update(high=0,low=0,rps=None)
        return 0
    rps=(count-previous["count"])/(now-previous["time"])
    state["rps"]=round(rps,3)
    if now<state.get("after",0) or any(m["phase"]!="active" for m in state["members"]):
        state.update(high=0,low=0)
        return 0
    high=rps>=settings["upRps"]*max(1,n)
    low=n and not observed["active"] and rps<=settings["downRps"]*max(1,n-1)
    state.update(high=state["high"]+1 if high else 0,low=state["low"]+1 if low else 0)
    if state["high"]>=settings["upSamples"]:
        return 1
    return -1 if state["low"]>=settings["downSamples"] else 0


def _deployment(call,record,member,address,enable):
    """CAS against an exact owned deployment. Stopped slots have no Pod or volume."""
    ref="deployment/"+member["name"]
    owner=record["operation"]
    spec=manifest(record,member,address)
    if not member.get("uid"):
        require(enable,"reader has no pinned UID")
        elastic_host.create(call,"Deployment",member["name"],owner,spec=spec)
    obj=json.loads(call("get",ref,"-o","json"))
    meta=obj["metadata"]
    count=obj["spec"]["replicas"]
    require(meta["annotations"][elastic_host.OWNER]==owner and not meta.get("deletionTimestamp")
            and member.get("uid",meta["uid"])==meta["uid"] and count in (0,1)
            and elastic_host.matches(obj["spec"],dict(spec,replicas=count)),
            "reader binding changed")
    member["uid"]=meta["uid"]
    if count!=int(enable):
        call("scale",ref,"--replicas="+str(int(enable)),"--resource-version="+meta["resourceVersion"])


def reader_pods(call,names):
    """One fresh list per check. Never select arbitrarily from duplicate Pods."""
    groups={name:[] for name in names}
    selector="sbi-read in ("+",".join(groups)+")"
    pods=json.loads(call("get","pods","-l",selector,"-o","json",timeout=4))["items"]
    for pod in pods:
        name=pod["metadata"]["labels"]["sbi-read"]
        groups[name].append(pod)
    return {name:pods[0] for name,pods in groups.items() if len(pods)==1}


def _admit(record,member,address,pods,objects):
    """Bind the exact Pod to its pinned Deployment through the owning ReplicaSet."""
    name=member["name"]
    try:
        pod=pods[name]
        require(not pod["metadata"].get("deletionTimestamp")
                and pod["spec"]["nodeName"]==member["node"]["name"],"reader moved")
        rs=compute.nodes._owner(pod,"ReplicaSet")
        dep,=[item for item in objects if item["kind"]=="Deployment" and item["metadata"]["name"]==name]
        replica,=[item for item in objects if item["kind"]=="ReplicaSet" and item["metadata"]["name"]==rs["name"]]
        owner=compute.nodes._owner(replica,"Deployment")
        require(dep["metadata"]["name"]==owner["name"]==name
                and replica["metadata"]["name"]==rs["name"] and replica["metadata"]["uid"]==rs["uid"]
                and dep["metadata"]["uid"]==owner["uid"]==member["uid"]
                and dep["metadata"]["annotations"][elastic_host.OWNER]==record["operation"]
                and not any(o["metadata"].get("deletionTimestamp") for o in (replica,dep))
                and elastic_host.matches(dep["spec"],manifest(record,member,address)),
                "unexpected reader owner")
        return pod["metadata"]["uid"]
    except (LookupError,ValueError,TypeError,RuntimeError,OSError):
        return None


def _candidates(call,record,members,address):
    if not members:
        return {}
    try:
        pods=reader_pods(call,[m["name"] for m in members])
        refs=[]
        for name,pod in pods.items():
            try:
                rs=compute.nodes._owner(pod,"ReplicaSet")["name"]
                if re.fullmatch(r"[a-z0-9][a-z0-9.-]*",rs):
                    refs.extend(["deployment/"+name,"replicaset/"+rs])
            except (LookupError,ValueError,TypeError):
                continue
        if not refs:
            return {}
        objects=json.loads(call("get",*refs,"--ignore-not-found","-o","json",timeout=4))["items"]
        return {m["name"]:uid for m in members if (uid:=_admit(record,m,address,pods,objects))}
    except (LookupError,ValueError,TypeError,RuntimeError,OSError):
        return {}


def tick(call,record,journal):
    import v3_route
    layout=record["identity"]
    settings=policy(layout["readPolicy"])
    hba(layout)
    failover=record["database"]["failover"]
    generation=failover["generation"]
    stable=(failover["phase"]=="watch" and not failover.get("failures") and not failover.get("suspected")
            and not record.get("migration") and bool(settings.get("eventualTables")))
    name=record["name"]
    owner=record["operation"]
    state=journal.read() or dict(operation=owner,members=[],slots={},high=0,low=0)
    require(state["operation"]==owner,"reader journal belongs to another project")
    members=state["members"]
    slots={f"{name}-ro-{i}":node for i,node in enumerate(layout["readers"],1)}
    require(len(set(m["name"] for m in members))==len(members) and
            all(slots.get(m["name"])==m["node"] for m in members),"invalid reader slots")
    svc=json.loads(call("get","service/"+name+"-pg","-o","json"))
    require(svc["metadata"]["uid"]==failover["serviceUID"] and
            not svc["metadata"].get("deletionTimestamp") and failover["selector"] and
            svc["spec"]["selector"]==failover["selector"] and svc["metadata"]["annotations"][elastic_host.OWNER]==owner,"writer service replaced")
    address=svc["spec"]["clusterIP"]
    available={n["name"]:n for n in compute.nodes.discover(call)} if stable else {}
    def pinned(node):
        actual=available.get(node["name"])
        return actual and compute.pin(actual)==compute.pin(node) and actual["ready"]
    eligible=[]
    for m in members:
        if (m["generation"]!=generation or
                (m["phase"]=="starting" and time.time()-m.get("created",0)>300)):
            if m["phase"]!="stopping" and m.get("uid"):
                m["phase"]="draining"
        if stable and pinned(m["node"]) and m["phase"] in ("starting","active") and m.get("uid"):
            eligible.append(m)
    candidates=_candidates(call,record,eligible,address)
    observed=v3_route.sample(call,record,candidates,max_lag_bytes=settings["maxLagBytes"])
    require(set(observed["healthy"])<=set(candidates),"unexpected read target")
    now=time.time()
    state["healthy"]=observed["healthy"]
    for m in members:
        if m["name"] in state["healthy"]:
            m["phase"]="active"
    direction=demand(state,observed,settings,now)
    if not stable:
        state.pop("sample",None)
        state.update(high=0,low=0)
        journal.write(state)
        return state
    if any(m["phase"]=="active" and m["name"] not in state["healthy"] for m in members):
        direction=0
        state.update(high=0,low=0)
    if direction>0:
        for ref,node in slots.items():
            if (not any(m["name"]==ref for m in members) and pinned(node)
                    and available[node["name"]]["schedulable"]):
                member=dict(name=ref,node=node,generation=generation,phase="starting",created=now)
                if ref in state["slots"]:
                    member["uid"]=state["slots"][ref]
                members.append(member)
                break
    if direction<0:
        target=next((m for m in members if m["name"] not in state["healthy"]),members[-1])
        target["phase"]="draining"
        # Persist drain intent before withdrawing the route on the next sample.
        state.update(after=now+settings["cooldown"],high=0,low=0)
        journal.write(state)
        return state
    journal.write(state)
    for m in list(members):
        ref=m["name"]
        if m["phase"]=="active":
            continue
        require(pinned(m["node"]),"reader node replaced or unavailable")
        if m["phase"]=="starting":
            _deployment(call,record,m,address,True)
            if ref not in state["slots"]:
                state["slots"][ref]=m["uid"]
            if m["generation"]!=generation:
                m["phase"]="draining"
        elif m["phase"] in ("draining","stopping"):
            require(ref not in candidates,"reader not withdrawn")
            _deployment(call,record,m,address,False)
            m["phase"]="stopping"
            if not json.loads(call("get","pods","-l","sbi-read="+ref,"-o","json"))["items"]:
                members.remove(m)
        else:
            raise ValueError("unknown reader state")
        state.update(after=now+settings["cooldown"],high=0,low=0)
        journal.write(state)
    return state
