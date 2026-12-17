#!/usr/bin/env bash
# No host filesystem or Docker socket inside the unprivileged test.
set -euo pipefail
cd "$(dirname "$0")"
python3 -I - <<'PY'
import subprocess, types, tempfile
from pathlib import Path

m = types.ModuleType("device")
exec(Path("ha-device.py").read_text(), m.__dict__)
with tempfile.TemporaryDirectory() as work:
    data = Path(work).resolve() / "db"
    cid = subprocess.check_output(["docker", "run", "--rm", "--pull=never", "-d",
            "--network", "none", "--entrypoint", "/bin/sleep", "--user", "postgres",
            "public.ecr.aws/supabase/postgres:17.6.1.156", "120"], text=True).strip()
    try:
        def run(*args, check=True):
            return subprocess.run(["docker", "exec", "-e", "PGDATA=/tmp/db", "-e", "LC_ALL=C",
                                   cid, *args], text=True, capture_output=True, check=check)
        run("initdb", "--no-locale", "-A", "trust")
        run("pg_ctl", "-o", "-k /tmp -c autovacuum=off", "-l", "/tmp/postgres.log", "-w", "start")
        def sql(s):
            return run("psql", "-h", "/tmp", "-v", "ON_ERROR_STOP=1", "-Atc", s).stdout.strip()
        sql("create table committed as select generate_series(1,2000) as k")
        previous = {"SystemID": sql("select system_identifier from pg_control_system()"), "Timeline": 1}
        expected = m.lsn(sql("select pg_current_wal_flush_lsn()"))
        run("pg_ctl", "stop", "-m", "immediate")
        data.mkdir()
        for name in ("PG_VERSION", "global", "pg_wal"):
            subprocess.run(["docker", "cp", cid + ":/tmp/db/" + name, data], check=True)
        def command(exe, *args):
            p = run(exe.name, *(str(a).replace(str(data), "/tmp/db") for a in args), check=False)
            p.stdout, p.stderr = p.stdout.encode(), p.stderr.encode()
            return m.checked_output(exe, p)
        m.command = command
        end = m.final_wal(data, previous)
        assert end == expected, (end, expected)
        with (data / "pg_wal/000000010000000000000001").open("r+b") as volume:
            volume.seek((end % m.SEGMENT) + 256)
            volume.write(b"torn-tail")
        try:
            m.final_wal(data, previous)
        except ValueError:
            print("PG17 crash tail matched, later nonzero bytes refused")
        else:
            raise RuntimeError("ambiguous tail accepted")
    finally:
        subprocess.run(["docker", "stop", "-t", "1", cid], check=True)
PY
