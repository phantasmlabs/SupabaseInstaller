"""Offline 064 -> current -> 064 -> current with both pinned Manager binaries.

Uses only private, synthetic catalogs, loopback HTTP and a local status socket.
No production data, Docker socket, systemd credentials or kubeconfig required.
"""
import base64
from contextlib import closing, contextmanager
import fcntl
import http.cookiejar
import json
import os
from pathlib import Path
import runpy
import secrets
import socket
import socketserver
import sqlite3
import subprocess
import tempfile
import threading
import time
import urllib.error
import urllib.request
import uuid

ROOT = Path(__file__).resolve().parents[1]
running = runpy.run_path(str(ROOT / "scripts/test-manager-upgrade.py"))["running"]
BASES = {"standalone": "0c7a97f4f95e4f2b81dc7c68bfc4ee786360680c",
         "cluster": "b2089626407c4a131d154f72689a54af789d61fb"}


def build(directory, binary):
    subprocess.run(["go", "build", "-buildvcs=false", "-o", binary, "./apps/manager/cmd/manager"],
                   env=dict(os.environ, GOPROXY="off"), cwd=directory, check=True)


@contextmanager
def bound_socket(env, root):
    token = root / "token"
    claims = json.dumps(dict(role="service_role", exp=int(time.time()) + 600)).encode()
    token.write_bytes(b"test." + base64.urlsafe_b64encode(claims).rstrip(b"=") + b".test")
    b = dict(name="shop", namespace="lab", operation=secrets.token_hex(16), cluster=str(uuid.uuid4()),
             site="https://site.example.test", api="https://api.example.test", authIP="10.43.0.11",
             storageIP="10.43.0.12", tokenFile=str(token))
    path = root / "binding"
    path.write_text(json.dumps(b))
    sock = str(root / "status.sock")
    env.update(CLUSTER_PROJECT_BINDING_FILE=str(path), MANAGER_PROJECT_ONLY="1", PROJECT_SERVERS_SOCKET=sock)

    class Handler(socketserver.StreamRequestHandler):
        def handle(self):
            if json.loads(self.rfile.readline(4096)) == dict(project=b["name"], cluster=b["cluster"],
                    namespace=b["namespace"], id="ha.k3s-" + b["operation"], request=dict(action="status")):
                self.wfile.write(json.dumps(dict(cluster=b["cluster"], nodes=[dict(name="a"),dict(name="b")],
                    health=dict(at=int(time.time()),quorum="ready",voters=2,controller="disabled",
                                writer="a",sync=1,expected=1,gateway="ready",external="ready"))).encode() + b"\n")

    with socketserver.UnixStreamServer(sock, Handler) as server:
        threading.Thread(target=server.serve_forever, daemon=True).start()
        try:
            yield
        finally:
            server.shutdown()


def seed_local(path):
    # A stopped local project with matching canonical and historical revisions.
    with closing(sqlite3.connect(path)) as db, db:
        db.executescript("""
        INSERT INTO projects(id,name,slug,domain,site_url,status,health,supabase_version,
          preset,services_json,created_at,updated_at,config_revision,last_good_revision)
          VALUES('shop','Shop','shop','shop.example.test','https://shop.example.test','STOPPED',
            'UNKNOWN','v0.8.7','compact','{}','2026-01-01T00:00:00Z','2026-01-01T00:00:00Z',47,47);
        INSERT INTO project_deployments(project_id,mode,node_id,generation) VALUES('shop','standalone','local',1);
        INSERT INTO project_configuration(project_id,config_json,updated_at) VALUES('shop','{"revision":47}','2026-01-01T00:00:00Z');
        INSERT INTO project_configs(project_id,section,revision,config_json,created_at) VALUES('shop','aggregate',47,'{"revision":47}','2026-01-01T00:00:00Z');
        """)


def inspect(path, version, original=None):
    # macOS system SQLite needs to create the WAL index on first opening
    # a stopped WAL-mode database. Never create the DB or write catalog data.
    with closing(sqlite3.connect(path.as_uri() + "?mode=rw", uri=True)) as db:
        db.execute("PRAGMA query_only=ON")
        assert db.execute("PRAGMA integrity_check").fetchall() == [("ok",)]
        assert not db.execute("PRAGMA foreign_key_check").fetchall()
        assert db.execute("SELECT max(version) FROM schema_migrations").fetchone() == (version,)
        state = [db.execute("SELECT " + q).fetchall() for q in (
            "id,username,password_hash,must_change_password FROM admins", "* FROM k3s_social_bindings",
            "* FROM project_configuration", "* FROM project_deployments", "* FROM recovery_codes")]
        if original is not None:
            assert state == original
        if version == 68:
            assert db.execute("SELECT role,mfa FROM admins").fetchall() == [("admin", None)]
        return state


def exercise(mode, previous, current, root, env):
    source = root / "manager.db"
    candidate = root / "candidate"
    rollback = root / "rollback"
    login = dict(username="operator", password=secrets.token_hex(20) + "Az!")

    def stage(path, target, old=None, *, reject=False, key=None, monitor=False):
        args = ["stage-upgrade"] if old is None else ["stage-rollback-monitor" if monitor else "stage-rollback", old]
        result = subprocess.run([current, *args, target], cwd=root,
            env=dict(env, MANAGER_DATABASE_PATH=str(path)), timeout=25,
            input=key or env["MASTER_ENCRYPTION_KEY"].encode(), capture_output=True)
        if reject:
            assert result.returncode != 0 and not target.exists()
        else:
            assert result.returncode == 0, result.stderr[-220:]

    def preview(path):
        proc=subprocess.run([current,"inspect-upgrade"],cwd=root,
            env=dict(env,MANAGER_DATABASE_PATH=str(path)),input=env["MASTER_ENCRYPTION_KEY"].encode(),
            capture_output=True,timeout=15)
        if mode=="standalone":
            assert proc.returncode!=0 and not proc.stdout # deliberately incomplete stopped project without credentials
            return
        assert proc.returncode==0 and b"password" not in proc.stdout,proc.stderr[-250:]
        return json.loads(proc.stdout)

    def preview_rollback(path, accepted):
        proc = subprocess.run([current,"inspect-rollback",source], cwd=root,
            env=dict(env,MANAGER_DATABASE_PATH=str(path)),input=env["MASTER_ENCRYPTION_KEY"].encode(),
            capture_output=True,timeout=20)
        assert (proc.returncode == 0) == accepted and not proc.stdout, proc.stderr[-210:]

    def gated_boot(path, *, project=False):
        pin = secrets.token_hex(32)
        wait = path.parent/("upgrade-"+pin+".waiting")
        allow = path.parent/("upgrade-"+pin+".release")
        with socket.socket() as sock:
            sock.bind(("127.0.0.1",0))
            address = sock.getsockname()
        origin = "http://127.0.0.1:"+str(address[1])
        opts = dict(env, MANAGER_DATABASE_PATH=str(path), MANAGER_LISTEN_ADDR=origin[7:],
                    PUBLIC_ORIGIN=origin, SBI_UPGRADE_GATE=pin, SBI_EXPECT_EXISTING_MANAGER="1")
        if project:
            binding = json.loads(Path(env["CLUSTER_PROJECT_BINDING_FILE"]).read_bytes())
            opts["SBI_PROJECT_INVENTORY"] = binding["operation"]
        worker = subprocess.Popen([current], env=opts, cwd=root, stdout=subprocess.DEVNULL)
        try:
            for _ in range(120):
                assert worker.poll() is None
                if wait.exists() and wait.read_text()==pin:
                    break
                time.sleep(.05)
            else:
                raise AssertionError("missing maintenance receipt")
            with socket.socket() as sock:
                assert sock.connect_ex(address)!=0
            stage(path,root/"busy",source,reject=True)
            preview_rollback(path,True)
            allow.write_text(pin)
            allow.chmod(0o444)
            for _ in range(120):
                try:
                    with urllib.request.build_opener(urllib.request.ProxyHandler({})).open(
                            origin+"/health/live",timeout=2) as response:
                        assert response.status==204
                        break
                except OSError:
                    time.sleep(.05)
            else:
                raise AssertionError("gated service did not open")
            if project:
                # Run the real HTTP middleware against the exact file held by
                # the Installer. A busy guard must not replay a request on unlock.
                client = urllib.request.build_opener(urllib.request.ProxyHandler({}),
                    urllib.request.HTTPCookieProcessor(http.cookiejar.CookieJar()))
                request = urllib.request.Request(origin + "/api/session", data=json.dumps(login).encode(),
                    headers={"Origin":origin, "Content-Type":"application/json"})
                with client.open(request,timeout=6) as response:
                    assert json.load(response)["username"] == login["username"]
                url = origin+"/api/projects/ha.k3s-"+binding["operation"]+"/servers"
                with allow.open("rb") as receipt:
                    fcntl.flock(receipt, fcntl.LOCK_EX | fcntl.LOCK_NB)
                    try:
                        client.open(url,timeout=6)
                    except urllib.error.HTTPError as err:
                        assert err.code == 409 and b"INSTALLER_MAINTENANCE" in err.read()
                    else:
                        raise AssertionError("project request escaped Installer maintenance")
                with client.open(url,timeout=6) as response:
                    assert response.status == 200 and json.load(response)["cluster"] == binding["cluster"]
                print("Admitted Manager verified project lock and release on the same process",flush=True)
        finally:
            worker.terminate()
            worker.wait(timeout=15)

    def check_login(binary, path):
        settings_env = dict(env, SBI_EXPECT_EXISTING_MANAGER="1") if binary == current else env
        with running(binary, settings_env, path) as (api, settings):
            assert api("session", login)["username"] == "operator"
            if mode == "cluster":
                with urllib.request.build_opener(urllib.request.ProxyHandler({})).open(
                        settings["PUBLIC_ORIGIN"] + "/health/ready", timeout=4) as resp:
                    assert resp.status == 204

    with running(previous, env, source) as (api, _):
        api("setup", login)
        assert api("session", login)["username"] == "operator"
        stage(source, candidate, reject=True)  # still locked
    if mode == "standalone":
        seed_local(source)
    baseline = inspect(source, 64)
    original_report=preview(source)
    stage(source, candidate, reject=True, key=base64.b64encode(secrets.token_bytes(32)))
    if mode == "cluster":
        token = root / "token"
        value = token.read_bytes()
        token.write_bytes(value + b"changed")
        stage(source, candidate, reject=True)
        token.write_bytes(value)
    else:
        with closing(sqlite3.connect(source)) as db, db:
            db.execute("UPDATE projects SET config_revision=48")
        stage(source, candidate, reject=True)
        with closing(sqlite3.connect(source)) as db, db:
            db.execute("UPDATE projects SET config_revision=47")
    for wrong in (root / "missing.db", source):
        refused = subprocess.run([current], cwd=root, env=dict(env, MANAGER_DATABASE_PATH=str(wrong),
                              SBI_EXPECT_EXISTING_MANAGER="1", MANAGER_LISTEN_ADDR="127.0.0.1:0"),
                              timeout=10, capture_output=True)
        assert refused.returncode != 0 and b"refusing setup" in refused.stderr
    assert not (root / "missing.db").exists()
    stage(source, candidate)
    trial = candidate / "manager.db"
    inspect(trial, 68, baseline)
    report=preview(trial)
    if mode=="cluster":
        assert original_report["schema"]==64 and dict(original_report,schema=68)==report
    with closing(sqlite3.connect(trial)) as db, db:
        assert db.execute("SELECT count(*) FROM sessions").fetchone() == (0,)
        original, = db.execute("SELECT proof FROM manager_upgrade_identity").fetchone()
        db.execute("UPDATE manager_upgrade_identity SET proof=zeroblob(32)")
    stage(trial, root / "wrong-proof", source, reject=True)
    with closing(sqlite3.connect(trial)) as db, db:
        db.execute("UPDATE manager_upgrade_identity SET proof=?", (original,))
    wrong_key = dict(env, MANAGER_DATABASE_PATH=str(trial), SBI_EXPECT_EXISTING_MANAGER="1",
                     MANAGER_LISTEN_ADDR="127.0.0.1:0", MASTER_ENCRYPTION_KEY=base64.b64encode(os.urandom(32)).decode())
    refused = subprocess.run([current],cwd=root,env=wrong_key,timeout=10,capture_output=True)
    assert refused.returncode != 0 and b"refusing setup" in refused.stderr
    if mode=="cluster":
        # This project has neither OAuth nor MFA yet. Its staged key identity
        # must survive encrypted backup and an isolated restore on its own.
        control = base64.b64encode(os.urandom(32))
        snapshot, isolated = root/"control.enc", root/"offline"
        for command in (["backup-control-plane",snapshot],["restore-control-plane",snapshot,isolated]):
            subprocess.run([current,*command],env=dict(env,MANAGER_DATABASE_PATH=str(trial)),
                           input=control,timeout=25,capture_output=True,check=True)
        project = "ha.k3s-"+json.loads((root/"binding").read_text())["operation"]
        for valid in (False,True):
            master=base64.b64decode(env["MASTER_ENCRYPTION_KEY"]) if valid else os.urandom(32)
            result=subprocess.run([current,"joint-check-manager",isolated/"manager.db",project],
                                  env=env,input=master,timeout=25,capture_output=True)
            assert (result.returncode==0)==valid
        stage(isolated/"manager.db", root/"unsafe-isolated",source,reject=True)
    if mode == "cluster":
        # A successful GET /servers persists a health observation. Exercise
        # the reader in its own staged catalog, never erase it for rollback.
        stage(source,root / "project-reader")
        gated_boot(root / "project-reader/manager.db",project=True)
    gated_boot(trial)
    check_login(current, trial)
    old = subprocess.run([previous], cwd=root, env=dict(env, MANAGER_DATABASE_PATH=str(trial),
                         MANAGER_LISTEN_ADDR="127.0.0.1:0"), timeout=10, capture_output=True)
    assert old.returncode != 0 and b"schema is newer" in old.stderr
    stage(trial, rollback, source)
    restored = rollback / "manager.db"
    inspect(restored, 64, baseline)
    with closing(sqlite3.connect(restored)) as db:
        assert db.execute("SELECT count(*) FROM sessions").fetchone() == (0,)
    check_login(previous, restored)
    stage(restored, root / "again")
    check_login(current, root / "again/manager.db")
    if mode=="cluster":
        with closing(sqlite3.connect(trial)) as db, db:
            db.execute("INSERT INTO cluster_alert_state VALUES(?, 'health',123,'lag',0)",(project,))
            db.execute("INSERT INTO cluster_audit VALUES('event',?,'monitor','health',123,123,'alert','lag')",(project,))
        stage(trial,root/"strict",source,reject=True)
        with closing(sqlite3.connect(trial)) as db, db:
            db.execute("INSERT INTO alert_outbox(event) VALUES('event')")
        preview_rollback(trial,False)
        with closing(sqlite3.connect(trial)) as db, db:
            db.execute("DELETE FROM alert_outbox")
            db.execute("UPDATE cluster_alert_state SET notified=1")
        preview_rollback(trial,False)
        with closing(sqlite3.connect(trial)) as db, db:
            db.execute("UPDATE cluster_alert_state SET notified=0")
        preview_rollback(trial,True)
        carried=root/"carried"
        stage(trial,carried,source,monitor=True)
        check_login(previous,carried/"manager.db")
        stage(carried/"manager.db",root/"migrated")
        with closing(sqlite3.connect(root/"migrated/manager.db")) as db:
            assert db.execute("SELECT project,details FROM cluster_audit").fetchall()==[(project,"lag")]
            assert db.execute("SELECT project,alarms,notified FROM cluster_alert_state").fetchall()==[(project,"lag",0)]
        with closing(sqlite3.connect(trial)) as db, db:
            db.execute("UPDATE cluster_audit SET actor='operator'")
        preview_rollback(trial,False)
        stage(trial,root/"user-change",source,monitor=True,reject=True)
    with closing(sqlite3.connect(trial)) as db, db:
        db.execute("UPDATE admins SET role='disabled'")
    preview_rollback(trial,False)
    stage(trial, root / "unsafe", source, reject=True)
    stage(trial, root / "unsafe-monitor", source, monitor=True,reject=True)
    inspect(source, 64, baseline)
    print(mode, BASES[mode][:8], "064 -> 068 -> 064 -> 068, login, locks, identity and drift verified", flush=True)


def main():
    if not __debug__:
        raise RuntimeError("assertions required")
    os.umask(0o077)
    with tempfile.TemporaryDirectory() as tmp:
        build_dir = Path(tmp)
        current = build_dir / "current"
        build(ROOT, current)
        for mode, ref in BASES.items():
            directory = build_dir / mode
            directory.mkdir()
            src = subprocess.check_output(["git", "archive", ref, "go.mod", "go.sum", "apps/manager", "internal"], cwd=ROOT)
            subprocess.run(["tar", "-xf", "-"], input=src, cwd=directory, check=True)
            previous = directory / "previous"
            build(directory, previous)
            with tempfile.TemporaryDirectory(dir="/tmp", prefix="sbi-offline-") as name:
                root = Path(name).resolve()
                env = dict(PATH=os.environ["PATH"], MASTER_ENCRYPTION_KEY=base64.b64encode(os.urandom(32)).decode(),
                           PROVISIONER_TOKEN=secrets.token_hex(32), PROVISIONER_URL="http://127.0.0.1:1",
                           FUNCTION_UPLOAD_SPOOL_DIR=str(root / "uploads"), MANAGER_MODE=mode, TMPDIR=name)
                if mode == "cluster":
                    with bound_socket(env, root):
                        exercise(mode, previous, current, root, env)
                else:
                    exercise(mode, previous, current, root, env)


if __name__ == "__main__":
    main()
