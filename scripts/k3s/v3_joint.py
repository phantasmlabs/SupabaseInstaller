"""Offline operator command for a coordinated V3 backup or an isolated restore."""
import argparse
import checkpoint
import hashlib
import hmac
import json
import os
from pathlib import Path
import re
import shutil
import sys
import tarfile
import tempfile

from compute import require, unique
import core_pg
import release
import v3_archive
import v3_joint_assets as assets
import v3_joint_objects as objects
import v3_recovery as recovery
import v3_restore

FORMAT = "sbi-v3-joint-1"
FILE = re.compile(r"credentials\.enc|manager\.enc|object-[0-9]+-[0-9]+|set-[0-9a-f]{16}/(?:catalog/checkpoint\.json|archive\.json|base\.tar\.gz|wal/[0-9A-F]{24})")


def query(a,events=False):
    # Only a local, independently approved read-only SQL expression. The
    # archive never supplies SQL, even when its signature is valid.
    refs = "'[]'::json"
    if a.references:
        data = assets.private(a.references).read_bytes()
        require(hashlib.sha256(data).hexdigest()==a.references_sha256 and len(data)<=16384,
                "unapproved business references")
        refs = data.decode()
        require(not any(c in refs for c in (";","\\","\0")),"expected one SQL expression")
    else:
        require(not a.references_sha256,"missing reference query")
    import realtime_events
    extra=",'events',"+realtime_events.inventory() if events else ""
    return ("json_build_object('system',(SELECT system_identifier::text FROM pg_control_system()),"
            "'catalog',"+objects.CATALOG+",'references',("+refs+")"+extra+")")


def files(repo,item):
    folder = recovery.directory(repo,item["ref"])
    require(v3_archive.verify(folder,item["meta"])==item["archive"],"archive mismatch")
    return [folder/"archive.json",folder/"base.tar.gz",folder/"catalog/checkpoint.json",
            *sorted((folder/"wal").iterdir())]


def encode(a,root,doc,entries,key):
    payload = root/"payload"
    doc["files"] = {name:v3_archive._digest(path) for name,path in entries.items()}
    manifest = root/"manifest.json"
    manifest.write_bytes(assets.encoded(doc))
    with tarfile.open(payload,"x",format=tarfile.USTAR_FORMAT) as tar:
        for name,path in [("manifest.json",manifest),*sorted(entries.items())]:
            require(name=="manifest.json" or FILE.fullmatch(name),"unsupported recovery input")
            assets.private(path)
            tar.add(path,arcname=name,recursive=False)
    sealed = root/"sealed"
    with sealed.open("xb") as out:
        assets.manager(a.manager,"joint-seal",key,payload,output=out)
        out.flush()
        os.fsync(out.fileno())
    pin = v3_archive._digest(sealed)
    require(manifest.stat().st_size<=64<<20 and all(v3_archive._digest(p)==doc["files"][name]
            for name,p in entries.items()),"archive input changed or manifest too large")
    if hasattr(a,"guard"):
        a.guard()
    elif hasattr(a,"observation"):
        a.observation.check()
    os.link(sealed,a.bundle)
    sealed.unlink()
    fd = os.open(a.bundle.parent,os.O_RDONLY|os.O_DIRECTORY)
    try:
        os.fsync(fd)
    finally:
        os.close(fd)
    return pin


def decode(a,root,key):
    payload = root/"payload"
    require(v3_archive._digest(assets.private(a.bundle))==a.sha256,"bundle pin mismatch")
    with payload.open("xb") as out:
        assets.manager(a.manager,"joint-open",key,a.bundle,output=out)
    require(v3_archive._digest(a.bundle)==a.sha256,"bundle changed")
    with tarfile.open(payload,"r:") as tar:
        first = tar.next()
        require(first and first.name=="manifest.json" and first.isreg() and not first.issparse()
                and first.size<=64<<20,"invalid manifest")
        doc = json.load(tar.extractfile(first),object_pairs_hook=unique)
        require(doc["format"]==FORMAT,"unexpected joint archive")
        for name,digest in sorted(doc["files"].items()):
            member = tar.next()
            require(FILE.fullmatch(name) and member and member.name==name and member.isreg()
                    and not member.issparse(),"unexpected archive member")
            dest = root/name
            dest.parent.mkdir(mode=0o700,parents=True,exist_ok=True)
            with dest.open("xb") as out:
                shutil.copyfileobj(tar.extractfile(member),out,1<<20)
            require(v3_archive._digest(dest)==digest,"archive member mismatch")
        require(tar.next() is None,"trailing archive member")
    payload.unlink()
    return doc


def docker_writer(call,a,current):
    if getattr(a,"docker_platform",None) is None:
        return None
    import v3_docker_drill
    a.phase = "Docker source image"
    writer = v3_docker_drill.version(call,current)
    require(writer["platform"]==a.docker_platform,"unapproved Docker source platform")
    return writer


def storage_check(call,a,current,statement,request):
    a.phase = "Storage version access"
    identity = current["database"]["replication"]["identity"]
    initial = objects.inventory(call,current,identity,statement)
    try:
        objects.pin(request,initial["catalog"]["objects"],probe=True)
    except objects.VersionAccessDenied:
        a.phase = "Storage GetBucketVersioning denied"
        raise
    except objects.VersioningInactive:
        a.phase = "Storage versioning not enabled"
        raise
    return initial


def capture(call,a,r,root,keys):
    key,control,master = keys
    import realtime_events
    a.phase = "source identity"
    current = recovery.source(call,r)
    events=realtime_events.present(call,current)
    require(events or not current.get("realtimePair"),"missing Realtime event log")
    statement=query(a,events)
    snapshot = assets.collect(call,r,a.binding,a.tenant,a.bucket)
    image = docker_writer(call,a,current)
    request = objects.store(call,r,snapshot["storage"])
    # Refuse an active or foreign Manager before creating a physical baseline.
    a.phase = "live Manager database"
    with assets.live_database(a,master,reserve=True) as (db,check_manager):
        assets.dbcheck(db,snapshot)
        # A first physical backup may register the writer. Refuse an unsupported
        # source bucket or an unreadable object version before that first write.
        if not os.path.lexists(a.repo/"database-identity"/"checkpoint.json"):
            initial = storage_check(call,a,current,statement,request)
            if image:
                import v3_joint_drill
                v3_joint_drill.business(initial["references"])
                require(image==docker_writer(call,a,current),"Docker writer changed before enrollment")
            assets.dbcheck(db,snapshot)
        check_manager()
        if hasattr(a,"guard"):
            a.guard()
        a.phase = "physical backup"
        item = recovery.create(call,r,a.repo)
        meta = item["meta"]
        writer = current["database"]["failover"]["primary"]
        require(item["writer"]==writer,"writer changed")
        a.phase = "Storage catalog and references"
        before = objects.inventory(call,current,meta,statement)
        if events:
            log=before.get("events",{})
            require(log.get("marker")==realtime_events.marker(current) and log.get("rls") is True and log.get("access") is True
                    and log.get("valid") is True,"discontinuous or foreign event log")
        versions = objects.pin(request,before["catalog"]["objects"])
        # Hold the Manager write reservation only across the common cut.
        a.phase = "Manager snapshot"
        check_manager()
        db.execute("BEGIN IMMEDIATE")
        assets.dbcheck(db,snapshot)
        assets.manager(a.manager,"backup-control-plane",control,root/"manager.enc",db=a.database)
        check_manager()
        if getattr(a,"coordinate",False):
            import v3_joint_cut
            a.phase = "coordinated cut"
            target = v3_joint_cut.coordinated_time(call,writer,statement,before)
        else:
            target = core_pg.sql(call,writer,"supabase_admin",recovery.CLOCK)
        require(before==objects.inventory(call,current,meta,statement),"Storage or references changed")
        db.rollback()
    a.phase = "isolated Manager verification"
    assets.isolated(a.manager,root,snapshot,control,master)
    a.phase = "function verification"
    assets.materialize(root,snapshot)
    require(snapshot==assets.collect(call,r,a.binding,a.tenant,a.bucket),"application changed during capture")
    require(image==docker_writer(call,a,current),"Docker writer changed during capture")
    a.phase = "WAL boundary"
    item = recovery.seal(call,r,a.repo,item["ref"])
    require(recovery.utc(item["start"])<=recovery.utc(target)<=recovery.utc(item["end"]),"unsealed point")
    a.phase = "versioned object capture"
    blobs = objects.download(request,before["catalog"]["objects"],root,versions)
    a.observation.check()
    require(snapshot==assets.collect(call,r,a.binding,a.tenant,a.bucket)
            and recovery.source(call,r)==current
            and realtime_events.present(call,current)==events
            and before==objects.inventory(call,current,meta,statement),"source changed during capture")
    members = {str(p.relative_to(a.repo)):p for p in files(a.repo,item)}
    members.update({p.name:p for p in root.glob("object-*")})
    a.phase = "credential archive"
    assets.seal_inputs(a.manager,root,control,item,snapshot)
    members["credentials.enc"] = root/"credentials.enc"
    members["manager.enc"] = root/"manager.enc"
    doc = dict(format=FORMAT,item=item,target=target,inventory=before,objects=blobs,
               functionVersion=snapshot["functions"]["sha256"],
               querySHA256=hashlib.sha256(statement.encode()).hexdigest(),
               masterProof=hmac.digest(master,assets.encoded([FORMAT,item["identity"],item["ref"]]),"sha256").hex())
    a.phase = "bundle publication"
    pin = encode(a,root,doc,members,key)
    seal=dict(sha256=pin,ref=item["ref"],target=target,objects=len(blobs),phase="sealed")
    if "runtimePostgres" in meta:
        seal["runtimePostgres"]=recovery.elastic_pg.reviewed_image(meta)
    return seal


def verify_inputs(call,a,r,snapshot):
    live = assets.collect(call,r,a.binding,a.tenant,a.bucket)
    for k in ("fingerprint","storage"):
        require(live[k]==snapshot[k],"project or tenant conflict")
    secrets_only = lambda s:{k:v for k,v in s["inputs"].items() if k.startswith("secret/")}
    require(secrets_only(snapshot)==secrets_only(live),"credential conflict")


def preflight(call,a,r,root,keys):
    key,control,master = keys
    a.phase = "bundle authentication"
    doc = decode(a,root,key)
    item = doc["item"]
    meta = item["meta"]
    require(item["identity"]==recovery.bind(r) and meta["jwtBinding"]==1
            and recovery.catalog(root,r,item["ref"])==item,"foreign recovery point")
    require(hmac.compare_digest(doc["masterProof"],hmac.digest(master,
            assets.encoded([FORMAT,item["identity"],item["ref"]]),"sha256").hex()),"wrong Manager master key")
    require(doc["querySHA256"]==hashlib.sha256(query(a,"events" in doc["inventory"]).encode()).hexdigest(),"reference query changed")
    if "events" in doc["inventory"]:
        import realtime_events
        log=doc["inventory"]["events"]
        require(log["marker"]==realtime_events.marker(r) and log["access"] is True and log["rls"] is True
                and log["valid"] is True and type(log["events"]) is int and log["events"]>=0,
                "invalid Realtime replay receipt")
    recovery.check(call,r)
    a.phase = "credential and tenant verification"
    snapshot = assets.open_inputs(a.manager,root,control,item)
    require(snapshot["functions"]["sha256"]==doc["functionVersion"],"function version conflict")
    doc["assets"] = snapshot
    verify_inputs(call,a,r,snapshot)
    a.phase = "isolated Manager verification"
    assets.isolated(a.manager,root,snapshot,control,master)
    a.phase = "function verification"
    assets.materialize(root,snapshot)
    a.phase = "WAL and object integrity"
    expected = {str(p.relative_to(root)) for p in files(root,item)} | {"manager.enc","credentials.enc"}
    rows = objects.validate(doc["inventory"]["catalog"],meta["system"])["objects"]
    require(len(rows)==len(doc["objects"]),"incomplete object catalog")
    for i,(row,obj) in enumerate(zip(rows,doc["objects"])):
        require(all(row[k]==obj[k] for k in ("bucket","name","version","etag","bytes"))
                and obj["storage"]["id"] and obj["storage"]["id"]!="null","object identity mismatch")
        digest = hashlib.sha256()
        require(len(obj["parts"])==max(1,(obj["bytes"]+objects.BLOCK-1)//objects.BLOCK),"block count mismatch")
        for j,part in enumerate(obj["parts"]):
            name = f"object-{i}-{j}"
            expected.add(name)
            require(part["file"]==name and doc["files"][name]==part["sha"]
                    and (root/name).stat().st_size==min(objects.BLOCK,obj["bytes"]-j*objects.BLOCK),
                    "block binding mismatch")
            digest.update((root/name).read_bytes())
        require(digest.hexdigest()==obj["sha"],"object digest mismatch")
    require(expected==set(doc["files"]),"unexpected payload")
    return doc


def restore(call,a,r,root,keys):
    doc = preflight(call,a,r,root,keys)
    item = doc["item"]
    if hasattr(a,"proof"):
        require(item["ref"]==a.proof["ref"] and doc["target"]==a.proof["target"]
                and len(doc["objects"])==a.proof["objects"],"joint receipt conflict")
    request = objects.store(call,r,doc["assets"]["storage"])
    a.phase = "destination isolation"
    require(request("empty",target=a.destination)=={"empty":True},"target not empty")
    a.phase = "restore identity guard"
    if hasattr(a,"guard"):
        a.guard()
    drill = getattr(a,"drill",None)
    if drill:
        a.phase = "business recovery window"
        drill.validate(doc)
    a.phase = "isolated PITR"
    pod,uid = recovery.restore(call,r,root,item["ref"],doc["target"],a.node,with_uid=True,
                               **({"drill":drill} if drill else {}))
    isolated = drill.scoped if drill else call
    try:
        a.phase = "restored application catalog"
        require(objects.inventory(isolated,r,item["meta"],query(a,"events" in doc["inventory"]),pod,doc["target"],a.node,doc["querySHA256"],uid)==doc["inventory"],
                "replayed catalog or business references differ")
        a.observation.check()
        verify_inputs(call,a,r,doc["assets"])
        if hasattr(a,"guard"):
            a.guard()
        a.phase = "object staging and readback"
        versions = objects.stage(request,doc["objects"],root,a.destination)
        recovery.check(call,r)
        verify_inputs(call,a,r,doc["assets"])
        a.observation.check()
        require(v3_restore._pod(isolated,r,pod)["metadata"]["uid"]==uid,
                "restore pod or ledger changed")
        if hasattr(a,"guard"):
            a.guard()
        a.phase = "receipt publication"
        receipt = dict(phase="isolated",pod=pod,podUID=uid,sha256=a.sha256,target=doc["target"],ref=item["ref"],
                       bucket=a.destination,versions=versions,functions=doc["assets"]["functions"]["sha256"])
        (root/"receipt.json").write_bytes(assets.encoded(receipt))
        # The exclusive marker is the only signal that a private restore completed.
        with tempfile.NamedTemporaryFile(dir=a.output) as f:
            f.write(assets.encoded(dict(directory=root.name,**receipt)))
            f.flush()
            os.fsync(f.fileno())
            os.link(f.name,a.output/"COMPLETE")
        return receipt
    except BaseException:
        if not drill:
            v3_restore.cleanup(call,r,pod,expected_uid=uid)
        raise


class SourceGuard:
    """One operation, two monotonic journals and one immutable controller epoch."""
    def __init__(self,call,state,record):
        import runtime_topology as topology
        self.call,self.state = call,state
        self.record = record
        self.root = checkpoint.snapshot(state)
        self.remote = None
        self.pin = None
        require(self.root and self.root.get("installed"),"missing joint source")
        self.paired = "pairedController" in self.root
        if self.paired:
            topology.controller_source(self.root,record["identity"]["cluster"])
            require(topology.same_observation(record,topology.active(self.root)),
                    "foreign joint source")
        else:
            require(checkpoint._encode(topology.active(self.root))==checkpoint._encode(record),
                    "changed joint source")

    def check(self):
        if not self.paired:
            require(checkpoint._encode(checkpoint.snapshot(self.state))==checkpoint._encode(self.root),
                    "joint ledger changed")
            return
        import runtime_topology as topology
        import project_health
        import db_promote
        with checkpoint.runtime_preview(self.state) as lease:
            root = lease.read()
            require(topology.same_observation(self.root,root),"joint controller ledger changed")
            epoch = lease.controller_pin()
            require(epoch and root["pairedController"],"paired controller unavailable")

            def sample(snapshot):
                r = topology.active(snapshot)
                member = project_health.controller(self.call,snapshot,r,{})
                binding,_ = topology.controller_scope(member)
                remote = member.state["record"]
                status = remote["database"]["failover"]
                require(status["phase"]=="watch" and status.get("armed") and
                        not status.get("failures") and not status.get("suspected"),
                        "unhealthy joint writer")
                return (epoch,binding),remote

            pin,remote = sample(root)
            require(self.pin in (None,pin) and
                    (self.remote is None or topology.same_observation(self.remote,remote)),
                    "controller election or WAL regression")
            # A private sample verifies voter UIDs, the witness lease, writer,
            # timeline, container, standby starts and synchronous streams.
            live = topology.observe(self.call,remote)
            end = lease.read()
            require(topology.same_observation(root,end),"ledger changed during joint verification")
            final,current = sample(end)
            require(final==pin and topology.same_observation(remote,current),
                    "paired controller changed during joint verification")
            status = current["database"]["failover"]
            floor = db_promote._lsn(status["armed"]["floor"])
            if floor>db_promote._lsn(live["floor"]):
                # A tick raced the database probe. Check the newer floor on
                # that exact system and timeline, never trust the journal alone.
                row = core_pg.sql(self.call,status["primary"],"supabase_admin",
                    "SELECT system_identifier, left(pg_walfile_name(pg_current_wal_flush_lsn()),8),"
                    "pg_current_wal_flush_lsn() FROM pg_control_system() WHERE NOT pg_is_in_recovery()")
                system,timeline,flush = row.split("|")
                require(system==live["system"] and int(timeline,16)==live["timeline"] and
                        db_promote._lsn(flush)>=floor,"unverified controller WAL")
            require(lease.controller_pin()==epoch,"controller restarted during joint verification")
            self.root,self.remote,self.pin = end,current,pin


def execute(call,a):
    keys = assets.keys([a.key,a.control_key,a.master_key])
    require(a.manager.is_absolute() and a.manager.is_file(),"use trusted Manager binary")
    require(a.state.resolve()==a.state and a.bundle.resolve()==a.bundle,"unsafe paths")
    if not hasattr(a,"observation"):
        import copy
        a = copy.copy(a)
        a.observation = SourceGuard(call,a.state,recovery.snapshot(a.state))
    r = a.observation.record
    require(r["identity"]["cluster"]==a.authorize_cluster and a.state==a.observation.state,"wrong cluster")
    if hasattr(a,"guard"):
        a.guard()
    else:
        a.observation.check()
    if a.action=="pack":
        require((getattr(a,"coordinate",False) or a.writers_drained) and not os.path.lexists(a.bundle),"quiesce writers and choose a new bundle")
        parent = a.bundle.parent
        require(parent.resolve()==parent and a.repo.resolve()==a.repo and a.repo!=a.state
                and a.state not in a.repo.parents and a.repo not in a.state.parents
                and a.state not in a.bundle.parents and a.repo not in a.bundle.parents,"unsafe paths")
        v3_archive._private(parent,True)
        with recovery.lock(a.repo),tempfile.TemporaryDirectory(dir=parent) as tmp:
            return capture(call,a,r,Path(tmp),keys)
    require(a.action=="restore" and a.sha256 and a.node and a.destination and a.output.resolve()==a.output,
            "isolated restore parameters required")
    require(a.output!=a.state and a.state not in a.output.parents
            and re.fullmatch("sbi-restore-[0-9a-f]{16,40}",a.destination)
            and a.destination!=a.bucket,"invalid destination")
    v3_archive._private(a.output.parent,True)
    a.output.mkdir(mode=0o700)
    root = Path(tempfile.mkdtemp(dir=a.output))
    try:
        return restore(call,a,r,root,keys)
    except BaseException:
        shutil.rmtree(root)
        raise


def main(argv):
    os.umask(0o077)
    parser = argparse.ArgumentParser(description=__doc__,allow_abbrev=False)
    commands = parser.add_subparsers(dest="action",required=True)
    for action in ("pack","restore"):
        p = commands.add_parser(action,allow_abbrev=False)
        paths = ["state","manager","binding","key","master-key","control-key","bundle"]
        if action=="pack":
            paths.extend(["repo","database"])
            p.add_argument("--docker-platform",choices=("linux/amd64","linux/arm64"))
            p.add_argument("--writers-drained",action="store_true",required=True)
        else:
            paths.append("output")
            for name in ("sha256","node","destination"):
                p.add_argument("--"+name,required=True)
        for name in paths:
            p.add_argument("--"+name,required=True,type=Path)
        for name in ("authorize-cluster","kubeconfig","tenant","bucket"):
            p.add_argument("--"+name,required=True)
        p.add_argument("--references",type=Path)
        p.add_argument("--references-sha256")
    a = parser.parse_args(argv)
    try:
        record = recovery.snapshot(a.state)
        call = release.kubectl(a.kubeconfig,record["namespace"])
        print(json.dumps(execute(call,a)))
    except Exception as exc:
        # Kubernetes, SQL and SDK diagnostics can contain credentials and object keys.
        print("Joint recovery stopped at "+getattr(a,"phase","input validation")+" ("+type(exc).__name__+"). Keep targets isolated.",file=sys.stderr)
        return 1
    return 0
