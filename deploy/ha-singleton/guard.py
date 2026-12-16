"""Trusted back relay only. Bind one job to one authenticated SQL session."""
import asyncio
import json


class AlreadyClaimed(Exception):
    pass


async def poll_pg(conn):
    from psycopg2.extensions import POLL_READ, POLL_WRITE, POLL_OK
    loop = asyncio.get_running_loop()
    while True:
        state = conn.poll()
        if state == POLL_OK:
            return
        if state not in (POLL_READ, POLL_WRITE):
            raise RuntimeError("unknown database state")
        fd = conn.fileno()
        done = loop.create_future()
        add = loop.add_reader if state == POLL_READ else loop.add_writer
        remove = loop.remove_reader if state == POLL_READ else loop.remove_writer
        add(fd, lambda: None if done.done() else done.set_result(None))
        try:
            await done
        finally:
            remove(fd)


class Guard:
    def __init__(self, conn):
        self.conn = conn

    async def query(self, statement, params=()):
        with self.conn.cursor() as cursor:
            cursor.execute(statement, params)
            await poll_pg(self.conn)
            if cursor.description is not None:
                return cursor.fetchone()

    async def check_primary(self):
        row = await self.query("SELECT NOT pg_catalog.pg_is_in_recovery() "
                               "AND pg_catalog.current_setting('transaction_read_only') = 'off'")
        if row != (True,):
            raise RuntimeError("writer no longer eligible")

    async def acquire(self, name, run_id):
        await self.check_primary()
        if await self.query("SELECT pg_catalog.pg_try_advisory_lock(1208026153, pg_catalog.hashtext(%s))",
                            (name,)) != (True,):
            raise RuntimeError("another owner holds the schedule")
        if run_id:
            # Never expose a task before its claim has been synchronously
            # replayed. Database permissions must prohibit updating or
            # deleting claims. A lost reply is not permission to replay.
            if await self.query("SELECT pg_catalog.current_setting('synchronous_standby_names') <> ''") != (True,):
                raise RuntimeError("one-shot jobs require synchronous replication")
            await self.query("SET synchronous_commit = 'remote_apply'")
            inserted = await self.query(
                "INSERT INTO ha_jobs.claims (job, run_id) VALUES (%s, %s) "
                "ON CONFLICT (job, run_id) DO NOTHING RETURNING true", (name, run_id))
            if inserted != (True,):
                raise AlreadyClaimed()
        await self.check_primary()

    async def watch(self):
        # Never reconnect. The writer gate closes this exact connection on
        # revocation, even if the same machine wins the next term.
        while True:
            await asyncio.sleep(.5)
            await asyncio.wait_for(self.check_primary(), 2)


async def connect_guard(host, port, pg_name, name, run_id):
    import psycopg2
    with open("/scheduler.json", encoding="utf-8") as f:
        db = json.load(f)
    if set(db) != {"user", "password", "database"} or not all(isinstance(v, str) and v for v in db.values()):
        raise ValueError("invalid scheduler credentials")
    conn = psycopg2.connect(async_=True, host=pg_name, hostaddr=host, port=port, user=db["user"],
                            dbname=db["database"], password=db["password"], sslmode="verify-full",
                            sslrootcert="/scheduler-ca.crt", application_name="ha-job-guard",
                            options="-c search_path=pg_catalog -c statement_timeout=4000")
    try:
        await poll_pg(conn)
        guard = Guard(conn)
        await guard.acquire(name, run_id)
        return guard
    except BaseException:
        conn.close()
        raise
