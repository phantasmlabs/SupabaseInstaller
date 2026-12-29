"""Isolated local Docker exercise of the opt-in PostgreSQL pool."""
import json
from pathlib import Path
import secrets
import subprocess
import sys
import tempfile
import time

ROOT = Path(__file__).resolve().parents[2]
sys.path.insert(0, str(ROOT / "scripts/k3s"))
PG = "/var/lib/postgresql/data/pgdata"


def docker(*args, body=None):
    return subprocess.run(["docker", *args], input=body, text=True, check=True,
                          stdout=subprocess.PIPE, timeout=180).stdout.strip()


def setup(root, pool):
    nodes = [pool + "-" + suffix for suffix in "abc"]
    proxy = pool + "-proxy"
    params = ["--network", pool, "--label", "sbi.database=" + pool, "--restart=no"]
    password = secrets.token_hex(24)
    for n in nodes:
        docker("run", "-d", *params, "--name", n, "--hostname", n, "-e", "PGDATA=" + PG,
               "--entrypoint", "sleep", "postgres:16", "infinity")
        docker("exec", "-i", "-u", "postgres", n, "sh", "-ec",
               'umask 077; cat > /var/lib/postgresql/.pgpass', body="*:5432:*:replicator:" + password + "\n")
    a = nodes[0]
    docker("exec", "-i", "-u", "postgres", a, "sh", "-ec", '''
    initdb --auth-local=trust --auth-host=scram-sha-256 -D "$PGDATA" >/dev/null
    echo "host replication replicator all scram-sha-256" >> "$PGDATA/pg_hba.conf"
    echo "host postgres lab all scram-sha-256" >> "$PGDATA/pg_hba.conf"
    echo "listen_addresses='*'" >> "$PGDATA/postgresql.conf"
    echo "wal_keep_size='128MB'" >> "$PGDATA/postgresql.conf"
    pg_ctl -D "$PGDATA" -l /tmp/pg.log -w start
    psql -X -v ON_ERROR_STOP=1 -d postgres
    ''', body=f"""CREATE ROLE replicator LOGIN REPLICATION PASSWORD '{password}';
    CREATE ROLE lab LOGIN PASSWORD '{password}';
    CREATE TABLE orders(id int PRIMARY KEY, amount int);
    ALTER TABLE orders OWNER TO lab;
    INSERT INTO orders VALUES (1,100);
    """)
    directory = root / "proxy"
    directory.mkdir(mode=0o755)
    cfg = dict(pool=pool, nodes=nodes, proxy=proxy, directory=str(directory),
               readConnections=2, maxLagBytes=1024, failureWindows=2)
    (root / "policy.json").write_text(json.dumps(cfg))
    (root / "password").write_text(password)
    return cfg


def clean(pool):
    for suffix in ("-proxy", "-a", "-b", "-c"):
        name = pool + suffix
        if docker("ps", "-aq", "--filter", "label=sbi.database=" + pool, "--filter", "name=^/" + name + "$"):
            docker("rm", "-fv", name)
    docker("network", "rm", pool)


def proxy_start(cfg):
    subprocess.run([str(ROOT / "scripts/install-supabase-node.sh"), "k3s", "database", "init-proxy",
                    "--policy", str(Path(cfg["directory"]).parent / "policy.json")], check=True)
    docker("run", "-d", "--name", cfg["proxy"], "--label", "sbi.database=" + cfg["pool"],
           "--network", cfg["pool"], "-v", cfg["directory"] + ":/usr/local/etc/haproxy:ro", "haproxy:3.0")
    time.sleep(1)


def exercise(root):
    cfg = json.loads((root / "policy.json").read_text())
    a, b, c = cfg["nodes"]
    password = (root / "password").read_text()
    cli = [str(ROOT / "scripts/install-supabase-node.sh"), "k3s", "database"]
    state = ["--state", str(root / "state")]

    def tick():
        raw = subprocess.check_output(cli + ["tick", "--policy", str(root / "policy.json")] + state, text=True)
        print(raw.strip(), flush=True)
        return json.loads(raw)

    def local(n, query):
        return docker("exec", "-u", "postgres", n, "psql", "-XAtq", "-v", "ON_ERROR_STOP=1",
                      "-d", "postgres", "-c", query)

    def client(port, query):
        return docker("exec", "-i", "-u", "postgres", b, "sh", "-ec",
                      'read -r PGPASSWORD; export PGPASSWORD PGCONNECT_TIMEOUT=5; exec psql -XAtq -v ON_ERROR_STOP=1 '
                      '-h "$1" -p "$2" -U lab -d postgres', "client", cfg["proxy"], str(port),
                      body=password + "\n" + query + ";\n")

    def wait_for(fn, timeout=30):
        until = time.monotonic() + timeout
        while time.monotonic() < until:
            if fn():
                return
            time.sleep(.5)
        raise RuntimeError("condition not met")

    def check(ok, reason):
        if not ok:
            raise RuntimeError(reason)

    check(tick()["readers"] == [b], "initial reader")
    check(client(5433, "SELECT pg_is_in_recovery()") == "t", "standby read")
    from concurrent.futures import ThreadPoolExecutor
    with ThreadPoolExecutor(2) as workers:
        jobs = [workers.submit(client, 5433, "SELECT pg_sleep(6) FROM orders WHERE id=1") for _ in range(2)]
        wait_for(lambda: local(b, "SELECT count(*) FROM pg_stat_activity WHERE usename='lab'") == "2")
        check(tick()["action"] == "expanded", "read pressure did not expand")
        wait_for(lambda: set(tick()["readers"]) == {b, c})
        for job in jobs:
            job.result()
    # Introduce real byte lag without a manual replay pause.
    local(c, "ALTER SYSTEM SET recovery_min_apply_delay='10s'")
    local(c, "SELECT pg_reload_conf()")
    wait_for(lambda: local(c, "SHOW recovery_min_apply_delay") == "10s")
    client(5432, "INSERT INTO orders SELECT id, 100 FROM generate_series(2,10001) id")
    client(5432, "UPDATE orders SET amount=100")
    route = tick()
    check(route["excluded"].get(c) == "WAL outside bound", "byte lag isolation")
    local(c, "ALTER SYSTEM RESET recovery_min_apply_delay")
    local(c, "SELECT pg_reload_conf()")
    wait_for(lambda: c in tick()["readers"])
    local(c, "SELECT pg_wal_replay_pause()")
    client(5432, "UPDATE orders SET amount=100")
    route = tick()
    check(route["readers"] == [b] and route["lag_bytes"][c] > cfg["maxLagBytes"], "lag isolation")
    check(client(5433, "SELECT count(*) FROM orders") == "10001", "isolated reader")
    local(c, "SELECT pg_wal_replay_resume()")
    wait_for(lambda: c in tick()["readers"])
    check(local(c, "SELECT count(*) FROM orders") == "10001", "catch up")
    client(5432, "INSERT INTO orders VALUES (10002, 100)")
    docker("kill", a)
    check(tick()["action"] == "suspect", "premature promotion")
    started = time.monotonic()
    route = tick()
    check(route["primary"] == b, "failover")
    check(client(5432, "SELECT count(*) FROM orders") == "10002", "lost acknowledged order")
    client(5432, "INSERT INTO orders VALUES (10003, 100)")
    print("post-failure write confirmed after second tick start", round(time.monotonic()-started, 2), flush=True)
    wait_for(lambda: set(tick()["readers"]) == {a, c})
    for node in (a,b,c):
        wait_for(lambda: local(node, "SELECT count(*),sum(amount),min(id),max(id) FROM orders")
                 == "10003|1000300|1|10003")
        check(local(node, "SELECT pg_is_in_recovery()") == ("f" if node == b else "t"), "wrong role")
    record = json.loads(subprocess.check_output(cli + ["status"] + state))
    check(record["phase"] == "steady" and record["sample"]["primary"] == b, "not protected")
    print("PASS 10003 orders, total 1000300, sole writer B, old primary A reads", flush=True)
    repeat(root)


def repeat(root):
    cfg = json.loads((root / "policy.json").read_text())
    a, b, c = cfg["nodes"]
    cli = [str(ROOT / "scripts/install-supabase-node.sh"), "k3s", "database"]
    state = ["--state", str(root / "state")]
    def sql(n, query, db="postgres"):
        return docker("exec", "-u", "postgres", n, "psql", "-XAtq", "-v", "ON_ERROR_STOP=1",
                      "-d", db, "-c", query)

    # A logical restore into a separate database must survive the second promotion.
    docker("exec", "-u", "postgres", b, "sh", "-ec",
           "pg_dump -Fc -d postgres -t orders -f /tmp/orders.dump; createdb restorecheck; "
           "pg_restore -e -d restorecheck /tmp/orders.dump")
    if sql(b, "SELECT count(*) FROM orders", "restorecheck") != "10003":
        raise RuntimeError("logical restore failed")
    print("PASS logical restore", flush=True)
    with subprocess.Popen(cli + ["run", "--interval", "2", "--policy", str(root / "policy.json")] + state,
                          stdout=subprocess.PIPE, text=True) as proc:
        try:
            import select
            def event():
                if not select.select([proc.stdout], [], [], 90)[0]:
                    raise RuntimeError("no controller response")
                raw = proc.stdout.readline()
                print(raw.strip(), flush=True)
                return json.loads(raw)
            if event().get("primary") != b:
                raise RuntimeError("unexpected primary")
            sql(b, "INSERT INTO orders VALUES (10004,100)")
            start = time.monotonic()
            docker("kill", b)
            for _ in range(6):
                route = event()
                if route.get("primary") == c and set(route["readers"]) == {a,b}:
                    break
            else:
                raise RuntimeError("second takeover failed")
            password = (root / "password").read_text()
            docker("exec", "-i", "-u", "postgres", a, "sh", "-ec",
                   'read -r PGPASSWORD; export PGPASSWORD PGCONNECT_TIMEOUT=5; exec psql -XAtq -v ON_ERROR_STOP=1 '
                   '-h "$1" -p 5432 -U lab -d postgres', "writer", cfg["proxy"],
                   body=password + "\nINSERT INTO orders VALUES (10005,100);\n")
            print("second kill through confirmed proxy write seconds", round(time.monotonic()-start, 2), flush=True)
            for n in (a,b,c):
                if sql(n, "SELECT pg_is_in_recovery()") != ("f" if n == c else "t"):
                    raise RuntimeError("wrong role after second failover")
                if sql(n, "SELECT count(*) FROM orders", "restorecheck") != "10003":
                    raise RuntimeError("restore data lost")
                if sql(n, "SELECT count(*),sum(amount) FROM orders") != "10005|1000500":
                    raise RuntimeError("orders diverged")
            print("PASS second promotion to C, nodes agree on 10005 orders, restored 10003", flush=True)
        finally:
            proc.terminate()
            proc.wait(timeout=10)


if __name__ == "__main__":
    with tempfile.TemporaryDirectory(prefix="sbi-p5-") as temp:
        pool = "sbi-p5-" + secrets.token_hex(5)
        docker("network", "create", "--internal", pool)
        try:
            proxy_start(setup(Path(temp), pool))
            exercise(Path(temp))
        finally:
            clean(pool)
