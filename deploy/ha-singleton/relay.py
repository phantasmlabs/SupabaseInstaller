"""Run inside the two trusted relay containers, never inside the task."""
import asyncio
import os
import sys


async def copy(src, dst):
    while True:
        chunk = await src.read(65536)
        if not chunk:
            break
        dst.write(chunk)
        await dst.drain()


async def main(role, source, host, sql, s3, limit, *schedule):
    guard = None
    # The caller never supplies a destination over the socket. One fixed
    # path per protocol also prevents a job from asking for a different seat.
    def handler(path, port):
        available = int(limit) - int(guard is not None and port == int(sql))

        async def relay(reader, writer):
            nonlocal available
            if not available:
                writer.close()
                return
            available -= 1
            remote = None
            tasks = []
            try:
                if role == "front":
                    conn = asyncio.open_unix_connection(path)
                else:
                    conn = asyncio.open_connection(host, port, local_addr=(source, 0))
                other, remote = await asyncio.wait_for(conn, 3)
                tasks = [asyncio.create_task(copy(reader, remote)), asyncio.create_task(copy(other, writer))]
                await asyncio.wait(tasks, return_when=asyncio.FIRST_COMPLETED)
            except (OSError, asyncio.TimeoutError):
                pass
            finally:
                for task in tasks:
                    task.cancel()
                writer.close()
                if remote is not None:
                    remote.close()
                await asyncio.gather(*tasks, return_exceptions=True)
                available += 1

        return relay

    if role == "back":
        # Wait on a standby without creating a new container on every poll.
        # Only the initial admission may retry, never an established lease.
        while True:
            try:
                reader, writer = await asyncio.wait_for(
                    asyncio.open_connection(host, int(sql), local_addr=(source, 0)), 3)
                try:
                    writer.write(bytes.fromhex("0000000804d2162f"))
                    await writer.drain()
                    if await asyncio.wait_for(reader.readexactly(1), 3) != b"S":
                        raise ConnectionError("writer unavailable")
                finally:
                    writer.close()
                    await writer.wait_closed()
                break
            except (OSError, asyncio.IncompleteReadError, asyncio.TimeoutError):
                if not schedule:
                    raise
                await asyncio.sleep(3)
        if schedule:
            try:
                guard = await asyncio.wait_for(connect_guard(host, int(sql), *schedule), 8)
            except AlreadyClaimed:
                sys.exit(77)

    servers = []
    for proto, port in (("sql", int(sql)), ("s3", int(s3))):
        path = "/relay/" + proto
        callback = handler(path, port)
        if role == "front":
            server = await asyncio.start_server(callback, "127.0.0.1", port)
        else:
            server = await asyncio.start_unix_server(callback, path)
        servers.append(server)
    open("/relay/" + role + ".ready", "x").close()
    watches = [s.serve_forever() for s in servers]
    if guard is not None:
        watches.append(guard.watch())
    try:
        await asyncio.gather(*watches)
    finally:
        for server in servers:
            server.close()
        if guard is not None:
            guard.conn.close()


if __name__ == "__main__":
    os.umask(0o077)
    asyncio.run(main(*sys.argv[1:]))
