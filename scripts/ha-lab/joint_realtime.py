"""One fault, one controller, three pre-armed Realtime seats. Synthetic data only."""
import argparse
import json
import os
from pathlib import Path
import runpy
import secrets
import signal
import subprocess
import sys
import tempfile
import time
from types import SimpleNamespace

HERE = Path(__file__).resolve().parent
sys.path.insert(0, str(HERE))
from fixture import Docker, Failure, check_local_engine, dependencies, inputs
from scenarios import APK, require, wait
from joint_agent import build_agent
from session_failover import arm_seats, check_joint

ROOT = HERE.parents[1]
replicas = runpy.run_path(str(HERE.parent / "run-replica-acceptance.py"))
prepare = runpy.run_path(str(HERE.parent / "render-ha-realtime-prepare.py"))
RT = replicas["REALTIME"]
NODE = replicas["STORAGE"]
ASSETS = replicas["ARTIFACTS"]


def exercise(d, cache, fault):
    pg, packages = inputs(dependencies(cache))
    with tempfile.TemporaryDirectory() as work:
        binary = Path(work) / "controller"
        subprocess.run(["go", "test", "-tags=integration", "-c", "-o", str(binary), "./internal/hapgprimary"],
                       check=True, cwd=ROOT, env=dict(os.environ, GOOS="linux", GOARCH="arm64", CGO_ENABLED="0"))
        files = {**pg, "tmp/joint-agent": build_agent(ROOT, Path(work)), "tmp/controller": binary.read_bytes(), "tmp/joint_patroni.py": (HERE / "joint_patroni.py").read_bytes()}
    files["tmp/etcd"] = subprocess.check_output(["tar", "-xOf", "-", "usr/bin/etcd"],
                                                input=packages["tmp/ha/etcd-3.6.10-r1.apk"])
    password = secrets.token_hex(32)
    jwt = secrets.token_hex(40)
    values = dict(API_JWT_SECRET=jwt, ANON_KEY=replicas["token"](jwt, "anon"), DB_PASSWORD=secrets.token_hex(24),
                  DB_ENC_KEY=secrets.token_hex(8), SECRET_KEY_BASE=secrets.token_hex(40))
    dump = subprocess.check_output(["docker", "run", "--rm", "--network", "none", "--read-only", "--pull=never",
                                    "--entrypoint", "/bin/cat", d.images[RT], prepare["SOURCE"]])
    bootstrap = prepare["render"](dump).replace(r"\password ha_realtime",
                    "ALTER ROLE ha_realtime PASSWORD '" + values["DB_PASSWORD"] + "';")
    files["tmp/bootstrap.sql"] = ((ASSETS / "joint.sql").read_text() + "\n" + bootstrap +
                                  "\nRESET ROLE; GRANT SELECT ON public.events TO ha_realtime; ALTER ROLE lab_client PASSWORD '" + password + "';").encode()
    if fault == "partition":
        # Isolate only A's mTLS DCS path. Clients must still reach A.
        d.create("dcs-link-a", ["-e", """
const net = require("net")
net.createServer(client => {
  const peer = net.connect(2379, "db")
  for (const [a,b] of [[client,peer],[peer,client]]) {
    a.on("error", () => b.destroy()).on("close", () => b.destroy()).pipe(b)
  }
}).listen(2379, "0.0.0.0")
"""], entry="node", image=NODE, memory=128)
    d.create("db", APK + """
mkdir -p /run/supabase-ha/tls
chown -R postgres:postgres /run/supabase-ha
export PYTHONPATH=/opt/lab PYTHONDONTWRITEBYTECODE=1
echo '127.0.0.2 dcs-a dcs-c' >>/etc/hosts
echo '127.0.0.1 dcs-b' >>/etc/hosts
cd /tmp
chmod 755 etcd controller joint-agent
chown postgres bootstrap.sql
chmod 600 bootstrap.sql
export SBI_LINKED_REALTIME=1 SBI_VACANCY_MODE=joint HA_ETCD_VACANCY_CHILD=1
exec su-exec postgres ./controller -test.run='^TestEtcdVacancyChild$' -test.timeout=200s -test.v 2>&1
""", files, memory=1100, aliases=("pg-a","pg-b","pg-c"), env={"SBI_JOINT_FAULT": fault})
    ca = wait("per-run PG root", lambda: d.run("db", "cat", "/tmp/5401-pg-ca.crt", optional=True),
              limit=20).encode() + b"\n"
    d.create("client", ["-e", "setInterval(()=>{},60000)"], {"tmp/pg-ca.crt": ca, "tmp/joint.cjs": (ASSETS / "joint.cjs").read_bytes()},
             env={"PGPASSWORD": password, "JWT_START": str(int(time.time())), "API_JWT_SECRET": jwt, "ANON_KEY": values["ANON_KEY"]}, entry="node", image=NODE, memory=256)

    def alive():
        require(d.state("db") == "running", "controller exited before live checks")
        return True

    def signal_db(name):
        d.run("db", "touch", "/tmp/" + name)

    def journal(seat, event):
        return alive() and event in (d.run("rt-" + seat, "cat", "/tmp/leases", optional=True) or "")

    def probe(seat, port):
        d.command("exec", "-d", d.containers["client"], "sh", "-c",
                  f"node /tmp/joint.cjs rt-{seat} {port} >/tmp/{seat}.tmp; mv /tmp/{seat}.tmp /tmp/{seat}.json")

        def subscribed():
            alive()
            if d.run("client", "test", "-f", f"/tmp/{seat}.json", optional=True) is not None:
                raise Failure("subscription stopped prematurely: " + d.run("client", "cat", f"/tmp/{seat}.json")[:120])
            return d.run("client", "test", "-f", f"/tmp/rt-{seat}.ready", optional=True) is not None
        wait("WebSocket event delivery on " + seat, subscribed, limit=45)

    def disconnected(seat):
        result = json.loads(wait("WebSocket revoked", lambda: d.run("client", "cat", f"/tmp/{seat}.json",
                                                                  optional=True), limit=6))
        require(result.get("disconnectedByServer"), "missing server-initiated disconnect")
        require(result["otherUserHidden"] and result["delivered"] == (11 if seat == "a" else 21),
                "missing or cross-user delivery")
        return result

    # Probe a PostgreSQL TLS negotiation from the application network. The
    # inactive Agent can accept TCP and immediately close it before forwarding.
    def ingress(active):
        code = """
import socket, sys
for n in range(1,4):
    for port in (5400+n,6400+n):
        with socket.socket() as sock:
            sock.settimeout(2)
            try:
                sock.connect(("db",port))
                if port < 6400:
                    raise RuntimeError("direct backend reachable")
                sock.sendall(bytes.fromhex("0000000804d2162f"))
                data=sock.recv(1)
            except (ConnectionRefusedError,ConnectionResetError,BrokenPipeError):
                data=b""
            expected=b"S" if port==int(sys.argv[1]) else b""
            if data!=expected:
                raise RuntimeError("wrong SQL admission")
print("verified")
"""
        require(d.run("rt-c", "python3", "-I", "-c", code, str(active)) == "verified",
                "direct PostgreSQL route or wrong Agent admission")

    def locks(port, count):
        sql = """SELECT count(*) FROM pg_locks WHERE locktype='advisory' AND classid=1208026154
                 AND objid=1 AND objsubid=2 AND granted"""
        require(d.run("db", "psql", "-U", "postgres", "-h", "127.0.0.1", "-p", port, "-XAtqc", sql) == str(count),
                "unexpected Realtime lock count on " + port)

    lab = SimpleNamespace(d=d, pg={**pg, "tmp/pg-ca.crt": ca})
    armed = arm_seats(lab, RT, values, joint=True)
    wait("initial lease", lambda: journal("a", "seed"), limit=40)
    probe("a", "6401")
    check_joint(lab, armed, "pg-a")
    require(d.run("db", "psql", "-U", "postgres", "-h", "127.0.0.1", "-p", "5401", "-XAtqc",
                  "SELECT NOT EXISTS (SELECT FROM pg_roles WHERE (rolsuper OR rolcreaterole OR rolcreatedb "
                  "OR rolbypassrls) AND (pg_has_role('ha_realtime', oid, 'MEMBER') "
                  "OR pg_has_role('lab_client', oid, 'MEMBER')))") == "t", "privileged application identity")
    ingress(6401)
    locks("5401", 1)
    locks("5402", 0)
    print("A delivered an isolated event. Injecting", fault, flush=True)
    signal_db("subscribed")
    if fault == "partition":
        wait("controller armed", lambda: alive() and d.run("db", "test", "-f", "/tmp/armed", optional=True) is not None, limit=10)
        d.isolate("dcs-link-a")
        require(d.state("dcs-link-a") == "running", "DCS link process died")
        signal_db("isolated")
    wait("A shutdown", lambda: journal("a", "closed"), limit=20, interval=.2)
    first = disconnected("a")
    wait("old seat stopped", lambda: d.state("app-a") == "exited", limit=4)
    require(not journal("b", "reuse"), "early B")
    check_joint(lab, armed, "vacant")
    ingress(0)
    if fault in ("lease", "partition"):
        locks("5401", 0)
        signal_db("old-closed")
    wait("B grant", lambda: journal("b", "reuse"), limit=25)
    if fault == "partition":
        d.command("network", "connect", "--alias", "dcs-link-a", d.net, d.containers["dcs-link-a"])
        require(d.state("dcs-link-a") == "running", "DCS link did not recover")
    print("B admitted. Checking subscription and replay.", flush=True)
    probe("b", "6402")
    moved = check_joint(lab, armed, "pg-b")
    ingress(6402)
    locks("5402", 1)
    locks("5403", 0)
    signal_db("resubscribed")
    wait("B grant expiry", lambda: journal("b", "closed"), limit=20)
    wait("B exited", lambda: d.state("app-b") == "exited", limit=5)
    second = disconnected("b")
    require(second["gapReconciled"], "gap not reconciled")
    closed = check_joint(lab, armed, None)
    ingress(0)
    locks("5402", 0)
    signal_db("expired")
    wait("controller assertions", lambda: d.state("db") == "exited", limit=15)
    require(d.command("inspect", "-f", "{{.State.ExitCode}}", d.containers["db"]) == "0", "controller checks failed")
    logs = d.command("logs", d.containers["db"])
    require("Patroni pre_promote approved" in logs and "/primary confirmed with new DCS heartbeat" in logs,
            "missing Patroni promotion or continuing daemon evidence")
    for seat in "ABC":
        require(f"Agent {seat} daemon pid=" in logs and f"Agent {seat} mTLS heartbeat after handoff" in logs,
                "missing Agent daemon heartbeat on " + seat)
    if fault == "partition":
        require("A lost DCS connectivity while B still observed live lease" in logs and "isolation refused" in logs,
                "missing partition or fence evidence")
    require("verified grant expiry" in logs and "verified A -> B" in logs and "--- PASS: TestEtcdVacancyChild" in logs,
            "missing controller proof")
    return dict(agentSQL={"directBackendBlocked": True, "tlsVerified": True, "activePorts": [6401, None, 6402, None]},
                scope="one-engine-synthetic", fault=fault, restoredOldDCSPath=fault == "partition", privilegedMembership=False, subscriptions=[first, second], handoff=moved, afterExpiry=closed,
                controller=[line.strip() for line in logs.splitlines() if "joint_ingress_live_test.go:" in line or "joint_takeover_live_test.go:" in line or "Patroni pre_promote approved" in line])


def main():
    args = argparse.ArgumentParser()
    args.add_argument("--cache", type=Path, required=True)
    args.add_argument("--report", type=Path, required=True)
    args.add_argument("--fault", choices=("lease", "crash", "partition"), required=True)
    opts = args.parse_args()
    if opts.report.exists() or opts.report.is_symlink() or not opts.report.parent.is_dir():
        args.error("provide a new report path")
    os.umask(0o077)
    check_local_engine()
    d = Docker("sbi-ha-" + secrets.token_hex(12), {NODE: replicas["IMAGES"][NODE], RT: replicas["SESSION_IMAGES"][RT]})
    signal.signal(signal.SIGTERM, lambda *_: sys.exit(1))
    try:
        d.verify()
        d.network()
        result = exercise(d, opts.cache, opts.fault)
    except Exception:
        if "db" in d.containers:
            for line in (d.command("logs", d.containers["db"], optional=True) or "").splitlines():
                if ("live_test.go:" in line or "Error" in line or "pre_promote" in line or "Exception" in line or line.startswith("Patroni ")) and "PASSWORD" not in line.upper():
                    print(line[:200], file=sys.stderr)
        raise
    finally:
        signal.signal(signal.SIGTERM, signal.SIG_IGN)
        signal.signal(signal.SIGINT, signal.SIG_IGN)
        try:
            for seat in "abc":
                if "app-" + seat in d.containers:
                    d.discard("app-" + seat)
        finally:
            d.cleanup()
    with opts.report.open("x") as out:
        json.dump(dict(result, cleaned=True), out, indent=2)
        out.write("\n")


if __name__ == "__main__":
    main()
