"""Lab-only topology, SQL probes and failure injection for fixed renderer inputs."""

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
    command = ["go", "run", "-buildvcs=false", "./scripts/ha-lab/render", scope, policy]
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

    def start(self):
        self.start_database()
        self.signup()
        self.sql("pg-a", """SELECT pg_create_logical_replication_slot('ha_events','pgoutput',false,false,true);
                          SELECT pg_log_standby_snapshot();""")
        self.d.create("rest", [], env={
            "PGRST_DB_URI": "postgres://authenticator:" + self.password + "@writer-a:5432,writer-b:5432/postgres?target_session_attrs=read-write",
            "PGRST_DB_ANON_ROLE": "anon", "PGRST_DB_SCHEMAS": "public", "PGRST_DB_POOL": "3",
            "PGRST_JWT_SECRET": self.jwt, "PGRST_DB_USE_LEGACY_GUCS": "false", "PGRST_LOG_LEVEL": "warn",
        }, image=REST, entry="postgrest", memory=192)

    def signup(self):
        # This GoTrue version can stop at the first unresolved hostname in a
        # multi-host URI. Give it a single service name for both proxies.
        self.d.create("auth", [], image=AUTH, entry="auth", memory=160, env={
            "GOTRUE_API_HOST": "0.0.0.0", "GOTRUE_API_PORT": "9999", "GOTRUE_DB_DRIVER": "postgres",
            "GOTRUE_DB_DATABASE_URL": "postgres://supabase_auth_admin:" + self.password +
                                     "@writer:5432/postgres?sslmode=disable&target_session_attrs=read-write",
            "GOTRUE_JWT_SECRET": self.jwt, "GOTRUE_JWT_DEFAULT_GROUP_NAME": "authenticated",
            "GOTRUE_JWT_AUD": "authenticated", "GOTRUE_JWT_ADMIN_ROLES": "service_role",
            "GOTRUE_JWT_EXP": "3600", "GOTRUE_MAILER_AUTOCONFIRM": "true",
            "GOTRUE_EXTERNAL_EMAIL_ENABLED": "true", "GOTRUE_SITE_URL": "http://auth:9999",
            "API_EXTERNAL_URL": "http://auth:9999"})
        wait("GoTrue migrations", lambda: self.d.run("probe", "curl", "-fsS", "--max-time", "3",
             "http://auth:9999/health", optional=True, timeout=5), limit=35)
        ids = []
        for user in ("owner", "other"):
            body = json.dumps({"email": user + "@example.com", "password": secrets.token_hex(16)}).encode()
            result = self.d.run("probe", "curl", "-fsS", "--max-time", "5", "-H", "Content-Type: application/json",
                                "--data-binary", "@-", "http://auth:9999/signup", payload=body, timeout=7)
            signup = json.loads(result)
            ids.append(str(uuid.UUID(signup["user"]["id"])))
            self.tokens.append(signup["access_token"])
        require(len(set(ids)) == 2 and len(set(self.tokens)) == 2, "GoTrue users were not distinct")
        self.users = ids
        self.owner = ids[0]
        self.report["authUIDReadsClaimsAfterGoTrue"] = self.sql("pg-a", f"""
              BEGIN;
              SET LOCAL request.jwt.claims='{{"sub":"{self.owner}","role":"authenticated"}}';
              SELECT coalesce(auth.uid()='{self.owner}'::uuid, false);
              ROLLBACK;""") == "t"
        require(self.report["authUIDReadsClaimsAfterGoTrue"], "auth.uid() did not recognize migrated JWT claims")
        self.log("GoTrue migrated auth schema and issued both tokens")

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

    def lock(self):
        key = base64.b64encode(("/service/" + self.d.name + "/leader").encode()).decode()
        for member in DCS:
            data = self.dcs_request(member, "v3/kv/range", {"key": key})
            if data:
                value = json.loads(data)
                if len(value.get("kvs", [])) == 1 and value["kvs"][0].get("lease"):
                    owner = base64.b64decode(value["kvs"][0]["value"]).decode()
                    if owner in NODES:
                        return owner
        return None

    def role(self, node):
        res = self.sql(node, """SELECT system_identifier,pg_is_in_recovery(),
            current_setting('transaction_read_only') FROM pg_control_system();""", True)
        if not res:
            return None
        system, recovery, readonly = res.split("|")
        require(system == self.system, "database system identity changed")
        if recovery == "t" and readonly == "on":
            return "replica"
        if recovery == "f" and readonly == "off":
            return "primary"
        raise Failure("inconsistent database role")

    def stable(self, target, nodes=NODES):
        if not self.majority() or self.lock() != target:
            return False
        roles = {node: self.role(node) for node in nodes}
        require(list(roles.values()).count("primary") <= 1, "multiple writable PostgreSQL primaries")
        if roles.get(target) != "primary" or any(roles[n] != "replica" for n in nodes if n != target):
            return False
        return (self.streaming(target, len(nodes) - 1) and self.routes(target)
                and self.api(target, "primary") is not None
                and all(self.api(n, "replica") is not None for n in nodes if n != target))

    def write(self, route, label):
        number = len(self.writes) + 1
        start = time.monotonic()
        sql = f"INSERT INTO public.ha_commits VALUES ({number}, '{self.owner}') RETURNING id;"
        require(self.query(route, sql) == str(number), "write not acknowledged via " + route)
        self.writes.append(number)
        self.report["writes"].append({"id": number, "path": route, "stage": label,
                                      "elapsedMs": round((time.monotonic() - start) * 1000)})
        return number

    def auth(self):
        expected = ",".join(map(str, self.writes))
        for key, permitted in enumerate((expected, "")):
            header = ("Authorization: Bearer " + self.tokens[key] + "\n").encode()
            user = self.d.run("probe", "curl", "-fsS", "--max-time", "3", "-H", "@-", "http://auth:9999/user",
                              payload=header, optional=True, timeout=5)
            if not user:
                self.rest_status = "GoTrue user probe failed"
                return False
            require(json.loads(user).get("id") == self.users[key], "GoTrue returned the wrong user")
            response = self.d.run("probe", "curl", "-sS", "--max-time", "3", "-w", "\n%{http_code}",
                                  "-H", "@-", "http://rest:3000/ha_commits?select=id&order=id.asc",
                                  payload=header,
                                  optional=True, timeout=5)
            if not response:
                self.rest_status = "connection failed"
                return False
            body, _, status = response.rpartition("\n")
            if status != "200":
                self.rest_status = status
                if body.startswith("{"):
                    error = json.loads(body)
                    self.rest_status += " " + str(error.get("code"))
                return False
            got = ",".join(str(row["id"]) for row in json.loads(body))
            if key == 1 and got:
                raise Failure("RLS exposed another tenant's rows")
            if got != permitted:
                self.rest_status = str(key) + " rows " + got
                return False
        self.rest_status = None
        return True

    def replicated(self, nodes=NODES):
        expected = ",".join(map(str, self.writes))
        return all(self.sql(n, "SELECT string_agg(id::text, ',' ORDER BY id) FROM public.ha_commits;", True)
                   == expected for n in nodes)

    def logical_events(self, leader):
        # A pgoutput Insert has a relation OID, the new tuple, and two text
        # fields. Parse its row ID, independent of begin/commit messages.
        data = self.sql(leader, """
            SELECT encode(data, 'hex') FROM pg_logical_slot_get_binary_changes(
              'ha_events',NULL,NULL,'proto_version','1','publication_names','lab_pub')
            WHERE get_byte(data,0)=73;""")
        events = []
        for line in data.splitlines():
            raw = bytes.fromhex(line)
            require(raw[5:9] == b'N\x00\x02t', "unexpected tuple format")
            size = int.from_bytes(raw[9:13], byteorder="big")
            require(0 < size < 10 and raw[13+size:14+size] == b't', "unexpected logical key")
            events.append(int(raw[13:13+size]))
        fresh = self.writes[self.consumed:]
        require([e for e in events if e > self.consumed] == fresh, "missing logical insert after takeover")
        require(set(events).issubset(self.writes), "unexpected event in replication slot")
        self.consumed = len(self.writes)
        return events

    def slot_ready(self, node):
        return self.sql(node, """
            SELECT synced AND NOT temporary AND failover AND invalidation_reason IS NULL
            FROM pg_replication_slots WHERE slot_name='ha_events';""", True) == "t"

    def await_slots(self, leader, peers):
        # During initial sync, catalog_xmin on a new standby may be newer
        # than on an idle publisher. Keep decoding snapshots so the slot can
        # become persistent. Never advance a slot by skipping user changes.
        if self.consumed < len(self.writes):
            self.evidence(leader, "client records before next fault")

        def ready():
            if all(self.slot_ready(node) for node in peers):
                return True
            self.sql(leader, "SELECT pg_current_xact_id(); SELECT pg_log_standby_snapshot();")
            self.logical_events(leader)
            return False

        wait("persistent synchronized PG17 failover slots", ready, limit=48, interval=2)

    def evidence(self, leader, stage, nodes=NODES):
        wait(stage + " role, lock, replicas and routes", lambda: self.stable(leader, nodes))
        wait("replication of all acknowledged rows", lambda: self.replicated(nodes))
        wait("same signed tokens and RLS", self.auth, limit=35)
        key_hashes = set()
        for n in nodes:
            value = self.d.run(n, "sha256sum", "/etc/postgresql-custom/pgsodium_root.key").split()[0]
            key_hashes.add(value)
            verify = self.sql(n, """
                SELECT (SELECT count(*) FROM pg_roles WHERE rolname IN
                ('supabase_admin','authenticator','supabase_storage_admin','supabase_auth_admin','anon','authenticated','service_role')),
                EXISTS(SELECT 1 FROM pg_database WHERE datname='_supabase'),
                to_regprocedure('auth.uid()') IS NOT NULL,
                (SELECT count(*) FROM pg_extension WHERE extname IN ('pgcrypto','pg_stat_statements','plpgsql')),
                current_setting('server_version_num');""")
            require(verify == "7|t|t|3|170006", "unexpected Supabase roles, extensions or bootstrap database: " + verify)
        require(len(key_hashes) == 1, "private pgsodium roots diverged")
        timeline = int(self.sql(leader, "SELECT left(pg_walfile_name(pg_current_wal_lsn()),8);"), 16)
        # Avoid asking for a second switch on a completely idle segment.
        self.sql(leader, "SELECT pg_create_restore_point('ha_lab_archive');")
        segment = self.sql(leader, "SELECT pg_walfile_name(pg_switch_wal());")
        require(bool(re.fullmatch("[0-9A-F]{24}", segment)), "invalid archive segment")
        size = self.sql(leader, "SELECT pg_size_bytes(current_setting('wal_segment_size'));")
        wait("complete local archive", lambda: self.d.run(leader, "stat", "-c", "%s",
             CUSTOM + "/ha-archive/" + segment, optional=True) == size, limit=25)
        slots = self.sql(leader, "SELECT count(*) FROM pg_replication_slots WHERE slot_type='physical' AND active;")
        require(int(slots) >= len(nodes) - 1, "missing active physical slots")
        events = self.logical_events(leader)
        synced = [n for n in nodes if n != leader and self.slot_ready(n)]
        self.log(stage, logicalInsertIDs=events, synchronizedSlotPeers=synced, goTrueWriterDNS="writer",
                 writer=leader, etcdLeaderKey=leader, replicas=[n for n in nodes if n != leader],
                 timeline=timeline, archivedWAL=segment, activeSlots=int(slots), routes=list(WRITERS),
                 confirmedRows=len(self.writes), sameTokensAndRLS=True, sameGoTrueUsers=True, bootstrapIdentity=True, samePrivateKey=True)
        return timeline

    def sync(self, leader):
        target = self.sql(leader, """
            SELECT r.application_name FROM pg_stat_replication r
            JOIN pg_replication_slots s ON s.active_pid=r.pid
            WHERE r.sync_state='sync' AND r.state='streaming' AND s.slot_type='physical' LIMIT 1;""", True)
        return target if target in NODES and target != leader else None

    def paused_peers(self, leader, strict):
        """A short peer freeze proves whether commit needs an external acknowledgement."""
        replicas = [n for n in NODES if n != leader]
        self.d.act("pause", *replicas)
        try:
            require(all(self.d.state(n) == "paused" for n in replicas), "replicas not suspended")
            if not strict:
                self.write("writer-a", "async while peers paused")
                self.log("asynchronous commit with both standbys paused", confirmedID=self.writes[-1])
                return
            number = len(self.writes) + 1
            started = time.monotonic()
            self.d.command("exec", "-d", self.d.containers["probe"], "sh", "-ec",
                           "PGAPPNAME=lab_wait psql -XqAtw -v ON_ERROR_STOP=1 -h writer-a -U ha_probe -d postgres "
                           f'''-c "INSERT INTO public.ha_commits VALUES ({number},'{self.owner}') RETURNING id;" '''
                           ">/tmp/sync-out && touch /tmp/sync-ack")
            wait("strict synchronous commit waiting", lambda: self.sql(leader, """
                SELECT count(*) FROM pg_stat_activity
                WHERE application_name='lab_wait' AND wait_event='SyncRep';""") == "1", limit=5)
            require(self.d.run("probe", "test", "-e", "/tmp/sync-ack", optional=True) is None,
                    "commit returned before a synchronous response")
            blocked = round((time.monotonic() - started) * 1000)
        finally:
            self.d.act("unpause", *replicas)
        wait("commit after standby resumes", lambda: self.d.run("probe", "sh", "-ec",
             "test -e /tmp/sync-ack && cat /tmp/sync-out", optional=True) == str(number))
        elapsed = round((time.monotonic() - started) * 1000)
        self.writes.append(number)
        self.report["writes"].append({"id": number, "path": "writer-a", "stage": "resume strict peer",
                                      "elapsedMs": elapsed})
        self.log("strict synchronous commit waiting in SyncRep", confirmedID=number,
                 waitingObservedMs=blocked, ackAfterUnpauseMs=elapsed)

    def planned(self, old, candidate):
        self.await_slots(old, [n for n in NODES if n != old])
        require(self.stable(old) and candidate == self.sync(old), "unsafe planned transition")
        self.d.command("exec", "-d", self.d.containers["probe"], "sh", "-c",
                       "PGAPPNAME=lab_sticky PGOPTIONS='-c statement_timeout=0' psql -Xw -h writer-a -U ha_probe -d postgres -c 'select pg_sleep(150)' "
                       ">/dev/null 2>&1 || touch /tmp/session-lost")
        wait("a pinned SQL connection", lambda: self.sql(old, "SELECT count(*) FROM pg_stat_activity WHERE application_name='lab_sticky';") == "1")
        started = time.monotonic()
        # Submit exactly once. A missing reply is never treated as proof of
        # failure. Resolve the outcome from the lease and actual SQL roles.
        response = self.api(old, "switchover", "POST", {"leader": old, "candidate": candidate}, timeout=1)
        wait("planned target's DCS lease", lambda: self.lock() == candidate and self.routes(candidate), limit=90)
        wait("synchronous standby following planned switch", lambda: self.sync(candidate))
        self.write("writer-b", "planned")
        elapsed = round((time.monotonic() - started) * 1000)
        wait("disconnection of pinned session",
             lambda: self.d.run("probe", "test", "-e", "/tmp/session-lost", optional=True) is not None)
        self.log("planned switch observed", slotSyncedBefore=True, previous=old, current=candidate,
                 replyReceived=response is not None,
                 newWriteMs=elapsed, oldConnectionClosed=True, attempts=1)
        return candidate

    def operate(self):
        leader = NODES[0]
        wait("three roles", lambda: self.stable(leader))
        for route in WRITERS:
            self.write(route, "async")
        self.paused_peers(leader, False)
        original = self.evidence(leader, "async bootstrap")
        result = self.api(leader, "config", "PATCH", {"synchronous_mode": True, "synchronous_mode_strict": True,
                                                     "synchronous_node_count": 1, "check_timeline": True,
                                                     "maximum_lag_on_failover": 262144})
        require(result is not None, "Patroni rejected strict synchronous mode")
        candidate = wait("one synchronous candidate", lambda: self.sync(leader))
        for route in WRITERS:
            self.write(route, "strict")
        self.paused_peers(leader, True)
        self.evidence(leader, "strict synchronous before maintenance")
        leader = self.planned(leader, candidate)
        recent = self.evidence(leader, "old primary rejoined as standby")
        require(recent > original, "timeline did not advance")
        return leader, recent

    def diagnostics(self):
        # The lab contains only newly generated test credentials. Hide those
        # too, even if a third-party component logs a rejected connection.
        if self.rest_status:
            print("Authentication probe:", self.rest_status, file=sys.stderr)
        for name, ident in self.d.containers.items():
            if name not in ("pg-a", "pg-b", "pg-c", "seed", "dcs-a", "writer-a", "auth", "rest", "standalone", "basebackup"):
                continue
            data = subprocess.run(["docker", "logs", "--tail", "90", ident], stdout=subprocess.PIPE,
                                  stderr=subprocess.STDOUT, timeout=10).stdout.decode("utf-8", "replace")
            for value in [self.password, self.jwt, *self.tokens]:
                data = data.replace(value, "[redacted]")
            lines = [line[:200] for line in data.splitlines()
                     if re.search("exception|error|fatal|invalid|fail|permission|not found|missing|denied|not exist", line, re.I)]
            if name in NODES:
                state = self.sql(name, """
                    SELECT current_setting('archive_mode'), last_archived_wal, last_failed_wal,
                        (SELECT string_agg(name, ',') FROM pg_settings WHERE pending_restart),
                        (SELECT string_agg(concat_ws(':', slot_name,synced,temporary,failover,catalog_xmin,invalidation_reason),',') FROM pg_replication_slots)
                    FROM pg_stat_archiver;""", True)
                print(name, "archive/pending settings/slots", state, file=sys.stderr)
            print(name, self.d.state(name), "\n".join(lines[-4:])[-700:], file=sys.stderr)


def _staged_preview(scope, preview, workspace=False):
    # Go already verified the three artifacts. This separate admission rule
    # permits just the lab's fixed, fresh topology. Never interpret arbitrary
    # etcd arguments, Patroni hooks, paths or proxy configuration as lab input.
    require(isinstance(scope, str) and re.fullmatch(r"sbi-ha-[0-9a-f]{32}", scope)
            and isinstance(preview, dict) and preview.get("scope") == scope,
            "incorrect staged lab scope")
    try:
        snapshot = json.dumps(preview, sort_keys=True, allow_nan=False)
    except (TypeError, ValueError, OverflowError, RecursionError):
        raise Failure("invalid staged preview") from None
    expected = topology(scope, "strict_sync", workspace=workspace)
    # Python object equality would conflate true with 1 and 64 with 64.0.
    require(snapshot == json.dumps(expected, sort_keys=True), "unexpected staged topology")
    return json.loads(snapshot)


def _strict_policy(lab, leader):
    try:
        policy = json.loads(lab.api(leader, "config") or "{}")
    except (ValueError, TypeError):
        raise Failure("invalid replication policy") from None
    require(isinstance(policy, dict) and (policy.get("synchronous_mode") is True or policy.get("synchronous_mode") == "on")
            and policy.get("synchronous_mode_strict") is True and policy.get("synchronous_node_count") == 1
            and policy.get("primary_stop_timeout") == 3, "strict synchronous policy missing")


def _check_replica_mounts(lab, replica, ident):
    d = lab.d
    member = lab.manifest["members"][NODES.index(replica)]
    expected = {PGDATA: member["dataVolume"], CUSTOM: member["configVolume"]}
    require(d.containers.get(replica) == ident and all(
        name in d.volumes and d.owned_volume(name) for name in expected.values()), "replica ownership changed")
    try:
        mounts = json.loads(d.command("inspect", "--format", "{{json .Mounts}}", ident))
        actual = {m["Destination"]: m["Name"] for m in mounts if m["Destination"] in expected
                  and m["Type"] == "volume" and m["RW"] is True}
    except (ValueError, TypeError, KeyError):
        raise Failure("invalid replica mounts") from None
    require(actual == expected, "replica volumes changed")


def _staged_rows(lab):
    ids = ",".join(map(str, lab.writes))
    return (f"SELECT string_agg(id::text, ',' ORDER BY id)='{ids}' AND bool_and(owner_id='{lab.owner}') "
            "FROM public.ha_commits;")


def _restart_replica(lab, leader, synchronous):
    # Never replace a container or run initialization again. Pick only a
    # streaming physical standby which is not the synchronous acknowledger.
    d = lab.d
    replica = next(n for n in NODES[1:] if n != synchronous)
    ident = d.containers[replica]
    _check_replica_mounts(lab, replica, ident)
    state = lab.sql(leader, f"""
        SELECT r.sync_state FROM pg_stat_replication r JOIN pg_replication_slots s ON s.active_pid=r.pid
        WHERE s.slot_type='physical' AND r.state='streaming' AND r.application_name='{replica}';""")
    require(state in ("async", "potential") and lab.role(replica) == "replica"
            and lab.sync(leader) == synchronous, "replica is not eligible for restart")
    d.act("stop", replica)
    require(d.state(replica) == "exited", "replica did not stop")
    _check_replica_mounts(lab, replica, ident)
    live = (leader, synchronous)
    wait("remaining synchronous standby", lambda: lab.stable(leader, live) and lab.sync(leader) == synchronous)
    _strict_policy(lab, leader)
    lab.write(WRITERS[1], "staged standby offline")
    check = _staged_rows(lab)
    wait("second commit on synchronous standby", lambda: lab.sql(synchronous, check, True) == "t")
    require(d.state(replica) == "exited" and lab.sync(leader) == synchronous, "replica outage changed during write")
    lab.log("second write acknowledged with one standby stopped", stopped=replica,
            synchronousStandby=synchronous, confirmedRows=len(lab.writes))
    d.act("start", replica)
    wait("restarted physical replica", lambda: lab.stable(leader))
    _check_replica_mounts(lab, replica, ident)
    wait("both acknowledged rows on both replicas", lambda: all(lab.sql(n, check, True) == "t" for n in NODES[1:]))
    require(all(lab.query(route, check) == "t" for route in WRITERS), "writer routes disagree after restart")
    _strict_policy(lab, leader)
    return replica


def staged_bootstrap(d, pg, etcd, preview, fail_after=None, dcs_tls=False, compare_retries=False, workspace=False):
    """Boot only the database tier. The caller always owns d.cleanup()."""
    require(fail_after in (None, "seed"), "invalid staged failure point")
    require(not compare_retries or dcs_tls, "retry comparison requires the TLS seat drill")
    require(not workspace or not dcs_tls, "workspace bootstrap is independent of the quorum drill")
    manifest = _staged_preview(d.name, preview, workspace)
    require(d.net is None and not d.volumes and not d.containers, "staged lab requires a fresh scope")
    d.verify()
    lab = Lab(d, pg, etcd, policy="strict_sync")
    lab._manifest = manifest
    if workspace:
        from dcs_tls import DCSTLS
        # No project keys, Agent private keys or host paths enter this test.
        # Use the runtime config verbatim with disposable test credentials.
        lab.dcs_tls = DCSTLS(d.name, workspace=True)
    if dcs_tls:
        from dcs_tls import DCSTLS, exercise_quorum
        lab.report["configSHA256"] = hashlib.sha256(json.dumps(manifest, sort_keys=True).encode()).hexdigest()
        lab._manifest = topology(d.name, "strict_sync", dcs_tls=True)
        lab.dcs_tls = DCSTLS(d.name)
    lab.report["images"] = {ref: d.images[ref] for ref in (DB, ENVOY)}
    lab.start_database(logical=False, fail_after=fail_after)

    expected = {m[key] for m in manifest["members"] for key in ("etcdVolume", "dataVolume", "configVolume")}
    require(len(expected) == len(d.volumes) == 9 and set(d.volumes) == expected,
            "expected nine independent database volumes")
    leader = NODES[0]
    wait("three staged database roles", lambda: lab.stable(leader))
    _strict_policy(lab, leader)
    require(all(lab.sql(node, "SHOW max_connections;") == "64" for node in NODES),
            "incorrect database connection limit")
    wait("a synchronous physical standby", lambda: lab.sync(leader))
    lab.write(WRITERS[0], "staged strict bootstrap")
    check = _staged_rows(lab)
    require(lab.query(WRITERS[1], check) == "t", "second writer did not read the acknowledged row")
    wait("acknowledged row on both physical replicas",
         lambda: all(lab.sql(node, check, True) == "t" for node in NODES[1:]))
    # Check identity and roles again after replay, including the DCS lock and
    # both proxy destinations. An unexpected promotion is a failed bootstrap.
    standby = lab.sync(leader)
    require(standby in NODES[1:] and lab.majority(3) and lab.stable(leader),
            "staged cluster changed during verification")
    lab.log("first acknowledged row on both replicas", writer=leader, confirmedRows=1)
    restarted = _restart_replica(lab, leader, standby)
    standby = lab.sync(leader)
    require(standby in NODES[1:] and lab.majority(3) and lab.stable(leader),
            "staged cluster changed after replica restart")
    verified = dict(writer=leader, replicas=list(NODES[1:]), routes=list(WRITERS), synchronousStandby=standby,
                    confirmedRows=len(lab.writes), sameSystemID=True, independentVolumes=len(expected),
                    restartedReplica=restarted, sameVolumesAfterRestart=True, strictSyncAfterRestart=True)
    lab.log("staged database bootstrap and replica restart verified", **verified)
    lab.report.update(verified)
    if dcs_tls:
        exercise_quorum(lab, leader, compare_retries)
    return lab.report


def exercise(d, pg, etcd, partition=False, standalone_copy=False):
    lab = Lab(d, pg, etcd)
    try:
        lab.start()
        leader, timeline = lab.operate()
        from faults import router_loss, crash, quorum_loss, refresh_stale_slot
        router_loss(lab, leader)
        refresh_stale_slot(lab, leader, timeline)
        leader = crash(lab, leader, timeline)
        leader, timeline = quorum_loss(lab, leader)
        if partition:
            from faults import network_partition
            leader = network_partition(lab, leader, timeline)
        if standalone_copy:
            from standalone import standalone
            standalone(lab, leader)
        return lab.report
    except Exception:
        lab.diagnostics()
        raise
