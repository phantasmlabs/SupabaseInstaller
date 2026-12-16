import hashlib
import os
from pathlib import Path
import tempfile
import time

import psycopg2

system, alias, action, leader, target, mode, binding = sys.argv[1:]
primary = alias == leader
strict = mode == "strict_sync"
path = Path("/run/supabase-ha/patroni.json")
cfg = json.loads(path.read_text())
admin = cfg["restapi"]["authentication"]


def require(ok):
    if not ok:
        sys.exit(1)


def wait_for(predicate):
    until = time.monotonic() + 12
    while not predicate():
        require(time.monotonic() < until)
        time.sleep(.35)


def tags_match(status, blocked, excluded):
    tags = status.get("tags", {})
    return tags.get("nofailover", False) is blocked and tags.get("nosync", False) is excluded


def cluster_members():
    cluster = json.loads(rest("/cluster"))
    require(cluster["scope"] == cfg["scope"] and not cluster.get("pause"))
    require(not cluster.get("scheduled_switchover"))
    members = cluster["members"]
    require(sorted(m["name"] for m in members) == ["pg-a", "pg-b", "pg-c"])
    require([m["name"] for m in members if m["role"] == "leader"] == [leader])
    return members


def update_tags(blocked, excluded=False):
    def visible():
        members = cluster_members()
        return tags_match(json.loads(rest("/patroni")), blocked, excluded) and any(
            m["name"] == alias and tags_match(m, blocked, excluded) for m in members)

    if tags_match(cfg, blocked, excluded) and visible():
        return
    cfg["tags"] = {"nofailover": blocked, "nosync": excluded, "noloadbalance": alias != "pg-a"}
    owner = path.stat()
    with tempfile.NamedTemporaryFile(mode="w", dir=path.parent, delete=False) as out:
        json.dump(cfg, out)
        os.fchown(out.fileno(), owner.st_uid, owner.st_gid)
    os.replace(out.name, path)
    rest("/reload", admin)
    wait_for(visible)


def switchover(cur):
    require(primary)

    def caught_up():
        # Check the whole sender set. Filtering to the requested peer first
        # would hide duplicate identities, a lost replica or a second sender.
        cur.execute("""SELECT r.application_name, r.sync_state,
                              r.state = 'streaming' AND s.ssl,
                              r.replay_lsn >= %s::pg_lsn
                       FROM pg_stat_replication r LEFT JOIN pg_stat_ssl s USING (pid)""", (barrier,))
        rows = cur.fetchall()
        expected = {"pg-a", "pg-b", "pg-c"} - {leader}
        if len(rows) != 2 or {r[0] for r in rows} != expected or not all(r[2] for r in rows):
            return False
        candidate, = (r for r in rows if r[0] == target)
        if not candidate[3] or (strict and candidate[1] != "sync"):
            return False

        members = cluster_members()
        timeline = status.get("timeline")
        if type(timeline) is not int or timeline <= 0:
            return False
        for member in members:
            name = member["name"]
            if member.get("timeline") != timeline or member.get("scheduled_restart"):
                return False
            if name == leader:
                if member.get("state") != "running" or not tags_match(member, True, False):
                    return False
            elif member["role"] not in ("replica", "sync_standby") or member.get("state") != "streaming":
                return False
            elif name == target:
                if not tags_match(member, False, False) or (strict and member["role"] != "sync_standby"):
                    return False
            elif not tags_match(member, True, strict):
                return False
        return True

    # A leader holding the lock keeps serving with nofailover set. Fence
    # it before relinquishing that lock, even if the POST reply gets lost.
    # Only a verified leader can have its eligibility restored on cancellation.
    update_tags(True)
    cur.execute("SELECT pg_current_wal_flush_lsn()")
    barrier = cur.fetchone()[0]
    wait_for(caught_up)
    # Recheck leadership after the bounded wait, immediately before POST.
    current = json.loads(rest("/primary"))
    require(current.get("timeline") == status["timeline"] and not current.get("pause")
            and str(current.get("database_system_identifier")) == system
            and current.get("role") in ("master", "primary") and current.get("state") == "running"
            and tags_match(current, True, False))
    rest("/switchover", admin, {"leader": leader, "candidate": target}, timeout=40)


require(cfg["name"] == alias)
directory = Path("/standby-config" if binding else "/etc/postgresql-custom")
key = directory / "pgsodium_root.key"
marker = directory / (".ha-standby" if binding else ".ha-seed")
require(not key.is_symlink() and not marker.is_symlink() and key.stat().st_size == 64 and marker.stat().st_size <= 256)
proof, origin, checksum, filename = marker.read_text().split()
require(origin == system and checksum == hashlib.sha256(key.read_bytes()).hexdigest())
require((proof == binding and filename == str(key)) if binding else filename == "/seed-config/pgsodium_root.key")
local, = (m for m in cluster_members() if m["name"] == alias)
status = json.loads(rest("/primary" if primary else "/patroni"))
require(not status.get("pause") and str(status["database_system_identifier"]) == system)
if primary:
    require(status["role"] in ("master", "primary") and status["state"] == "running")
else:
    require(status["role"] == "replica" and status["state"] in ("running", "streaming"))
if action == "ready":
    blocked = not primary
    require(all(tags_match(source, blocked, False) for source in (cfg, status, local)))

auth = cfg["postgresql"]["authentication"]["superuser"]
conn = psycopg2.connect(host=alias, hostaddr="127.0.0.1", dbname="postgres",
                        user=auth["username"], password=auth["password"],
                        sslmode="verify-full", sslrootcert="/run/supabase-ha/tls/pg-ca.crt",
                        connect_timeout=2, options="-c statement_timeout=2000")
conn.autocommit = True
with conn.cursor() as cur:
    cur.execute("""SELECT system_identifier::text, pg_is_in_recovery(),
                   current_setting('transaction_read_only'), ssl
                   FROM pg_control_system(), pg_stat_ssl WHERE pid=pg_backend_pid()""")
    require(cur.fetchone() == (system, not primary, "off" if primary else "on", True))
    if not primary:
        cur.execute("""SELECT NOT pg_is_wal_replay_paused() FROM pg_stat_wal_receiver
                       WHERE status='streaming' AND sender_host=%s AND sender_port=5432
                       AND 'sslmode=verify-full' = ANY(string_to_array(conninfo, ' '))""", (leader,))
        require(cur.fetchone() == (True,))
    if action in ("enable", "disable", "exclude"):
        require(not primary or action == "enable")
        update_tags(action != "enable", action == "exclude")
    elif action == "switch":
        switchover(cur)
    else:
        require(action in ("ready", "inspect"))
