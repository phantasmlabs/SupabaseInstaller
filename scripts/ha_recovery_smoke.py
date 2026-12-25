"""Opt-in native HA recovery on disposable, local Docker networks. No published ports."""
import base64
from contextlib import ExitStack
import hashlib
import hmac
import importlib.util
import json
import os
from pathlib import Path
from secrets import token_hex
import subprocess
import sys
import tempfile
from types import SimpleNamespace

scripts = Path(__file__).resolve().parent
sys.path.insert(0, str(scripts / "k3s"))
import core_apps_smoke

spec = importlib.util.spec_from_file_location("rebuild", scripts / "ha-rebuild.py")
rebuild = importlib.util.module_from_spec(spec)
spec.loader.exec_module(rebuild)


def docker(*args, data="", env=None):
    result = subprocess.run(["docker", *args], input=data, text=True, stdout=subprocess.PIPE,
                            env=env, timeout=300)
    if result.returncode:
        raise RuntimeError("Docker operation failed: " + args[0])
    return result.stdout.strip()


def node(stack, network, *args, env=None):
    cid = docker("run", "-d", "--pull=never", "--network", network, *args, env=env)
    stack.callback(docker, "rm", "-fv", cid)
    return cid


def certificates(root, names):
    def ssl(*args):
        subprocess.run(["openssl", *args], cwd=root, check=True, stderr=subprocess.DEVNULL)
    ssl("req", "-x509", "-nodes", "-newkey", "rsa:2048", "-days", "1", "-subj", "/CN=lab",
        "-keyout", "ca.key", "-out", "ca.crt")
    for serial, (seat, name) in enumerate(names.items(), 1):
        ssl("req", "-new", "-nodes", "-newkey", "rsa:2048", "-subj", "/CN=" + name,
            "-keyout", seat + ".key", "-out", "request")
        (root/"san").write_text("subjectAltName=DNS:" + name)
        ssl("x509", "-req", "-days", "1", "-in", "request", "-CA", "ca.crt", "-CAkey",
            "ca.key", "-set_serial", str(serial), "-extfile", "san", "-out", seat + ".crt")
    (root/"ca.key").unlink()


START = r"""
set -eu
cat >/seed-tls/recovery.hba <<'EOF'
hostssl replication ha_repl all scram-sha-256
hostssl postgres supabase_admin all scram-sha-256
local all all reject
host all all all reject
EOF
chown postgres:postgres /seed-tls/recovery.hba
exec su-exec postgres postgres -D "$PGDATA" -c config_file=/etc/postgresql/postgresql.conf \
    -c max_connections=64 -c listen_addresses='*' -c ssl=on -c ssl_cert_file=/seed-tls/server.crt \
    -c ssl_key_file=/seed-tls/server.key -c hba_file=/seed-tls/recovery.hba \
    -c checkpoint_completion_target=0.1 -c shared_buffers=48MB -c logging_collector=off
"""


def source(stack, root, network, image, inputs):
    seed = scripts.parent/"internal/hapgseed"
    cid = node(stack, network, "--network-alias", "pg-a", "--tmpfs", "/seed-tls", "--tmpfs",
               "/seed-config", "--tmpfs", "/var/lib/postgresql/data", "--entrypoint", "sh",
               image, "-c", "sleep 2400")
    tls = root/"tls"
    tls.mkdir()
    certificates(tls, {"pg-server": "pg-a"})
    (tls/"ca.crt").rename(tls/"pg-ca.crt")
    docker("cp", tls, cid + ":/seed-certs")
    manifest, scope, identity = token_hex(32), "sbi-ha-" + token_hex(16), token_hex(16)
    db, jwt = token_hex(32), token_hex(32)

    def derive(domain):
        digest = hmac.digest(db.encode(), (domain + "\0" + manifest).encode(), "sha256")
        return base64.urlsafe_b64encode(digest).decode().rstrip("=")
    repl = derive("supabase-manager/replication/v1")
    binding = hmac.digest(jwt.encode(), "\0".join(["sbi/ha-seed-jwt/v1", scope, manifest, identity]).encode(),
                          "sha256").hex()
    label = hashlib.sha256("\0".join(["seed-v1", image, identity, token_hex(16), token_hex(32), scope,
                                    "a", manifest]).encode()).hexdigest()
    system = docker("exec", "-i", cid, "bash", "-euc", (seed/"seed.sh").read_text(), "seed",
                    "initialize", label, "64", (seed/"jwt_claims.sql").read_text(),
                    (seed/"read_guard.sql").read_text(),
                    data="\n".join([binding, db, jwt, repl, derive("supabase-manager/ha-pool-meta/v1"), ""]))
    assert system.isdecimal()
    marker = hashlib.sha256((binding + ":" + system).encode()).hexdigest()
    assert docker("exec", cid, "cat", "/seed-config/.ha-jwt-v1") == marker
    key = root/"credentials/pgsodium_root.key"
    key.write_bytes(subprocess.check_output(["docker", "exec", cid, "cat", "/seed-config/pgsodium_root.key"]))
    assert len(key.read_bytes()) == 64
    assert docker("exec", cid, "cat", "/seed-config/.ha-seed") == (
        f"{label} {system} {hashlib.sha256(key.read_bytes()).hexdigest()}  /seed-config/pgsodium_root.key")
    docker("exec", "-d", cid, "bash", "-c", START)
    docker("exec", cid, "bash", "-ec", "until pg_isready -h 127.0.0.1 >/dev/null; do test $SECONDS -lt 20; sleep .2; done")
    (inputs/"marker").write_text(marker)
    (inputs/"ca.crt").write_bytes((tls/"pg-ca.crt").read_bytes())
    (inputs/"pass").write_text(f"pg-a:5432:postgres:supabase_admin:{db}\npg-a:5432:replication:ha_repl:{repl}\n")
    addr = docker("inspect", "-f", "{{range .NetworkSettings.Networks}}{{.IPAddress}}{{end}}", cid)
    for service, user in [("catalog", "supabase_admin\ndbname=postgres"), ("stream", "ha_repl")]:
        (inputs/service).write_text(f"[{service}]\nhost=pg-a\nhostaddr={addr}\nport=5432\nuser={user}\n"
                                    "passfile=/lab/pass\nsslmode=verify-full\nsslrootcert=/lab/ca.crt\n")
    return system, marker, jwt, repl


def transfer(root, net, tenant, image, client_image, deps, pin=None, system=None):
    phase = "restore" if pin else "pack"
    work = root/phase
    work.mkdir()
    inputs = work/"lab"
    inputs.mkdir()
    with ExitStack() as stack:
        stack.enter_context(core_apps_smoke.minio(work, net))

        def field(key):
            return (work/"inputs"/key).read_text()
        (inputs/"minio.crt").write_text(field("ca.crt"))
        (inputs/"s3.json").write_text(json.dumps(dict(kind="s3", endpoint=field("GLOBAL_S3_ENDPOINT"),
            bucket=phase+"-bucket", region="us-east-1", tenant=tenant, service="catalog")))
        env = dict(os.environ, AWS_ACCESS_KEY_ID=field("AWS_ACCESS_KEY_ID"),
                   AWS_SECRET_ACCESS_KEY=field("AWS_SECRET_ACCESS_KEY"))
        cid = node(stack, net, "-e", "AWS_ACCESS_KEY_ID", "-e", "AWS_SECRET_ACCESS_KEY",
                   "-e", "AWS_DEFAULT_REGION=us-east-1", "-e", "AWS_CA_BUNDLE=/lab/minio.crt",
                   "-e", "AWS_EC2_METADATA_DISABLED=true", "-e", "PGSERVICEFILE=/lab/catalog",
                   "-v", str(deps)+":/deps:ro", "-e", "PYTHONPATH=/deps", "--entrypoint", "sh",
                   client_image, "-c", "sleep 2400", env=env)
        if not pin:
            identity = source(stack, root, net, image, inputs)
            system = identity[0]
        docker("exec", cid, "mkdir", "/scripts")
        for file in ("ha_recovery_client.py", "ha-region-cluster.py", "ha-region.py",
                     "migrate-ha-storage.py", "migrate-ha-postgres.py"):
            docker("cp", scripts/file, cid + ":/scripts/")
        docker("cp", inputs, cid + ":/lab")
        docker("exec", cid, "sh", "-ec", "chown -R 0:0 /lab; chmod 700 /lab; chmod 600 /lab/*")
        if pin:
            docker("cp", root/"bundle", cid + ":/lab/bundle")
            docker("exec", cid, "chown", "-R", "0:0", "/lab/bundle")
            docker("exec", cid, "chmod", "-R", "u=rwX,go=", "/lab/bundle")
        result = json.loads(docker("exec", cid, "python3", "-B", "/scripts/ha_recovery_client.py",
                                   phase, system, *([pin] if pin else [])))
        name = "isolated" if pin else "bundle"
        docker("cp", cid + ":/lab/" + name, root/name)
        print(result["phase"], result["objects"], flush=True)
        return result if pin else (result["manifestSHA256"], identity)


def check_cluster(stack, root, net, image, prefix, receipt, pin, identity):
    system, marker, jwt, repl = identity
    creds = root/"credentials"
    certificates(creds, {s: prefix+"-"+s.lower() for s in "ABC"})
    (creds/"pgpass").write_text(f"{prefix}-a:5432:replication:ha_repl:{repl}\n")
    key_hash = hashlib.sha256((creds/"pgsodium_root.key").read_bytes()).hexdigest()
    cfg = dict(projectId="shop", systemId=system, destination=receipt["destination"],
               manifest=str(root/"bundle/manifest.json"), credentials=str(creds), pgsodiumSHA256=key_hash,
               prefix=prefix, image=image, network=net, contexts=dict.fromkeys("ABC", docker("context","show")),
               autoFailover=False)
    a = SimpleNamespace(recovery=root/"isolated", config=root/"config", manifest_sha256=pin,
                        action="start", attempt="run123", fence="epoch1")
    ids = []

    def call(ctx, *cmd, stage=None):
        value = rebuild.docker(ctx, *cmd, stage=stage)
        if cmd[0] == "run":
            ids.append(value)
            stack.callback(docker, "rm", "-fv", value)
        return value

    a.config.write_text(json.dumps(dict(cfg, systemId="1")))
    try:
        rebuild.execute(a, call)
    except ValueError as e:
        assert str(e) == "incorrect recovery identity" and not ids
    else:
        raise AssertionError("foreign seed accepted")
    try:
        rebuild.material(dict(cfg, pgsodiumSHA256="0"*64))
    except ValueError as e:
        assert str(e) == "incorrect pgsodium key" and not ids
    else:
        raise AssertionError("foreign root key accepted")
    a.config.write_text(json.dumps(cfg))
    try:
        assert rebuild.execute(a, call, wait=40)["caughtUp"]
    except Exception:
        for cid in ids:
            docker("logs", "--tail", "10", cid)
        raise

    def sql(cid, query):
        return docker("exec", "-i", "--user", "postgres", cid, "psql", "-XqAtw", "-h", "/tmp",
                      "-U", "supabase_admin", "-d", "postgres", "-v", "ON_ERROR_STOP=1", data=query)
    assert len(ids) == 3
    for cid in ids:
        assert sql(cid, """SELECT count(*) FILTER (WHERE starts_with(v,'sbi.ha_jwt_v1='))=1
            AND bool_and(CASE WHEN starts_with(v,'sbi.ha_jwt_v1=') THEN
                v='sbi.ha_jwt_v1='||current_setting('sbi.ha_jwt_v1')
              WHEN starts_with(v,'app.settings.jwt_secret=') THEN
                v IS NOT DISTINCT FROM 'app.settings.jwt_secret='||current_setting('app.settings.jwt_secret',true)
              ELSE true END)
            FROM pg_db_role_setting s, unnest(s.setconfig) v
            WHERE setdatabase=(SELECT oid FROM pg_database WHERE datname='postgres') AND setrole=0""") == "t"
        assert sql(cid, """SELECT current_setting('sbi.ha_jwt_v1');
            SELECT coalesce(encode(sha256(convert_to(current_setting('app.settings.jwt_secret',true),
            'UTF8')),'hex'),'absent');""") in (marker+"\nabsent", marker+"\n"+hashlib.sha256(jwt.encode()).hexdigest())
        assert sql(cid, """SELECT count(*) FROM public.orders;
            SELECT name FROM storage.objects;
            SET ROLE anon; SET lab.owner='alpha'; SELECT id FROM public.orders;""") == "2\ninvoice.bin\n1"
    sql(ids[0], "INSERT INTO public.orders VALUES(3,'alpha');")
    a.action = "inspect"
    assert rebuild.execute(a, call)["caughtUp"]
    for cid in ids:
        assert sql(cid, "SELECT count(*) FROM public.orders;") == "3"
    a.action = "stop"
    assert rebuild.execute(a, call)["phase"] == "stopped"
    print("native HA identity, RLS, S3, two TLS replicas and new write verified")


def main():
    if not __debug__:
        raise RuntimeError("run with assertions enabled")
    os.umask(0o077)
    deps = Path(os.environ["SBI_DR_DEPS"]).resolve(strict=True)
    prefix, tenant = "sbi-dr-"+token_hex(5), token_hex(16)
    image, client = [docker("image", "inspect", "-f", "{{.Id}}", "sbi-ecs:"+tag)
                     for tag in ("seed", "patroni")]
    print(image, client, flush=True)
    with tempfile.TemporaryDirectory(dir=str(Path("/tmp").resolve())) as temp, ExitStack() as stack:
        root = Path(temp)
        (root/"credentials").mkdir()
        nets = []
        for suffix in ("-source", "-target"):
            net = docker("network", "create", "--internal", prefix+suffix)
            stack.callback(docker, "network", "rm", net)
            nets.append(net)
        pin, identity = transfer(root, nets[0], tenant, image, client, deps)
        receipt = transfer(root, nets[1], tenant, image, client, deps, pin, identity[0])
        check_cluster(stack, root, nets[1], image, prefix, receipt, pin, identity)


if __name__ == "__main__":
    main()
