"""Source-controlled off-cluster joint recovery. No fallback to a weaker restore."""
import argparse
import base64
import hashlib
import json
import os
from pathlib import Path
import re
import secrets
import sys
import tempfile
from types import SimpleNamespace

import checkpoint
from compute import require, unique
import core_pg
import elastic_pg
import release
import runtime_catalog
import runtime_image
from runtime_image import local_cri as _local_cri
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


def refs(tag,pin):
    repo = runtime_catalog.canonical(tag).rsplit(":",1)[0]
    return tuple(dict.fromkeys([tag,runtime_catalog.canonical(tag)]+[
        name+"@"+pin[key] for key in ("index","manifest") for name in (repo,tag,runtime_catalog.canonical(tag))]))


def verify_layers(entries):
    import time
    deadline = time.monotonic()+120
    for entry in entries:
        runtime_image.verify_blob(entry,deadline)


def converted_manifest(pod,status,image,pin,tag=elastic_pg.IMAGE):
    require(image!=pin["config"],"bare PostgreSQL configuration is not a manifest")
    with runtime_image.local_manifest(pod,status,image,pin,"postgres",refs(tag,pin),_local_cri) as raw:
        verify_layers(runtime_image.verify_conversion(pin,image,raw))
        return raw


def official_layers(raw,pin):
    require("sha256:"+wire.sha(raw)==pin["manifest"],"unverified platform manifest")
    doc = json.loads(raw,object_pairs_hook=unique)
    require(doc["schemaVersion"]==2 and doc["config"]["digest"]==pin["config"] and
            doc["mediaType"] in ("application/vnd.oci.image.manifest.v1+json",
                                 "application/vnd.docker.distribution.manifest.v2+json") and
            isinstance(doc["layers"],list) and doc["layers"],"invalid PostgreSQL manifest")
    entries = [doc["config"],*doc["layers"]]
    for i,entry in enumerate(entries):
        media = ("application/vnd.oci.image.config.v1+json","application/vnd.docker.container.image.v1+json") if not i else (
                 "application/vnd.oci.image.layer.v1.tar+gzip","application/vnd.docker.image.rootfs.diff.tar.gzip")
        require(entry["mediaType"] in media and type(entry["size"]) is int and entry["size"]>0 and
                re.fullmatch("sha256:[0-9a-f]{64}",entry["digest"]),"invalid PostgreSQL blob descriptor")
    return entries


def verify_official(pod,status,image,pin,tag,source):
    with runtime_image.local_manifest(pod,status,image,pin,"postgres",refs(tag,pin),_local_cri) as raw:
        data = raw.encode("ascii")
        require("sha256:"+wire.sha(data)==image,"PostgreSQL target content changed")
        if image==pin["index"]:
            index = json.loads(data,object_pairs_hook=unique)
            require(index["schemaVersion"]==2 and index["mediaType"] in
                    ("application/vnd.oci.image.index.v1+json","application/vnd.docker.distribution.manifest.list.v2+json"),
                    "invalid PostgreSQL index")
            entry, = [item for item in index["manifests"] if
                      "/".join(item.get("platform",{}).get(k,"") for k in ("os","architecture"))==source]
            require(entry["digest"]==pin["manifest"] and type(entry["size"]) is int and 0<entry["size"]<=65536,
                    "unexpected PostgreSQL platform")
            data = _local_cri("ctr","content","get",pin["manifest"])
            require(len(data)==entry["size"] and json.loads(data,object_pairs_hook=unique)["mediaType"]==entry["mediaType"],
                    "wrong PostgreSQL platform descriptor")
        verify_layers(official_layers(data,pin))


def version(call,live):
    seat = live["database"]["failover"]["anchor"]
    def sample():
        result,pod,status = writer_binding(call,live)
        node = json.loads(call("get","node/"+seat["name"],"-o","json"),object_pairs_hook=unique)
        info = node["status"]["nodeInfo"]
        require(node["metadata"]["uid"]==seat["uid"] and node["metadata"]["name"]==seat["name"]
                and topology._ready(node) and not node["metadata"].get("deletionTimestamp")
                and info["operatingSystem"]+"/"+info["architecture"]==result["platform"],"writer node conflict")
        cid = status["containerID"]
        require(re.fullmatch("containerd://[a-f0-9]{64}",cid),"non-containerd PostgreSQL container")
        require("@" in status["imageID"],"unregistered bare PostgreSQL image ID")
        rows = [line.split() for line in _local_cri("ctr","images","ls").decode().splitlines() if line.strip()]
        target, = [row[2] for row in rows if row[0]==status["imageID"]]
        require(target==result["image"],"local PostgreSQL target conflict")
        if "@" not in result["specImage"]:
            tag_digest, = [row[2] for row in rows if row[0]==runtime_catalog.canonical(result["build"])]
            require(tag_digest==target,"PostgreSQL tag changed")
        result.update(node=seat["uid"],started=status["state"]["running"]["startedAt"],observed=status["imageID"])
        return result,pod,status
    result,pod,status = sample()
    image,tag,source = result["image"],result["build"],result["platform"]
    pin = runtime.postgres_pin(source,tag)
    manifest = None
    if image in (pin["manifest"],pin["index"]):
        verify_official(pod,status,image,pin,tag,source)
    else:
        manifest = converted_manifest(pod,status,image,pin,tag)
    runtime.verify_postgres(source,image,manifest,tag=tag)
    require(sample()[0]==result,"writer changed during image verification")
    return dict(result,manifest=manifest)


def writer_binding(call,live):
    writer = live["database"]["failover"]["primary"]
    dep = recovery.v3_evolve._get(call,live,"deployment/"+writer)
    pg, = [c for c in dep["spec"]["template"]["spec"]["containers"] if c["name"]=="postgres"]
    tag=elastic_pg.reviewed_image(live)
    source = runtime.platform(core_pg.sql(call,writer,"supabase_admin","SELECT version()"))
    pin = runtime.postgres_pin(source,tag)
    require(dep["metadata"]["uid"]==live["database"]["failover"]["uid"] and
            pg["image"] in refs(tag,pin),"unreviewed writer image")
    labels = dep["spec"]["selector"]["matchLabels"]
    require(labels and dep["spec"]["replicas"]==1,"ambiguous writer")
    selector = ",".join(k+"="+v for k,v in sorted(labels.items()))
    pod, = topology._items(call,"pods","-l",selector)
    status, = [c for c in pod["status"]["containerStatuses"] if c["name"]=="postgres"]
    image = status["imageID"].split("@")[-1]
    actual, = [c for c in pod["spec"]["containers"] if c["name"]=="postgres"]
    require(topology._ready(pod) and not pod["metadata"].get("deletionTimestamp") and status["ready"]
            and actual["image"]==pg["image"] and status["containerID"] and pod["metadata"]["uid"]
            and status["imageID"] in (image,runtime_catalog.canonical(tag).rsplit(":",1)[0]+"@"+image)
            and pod["spec"]["nodeName"]==live["database"]["failover"]["anchor"]["name"]
            and re.fullmatch("sha256:[a-f0-9]{64}",image), "writer container changed")
    return dict(platform=source,build=tag,image=image,pod=pod["metadata"]["uid"],container=status["containerID"],
                deployment=dep["metadata"]["uid"],specImage=pg["image"],template=wire.digest(dep["spec"]["template"]),
                podSpec=wire.digest(pod["spec"])),pod,status


def prepare(report, root, doc, secret, r, writer):
    item = doc["item"]
    meta = item["meta"]
    base = root/item["ref"]
    index = json.loads((base/"archive.json").read_bytes(),object_pairs_hook=unique)
    require(v3_archive.verify(base,meta)==item["archive"] and index["wal"]
            and recovery.utc(item["start"])<=recovery.utc(doc["target"])<=recovery.utc(item["end"]),
            "unsealed backup window")
    sodium = base64.b64decode(secret["data"]["sodium"],validate=True)
    tag=elastic_pg.reviewed_image(meta)
    require(writer["build"]==tag==elastic_pg.reviewed_image(r),"PostgreSQL recovery build changed")
    task = {k:report[k] for k in BINDING}
    task.update(assetsSHA256=wire.digest(doc["assets"]),format=wire.FORMAT,challenge=secrets.token_hex(32),platform=writer["platform"],
                sourceImage=writer["image"],images=runtime.images_for(writer["platform"],tag),
                meta={k:meta[k] for k in ("system","timeline","sha256","jwtBinding","endLSN")},
                base=dict(bytes=(base/"base.tar.gz").stat().st_size,sha256=index["baseSHA256"]),
                wal=index["wal"],comparison=recovery.identity_parameters(r,secret,meta["system"]),
                keyBytes=len(sodium),tenant=doc["assets"]["storage"]["tenant"],
                querySHA256=doc["querySHA256"],events="events" in doc["inventory"],
                objects=[dict(row,parts=[dict(part,bytes=(root/part["file"]).stat().st_size)
                                         for part in row["parts"]]) for row in doc["objects"]])
    if "runtimePostgres" in meta:
        task["meta"]["runtimePostgres"]=tag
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
    # Old drills did not carry a digest of the complete, decrypted snapshot.
    # Keep reading them, but never infer that digest from live resources.
    extra = {}
    if "runtimePostgres" in task["meta"]:
        extra["runtimePostgres"]=elastic_pg.reviewed_image(task["meta"])
    if "assetsSHA256" in task:
        require(re.fullmatch("[0-9a-f]{64}",task["assetsSHA256"]), "invalid asset digest")
        extra["assetsSHA256"] = task["assetsSHA256"]
    return dict(format=wire.FORMAT, **{k:task[k] for k in BINDING}, **extra, system=task["meta"]["system"],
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
            and evidence["platform"] in ("linux/amd64","linux/arm64")
            and evidence["images"]==runtime.images_for(evidence["platform"],elastic_pg.reviewed_image(evidence))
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
    observation = joint.SourceGuard(call,a.state,r)
    with recovery.lock(a.repo), tempfile.TemporaryDirectory(dir=policy.root) as tmp:
        root = Path(tmp)
        policy.unchanged(r,observation)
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
                and doc["item"]["meta"].get("runtimePostgres")==proof.get("runtimePostgres")
                and doc["target"]==proof["target"] and len(doc["objects"])==proof["objects"],
                "foreign or incomplete point")
        drill.validate(doc)
        snapshot = assets.collect(call,r,a.binding,a.tenant,a.bucket)
        require(snapshot["functions"]["sha256"]==report["functionsSHA256"],"live functions changed")
        def guard():
            policy.phase = "source recheck"
            policy.unchanged(r,observation)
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
            and task["platform"]==config["platform"]
            and elastic_pg.reviewed_image(task["meta"])==elastic_pg.reviewed_image(config["docker"])
            and task["images"]==runtime.images_for(task["platform"],elastic_pg.reviewed_image(config["docker"]))
            and task["point"]==config["point"] and task["sha256"]==config["sha256"]
            and re.fullmatch("[a-f0-9]{64}",task["challenge"]) and re.fullmatch("[a-f0-9]{32}",task["operation"])
            and type(task["keyBytes"]) is int and 32<=task["keyBytes"]<=4096, "unapproved Docker job")
    # Never run SQL provided by the peer or by a transferred archive.
    sql = joint.query(SimpleNamespace(references=Path(config["references"]),
                                      references_sha256=config["references_sha256"]),task["events"])
    require(wire.sha(sql.encode())==task["querySHA256"], "business SQL differs")
    build=elastic_pg.reviewed_image(config["docker"])
    runtime.verify_postgres(task["platform"],task["sourceImage"],task.get("sourceManifest"),tag=build)
    target = runtime.Docker(config["docker"],task["platform"])
    pin = runtime.postgres_pin(task["platform"],build)
    require(target.digests["postgres"]==pin["manifest"],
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
        observation = joint.SourceGuard(call,state,r)
        observation.check()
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
        policy.unchanged(r,observation)
        require(recovery.source(call,r)==live and version(call,live)==writer
                and snapshot==assets.collect(call,r,a.binding,a.tenant,a.bucket),"source changed during check")
        return dict(authorized=False,sourceEligible=True,platform=writer["platform"],
                    image=writer["image"],runtimePostgres=writer["build"],objects=len(initial["catalog"]["objects"]))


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
