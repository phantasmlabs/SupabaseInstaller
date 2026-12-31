"""Opt-in V3 deployment and synchronous failover. Install an isolated Supabase database and application tier on existing K3s nodes."""
import argparse
import base64
from contextlib import contextmanager
import ipaddress
import json
import os
from pathlib import Path
import re
import secrets
import sys
sys.path.insert(0,str(Path(__file__).resolve().parent))
import checkpoint
import compute
from compute import require
from elastic_host import create
import elastic_pg as pg
import elastic_services as services
import release
import workloads
import v3_sync


def encode(data):
    return {k:base64.b64encode(v).decode() for k,v in data.items()}


def plan(call,args,*,storage=None):
    single=getattr(args,"single",False)
    require(single==(args.database_node==args.application_node),"only --single permits colocated application and database")
    require(not single or not getattr(args,"replica_node",None),"single cannot include replicas")
    require(re.fullmatch(r"https://[a-zA-Z0-9.-]+(:[0-9]+)?",args.project_origin),"HTTPS project origin required")
    config=services.options(args)
    require(config.get("shared"),"shared object storage required")
    if storage is None:
        storage=services.shared_files(args.s3_files)
    config["ca"]="ca.crt" in storage
    # Preserve identity equality for existing path-style deployments.
    endpoint=base64.b64decode(storage.get("GLOBAL_S3_ENDPOINT",""))
    oss=re.fullmatch(rb"https://s3\.oss-([a-z0-9-]+)-internal\.aliyuncs\.com",endpoint)
    if oss:
        require(oss[1]==base64.b64decode(storage["REGION"]),"OSS S3 region mismatch")
        require(b"." not in base64.b64decode(storage["GLOBAL_S3_BUCKET"]),"invalid OSS bucket")
        config["ossVirtualHost"]=True
    workloads.render(args.namespace,args.name,args.name+"-api",args.functions_dir)
    def get(ref):
        return json.loads(call("get",ref,"-o","json"))
    cluster=get("namespace/kube-system")["metadata"]["uid"]
    require(cluster==args.authorize_cluster,"cluster identity mismatch")
    ns=get("namespace/"+args.namespace)["metadata"]["uid"]
    nodes={n["name"]:n for n in compute.nodes.discover(call)}
    peers=getattr(args,"replica_node",None) or []
    readers=getattr(args,"reader_node",None) or []
    policy=getattr(args,"read_policy",None)
    require(not policy or readers,"read policy requires reader nodes")
    require(not readers or (len(peers)==2 and len(readers)<=5 and
            len(set(readers+peers+[args.database_node,args.application_node]))==len(readers)+4),
            "use one to five independent reader nodes in synchronous HA")
    if peers:
        require(len(peers)==2 and len(set(peers+[args.database_node,args.application_node]))==4,
                "HA requires two distinct additional database nodes")
    def pin(name):
        n=nodes.get(name)
        require(n and n["ready"] and n["schedulable"],"node unavailable or cordoned")
        if peers or single:
            require(n.get("ip") and ipaddress.ip_address(n["ip"]).version==4,"private node IPv4 required")
            return dict(name=name,uid=n["uid"],ip=n["ip"])
        return dict(name=name,uid=n["uid"])
    db,app=pin(args.database_node),pin(args.application_node)
    node=get("node/"+app["name"])
    require(node["metadata"]["uid"]==app["uid"],"application node replaced")
    cidr=ipaddress.ip_network(node["spec"]["podCIDR"])
    require(cidr.is_private and cidr.prefixlen>0,"private application Pod CIDR required")
    layout=dict(cluster=cluster,namespaceUID=ns,db=db,app=app,cidr=str(cidr),
                config=config,origin=args.project_origin)
    if single:
        layout["single"]=True
    if peers:
        layout["replicas"]=[pin(peer) for peer in peers]
        require(cidr.version==4 and len({n["ip"] for n in [app,db,*layout["replicas"]]})==4,
                "HA requires independent IPv4 nodes")
        layout["replicationHBA"]=v3_sync.hba(call,layout)
    if readers:
        import v3_reads
        layout["readers"]=[]
        ips={n["ip"] for n in [db,app,*layout["replicas"]]}
        networks=[cidr,ipaddress.ip_network(get("node/"+db["name"])["spec"]["podCIDR"])]
        networks.extend(ipaddress.ip_network(line.split()[3]) for line in layout["replicationHBA"])
        for name in readers:
            reader=pin(name)
            obj=get("node/"+name)
            network=ipaddress.ip_network(obj["spec"]["podCIDR"])
            require(reader["ip"] not in ips and obj["metadata"]["uid"]==reader["uid"]
                    and network.version==4 and network.is_private and network.prefixlen>0
                    and not any(network.overlaps(n) for n in networks),"invalid reader binding")
            ips.add(reader["ip"])
            networks.append(network)
            layout["readers"].append(dict(reader,cidr=str(network)))
        layout["readPolicy"]=v3_reads.policy(policy)
    return layout


def prepare(call,ref,owner,path,node):
    # A completed one-shot pod authorizes first boot only. The database itself
    # cannot recreate its host directory or bootstrap after losing PGDATA.
    cmd="""cd /store
test -z "$(ls -A)"
printf '%s' "$OWNER" > owner
touch first
chmod 700 .
chown 100:101 owner first .
"""
    spec=dict(restartPolicy="Never",nodeName=node,automountServiceAccountToken=False,
        volumes=[dict(name="data",hostPath=dict(path=str(path),type="DirectoryOrCreate"))],
        containers=[dict(name="prepare",image=pg.IMAGE,imagePullPolicy="Never",command=["sh","-ec",cmd],
            securityContext=dict(runAsUser=0,allowPrivilegeEscalation=False,capabilities={"drop":["ALL"],"add":["CHOWN"]}),
            env=[dict(name="OWNER",value=owner)],volumeMounts=[dict(name="data",mountPath="/store")])])
    create(call,"Pod",ref,owner,spec=spec)
    call("wait","pod/"+ref,"--for=jsonpath={.status.phase}=Succeeded","--timeout=60s",timeout=70)


def client_rules(layout):
    # Allow only the local pool and exporter plus the application's Realtime role.
    return (["local replication sbi_stream trust"] if layout.get("replicas") or layout.get("single") else [])+["local all postgres,supabase_admin trust",
         "host postgres authenticator,supabase_auth_admin,supabase_storage_admin 127.0.0.1/32 scram-sha-256",
         "hostssl postgres v3_monitor 127.0.0.1/32 scram-sha-256",
         "hostssl postgres supabase_admin "+layout["cidr"]+" scram-sha-256"]


def read_rules(layout):
    if not layout.get("readers"):
        return []
    import v3_reads
    return v3_reads.hba(layout)


def fast_stop(pod):
    # The pinned Postgres image already stops with SIGINT (fast shutdown).
    # Stop accepting new clients and exit the stateless collector on SIGTERM.
    # Never shorten the database's grace period or bypass shutdown proof.
    for container in pod["containers"]:
        if container["name"]=="pgbouncer":
            container["lifecycle"]=dict(preStop={"exec":{"command":["sh","-ec","kill -INT 1"]}})
        elif container["name"]=="db-metrics":
            container["command"][2]="process.once('SIGTERM',()=>process.exit(0))\n"+container["command"][2]


def compact_mixed(pod, layout):
    # The same candidate becomes the writer in-place. Keep A and other profiles unchanged.
    if (layout.get("starterRole") == "mixed" and layout.get("compactMixed") is True
            and pod["nodeName"] == layout["replicas"][0]["name"]):
        db = pod["containers"][0]
        # Size the generated candidate and the rebuilt writer alike. Never
        # cap PostgreSQL or overwrite an explicit allocation.
        if db["resources"] == dict(requests=dict(cpu="500m", memory="512Mi")):
            db["resources"]["requests"]["memory"] = "320Mi"
        for option in ("shared_buffers=48MB", "work_mem=1MB", "maintenance_work_mem=32MB",
                       "autovacuum_work_mem=16MB", "jit=off", "max_parallel_workers_per_gather=0"):
            db["command"].extend(["-c", option])
        return True
    return False


def writer_clients(layout, node):
    # The singleton Realtime client follows the elected mixed writer. Restrict
    # its TLS rule to that one host's pinned Pod network, including on restart.
    if layout.get("starterRole")=="mixed" and node!=layout["db"]["name"]:
        peer,=layout["replicas"]
        rule,=layout["replicationHBA"]
        network=ipaddress.ip_network(rule.split()[3])
        require(node==peer["name"] and network.version==4 and network.is_private and network.prefixlen>0
                and not network.overlaps(ipaddress.ip_network(layout["cidr"]))
                and rule==f"hostssl replication sbi_stream {network} scram-sha-256",
                "unverified mixed Realtime network")
        layout=dict(layout,cidr=str(network))
    return client_rules(layout)


def attach_writer(pod,record,data):
    """Recreate the original private pool and telemetry on the elected writer."""
    import v3_metrics,v3_pool
    db=pod["containers"][0]
    rules,=[e for e in db["env"] if e["name"]=="RULES"]
    replication=[r for r in rules["value"].splitlines() if r.startswith("hostssl replication sbi_stream ")]
    require(len(set(replication))==(1 if record["identity"].get("starterRole") else 2),"missing replication networks")
    rules["value"]="\n".join(writer_clients(record["identity"],pod["nodeName"])+replication+read_rules(record["identity"]))
    db["command"].extend(["-c","max_connections=100","-c","wal_sender_timeout=2s","-c","wal_keep_size=256MB"])
    compact = compact_mixed(pod,record["identity"])
    require({"monitor.password","stats.password","pool.ini","pool.users"}<=data.keys(),"missing pool or monitoring keys")
    v3_pool.attach(pod,record["name"],record["namespace"],data)
    v3_metrics.attach(pod,record["name"],record["namespace"],data)
    fast_stop(pod)
    if compact:
        # The private exporter runs two fixed queries. Avoid JIT code and
        # oversized V8 nursery pages without changing its sampling interval.
        exporter, = [c for c in pod["containers"] if c["name"] == "db-metrics"]
        exporter["command"][1:1] = ["--jitless", "--max-semi-space-size=1"]


def database(call,args,journal,record):
    import v3_pool, v3_metrics, v3_apps
    name,ns,owner,layout=args.name,args.namespace,record["operation"],record["identity"]
    ref=name+"-pg"
    keys=ref+"-keys"
    path=pg.ROOT/owner
    node=layout["db"]["name"]
    if not record.get("prepared"):
        prepare(call,ref+"-init",owner,path,node)
        record["prepared"]=True
        journal.write(record)
    raw=call("get","secret/"+keys,"--ignore-not-found","-o","json")
    if raw:
        obj=json.loads(raw)
        require(obj["metadata"]["annotations"][pg.OWNER]==owner and obj["immutable"] and
                obj["metadata"]["uid"]==record.get("keysUID",obj["metadata"]["uid"]),"database secret replaced")
        data={k:base64.b64decode(v,validate=True) for k,v in obj["data"].items()}
    else:
        require("keysUID" not in record,"restore missing database secret")
        host=ref+"."+ns+".svc.cluster.local"
        data=pg.inputs(host,True)
        v3_apps.issue_certificate(data,host)
        # PgBouncer ignores Storage's startup option. Preserve it on every backend.
        data["roles.sql"]+=b"\nALTER ROLE supabase_storage_admin SET search_path TO storage,public,extensions;\n"
        if layout.get("replicas") or layout.get("single"):
            v3_sync.bootstrap(data)
        if layout.get("readers") or layout.get("single"):
            import v3_reads
            v3_reads.bootstrap(data)
    pod=pg.database_pod(node,owner,path,keys,True,data)
    db=pod["containers"][0]
    hba=client_rules(layout)+layout.get("replicationHBA",[])+read_rules(layout)
    db["env"].append(dict(name="V3_HBA",value="\n".join(hba)))
    boot,launch=pg.SUPABASE_BOOT.rsplit("exec postgres ",1)
    db["command"][2]=boot+"""printf '%s\\n' "$V3_HBA" > /tmp/v3-hba
exec postgres """+launch.rstrip()+" -c hba_file=/tmp/v3-hba -c max_connections=100"
    if layout.get("replicas") or layout.get("single"):
        import core_pg
        db["command"][2]=db["command"][2].replace("exec postgres ",
            "if test -e /store/v3-frozen; then grep -E '^(local |hostssl replication )' /tmp/v3-hba > /tmp/blocked && mv /tmp/blocked /tmp/v3-hba || exit 1; fi\nexec postgres ")
        # The migration server also answers on /tmp, before the stream role exists.
        db["readinessProbe"]["exec"]["command"]=["sh","-ec",
            "test ! -e /store/first && test -s /store/data/PG_VERSION && pg_isready -h /tmp -U postgres"]
        if layout.get("single"):
            # An online expansion persists its HBA across pod restarts, even mid-freeze.
            db["command"][2]=db["command"][2].replace("if test -e /store/v3-frozen",
                "if test -f /store/v3-rules; then cp /store/v3-rules /tmp/v3-hba; fi\nif test -e /store/v3-frozen")
        else:
            db["command"][2]+=" -c 'synchronous_standby_names="+core_pg.SYNC+"'"
        db["command"][2]+=" -c synchronous_commit=on -c wal_sender_timeout=2s -c wal_keep_size=256MB"
    v3_pool.attach(pod,name,ns,data)
    v3_metrics.attach(pod,name,ns,data)
    if layout.get("replicas") or layout.get("single"):
        fast_stop(pod)
    create(call,"Secret",keys,owner,immutable=True,data=encode(data))
    if not record.get("keysUID"):
        record["keysUID"]=json.loads(call("get","secret/"+keys,"-o","json"))["metadata"]["uid"]
        journal.write(record)
    labels={"sbi-v3-database":owner}
    ports=[dict(name=key,port=p,targetPort=p) for key,p in (("postgres",5432),("pool",6432),("metrics",9187))]
    create(call,"Service",ref,owner,spec=dict(selector=labels,ports=ports))
    create(call,"Deployment",ref,owner,spec=dict(replicas=1,strategy=dict(type="Recreate"),
        selector=dict(matchLabels=labels),template=dict(metadata=dict(labels=labels),spec=pod)))
    call("rollout","status","deployment/"+ref,"--timeout=180s")
    return data


def ha_rest_rollout(spec,record):
    # After fencing, an existing keep-alive client can still be attached to
    # the old REST Pod. Retire it after the replacement passes /ready for 1s.
    # Retain the original deployment spec on journal replay.
    if "restMinReadySeconds" in record:
        delay=record["restMinReadySeconds"]
        require(type(delay) is int and delay==1 and spec["minReadySeconds"]==5,
                "unexpected HA REST readiness budget")
        spec["minReadySeconds"]=delay
    app,=spec["template"]["spec"]["containers"]
    for probe in ("startupProbe","readinessProbe"):
        app[probe].update(periodSeconds=1,timeoutSeconds=1)


def install(call,args,journal,*,lab_aliases=False):
    import v3_apps,v3_metrics,v3_pool
    storage=services.shared_files(args.s3_files)
    identity=plan(call,args,storage=storage)
    ns,name=args.namespace,args.name
    record=journal.read()
    if not record:
        record=dict(operation=secrets.token_hex(16),identity=identity,name=name,namespace=ns)
        if identity.get("readPolicy", {}).get("eventualTables"):
            import v3_route
            record["initialRestPool"] = v3_pool.POOL_SIZES["authenticator"]
            v3_route.pin_proxy(record)
        if identity.get("replicas"):
            record["cluster"]=identity["cluster"]
            record["restMinReadySeconds"]=1
        journal.write(record)
    state=record.get("database",{}).get("failover",{})
    require(not record.get("evolution") or record["evolution"]["phase"]=="cancelled","use evolve for an evolving project")
    require(not record.get("migration"),"migration in progress")
    require(not state.get("generation") and state.get("phase","watch")=="watch","cannot reinstall a retired or transitioning writer")
    require((record["identity"],record["name"],record["namespace"])==(identity,name,ns),"deployment identity changed")
    if record.get("installed") and identity.get("replicas"):
        require("singleBinding" in record and "receiverUIDs" in record and
                (not identity.get("readers") or {"readerKeysUID","readRouteUID"}<=record.keys()),
                "verify legacy installation inventory with bind-runtime first")
    owner=record["operation"]
    node=identity["app"]["name"]
    create(call,"Secret",name+"-s3",owner,immutable=True,data=storage)
    data=database(call,args,journal,record)
    if identity.get("replicas"):
        v3_sync.setup(call,record,journal,data)
    aliases=[]
    if lab_aliases:
        address=json.loads(call("get","service/"+name+"-pg","-o","json"))["spec"]["clusterIP"]
        aliases=[dict(ip=address,hostnames=[name+"-pg."+ns+".svc.cluster.local"]),
                 dict(ip="192.0.2.10",hostnames=["login.example.com"])]
    v3_metrics.install(call,name,ns,owner,create,node,aliases)
    client=dict(PGRST_DB_URI=data["PGRST_DB_URI"].replace(b":5432/",b":6432/"),
                PGRST_JWT_SECRET=data["PGRST_JWT_SECRET"])
    client["pg-ca.crt"]=data["ca.crt"]
    create(call,"Secret",name+"-api",owner,immutable=True,data=encode(client))
    for item in workloads.render(ns,name,name+"-api",args.functions_dir)["items"]:
        if item["kind"]=="Deployment":
            spec=item["spec"]["template"]["spec"]
            spec["nodeName"]=node
            if aliases:
                spec["hostAliases"]=aliases
            if item["metadata"]["name"]==name+"-rest":
                v3_pool.configure_writer(item["spec"],record)
                if identity.get("replicas"):
                    ha_rest_rollout(item["spec"],record)
                spec["containers"][0]["env"]+=workloads._env(PGRST_DB_PREPARED_STATEMENTS="false",PGRST_DB_CHANNEL_ENABLED="false")
        create(call,item["kind"],item["metadata"]["name"],owner,
               **{k:item[k] for k in ("spec","immutable","data") if k in item})
    v3_apps.install(call,name,ns,owner,args.project_origin,identity["config"],data,create,node,aliases)
    for role in ("rest","functions"):
        call("rollout","status","deployment/"+name+"-"+role,"--timeout=180s")
    v3_metrics.wait_ready(call,name)
    if identity.get("readers"):
        import v3_reads
        v3_reads.install(call,record,data)
    if identity.get("single") or identity.get("replicas"):
        import v3_evolve
        proof=v3_evolve.source_binding(call,record)
        require(record.setdefault("singleBinding",proof)==proof,"writer or service replaced")
        if identity.get("replicas"):
            refs=record["database"]["failover"]["receiverNames"]
            peers={ref:v3_evolve._get(call,record,"deployment/"+ref)["metadata"]["uid"] for ref in refs}
            require(record.setdefault("receiverUIDs",peers)==peers,"receiver replaced")
            if identity.get("readers"):
                ro=v3_evolve._get(call,record,"secret/"+name+"-ro-keys")
                require(ro["immutable"] and record.setdefault("readerKeysUID",ro["metadata"]["uid"])==
                        ro["metadata"]["uid"],"reader secret replaced")
                route=v3_evolve._get(call,record,"deployment/"+name+"-read")
                require(record.setdefault("readRouteUID",route["metadata"]["uid"])==route["metadata"]["uid"],
                        "read router replaced")
    if identity.get("replicas") or identity.get("single"):
        record["installed"]=True
        journal.write(record)
    return dict(stage="ready",**identity)


def reconcile(call,journal,transport=None):
    import core_failover,v3_evolve
    if isinstance(journal,v3_evolve.Target):
        require("pairedController" not in journal.root.read(),"use paired controller for this journal")
    record=journal.read()
    require(record and record.get("installed") and record["identity"].get("replicas"),
            "completed V3 HA installation required")
    if record.get("migration"):
        import v3_move
        return v3_move.step(call,journal)
    return core_failover.Controller(call,record,journal,transport).tick()


READER_POLL_SECONDS=2


def reader_client(cli,project):
    target=getattr(cli,"kube_target",None)
    if target:
        try:
            import compute_reads
        except ModuleNotFoundError as error:
            if error.name!="compute_reads":
                raise
        else:
            if hasattr(compute_reads,"reader_routes"):
                return compute_reads.wrap(*target,cli,reader=project)
    return cli


def reader_loop(stop,clients,journal,state,root):
    import core_failover,v3_reads
    with checkpoint.locked(state/"readers") as readers:
        while not stop.is_set():
            try:
                with checkpoint.controller_tick(root):
                    record=journal.read()
                    call=core_failover.available_api(clients,record["cluster"])
                    readers_tick(call,record,readers)
            except checkpoint.RuntimeBusy:
                pass
            except (RuntimeError,ValueError,KeyError,IndexError,TypeError,OSError) as error:
                print("readers blocked",type(error).__name__,flush=True)
            stop.wait(READER_POLL_SECONDS)


def readers_tick(call,record,readers):
    import v3_reads
    require(record.get("installed") and record["identity"].get("readers"),"readers not configured")
    ns=json.loads(call("get","namespace/"+record["namespace"],"-o","json"))
    require(ns["metadata"]["uid"]==record["identity"]["namespaceUID"],"namespace replaced")
    return v3_reads.tick(call,record,readers)


@contextmanager
def controller_home(state):
    """Keep client-go discovery data out of the journal, including on older units."""
    previous=os.environ.get("HOME")
    if not previous or Path(previous).resolve()!=state.resolve():
        yield
        return
    import tempfile
    with tempfile.TemporaryDirectory(prefix="sbi-watch-") as home:
        os.environ["HOME"]=home
        try:
            yield
        finally:
            os.environ["HOME"]=previous


def watch(argv):
    import core_fence,core_failover,time
    p=argparse.ArgumentParser(description="Run one V3 HA controller per journal",allow_abbrev=False)
    p.add_argument("--state",required=True,type=Path)
    p.add_argument("--authorize-cluster",required=True)
    p.add_argument("--kubeconfig",required=True,action="append")
    p.add_argument("--management",type=Path)
    p.add_argument("--initialize-pair",action="store_true",help="Bind a completed mixed HA project to a replicated controller journal and exit")
    args=p.parse_args(argv)
    require(args.state.is_absolute(),"absolute --state directory required")
    transport=core_fence.management(args.management) if args.management else None
    def authorized(root):
        import runtime_topology
        runtime_topology.controller_source(root,args.authorize_cluster)
    lease=(checkpoint.locked(args.state,reader_journal=True) if args.initialize_pair
           else checkpoint.controller(args.state,validate=authorized))
    with controller_home(args.state),lease as journal:
        import v3_evolve
        root=journal
        if args.initialize_pair:
            authorized(root.read())
        journal=v3_evolve.active(root)
        record=journal.read()
        require(record and record.get("installed") and record.get("cluster")==args.authorize_cluster
                and record["identity"].get("replicas"),"wrong cluster or incomplete HA installation")
        clients=[release.kubectl(k,record["namespace"]) for k in args.kubeconfig]
        if args.initialize_pair or "pairedController" in root.read():
            import starter_controller as pair
            require(len(clients)==1,"use one local control plane per paired controller")
            if args.initialize_pair:
                print(json.dumps(pair.initialize(clients[0],root,journal)))
                return
            binding=root.read()["pairedController"]
            require(binding and binding["operation"]==record["operation"],"incomplete controller binding")
            with checkpoint.controller_tick(root):
                pair.activate(clients[0],binding,journal.read())
            return pair.watch(pair.Member(clients[0],binding,record["identity"]["db"]["name"],journal),
                              transport,root=root)
        import threading
        stop=threading.Event()
        watcher=None
        if record["identity"].get("readers"):
            observers=[reader_client(c,record["name"]) for c in clients]
            watcher=threading.Thread(target=reader_loop,args=(stop,observers,journal,args.state,root),daemon=True)
            watcher.start()
        try:
            while True:
                before=journal.read()["database"]["failover"]["phase"]
                try:
                    with checkpoint.controller_tick(root):
                        call=clients[0] if len(clients)==1 else core_failover.available_api(clients,args.authorize_cluster)
                        phase=reconcile(call,journal,transport)
                    print(phase,flush=True)
                    if before!=phase and phase not in ("watch","returning"):
                        continue
                except checkpoint.RuntimeBusy:
                    pass
                except (RuntimeError,ValueError,KeyError,IndexError,TypeError,OSError) as exc:
                    reason=str(exc) if type(exc) is ValueError else type(exc).__name__
                    print("blocked",before,reason,flush=True)
                time.sleep(.5)
        finally:
            stop.set()
            if watcher:
                watcher.join()



def main():
    os.umask(0o077)
    if sys.argv[1:2]==["bind-runtime"]:
        import runtime_baseline
        return runtime_baseline.main(sys.argv[2:])
    if sys.argv[1:2]==["drill"]:
        import v3_joint_drill
        raise SystemExit(v3_joint_drill.main(sys.argv[2:]))
    if sys.argv[1:2]==["docker-drill"]:
        import v3_docker_drill
        raise SystemExit(v3_docker_drill.main(sys.argv[2:]))
    if sys.argv[1:2]==["control"]:
        import v3_control
        raise SystemExit(v3_control.main(sys.argv[2:]))
    if sys.argv[1:2]==["joint"]:
        import v3_joint
        raise SystemExit(v3_joint.main(sys.argv[2:]))
    if sys.argv[1:2]==["recovery"]:
        import v3_recovery
        return v3_recovery.main(sys.argv[2:])
    if sys.argv[1:2]==["controller-peer"]:
        import starter_controller
        return starter_controller.peer(sys.argv[2:])
    if sys.argv[1:2]==["watch"]:
        return watch(sys.argv[2:])
    if sys.argv[1:2]==["migrate"]:
        import v3_move
        return v3_move.main(sys.argv[2:])
    if sys.argv[1:2] in (["resume"],["rollback"]):
        import v3_evolve
        return v3_evolve.recover(sys.argv[1:])
    import v3_profile
    p=argparse.ArgumentParser(description=__doc__,epilog="Use --profile /path/project.json instead of project flags. "
        "For interrupted evolution use resume or rollback with --state --authorize-cluster --kubeconfig. "
        "Run v3 watch --help for automatic failover and v3 recovery --help or v3 control --help or v3 joint --help for backups.",allow_abbrev=False)
    p.add_argument("action",choices=("plan","install","preview","evolve"))
    p.add_argument("--single",action="store_true")
    for flag in ("kubeconfig","authorize-cluster","namespace","name","database-node","application-node","project-origin"):
        p.add_argument("--"+flag,required=True)
    p.add_argument("--reader-node",action="append",help="one to five optional dedicated read nodes")
    p.add_argument("--read-policy",type=json.loads,help="JSON read thresholds and eventualTables. An empty or omitted table list keeps reads on the primary and pauses reader scaling.")
    p.add_argument("--replica-node",action="append",help="supply twice for synchronous HA")
    p.add_argument("--state",type=Path)
    p.add_argument("--s3-files",type=Path,required=True)
    p.add_argument("--functions-dir",type=Path)
    p.add_argument("--social-site-origin")
    p.add_argument("--allow-signup",action="store_true")
    p.add_argument("--manual-linking",action="store_true")
    args=p.parse_args(v3_profile.expand(sys.argv[1:]))
    args.init_supabase=True
    call=release.kubectl(args.kubeconfig,args.namespace)
    if args.action=="plan":
        print(json.dumps(plan(call,args)))
        return
    require(args.state and args.state.is_absolute(),"absolute --state directory required")
    with checkpoint.locked(args.state,reader_journal=True) as journal:
        if args.action=="install":
            print(json.dumps(install(call,args,journal)))
        else:
            import v3_evolve
            print(json.dumps(v3_evolve.run(call,args,journal,preview=args.action=="preview")))


if __name__=="__main__":
    try:
        main()
    except (ValueError,KeyError,TypeError,OSError,RuntimeError) as exc:
        sys.exit("V3 stopped: "+(str(exc) if type(exc) is ValueError else type(exc).__name__))
