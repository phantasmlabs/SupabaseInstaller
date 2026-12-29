"""Run the real authenticated Manager route and both Unix socket handlers in a private lab."""
import base64
from contextlib import ExitStack
import json
import os
from pathlib import Path
import shutil
import socketserver
import subprocess
import sys
import tempfile
import threading
import time
import uuid
from unittest.mock import patch

import core_pg
import project_worker
import release
import v3_manager_backup as manager
import v3_recovery as recovery
import v3_restore


def verify(call,args,journal):
    with ExitStack() as stack:
        temp = "/private/tmp" if sys.platform=="darwin" else "/tmp"
        root = Path(stack.enter_context(tempfile.TemporaryDirectory(dir=temp)))
        repo = root/"repo"
        repo.mkdir(mode=0o700)
        r = recovery.snapshot(journal.path)
        layout = r["identity"]
        binding = dict(name=r["name"],namespace=r["namespace"],cluster=layout["cluster"],operation=r["operation"])
        token = root/"token"
        claims = base64.urlsafe_b64encode(b'{"role":"service_role","exp":4110000000}').rstrip(b'=')
        token.write_bytes(b'header.'+claims+b'.signature')
        (root/"binding.json").write_text(json.dumps(dict(binding,api="https://api.example.test",
            site="https://site.example.test",authIP="10.43.0.13",tokenFile=str(token))))
        # Only substitute kubectl transport to reach Docker's private network.
        stack.enter_context(patch.object(release,"kubectl",return_value=call))
        service = manager.Backups(binding,journal.path,repo,"/lab")
        cfg = dict(service.binding,state=str(root/"worker"),backupSocket=str(root/"backup.sock"),
                   uid=layout["namespaceUID"],kubeconfig="/lab",v3View=True,readOnly=True)
        worker = project_worker.Project(cfg)
        for path,handler,attr,obj in [(cfg["backupSocket"],manager.Handler,"backups",service),
                (str(root/(worker.id+".sock")),project_worker.Handler,"project",worker)]:
            server = stack.enter_context(socketserver.UnixStreamServer(path,handler))
            setattr(server,attr,obj)
            threading.Thread(target=server.serve_forever,daemon=True).start()
            stack.callback(server.shutdown)

        def sql(statement):
            return core_pg.sql(call,r["database"]["failover"]["primary"],"supabase_admin",statement)
        witness = layout.get("witness")
        if witness:
            import core_apps_smoke
            import starter_evolve
            import v3_apps
            starter_evolve.guard(call,layout,r["operation"])
            starter_evolve.live_witness(call,layout)
            v3_apps.wait_tenant(call,r["name"])
            session = core_apps_smoke.verify(call,"shop-storage",None)
            path = "/".join([str(uuid.uuid4()),"lab",str(uuid.uuid4()),str(uuid.uuid4())])
            host = json.loads(call("get","service/shop-storage","-o","json"))["spec"]["clusterIP"]
            def storage(action,**kwargs):
                script = "\n;".join(Path(__file__).with_name(f).read_text()
                                    for f in ("storage_recovery.cjs","manager_recovery_object.cjs"))
                return json.loads(call("exec","-i","deployment/shop-storage","-c","storage","--",
                    "node","-e",script,"drill",body=json.dumps(dict(action=action,path=path,**kwargs)).encode()))
            assert storage("prepare",host=host)["uploaded"]
            version_query = f"SELECT version FROM storage.objects WHERE bucket_id='bgsgs-player-files' AND name='{path}'"
            version = sql(version_query)
            assert str(uuid.UUID(version))==version
            assert args.restore_node not in {n["name"] for n in (layout["db"],*layout["replicas"],witness)}
            assert len(layout["replicas"]) == 1
            evidence = """SELECT (SELECT count(*) FROM auth.users WHERE email='test@example.com'),
                (SELECT count(*) FROM storage.objects WHERE bucket_id='orders' AND name='file.bin'),
                (SELECT count(*) FROM auth.refresh_tokens)"""
            expected = sql(evidence)
            users,objects,tokens = map(int,expected.split("|"))
            assert users==objects==1 and tokens>0
        sql("CREATE TABLE recovery_orders(id int PRIMARY KEY); INSERT INTO recovery_orders VALUES(1)")
        print("Manager backup with",len(layout["replicas"]),"registered receivers",flush=True)
        start = time.monotonic()
        subprocess.run(["go","test","./apps/manager/internal/httpapi","-run","^TestDisposableManagerRecovery$",
                        "-count=1","-timeout=7m"],cwd=Path(__file__).resolve().parents[2],check=True,
                       env=dict(os.environ,SBI_DISPOSABLE_RECOVERY=str(root)))
        ref = service.jobs[0]["backupId"]
        print("Manager verified archive in",round(time.monotonic()-start,1),"s",flush=True)
        with recovery.lock(repo):
            sql("INSERT INTO recovery_orders VALUES(2)")
            target = sql(recovery.CLOCK)
            sql("INSERT INTO recovery_orders VALUES(3)")
            item = recovery.seal(call,r,repo,ref)
            assert item["archive"]["segments"] > 0
            start = time.monotonic()
            archive = repo
            if witness:
                meta = item["meta"]
                point = dict(system=meta["system"],manifest=meta["sha256"],at=target,timeline=meta["timeline"])
                receipt = storage("archive",version=version,point=point)
                assert all(receipt[k]==v for k,v in point.items())
                archive = root/"transferred"
                shutil.copytree(repo,archive)
                assert recovery.catalog(archive,r,ref)==item
                try:
                    recovery.restore(call,dict(r,keysUID="foreign"),archive,ref,target,args.restore_node)
                except ValueError:
                    pass
                else:
                    raise AssertionError("foreign project keys accepted")
                assert not json.loads(call("get","pods","-l","sbi-pitr="+r["operation"],"-o","json"))["items"]
            pod = recovery.restore(call,r,archive,ref,target,getattr(args,"restore_node",args.database_node))
            if witness:
                live = json.loads(call("get","pod/"+pod,"-o","json"))
                assert live["spec"]["nodeName"] == args.restore_node
                assert call("exec",pod,"--","psql","-XAtq","-h","/tmp","-U","supabase_admin",
                            "-d","postgres","-c",evidence).decode().strip()==expected
                restored = call("exec",pod,"--","psql","-XAtq","-h","/tmp","-U","supabase_admin",
                                "-d","postgres","-c",version_query).decode().strip()
                assert restored==version
                assert storage("stage",version=restored,receipt=receipt)==dict(verified=1,created=1)
                print("K3 versioned object verified in an independent target bucket",flush=True)
                starter_evolve.guard(call,layout,r["operation"])
                starter_evolve.live_witness(call,layout)
                core_apps_smoke.verify(call,"shop-storage",session)
                print("K3 foreign keys rejected, Auth and Storage catalog restored on separate node",flush=True)
            query = "SELECT string_agg(id::text,',' ORDER BY id) FROM recovery_orders"
            assert call("exec",pod,"--","psql","-XAtq","-h","/tmp","-U","supabase_admin","-d","postgres",
                        "-c",query+"; SELECT pg_is_in_recovery() AND current_setting('transaction_read_only')='on'").strip()==b"1,2\nt"
            assert sql(query)=="1,2,3"
            print("Isolated PITR verified in",round(time.monotonic()-start,1),"s, source unchanged",flush=True)
            v3_restore.cleanup(call,r,pod)

        # Fault only the disposable three-data-node lab, after verifying recovery.
        # The remaining quorum stream must not authorize a two-receiver backup.
        if len(layout["replicas"]) == 2:
            state = r["database"]["failover"]
            ref = state["receiverNames"][1]
            assert ref == "shop-pg-c" and layout["cluster"] == args.authorize_cluster
            name = "deployment/"+ref
            call("scale",name,"--current-replicas=1","--replicas=0")
            core_pg.wait(lambda: sql("SELECT count(*) FROM pg_stat_replication WHERE usename='sbi_stream'")=="1")
            existing = set(repo.glob("set-*"))
            service.handle(dict(service.binding,action="backup"))
            service.thread.join(timeout=60)
            assert service.jobs[0]["status"]=="FAILED" and not service.jobs[0]["verified"]
            assert existing == set(repo.glob("set-*")) and sql(query)=="1,2,3"
            print("K3D missing receiver blocked before a new backup",flush=True)
