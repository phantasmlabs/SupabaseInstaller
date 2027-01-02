"""Reviewed offline image identities. Never resolve mutable tags during rollout."""
import hashlib
import json
from pathlib import Path
import re
import subprocess

if __name__ == "__main__":
    import sys
    sys.path.insert(0,str(Path(__file__).resolve().parent))
from bundle import require, small

def manifest_path(module):
    # A standalone project control bundle keeps the release tree beside
    # its modules. Never search ancestor directories for a missing manifest.
    directory = Path(module).resolve().parent
    root = directory.parent.parent if directory.parts[-2:] == ("scripts", "k3s") else directory
    return root / "apps/provisioner/internal/officialtemplate/releases.json"


PATH = manifest_path(__file__)


# Compatibility matrix, not arbitrary semver ranges. Both Postgres builds run 17.6.
SERVICE_PAIRS = {
    "postgres": ("supabase/postgres:17.6.1.136", "public.ecr.aws/supabase/postgres:17.6.1.156"),
    "auth": ("public.ecr.aws/supabase/gotrue:v2.194.0", "supabase/gotrue:v2.199.0"),
    "storage": ("supabase/storage-api:v1.60.4", "public.ecr.aws/supabase/storage-api:v1.67.20"),
    "realtime": ("supabase/realtime:v2.102.3", "supabase/realtime:v2.120.3"),
}


def catalog():
    data = small(PATH)
    doc = json.loads(data)
    require(doc["schema"] == doc["configSchema"] == 1 and doc["selected"] in doc["releases"],
            "Unsupported runtime release manifest")
    return doc, hashlib.sha256(data).hexdigest()


def canonical(tag):
    return tag if tag.startswith(("docker.io/", "public.ecr.aws/")) else "docker.io/"+tag


def pin(doc, platform, tag):
    result = doc["platforms"].get(platform, {}).get(tag.removeprefix("docker.io/"), {})
    require(set(result) == {"index","manifest","config"} and
            all(re.fullmatch("sha256:[0-9a-f]{64}", d) for d in result.values()),
            "Missing reviewed image for "+platform+" "+tag)
    return result


def rollback_image(archive,digest):
    """Recover the legacy Nginx manifest from the authenticated installer archive, never from a tag."""
    import bundle
    import os
    import tarfile
    require(isinstance(digest,str) and bundle.DIGEST.fullmatch(digest),"invalid offline image archive digest")
    with bundle.regular(archive) as source:
        before=os.fstat(source.fileno())
        checksum=hashlib.sha256()
        for chunk in iter(lambda:source.read(1024*1024),b""):
            checksum.update(chunk)
        require(checksum.hexdigest()==digest,"offline image archive changed")
        source.seek(0)
        with tarfile.open(fileobj=source,mode="r:") as tar:
            entries={item.name:item for item in tar.getmembers()}
            require(len(entries)==len(tar.getmembers()),"duplicate archive entries")
            def read(name):
                item=entries[name]
                require(item.isfile() and 0<item.size<=bundle.LIMIT,"invalid archive metadata")
                with tar.extractfile(item) as f:
                    return f.read()
            if "oci-layout" not in entries:
                return None  # older Docker-only archives do not grant a managed traffic switch
            rows=[row for row in json.loads(read("index.json"))["manifests"] if
                  row.get("annotations",{}).get("io.containerd.image.name")=="docker.io/library/nginx:alpine"]
            if not rows:
                return None
            row,=rows
            def blob(desc):
                value=desc["digest"]
                require(re.fullmatch("sha256:[a-f0-9]{64}",value),"invalid rollback reference")
                return "blobs/sha256/"+value[7:]
            raw=read(blob(row))
            require(len(raw)==row["size"] and "sha256:"+hashlib.sha256(raw).hexdigest()==row["digest"],
                    "invalid rollback manifest")
            manifest=json.loads(raw)
            item,=[item for item in json.loads(read("manifest.json")) if
                   "nginx:alpine" in [t.removeprefix("docker.io/library/") for t in item["RepoTags"]]]
            descriptors=[manifest["config"],*manifest["layers"]]
            require(manifest["layers"] and [blob(d) for d in descriptors]==[item["Config"],*item["Layers"]],
                    "different rollback image contents")
            for desc in descriptors:
                member=entries[blob(desc)]
                require(member.isfile() and 0<member.size==desc["size"],"invalid rollback blob")
                sha=hashlib.sha256()
                with tar.extractfile(member) as stream:
                    for chunk in iter(lambda:stream.read(1024*1024),b""):
                        sha.update(chunk)
                require("sha256:"+sha.hexdigest()==desc["digest"],"rollback image blob changed")
        require(before.st_ctime_ns==os.fstat(source.fileno()).st_ctime_ns and os.path.samestat(before,archive.lstat()),
                "rollback archive replaced")
    return dict(manifest=row["digest"],config=manifest["config"]["digest"])


def register(run, platform, *, nginx=None, postgres_only=None):
    """Publish verified repo digests to kubelet for offline imports. Never replace an alias."""
    import metrics
    import workloads
    doc, _ = catalog()
    rows = {line.split()[0]:line.split()[2] for line in run("ctr","images","ls").splitlines() if line.strip()}
    pending = []
    if nginx:
        name="docker.io/library/nginx:alpine"
        alias=name.rsplit(":",1)[0]+"@"+nginx["manifest"]
        require(rows.get(name)==nginx["manifest"] and rows.get(alias,nginx["manifest"])==nginx["manifest"] and
                json.loads(run("crictl","inspecti",name))["status"]["id"]==nginx["config"],
                "offline gateway rollback image changed")
        if alias not in rows:
            pending.append((name,alias))
    tags = {tag for pair in doc["compatibility"]["K2"]["pairs"].values() for tag in pair}
    tags.add("edoburu/pgbouncer:v1.24.1-p1")
    tags.update(tag for pair in workloads.APP_PAIRS.values() for tag in pair)
    tags.add(metrics.ENVOY)
    if postgres_only is not None:
        require(nginx is None and postgres_only in SERVICE_PAIRS["postgres"] and canonical(postgres_only) in rows,
                "missing lab PostgreSQL image")
        tags = {postgres_only}
    for tag in sorted(tags):
        name = canonical(tag)
        if name not in rows:
            continue
        lock = pin(doc,platform,tag)
        digest = rows[name]
        alias = name.rsplit(":",1)[0]+"@"+digest
        require(digest in (lock["index"],lock["manifest"]) and rows.get(alias,digest)==digest and
                json.loads(run("crictl","inspecti",name))["status"]["id"]==lock["config"],
                "Offline image identity conflict for "+tag)
        if alias not in rows:
            pending.append((name,alias))
    for name,alias in pending:
        run("ctr","images","tag",name,alias)


def seats(spec):
    """Recognize only a pinned node or the exact OR of node names rendered by V3."""
    if spec.get("nodeName"):
        return [spec["nodeName"]]
    required=spec.get("affinity",{}).get("nodeAffinity",{}).get("requiredDuringSchedulingIgnoredDuringExecution")
    if not required:
        return [None]  # no proven restriction, require every node
    names=[]
    for term in required["nodeSelectorTerms"]:
        fields=term.get("matchFields",[])
        if len(fields)!=1 or len(fields[0].get("values",[]))!=1:
            return [None]
        name=fields[0]["values"][0]
        if not name or term!=dict(matchFields=[dict(key="metadata.name",operator="In",values=[name])]):
            return [None]
        names.append(name)
    require(names and len(set(names))==len(names),"ambiguous runtime placement")
    return names


def evidence(nodes, groups):
    import topology
    doc, checksum = catalog()
    matrix = doc["compatibility"]["K2"]
    require(matrix["rollback"] == "reverse-images" and
            matrix["pairs"] == {k:list(v) for k,v in SERVICE_PAIRS.items()}, "Unreviewed release pair")
    proof = {}
    require(bool(nodes), "Missing eligible nodes")
    for node in nodes:
        name = node["metadata"]["name"]
        info = node["status"]["nodeInfo"]
        platform = info["operatingSystem"]+"/"+info["architecture"]
        require(name not in proof and topology._ready(node) and not node["metadata"].get("deletionTimestamp"),
                "Node not ready")
        images = {}
        for seat,tags in groups:
            if seat and seat != name:
                continue
            for tag in tags:
                lock = pin(doc,platform,tag)
                full = canonical(tag)
                matches = [row["names"] for row in node["status"]["images"] if full in row["names"]]
                prefix = full.rsplit(":",1)[0]+"@"
                require(len(matches)==1 and {n for n in matches[0] if n.startswith(prefix)} in
                        ({prefix+lock["index"]},{prefix+lock["manifest"]}),
                        "Missing or conflicting offline digest for "+tag+" on "+name)
                images[tag] = lock
        proof[name] = dict(uid=node["metadata"]["uid"],platform=platform,images=images)
    require(all(not seat or seat in proof for seat,_ in groups),"Missing pinned node")
    return dict(catalog=checksum,nodes=proof)


def matches_image(lock, tag, status):
    prefix = canonical(tag).rsplit(":",1)[0]+"@"
    ident = status["imageID"].removeprefix("docker-pullable://")
    return ident in (lock["config"],prefix+lock["manifest"],prefix+lock["index"],
                     prefix.removeprefix("docker.io/")+lock["index"],
                     prefix.removeprefix("docker.io/")+lock["manifest"])


def verify_image(lock, tag, status):
    require(matches_image(lock,tag,status), "Unexpected running image identity for "+tag)


def running(proof, obj, pods):
    import topology
    template = obj["spec"]["template"]["spec"]
    labels = obj["spec"]["selector"]["matchLabels"]
    live = [p for p in pods if not p["metadata"].get("deletionTimestamp") and
            labels.items() <= p["metadata"].get("labels",{}).items()]
    require(len(live)==obj["spec"]["replicas"] and all(topology._ready(p) for p in live),
            "Unstable runtime pods")
    instances = []
    for pod in live:
        allowed=seats(template)
        require(allowed==[None] or pod["spec"]["nodeName"] in allowed,"unregistered runtime seat")
        locks = proof["nodes"][pod["spec"]["nodeName"]]["images"]
        for kind,status in (("containers","containerStatuses"),("initContainers","initContainerStatuses")):
            expected = {c["name"]:c["image"] for c in template.get(kind,[])}
            actual = pod["status"].get(status,[])
            require(expected == {c["name"]:c["image"] for c in pod["spec"].get(kind,[])}
                    and sorted(expected)==sorted(c["name"] for c in actual),"Pod template drift")
            for c in actual:
                instances.append((pod["metadata"]["uid"],c["name"],c["containerID"],c["restartCount"]))
                tag = expected[c["name"]]
                verify_image(locks[tag],tag,c)
    return sorted(instances)


def application(call,dep,role):
    """An older controller may recognize the new build only with full image evidence."""
    import topology
    import workloads
    spec=dep["spec"]["template"]["spec"]
    app,=spec["containers"]
    source,target=workloads.APP_PAIRS[role]
    if app["image"]==source:
        return source
    require(app["name"]==role and app["image"]==target and app["imagePullPolicy"]=="Never"
            and not spec.get("initContainers") and not spec.get("ephemeralContainers"),
            "unregistered application image")
    proof=evidence(topology._items(call,"nodes"),[(seat,{source,target}) for seat in seats(spec)])
    running(proof,dep,topology._items(call,"pods"))
    return target


if __name__ == "__main__":
    import argparse
    import platform
    cli=argparse.ArgumentParser(description=__doc__,allow_abbrev=False)
    cli.add_argument("--workloads-sha256")
    opts=cli.parse_args()
    arch = {"x86_64":"amd64","aarch64":"arm64"}[platform.machine()]
    archive=Path("/var/lib/rancher/k3s/agent/images/workloads.tar")
    reference=rollback_image(archive,opts.workloads_sha256) if opts.workloads_sha256 else None
    register(lambda *args: subprocess.check_output(["k3s",*args],text=True,timeout=30),"linux/"+arch,nginx=reference)
