"""Three resident Patroni nodes for the isolated whole-node joint drill."""
import base64
import json
from pathlib import Path
import secrets

from fixture import NODES
from scenarios import APK, PGDATA, PSQL, _patroni, require, wait


GUARD = Path(__file__).resolve().parents[2] / "internal/hapgprimary/promotion_local_guard.py"
RUN = "/run/supabase-ha/"
HBA = b"""local all postgres trust
host all postgres 127.0.0.1/32 trust
host all postgres ::1/128 trust
hostssl postgres ha_realtime,lab_client 127.0.0.1/32 scram-sha-256
host replication ha_repl all scram-sha-256
hostssl postgres ha_repl all scram-sha-256
host all all all reject
"""
SETUP = """
export PYTHONPATH=/opt/lab PYTHONDONTWRITEBYTECODE=1
mkdir -p /var/run/postgresql "$PGDATA" /etc/postgresql-custom/ha-archive /run/supabase-ha
chown postgres:postgres /var/run/postgresql "$PGDATA" /etc/postgresql-custom/ha-archive /opt/lab/patroni.json /opt/lab/server.key /run/supabase-ha
chmod 700 "$PGDATA" /run/supabase-ha
ln -s /opt/lab/tls /run/supabase-ha/tls
"""
SEED = """
chown postgres:postgres /opt/lab/seed.sql
chmod 600 /opt/lab/seed.sql
su-exec postgres initdb --no-locale -U postgres -A trust -D "$PGDATA"
su-exec postgres pg_ctl -D "$PGDATA" -l /tmp/init.log -o "-k /tmp -c listen_addresses='' -c wal_level=logical -c max_connections=64" -w start
su-exec postgres psql -Xq -v ON_ERROR_STOP=1 -h /tmp -d postgres -f /opt/lab/seed.sql
su-exec postgres pg_ctl -D "$PGDATA" -m fast -w stop
"""
START = "exec su-exec postgres python3 -m patroni /opt/lab/patroni.json 2>&1\n"


class WholePG:
    def __init__(self, lab, certs, bootstrap):
        self.lab = lab
        self.d = lab.d
        self.certs = certs
        self.bootstrap = bootstrap
        self.lab.sql = self.sql
        self.pids = {}

    def sql(self, node, statement, optional=False):
        return self.d.run(node, *PSQL, "-h", "127.0.0.1", "-U", "postgres", payload=statement.encode(),
                          timeout=8, optional=optional)

    def member(self, node, rejoin=False):
        i = NODES.index(node)
        cfg = _patroni(self.lab.manifest["members"][i]["patroni"], self.lab.password, False)
        cfg["tags"] = {"nofailover": node != "pg-a" or rejoin}
        cfg["bootstrap"]["dcs"].update(loop_wait=1, retry_timeout=3)
        pg = cfg["postgresql"]
        pg.pop("custom_conf")
        pg["authentication"]["superuser"]["username"] = "postgres"
        if node == "pg-b":
            pg["pre_promote"] = "python3 -I -B /opt/lab/election.py"
        elif node == "pg-c" or rejoin:
            pg["pre_promote"] = "/bin/false"
        for params in (pg["parameters"], cfg["bootstrap"]["dcs"]["postgresql"]["parameters"]):
            # Reconnect C quickly after loss of A without extending the controller deadline.
            params.update(wal_retrieve_retry_interval="250ms", wal_receiver_status_interval="1s",
                          hba_file="/opt/lab/hba.conf", ssl="on", ssl_cert_file="/opt/lab/server.crt",
                          ssl_key_file="/opt/lab/server.key", wal_level="logical")
            params.pop("ident_file", None)
        files = {**self.lab.pg, **self.lab.dcs_tls.files("rejoin-a" if rejoin else node),
                 "opt/lab/patroni.json": json.dumps(cfg).encode(), "opt/lab/hba.conf": HBA,
                 "opt/lab/election.py": GUARD.read_bytes()}
        for key in ("server.crt", "server.key"):
            files["opt/lab/" + key] = self.certs[node][key]
        command = APK + self.lab.dcs_tls.setup + SETUP
        if node == "pg-a" and not rejoin:
            files["opt/lab/seed.sql"] = (f"CREATE ROLE ha_repl LOGIN REPLICATION PASSWORD '{self.lab.password}';\n" +
                                          self.bootstrap).encode()
            command += SEED
        suffix = "-replacement-" + secrets.token_hex(4) if rejoin else ""
        self.lab.data[node] = self.lab.member_volume(i, "data", suffix)
        self.d.create(node, command + START, files, [(self.lab.data[node], PGDATA, False)], memory=640)

    def check(self):
        current = {}
        for node in NODES:
            cmd = self.d.run(node, "cat", "/proc/1/cmdline")
            require("\0-m\0patroni\0" in cmd, node + " is not running Patroni")
            current[node] = int(self.d.command("inspect", "--format", "{{.State.Pid}}", self.d.containers[node]))
            require(current[node] > 0 and current[node] == self.pids.get(node, current[node]), "Patroni restarted")
        self.pids = current
        return current.copy()

    def start(self):
        self.member("pg-a")
        wait("whole Patroni A", lambda: self.lab.api("pg-a", "primary"))
        self.lab.system = self.sql("pg-a", "SELECT system_identifier FROM pg_control_system()")
        self.member("pg-b")
        wait("synchronous B", lambda: self.lab.sync("pg-a") == "pg-b")
        self.member("pg-c")
        wait("both replicas", lambda: self.lab.streaming("pg-a", 2) and self.lab.sync("pg-a") == "pg-b"
             and all(self.lab.api(n, "replica") for n in NODES[1:]))
        require(self.lab.lock() == "pg-a" and self.lab.system.isdigit(), "invalid primary")
        self.lab.log("three resident Patroni processes, strict synchronous B", pids=self.check())

    def promoted(self, previous):
        wait("B primary with synchronous C", lambda: self.lab.api("pg-b", "primary") and
             self.lab.lock() == "pg-b" and self.lab.sync("pg-b") == "pg-c", limit=45)
        ticket = json.loads(self.d.run("pg-b", "cat", RUN + "election.json"))
        self.reserved = ticket["reserved"]
        require(ticket["scope"] == self.d.name and ticket["seat"] == "B" and ticket["strict"]
                and ticket["previous"] < ticket["deleted"] < self.reserved, "invalid automatic reservation")
        key = f"/supabase-manager/failover/{self.d.name}/{previous}"
        raw = self.lab.dcs_request("dcs-b", "v3/kv/range", {"key": base64.b64encode(key.encode()).decode()})
        marker, = json.loads(raw)["kvs"]
        require(ticket["previous"] == previous and int(marker["create_revision"]) == self.reserved
                and int(marker["mod_revision"]) == self.reserved and not int(marker.get("lease", 0))
                and base64.b64decode(marker["value"]) == f"B:{ticket['deleted']}".encode(),
                "controller reservation changed or disagrees with the Patroni ticket")
        for name in ("used", "ready"):
            require(self.d.run("pg-b", "cat", RUN + "election." + name) == str(self.reserved),
                    "missing pre_promote receipt")
        require(self.lab.role("pg-c") == "replica", "C failed to follow B")
        self.lab.log("B promoted through pre_promote with C synchronous", reservation=self.reserved, pids=self.check())

    def rejoin(self):
        old = self.lab.data["pg-a"]
        self.d.act("kill", "pg-a")
        self.d.discard("pg-a")
        self.member("pg-a", rejoin=True)
        require(old != self.lab.data["pg-a"], "old PGDATA reused")
        wait("fresh A replica", lambda: self.lab.api("pg-a", "replica") and self.lab.role("pg-a") == "replica"
             and self.lab.streaming("pg-b", 2), limit=90)
        require(self.lab.lock() == "pg-b", "B lost leadership after A rejoin")
        self.lab.log("A rejoined on new PGDATA")
