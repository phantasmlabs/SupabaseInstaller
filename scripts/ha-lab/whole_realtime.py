"""Realtime evidence for a single network cut of a pre-running Patroni node."""
import json
import secrets
import subprocess
import time
from types import SimpleNamespace

from fixture import Failure
from joint_realtime import ASSETS, NODE, RT, prepare, replicas
from scenarios import require, wait
from session_failover import arm_seats, check_joint

IMAGES = {NODE: replicas["IMAGES"][NODE], RT: replicas["SESSION_IMAGES"][RT]}

# Run in the application network. Do not treat a failed DNS lookup as a closed
# Agent. Only the explicitly disconnected database is exempt from this probe.
CHECK_SQL = """
import os, socket, sys
import psycopg2

active, seats = sys.argv[1:]
for seat in seats:
    host = "pg-" + seat
    port = 6401 + "abc".index(seat)
    address = socket.gethostbyname(host)
    with socket.socket() as sock:
        sock.settimeout(2)
        try:
            sock.connect((address, port))
            sock.sendall(bytes.fromhex("0000000804d2162f"))
            accepted = sock.recv(1)
        except (ConnectionRefusedError, ConnectionResetError, BrokenPipeError):
            accepted = b""
        if accepted != (b"S" if seat == active else b""):
            raise RuntimeError("unexpected Agent admission")
    try:
        bypass = psycopg2.connect(host=host, port=5432, user="ha_realtime", dbname="postgres",
                                  password=os.environ["DB_PASSWORD"], connect_timeout=2,
                                  sslmode="verify-full", sslrootcert="/tmp/pg-ca.crt")
    except psycopg2.OperationalError:
        pass
    else:
        bypass.close()
        raise RuntimeError("application bypassed Agent")
print("checked")
"""


class WholeRealtime:
    def __init__(self, d, pg):
        self.d = d
        self.lab = SimpleNamespace(d=d, pg=dict(pg))
        self.password = secrets.token_hex(32)
        jwt = secrets.token_hex(40)
        self.values = dict(API_JWT_SECRET=jwt, ANON_KEY=replicas["token"](jwt, "anon"),
                           DB_PASSWORD=secrets.token_hex(24), DB_ENC_KEY=secrets.token_hex(8),
                           SECRET_KEY_BASE=secrets.token_hex(40))
        self.report = {"subscriptions": [], "agentAdmission": []}

    def bootstrap(self):
        dump = subprocess.check_output(["docker", "run", "--rm", "--network", "none", "--read-only",
                                        "--pull=never", "--entrypoint", "/bin/cat", self.d.images[RT],
                                        prepare["SOURCE"]], timeout=30)
        tenant = prepare["render"](dump).replace(r"\password ha_realtime",
                    "ALTER ROLE ha_realtime PASSWORD '" + self.values["DB_PASSWORD"] + "';")
        return ((ASSETS / "joint.sql").read_text() + "\n" + tenant +
                "\nRESET ROLE; GRANT SELECT ON public.events TO ha_realtime; "
                "ALTER ROLE lab_client PASSWORD '" + self.password + "';\n")

    def _sql(self, seat, query):
        return self.d.run("pg-" + seat, "psql", "-U", "postgres", "-h", "127.0.0.1",
                          "-d", "postgres", "-XAtqw", "-v", "ON_ERROR_STOP=1", "-c", query)

    def _ports(self, active, seats):
        require(self.d.run("rt-c", "python3", "-I", "-c", CHECK_SQL, active or "-", seats) == "checked",
                "unexpected Agent or direct SQL route")
        for seat in seats:
            locks = self._sql(seat, """SELECT count(*) FROM pg_locks WHERE locktype='advisory'
                                     AND classid=1208026154 AND objid=1 AND objsubid=2 AND granted""")
            require(locks == ("1" if seat == active else "0"), "unexpected Realtime lock on " + seat)
        self.report["agentAdmission"].append({"reachableSeats": list(seats), "active": active})

    def _journal(self, seat, event, limit):
        wait("Realtime " + seat + " " + event, lambda: event in (
            self.d.run("rt-" + seat, "cat", "/tmp/leases", optional=True) or "").split(), limit=limit, interval=.3)

    def _subscribe(self, seat):
        port = {"a": 6401, "b": 6402}[seat]
        self.d.command("exec", "-d", self.d.containers["client"], "sh", "-c",
                       f"node /tmp/joint.cjs rt-{seat} {port} whole-node >/tmp/{seat}.tmp; "
                       f"mv /tmp/{seat}.tmp /tmp/{seat}.json")

        def delivered():
            result = self.d.run("client", "cat", f"/tmp/{seat}.json", optional=True)
            if result is not None:
                raise Failure("subscription stopped prematurely: " + result[:120])
            return self.d.run("client", "test", "-f", f"/tmp/rt-{seat}.ready", optional=True) is not None
        wait("WebSocket delivery on " + seat, delivered, limit=55)

    def _closed(self, seat):
        self._journal(seat, "closed", 20)
        event = json.loads(wait("server disconnected WebSocket", lambda: self.d.run(
            "client", "cat", f"/tmp/{seat}.json", optional=True), limit=6))
        require(event == {"host": "rt-" + seat, "disconnectedByServer": True,
                          "delivered": 11 if seat == "a" else 21, "otherUserHidden": True,
                          "gapReconciled": seat == "b"}, "incomplete WebSocket delivery or unexpected user")
        self.report["subscriptions"].append(event)
        wait("Realtime process exited", lambda: self.d.state("app-" + seat) == "exited", limit=5)

    def start(self, ca):
        self.lab.pg["tmp/pg-ca.crt"] = ca
        self.d.create("client", ["-e", "setInterval(()=>{},60000)"],
                      {"tmp/pg-ca.crt": ca, "tmp/joint.cjs": (ASSETS / "joint.cjs").read_bytes()},
                      env=dict(PGPASSWORD=self.password, JWT_START=str(int(time.time())),
                               API_JWT_SECRET=self.values["API_JWT_SECRET"], ANON_KEY=self.values["ANON_KEY"]),
                      entry="node", image=NODE, memory=256)
        self.armed = arm_seats(self.lab, RT, self.values, joint=True)
        self._journal("a", "seed", 40)
        self._subscribe("a")
        check_joint(self.lab, self.armed, "pg-a")
        require(self._sql("a", """SELECT NOT EXISTS (SELECT FROM pg_roles WHERE
            (rolsuper OR rolcreaterole OR rolcreatedb OR rolbypassrls) AND
            (pg_has_role('ha_realtime', oid, 'MEMBER') OR pg_has_role('lab_client', oid, 'MEMBER')))""") == "t",
                "privileged application identity")
        self._ports("a", "abc")

    def disconnected(self):
        self._closed("a")
        self.check_vacant()

    def check_vacant(self):
        check_joint(self.lab, self.armed, "vacant")
        self._ports(None, "bc")

    def takeover(self):
        self._journal("b", "reuse", 35)
        self._subscribe("b")
        self.report["handoff"] = check_joint(self.lab, self.armed, "pg-b")
        self._ports("b", "bc")
        wait("read-only C replayed all events", lambda: self._sql("c", """
            SELECT pg_is_in_recovery() AND array_agg(id ORDER BY id)=ARRAY[10,11,15,20,21]
            FROM public.events""") == "t", limit=20)
        self.report["standbyEvents"] = [10, 11, 15, 20, 21]

    def check_rejoined(self):
        self._ports("b", "abc")
        check_joint(self.lab, self.armed, "pg-b")

    def finish(self):
        self._closed("b")
        self.report["afterExpiry"] = check_joint(self.lab, self.armed, None)
        self._ports(None, "abc")
