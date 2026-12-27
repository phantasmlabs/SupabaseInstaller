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

PATH = Path(__file__).resolve().parents[2] / "apps/provisioner/internal/officialtemplate/releases.json"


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


def register(run, platform):
    """Publish verified repo digests to kubelet for offline imports. Never replace an alias."""
    doc, _ = catalog()
    rows = {line.split()[0]:line.split()[2] for line in run("ctr","images","ls").splitlines() if line.strip()}
    pending = []
    tags = {tag for pair in doc["compatibility"]["K2"]["pairs"].values() for tag in pair}
    tags.update(("edoburu/pgbouncer:v1.24.1-p1","postgrest/postgrest:v14.12","supabase/edge-runtime:v1.74.0"))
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


def evidence(nodes, groups):
    from standard_images import SERVICE_PAIRS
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


if __name__ == "__main__":
    import platform
    arch = {"x86_64":"amd64","aarch64":"arm64"}[platform.machine()]
    register(lambda *args: subprocess.check_output(["k3s",*args],text=True,timeout=30),"linux/"+arch)
