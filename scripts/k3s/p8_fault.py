"""Disposable Docker acceptance of the P5 pool using the real continuous controller."""
import argparse
import datetime
import json
from pathlib import Path
import secrets
import select
import subprocess
import sys
import tempfile
import time

ROOT = Path(__file__).resolve().parents[2]
sys.path.insert(0, str(ROOT / "scripts/ha-lab"))
import k3s_db_pool as lab
from k3s_db_pool import docker


def require(condition, message):
    if not condition:
        raise RuntimeError(message)


def exercise(root, cfg):
    pool = cfg["pool"]
    a, b, c = cfg["nodes"]
    password = (root / "password").read_text()

    def node(n, query):
        return docker("exec", "-u", "postgres", n, "psql", "-XAtq", "-v", "ON_ERROR_STOP=1",
                      "-d", "postgres", "-c", query)

    def client(query, port=5432):
        return docker("exec", "-i", "-u", "postgres", b, "sh", "-ec",
                      'read -r PGPASSWORD; export PGPASSWORD PGCONNECT_TIMEOUT=3 PGOPTIONS="-c statement_timeout=5000"; '
                      'exec psql -XAtq -v ON_ERROR_STOP=1 -h "$1" -p "$2" -U lab -d postgres',
                      "client", cfg["proxy"], str(port), body=password + "\n" + query + ";\n")

    # Accelerate only the isolated fixture's detection of broken TCP streams.
    for key in ("wal_sender_timeout", "wal_receiver_timeout"):
        node(a, f"ALTER SYSTEM SET {key}='5s'")
    node(a, "SELECT pg_reload_conf()")
    cfg["minStandbys"] = 2
    policy = root / "policy.json"
    policy.write_text(json.dumps(cfg))
    cli = [str(ROOT / "scripts/install-supabase-node.sh"), "k3s", "database"]
    state = ["--state", str(root / "state")]

    def status():
        return json.loads(subprocess.check_output(cli + ["status"] + state))

    def until(condition, seconds=120):
        limit = time.monotonic() + seconds
        while time.monotonic() < limit:
            if condition():
                return
            time.sleep(.25)
        raise RuntimeError("database verification timed out")

    def ledger(n):
        # Unique, dense IDs and deterministic per-order amounts detect holes and substitutions.
        return (f"SELECT count(*)={n} AND min(id)=1 AND max(id)={n} AND "
                "bool_and(amount IS NOT DISTINCT FROM id*100) FROM orders")

    def record(n):
        require(client(f"INSERT INTO orders VALUES ({n},{n*100}) RETURNING id") == str(n),
                "order not acknowledged")

    events = []
    results = {}
    with subprocess.Popen(cli + ["run", "--interval", "2", "--policy", str(policy)] + state,
                          stdout=subprocess.PIPE, text=True) as proc:
        try:
            def expect(condition):
                deadline = time.monotonic() + 120
                while time.monotonic() < deadline:
                    if not select.select([proc.stdout], [], [], 60)[0]:
                        raise RuntimeError("controller did not emit a decision")
                    row = json.loads(proc.stdout.readline())
                    print(row, file=sys.stderr, flush=True)
                    events.append(row["action"])
                    if condition(row):
                        return row
                raise RuntimeError("controller did not converge")

            def healthy(writer, followers):
                expect(lambda row: row.get("primary") == writer and
                       set(row.get("readers", [])) == set(followers))

            healthy(a, [b, c])
            require(client("SHOW synchronous_commit") == "on", "sync commit disabled")
            require(client("INSERT INTO orders SELECT i,i*100 FROM generate_series(2,10000) i; "
                           + ledger(10000)) == "t", "initial fixture failed")
            until(lambda: all(node(n, ledger(10000)) == "t" for n in (b, c)))

            start = time.monotonic()
            docker("network", "disconnect", pool, c)
            expect(lambda row: row.get("primary") == a and row["readers"] == [b] and c in row["excluded"])
            require(client(ledger(10000), 5433) == "t", "reader unavailable")
            record(10001)
            results["async_partition"] = {"excluded_and_write_confirmed_s": round(time.monotonic()-start, 3)}
            docker("network", "connect", pool, c)
            healthy(a, [b, c])
            require(node(c, ledger(10001)) == "t", "lagging standby returned without catch-up")
            results["async_partition"]["rejoined_from_injection_s"] = round(time.monotonic()-start, 3)

            start = time.monotonic()
            docker("network", "disconnect", pool, a)
            for _ in range(cfg["failureWindows"]):
                expect(lambda row: row["action"] == "blocked")
            require(status()["primary"] == a and status()["phase"] == "steady", "false election")
            require([node(n, "SELECT pg_is_in_recovery()") for n in (a,b,c)] == ["f","t","t"],
                    "multiple writers during partition")
            try:
                client("SELECT 1")
            except subprocess.CalledProcessError:
                pass
            else:
                raise RuntimeError("proxy unexpectedly accepted a connection")
            restore = time.monotonic()
            docker("network", "connect", pool, a)
            healthy(a, [b, c])
            require(client(ledger(10001)) == "t", "lost acknowledged writes during partition")
            record(10002)
            now = time.monotonic()
            results["primary_partition"] = dict(no_false_promotion=True, acknowledged_rows=10001,
                lost_acknowledged_rows=0, outage_upper_s=round(now-start, 3), reconnect_to_write_s=round(now-restore, 3))

            start = time.monotonic()
            docker("kill", a)
            expect(lambda row: row["action"] == "suspect")
            healthy(b, [a, c])
            require(client(ledger(10002)) == "t", "lost acknowledged writes in failover")
            record(10003)
            results["primary_kill"] = dict(acknowledged_rows=10002, lost_acknowledged_rows=0,
                kill_to_verified_write_s=round(time.monotonic()-start, 3))
            for n in (a, b, c):
                until(lambda: node(n, ledger(10003)) == "t")
                require(node(n,"SELECT pg_is_in_recovery()") == ("f" if n == b else "t"), "wrong role")
            rec = status()
            require(rec["phase"] == "steady" and rec["sample"]["primary"] == b and
                    rec["sample"]["candidate"] == c and rec["replicas"] == [c, a], "missing protection")
            results["final"] = dict(primary="b", synchronous="c", former_primary_read_only="a",
                                    verified_orders_per_node=10003, controller_decisions=events)
        finally:
            proc.terminate()
            proc.wait(timeout=10)
    return results


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--report", type=Path)
    args = parser.parse_args()
    data = dict(scope="single-host-docker", interval_seconds=2, failure_windows=2, wal_timeout_seconds=5,
                started_utc=datetime.datetime.now(datetime.timezone.utc).isoformat(),
                images={img: docker("image", "inspect", "--format", "{{.Id}}", img)
                        for img in ("postgres:16", "haproxy:3.0")})
    with tempfile.TemporaryDirectory(prefix="p8fault-") as temp:
        root = Path(temp)
        pool = "p8fault-" + secrets.token_hex(5)
        docker("network", "create", "--internal", pool)
        volumes = []
        try:
            cfg = lab.setup(root, pool)
            lab.proxy_start(cfg)
            for row in json.loads(docker("inspect", *cfg["nodes"], cfg["proxy"])):
                volumes.extend(m["Name"] for m in row["Mounts"] if m["Type"] == "volume")
            data.update(exercise(root, cfg))
        finally:
            lab.clean(pool)
        require(not docker("ps", "-aq", "--filter", "label=sbi.database="+pool), "containers remain")
        require(pool not in docker("network", "ls", "--format", "{{.Name}}").splitlines(), "network remains")
        require(not set(volumes).intersection(docker("volume", "ls", "-q").splitlines()), "volumes remain")
        data["cleanup_details"] = dict(network_removed=True, containers_removed=True, removed_volumes=len(volumes))
    data.update(status="passed", cleanup=True, rpo_ms=0, rto_ms=round(data["primary_kill"]["kill_to_verified_write_s"] * 1000))
    output = json.dumps(data, indent=2, sort_keys=True) + "\n"
    if args.report:
        args.report.write_text(output)
    print(output, end="")


if __name__ == "__main__":
    main()
