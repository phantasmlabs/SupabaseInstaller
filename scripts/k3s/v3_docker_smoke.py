"""Synthetic transport/restore fixture. Real PostgreSQL, Manager, TLS and MinIO; no K3s access."""
import base64
from concurrent.futures import ThreadPoolExecutor
from contextlib import contextmanager
import hashlib
import hmac
import json
import os
from pathlib import Path
import secrets
import socket
import subprocess
import tempfile
import time
from types import SimpleNamespace
from unittest.mock import patch
import uuid

import checkpoint
import elastic_pg as pg
import release
import v3_archive as arc
import v3_backup
import v3_docker_channel as wire
import v3_docker_drill as drill
import v3_joint as joint
import v3_joint_assets as assets
import v3_recovery as rec
import workloads

REFS = b"""json_build_object(
 'rows',(select count(*) from orders),'sessions',(select count(*) from sessions),
 'lastConfirmedAt',(select to_char(max(t) at time zone 'UTC','YYYY-MM-DD"T"HH24:MI:SS.US"Z"') from orders),
 'rowsSHA256',(select encode(sha256(convert_to(jsonb_agg(id order by id)::text,'UTF8')),'hex') from orders),
 'sessionsSHA256',(select encode(sha256(convert_to(jsonb_agg(id order by id)::text,'UTF8')),'hex') from sessions))"""
DATA = b"synthetic-asset"


def certificates(root):
    with socket.socket() as listener:
        listener.bind(("127.0.0.1",0))
        port = listener.getsockname()[1]
    for role in ("source","worker"):
        subprocess.run(["openssl","req","-x509","-nodes","-newkey","rsa:2048","-days","1",
                        "-subj","/CN=sbi-drill-"+role,"-addext","subjectAltName=DNS:sbi-drill-"+role,
                        "-keyout",root/(role+".key"),"-out",root/role],stderr=subprocess.DEVNULL,check=True)
    def channel(role,peer):
        return dict(port=port,certificate=str(root/role),key=str(root/(role+".key")),peer=str(root/peer),
                    peerSHA256=wire.sha(wire.der((root/peer).read_text())))
    return channel("source","worker"),channel("worker","source")


@contextmanager
def source():
    def docker(*args,data=None):
        return subprocess.run(["docker",*args],input=data,stdout=subprocess.PIPE,check=True,timeout=60).stdout
    platform = os.getenv("SBI_JOINT_PLATFORM")
    arch = ["--platform",platform] if platform else []
    cid = docker("run","-d",*arch,"--pull=never","--network=none","--cap-drop=ALL","--log-driver=none",
                 "--security-opt=no-new-privileges","--user=100:101","--cpus=1","--memory=512m",
                 "--tmpfs","/work:uid=100,gid=101,size=300m","--entrypoint=sh",drill.runtime.IMAGES["postgres"],
                 "-ec","sleep 360").decode().strip()
    try:
        def run(*args,data=None):
            return docker("exec","-i",cid,*args,data=data)
        def shell(script,data=None):
            return run("sh","-ec",script,data=data)
        shell("""initdb --no-locale --encoding=UTF8 -U supabase_admin --auth-local=trust --auth-host=reject -D /work/data >/dev/null
pg_ctl -D /work/data -o "-k /tmp -c listen_addresses='' -c wal_level=logical -c shared_buffers=24MB" -l /tmp/log -w start""")
        yield run,shell
    finally:
        docker("rm","-f",cid)


def make_point(root,run,shell,manager):
    uid = lambda: secrets.token_hex(16)
    encode = lambda data: base64.b64encode(data).decode()
    sql = lambda q: run("psql","-XAtq","-h","/tmp","-U","supabase_admin","-d","postgres",
                        "-v","ON_ERROR_STOP=1",data=(q+"\n").encode()).decode().strip()
    system = sql("select system_identifier from pg_control_system()")
    r = dict(installed=True,operation=uid(),name="lab",namespace="test",keysUID=uid(),
             identity=dict(cluster=str(uuid.uuid4()),namespaceUID=uid()),
             database=dict(failover=dict(primary="lab-pg",uid=uid(),anchor=dict(name="source")),replication=dict(identity=dict(system=system))))
    sodium = secrets.token_hex(32).encode()
    shell("umask 077; cat > /etc/postgresql-custom/pgsodium_root.key",sodium)
    def obj(key,**kwargs):
        return dict(metadata=dict(uid=key,annotations={pg.OWNER:r["operation"]}),**kwargs)
    jwt = encode(secrets.token_bytes(48))
    db = obj(r["keysUID"],immutable=True,data=dict(sodium=encode(sodium),PGRST_JWT_SECRET=jwt))
    api = obj(uid(),immutable=True,data=dict(PGRST_JWT_SECRET=jwt))
    dep = obj(r["database"]["failover"]["uid"],spec=dict(replicas=1,selector=dict(matchLabels=dict(app="lab")),
              template=dict(spec=dict(containers=[dict(name="postgres",image=pg.IMAGE)]))))
    pod = obj(uid(),spec=dict(nodeName="source",containers=dep["spec"]["template"]["spec"]["containers"]),
              status=dict(conditions=[dict(type="Ready",status="True")],
              containerStatuses=[dict(name="postgres",ready=True,containerID=uid(),imageID=drill.runtime.IMAGES["postgres"])]))
    def call(*args,body=None):
        if args[0]=="get":
            return assets.encoded({"secret/lab-pg-keys":db,"secret/lab-api":api,"deployment/lab-pg":dep,"pods":dict(items=[pod]),
                                  "namespace/kube-system":obj(r["identity"]["cluster"]),
                                  "namespace/test":obj(r["identity"]["namespaceUID"])}[args[1]])
        assert args[:6]==("exec","-i","deployment/lab-pg","-c","postgres","--")
        return run(*args[6:],data=body)
    repo = root/"repo"
    repo.mkdir()
    ref = "set-"+secrets.token_hex(8)
    base = repo/ref
    (base/"wal").mkdir(parents=True)
    with checkpoint.locked(root/"state") as state:
        state.write(r)
    rec.verify_writer(call,r,repo,system,initialize=True)
    sql("""create table orders(id int primary key,t timestamptz default clock_timestamp());
        insert into orders(id) values (1); create table sessions(id int); insert into sessions values(1);
        create schema storage; create table storage.buckets(id text); insert into storage.buckets values('invoices');
        create table storage.objects(bucket_id text,name text,version uuid,metadata jsonb);
        insert into storage.objects values('invoices','file.bin',gen_random_uuid(),
            jsonb_build_object('size',15,'eTag','0123456789abcdef0123456789abcdef'));""")
    shell("pg_basebackup -h /tmp -U supabase_admin -w -X stream -c fast --manifest-checksums=SHA256 -D /work/base")
    manifest = shell("cat /work/base/backup_manifest")
    interval, = json.loads(manifest)["WAL-Ranges"]
    meta = dict(system=system,timeline=interval["Timeline"],sha256=wire.sha(manifest),endLSN=interval["End-LSN"],jwtBinding=1)
    start = sql(rec.CLOCK)
    sql("insert into orders(id) values(2)")
    (root/"refs").write_bytes(REFS)
    a = SimpleNamespace(manager=manager,references=root/"refs",references_sha256=wire.sha(REFS))
    query = joint.query(a)
    inventory = json.loads(sql("select "+query))
    target = sql(rec.CLOCK)
    sql("insert into orders(id) values(3)")
    sql("select pg_switch_wal()")
    flush = v3_backup.lsn(sql("select pg_current_wal_flush_lsn()"))
    size = 16777216
    (base/"base.tar.gz").write_bytes(shell("tar -czf - -C /work/base ."))
    index = dict(meta=meta,baseSHA256=arc._digest(base/"base.tar.gz"),size=size,wal=[])
    for pos in range(v3_backup.lsn(meta["endLSN"])//size*size,flush//size*size,size):
        name = arc._name(meta["timeline"],pos,size)
        content = shell("cat /work/data/pg_wal/"+name)
        arc._validate_segment(content,pos,meta,size)
        (base/"wal"/name).write_bytes(content)
        index["wal"].append([name,wire.sha(content)])
    arc._save(base,index)
    item = dict(ref=ref,identity=rec.bind(r),meta=meta,start=start,end=sql(rec.CLOCK),writer="lab-pg",archive=arc.verify(base,meta))
    rec.save(base,item)
    point = uid()
    (root/"points").mkdir()
    a.bundle = root/"points"/(point+".enc")
    binding = dict(cluster=r["identity"]["cluster"],name=r["name"],operation=r["operation"],namespace=r["namespace"],
                   tokenFile=str(root/"token"),authIP="10.43.0.5",api="https://api.example.test",site="https://site.example.test")
    token = b"test."+base64.urlsafe_b64encode(assets.encoded(dict(role="service_role",exp=int(time.time())+3600))).rstrip(b"=")+b".test"
    (root/"token").write_bytes(token)
    (root/"binding").write_bytes(assets.encoded(binding))
    (root/"kube").write_bytes(b"synthetic")
    keys = [secrets.token_bytes(32) for _ in range(3)]
    key,control,master = keys
    for name,value in zip(("key","control_key","master_key"),keys):
        (root/name).write_text(encode(value))
    (root/"master").write_bytes(master)
    subprocess.run(["go","test","./apps/manager/cmd/manager","-run","^TestJointLabManager$","-count=1"],
                   env=dict(os.environ,SBI_JOINT_LAB=str(root)),check=True)
    fn = root/"functions"/"invoice"
    fn.mkdir(parents=True)
    (fn/"index.ts").write_text("Deno.serve(() => new Response('fixture'))")
    files = workloads._sources(root/"functions")
    snapshot = dict(binding=binding,fingerprint=assets.binding(binding,r,token),storage=dict(tenant="lab"),
                    functions=dict(config="fn",sha256=wire.digest(files)),
                    inputs={"secret/lab-pg-keys":dict(data=db["data"]),"configmap/fn":dict(data=files)})
    assets.manager(manager,"backup-control-plane",control,root/"manager.enc",db=root/"manager.db")
    assets.seal_inputs(manager,root,control,item,snapshot)
    row, = inventory["catalog"]["objects"]
    assert row["bytes"]==len(DATA)
    blob = dict(row,sha=wire.sha(DATA),storage=dict(id="version-one",type="application/octet-stream",metadata={}),
                parts=[dict(file="object-0-0",sha=wire.sha(DATA))])
    (root/"object-0-0").write_bytes(DATA)
    doc = dict(format=joint.FORMAT,item=item,target=target,inventory=inventory,objects=[blob],
               functionVersion=snapshot["functions"]["sha256"],querySHA256=wire.sha(query.encode()),
               masterProof=hmac.digest(master,assets.encoded([joint.FORMAT,item["identity"],ref]),"sha256").hex())
    members = {str(p.relative_to(repo)):p for p in joint.files(repo,item)}
    members.update({k:root/k for k in ("object-0-0","manager.enc","credentials.enc")})
    pin = joint.encode(a,root,doc,members,key)
    (repo/"joint-points").mkdir()
    with checkpoint.locked(repo/"joint-points"/point) as journal:
        journal.write(dict(identity=item["identity"],point=point,ref=ref,sha256=pin,objects=1,target=target,phase="sealed"))
    profile = {k:str(root/k) for k in ("binding","key","control_key","master_key")}
    # This transport fixture has no CRI. The watched K3s drill runs version()
    # against the live local containerd and verifies every blob.
    platform = drill.runtime.platform(sql("SELECT version()"))
    profile.update(database=str(root/"manager.db"),directory=str(root/"points"),tenant="lab",bucket="fixture",
                   docker_platform=platform,
                   manager=str(manager),identity=item["identity"],references=str(a.references),references_sha256=a.references_sha256)
    (root/"profile").write_bytes(assets.encoded(profile))
    server,client = certificates(root)
    cfg = dict(profile=str(root/"profile"),repo=str(repo),kubeconfig=str(root/"kube"),state=str(root/"state"),
               channel=server,limits=dict(rpoSeconds=300,rtoSeconds=300))
    worker = dict(identity=item["identity"],point=point,sha256=pin,platform=platform,
                  references=str(a.references),references_sha256=a.references_sha256,channel=client,
                  docker=dict(context=os.environ.get("SBI_DOCKER_CONTEXT","desktop-linux"),memoryMiB=1024))
    return call,snapshot,cfg,worker,system


def main():
    os.umask(0o077)
    manager = Path(os.environ["SBI_JOINT_MANAGER"]).resolve(strict=True)
    with tempfile.TemporaryDirectory(dir=Path("/tmp").resolve()) as tmp, source() as (run,shell):
        call,snapshot,cfg,worker,system = make_point(Path(tmp),run,shell,manager)
        def synthetic_writer(call,r):
            binding,_,_ = drill.writer_binding(call,r)
            drill.runtime.verify_postgres(binding["platform"],binding["image"])
            return dict(binding,manifest=None)
        with patch.object(drill,"version",synthetic_writer),patch.object(rec,"source",side_effect=lambda call,r:r),patch.object(release,"kubectl",return_value=call), \
                patch.object(assets,"collect",return_value=snapshot),ThreadPoolExecutor(1) as pool:
            with patch.object(joint.objects,"store") as store,patch.object(rec,"create") as create:
                store.return_value.side_effect = [dict(versioned=True),dict(id="v1"),dict(id="v1")]
                check = drill.check({k:cfg[k] for k in ("profile","repo","kubeconfig","state")})
                assert not check["authorized"] and check["sourceEligible"] and check["objects"]==1
                create.assert_not_called()
            result = pool.submit(drill.serve,cfg)
            time.sleep(.25)
            if result.done():
                result.result()
            with wire.connect(worker["channel"],server=False) as (sock,_):
                drill.work(sock,worker)
            report = result.result()
        assert report["rows"]==2 and report["sessions"]==1 and report["objects"]==1 and report["withinObjectives"]
        drill.verify_report(report,system,cfg["channel"]["peerSHA256"])
        print("PASS: signed Docker recovery of synthetic joint point, two of three orders, one session and one object")


if __name__=="__main__":
    main()
