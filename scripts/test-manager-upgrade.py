"""Build a pinned previous Manager, migrate an offline clone, roll back by volume."""
import base64
from contextlib import contextmanager
import json
import os
from pathlib import Path
import secrets
import socket
import sqlite3
import subprocess
import tempfile
import time
import urllib.request

ROOT = Path(__file__).resolve().parents[1]
BASE = "8575c27c23df6478b88acd9de37acef5bb79a04d"


def check(value, message):
    if not value:
        raise RuntimeError(message)


@contextmanager
def running(binary, env, database):
    with socket.socket() as sock:
        sock.bind(("127.0.0.1",0))
        address="127.0.0.1:"+str(sock.getsockname()[1])
    origin="http://"+address
    settings=dict(env, MANAGER_DATABASE_PATH=str(database),MANAGER_LISTEN_ADDR=address,PUBLIC_ORIGIN=origin)
    client=urllib.request.build_opener(urllib.request.ProxyHandler({}))
    def api(path,data=None):
        request=urllib.request.Request(origin+"/api/"+path,
            headers={"Origin":origin,"Content-Type":"application/json"},
            data=json.dumps(data).encode() if data else None)
        with client.open(request,timeout=6) as response:
            return json.load(response)
    worker=subprocess.Popen([binary],env=settings,cwd=database.parent,stdout=subprocess.DEVNULL)
    try:
        for _ in range(100):
            check(worker.poll() is None,"Manager exited")
            try:
                api("setup/status")
                break
            except OSError:
                time.sleep(.1)
        else:
            raise RuntimeError("Manager startup timed out")
        yield api,settings
    finally:
        if worker.poll() is None:
            worker.terminate()
        worker.wait(timeout=25)


def main():
    os.umask(0o077)
    with tempfile.TemporaryDirectory() as tmp:
        root=Path(tmp)
        source=root/"previous"
        source.mkdir()
        archive=subprocess.check_output(["git","archive",BASE,"go.mod","go.sum","apps/manager","internal"],cwd=ROOT)
        subprocess.run(["tar","-xf","-"],input=archive,cwd=source,check=True)
        previous,current=root/"old",root/"new"
        for directory,binary in ((source,previous),(ROOT,current)):
            subprocess.run(["go","build","-buildvcs=false","-o",binary,"./apps/manager/cmd/manager"],
                           cwd=directory,check=True,env=dict(os.environ,GOPROXY="off"))
        env=dict(PATH=os.environ["PATH"],MASTER_ENCRYPTION_KEY=base64.b64encode(secrets.token_bytes(32)).decode(),
                 PROVISIONER_TOKEN=secrets.token_hex(32),PROVISIONER_URL="http://127.0.0.1:1",
                 FUNCTION_UPLOAD_SPOOL_DIR=str(root/"uploads"),TMPDIR=tmp)
        login={"username":"operator","password":secrets.token_hex(24)+"Az!"}
        original,trial=root/"old.db",root/"trial.db"
        with running(previous,env,original) as (api,_):
            api("setup",login)
            check(api("session",login)["username"]=="operator","previous login")
        with sqlite3.connect(original) as old, sqlite3.connect(trial) as clone:
            version=old.execute("SELECT MAX(version) FROM schema_migrations").fetchone()[0]
            old.backup(clone)
        old.close()
        clone.close()
        key=base64.b64encode(secrets.token_bytes(32))
        bundle,target=root/"backup.enc",root/"isolated"
        with running(current,env,trial) as (api,settings):
            check(api("session",login)["username"]=="operator","upgraded login")
            subprocess.run([current,"backup-control-plane",bundle],env=settings,input=key,check=True)
            subprocess.run([current,"restore-control-plane",bundle,target],env=settings,input=key,check=True)
            report=json.loads((target/"inventory.json").read_text())
            check(report["isolated"] and report["schemaVersion"]>version,"missing upgrade or isolation")
            with sqlite3.connect(target/"manager.db") as db:
                check(db.execute("PRAGMA integrity_check").fetchone()==("ok",),"integrity failure")
                check(db.execute("SELECT count(*) FROM sessions").fetchone()==(0,),"session survived")
                check(db.execute("SELECT username FROM admins").fetchall()==[("operator",)],"missing admin")
            db.close()
            check(not (target/"social-grants.db").exists(),"grant ledger restored")
            print("Upgrade",version,"to",report["schemaVersion"],"and isolated recovery verified")
        with sqlite3.connect(original) as old:
            check(old.execute("SELECT MAX(version) FROM schema_migrations").fetchone()==(version,),"old database changed")
            old.execute("DELETE FROM sessions")
        old.close()
        with running(previous,env,original) as (api,_):
            check(api("session",login)["username"]=="operator","rollback login")
        print("Rollback to pinned Manager and pre-upgrade database verified")


if __name__=="__main__":
    main()
