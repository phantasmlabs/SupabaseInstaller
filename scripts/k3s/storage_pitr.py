"""Offline, networkless PITR extractor for a verified Patroni archive and trusted operator query."""
import hashlib
import json
import re
import shutil
import subprocess
import sys
import time
from pathlib import Path


def pg(*args):
    return subprocess.run(["gosu", "postgres", *args], check=True, capture_output=True, text=True).stdout.strip()


def sql(query):
    return pg("psql", "-XAtq", "-h", "/tmp", "-U", "supabase_admin", "-d", "postgres",
              "-v", "ON_ERROR_STOP=1", "-c", query)


def extract(point, query):
    for field, pattern in {"base": r"[0-9]{13}", "system": r"[0-9]{10,20}", "timeline": r"[1-9][0-9]{0,9}",
                           "at": r"\d{4}-\d\d-\d\dT\d\d:\d\d:\d\d\.\d{6}Z"}.items():
        if not re.fullmatch(pattern, point[field]):
            raise ValueError(field)
    src = Path("/backup/base-" + point["base"])
    if hashlib.sha256((src / "backup_manifest").read_bytes()).hexdigest() != point["manifest"]:
        raise ValueError("MANIFEST_DIGEST")
    pg("pg_verifybackup", str(src))
    data = Path("/data/pg")
    if any((src / name).exists() for name in ("standby.signal", "recovery.signal")):
        raise ValueError("UNEXPECTED_RECOVERY_STATE")
    shutil.copytree(src, data)
    at = point["at"].replace("T", " ").replace("Z", "+00")
    (data / "postgresql.auto.conf").write_text(f"""
restore_command = 'cp /backup/wal/%f %p'
recovery_target_time = '{at}'
recovery_target_timeline = '{point["timeline"]}'
recovery_target_action = 'pause'
recovery_target_inclusive = on
archive_mode = off
primary_conninfo = ''
synchronous_standby_names = ''
shared_preload_libraries = ''
listen_addresses = ''
hot_standby = on
default_transaction_read_only = on
unix_socket_directories = '/tmp'
""")
    (data / "recovery.signal").touch()
    subprocess.run(["chown", "-R", "postgres:postgres", "/data"], check=True)
    try:
        pg("pg_ctl", "-D", str(data), "-l", "/tmp/restore.log", "-w", "-t", "60", "start")
        for _ in range(180):
            if sql("select pg_is_in_recovery() and pg_get_wal_replay_pause_state()='paused'") == "t":
                break
            time.sleep(.25)
        else:
            raise RuntimeError("TARGET_UNREACHED")
        if sql(f"""select pg_last_xact_replay_timestamp() <= '{at}'::timestamptz
                 and system_identifier::text='{point["system"]}' from pg_control_system()""") != "t":
            raise RuntimeError("REPLAY_BOUNDARY")
        if "recovery stopping" not in Path("/tmp/restore.log").read_text():
            raise RuntimeError("NO_TARGET_STOP")
        print(sql(query))
    except subprocess.CalledProcessError as exc:
        print("recovery command exit", exc.returncode, file=sys.stderr)
        raise RuntimeError("EXTRACT_FAILED") from None
    finally:
        if (data / "postmaster.pid").exists():
            pg("pg_ctl", "-D", str(data), "-m", "immediate", "-w", "stop")


if __name__ == "__main__":
    request = json.load(sys.stdin)
    extract(request["point"], request["sql"])
