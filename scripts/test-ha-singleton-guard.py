#!/usr/bin/env python3
"""Exercise the guard against disposable offline PG17 with a generated TLS identity."""
import json
import os
from pathlib import Path
import secrets
import subprocess
import sys
from tempfile import TemporaryDirectory

HERE = Path(__file__).resolve().parent
sys.path.insert(0, str(HERE / "ha-lab"))
import fixture

CHECKS = r"""
async def checks():
    import psycopg2
    async def open_session(host="pg-a", name="ha-demo", run=""):
        return await asyncio.wait_for(connect_guard("127.0.0.1", 8444, host, name, run), 4)
    try:
        await open_session("pg-c")
        raise AssertionError("wrong seat certificate accepted")
    except psycopg2.Error:
        pass
    guard = await open_session()
    try:
        await open_session()
        raise AssertionError("duplicate service accepted")
    except RuntimeError as e:
        assert "another owner" in str(e)
    try:
        await open_session(name="batch", run="once")
        raise AssertionError("accepted unsynchronized run")
    except RuntimeError as e:
        assert "synchronous replication" in str(e)
    admin = psycopg2.connect(host="/tmp", port=8444, dbname="postgres", user="postgres")
    admin.autocommit=True
    with admin.cursor() as cur:
        cur.execute("SELECT pg_terminate_backend(%s)", (guard.conn.get_backend_pid(),))
        assert cur.fetchone()[0]
    try:
        await asyncio.wait_for(guard.watch(), 4)
        raise AssertionError("lost backend still owns the schedule")
    except psycopg2.Error:
        pass
    next_guard = await open_session()
    await next_guard.check_primary()
    next_guard.conn.close()
    # Bring up an actual streaming replica on this container's loopback
    # before exercising synchronous job claims.
    import subprocess
    subprocess.run(["su-exec","postgres","pg_basebackup","-D","/tmp/replica","-R","-X","stream","-c","fast",
                    "-d","host=/tmp port=8444 user=postgres application_name=pg_b"], check=True,timeout=15)
    subprocess.run(["su-exec","postgres","pg_ctl","-D","/tmp/replica","-l","/tmp/replica.log",
                    "-o","-k /tmp -h 127.0.0.1 -p 8446","-w","start"], check=True,timeout=15)
    with admin.cursor() as cur:
        cur.execute("ALTER SYSTEM SET synchronous_standby_names = 'pg_b'")
        cur.execute("SELECT pg_reload_conf()")
        for _ in range(50):
            cur.execute("SELECT sync_state FROM pg_stat_replication WHERE application_name='pg_b'")
            if cur.fetchone()==('sync',):
                break
            await asyncio.sleep(.1)
        else:
            raise AssertionError("streaming replica unavailable")
    batch = await open_session(name="batch",run="r1")
    batch.conn.close()
    replica=psycopg2.connect(host="/tmp", port=8446, dbname="postgres", user="postgres")
    with replica.cursor() as cur:
        cur.execute("SELECT job,run_id FROM ha_jobs.claims")
        assert cur.fetchall()==[('batch','r1')]
    replica.close()
    try:
        await open_session(name="batch",run="r1")
        raise AssertionError("repeated run accepted")
    except AlreadyClaimed:
        pass
    (await open_session(name="batch",run="r2")).conn.close()
    import os, sys
    os.mkdir("/relay", 0o700)
    relay = [sys.executable, "-I", "-B", "/back.py", "back", "127.0.0.1", "127.0.0.1",
             "8444", "8445", "3", "pg-a"]
    repeated = subprocess.run([*relay,"batch","r1"],timeout=10)
    assert repeated.returncode == 77 and not os.path.exists("/relay/back.ready")
    worker = subprocess.Popen([*relay, "service", ""],stderr=subprocess.DEVNULL)
    for _ in range(80):
        if os.path.exists("/relay/back.ready"):
            break
        assert worker.poll() is None
        await asyncio.sleep(.1)
    else:
        raise AssertionError("relay did not become ready")
    # The front normally binds these ports in a separate network namespace.
    # Use distinct ports here so both real relays can run in one offline lab.
    front = subprocess.Popen([sys.executable, "-I", "-B", "/front.py", "front",
                              "127.0.0.1", "127.0.0.1", "8544", "8545", "3"])
    for _ in range(50):
        if os.path.exists("/relay/front.ready"):
            break
        assert front.poll() is None
        await asyncio.sleep(.1)
    else:
        raise AssertionError("front relay did not become ready")

    # Keep a partially written object open. Only the guard loses its backend;
    # the S3 stand-in and the SQL server stay healthy throughout the test.
    import ssl
    store_tls = ssl.SSLContext(ssl.PROTOCOL_TLS_SERVER)
    store_tls.load_cert_chain("/scheduler-ca.crt", "/server.key")
    client_tls = ssl.create_default_context(cafile="/scheduler-ca.crt")
    uploads = []
    closed = asyncio.Event()

    async def upload(reader, writer):
        uploads.append(await reader.readuntil(b"\r\n\r\n"))
        writer.write(b"HTTP/1.1 100 Continue\r\n\r\n")
        await writer.drain()
        try:
            uploads.append(await reader.read())
        finally:
            writer.close()
            closed.set()

    store = await asyncio.start_server(upload, "127.0.0.1", 8445, ssl=store_tls)
    obj, stream = await asyncio.wait_for(asyncio.open_connection(
        "127.0.0.1", 8545, ssl=client_tls, server_hostname="pg-a"), 3)
    request = b"PUT /test/object HTTP/1.1\r\nHost: pg-a\r\nContent-Length: 1000\r\n\r\n"
    stream.write(request + b"partial")
    await stream.drain()
    assert await asyncio.wait_for(obj.readuntil(b"\r\n\r\n"), 2) == b"HTTP/1.1 100 Continue\r\n\r\n"

    session = psycopg2.connect(async_=True, host="pg-a", hostaddr="127.0.0.1", port=8544,
                               sslmode="verify-full", sslrootcert="/scheduler-ca.crt",
                               dbname="postgres", user="postgres", application_name="held-job")
    await asyncio.wait_for(poll_pg(session), 3)
    long_query = session.cursor()
    long_query.execute("SELECT pg_sleep(30)")
    with admin.cursor() as cur:
        for _ in range(50):
            cur.execute("SELECT state FROM pg_stat_activity WHERE application_name='held-job'")
            if cur.fetchone() == ("active",):
                break
            await asyncio.sleep(.05)
        else:
            raise AssertionError("long query did not reach SQL")
        cur.execute("SELECT pg_terminate_backend(pid) FROM pg_stat_activity WHERE application_name='ha-job-guard'")
        assert cur.fetchall()==[(True,)]
    try:
        await asyncio.wait_for(poll_pg(session), 4)
        raise AssertionError("SQL session survived guard loss")
    except psycopg2.Error:
        pass
    session.close()
    assert await asyncio.wait_for(obj.read(1), 3) == b""
    stream.close()
    await asyncio.wait_for(closed.wait(), 3)
    assert uploads == [request, b"partial"]
    assert worker.wait(timeout=3) != 0

    # Leave the front alive like a stale task. Fresh TCP accepts on its
    # loopback listeners must never become another backend session.
    for port, data in ((8544, bytes.fromhex("0000000804d2162f")), (8545, request)):
        reader, writer = await asyncio.open_connection("127.0.0.1", port)
        try:
            writer.write(data)
            await writer.drain()
            assert await asyncio.wait_for(reader.read(1), 2) == b""
        except ConnectionResetError:
            pass
        finally:
            writer.close()
    assert front.poll() is None and store.is_serving() and len(uploads) == 2
    successor = await open_session(name="service")
    await successor.check_primary()
    successor.conn.close()
    front.terminate()
    front.wait(timeout=3)
    store.close()
    await store.wait_closed()
    admin.close()

asyncio.run(checks())
print("Verified TLS seat pin, exclusive ownership, async rejection, SQL/S3 disconnect and reconnect denial, successor, synchronous replay and duplicate suppression")
"""


def main():
    fixture.check_local_engine()
    files, _ = fixture.inputs(fixture.dependencies(Path(os.environ["HA_LAB_CACHE"])))
    base = HERE.parent / "deploy/ha-singleton"
    files["front.py"] = (base / "relay.py").read_bytes()
    files["back.py"] = (base / "guard.py").read_bytes() + bytes([10]) + (base / "relay.py").read_bytes()
    files["guard.py"] = (base / "guard.py").read_bytes() + CHECKS.encode()
    files["scheduler.json"] = json.dumps(dict(user="ha_job_scheduler", password="test", database="postgres")).encode()
    files["claims.sql"] = (base / "claims.sql").read_bytes()
    with TemporaryDirectory() as tmp:
        subprocess.run(["openssl", "req", "-x509", "-newkey", "rsa:2048", "-nodes", "-days", "1",
                        "-subj", "/CN=pg-a", "-addext", "subjectAltName=DNS:pg-a",
                        "-keyout", "server.key", "-out", "scheduler-ca.crt"], check=True, cwd=tmp,
                       stderr=subprocess.DEVNULL)
        for name in ["server.key", "scheduler-ca.crt"]:
            files[name] = (Path(tmp) / name).read_bytes()
    lab = fixture.Docker("sbi-ha-" + secrets.token_hex(12))
    try:
        lab.create("pg-a", """
apk add --quiet --no-network --no-scripts /tmp/ha/*.apk
chown postgres:postgres /server.key
su-exec postgres initdb -A trust -D /tmp/pg -U postgres >/dev/null
su-exec postgres pg_ctl -D /tmp/pg -l /tmp/pg.log -o '-k /tmp -p 8444 -h 127.0.0.1 -c ssl=on -c ssl_cert_file=/scheduler-ca.crt -c ssl_key_file=/server.key' -w start
psql -h /tmp -p 8444 -U postgres -v ON_ERROR_STOP=1 -c 'CREATE ROLE ha_job_scheduler LOGIN' -f /claims.sql
exec python3 -I -B /guard.py
""", files, offline=True)
        result = lab.command("wait", lab.containers["pg-a"])
        print(lab.command("logs", lab.containers["pg-a"]))
        if result != "0":
            subprocess.run(["docker", "logs", lab.containers["pg-a"]], check=True)
            raise RuntimeError("offline guard test failed")
    finally:
        lab.cleanup()


if __name__ == "__main__":
    main()
