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


def run(call,args,journal,join):
    if "--witness" in sys.argv:
        import starter_evolve
        join("mixed")
        starter_evolve.start(call,journal,args.replica_node[0],None,role="mixed")
        join("witness")
        starter_evolve.start(call,journal,*args.replica_node,role="mixed")
    join("restore")
    import core_pg
    import v3_joint
    import v3_recovery
    import v3_restore
    root = Path(tempfile.mkdtemp(dir=Path("/tmp").resolve()))
    try:
        r = v3_recovery.snapshot(journal.path)
        writer = r["name"]+"-pg"
        sql = lambda text:core_pg.sql(call,writer,"supabase_admin",text)
        def get(ref):
            return json.loads(call("get",ref,"-o","json"))
        def storage(phase,host):
            js = Path(__file__).with_name("v3_joint_fixture.cjs").read_text()
            call("exec","deployment/shop-storage","-c","storage","--","node","-e",js,phase,host,timeout=120)
        host = get("service/shop-storage")["spec"]["clusterIP"]
        storage("initial",host)
        print("Storage fixtures created",flush=True)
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
        sql("""CREATE TABLE invoices(id int PRIMARY KEY, path text); INSERT INTO invoices VALUES(1,'invoice.bin')""")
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
            binding=root/"binding",state=journal.path,repo=root/"repo",bundle=root/"point.enc",key=root/"key",
            control_key=root/"control",master_key=root/"master-key",tenant="stub",bucket="shared-objects",
            authorize_cluster=args.authorize_cluster,writers_drained=True,references=root/"refs.sql",
            references_sha256=hashlib.sha256(refs).hexdigest())
        if "--drill" in sys.argv:
            import v3_joint_drill
            from v3_manager_joint import Policy
            a.repo.mkdir(mode=0o700)
            directory = root/"joint"
            directory.mkdir(mode=0o700)
            bucket = "sbi-restore-"+"a"*16
            target = dict(node=args.restore_node,uid=get("node/"+args.restore_node)["metadata"]["uid"],
                          destination=bucket)
            profile = root/"profile"
            cfg = {k:str(getattr(a,k)) for k in ("manager","database","binding","key","master_key","control_key",
                                                 "tenant","bucket","references","references_sha256")}
            profile.write_text(json.dumps(dict(cfg,directory=str(directory),identity=v3_recovery.bind(r),restore=target)))
            policy = Policy(SimpleNamespace(state=a.state,repo=a.repo,identity=v3_recovery.bind(r),binding=binding,
                                            kubeconfig="/lab"),profile)
            point = secrets.token_hex(16)
            policy.run(call,r,dict(operationId=point,point=point,scope="joint"))
            print("sealed business point",flush=True)
            storage("replace",host)
            sql("INSERT INTO invoices(id,path) VALUES(2,'after')")
            report = v3_joint_drill.run(call,policy,r,[bucket],dict(rpoSeconds=300,rtoSeconds=3600))
            assert report["status"]=="VERIFIED" and report["rows"]==1 and report["objects"]==2
            assert report["transactionGapSeconds"]>0 and sql("SELECT count(*) FROM invoices")=="2"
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
        assert get("pod/"+pod)["spec"]["nodeName"]==a.node!=args.database_node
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
        v3_restore.cleanup(call,r,pod)
        print("isolated DB, old object versions, multipart, function, Manager and credentials verified",flush=True)
    finally:
        import shutil
        shutil.rmtree(root)


if __name__=="__main__":
    if not __debug__:
        raise RuntimeError("assertions required")
    os.umask(0o077)
    with tempfile.TemporaryDirectory() as temp:
        fn = Path(temp)/"invoice"
        fn.mkdir()
        (fn/"index.ts").write_text('Deno.serve(() => new Response("invoice-v1"))')
        v3_smoke.run(run,evolving=True,starter=True,recovery=True,functions_dir=fn.parent,
                     ssh_hosts={} if "--manager" in sys.argv or "--drill" in sys.argv else None,
                     mixed_mib=3072 if "--witness" in sys.argv else None)
