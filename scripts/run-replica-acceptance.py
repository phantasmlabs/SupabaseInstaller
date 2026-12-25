#!/usr/bin/env python3
"""Disposable multi-replica Supabase workload. No project, credentials or live endpoints as input."""
import argparse
import base64
import hashlib
import hmac
from ipaddress import IPv4Address
import json
import os
from pathlib import Path
import secrets
import signal
import subprocess
import sys
import time

HERE = Path(__file__).resolve().parent
sys.path.insert(0, str(HERE / "ha-lab"))
from fixture import AUTH, AUTH_ID, DB, ENVOY, REST, Docker, Failure, seed_files, official_assets

STORAGE = "supabase/storage-api:v1.98.7"
EDGE = "supabase/edge-runtime:v1.79.2"
POOL = "supabase/supavisor:2.10.2"
REALTIME = "supabase/realtime:v2.177.1"
SESSION_IMAGES = {
    POOL: "sha256:f3b520dbbb6cac7963d82a59c853346e69d0fe1d1900128cfe104a1a0b0832cf",
    REALTIME: "sha256:d7592d8b5dc9dff915ffe4494b32b55cd3e3453f8a60a36ca24e0a97d46b600d",
}
IMAGES = {
    AUTH: AUTH_ID,
    STORAGE: "sha256:4d72e2a446855a8c5e9c91b5772b39a28e9f492ef032bb30f2bb9e9749efca6f",
    EDGE: "sha256:24e7dcf98a5da18ee8bbb2f7ed9de8852bdc482a276d07a4a28312fc12b91deb",
}
ARTIFACTS = HERE.parent / "tests" / "replicas"
SERVICES = {"rest": (3000, "abc", "/"), "auth": (9999, "ab", "/health"),
            "storage": (5000, "ab", "/status"), "edge": (9000, "ab", "/health")}


def token(key, role):
    def enc(data):
        return base64.urlsafe_b64encode(data).decode().rstrip("=")
    now = int(time.time())
    payload = {"role": role, "iss": "supabase", "iat": now, "exp": now + 3600}
    data = enc(b'{"alg":"HS256","typ":"JWT"}') + "." + enc(json.dumps(payload).encode())
    return data + "." + enc(hmac.digest(key.encode(), data.encode(), "sha256"))


def gateway(release, rolling=False):
    """Actively eject unready members. No proxy retries of POST requests."""
    def socket(host, port):
        return {"socket_address": {"address": host, "port_value": port}}

    clusters, routes = [], []
    for name, (port, members, health) in SERVICES.items():
        endpoints = [{"endpoint": {"address": socket(name + "-" + m, port)}} for m in members]
        probe = {"path": health}
        if name == "rest" and rolling:
            probe["path"] = "/rpc/ready"
        if name == "edge":
            probe["path"] += "/" + release
        clusters.append({
            "name": name, "type": "STRICT_DNS", "dns_lookup_family": "V4_ONLY", "dns_refresh_rate": "1s",
            "connect_timeout": "0.5s", "lb_policy": "ROUND_ROBIN",
            "common_lb_config": {"healthy_panic_threshold": {"value": 0}},
            "health_checks": [{"timeout": "0.35s", "interval": "0.5s", "no_traffic_interval": "0.5s",
                               "unhealthy_interval": "0.5s", "unhealthy_threshold": 1,
                               "healthy_threshold": 1, "http_health_check": probe}],
            "load_assignment": {"cluster_name": name, "endpoints": [{"lb_endpoints": endpoints}]},
        })
        routes.append({"match": {"prefix": "/" + name + "/"},
                       "route": {"cluster": name, "prefix_rewrite": "/", "timeout": "3s"}})
    hcm = {"@type": "type.googleapis.com/envoy.extensions.filters.network.http_connection_manager.v3.HttpConnectionManager",
           "stat_prefix": "replicas", "codec_type": "AUTO",
           "route_config": {"name": "lab", "virtual_hosts": [{"name": "lab", "domains": ["*"], "routes": routes,
               "response_headers_to_add": [{"header": {"key": "x-lab-upstream", "value": "%UPSTREAM_HOST%"}}]}]},
           "http_filters": [{"name": "envoy.filters.http.router",
                             "typed_config": {"@type": "type.googleapis.com/envoy.extensions.filters.http.router.v3.Router"}}]}
    listener = {"name": "ingress", "address": socket("0.0.0.0", 8080),
                "filter_chains": [{"filters": [{"name": "envoy.filters.network.http_connection_manager",
                                               "typed_config": hcm}]}]}
    return json.dumps({"static_resources": {"listeners": [listener], "clusters": clusters}}).encode()


def sql(d, query):
    return d.run("db", "psql", "-XAtqw", "-U", "supabase_admin", "-d", "postgres",
                 "-v", "ON_ERROR_STOP=1", payload=query.encode())


def wait_db(d):
    for _ in range(90):
        if d.run("db", "pg_isready", "-h", "localhost", "-U", "postgres", optional=True) is not None:
            return
        if d.state("db") != "running":
            break
        time.sleep(.5)
    raise Failure("database bootstrap failed")


def client(d, stage, *args):
    raw = d.run("client", "node", "/tmp/client.cjs", stage, *args, timeout=75)
    try:
        result = json.loads(raw)
    except ValueError:
        raise Failure("invalid probe response during " + stage) from None
    if "failed" in result:
        raise Failure("probe " + stage + " failed at " + str(result["failed"])[:90])
    return result


def edge(d, role, code):
    d.create(role, ["start", "--main-service", "/tmp/lab-fn"], {"tmp/lab-fn/index.ts": code},
             env={"MEMBER": role, "RELEASE": hashlib.sha256(code).hexdigest()}, image=EDGE, entry="edge-runtime", memory=256)


def peer_ip(d, member):
    value = d.command("inspect", "--format", "{{range .NetworkSettings.Networks}}{{.IPAddress}}{{end}}",
                      d.containers[member])
    return str(IPv4Address(value))


def setup(d, sessions=False, rolling=False):
    password, jwt = secrets.token_hex(22), secrets.token_hex(40)
    d.network()
    db_args = ["postgres", "-c", "config_file=/etc/postgresql/postgresql.conf", "-c", "listen_addresses=*",
               "-c", "max_connections=140", "-c", "log_min_messages=fatal"]
    d.create("db", db_args, seed_files(), entry="docker-entrypoint.sh", image=DB, memory=768,
             env={"POSTGRES_PASSWORD": password, "POSTGRES_DB": "postgres", "POSTGRES_HOST": "/var/run/postgresql",
                  "PGPORT": "5432", "JWT_SECRET": jwt, "JWT_EXP": "3600"})
    wait_db(d)
    sql(d, "".join("ALTER ROLE " + role + " PASSWORD '" + password + "';\n" for role in
                   ("authenticator", "pgbouncer", "supabase_auth_admin", "supabase_storage_admin")) +
        (ARTIFACTS / "setup.sql").read_text())
    files = {"tmp/client.cjs": (ARTIFACTS / "client.cjs").read_bytes()}
    env = {"TEST_PASSWORD": secrets.token_hex(16), "SVC": token(jwt, "service_role")}
    if sessions:
        files["tmp/session.cjs"] = (ARTIFACTS / "session.cjs").read_bytes()
        env.update({"PGPASSWORD": password, "ANON": token(jwt, "anon")})
    d.create("client", ["-e", "setInterval(()=>{},60000)"], files, env=env, image=STORAGE, entry="node", memory=256)

    def uri(user):
        return "postgres://" + user + ":" + password + "@db:5432/postgres?sslmode=disable"

    for member in "ab":
        d.create("auth-" + member, [], image=AUTH, entry="auth", memory=160, env={
            "GOTRUE_API_HOST": "0.0.0.0", "GOTRUE_API_PORT": "9999", "GOTRUE_DB_DRIVER": "postgres",
            "GOTRUE_DB_DATABASE_URL": uri("supabase_auth_admin"), "GOTRUE_JWT_SECRET": jwt,
            "GOTRUE_JWT_DEFAULT_GROUP_NAME": "authenticated", "GOTRUE_JWT_AUD": "authenticated",
            "GOTRUE_JWT_ADMIN_ROLES": "service_role", "GOTRUE_JWT_EXP": "3600", "GOTRUE_MAILER_AUTOCONFIRM": "true",
            "GOTRUE_EXTERNAL_EMAIL_ENABLED": "true", "GOTRUE_SITE_URL": "http://gate-a:8080",
            "API_EXTERNAL_URL": "http://gate-a:8080/auth"})
        # Complete schema migrations on A before booting B.
        client(d, "ready", "auth-" + member + ":9999/health")
    if rolling:
        sql(d, (ARTIFACTS / "drain.sql").read_text())
    for member in ("a" if sessions else "abc"):
        d.create("rest-" + member, [], image=REST, entry="postgrest", memory=160, env={
            "PGRST_DB_URI": uri("authenticator"), "PGRST_DB_ANON_ROLE": "anon", "PGRST_JWT_SECRET": jwt,
            "PGRST_DB_SCHEMAS": "public", "PGRST_DB_POOL": "5", "GHCRTS": "-N1"})
        if rolling:
            addr = peer_ip(d, "rest-" + member)
            sql(d, f"INSERT INTO public.lab_ready VALUES ('{addr}')")
            client(d, "ready", "rest-" + member + ":3000/rpc/ready")
    if sessions:
        client(d, "ready", "rest-a:3000/")
        return password, jwt
    shared = d.volume("objects")
    code = (ARTIFACTS / "function.ts").read_bytes()
    release = hashlib.sha256(code).hexdigest()
    for member in "ab":
        d.create("storage-" + member, ["node", "dist/start/server.js"], image=STORAGE, entry="docker-entrypoint.sh",
                 mounts=[(shared, "/var/lib/storage", False)], memory=320, env={
                     "AUTH_JWT_SECRET": jwt, "ANON_KEY": token(jwt, "anon"), "SERVICE_KEY": token(jwt, "service_role"),
                     "POSTGREST_URL": "http://rest-" + member + ":3000", "DATABASE_URL": uri("supabase_storage_admin"),
                     "STORAGE_PUBLIC_URL": "http://gate-a:8080/storage", "FILE_SIZE_LIMIT": "5242880",
                     "STORAGE_BACKEND": "file", "GLOBAL_S3_BUCKET": "stub", "FILE_STORAGE_BACKEND_PATH": "/var/lib/storage",
                     "TENANT_ID": "fixture", "REGION": "local", "ENABLE_IMAGE_TRANSFORMATION": "false"})
        client(d, "ready", "storage-" + member + ":5000/status")
        edge(d, "edge-" + member, code)
        client(d, "ready", "edge-" + member + ":9000/health/" + release)
    for member in "ab":
        d.create("gate-" + member, ["-c", "/tmp/gateway.json", "--concurrency", "1", "--log-level", "error"],
                 {"tmp/gateway.json": gateway(release, rolling)}, image=ENVOY, entry="envoy", memory=160)
        client(d, "ready", "gate-" + member + ":8080/rest/")
    print("Replicas ready", file=sys.stderr)
    return release


def workload(d, name, first, members, remove=(), gates="ab", peak=False, rollout=None):
    total, concurrency, pace = (3000, 64, 0) if peak else (400, 8, 40)
    if rollout:
        total, concurrency, pace = 8000, 64, 60
    prefix = "/tmp/" + name
    d.command("exec", "-d", d.containers["client"], "node", "/tmp/client.cjs", "load", name,
              str(first), str(total), gates, str(concurrency), str(pace))
    poll = ('for i in $(seq 1 350); do for item in "$@"; do '
            'if test -f "$item"; then cat "$item"; exit 0; fi; done; sleep .1; done; exit 1')
    if remove or rollout:
        # Surface local journal and non-retryable failures even before the
        # first 16 receipts. Do not inject a fault after an early failure.
        marker = d.run("client", "sh", "-ec", poll, "wait", prefix + ".started", prefix + ".json", timeout=40)
        if marker != "1":
            raise Failure("load stopped before fault during " + name + " " + str(json.loads(marker).get("failed"))[:90])
        if rollout:
            rollout()
        else:
            d.act("kill", *remove)
        if d.run("client", "test", "!", "-e", prefix + ".json", optional=True) is None:
            raise Failure("fault did not overlap the workload")
    result = d.run("client", "sh", "-ec", poll, "wait", prefix + ".json", timeout=40, optional=True)
    if not result:
        ack = d.run("client", "cat", prefix + ".ack", optional=True) or ""
        raise Failure("load window expired " + name + " with " + str(len(ack.splitlines())) + " confirmations")
    report = json.loads(result)
    if report.get("failed"):
        raise Failure("load failed during " + name + " " + str(report["failed"])[:90])
    if report.get("confirmed") != total or report.get("distinctUpstreams", 0) < members:
        raise Failure("insufficient successful traffic during " + name + " " + str(report)[:350])
    ack = d.run("client", "cat", prefix + ".ack")
    ids = sorted(int(line.split()[0]) for line in ack.splitlines())
    db = sql(d, "SELECT id FROM public.receipts WHERE amount=id*3 AND id >= %d ORDER BY id;" % first)
    if ids != list(range(first, first + total)) or ids != list(map(int, db.splitlines())):
        raise Failure("receipt reconciliation failed during " + name)
    report.update({"missing": 0, "duplicates": 0, "removed": list(remove)})
    print(name, "confirmed", len(ids), "POST/GET attempts", report["postAttempts"], report["getAttempts"],
          "transient failures", report["failures"], "elapsed", report["elapsedMs"], file=sys.stderr)
    return report


def check_edge(d, release, expected):
    # A replacement must not serve until its release-specific health check passes.
    for _ in range(25):
        if client(d, "edge", "b", release)["serving"] == expected:
            return expected
        time.sleep(.2)
    raise Failure("unexpected Edge members")


def exercise(d, peak=False):
    release = setup(d)
    sql(d, """CREATE POLICY fixture_owner ON storage.objects FOR ALL TO authenticated
          USING (bucket_id='private-fixture' AND owner_id=auth.uid()::text)
          WITH CHECK (bucket_id='private-fixture' AND owner_id=auth.uid()::text);""")
    report = {"release": release, "identity": client(d, "identity"), "storage": [client(d, "store", "create")]}
    both = ["edge-a", "edge-b"]
    report["edge"] = {"initial": check_edge(d, release, both)}
    loads = []

    def run(name, members, remove=(), gates="ab"):
        first = 2 + sum(item["confirmed"] for item in loads)
        loads.append(workload(d, name, first, members, remove, gates, peak))

    run("steady", 3)
    run("lose-one", 2, ["rest-c"])
    d.act("start", "rest-c")
    client(d, "ready", "rest-c:3000/")
    removed = ["gate-a", "rest-a", "auth-a", "storage-a", "edge-a"]
    run("lose-group", 2, removed)
    report["identity"].update(client(d, "verify", "b"))
    report["storage"].append(client(d, "store", "loss"))
    report["edge"]["loss"] = check_edge(d, release, ["edge-b"])
    run("degraded", 2, gates="b")
    d.act("start", *removed[:-1])
    for path in ("auth-a:9999/health", "storage-a:5000/status", "rest-a:3000/", "gate-a:8080/rest/"):
        client(d, "ready", path)
    client(d, "verify", "a")
    report["storage"].append(client(d, "store", "delete"))
    d.discard("edge-a")
    code = (ARTIFACTS / "function.ts").read_bytes()
    edge(d, "edge-a", code + b"\n// stale build\n")
    client(d, "ready", "edge-a:9000/invoke")
    time.sleep(2)
    report["edge"]["staleBuild"] = check_edge(d, release, ["edge-b"])
    d.discard("edge-a")
    edge(d, "edge-a", code)
    client(d, "ready", "edge-a:9000/health/" + release)
    report["edge"]["rollback"] = check_edge(d, release, both)
    run("rejoined", 3)
    count = 15001 if peak else 2001
    if sql(d, "SELECT count(*),count(distinct id),count(distinct owner_id) FROM public.receipts") != f"{count}|{count}|1":
        raise Failure("unexpected receipt after recovery")
    if sql(d, "SELECT count(*) FROM storage.objects") != "0":
        raise Failure("object metadata remained after deletion")
    report["loads"] = loads
    return report


def exercise_rollout(d):
    setup(d, rolling=True)
    report = {"identity": client(d, "identity"), "rollout": [], "loads": []}
    names = ["rest-a", "rest-b", "rest-c"]

    def route_set(members):
        # Verify actual upstreams on both ingress instances, not only DNS.
        addresses = [peer_ip(d, member) + ":3000" for member in members]
        client(d, "route-set", *addresses)

    def drain(member):
        peers = [m for m in names if m != member]
        address = peer_ip(d, member)
        sql(d, f"DELETE FROM public.lab_ready WHERE peer = '{address}'")
        route_set(peers)
        # Do not stop a replica with active database work.
        for _ in range(20):
            if sql(d, f"SELECT count(*) FROM pg_stat_activity WHERE client_addr='{address}' AND state<>'idle'") == "0":
                break
            time.sleep(.05)
        else:
            raise Failure("drain deadline expired")
        d.act("stop", member)
        if d.state(member) != "exited":
            raise Failure("member still active during rollout")
        d.act("start", member)
        client(d, "ready", member + ":3000/")
        # An unapproved peer stays out even though it accepts normal HTTP.
        route_set(peers)
        address = peer_ip(d, member)
        sql(d, f"INSERT INTO public.lab_ready VALUES ('{address}')")
        route_set(names)
        report["rollout"].append({"restarted": member, "servingDuringDrain": peers, "rejoined": True})

    route_set(names)
    for index, member in enumerate(names):
        result = workload(d, "roll-" + member, 2 + 8000*index, 3, rollout=lambda: drain(member))
        report["loads"].append(result)
    if sql(d, "SELECT count(*),count(distinct owner_id) FROM public.receipts") != "24001|1":
        raise Failure("unexpected receipt after rollout")
    return report


def exercise_sessions(d, failover_cache=None, existing_tenant=False, auto_realtime=False, move=False):
    if failover_cache:
        import session_failover
        cluster = session_failover.start_cluster(d, failover_cache, ARTIFACTS, STORAGE, token)
        password, jwt, db = cluster.password, cluster.jwt, "writer"
    else:
        password, jwt = setup(d, sessions=True)
        db = "db"
        client(d, "users")
    publication = """DO $$ BEGIN
         IF NOT EXISTS (SELECT FROM pg_publication WHERE pubname='supabase_realtime') THEN
           CREATE PUBLICATION supabase_realtime;
         END IF; END $$;
         ALTER PUBLICATION supabase_realtime ADD TABLE public.receipts;
         GRANT SELECT,INSERT ON public.receipts TO postgres;"""
    if failover_cache:
        if move:
            secrets_env = {
                "DB_PASSWORD": secrets.token_hex(24), "ANON_KEY": token(jwt, "anon"),
                "API_JWT_SECRET": jwt, "DB_ENC_KEY": secrets.token_hex(8),
                "SECRET_KEY_BASE": secrets.token_hex(40)}
            import runpy
            renderer = runpy.run_path(str(HERE / "render-ha-realtime-prepare.py"))
            dump = subprocess.check_output(["docker", "run", "--rm", "--pull=never", "--network", "none",
                                            "--read-only", "--entrypoint", "/bin/cat", d.images[REALTIME],
                                            renderer["SOURCE"]], timeout=20)
            prepare = renderer["render"](dump)
            cluster.sql("pg-a", prepare.replace(r"\password ha_realtime",
                        "ALTER ROLE ha_realtime PASSWORD '" + secrets_env["DB_PASSWORD"] + "';"))
            publication += "GRANT SELECT ON public.receipts TO ha_realtime;"
        cluster.sql("pg-a", publication)
    else:
        sql(d, publication)
    common = {"PORT": "4000", "API_JWT_SECRET": jwt, "METRICS_JWT_SECRET": jwt,
              "ERL_AFLAGS": "-proto_dist inet_tcp +S 2:2 +SDcpu 1 +SDio 1", "REGION": "local"}
    pool_env = dict(common, POSTGRES_HOST=db, POSTGRES_PORT="5432", POSTGRES_DB="postgres",
                    POSTGRES_PASSWORD=password, CLUSTER_POSTGRES="true", SECRET_KEY_BASE=secrets.token_hex(40),
                    DATABASE_URL="ecto://supabase_admin:" + password + "@" + db + ":5432/_supabase",
                    VAULT_ENC_KEY=secrets.token_hex(16), POOLER_TENANT_ID="lab",
                    POOLER_DEFAULT_POOL_SIZE="4", POOLER_MAX_CLIENT_CONN="40",
                    POOLER_POOL_MODE="transaction", DB_POOL_SIZE="3")
    rt_env = dict(common, DB_HOST=db, DB_PORT="5432", DB_USER="supabase_admin", DB_PASSWORD=password,
                  DB_NAME="postgres", DB_AFTER_CONNECT_QUERY="SET search_path TO _realtime",
                  DB_ENC_KEY=secrets.token_hex(8), SECRET_KEY_BASE=secrets.token_hex(40), DNS_NODES="''",
                  APP_NAME="realtime", SEED_SELF_HOST="true", RUN_JANITOR="true", DISABLE_HEALTHCHECK_LOGGING="true")
    pooler = official_assets()["pooler"]
    if not pooler:
        raise Failure("selected release is missing pooler.exs")

    def probe(*args):
        raw = d.run("client", "node", "/tmp/session.cjs", *args, timeout=65)
        result = json.loads(raw)
        if result.get("failed"):
            if move and args[1] in ("rt-a", "rt-b", "rt-c"):
                import re
                # Extract only status codes. Raw tenant logs can contain credentials.
                logs = d.command("logs", "--tail", "3000", d.containers["app-" + args[1][-1]],
                                 optional=True) or ""
                codes = sorted(set(re.findall(r'pg_code: "([0-9A-Z]{5})"', logs)))
                if codes:
                    print("Realtime SQLSTATE", ",".join(codes), file=sys.stderr)
            raise Failure("session probe failed " + str(result["failed"])[:95])
        return result

    def rt(role):
        d.create(role, ["/app/bin/server"], image=REALTIME, entry="/app/run.sh", env=rt_env, memory=512)
        wait_realtime(role)

    def wait_realtime(role):
        for _ in range(100):
            if d.run(role, "/bin/sh", "-ec", 'tr "\\000" " " </proc/1/cmdline | grep -q "beam.smp"', optional=True) is not None:
                break
            if d.state(role) != "running":
                raise Failure("Realtime stopped during migrations")
            time.sleep(.25)
        else:
            raise Failure("Realtime server not started")
        probe("ready", role)

    report = {"pool": [], "subscriptions": []}

    def check_pool(member, primary):
        result = probe("pool", member, peer_ip(d, primary))
        report["pool"].append({**result, "primary": primary})

    for member in ("pool-a", "pool-b"):
        # One-time migration and tenant initialization precede both listeners.
        files = {"tmp/pooler.exs": base64.b64decode(pooler, validate=True)}
        boot = ""
        if member == "pool-a":
            boot = "/app/bin/migrate; "
            seed = '/app/bin/supavisor eval "$(cat /tmp/pooler.exs)"; '
            if existing_tenant:
                # Re-run the unchanged template with the desired host first.
                # tenant.exs verifies the persisted old host and changes it once.
                files["tmp/tenant.exs"] = (ARTIFACTS / "tenant.exs").read_bytes()
                boot += "POSTGRES_HOST=pg-a " + seed + seed
                boot += '/app/bin/supavisor eval "$(cat /tmp/tenant.exs)"; '
            else:
                boot += seed
            boot += "printf ready >/tmp/tenant-checked; "
        d.create(member, boot + "exec /app/bin/server", files, image=POOL, env=pool_env, memory=384)
        if member == "pool-a":
            # The migration VM can briefly expose the HTTP health endpoint.
            # Only admit the real server after the migration command exits.
            for _ in range(140):
                if d.state(member) != "running":
                    raise Failure("pool stopped during tenant migration")
                if d.run(member, "cat", "/tmp/tenant-checked", optional=True) == "ready":
                    break
                time.sleep(.2)
            else:
                raise Failure("pool tenant initialization was not confirmed")
        if existing_tenant and member == "pool-a":
            report["tenantMigration"] = {"templateRetained": "pg-a", "target": "writer",
                                         "identityPreserved": True, "retryChanged": False}
        client(d, "ready", member + ":4000/api/health")
        check_pool(member, "pg-a" if failover_cache else db)
        print(member + " session and transaction ready", file=sys.stderr)
    if move:
        armed = session_failover.arm_seats(cluster, REALTIME, secrets_env)
        probe("ready", "rt-a")
        session_failover.check_seats(cluster, "pg-a", armed)
    else:
        rt("rt-a")
    report["subscriptions"].append(probe("subscribe", "rt-a", "pool-a", "10"))
    print("Initial subscription verified", file=sys.stderr)
    if failover_cache:
        if auto_realtime:
            realtime_id = session_failover.arm_realtime(d)
        leader, started = session_failover.takeover(cluster)
        for member in ("pool-a", "pool-b"):
            check_pool(member, leader)
        probe("gap", "pool-b")
        if move:
            role = session_failover.check_seats(cluster, leader, armed)
            probe("ready", role)
            report["realtimeRecovery"] = {"action": "per-seat-supervisors", "old": "rt-a",
                "new": role, "manualStart": False, "oldExited": True, "sameContainer": False}
        else:
            role = "rt-a"
            report["realtimeRecovery"] = (session_failover.observe_realtime(d, realtime_id) if auto_realtime
                                          else session_failover.resume_realtime(d, role))
            wait_realtime(role)
    else:
        d.act("kill", "rt-a", "pool-a")
        if any(d.state(role) != "exited" for role in ("rt-a", "pool-a")):
            raise Failure("previous session services still running")
        check_pool("pool-b", db)
        # Start a replacement only after the previous singleton has stopped.
        probe("gap", "pool-b")
        role = "rt-b"
        rt(role)
    report["subscriptions"].append(probe("subscribe", role, "pool-b", "20"))
    if failover_cache:
        report["takeover"] = session_failover.finish(cluster, leader, started, role)
        if move:
            session_failover.check_seats(cluster, leader, armed)
            report["realtimeRecovery"].update(session_failover.check_handoff(cluster, leader))
        if auto_realtime and session_failover.realtime_generation(d, realtime_id) != report["realtimeRecovery"]["restartCount"]:
            raise Failure("Realtime restarted during resubscription")
    elif sql(d, "SELECT string_agg(id::text, ',' ORDER BY id) FROM public.receipts") != "10,11,15,20,21":
        raise Failure("missing or duplicate subscription fixture writes")
    report["gapReconciled"] = True
    report["gapReadThrough"] = "PostgREST + original user JWT"
    return report


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--report", type=Path, help="new report path (default stdout)")
    mode = parser.add_mutually_exclusive_group()
    mode.add_argument("--sessions", action="store_true", help="exercise Supavisor and Realtime handover")
    mode.add_argument("--session-failover", type=Path, metavar="HA_CACHE",
                      help="exercise pools and subscriptions across a primary crash with pinned HA dependencies")
    parser.add_argument("--existing-tenant", action="store_true",
                        help="also migrate a detached test tenant before starting both pools")
    parser.add_argument("--auto-realtime", action="store_true",
                        help="require an automatic Docker restart of the same Realtime singleton after primary loss")
    parser.add_argument("--move-realtime", action="store_true", help="pre-arm separate Realtime supervisors per seat")
    mode.add_argument("--peak", action="store_true", help="five unpaced rounds of 3000 operations at concurrency 64")
    mode.add_argument("--rolling", action="store_true", help="drain, restart and rejoin each PostgREST member in turn")
    args = parser.parse_args()
    if args.existing_tenant and not args.session_failover:
        parser.error("--existing-tenant requires --session-failover")
    if args.move_realtime and (not args.session_failover or args.auto_realtime):
        parser.error("--move-realtime requires --session-failover without --auto-realtime")
    if args.auto_realtime and not args.session_failover:
        parser.error("--auto-realtime requires --session-failover")
    if args.report and (args.report.exists() or args.report.is_symlink() or not args.report.parent.is_dir()):
        parser.error("use a new report path")
    os.umask(0o077)
    sessions = args.sessions or args.session_failover
    images = {AUTH: IMAGES[AUTH], STORAGE: IMAGES[STORAGE], **SESSION_IMAGES} if sessions else IMAGES
    d = Docker("sbi-ha-" + secrets.token_hex(12), extra_images=images)
    signal.signal(signal.SIGTERM, lambda *_: (_ for _ in ()).throw(KeyboardInterrupt()))
    try:
        d.verify()
        if sessions:
            report = exercise_sessions(d, args.session_failover, args.existing_tenant, args.auto_realtime, args.move_realtime)
        elif args.rolling:
            report = exercise_rollout(d)
        else:
            report = exercise(d, peak=args.peak)
    finally:
        signal.signal(signal.SIGTERM, signal.SIG_IGN)
        signal.signal(signal.SIGINT, signal.SIG_IGN)
        try:
            for seat in "abc":
                if "app-" + seat in d.containers:
                    d.discard("app-" + seat)
        finally:
            d.cleanup()
    report.update({"images": {k: v for k, v in d.images.items() if not args.sessions or k != ENVOY},
                   "cleaned": True, "scope": "one-engine-synthetic"})
    text = json.dumps(report, sort_keys=True, indent=2)
    if args.report:
        with args.report.open("x") as out:
            print(text, file=out)
    else:
        print(text)


if __name__ == "__main__":
    try:
        main()
    except Failure as err:
        sys.exit("Replica lab stopped: " + str(err))
    except (OSError, subprocess.SubprocessError, KeyboardInterrupt):
        sys.exit("Replica lab stopped. Check the Docker engine and locked images.")
