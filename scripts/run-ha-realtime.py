#!/usr/bin/env python3
"""Run a single Realtime tenant on the local, authorized HA writer."""
import argparse
import asyncio
import base64
import contextlib
import fcntl
import hmac
import inspect
import ipaddress
import json
import os
from pathlib import Path
import re
import signal
import socket
import ssl
import stat
import sys
import tempfile
import time

AGENT = "supabase-manager-node"
PREFIX = "supabase-manager-realtime-"
OWNER = "org.supabase-manager.ha-realtime"
STATE = Path("/run/supabase-ha-realtime")
SSL_REQUEST = bytes.fromhex("0000000804d2162f")


def require(ok, reason):
    if not ok:
        raise RuntimeError(reason)


def unique(pairs):
    pairs = list(pairs)
    d = dict(pairs)
    require(len(d) == len(pairs), "duplicate setting")
    return d


def read(path, public=False):
    p = Path(path)
    require(p.is_absolute() and p.resolve(strict=True) == p, "use an absolute non-symlink path")
    fd = os.open(p, os.O_RDONLY | os.O_NOFOLLOW | os.O_NONBLOCK)
    with os.fdopen(fd, "rb") as f:
        s = os.fstat(fd)
        require(stat.S_ISREG(s.st_mode) and s.st_uid == os.geteuid() and
                stat.S_IMODE(s.st_mode) in ((0o600, 0o644) if public else (0o600,)), "unsafe file permissions")
        data = f.read(65537)
        require(0 < len(data) <= 65536, "invalid file length")
        return data.decode("ascii")


def settings(path):
    cfg = json.loads(read(path), object_pairs_hook=unique)
    require(set(cfg) == {"network", "image", "relayImage", "pgName", "envFile", "pgCA"}
            and all(isinstance(v, str) for v in cfg.values()), "invalid configuration")
    require(re.fullmatch("sbi-ha-[0-9a-f]{32}", cfg["network"]) and re.fullmatch("pg-[abc]", cfg["pgName"])
            and all(re.fullmatch("sha256:[0-9a-f]{64}", cfg[k]) for k in ("image", "relayImage"))
            and cfg["image"] != cfg["relayImage"], "invalid project or image pin")
    tls = ssl.SSLContext(ssl.PROTOCOL_TLS_CLIENT)
    tls.minimum_version = ssl.TLSVersion.TLSv1_2
    ca = read(cfg["pgCA"], True)
    require(ca.count("-----BEGIN CERTIFICATE-----") == 1, "one project PG CA required")
    tls.load_verify_locations(cadata=ca)
    require(tls.cert_store_stats()["x509_ca"] == 1, "invalid PG CA")
    root, = tls.get_ca_certs()
    cn = [v for part in root["subject"] for k, v in part if k == "commonName"]
    require(cn == [cfg["network"] + ":pg-ca"] and root["issuer"] == root["subject"] and
            ssl.cert_time_to_seconds(root["notBefore"]) <= time.time() < ssl.cert_time_to_seconds(root["notAfter"]),
            "expired or unrelated PG CA")
    env = unique(line.split("=", 1) for line in read(cfg["envFile"]).splitlines() if line and not line.startswith("#"))
    require(set(env) == {"DB_PASSWORD", "DB_ENC_KEY", "API_JWT_SECRET", "SECRET_KEY_BASE", "ANON_KEY"}
            and all(re.fullmatch(r"[!-~]{16,4096}", v) for v in env.values())
            and len(env["DB_ENC_KEY"]) == 16 and len(env["API_JWT_SECRET"]) >= 32
            and len(env["SECRET_KEY_BASE"]) >= 64 and env["ANON_KEY"].count(".") == 2,
            "invalid Realtime credentials")
    return cfg, tls, env


async def command(*args, env=None):
    proc = await asyncio.create_subprocess_exec(*args, env=env, stdout=asyncio.subprocess.PIPE,
                                                stderr=asyncio.subprocess.DEVNULL)
    try:
        out, _ = await asyncio.wait_for(proc.communicate(), 15)
    finally:
        if proc.returncode is None:
            with contextlib.suppress(ProcessLookupError):
                proc.kill()
            await proc.wait()
    require(proc.returncode == 0, "local command failed")
    return out.decode().strip()


async def docker(*args, env=None):
    return await command("docker", *args, env=env)


def local_gate(labels, addresses, pg_name):
    prefix = "org.supabase-manager.ha-"
    require(labels[prefix + "writer-ingress"] == "on", "writer ingress disabled")
    gates = labels[prefix + "writer-gates"].split(",")
    peers = []
    for g in gates:
        host, port = g.split(":")
        ip = ipaddress.IPv4Address(host)
        require(any(ip in ipaddress.ip_network(n) for n in ("10.0.0.0/8", "172.16.0.0/12", "192.168.0.0/16"))
                and 1024 <= int(port) <= 65535 and int(port) != 5432, "invalid gate")
        peers.append((host, int(port)))
    require(len(peers) == len({h for h, _ in peers}) == 3, "ambiguous gates")
    index, = [i for i, (host, _) in enumerate(peers) if host in addresses]
    require(pg_name == "pg-" + "abc"[index], "wrong local seat")
    return peers[index]


async def installed(cfg):
    fmt = "{{.Id}} {{.State.Running}} {{.HostConfig.NetworkMode}} {{json .Config.Labels}}"
    agent, status, mode, labels = (await docker("inspect", "--type=container", "--format", fmt, AGENT)).split(" ", 3)
    require(status == "true" and mode == "host", "Agent not running")
    devices = json.loads(await command("ip", "-j", "-4", "addr", "show"))
    gate = local_gate(json.loads(labels), {a["local"] for d in devices for a in d["addr_info"]}, cfg["pgName"])
    net, = json.loads(await docker("network", "inspect", cfg["network"]))
    require(net["Internal"] and net["Name"] == cfg["network"] and
            (net["Driver"] == "bridge" or net["Driver"] == "overlay" and net["Attachable"]),
            "isolated project network required")
    return agent, gate, net["Id"]


# The relay and Realtime share a network namespace. No project participant
# can use the loopback SQL port. The public-facing port closes independently
# on lost heartbeats, including SIGKILL of the host supervisor.
async def copy_streams(a, b):
    async def pump(src, dst):
        while buf := await src.read(65536):
            dst.write(buf)
            await dst.drain()
    tasks = [asyncio.create_task(pump(a[0], b[1])), asyncio.create_task(pump(b[0], a[1]))]
    try:
        await asyncio.wait(tasks, return_when=asyncio.FIRST_COMPLETED)
    finally:
        for task in tasks:
            task.cancel()
        for stream in (a, b):
            stream[1].close()
        await asyncio.gather(*tasks, return_exceptions=True)


@contextlib.asynccontextmanager
async def revocable_listener(factory, handler, *args):
    # Server.wait_closed can wait for existing WebSocket and SQL streams.
    # Stop admitting new peers and abort those transports before awaiting it.
    clients = {}
    revoked = False

    def connected(reader, writer):
        if revoked:
            writer.transport.abort()
            return
        task = asyncio.create_task(handler(reader, writer))
        clients[task] = writer
        task.add_done_callback(lambda done: clients.pop(done, None))

    server = await factory(connected, *args)
    try:
        yield server
    finally:
        revoked = True
        server.close()
        pending = list(clients.items())
        for task, writer in pending:
            writer.transport.abort()
            task.cancel()
        await asyncio.gather(*(task for task, _ in pending), return_exceptions=True)
        await server.wait_closed()


async def front():
    async def forward(reader, writer):
        try:
            if writer.get_extra_info("sockname")[1] == 5432:
                target = await asyncio.open_unix_connection("/gate/sql")
            else:
                target = await asyncio.open_connection("127.0.0.1", 4001)
            await copy_streams((reader, writer), target)
        finally:
            writer.close()
    owner, control = await asyncio.open_unix_connection("/gate/control")
    sql = revocable_listener(asyncio.start_server, forward, "127.0.0.1", 5432)
    http = revocable_listener(asyncio.start_server, forward, "0.0.0.0", 4000)
    async with sql, http:
        control.write(b"R")
        await control.drain()
        while await asyncio.wait_for(owner.readexactly(1), 3) == b"+":
            pass


async def upstream(gate, tls, name):
    # Perform PostgreSQL SSL negotiation before forwarding any client data.
    loop = asyncio.get_running_loop()
    sock = socket.socket(socket.AF_INET, socket.SOCK_STREAM)
    sock.setblocking(False)
    try:
        await loop.sock_connect(sock, gate)
        await loop.sock_sendall(sock, SSL_REQUEST)
        require(await loop.sock_recv(sock, 1) == b"S", "local gate refused TLS")
        return await asyncio.open_connection(sock=sock, ssl=tls, server_hostname=name)
    except BaseException:
        sock.close()
        raise


async def postgres(reader, writer, gate, tls, name):
    try:
        first = await asyncio.wait_for(reader.readexactly(8), 3)
        if first == SSL_REQUEST:
            # This hop is confined to the container's own loopback and the
            # root-only Unix socket. The external hop always verifies TLS.
            writer.write(b"N")
            await writer.drain()
            first = await asyncio.wait_for(reader.readexactly(8), 3)
        require(first[4:] == b"\x00\x03\x00\x00", "expected PostgreSQL startup")
        remote = await asyncio.wait_for(upstream(gate, tls, name), 4)
        remote[1].write(first)
        await copy_streams((reader, writer), remote)
    except (OSError, RuntimeError, EOFError, asyncio.TimeoutError):
        pass
    finally:
        writer.close()


async def ready(conn):
    from psycopg2.extensions import POLL_OK, POLL_READ, POLL_WRITE
    loop = asyncio.get_running_loop()
    while True:
        state = conn.poll()
        if state == POLL_OK:
            return
        require(state in (POLL_READ, POLL_WRITE), "database not ready")
        fd, done = conn.fileno(), loop.create_future()
        add = loop.add_reader if state == POLL_READ else loop.add_writer
        remove = loop.remove_reader if state == POLL_READ else loop.remove_writer
        add(fd, lambda: None if done.done() else done.set_result(None))
        try:
            await done
        finally:
            remove(fd)


async def fetch(conn, sql, args=()):
    with conn.cursor() as cur:
        cur.execute(sql, args)
        await ready(conn)
        return cur.fetchone()


async def query(conn, sql):
    require(await fetch(conn, sql) == (True,), "writer or lock unavailable")


async def initial_seed(conn, cfg, env):
    # Upstream seeds replace existing metadata. Never seed an existing tenant,
    # even after a crash between first bootstrap and the readiness probe.
    identity = [cfg["network"], "127.0.0.1", "5432", "ha_realtime", "postgres", "false",
                env["DB_PASSWORD"], env["API_JWT_SECRET"], env["DB_ENC_KEY"]]
    digest = hmac.digest(env["SECRET_KEY_BASE"].encode(), "\0".join(identity).encode(), "sha256").hex()
    bound = await fetch(conn, "SELECT fingerprint FROM ha_realtime_guard.identity WHERE singleton")
    exists = await fetch(conn, "SELECT to_regclass('_realtime.tenants') IS NOT NULL")
    if exists == (True,):
        tenants = await fetch(conn, "SELECT count(*), min(external_id) FROM _realtime.tenants")
        if tenants != (0, None):
            require(tenants == (1, "realtime-dev") and bound == (digest,), "unknown tenant or credentials")
            return False
    if bound is None:
        bound = await fetch(conn, "INSERT INTO ha_realtime_guard.identity(fingerprint) VALUES (%s) RETURNING fingerprint",
                            (digest,))
    require(bound == (digest,), "changed tenant credentials")
    return True


WRITABLE = """SELECT NOT pg_is_in_recovery() AND current_setting('transaction_read_only')='off'
AND current_setting('wal_level')='logical' AND current_user='ha_realtime'"""


async def acquire(cfg, gate, env):
    import psycopg2
    conn = psycopg2.connect(async_=True, host=cfg["pgName"], hostaddr=gate[0], port=gate[1],
                            dbname="postgres", user="ha_realtime", password=env["DB_PASSWORD"],
                            sslmode="verify-full", sslrootcert=cfg["pgCA"], application_name="ha-realtime-lock",
                            options="-c search_path=pg_catalog -c statement_timeout=2000")
    try:
        await ready(conn)
        await query(conn, WRITABLE)
        await query(conn, "SELECT pg_try_advisory_lock(1208026154, 1)")
        return conn
    except BaseException:
        conn.close()
        raise


async def cleanup():
    for role in ("app", "relay"):
        name = PREFIX + role
        listing = await docker("ps", "-aq", "--no-trunc", "--filter", "name=^/" + name + "$")
        if listing:
            require(re.fullmatch("[0-9a-f]{64}", listing), "ambiguous local container")
            fmt = '{{.Name}} {{index .Config.Labels "' + OWNER + '"}}'
            require(await docker("inspect", "--format", fmt, listing) == "/" + name + " v1",
                    "container ownership mismatch")
            await docker("rm", "-fv", listing)


async def start(role, *args, env=None):
    cid = await docker("run", "-d", "--name", PREFIX + role, "--label", OWNER + "=v1",
                       "--pull=never", "--restart=no", "--cap-drop=ALL", "--security-opt=no-new-privileges",
                       "--no-healthcheck", "--log-driver=none", *args, env=env)
    require(re.fullmatch("[0-9a-f]{64}", cid), "missing container identity")
    return cid


def app_args(cfg, env, relay, seed):
    values = dict(env, DB_HOST="127.0.0.1", DB_PORT="5432", DB_USER="ha_realtime", DB_NAME="postgres",
                  DB_SSL="false", DB_IP_VERSION="ipv4", DB_POOL_SIZE="5",
                  DB_AFTER_CONNECT_QUERY="SET search_path TO _realtime", PORT="4001", REGION="local",
                  APP_NAME="realtime", METRICS_JWT_SECRET=env["API_JWT_SECRET"], DNS_NODES="''",
                  ERL_AFLAGS="-proto_dist inet_tcp +S 2:2 +SDcpu 1 +SDio 1", SEED_SELF_HOST="true" if seed else "false",
                  RUN_JANITOR="true", DISABLE_HEALTHCHECK_LOGGING="true")
    args = ["--network", "container:" + relay, "--entrypoint", "/app/run.sh"]
    for key in values:
        args.extend(["-e", key])
    return [*args, cfg["image"], "/app/bin/server"], {**os.environ, **values}


async def run_active(cfg, tls, env, conn, installed_state, directory):
    agent, gate, network = installed_state
    seed = await asyncio.wait_for(initial_seed(conn, cfg, env), 6)
    linked = asyncio.get_running_loop().create_future()

    async def control(reader, writer):
        if linked.done() or await reader.read(1) != b"R" or linked.done():
            writer.close()
            return
        linked.set_result(writer)

    async def watch():
        while True:
            await asyncio.wait_for(query(conn, WRITABLE), 2)
            if linked.done() and not linked.cancelled():
                stream = linked.result()
                stream.write(b"+")
                await stream.drain()
            await asyncio.sleep(.5)

    async def launch():
        source = "import asyncio, contextlib\n" + inspect.getsource(revocable_listener) + "\n" + inspect.getsource(copy_streams) + "\n" + inspect.getsource(front) + "\nasyncio.run(front())"
        relay = await start("relay", "--network", network, "--network-alias", "managed-realtime-" + cfg["pgName"][-1],
                            "--read-only", "--user=0:0", "--mount", f"type=bind,src={directory},dst=/gate,readonly",
                            "--entrypoint", "python3", cfg["relayImage"], "-I", "-B", "-c", source)
        await asyncio.wait_for(asyncio.shield(linked), 10)
        args, variables = app_args(cfg, env, relay, seed)
        app = await start("app", *args, env=variables)
        remaining = 33
        while True:
            statuses = await docker("inspect", "--format", "{{.State.Running}}", agent, relay, app)
            require(statuses.splitlines() == ["true"] * 3, "Agent or Realtime stopped")
            try:
                await docker("exec", app, "/bin/sh", "-ec",
                             'curl -fsS --max-time 3 -o /dev/null -H "Authorization: Bearer $ANON_KEY" '
                             'http://127.0.0.1:4000/api/tenants/realtime-dev/health')
                remaining = 3
            except RuntimeError:
                remaining -= 1
                require(remaining > 0, "tenant unavailable")
            await asyncio.sleep(2)

    sql = revocable_listener(asyncio.start_unix_server, lambda r, w: postgres(r, w, gate, tls, cfg["pgName"]), directory / "sql")
    async with sql:
        ctl = revocable_listener(asyncio.start_unix_server, control, directory / "control")
        async with ctl:
            tasks = [asyncio.create_task(watch()), asyncio.create_task(launch())]
            try:
                done, _ = await asyncio.wait(tasks, return_when=asyncio.FIRST_COMPLETED)
                for task in done:
                    task.result()
            finally:
                if linked.done() and not linked.cancelled():
                    linked.result().close()
                for task in tasks:
                    task.cancel()
                await asyncio.gather(*tasks, return_exceptions=True)


async def supervise(cfg, tls, env):
    import psycopg2
    STATE.mkdir(mode=0o700, exist_ok=True)
    lock = os.open(STATE, os.O_DIRECTORY | os.O_NOFOLLOW)
    try:
        st = os.fstat(lock)
        require(st.st_uid == os.geteuid() and stat.S_IMODE(st.st_mode) == 0o700, "unsafe runtime directory")
        fcntl.flock(lock, fcntl.LOCK_EX | fcntl.LOCK_NB)
        await cleanup()
        loop = asyncio.get_running_loop()
        for sig in (signal.SIGINT, signal.SIGTERM):
            loop.add_signal_handler(sig, asyncio.current_task().cancel)
        while True:
            state = await installed(cfg)
            try:
                conn = await asyncio.wait_for(acquire(cfg, state[1], env), 5)
            except (psycopg2.Error, OSError, RuntimeError, asyncio.TimeoutError):
                await asyncio.sleep(2)
                continue
            try:
                with tempfile.TemporaryDirectory(dir=STATE) as directory:
                    await run_active(cfg, tls, env, conn, state, Path(directory))
            finally:
                try:
                    await cleanup()
                finally:
                    conn.close()
            return
    finally:
        os.close(lock)


def validate_anon(env):
    # Never use a service token for the unauthenticated tenant probe.
    header, body, signature = env["ANON_KEY"].split(".")
    def decode(part):
        return json.loads(base64.b64decode(part + "=" * (-len(part) % 4), altchars=b"-_", validate=True),
                          object_pairs_hook=unique)
    expected = hmac.digest(env["API_JWT_SECRET"].encode(), (header + "." + body).encode(), "sha256")
    require(hmac.compare_digest(base64.urlsafe_b64encode(expected).rstrip(b"="), signature.encode()),
            "anon token and project do not match")
    claims = decode(body)
    require(decode(header).get("alg") == "HS256" and claims.get("role") == "anon"
            and claims.get("iss") == "supabase-manager" and 0 < claims["iat"] <= time.time() < claims["exp"],
            "invalid project anon token")


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--config", required=True)
    parser.add_argument("--check", action="store_true")
    args = parser.parse_args()
    try:
        import psycopg2  # noqa: F401
        cfg, tls, env = settings(args.config)
        validate_anon(env)
        if not args.check:
            asyncio.run(supervise(cfg, tls, env))
    except asyncio.CancelledError:
        return 0
    except Exception:
        print("Realtime unavailable. Check credentials, local gate, pinned images and project network.", file=sys.stderr)
        return 1
    return 0


if __name__ == "__main__":
    sys.exit(main())
