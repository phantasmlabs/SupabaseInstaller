"""Local, read-only proof of a Docker import against an immutable OCI pin."""
from contextlib import contextmanager
import hashlib
import json
import re
import select
import subprocess
import time

from compute import require, unique
import runtime_catalog

ENV = {"PATH":"/usr/local/bin:/usr/bin:/bin","LC_ALL":"C"}


def sha(data):
    return hashlib.sha256(data).hexdigest()


def verify_conversion(pin, image, manifest):
    # Some offline Docker imports rewrite just the media types and JSON
    # whitespace. Reject any lossy conversion, including extra descriptors.
    require(isinstance(manifest,str) and 0<len(manifest)<=65536 and manifest.isascii()
            and "sha256:"+sha(manifest.encode())==image,"missing or foreign image manifest")
    doc = json.loads(manifest,object_pairs_hook=unique)
    require(type(doc) is dict and list(doc)==["schemaVersion","mediaType","config","layers"] and doc["schemaVersion"]==2
            and doc["mediaType"]=="application/vnd.docker.distribution.manifest.v2+json"
            and type(doc["config"]) is dict and doc["config"].get("digest")==pin["config"]
            and type(doc["layers"]) is list and doc["layers"]
            and json.dumps(doc,separators=(",",":"))==manifest,"unexpected Docker manifest")
    doc["mediaType"] = "application/vnd.oci.image.manifest.v1+json"
    def convert(entry, docker, oci):
        require(type(entry) is dict and list(entry)==["mediaType","digest","size"]
                and entry["mediaType"]=="application/vnd.docker."+docker
                and type(entry["digest"]) is str and re.fullmatch("sha256:[a-f0-9]{64}",entry["digest"])
                and type(entry["size"]) is int and entry["size"]>0,"unsupported Docker descriptor")
        entry["mediaType"] = "application/vnd.oci.image."+oci
    convert(doc["config"],"container.image.v1+json","config.v1+json")
    for layer in doc["layers"]:
        convert(layer,"image.rootfs.diff.tar.gzip","layer.v1.tar+gzip")
    require("sha256:"+sha(json.dumps(doc,indent=2).encode())==pin["manifest"],
            "Image layers or configuration differ from official image")
    return [doc["config"],*doc["layers"]]


def local_cri(*args):
    # Resolve the exact running container on this host. No remote endpoint,
    # shell, pulls, retagging or CRI diagnostics in logs.
    return subprocess.run(["k3s",*args],check=True,timeout=15,stdin=subprocess.DEVNULL,
                          env=ENV,stdout=subprocess.PIPE,stderr=subprocess.DEVNULL).stdout


@contextmanager
def local_manifest(pod, status, image, pin, role, tags, cri):
    """Bind every read to this host's live CRI container, before and after."""
    cid = status["containerID"].removeprefix("containerd://")
    repo = runtime_catalog.canonical(tags[0]).rsplit(":",1)[0]
    require(status["containerID"]=="containerd://"+cid and re.fullmatch("[0-9a-f]{64}",cid)
            and re.fullmatch("sha256:[0-9a-f]{64}",image) and status["imageID"]==repo+"@"+image,
            "expected local containerd image")
    def inspect():
        state = json.loads(cri("crictl","inspect",cid),object_pairs_hook=unique)["status"]
        require(state["id"]==cid and state["state"]=="CONTAINER_RUNNING"
                and state["metadata"]["name"]==role and state["imageRef"]==status["imageID"]
                and state["labels"]["io.kubernetes.pod.uid"]==pod["metadata"]["uid"]
                and state["image"]["image"] in tags and state["startedAt"],"foreign container or image")
        return state["startedAt"]
    started = inspect()
    info = json.loads(cri("crictl","inspecti",status["imageID"]),object_pairs_hook=unique)["status"]
    require(info["id"]==pin["config"] and type(info["repoDigests"]) is list
            and status["imageID"] in info["repoDigests"],"containerd image configuration conflict")
    raw = cri("ctr","content","get",image)
    require(0<len(raw)<=65536,"invalid local manifest length")
    yield raw.decode("ascii")
    require(inspect()==started,"container restarted during image verification")


def verify_blob(entry, deadline, *, prefix=("k3s",)):
    """Stream only descriptors already authenticated by the platform manifest."""
    h = hashlib.sha256()
    remaining = entry["size"]
    with subprocess.Popen([*prefix,"ctr","content","get",entry["digest"]],env=ENV,
                          stdin=subprocess.DEVNULL,stdout=subprocess.PIPE,stderr=subprocess.DEVNULL,
                          bufsize=0) as proc:
        try:
            while True:
                left = deadline-time.monotonic()
                require(left>0 and select.select([proc.stdout],[],[],left)[0],"image verification timeout")
                chunk = proc.stdout.read(min(remaining+1,1<<20))
                if not chunk:
                    break
                remaining -= len(chunk)
                require(remaining>=0,"oversized image content")
                h.update(chunk)
            require(proc.wait(timeout=max(0,deadline-time.monotonic()))==0 and remaining==0 and
                    "sha256:"+h.hexdigest()==entry["digest"],"missing or changed image content")
        finally:
            if proc.poll() is None:
                proc.kill()


def verify_singleton(r, dep, node, pod, tag, lock, status, role):
    import topology
    repos = {"realtime":"supabase/realtime","storage":"supabase/storage-api","functions":"supabase/edge-runtime"}
    seat = r["identity"]["db"]
    require(role in repos and tag.rsplit(":",1)[0]==repos[role] and dep["spec"]["replicas"]==1 and
            pod["spec"]["nodeName"]==node["metadata"]["name"]==seat["name"] and
            node["metadata"]["uid"]==seat["uid"] and not node["metadata"].get("deletionTimestamp") and
            topology._ready(node) and status["ready"] and status["name"]==role and pod["metadata"]["uid"],
            "unbound local image conversion")
    image = status["imageID"].split("@")[-1]
    with local_manifest(pod,status,image,lock,role,(tag,runtime_catalog.canonical(tag)),local_cri) as raw:
        descriptors = verify_conversion(lock,image,raw)
        deadline = time.monotonic()+30
        for entry in descriptors:
            verify_blob(entry,deadline)
