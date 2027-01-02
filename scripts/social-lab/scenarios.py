"""Private database fixture for the standalone social login tests."""

import base64
import hashlib
import json
import re
import shlex
from pathlib import Path
from functools import lru_cache
import secrets
import subprocess
import sys
import time
import uuid

from fixture import AUTH, DB, DCS, ENVOY, Failure, NODES, REST, WRITERS, seed_files

PGDATA = "/var/lib/postgresql/data"
CUSTOM = "/etc/postgresql-custom"
TTL = 30
APK = "apk add --quiet --no-network --no-scripts /tmp/ha/*.apk\n"
PG_START = APK + """
export PYTHONPATH=/opt/lab PYTHONDONTWRITEBYTECODE=1
mkdir -p /var/run/postgresql "$PGDATA" /etc/postgresql-custom/ha-archive
chown postgres:postgres /var/run/postgresql "$PGDATA" /etc/postgresql-custom/ha-archive /opt/lab/patroni.json
chmod 700 "$PGDATA"
printf '\nhost replication ha_repl all scram-sha-256\n' >> /etc/postgresql/pg_hba.conf
exec su-exec postgres python3 -m patroni /opt/lab/patroni.json
"""
PSQL = ("psql", "-XqAtw", "-v", "ON_ERROR_STOP=1", "-d", "postgres")


def require(ok, message):
    if not ok:
        raise Failure(message)


def wait(label, condition, limit=70, interval=0.7):
    until = time.monotonic() + limit
    while True:
        result = condition()
        if result:
            return result
        if time.monotonic() >= until:
            raise Failure("timeout waiting for " + label)
        time.sleep(interval)


@lru_cache(maxsize=4)
def _rendered(scope, policy, dcs_tls=False, workspace=False):
    root = Path(__file__).resolve().parents[2]
    command = ["go", "run", "-buildvcs=false", "./scripts/social-lab/render", scope, policy]
    if workspace:
        command.append("--workspace")
    elif dcs_tls:
        command.append("--dcs-tls")
    return subprocess.run(command,
                          cwd=root, stdout=subprocess.PIPE, timeout=120, check=True).stdout


def topology(scope, policy="async", dcs_tls=False, workspace=False):
    # Only bytes are cached. The reference used for admission must not be a
    # mutable object shared with the caller supplying the staged document.
    preview = json.loads(_rendered(scope, policy, dcs_tls, workspace))
    require(preview["scope"] == scope and preview["replication"] == policy, "incorrect database preview")
    return preview


def config(scope, node, password, policy="async"):
    template = topology(scope, policy)["members"][NODES.index(node)]["patroni"]
    return _patroni(template, password)


def _patroni(template, password, logical=True):
    # Never include generated credentials in the report's configuration digest.
    cfg = json.loads(json.dumps(template))
    cfg["restapi"]["authentication"] = {"username": "lab", "password": password}
    cfg["postgresql"]["authentication"] = {
        "superuser": {"username": "supabase_admin", "password": password},
        "replication": {"username": "ha_repl", "password": password},
    }
    if logical:
        cfg["bootstrap"]["dcs"]["ignore_slots"] = [
            {"name": "ha_events", "database": "postgres", "type": "logical", "plugin": "pgoutput"}]
    return cfg


class Lab:
    def __init__(self, d, pg, etcd, policy="async"):
        self.policy = policy
        self.d, self.pg, self.etcd = d, pg, etcd
        self.password, self.jwt = secrets.token_hex(24), secrets.token_hex(32)
        self.owner = str(uuid.uuid4())
        self.tokens = []
        self.users = []
        self.data, self.custom = {}, {}
        self._manifest = None
        self.dcs_tls = None
        self.report = {"startedAtUTC": time.strftime("%Y-%m-%dT%H:%M:%SZ", time.gmtime()),
                       "run": d.name, "scope": "single-engine-arm64-lab", "images": d.images,
                       "patroni": "4.1.0", "etcd": "3.6.10", "observations": [], "writes": []}
        self.system = None
        self.writes = []
        self.rest_status = None
        self.consumed = 0

    @property
    def manifest(self):
        if self._manifest is None:
            self._manifest = topology(self.d.name, self.policy)
        return self._manifest

    def member_volume(self, index, kind, suffix=""):
        name = self.manifest["members"][index][kind + "Volume"]
        prefix = self.d.name + "-"
        require(name == prefix + kind + "-" + "abc"[index], "unexpected database volume")
        volume = self.d.volume(name[len(prefix):] + suffix)
        require(volume == name + suffix, "database volume name mismatch")
        return volume

    def log(self, event, **evidence):
        print("HA lab:", event, file=sys.stderr, flush=True)
        self.report["observations"].append({"event": event, **evidence})

    def sql(self, node, statement, optional=False):
        return self.d.run(node, *PSQL, "-h", "127.0.0.1", "-U", "supabase_admin",
                          payload=statement.encode(), timeout=8, optional=optional)

    def query(self, route, statement, optional=False):
        return self.d.run("probe", *PSQL, "-h", route, "-U", "ha_probe", payload=statement.encode(),
                          optional=optional, timeout=7)

    def api(self, node, path, method="GET", body=None, timeout=4):
        args = ["sh", "-ec", 'exec curl -fsS -u "lab:$PGPASSWORD" "$@"', "curl",
                "--connect-timeout", "1", "--max-time", str(timeout), "-X", method,
                "http://" + node + ":8008/" + path]
        if body is not None:
            args += ["-H", "Content-Type: application/json", "--data-binary", "@-"]
        return self.d.run("probe", *args, payload=json.dumps(body).encode() if body is not None else None,
                          optional=True, timeout=timeout + 2)

    def start_dcs(self):
        manifest = self.manifest
        digest = hashlib.sha256(json.dumps(manifest, sort_keys=True).encode()).hexdigest()
        if self.dcs_tls:
            self.report["dcsTLS"] = {"configSHA256": digest}
        else:
            self.report["configSHA256"] = digest
        self.report["bootstrapPolicy"] = self.policy
        for index, name in enumerate(DCS):
            args = shlex.join(manifest["members"][index]["etcdArgs"])
            volume = self.member_volume(index, "etcd")
            files = self.etcd
            command = APK
            if self.dcs_tls:
                files = {**files, **self.dcs_tls.files(name)}
                command += self.dcs_tls.setup
            command += f"""
chown postgres:postgres /dcs
chmod 700 /dcs
exec su-exec postgres etcd {args}
"""
            self.d.create(name, command, files, [(volume, "/dcs", False)], memory=192)
        wait("three-member DCS", lambda: self.majority(3))
        if self.dcs_tls:
            # /health can succeed while the internal gRPC gateway cannot
            # authenticate to etcd. Check the API used by Patroni before seed.
            from dcs_tls import raft
            wait("authenticated etcd v3 agreement", lambda: raft(self, DCS), limit=20)
        self.log("three etcd members available")

    def dcs_request(self, member, path, body=None):
        if self.dcs_tls:
            return self.dcs_tls.request(self.d, member, path, body)
        args = ["-d", json.dumps(body)] if body is not None else []
        return self.d.run("probe", "curl", "-fsS", "--max-time", "2", "http://" + member + ":2379/" + path,
                          *args, timeout=4, optional=True)

    def majority(self, required=2):
        good = 0
        for member in DCS:
            if self.d.state(member) != "running":
                continue
            result = self.dcs_request(member, "health")
            if result and str(json.loads(result).get("health")) == "true":
                good += 1
        return good >= required

    def seed(self):
        self.data["pg-a"] = self.member_volume(0, "data")
        self.custom["pg-a"] = self.member_volume(0, "config")
        params = self.manifest["members"][0]["patroni"]["postgresql"]["parameters"]
        files = seed_files()
        self.report["bootstrapSQL"] = {k.split("/")[-1]: hashlib.sha256(v).hexdigest() for k, v in files.items()}
        self.d.create("seed", ["postgres", "-c", "config_file=/etc/postgresql/postgresql.conf",
                               "-c", "shared_buffers=" + params["shared_buffers"],
                               "-c", "max_connections=" + str(params["max_connections"]),
                               "-c", "checkpoint_completion_target=" + str(params["checkpoint_completion_target"])],
                      files, [(self.data["pg-a"], PGDATA, False), (self.custom["pg-a"], CUSTOM, False)],
                      {"POSTGRES_PASSWORD": self.password, "POSTGRES_DB": "postgres",
                       "POSTGRES_HOST": "/var/run/postgresql", "PGPORT": "5432", "JWT_SECRET": self.jwt,
                       "JWT_EXP": "3600"}, offline=True, memory=640, entry="/usr/local/bin/docker-entrypoint.sh")
        wait("Supabase seed primary", lambda: self.sql("seed", "select 1;", True) == "1")
        self.sql("seed", (Path(__file__).resolve().parents[2] / "internal/hapgseed/jwt_claims.sql").read_text())
        self.sql("seed", f"""
ALTER ROLE supabase_admin PASSWORD '{self.password}';
ALTER ROLE supabase_auth_admin PASSWORD '{self.password}';
ALTER ROLE authenticator PASSWORD '{self.password}';
CREATE ROLE ha_repl LOGIN REPLICATION PASSWORD '{self.password}';
CREATE ROLE ha_probe LOGIN PASSWORD '{self.password}';
CREATE TABLE public.ha_commits(id integer PRIMARY KEY, owner_id uuid NOT NULL);
CREATE PUBLICATION lab_pub FOR TABLE public.ha_commits;
GRANT SELECT, INSERT ON public.ha_commits TO ha_probe;
GRANT SELECT ON public.ha_commits TO authenticated;
ALTER TABLE public.ha_commits ENABLE ROW LEVEL SECURITY;
CREATE POLICY owned ON public.ha_commits FOR SELECT TO authenticated
 USING (owner_id=auth.uid());
CREATE POLICY probe ON public.ha_commits FOR ALL TO ha_probe USING (true) WITH CHECK (true);
CHECKPOINT;
""")
        self.system = self.sql("seed", "select system_identifier from pg_control_system();")
        self.report["authUIDReadsClaimsWithoutGoTrue"] = self.sql("seed", f"""
              BEGIN;
              SET LOCAL request.jwt.claims='{{"sub":"{self.owner}","role":"authenticated"}}';
              SELECT coalesce(auth.uid()='{self.owner}'::uuid, false);
              ROLLBACK;""") == "t"
        require(self.report["authUIDReadsClaimsWithoutGoTrue"], "seed did not recognize PostgREST JWT claims")
        require(self.system.isdigit(), "invalid seed identity")
        self.report["systemID"] = self.system
        self.d.act("stop", "seed")
        self.d.discard("seed")
        self.log("one Supabase bootstrap completed")

    def copy_config(self, source, name):
        copy = self.d.create("config-copy", """for f in /source/* /source/.[!.]* /source/..?*; do
  if test -e "$f" && test "$f" != /source/ha-archive; then cp -a "$f" /target/; fi
done
test -s /target/pgsodium_root.key""",
                             mounts=[(self.custom[source], "/source", True), (self.custom[name], "/target", False)],
                             offline=True, memory=96)
        require(self.d.command("wait", copy) == "0", "private database configuration copy failed")
        self.d.discard("config-copy")

    def member(self, name, source=None, replacement=False, logical=True):
        index = NODES.index(name)
        if source:
            suffix = "-replacement-" + secrets.token_hex(4) if replacement else ""
            self.data[name] = self.member_volume(index, "data", suffix)
            self.custom[name] = self.member_volume(index, "config", suffix)
            self.copy_config(source, name)
        cfg = _patroni(self.manifest["members"][index]["patroni"], self.password, logical)
        files = {**self.pg, "opt/lab/patroni.json": json.dumps(cfg).encode()}
        command = PG_START
        if self.dcs_tls:
            files.update(self.dcs_tls.files("rejoin-a" if replacement and name == "pg-a" else name))
            command = self.dcs_tls.setup + command
        self.d.create(name, command, files,
                      [(self.data[name], PGDATA, False), (self.custom[name], CUSTOM, False)], memory=640)

    def start_database(self, logical=True, fail_after=None):
        self.d.network()
        probe_files = self.dcs_tls.files("probe") if self.dcs_tls else None
        self.d.create("probe", "exec sleep 2700", files=probe_files, env={"PGPASSWORD": self.password, "PGCONNECT_TIMEOUT": "2",
                      "PGOPTIONS": "-c statement_timeout=0"}, memory=128)
        self.start_dcs()
        self.seed()
        if fail_after == "seed":
            error = Failure("injected after seed")
            error.seed_system_id = self.system
            raise error
        self.member("pg-a", logical=logical)
        wait("Patroni to adopt the initialized primary", lambda: self.api("pg-a", "primary"))
        self.log("Patroni adopted the seeded cluster")
        for node in NODES[1:]:
            self.member(node, "pg-a", logical=logical)
        wait("two streaming standbys", lambda: self.streaming("pg-a", 2))
        self.log("independent physical replicas streaming")
        for role in WRITERS:
            self.d.create(role, ["-c", "/tmp/proxy.json", "--concurrency", "1", "--log-level", "warning"],
                          {"tmp/proxy.json": json.dumps(self.manifest["writer"]).encode()}, image=ENVOY, memory=160,
                          entry="/usr/local/bin/envoy", aliases=("writer",))
        wait("both writer endpoints", lambda: self.routes("pg-a"))
        self.log("two write routes healthy")



    def streaming(self, leader, count):
        # Realtime can also appear in pg_stat_replication. Only a physical
        # sender for one of our database members counts as a standby.
        return self.sql(leader, """
            SELECT count(DISTINCT r.application_name)
            FROM pg_stat_replication r JOIN pg_replication_slots s ON s.active_pid=r.pid
            WHERE r.state='streaming' AND s.slot_type='physical'
              AND r.application_name IN ('pg-a','pg-b','pg-c');""", True) == str(count)

    def routes(self, node, endpoints=(*WRITERS, "writer")):
        ip = self.sql(node, "select inet_server_addr();", True)
        if not ip:
            return False
        address = self.d.command("inspect", "--format", "{{range .NetworkSettings.Networks}}{{.IPAddress}}{{end}}",
                                 self.d.containers[node])
        return all(self.query(endpoint, "SELECT inet_server_addr() WHERE NOT pg_is_in_recovery();", True) == address
                   for endpoint in endpoints)











    def sync(self, leader):
        target = self.sql(leader, """
            SELECT r.application_name FROM pg_stat_replication r
            JOIN pg_replication_slots s ON s.active_pid=r.pid
            WHERE r.sync_state='sync' AND r.state='streaming' AND s.slot_type='physical' LIMIT 1;""", True)
        return target if target in NODES and target != leader else None
