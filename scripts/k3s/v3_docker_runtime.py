"""Disposable Docker targets. No bind mounts, published ports or cluster credentials."""
from contextlib import contextmanager
import hashlib
import json
import os
from pathlib import Path
import re
import secrets
import subprocess
import time

from compute import require, unique
import elastic_pg
import runtime_catalog
import v3_archive
import v3_backup
from v3_docker_channel import digest, exact, sha
from v3_joint_assets import encoded
import v3_joint_objects as objects
import v3_recovery
import v3_restore

# Multi-platform indexes, not mutable image tags. Resolve the actual platform
# before asking the source for even the first database byte.
IMAGES = {
    "postgres": "public.ecr.aws/supabase/postgres@sha256:ca7871b587ca2c401ac0f325df6249c9aa0d25647ded34631158efc51176767f",
    "minio": "cgr.dev/chainguard/minio@sha256:8f5871e8b468f4495c6c25abd7823e8b41dd8e74eb3c6befc0447a22bcb24ad5",
    "client": "supabase/storage-api@sha256:c8eb9858eafec891a97c27125470aaad54703c3f4eb4d55ca7f1bf6c6411febf",
}
LABEL = "io.supabase-installer.isolated-drill"


def postgres_pin(source):
    pin = runtime_catalog.pin(runtime_catalog.catalog()[0],source,elastic_pg.IMAGE)
    require(IMAGES["postgres"]==elastic_pg.IMAGE.rsplit(":",1)[0]+"@"+pin["index"],
            "Docker and official PostgreSQL catalogs disagree")
    return pin


def verify_postgres(source, image, manifest=None):
    """Prove the exact reviewed OCI bytes, including every compressed layer in order."""
    pin = postgres_pin(source)
    if image in (pin["index"],pin["manifest"]):
        require(manifest is None,"unexpected image conversion")
        return
    # Some offline Docker imports rewrite just the media types and JSON
    # whitespace. Reject any lossy conversion, including extra descriptors.
    require(isinstance(manifest,str) and 0<len(manifest)<=65536 and manifest.isascii()
            and "sha256:"+sha(manifest.encode())==image,"missing or foreign image manifest")
    doc = json.loads(manifest,object_pairs_hook=unique)
    require(list(doc)==["schemaVersion","mediaType","config","layers"] and doc["schemaVersion"]==2
            and doc["mediaType"]=="application/vnd.docker.distribution.manifest.v2+json"
            and doc["config"]["digest"]==pin["config"] and type(doc["layers"]) is list and doc["layers"]
            and json.dumps(doc,separators=(",",":"))==manifest,"unexpected Docker manifest")
    doc["mediaType"] = "application/vnd.oci.image.manifest.v1+json"
    def convert(entry, docker, oci):
        require(list(entry)==["mediaType","digest","size"] and entry["mediaType"]=="application/vnd.docker."+docker
                and re.fullmatch("sha256:[a-f0-9]{64}",entry["digest"]) and type(entry["size"]) is int
                and entry["size"]>0,"unsupported Docker descriptor")
        entry["mediaType"] = "application/vnd.oci.image."+oci
    convert(doc["config"],"container.image.v1+json","config.v1+json")
    for layer in doc["layers"]:
        convert(layer,"image.rootfs.diff.tar.gzip","layer.v1.tar+gzip")
    require("sha256:"+sha(json.dumps(doc,indent=2).encode())==pin["manifest"],
            "PostgreSQL layers or configuration differ from official image")


def platform(version):
    match = re.match(r"PostgreSQL 17\.6\b.*? on (x86_64|aarch64)-[^ ,]*linux", version)
    require(match, "unsupported source PostgreSQL platform")
    return "linux/" + {"x86_64":"amd64","aarch64":"arm64"}[match[1]]


class Docker:
    def __init__(self, config, source):
        require(set(config) == {"context","memoryMiB"} and config["context"] in ("desktop-linux","default")
                and type(config["memoryMiB"]) is int and 768 <= config["memoryMiB"] <= 65536,
                "invalid local Docker policy")
        self.prefix = ["docker","--context",config["context"]]
        endpoint = json.loads(self.run("context","inspect",config["context"]))[0]["Endpoints"]["docker"]["Host"]
        require(endpoint.startswith("unix:///"), "local Docker required")
        self.owner = secrets.token_hex(16)
        self.memory = config["memoryMiB"]
        self.platforms = {}
        self.digests = {}
        for role, image in IMAGES.items():
            arch = ["--platform",source] if role=="postgres" else []
            item, = json.loads(self.run("image","inspect",*arch,image))
            actual = item["Os"] + "/" + item["Architecture"]
            require(image in item["RepoDigests"] and not item["Config"].get("Volumes")
                    and actual in ("linux/amd64","linux/arm64")
                    and (role!="postgres" or actual == source), "incompatible Docker image")
            self.platforms[role] = actual
            self.digests[role] = item["Id"]

    def run(self,*args,data=None,env=None,timeout=60):
        return subprocess.run([*self.prefix,*args],input=data,stdout=subprocess.PIPE,stderr=subprocess.PIPE,
                              env=env,timeout=timeout,check=True).stdout

    def check(self, cid, role, network, pid=None):
        info, = json.loads(self.run("inspect","--type=container",cid))
        h, s = info["HostConfig"], info["State"]
        require(info["Id"] == cid and info["Config"]["Labels"].get(LABEL) == self.owner
                and info["Config"]["Image"] == IMAGES[role] and s["Running"] and not s["Restarting"]
                and info["RestartCount"] == 0 and (pid is None or pid == s["Pid"])
                and not h["Privileged"] and not h["PortBindings"] and not h["Binds"]
                and h["NetworkMode"] == network and h["ReadonlyRootfs"] and "ALL" in h["CapDrop"]
                and h["LogConfig"]["Type"] == "none" and all(m["Type"]=="tmpfs" for m in info["Mounts"]),
                "Docker target replaced or unsafe")
        return s["Pid"]

    @contextmanager
    def container(self,role,entry,args,*,user,network="none",mounts=None,env=None):
        limit = 256 if role=="client" else self.memory
        cmd = ["create","--pull=never","--platform",self.platforms[role],"--network",network,
               "--user",user,"--read-only","--log-driver=none","--cap-drop=ALL",
               "--security-opt=no-new-privileges","--label",LABEL+"="+self.owner,
               "--pids-limit=128","--cpus=1","--memory",f"{limit}m","--memory-swap",f"{limit}m",
               "--entrypoint",entry,"-e","HOME=/tmp"]
        uid,gid = user.split(":")
        for path,size in {"/tmp":32,**(mounts or {})}.items():
            cmd += ["--tmpfs",f"{path}:rw,nosuid,nodev,noexec,mode=700,uid={uid},gid={gid},size={size}m"]
        for key in env or {}:
            cmd += ["-e",key]
        cid = self.run(*cmd,IMAGES[role],*args,env=dict(os.environ,**(env or {}))).decode().strip()
        require(re.fullmatch("[0-9a-f]{64}",cid), "missing Docker target")
        try:
            self.run("start",cid)
            pid = self.check(cid,role,network)
            yield cid
            self.check(cid,role,network,pid)
        finally:
            # Container IDs are immutable. Never match on the project name or prune.
            info, = json.loads(self.run("inspect","--type=container",cid))
            require(info["Id"]==cid and info["Config"]["Labels"].get(LABEL)==self.owner,
                    "refusing foreign Docker cleanup")
            self.run("rm","-f",cid)
            require(not self.run("ps","-aq","--filter","id="+cid).strip(),"Docker cleanup incomplete")

    def upload(self,cid,dest,stream,size,checksum):
        require(type(size) is int and 0 < size < (self.memory<<20), "invalid upload length")
        h = hashlib.sha256()
        with subprocess.Popen([*self.prefix,"exec","-i",cid,"sh","-ec",'umask 077; cat > "$1"',
                               "upload",dest],stdin=subprocess.PIPE,stdout=subprocess.DEVNULL,
                              stderr=subprocess.DEVNULL) as proc:
            try:
                while size:
                    block = exact(stream,min(size,1<<20))
                    proc.stdin.write(block)
                    h.update(block)
                    size -= len(block)
                proc.stdin.close()
                require(proc.wait(timeout=30)==0 and h.hexdigest()==checksum, "drill transfer corrupted")
            finally:
                if proc.poll() is None:
                    proc.kill()
        require(self.run("exec",cid,"sha256sum",dest).decode().split()[0]==checksum,"upload readback failed")

    def postgres(self,task,stream,statement):
        meta = task["meta"]
        spec = v3_restore._manifest(task["identity"],meta,task["target"],"local","docker")["spec"]["containers"][0]
        require(spec["image"]==elastic_pg.IMAGE and meta["jwtBinding"]==1
                and task["comparison"]["system"]==meta["system"], "wrong database binding")
        compare = v3_recovery.restored_identity_sql(task["comparison"])
        env = {row["name"]:row["value"] for row in spec["env"]}
        # Preserve image defaults in tmpfs before START projects the disposable sodium file.
        defaults = self.run("run","--rm","--pull=never","--network=none","--read-only","--log-driver=none",
                            "--platform",self.platforms["postgres"],"--user=100:101","--cap-drop=ALL",
                            "--security-opt=no-new-privileges","--entrypoint=tar",IMAGES["postgres"],
                            "-C","/etc/postgresql-custom","-cf","-",".")
        mounts = {"/work":self.memory-320,"/keys":1,"/etc/postgresql-custom":12,"/var/log/postgresql":8}
        with self.container("postgres","sh",["-ec",v3_restore.START],user="100:101",mounts=mounts,env=env) as cid:
            self.run("exec","-i",cid,"tar","-C","/etc/postgresql-custom","-xf","-",data=defaults)
            self.run("exec",cid,"sh","-ec","test -f /work/accepting")
            self.upload(cid,"/keys/sodium",stream,task["keyBytes"],task["comparison"]["sodiumSHA256"])
            base = task["base"]
            self.upload(cid,"/work/base.tar.gz",stream,base["bytes"],base["sha256"])
            size = 16777216
            start = v3_backup.lsn(meta["endLSN"])//size*size
            require(task["wal"],"missing WAL")
            for i,(name,checksum) in enumerate(task["wal"]):
                require(name==v3_archive._name(meta["timeline"],start+i*size,size), "WAL discontinuity")
                self.upload(cid,"/work/wal/"+name,stream,size,checksum)
            self.run("exec",cid,"touch","/work/uploaded")
            def sql(q):
                return self.run("exec","-i",cid,"psql","-XAtq","-h","/tmp","-U","supabase_admin","-d",
                                "postgres","-v","ON_ERROR_STOP=1",data=(q+"\n").encode()).strip()
            pin = "SET sbi.expected='"+meta["system"]+"'; "
            until = time.monotonic()+480
            while time.monotonic()<until:
                try:
                    if sql(pin+v3_restore.CHECK)==b"t":
                        break
                except subprocess.CalledProcessError:
                    self.check(cid,"postgres","none")
                time.sleep(1)
            else:
                raise ValueError("PITR target unavailable")
            require(sql(compare)==b"t", "restored signing identity mismatch")
            raw = sql("BEGIN READ ONLY; SET LOCAL statement_timeout='45s'; "+pin+
                      "SELECT ("+statement+") WHERE ("+v3_restore.CHECK+"); ROLLBACK;")
            inventory = json.loads(raw,object_pairs_hook=unique)
            require(inventory["system"]==meta["system"] and sql(compare)==b"t","restored database changed")
            objects.validate(inventory["catalog"],meta["system"])
            return digest(inventory)

    def storage(self,task,stream):
        tenant = task["tenant"]
        require(re.fullmatch("[A-Za-z0-9][A-Za-z0-9._-]{0,62}",tenant),"invalid tenant")
        key, password = secrets.token_hex(10), secrets.token_hex(24)
        target = "sbi-restore-"+task["operation"]
        url = "http://127.0.0.1:9000"
        source = dict(tenant=tenant,endpoint=url,region="us-east-1",bucket="isolated-source",
                      access=sha(key.encode()),secret=sha(password.encode()))
        env = dict(MINIO_ROOT_USER=key,MINIO_ROOT_PASSWORD=password,MINIO_BROWSER="off")
        client = dict(GLOBAL_S3_ENDPOINT=url,GLOBAL_S3_BUCKET=source["bucket"],TENANT_ID=tenant,
                      REGION=source["region"],AWS_ACCESS_KEY_ID=key,AWS_SECRET_ACCESS_KEY=password,
                      GLOBAL_S3_FORCE_PATH_STYLE="true",AWS_EC2_METADATA_DISABLED="true")
        script = Path(__file__).with_name("v3_joint_storage.cjs").read_text()
        with self.container("minio","/usr/bin/minio",["server","--address","127.0.0.1:9000","/data"],
                            user="65532:65532",mounts={"/data":self.memory-256},env=env) as server, \
             self.container("client","node",["-e","setInterval(()=>{},10000)"],user="1000:1000",
                            network="container:"+server,env=client) as cid:
            def request(action,**args):
                data = encoded(dict(source=source,action=action,**args))
                raw = self.run("exec","-i",cid,"node","-e",script,"docker-drill",data=data,timeout=120)
                return json.loads(raw,object_pairs_hook=unique)
            self.run("exec",cid,"node","-e", """
                (async()=>{for(let i=0;i<40;i++){
                    try{if((await fetch('http://127.0.0.1:9000/minio/health/ready')).ok)return}catch{}
                    await new Promise(r=>setTimeout(r,250))
                }process.exit(1)})()""")
            require(request("initialize",target=target)=={"initialized":True},"isolated bucket unavailable")
            def read(part):
                length = part["bytes"]
                require(type(length) is int and 0<=length<=objects.BLOCK,"invalid object block")
                return exact(stream,length)
            versions = objects.stage(request,task["objects"],None,target,read_part=read)
            require(len(versions)==len(task["objects"]),"incomplete object recovery")
            return digest(versions)
