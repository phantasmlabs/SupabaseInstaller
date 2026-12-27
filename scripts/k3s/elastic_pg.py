"""First-boot PostgreSQL for the private elastic REST and Functions application."""
import base64
import json
import os
from pathlib import Path
import secrets
import subprocess
import tempfile

import compute
import elastic_services
import supabase_sql

IMAGE = "public.ecr.aws/supabase/postgres:17.6.1.156"
OWNER = "supabase-manager.io/elastic-install"
ROOT = Path("/var/lib/sbi/elastic-pg")


def reviewed_image(record):
    """New replicas must inherit the committed build, including a reviewed rollback."""
    from runtime_catalog import SERVICE_PAIRS
    tag = record.get("runtimePostgres", IMAGE)
    compute.require(tag in SERVICE_PAIRS["postgres"], "unreviewed database build")
    return tag


def verify_build(record,pod):
    """Older projects lack this receipt. Never substitute the default for an explicit build."""
    if "runtimePostgres" not in record:
        return
    tag=reviewed_image(record)
    db,=[c for c in pod["containers"] if c["name"]=="postgres"]
    compute.require(db["image"]==tag and db["imagePullPolicy"]=="Never","registered writer build changed")
    for init in pod.get("initContainers",[]):
        if init["name"]=="prepare":
            compute.require(init["image"]==tag and init["imagePullPolicy"]=="Never","bootstrap build changed")


BOOT = r"""
umask 077
cd /store
test "$(cat owner)" = "$OWNER"
cp /keys/server.key /tmp/server.key
chmod 600 /tmp/server.key
if [ ! -d data ]; then
  test -f first
  test ! -e staging
  initdb --no-locale -U postgres --auth-local=trust --auth-host=scram-sha-256 -D staging >/dev/null
  printf '%s\n' 'local all postgres trust' 'hostssl postgres authenticator all scram-sha-256' > staging/pg_hba.conf
  pg_ctl -D staging -o "-k /tmp -c listen_addresses='' -c log_statement=none" -w start >/dev/null
  psql -h /tmp -U postgres -X -v ON_ERROR_STOP=1 -1 -f /keys/roles.sql >/dev/null
  pg_ctl -D staging -m fast -w stop >/dev/null
  mv staging data
fi
test -s data/PG_VERSION
rm -f first
exec postgres -D data -k /tmp -c listen_addresses='*' -c ssl=on -c ssl_cert_file=/keys/server.crt -c ssl_key_file=/tmp/server.key
"""


SUPABASE_BOOT = r"""
umask 077
cd /store
test "$(cat owner)" = "$OWNER"
cp /keys/server.key /tmp/server.key
cp /keys/sodium /etc/postgresql-custom/pgsodium_root.key
chmod 600 /tmp/server.key /etc/postgresql-custom/pgsodium_root.key
if [ ! -d data ]; then
  test -f first
  test ! -e staging
  # Prove same-container signalling works before creating any PGDATA.
  sleep 5 &
  probe=$!
  if ! kill -USR1 "$probe"; then
    echo 'PostgreSQL signal probe denied. Check K3s AppArmor runtime mapping.' >&2
    exit 74
  fi
  wait "$probe" 2>/dev/null || :
  initdb --no-locale -E UTF8 -U supabase_admin --auth-local=trust --auth-host=scram-sha-256 -D staging >/dev/null
  export POSTGRES_HOST=/tmp POSTGRES_USER=supabase_admin POSTGRES_DB=postgres JWT_EXP=3600
  POSTGRES_PASSWORD="$(cat /keys/admin)"
  JWT_SECRET="$(cat /keys/PGRST_JWT_SECRET)"
  export POSTGRES_PASSWORD JWT_SECRET
  cp -R /docker-entrypoint-initdb.d /tmp/setup
  if [ -f /keys/upstream-roles.sql ]; then
    cp /keys/upstream-roles.sql /tmp/setup/init-scripts/99-roles.sql
    cp /keys/privileges.sql /tmp/setup/migrations/99-privileges.sql
  fi
  cp /keys/webhooks.sql /tmp/setup/init-scripts/98-webhooks.sql
  cp /keys/jwt.sql /tmp/setup/init-scripts/99-jwt.sql
  cp /keys/_supabase.sql /tmp/setup/migrations/97-_supabase.sql
  for name in logs pooler realtime; do cp "/keys/$name.sql" "/tmp/setup/migrations/99-$name.sql"; done
  pg_ctl -D staging -o "-k /tmp -c config_file=/etc/postgresql/postgresql.conf -c data_directory=/store/staging -c hba_file=/store/staging/pg_hba.conf -c listen_addresses='' -c log_statement=none" -w start >/dev/null
  sh /tmp/setup/migrate.sh >/dev/null
  psql -h /tmp -U supabase_admin -d postgres -X -v ON_ERROR_STOP=1 -1 -f /keys/roles.sql >/dev/null
  pg_ctl -D staging -m fast -w stop >/dev/null
  unset POSTGRES_PASSWORD JWT_SECRET
  mkdir -p objects
  printf '%s\n' 'local all postgres,supabase_admin trust' 'host postgres supabase_admin,supabase_auth_admin,supabase_storage_admin 127.0.0.1/32 scram-sha-256' 'hostssl postgres authenticator all scram-sha-256' > staging/pg_hba.conf
  mv staging data
fi
test -s data/PG_VERSION
rm -f first
exec postgres -D data -k /tmp -c config_file=/etc/postgresql/postgresql.conf -c data_directory=/store/data -c hba_file=/store/data/pg_hba.conf -c listen_addresses='*' -c ssl=on -c ssl_cert_file=/keys/server.crt -c ssl_key_file=/tmp/server.key
"""


def prepare(path, owner):
    path.parent.mkdir(mode=0o700, parents=True, exist_ok=True)
    path.mkdir(mode=0o700)
    for name in ("owner", "first"):
        (path/name).write_text(owner)
        os.chown(path/name, 100, 101)
    os.chown(path, 100, 101)


def inputs(host, supabase=False):
    with tempfile.TemporaryDirectory() as tmp:
        crt, key = Path(tmp)/"cert", Path(tmp)/"key"
        subprocess.run(["openssl", "req", "-x509", "-newkey", "rsa:3072", "-nodes", "-days", "365",
                        "-subj", "/CN=elastic-postgres", "-addext", "subjectAltName=DNS:"+host,
                        "-keyout", key, "-out", crt], check=True, stderr=subprocess.DEVNULL)
        password = secrets.token_hex(32)
        sql = ("SET password_encryption='scram-sha-256'; CREATE ROLE anon NOLOGIN; "
               "CREATE ROLE authenticated NOLOGIN; CREATE ROLE authenticator LOGIN NOINHERIT PASSWORD '"
               + password + "'; GRANT anon, authenticated TO authenticator; REVOKE CREATE ON SCHEMA public FROM PUBLIC;")
        extra = {}
        if supabase:
            extra = supabase_sql.read()
            # Keep the Installer's post-migration role credentials separate.
            extra["upstream-roles.sql"] = extra.pop("roles.sql")
            extra.update(admin=secrets.token_hex(32).encode(), sodium=secrets.token_hex(32).encode())
            sql = "SET password_encryption='scram-sha-256'; ALTER ROLE authenticator PASSWORD '" + password + "';"
        result = {**extra, "server.crt": crt.read_bytes(), "server.key": key.read_bytes(), "roles.sql": sql.encode(),
                "PGRST_JWT_SECRET": secrets.token_urlsafe(32).encode(),
                "PGRST_DB_URI": ("postgresql://authenticator:"+password+"@"+host+
                                 ":5432/postgres?sslmode=verify-full&sslrootcert=/etc/pg-ca.crt").encode()}
        if supabase:
            elastic_services.credentials(result)
        return result


def install(call, args, record, journal, anchor, create, prepare_store=prepare):
    supabase = getattr(args, "init_supabase", False)
    owner = record["operation"]
    path = ROOT/owner
    name = args.name+"-pg"
    keys = name+"-keys"
    compute.require(args.secret != keys, "reserved database secret name")
    host = name+"."+args.namespace+".svc.cluster.local"
    config = elastic_services.options(args) if supabase else {}
    if config.get("shared"):
        shared = elastic_services.shared_files(args.s3_files)
        config["ca"] = "ca.crt" in shared
        compute.require(args.secret != args.name+"-s3","reserved storage secret name")
    if not record.get("database"):
        record["database"] = dict(node=anchor, secret=args.secret, supabase=supabase, phase="initializing",services=config)
        journal.write(record)
        prepare_store(path, owner)
    db = record["database"]
    compute.require(not db.get("shrink"), "core retirement incomplete")
    if db.get("single"):
        path = Path(db["single"]["path"])
        compute.require(path == ROOT/owner or (path.parent == ROOT/owner and path.name.startswith(name+"-")),
                        "unexpected restored data path")
    compute.require(db.get("supabase", False) == supabase, "database initialization mode changed")
    compute.require(db["node"] == anchor and db["secret"] == args.secret, "database host or binding changed")
    compute.require(db.get("services",{})==config, "application configuration changed")
    if config.get("shared"):
        create(call,"Secret",args.name+"-s3",owner,immutable=True,data=shared)
        uid = json.loads(call("get","secret/"+args.name+"-s3","-o","json"))["metadata"]["uid"]
        compute.require(db.get("s3UID",uid)==uid,"shared storage credentials replaced")
        db["s3UID"]=uid
        journal.write(record)
    raw = call("get", "secret/"+keys, "--ignore-not-found", "-o", "json")
    if not raw:
        compute.require(db["phase"] == "initializing", "restore the original database keys")
        data = {k: base64.b64encode(v).decode() for k,v in inputs(host, supabase).items()}
        create(call, "Secret", keys, owner, immutable=True, data=data)
        raw = call("get", "secret/"+keys, "-o", "json")
    secret = json.loads(raw)
    meta = secret["metadata"]
    compute.require(meta.get("annotations", {}).get(OWNER) == owner and secret.get("immutable") is True
                    and not meta.get("deletionTimestamp") and db.get("uid", meta["uid"]) == meta["uid"],
                    "database keys replaced")
    db.update(phase="bound", uid=meta["uid"])
    journal.write(record)
    data = secret["data"]
    client = {k: data[k] for k in ("PGRST_DB_URI", "PGRST_JWT_SECRET")}
    client["pg-ca.crt"] = data["server.crt"]
    create(call, "Secret", args.secret, owner, immutable=True, data=client)
    labels = {"sbi-elastic-pg": owner}
    create(call, "Service", name, owner, spec=dict(selector=labels, ports=[dict(port=5432, targetPort=5432)]))
    pod = database_pod(anchor["name"],owner,path,keys,supabase,data)
    if supabase:
        elastic_services.attach(pod, keys, args.name, args.project_origin, config)
        for role, port in elastic_services.PORTS.items():
            create(call, "Service", args.name+"-"+role, owner,
                   spec=dict(selector=labels, ports=[dict(port=port, targetPort=port)]))
    create(call, "Deployment", name, owner, spec=dict(replicas=1, strategy=dict(type="Recreate"),
           selector=dict(matchLabels=labels), template=dict(metadata=dict(labels=labels), spec=pod)))
    call("rollout", "status", "deployment/"+name, "--timeout=180s")


def database_pod(node,owner,path,keys,supabase,secret_data):
    mounts = ["server.key","server.crt","roles.sql"]
    if supabase:
        mounts.extend(["admin","sodium","PGRST_JWT_SECRET"])
        mounts.extend(k for k in supabase_sql.SCRIPTS if k not in ("roles.sql", "privileges.sql"))
        # Existing immutable Secrets predate these two upstream files.
        if "upstream-roles.sql" in secret_data or "privileges.sql" in secret_data:
            mounts.extend(["upstream-roles.sql", "privileges.sql"])
    container = dict(name="postgres", image=IMAGE, imagePullPolicy="Never", command=["/bin/sh", "-ec", SUPABASE_BOOT if supabase else BOOT],
        env=[dict(name="OWNER", value=owner)],
        securityContext=dict(runAsUser=100, runAsGroup=101, allowPrivilegeEscalation=False,
                             capabilities={"drop":["ALL"]}),
        resources=dict(requests=dict(cpu="500m", memory="512Mi")),
        readinessProbe={"exec":{"command":["pg_isready", "-h", "/tmp", "-U", "postgres"]}, "periodSeconds":3},
        volumeMounts=[dict(name="data", mountPath="/store"), dict(name="keys", mountPath="/keys", readOnly=True)])
    pod = dict(nodeName=node, automountServiceAccountToken=False, containers=[container],
               volumes=[dict(name="data", hostPath=dict(path=str(path), type="Directory")),
                        dict(name="keys", secret=dict(secretName=keys, items=[
                            dict(key=k, path=k) for k in mounts]))])
    return pod
