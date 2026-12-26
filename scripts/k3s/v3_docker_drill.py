"""Source-controlled off-cluster joint recovery. No fallback to a weaker restore."""
import argparse
import base64
import hashlib
import json
import os
from pathlib import Path
import re
import secrets
import subprocess
import sys
import tempfile
from types import SimpleNamespace

import checkpoint
from compute import require, unique
import core_pg
import elastic_pg
import release
import topology
import v3_archive
import v3_docker_channel as wire
import v3_docker_runtime as runtime
import v3_joint as joint
import v3_joint_assets as assets
import v3_joint_drill as drills
import v3_recovery as recovery

# Only this subset and digests are returned. No row data, object names or comparison parameters.
BINDING = ("operation","identity","target","point","sha256","limits","functionsSHA256",
           "rows","sessions","lastConfirmedAt","recoveredConfirmedAt","simulatedFailureAt")
BACKEND = "docker-v1"


def _local_cri(*args):
    # Resolve the exact running container on this host. No remote endpoint,
    # shell, pulls, retagging or CRI diagnostics in logs.
    return subprocess.run(["k3s",*args],check=True,timeout=15,stdin=subprocess.DEVNULL,
                          env={"PATH":"/usr/local/bin:/usr/bin:/bin","LC_ALL":"C"},
                          stdout=subprocess.PIPE,stderr=subprocess.DEVNULL).stdout


def converted_manifest(pod, status, image, pin):
    cid = status["containerID"].removeprefix("containerd://")
    require(status["containerID"]=="containerd://"+cid and re.fullmatch("[0-9a-f]{64}",cid)
            and status["imageID"]==runtime.IMAGES["postgres"].split("@")[0]+"@"+image,
            "expected local containerd writer")
    def inspect():
        state = json.loads(_local_cri("crictl","inspect",cid),object_pairs_hook=unique)["status"]
        require(state["id"]==cid and state["state"]=="CONTAINER_RUNNING"
                and state["metadata"]["name"]=="postgres" and state["imageRef"]==status["imageID"]
                and state["labels"]["io.kubernetes.pod.uid"]==pod["metadata"]["uid"]
                and state["image"]["image"]==elastic_pg.IMAGE,"foreign container or image")
        return state["startedAt"]
    started = inspect()
    info = json.loads(_local_cri("crictl","inspecti",status["imageID"]),object_pairs_hook=unique)["status"]
    require(info["id"]==pin["config"] and status["imageID"] in info["repoDigests"],
            "containerd PostgreSQL configuration conflict")
    raw = _local_cri("ctr","content","get",image)
    require(inspect()==started,"writer restarted during image verification")
    return raw.decode("ascii")


def version(call, live):
    writer = live["database"]["failover"]["primary"]
    dep = recovery.v3_evolve._get(call,live,"deployment/"+writer)
    pg, = [c for c in dep["spec"]["template"]["spec"]["containers"] if c["name"]=="postgres"]
    require(dep["metadata"]["uid"]==live["database"]["failover"]["uid"] and
            pg["image"] in (elastic_pg.IMAGE,runtime.IMAGES["postgres"],
                            elastic_pg.IMAGE+"@"+runtime.IMAGES["postgres"].split("@")[1]),
            "unreviewed writer image")
    labels = dep["spec"]["selector"]["matchLabels"]
    require(labels and dep["spec"]["replicas"]==1,"ambiguous writer")
    selector = ",".join(k+"="+v for k,v in sorted(labels.items()))
    pod, = topology._items(call,"pods","-l",selector)
    status, = [c for c in pod["status"]["containerStatuses"] if c["name"]=="postgres"]
    image = status["imageID"].split("@")[-1]
    actual, = [c for c in pod["spec"]["containers"] if c["name"]=="postgres"]
    require(topology._ready(pod) and not pod["metadata"].get("deletionTimestamp") and status["ready"]
            and actual["image"]==pg["image"] and status["containerID"] and pod["metadata"]["uid"]
            and status["imageID"] in (image,runtime.IMAGES["postgres"].split("@")[0]+"@"+image)
            and pod["spec"]["nodeName"]==live["database"]["failover"]["anchor"]["name"]
            and re.fullmatch("sha256:[a-f0-9]{64}",image), "writer container changed")
    source = runtime.platform(core_pg.sql(call,writer,"supabase_admin","SELECT version()"))
    pin = runtime.postgres_pin(source)
    manifest = None
    if image not in (pin["manifest"],pin["index"]):
        manifest = converted_manifest(pod,status,image,pin)
    runtime.verify_postgres(source,image,manifest)
    return dict(platform=source,image=image,manifest=manifest,pod=pod["metadata"]["uid"],container=status["containerID"])


def prepare(report, root, doc, secret, r, writer):
    item = doc["item"]
    meta = item["meta"]
    base = root/item["ref"]
    index = json.loads((base/"archive.json").read_bytes(),object_pairs_hook=unique)
    require(v3_archive.verify(base,meta)==item["archive"] and index["wal"]
            and recovery.utc(item["start"])<=recovery.utc(doc["target"])<=recovery.utc(item["end"]),
            "unsealed backup window")
    sodium = base64.b64decode(secret["data"]["sodium"],validate=True)
    task = {k:report[k] for k in BINDING}
    task.update(format=wire.FORMAT,challenge=secrets.token_hex(32),platform=writer["platform"],
                sourceImage=writer["image"],images=runtime.IMAGES,
                meta={k:meta[k] for k in ("system","timeline","sha256","jwtBinding","endLSN")},
                base=dict(bytes=(base/"base.tar.gz").stat().st_size,sha256=index["baseSHA256"]),
                wal=index["wal"],comparison=recovery.identity_parameters(r,secret,meta["system"]),
                keyBytes=len(sodium),tenant=doc["assets"]["storage"]["tenant"],
                querySHA256=doc["querySHA256"],events="events" in doc["inventory"],
                objects=[dict(row,parts=[dict(part,bytes=(root/part["file"]).stat().st_size)
                                         for part in row["parts"]]) for row in doc["objects"]])
    if writer.get("manifest") is not None:
        task["sourceManifest"] = writer["manifest"]
    return task,sodium


def stream_file(sock, path, expected, length):
    h = hashlib.sha256()
    require(assets.private(path).stat().st_size==length, "changed transfer input")
    with path.open("rb") as f:
        while length:
            block = f.read(min(length,1<<20))
            require(block, "truncated transfer input")
            h.update(block)
            sock.sendall(block)
            length -= len(block)
        require(not f.read(1) and h.hexdigest()==expected,"changed transfer digest")


def binding(task):
    return dict(format=wire.FORMAT, **{k:task[k] for k in BINDING}, system=task["meta"]["system"],
                images=task["images"], platform=task["platform"], objects=len(task["objects"]),
                challenge=task["challenge"], taskSHA256=wire.digest(task), cleanup=True)


def attest(result,task,inventory,peer,pin):
    require(set(result)=={"evidence","signature"},"invalid worker reply")
    evidence = result["evidence"]
    wire.verify(peer,pin,evidence,result["signature"])
    expected = dict(binding(task),inventorySHA256=wire.digest(inventory),
                    versionsSHA256=evidence["versionsSHA256"])
    require(assets.encoded(evidence)==assets.encoded(expected) and re.fullmatch("[0-9a-f]{64}",evidence["versionsSHA256"]),
            "worker evidence conflict")
    return dict(result,certificate=peer)


def verify_report(report,system,pin):
    """Installer rechecks the worker's signature using a pin outside the report."""
    signed = report["docker"]
    evidence = signed["evidence"]
    require(report["backend"]==BACKEND and set(signed)=={"certificate","evidence","signature"},
            "unknown drill report")
    wire.verify(signed["certificate"],pin,evidence,signed["signature"])
    require(evidence["format"]==wire.FORMAT and evidence["system"]==system
            and evidence["images"]==runtime.IMAGES and evidence["platform"] in ("linux/amd64","linux/arm64")
            and all(assets.encoded(evidence[k])==assets.encoded(report[k]) for k in (*BINDING,"objects"))
            and evidence["cleanup"] is True
            and all(re.fullmatch("[0-9a-f]{64}",evidence[k]) for k in
                    ("challenge","taskSHA256","inventorySHA256","versionsSHA256")),
            "worker report binding changed")
    limits = report["limits"]
    require(set(limits)=={"rpoSeconds","rtoSeconds"} and report["rtoSeconds"]>0 and all(type(v) is int and v>0 and
            type(report[k]) in (float,int) and 0<=report[k]<=v for k,v in limits.items())
            and recovery.utc(report["target"])<=recovery.utc(report["simulatedFailureAt"])<=recovery.utc(report["verifiedAt"])
            and (recovery.utc(report["simulatedFailureAt"])-recovery.utc(report["target"])).total_seconds()==report["rpoSeconds"],
            "invalid Docker recovery objectives")


def exchange(sock,peer,pin,task,sodium,root,doc,guard):
    wire.send(sock,task)
    require(wire.receive(sock,1024)==dict(ready=wire.digest(task)), "worker refused task")
    guard()
    base = root/doc["item"]["ref"]
    sock.sendall(sodium)
    stream_file(sock,base/"base.tar.gz",task["base"]["sha256"],task["base"]["bytes"])
    for name,checksum in task["wal"]:
        stream_file(sock,base/"wal"/name,checksum,16777216)
    require(wire.receive(sock,1024)==dict(inventorySHA256=wire.digest(doc["inventory"])),
            "replayed business or Storage catalog differs")
    # No objects reach the worker before read-only replay and business comparison.
    guard()
    wire.send(sock,dict(stage=task["challenge"]))
    for row in task["objects"]:
        for part in row["parts"]:
            stream_file(sock,root/part["file"],part["sha"],part["bytes"])
    return attest(wire.receive(sock,65536),task,doc["inventory"],peer,pin)


def execute(call, policy, r, proof, drill, channel):
    report = drill.report
    sock,peer,pin = channel
    policy.phase = "live writer identity"
    a = SimpleNamespace(**policy.cfg,bundle=policy.bundle(proof["point"]),sha256=proof["sha256"])
    with recovery.lock(a.repo), tempfile.TemporaryDirectory(dir=policy.root) as tmp:
        root = Path(tmp)
        policy.unchanged(r)
        live = recovery.source(call,r)
        system = live["database"]["replication"]["identity"]["system"]
        recovery.verify_writer(call,live,a.repo,system)
        writer = version(call,live)
        require(writer["platform"]==getattr(a,"docker_platform",writer["platform"]),
                "Docker source platform changed")
        drill.observe(call,live,a,proof)
        policy.phase = "joint archive and isolated Manager"
        keys = assets.keys([a.key,a.control_key,a.master_key])
        doc = joint.preflight(call,a,r,root,keys)
        require(doc["item"]["ref"]==proof["ref"] and doc["item"]["meta"]["system"]==system
                and doc["target"]==proof["target"] and len(doc["objects"])==proof["objects"],
                "foreign or incomplete point")
        drill.validate(doc)
        snapshot = assets.collect(call,r,a.binding,a.tenant,a.bucket)
        require(snapshot["functions"]["sha256"]==report["functionsSHA256"],"live functions changed")
        def guard():
            policy.phase = "source recheck"
            policy.unchanged(r)
            require(drills.latest(policy)==proof and recovery.source(call,r)==live and version(call,live)==writer
                    and snapshot==assets.collect(call,r,a.binding,a.tenant,a.bucket), "source changed during drill")
            recovery.verify_writer(call,live,a.repo,system)
            with assets.live_database(a,keys[2]) as (db,_):
                assets.dbcheck(db,snapshot)
            policy.phase = "isolated Docker recovery"
        secret = recovery.v3_evolve._get(call,r,"secret/"+r["name"]+"-pg-keys")
        require(secret["data"]==snapshot["inputs"]["secret/"+r["name"]+"-pg-keys"]["data"],"database keys changed")
        task,sodium = prepare(report,root,doc,secret,r,writer)
        signed = exchange(sock,peer,pin,task,sodium,root,doc,guard)
        require(v3_archive._digest(a.bundle)==proof["sha256"], "archive changed during drill")
        guard()
        report.update(docker=signed)


def work(sock,config):
    task = wire.receive(sock)
    require(task["format"]==wire.FORMAT and task["identity"]==config["identity"]
            and task["platform"]==config["platform"] and task["images"]==runtime.IMAGES
            and task["point"]==config["point"] and task["sha256"]==config["sha256"]
            and re.fullmatch("[a-f0-9]{64}",task["challenge"]) and re.fullmatch("[a-f0-9]{32}",task["operation"])
            and type(task["keyBytes"]) is int and 32<=task["keyBytes"]<=4096, "unapproved Docker job")
    # Never run SQL provided by the peer or by a transferred archive.
    sql = joint.query(SimpleNamespace(references=Path(config["references"]),
                                      references_sha256=config["references_sha256"]),task["events"])
    require(wire.sha(sql.encode())==task["querySHA256"], "business SQL differs")
    runtime.verify_postgres(task["platform"],task["sourceImage"],task.get("sourceManifest"))
    target = runtime.Docker(config["docker"],task["platform"])
    pin = runtime.postgres_pin(task["platform"])
    require(task["sourceImage"]==pin["index"] or target.digests["postgres"]==pin["manifest"],
            "writer and recovery images differ")
    evidence = binding(task)
    wire.send(sock,dict(ready=evidence["taskSHA256"]))
    inventory = target.postgres(task,sock,sql)
    wire.send(sock,dict(inventorySHA256=inventory))
    require(wire.receive(sock,1024)==dict(stage=task["challenge"]),"unapproved object transfer")
    versions = target.storage(task,sock)
    # Both context managers have verified container removal before signing.
    evidence.update(inventorySHA256=inventory,versionsSHA256=versions)
    wire.send(sock,dict(evidence=evidence,signature=wire.sign(Path(config["channel"]["key"]),evidence)))
    require(wire.receive(sock,1024)==dict(accepted=task["challenge"]), "source did not accept the drill")


def source_paths(config):
    state,repo,kube = (Path(config[k]) for k in ("state","repo","kubeconfig"))
    require(state.resolve()==state and repo.resolve()==repo and repo!=state
            and state not in repo.parents and repo not in state.parents,"invalid repository")
    v3_archive._private(repo,True)
    assets.private(kube)
    return state,repo,kube


def source_policy(config,r,state,repo,kube):
    bridge = SimpleNamespace(identity=recovery.bind(r),binding=r["identity"],state=state,repo=repo,kubeconfig=kube)
    return drills.Policy(bridge,Path(config["profile"]))


def check(config):
    """Read-only source eligibility. Never enroll, create a backup or start a listener."""
    state,repo,kube = source_paths(config)
    with checkpoint.runtime_reader(state):
        r = recovery.snapshot(state)
        policy = source_policy(config,r,state,repo,kube)
        a = SimpleNamespace(**policy.cfg)
        require(not policy.target and getattr(a,"docker_platform",None) and a.references,
                "explicit Docker source profile required")
        call = release.kubectl(str(kube),r["namespace"])
        live = recovery.source(call,r)
        writer = joint.docker_writer(call,a,live)
        snapshot = assets.collect(call,r,a.binding,a.tenant,a.bucket)
        master = assets.keys([a.key,a.control_key,a.master_key])[2]
        with assets.live_database(a,master) as (db,_):
            assets.dbcheck(db,snapshot)
            request = joint.objects.store(call,r,snapshot["storage"])
            initial = joint.storage_check(call,a,live,joint.query(a),request)
            drills.business(initial["references"])
            assets.dbcheck(db,snapshot)
        policy.unchanged(r)
        require(recovery.source(call,r)==live and version(call,live)==writer
                and snapshot==assets.collect(call,r,a.binding,a.tenant,a.bucket),"source changed during check")
        return dict(authorized=False,sourceEligible=True,platform=writer["platform"],
                    image=writer["image"],objects=len(initial["catalog"]["objects"]))


def serve(config):
    state,repo,kube = source_paths(config)
    with wire.connect(config["channel"],server=True) as (sock,peer), checkpoint.runtime_reader(state):
        r = recovery.snapshot(state)
        policy = source_policy(config,r,state,repo,kube)
        transport = (sock,peer,config["channel"]["peerSHA256"])
        report = drills.run(release.kubectl(str(kube),r["namespace"]),policy,r,None,config["limits"],docker=transport)
        require(report["withinObjectives"] is True,"drill exceeded objectives")
        wire.send(sock,dict(accepted=report["docker"]["evidence"]["challenge"]))
        print(json.dumps(dict(operation=report["operation"],point=report["point"],verifiedAt=report["verifiedAt"],
                              rpoSeconds=report["rpoSeconds"],rtoSeconds=report["rtoSeconds"])))
        return report


def main(argv):
    os.umask(0o077)
    parser = argparse.ArgumentParser(description=__doc__,allow_abbrev=False)
    parser.add_argument("role",choices=("check","serve","worker"))
    parser.add_argument("--config",type=Path,required=True)
    a = parser.parse_args(argv)
    try:
        cfg = json.loads(assets.private(a.config).read_bytes(),object_pairs_hook=unique)
        if a.role=="check":
            require(set(cfg)=={"state","repo","kubeconfig","profile"},"invalid preflight policy")
            print(json.dumps(check(cfg)))
        elif a.role=="serve":
            require(set(cfg)=={"state","repo","kubeconfig","profile","limits","channel"},"invalid source policy")
            serve(cfg)
        else:
            require(set(cfg)=={"identity","platform","point","sha256","references","references_sha256",
                               "docker","channel"},"invalid worker policy")
            with wire.connect(cfg["channel"],server=False) as (sock,_):
                work(sock,cfg)
            print("Docker recovery verified by source")
        return 0
    except joint.objects.VersionAccessDenied:
        print("Storage GetBucketVersioning denied. Check the bound bucket's read permission.",file=sys.stderr)
        return 1
    except joint.objects.VersioningInactive:
        print("Storage bucket versioning is not enabled. Recovery stopped.",file=sys.stderr)
        return 1
    except Exception:
        print("Docker drill stopped. Check private source history and both pinned policies.",file=sys.stderr)
        return 1
