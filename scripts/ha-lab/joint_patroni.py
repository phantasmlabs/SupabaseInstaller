"""Run the pinned Patroni daemon in the joint lab.

RunResident has already selected and pinned this replica.
The native Patroni promotion path executes the embedded pre_promote program.
"""
import http.client
import json
from pathlib import Path
import runpy
import subprocess
import sys
import time
import traceback

import psycopg2

ROOT = Path("/run/supabase-ha")
HOOK = ROOT / "election.py"
TLS = ROOT / "tls"


def require(ok):
    if not ok:
        raise RuntimeError("joint Patroni assertion failed")


def primary(ticket):
    api = http.client.HTTPConnection("127.0.0.1", 8008, timeout=0.5)
    try:
        api.request("GET", "/primary")
        response = api.getresponse()
        if response.status == 200:
            info = json.loads(response.read())
            identity = info["patroni"]
            if (info["state"] == "running" and info["role"] == "primary"
                    and identity["name"] == "pg-b" and identity["scope"] == ticket["scope"]
                    and info["database_system_identifier"] == ticket["system"]
                    and info["timeline"] > ticket["timeline"]):
                return info
    except (OSError, http.client.HTTPException):
        pass
    finally:
        api.close()


def verify_running():
    ticket = json.loads((ROOT / "election.json").read_bytes())
    pid, seen = json.loads((ROOT / "daemon.json").read_bytes())
    require(b"\0-m\0patroni\0" in Path(f"/proc/{pid}/cmdline").read_bytes())
    info = primary(ticket)
    require(info and info["timeline"] == int(sys.argv[2]) and info["dcs_last_seen"] > seen)
    print(f"Patroni daemon pid={pid} /primary confirmed with new DCS heartbeat")


def main():
    ticket = json.loads((ROOT / "election.json").read_bytes())
    require(ticket["seat"] == "B" and ticket["strict"] and time.time_ns() < ticket["until"])
    validate = runpy.run_path(str(HOOK))["validate"]
    validate(ticket, False)
    conn = psycopg2.connect(host="127.0.0.1", port=5402, user="postgres", dbname="postgres", connect_timeout=2)
    with conn, conn.cursor() as cur:
        cur.execute(sys.stdin.read())
        row = cur.fetchone()
        require(row[:3] == (ticket["system"], True, "on") and row[4:6] == ("not paused", ticket["timeline"]))
        require(int(row[6]) == ticket["lsn"] and row[7] == ticket["boot"])
    conn.close()

    cfg = dict(name="pg-b", scope=ticket["scope"], namespace="/service",
               restapi=dict(listen="127.0.0.1:8008", connect_address="127.0.0.1:8008"),
               etcd3=dict(hosts=["dcs-b:2379"], protocol="https", cacert=str(TLS / "server-ca.crt"),
                          cert=str(TLS / "client.crt"), key=str(TLS / "client.key")),
               postgresql=dict(listen="127.0.0.1:5402", connect_address="127.0.0.1:5402", data_dir="/tmp/5402",
                               authentication={"superuser": {"username": "postgres"}, "replication": {"username": "postgres"}},
                               pgpass="/tmp/joint.pgpass", parameters={}, pre_promote="python3 -I -B " + str(HOOK)))
    conf = ROOT / "patroni.yml"
    conf.write_text(json.dumps(cfg))
    log = ROOT / "patroni.log"
    with log.open("x") as out:
        daemon = subprocess.Popen([sys.executable, "-B", "-m", "patroni", str(conf)],
                                  stdin=subprocess.DEVNULL, stdout=out, stderr=out, start_new_session=True)
    while time.time_ns() < ticket["until"] - 500_000_000:
        require(daemon.poll() is None)
        info = primary(ticket)
        if info:
            (ROOT / "daemon.json").write_text(json.dumps([daemon.pid, info["dcs_last_seen"]]))
            break
        time.sleep(0.1)
    else:
        raise RuntimeError("Patroni primary deadline")
    for name in ("election.used", "election.ready"):
        require((ROOT / name).read_text() == str(ticket["reserved"]))
    validate(ticket, True)
    # A second run must fail on exclusive creation, with the original record intact.
    replay = subprocess.run(["python3", "-I", "-B", str(HOOK)], capture_output=True, timeout=2)
    require(replay.returncode != 0 and b"FileExistsError" in replay.stderr)
    require((ROOT / "election.ready").read_text() == str(ticket["reserved"]))
    print("promoted")


if __name__ == "__main__":
    try:
        if sys.argv[1:2] == ["--verify-running"]:
            verify_running()
        else:
            main()
    except Exception as exc:
        # Do not print connection details, SQL text or secret-bearing configuration.
        print(type(exc).__name__, [(f.name, f.lineno) for f in traceback.extract_tb(exc.__traceback__)], file=sys.stderr)
        sys.exit(1)
