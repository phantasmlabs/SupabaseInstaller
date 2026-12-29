"""Disposable Docker/K3s nodes only. Exercise the production joint archive and restore."""
import base64
import json
import os
from pathlib import Path
import secrets
import subprocess
import sys
import tempfile
from types import SimpleNamespace

import v3_smoke
from contextlib import contextmanager


@contextmanager
def local_writer(node):
    import re
    import shutil
    import runtime_image
    import v3_docker_drill as drill
    from unittest.mock import patch
    assert re.fullmatch("sbi-v3-[a-f0-9]{8}-db",node)
    prefix = [shutil.which("docker"),"exec",node]
    def cri(*cmd):
        return subprocess.check_output([*prefix,*cmd],timeout=15)
    verify = runtime_image.verify_blob
    def blob(entry,deadline):
        verify(entry,deadline,prefix=prefix)
    with patch.object(drill,"_local_cri",cri),patch.object(runtime_image,"verify_blob",blob):
        yield drill


def prepare(call,args,journal,join):
    if "--single-checks" in sys.argv:
        import v3_single_recovery_smoke
        v3_single_recovery_smoke.verify(call,args,journal,join)
    if "--watch" in sys.argv:
        import installer_witness_smoke
        import v3_recovery
        with local_writer(args.database_node) as drill:
            r = v3_recovery.source(call,journal.read())
            args.writer_image = drill.version(call,r)
            print("Verified registered PostgreSQL target, node, CRI and all blobs",args.writer_image["platform"],flush=True)
        installer_witness_smoke.prepare(call,args,journal,join)
    elif "--witness" in sys.argv:
        import starter_evolve
        join("mixed")
        starter_evolve.start(call,journal,args.replica_node[0],None,role="mixed")
        join("witness")
        starter_evolve.start(call,journal,*args.replica_node,role="mixed")
    if "--watch" not in sys.argv:
        join("restore")


def fixtures(storage,host,sql):
    storage("initial",host)
    print("Storage fixtures created",flush=True)
    if "--manager" in sys.argv:
        sql("""CREATE TABLE public.continuity_orders(id integer PRIMARY KEY, owner uuid NOT NULL);
            ALTER TABLE public.continuity_orders ENABLE ROW LEVEL SECURITY;
            GRANT SELECT ON public.continuity_orders TO anon,authenticated;
            GRANT INSERT ON public.continuity_orders TO authenticated;
            CREATE POLICY own_orders ON public.continuity_orders TO authenticated
                USING (auth.uid()=owner) WITH CHECK (auth.uid()=owner);
            NOTIFY pgrst, 'reload schema'""")
    sql("""CREATE TABLE invoices(id int PRIMARY KEY, path text); INSERT INTO invoices VALUES(1,'invoice.bin')""")


def reload_lab_rest(call,r):
    # Pooled PostgREST disables LISTEN. Refresh the disposable fixture before
    # taking the backup, without changing production listeners or pool settings.
    import elastic_pg
    import re
    import v3_recovery
    assert r["name"]=="shop" and r["namespace"]=="lab"
    assert re.fullmatch(r"sbi-v3-[a-f0-9]{8}-db",r["identity"]["db"]["name"])
    v3_recovery.source(call,r)
    ref = "deployment/shop-rest"
    dep = json.loads(call("get",ref,"-o","json"))
    meta = dep["metadata"]
    assert meta["namespace"]=="lab" and meta["annotations"][elastic_pg.OWNER]==r["operation"]
    assert meta["uid"] and not meta.get("deletionTimestamp")
    template = dep["spec"]["template"]["metadata"]
    annotations = dict(template.get("annotations",{}))
    assert "sbi.local/continuity" not in annotations
    annotations["sbi.local/continuity"] = r["operation"]
    patch = [dict(op="test",path="/metadata/"+key,value=meta[key]) for key in ("uid","resourceVersion")]
    patch.append(dict(op="add",path="/spec/template/metadata/annotations",value=annotations))
    call("patch",ref,"--type=json","-p",json.dumps(patch))
    call("rollout","status",ref,"--timeout=90s")
    live = json.loads(call("get",ref,"-o","json"))
    assert live["metadata"]["uid"]==meta["uid"]
    assert live["spec"]["template"]["metadata"]["annotations"]==annotations


def external_restore(call,policy,r,point,root,a):
    from concurrent.futures import ThreadPoolExecutor
    from threading import Event
    ready = Event()
    import v3_docker_drill as drill
    import v3_docker_smoke
    import v3_joint_drill
    import installer_recovery
    import installer_host as host
    source,client = v3_docker_smoke.certificates(root)
    proof = policy.point(point)
    worker = dict(identity=policy.identity,point=point,sha256=proof["sha256"],
                  platform=policy.cfg["docker_platform"],references=str(a.references),
                  references_sha256=a.references_sha256,channel=client,
                  docker=dict(context=os.environ.get("SBI_DOCKER_CONTEXT","desktop-linux"),memoryMiB=1536,
                              runtimePostgres=drill.elastic_pg.reviewed_image(r)))
    def serve():
        with drill.wire.connect(source,server=True,ready=ready) as (sock,peer):
            report = v3_joint_drill.run(call,policy,r,None,dict(rpoSeconds=300,rtoSeconds=3600),
                                        docker=(sock,peer,source["peerSHA256"]))
            assert report["withinObjectives"]
            drill.wire.send(sock,dict(accepted=report["docker"]["evidence"]["challenge"]))
            return report
    with ThreadPoolExecutor(1) as pool:
        future = pool.submit(serve)
        future.add_done_callback(lambda _:ready.set())
        assert ready.wait(10)
        if future.done():
            future.result()
        try:
            with drill.wire.connect(client,server=False) as (sock,_):
                drill.work(sock,worker)
        except (EOFError,ConnectionError):
            future.result()
            raise
        report = future.result()
    system = r["database"]["replication"]["identity"]["system"]
    drill.verify_report(report,system,source["peerSHA256"])
    path = a.repo/"drills"/report["operation"]/"report.json"
    assert report==host.decode(path.read_bytes()) and report["point"]==point
    target = dict(identity=policy.identity,system=system,repository=str(a.repo))
    receipt = dict(receipt=str(path),sha256=host.file_sha(path),bundle=str(policy.bundle(point)),
                   verifiedAt=int(installer_recovery.stamp(report["verifiedAt"])),
                   targetSHA256=host.digest(target),dockerPeerSHA256=source["peerSHA256"])
    print("PASS signed external Docker restore, isolated PostgreSQL and object versions",flush=True)
    return report,dict(target=target,receipt=receipt,assets=report["docker"]["evidence"]["assetsSHA256"],
                       functions=report["functionsSHA256"])


def run(call,args,state,installed):
    if "--watch" not in sys.argv:
        return exercise(call,args,state,installed)
    import checkpoint
    import starter_controller
    import installer_witness_smoke
    import v3_evolve
    import db_promote
    from concurrent.futures import ThreadPoolExecutor
    from threading import Event
    assert "--drill" in sys.argv and "--witness" in sys.argv
    def voters():
        items = json.loads(call("get","nodes","-o","json"))["items"]
        assert len(items)==3
        return {n["metadata"]["name"]:n["metadata"]["uid"] for n in items}
    original_nodes = voters()
    assert set(original_nodes)=={args.database_node,*args.replica_node}
    binding = installed["pairedController"]
    with checkpoint.controller(state) as root, ThreadPoolExecutor(1) as pool:
        journal = v3_evolve.active(root)
        member = starter_controller.Member(call,binding,args.database_node,journal)
        stop = Event()
        def tick():
            with checkpoint.controller_tick(root):
                assert member.step()=="watch"
        def watch():
            while not stop.wait(1):
                tick()
        def floor():
            return db_promote._lsn(journal.read()["database"]["failover"]["armed"]["floor"])
        tick()
        start = floor()
        def hba():
            return call("exec","deployment/shop-pg","-c","postgres","--","sha256sum","/tmp/v3-hba")
        original = hba()
        def authorize(lab):
            assert voters()==original_nodes and original==hba() and floor()>start and member.state["term"]==1
            # Continue ticking while testing the signed host transition.
            change = installer_witness_smoke.verify_handoff(checked,args,state,installed,root,member,watching=True)
            import test_worker_release
            test_worker_release.Release().exercise("normal",dedicated=True,same_stage="normal",lab=dict(lab,change=change,call=checked,path=state))
            assert voters()==original_nodes
            print("PASS signed same-kit grant and history using the recovered point and live voter UIDs",flush=True)
        task = pool.submit(watch)
        def checked(*cmd,**kw):
            if task.done():
                task.result()
                raise AssertionError("controller stopped during joint recovery")
            return call(*cmd,**kw)
        try:
            with local_writer(args.database_node) as drill:
                writer = drill.version(checked,journal.read())
                assert all(writer[k]==args.writer_image[k] for k in ("platform","build","observed","image","node"))
                exercise(checked,args,state,root.read(),handoff=authorize)
        finally:
            stop.set()
            task.result()
        assert original==hba() and floor()>start and member.state["term"]==1
        print("PASS paired controller advanced WAL in the original term",flush=True)


def exercise(call,args,state,installed,*,handoff=None):
    import checkpoint
    if checkpoint.snapshot(state)!=installed:
        raise ValueError("lab binding changed")
    import core_pg
    import v3_joint
    import v3_recovery
    import v3_restore
    root = Path(tempfile.mkdtemp(dir=Path("/tmp").resolve()))
    try:
        r = v3_recovery.snapshot(state)
        writer = r["name"]+"-pg"
        sql = lambda text:core_pg.sql(call,writer,"supabase_admin",text)
        def get(ref):
            return json.loads(call("get",ref,"-o","json"))
        def storage(phase,host):
            js = Path(__file__).with_name("v3_joint_fixture.cjs").read_text()
            call("exec","deployment/shop-storage","-c","storage","--","node","-e",js,phase,host,timeout=120)
        host = get("service/shop-storage")["spec"]["clusterIP"]
        fixtures(storage,host,sql)
        if "--manager" in sys.argv:
            reload_lab_rest(call,r)
        token = base64.b64decode(get("secret/shop-pg-keys")["data"]["service"])
        (root/"token").write_bytes(token)
        binding = dict(cluster=r["identity"]["cluster"],operation=r["operation"],name=r["name"],
                       namespace=r["namespace"],tokenFile=str(root/"token"),api="https://api.example.test",
                       site="https://site.example.test",authIP=get("service/shop-auth")["spec"]["clusterIP"])
        (root/"binding").write_text(json.dumps(binding))
        for name in ("key","control","master-key"):
            (root/name).write_bytes(base64.b64encode(secrets.token_bytes(32)))
        (root/"master").write_bytes(base64.b64decode((root/"master-key").read_bytes()))
        subprocess.run(["go","test","./apps/manager/cmd/manager","-run","^TestJointLabManager$","-count=1"],
                       env=dict(os.environ,SBI_JOINT_LAB=str(root)),cwd=Path(__file__).resolve().parents[2],check=True)
        refs = b"(SELECT json_agg(to_jsonb(i) ORDER BY id) FROM public.invoices i)"
        if "--drill" in sys.argv:
            sql("ALTER TABLE invoices ADD COLUMN confirmed timestamptz DEFAULT clock_timestamp()")
            refs = b"""json_build_object(
                'lastConfirmedAt',(SELECT to_char(max(confirmed) AT TIME ZONE 'UTC','YYYY-MM-DD"T"HH24:MI:SS.US"Z"') FROM public.invoices),
                'rows',(SELECT count(*) FROM public.invoices),
                'rowsSHA256',(SELECT encode(sha256(convert_to(jsonb_agg(to_jsonb(i) ORDER BY id)::text,'UTF8')),'hex') FROM public.invoices i),
                'sessions',(SELECT count(*) FROM auth.sessions),
                'sessionsSHA256',(SELECT encode(sha256(convert_to(coalesce(jsonb_agg(to_jsonb(s) ORDER BY id)::text,'[]'),'UTF8')),'hex') FROM auth.sessions s))"""
        (root/"refs.sql").write_bytes(refs)
        import hashlib
        a = SimpleNamespace(action="pack",manager=Path(os.environ["SBI_JOINT_MANAGER"]),database=root/"manager.db",
            binding=root/"binding",state=state,repo=root/"repo",bundle=root/"point.enc",key=root/"key",
            control_key=root/"control",master_key=root/"master-key",tenant="stub",bucket="shared-objects",
            authorize_cluster=args.authorize_cluster,writers_drained=True,references=root/"refs.sql",
            references_sha256=hashlib.sha256(refs).hexdigest())
        if "--drill" in sys.argv:
            import v3_joint_drill
            from v3_manager_joint import Policy
            a.repo.mkdir(mode=0o700)
            if "--watch" in sys.argv:
                with v3_recovery.lock(a.repo):
                    observation = v3_joint.SourceGuard(call,state,r)
                    observation.check()
                    v3_recovery.create(call,r,a.repo)
                    observation.check()
                print("verified physical recovery set with live controller",flush=True)
            directory = root/"joint"
            directory.mkdir(mode=0o700)
            bucket = "sbi-restore-"+"a"*16
            if handoff:
                destination = dict(docker_platform=args.writer_image["platform"])
            else:
                destination = dict(restore=dict(node=args.restore_node,uid=get("node/"+args.restore_node)["metadata"]["uid"],
                                                destination=bucket))
            profile = root/"profile"
            cfg = {k:str(getattr(a,k)) for k in ("manager","database","binding","key","master_key","control_key",
                                                 "tenant","bucket","references","references_sha256")}
            profile.write_text(json.dumps(dict(cfg,directory=str(directory),identity=v3_recovery.bind(r),**destination)))
            policy = Policy(SimpleNamespace(state=a.state,repo=a.repo,identity=v3_recovery.bind(r),binding=binding,
                                            kubeconfig="/lab"),profile)
            point = secrets.token_hex(16)
            policy.run(call,r,dict(operationId=point,point=point,scope="joint"))
            print("sealed business point",flush=True)
            storage("replace",host)
            sql("INSERT INTO invoices(id,path) VALUES(2,'after')")
            if handoff:
                report,lab = external_restore(call,policy,r,point,root,a)
            else:
                report = v3_joint_drill.run(call,policy,r,[bucket],dict(rpoSeconds=300,rtoSeconds=3600))
            assert report["status"]=="VERIFIED" and report["rows"]==1 and report["objects"]==2
            assert report["transactionGapSeconds"]>0 and sql("SELECT count(*) FROM invoices")=="2"
            if handoff:
                storage("external",host)
                handoff(lab)
            else:
                assert not call("get","namespace/"+report["namespace"],"--ignore-not-found","-o","json")
                storage("check",host)
            print("PASS", {k:report[k] for k in ("rpoSeconds","rtoSeconds","transactionGapSeconds","sessions")},flush=True)
            return
        if "--manager" in sys.argv:
            import v3_manager_joint_smoke
            seal,result = v3_manager_joint_smoke.exercise(call,r,a,root,binding,args.restore_node,
                                                        lambda:storage("replace",host))
        else:
            seal = v3_joint.execute(call,a)
            storage("replace",host)
            sql("INSERT INTO invoices VALUES(2,'after')")
        print("joint archive sealed",seal["objects"],flush=True)
        assert seal["objects"]==2
        a.action = "restore"
        a.destination = "sbi-restore-"+"a"*16
        a.sha256,a.node = seal["sha256"],args.restore_node
        for key,bad in [("tenant","other"),("sha256","0"*64),("master_key",root/"wrong"),("control_key",root/"wrong")]:
            (root/"wrong").write_bytes(base64.b64encode(secrets.token_bytes(32)))
            attempt = SimpleNamespace(**dict(vars(a),output=root/key,**{key:bad}))
            try:
                v3_joint.execute(call,attempt)
            except ValueError:
                assert not (attempt.output/"COMPLETE").exists()
                pods = json.loads(call("get","pods","-l","sbi-pitr="+r["operation"],"-o","json"))["items"]
                assert [p["metadata"]["uid"] for p in pods]==([result["podUID"]] if "--manager" in sys.argv else [])
            else:
                raise AssertionError("conflict accepted: "+key)
        if "--manager" not in sys.argv:
            a.output = root/"result"
            result = v3_joint.execute(call,a)
        pod = result["pod"]
        restored_pod = get("pod/"+pod)
        assert restored_pod["metadata"]["uid"]==result["podUID"]
        assert restored_pod["spec"]["nodeName"]==a.node!=args.database_node
        restored = a.output/json.loads((a.output/"COMPLETE").read_text())["directory"]
        assert (restored/"functions/invoice/index.ts").read_text()==(args.functions_dir/"invoice/index.ts").read_text()
        assert (restored/"control/manager.db").is_file()
        assert not (restored/"credentials.json").exists()
        import v3_joint_edge_smoke
        snapshot = v3_joint.assets.open_inputs(a.manager,restored,base64.b64decode(a.control_key.read_bytes()),
            v3_recovery.catalog(restored,r,seal["ref"]))
        v3_joint_edge_smoke.verify(restored/"functions",snapshot)
        assert len(result["versions"])==2
        assert sql("SELECT count(*) FROM invoices")=="2"
        storage("check",host)
        if "--manager" in sys.argv:
            import sqlite3
            from contextlib import closing
            path = restored/"control/manager.db"
            with closing(sqlite3.connect(path.as_uri()+"?mode=ro",uri=True)) as db:
                assert db.execute("SELECT username,role,mfa IS NOT NULL FROM admins ORDER BY username").fetchall()==[
                    ("admin","admin",1),("observer","auditor",0)]
                assert not db.execute("SELECT 1 FROM sessions").fetchone()
                assert db.execute("SELECT project,revision,latency_ms FROM cluster_alert_policy").fetchall()==[
                    ("ha.k3s-"+r["operation"],1,400)]
            # The Manager test process and both Unix listeners have exited.
            v3_recovery.source(call,r)
            hosts = {role:get("service/shop-"+role)["spec"]["clusterIP"]
                     for role in ("auth","rest","functions","realtime")}
            script = Path(__file__).with_name("v3_continuity_probe.cjs").read_text()
            outcome = call("exec","deployment/shop-storage","-c","storage","--","node","-e",script,
                           json.dumps(hosts),timeout=60).strip()
            assert outcome==b"verified","Manager-offline continuity failed"
            assert sql("SELECT count(*) FROM continuity_orders")=="1"
            assert checkpoint.snapshot(state)==installed
            v3_recovery.source(call,r)
            print("isolated MFA, roles, alert revision and session revocation verified",flush=True)
            print("Manager offline: login, RLS write/read, invoice and WebSocket verified",flush=True)
        v3_restore.cleanup(call,r,pod,expected_uid=result["podUID"])
        print("isolated DB, old object versions, multipart, function, Manager and credentials verified",flush=True)
    finally:
        import shutil
        shutil.rmtree(root)


if __name__=="__main__":
    if not __debug__:
        raise RuntimeError("assertions required")
    if "--watch" in sys.argv:
        import ssl
        if not ssl.HAS_TLSv1_3 or not {"--witness","--drill"}<=set(sys.argv):
            raise RuntimeError("watch requires TLS 1.3, --witness and --drill")
    os.umask(0o077)
    with tempfile.TemporaryDirectory() as temp:
        fn = Path(temp)/"invoice"
        fn.mkdir()
        (fn/"index.ts").write_text('Deno.serve(() => new Response("invoice-v1"))')
        v3_smoke.run(prepare,after_evolution=run,evolving=True,starter=True,recovery="--watch" not in sys.argv,functions_dir=fn.parent,
                     ssh_hosts={} if "--manager" in sys.argv or "--drill" in sys.argv else None,
                     mixed_mib=3072 if "--witness" in sys.argv else None,bind_images="--watch" in sys.argv or "--bind-images" in sys.argv,
                     register_postgres="--watch" in sys.argv)
