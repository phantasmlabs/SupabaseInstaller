"""Disposable Manager HTTP -> project socket -> backup socket -> real V3 nodes."""
from contextlib import ExitStack, closing
import json
import os
from pathlib import Path
import shutil
import socketserver
import sqlite3
import subprocess
import threading
import time
import traceback
from unittest.mock import patch

import core_pg
import project_worker
import release
import v3_joint_cut
import v3_manager_backup as manager
import v3_recovery as recovery


def exercise(call,r,a,root,binding,node,replace):
    with ExitStack() as stack:
        a.repo.mkdir(mode=0o700)
        directory = root/"joint"
        directory.mkdir(mode=0o700)
        target = dict(node=node,uid=json.loads(call("get","node/"+node,"-o","json"))["metadata"]["uid"],
                      destination="sbi-restore-"+"a"*16)
        profile = root/"profile"
        cfg = {k:str(getattr(a,k)) for k in ("manager","database","binding","key","master_key","control_key",
                                             "tenant","bucket","references","references_sha256")}
        profile.write_text(json.dumps(dict(cfg,directory=str(directory),identity=recovery.bind(r),restore=target)))
        acquiring = threading.Event()
        def transport(*args,**kwargs):
            if v3_joint_cut.BARRIER.encode() in (kwargs.get("body") or b""):
                acquiring.set()
            return call(*args,**kwargs)
        stack.enter_context(patch.object(release,"kubectl",return_value=transport))
        service = manager.Backups(binding,a.state,a.repo,"/lab",profile)
        original_run = service.joint.run
        def diagnostic_run(*args,**kwargs):
            try:
                return original_run(*args,**kwargs)
            except Exception as exc:
                # Never print exception text, command arguments or object data.
                trace = [(Path(f.filename).name,f.lineno) for f in traceback.extract_tb(exc.__traceback__)]
                print("joint stop",service.joint.phase,type(exc).__name__,trace,flush=True)
                raise
        service.joint.run = diagnostic_run
        worker = project_worker.Project(dict(service.binding,state=str(root/"worker"),backupSocket=str(root/"b.sock"),
                uid=r["identity"]["namespaceUID"],kubeconfig="/lab",v3View=True,readOnly=True))
        for path,handler,attr,obj in [(root/"b.sock",manager.Handler,"backups",service),
                (root/(worker.id+".sock"),project_worker.Handler,"project",worker)]:
            server = stack.enter_context(socketserver.UnixStreamServer(str(path),handler))
            setattr(server,attr,obj)
            threading.Thread(target=server.serve_forever,daemon=True).start()
            stack.callback(server.shutdown)
        writer = r["name"]+"-pg"
        sql = lambda q:core_pg.sql(call,writer,"supabase_admin",q)
        try:
            sql(v3_joint_cut.BARRIER+"SELECT 1/0;")
        except RuntimeError:
            assert sql("BEGIN; LOCK TABLE public.invoices, storage.objects IN ROW EXCLUSIVE MODE NOWAIT; ROLLBACK; SELECT 1;")=="1"
        else:
            raise AssertionError("cut failure ignored")
        # Extend only the lab's observation interval. Every production assertion still runs.
        stack.enter_context(patch.object(v3_joint_cut,"BARRIER",v3_joint_cut.BARRIER+
                                        "DO $$ BEGIN PERFORM pg_sleep(6); END $$;\n"))
        command = ["go","test","./apps/manager/internal/httpapi","-run","^TestDisposableManagerJoint$",
                   "-count=1","-timeout=16m"]
        with subprocess.Popen(command,env=dict(os.environ,SBI_DISPOSABLE_JOINT=str(root)),
                              cwd=Path(__file__).resolve().parents[2]) as proc:
            try:
                deadline = time.monotonic()+420
                observed = False
                while proc.poll() is None and time.monotonic()<deadline:
                    if service.jobs and service.jobs[0]["status"]!="RUNNING":
                        break
                    if not observed and acquiring.wait(.5):
                        try:
                            locked = sql("""SELECT count(*) FROM pg_locks WHERE granted AND mode='ShareLock'
                                AND relation IN ('public.invoices'::regclass,'storage.objects'::regclass)""")
                        except RuntimeError:
                            # Only the independent observer may re-sample. Never retry the operation.
                            time.sleep(.3)
                            continue
                        if locked!="2":
                            time.sleep(.3)
                            continue
                        with closing(sqlite3.connect(a.database,timeout=0)) as db:
                            try:
                                db.execute("BEGIN IMMEDIATE")
                            except sqlite3.OperationalError as exc:
                                assert "locked" in str(exc)
                            else:
                                raise AssertionError("Manager write was not blocked")
                        for table in ("storage.objects","public.invoices"):
                            assert sql(f"""DO $$ BEGIN LOCK TABLE {table} IN ROW EXCLUSIVE MODE NOWAIT;
                                RAISE EXCEPTION 'writer admitted'; EXCEPTION WHEN lock_not_available THEN NULL;
                                END $$; SELECT 'blocked';""")=="blocked"
                        observed = True
                        print("Storage, business and Manager write barriers verified",flush=True)
                    time.sleep(.4)
                assert observed and service.jobs[0]["status"]=="SUCCEEDED",service.joint.phase
                seal = service.joint.point(service.jobs[0]["point"])
                a.bundle = service.joint.bundle(seal["point"])
                with closing(sqlite3.connect(a.database,timeout=0)) as db:
                    db.execute("BEGIN IMMEDIATE")
                    db.rollback()
                replace()
                sql("INSERT INTO invoices VALUES(2,'after')")
                print("writes resumed, starting authenticated isolated restore",flush=True)
                observed_at=sql(recovery.CLOCK)
                age=(recovery.utc(observed_at)-recovery.utc(seal["target"])).total_seconds()
                assert age>=0
                restore_start=time.monotonic()
                (root/"updated").touch()
                assert proc.wait(timeout=460)==0
                restore_elapsed=time.monotonic()-restore_start
            finally:
                if proc.poll() is None:
                    if service.jobs and service.jobs[0]["status"]=="FAILED":
                        proc.wait(timeout=10)
                    else:
                        proc.terminate()
                if service.thread:
                    service.thread.join(timeout=120)
        a.output = directory/("restore-"+service.jobs[0]["operationId"])
        # CLI and Manager use the same ciphertext format. Exercise registration
        # of a transferred copy and a separately retained original receipt.
        old = {k:seal[k] for k in ("sha256","phase","ref","objects","target")}
        (root/"receipt").write_text(json.dumps(old))
        shutil.copyfile(a.bundle,service.joint.bundle(old["sha256"][:32]))
        imported = service.joint.import_receipt(call,r,root/"receipt")
        assert imported["verified"] and service.joint.point(imported["point"])["sha256"]==seal["sha256"]
        print("previous joint format authenticated and registered",flush=True)
        complete = json.loads((a.output/"COMPLETE").read_bytes())
        # Damage only the transferred laboratory copy after registration.
        with service.joint.bundle(imported["point"]).open("ab") as f:
            f.write(b"tampered")
        attempt = worker.handle(dict(service.binding,action="jointRestore",point=imported["point"]))
        service.thread.join(timeout=90)
        failed = service.jobs[0]
        assert failed["operationId"]==attempt["operationId"]
        assert failed["status"]=="FAILED" and not failed["verified"],failed["status"]
        assert "bundle authentication" in failed["failure"],failed["failure"]
        assert not (directory/("restore-"+failed["operationId"])/"COMPLETE").exists()
        pods = json.loads(call("get","pods","-l","sbi-pitr="+r["operation"],"-o","json"))["items"]
        assert [p["metadata"]["uid"] for p in pods]==[complete["podUID"]]
        print("changed transfer rejected before launching a restore pod",flush=True)
        print("Manager isolated restore timing",json.dumps(dict(
            target=seal["target"],observedAt=observed_at,rpoSeconds=age,
            restoreJobSeconds=round(restore_elapsed,3))),flush=True)
        return seal,complete
