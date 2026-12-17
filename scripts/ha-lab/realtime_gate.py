"""Disposable per-seat gate. Reuse the product's SQL eligibility and tenant binding.
The joint scenario uses the Agent writer proxy, the Patroni scenario checks /primary.
"""
import asyncio
import base64
import os
import ssl
import runpy
import time

import psycopg2

rt = runpy.run_path("/tmp/run-ha-realtime.py")
seat = os.environ["PG_SEAT"]
joint = os.environ.get("JOINT_GRANT") == "1"
if joint:
    host, sql_port = seat, {"pg-a": 6401, "pg-b": 6402, "pg-c": 6403}[seat]
    tls = ssl.create_default_context(cafile="/tmp/pg-ca.crt")
    secure = dict(sslmode="verify-full", sslrootcert="/tmp/pg-ca.crt")
else:
    secure = {}
    host, sql_port, gate_port = seat, 5432, 8008
    auth = base64.b64encode(("lab:" + os.environ["LAB_PASSWORD"]).encode())
    request = b"GET /primary HTTP/1.0\r\nAuthorization: Basic " + auth + b"\r\n\r\n"
clients = set()


async def check(conn):
    await rt["query"](conn, rt["WRITABLE"])
    if joint:
        return  # This SQL session itself traverses the revocable Agent listener.
    reader, writer = await asyncio.open_connection(host, gate_port)
    try:
        writer.write(request)
        await writer.drain()
        if (await reader.readline()).split()[1:2] != [b"200"]:
            raise RuntimeError("no local primary")
    finally:
        writer.close()


async def forward(reader, writer):
    task = asyncio.current_task()
    clients.add(task)
    try:
        sql = writer.get_extra_info("sockname")[1] == 5432
        if joint and sql:
            return await rt["postgres"](reader, writer, (host, sql_port), tls, seat)
        endpoint = (host, sql_port) if sql else ("127.0.0.1", 4001)
        await rt["copy_streams"]((reader, writer), await asyncio.open_connection(*endpoint))
    except OSError:
        pass
    finally:
        writer.close()
        clients.discard(task)


def mark(event):
    # CLOCK_MONOTONIC is shared by all three containers on the lab kernel.
    with open("/tmp/leases", "a") as journal:
        print(event, time.monotonic_ns(), file=journal)


async def run(conn):
    await rt["ready"](conn)
    await asyncio.wait_for(check(conn), 2)
    await rt["query"](conn, "SELECT pg_try_advisory_lock(1208026154, 1)")
    seed = await rt["initial_seed"](conn, {"network": os.environ["SCOPE"]}, os.environ)

    async def lease(reader, writer):
        try:
            await asyncio.wait_for(reader.readuntil(b"\r\n\r\n"), 1)
            value = b"true" if seed else b"false"
            writer.write(b"HTTP/1.0 200 OK\r\nContent-Length: %d\r\n\r\n" % len(value) + value)
            await writer.drain()
        except (asyncio.TimeoutError, asyncio.IncompleteReadError):
            pass
        finally:
            writer.close()

    mark("seed" if seed else "reuse")
    servers = []
    try:
        for callback, addr, port in ((forward, "127.0.0.1", 5432), (forward, "0.0.0.0", 4000),
                                     (lease, "127.0.0.1", 4999)):
            servers.append(await asyncio.start_server(callback, addr, port))
        while True:
            await asyncio.wait_for(check(conn), 2)
            await asyncio.sleep(.4)
    finally:
        # wait_closed() also waits for open streams on Python 3.12. Cut
        # them first, or an orphaned PostgreSQL stream can hold up fencing.
        for server in servers:
            server.close()
            if hasattr(server, "abort_clients"):
                server.abort_clients()
        for task in list(clients):
            task.cancel()
        if clients:
            await asyncio.wait_for(asyncio.gather(*clients, return_exceptions=True), 3)
        for server in servers:
            await asyncio.wait_for(server.wait_closed(), 3)
        for _ in range(30):
            try:
                _, stream = await asyncio.open_connection("127.0.0.1", 4001)
            except ConnectionRefusedError:
                mark("closed")
                break
            stream.close()
            await asyncio.sleep(.2)
        else:
            raise RuntimeError("old Realtime service still listening")


async def supervise():
    while True:
        conn = None
        try:
            conn = psycopg2.connect(async_=True, host=host, port=sql_port, user="ha_realtime", dbname="postgres",
                                    password=os.environ["DB_PASSWORD"], connect_timeout=3,
                                    application_name="ha-realtime-lock", options="-c statement_timeout=2000", **secure)
            await run(conn)
        except (psycopg2.Error, RuntimeError, OSError, asyncio.TimeoutError) as err:
            print("standby", host, type(err).__name__, flush=True)
        finally:
            if conn is not None:
                conn.close()
        await asyncio.sleep(1)


asyncio.run(supervise())
