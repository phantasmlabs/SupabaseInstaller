"""P5 TCP routes for a fenced PostgreSQL primary and directly attached replicas.

One controller owns the route directory. Bind mount it on HAProxy as
/usr/local/etc/haproxy, retaining the image's master-worker entrypoint.
"""
import fcntl
import json
import os
from pathlib import Path
import re
import ipaddress
import subprocess

_BASE = "/usr/local/etc/haproxy/"
_HEADER = "# sbi-db-route-v1\n"
_NAME = r"[a-z0-9](?:[a-z0-9-]{0,61}[a-z0-9])?"
_ERRORS = (OSError, ValueError, TypeError, KeyError, RuntimeError, subprocess.SubprocessError)
_PROBE = """
SELECT json_build_object(
 'system_id', (pg_control_system()).system_identifier::text,
 'replica', pg_is_in_recovery(),
 'capacity', current_setting('max_connections')::int
             - current_setting('superuser_reserved_connections')::int
             - current_setting('reserved_connections')::int,
 'lsn', CASE WHEN pg_is_in_recovery() THEN pg_last_wal_replay_lsn()
             ELSE pg_current_wal_lsn() END,
 'paused', CASE WHEN pg_is_in_recovery() THEN pg_is_wal_replay_paused() END,
 'timeline', CASE WHEN NOT pg_is_in_recovery() THEN
             left(pg_walfile_name(pg_current_wal_lsn()), 8) END,
 'receiver', (SELECT json_build_object('source', sender_host, 'tli', received_tli)
              FROM pg_stat_wal_receiver WHERE status='streaming' AND sender_port=5432),
 'streaming', (SELECT coalesce(json_agg(application_name), '[]'::json)
               FROM pg_stat_replication WHERE state='streaming' AND usename='replicator'))
"""


def _require(ok, message):
    if not ok:
        raise ValueError(message)


def _sample(run, node):
    row = json.loads(run(node, "psql", "-XAtw", "-v", "ON_ERROR_STOP=1", "-h", "/var/run/postgresql", "-p", "5432",
                         "-U", "postgres", "-d", "postgres", "-c", _PROBE))
    _require(isinstance(row, dict) and type(row.get("replica")) is bool
             and re.fullmatch("[1-9][0-9]{0,19}", row["system_id"]), "invalid database identity")
    return row


def _lsn(value):
    _require(re.fullmatch("[0-9A-F]{1,8}/[0-9A-F]{1,8}", value), "invalid WAL position")
    high, low = value.split("/")
    return int(high, 16) << 32 | int(low, 16)


def _budget(row):
    # Leave headroom for replication management, administration and direct clients.
    capacity = row["capacity"]
    _require(type(capacity) is int and capacity >= 4, "insufficient connection budget")
    return capacity // 2


def _plan(run, primary, replicas, max_lag_bytes, system_id):
    _require(type(max_lag_bytes) is int and max_lag_bytes >= 0, "invalid lag threshold")
    names = [primary, *replicas]
    _require(len(set(names)) == len(names) and all(re.fullmatch(_NAME, name) for name in names),
             "invalid or duplicate database hostname")
    samples, excluded, lag, limits = {}, {}, {}, {}
    for node in names[1:]:
        try:
            samples[node] = _sample(run, node)
        except _ERRORS:
            excluded[node] = "unavailable"
    # Sample the primary last so moving WAL does not make a healthy reader look ahead.
    writer = _sample(run, primary)
    sid = writer["system_id"]
    _require(not writer["replica"] and (system_id is None or sid == str(system_id)),
             "unexpected primary role or identity")
    pos = _lsn(writer["lsn"])
    timeline = int(writer["timeline"], 16)
    limits[primary] = _budget(writer)
    readers = []
    for node, row in samples.items():
        _require(row["replica"] or row["system_id"] != sid, "multiple primaries detected")
        try:
            receiver = row.get("receiver") or {}
            if row["system_id"] != sid:
                excluded[node] = "foreign cluster"
            elif not isinstance(receiver, dict) or receiver.get("source") != primary or (
                    receiver.get("tli") != timeline or writer["streaming"].count(node) != 1):
                excluded[node] = "unverified stream"
            else:
                lag[node] = pos - _lsn(row["lsn"])
                if row["paused"] is not False:
                    excluded[node] = "replay paused"
                elif not 0 <= lag[node] <= max_lag_bytes:
                    excluded[node] = "WAL outside bound"
                else:
                    limits[node] = _budget(row)
                    readers.append(node)
        except _ERRORS:
            excluded[node] = "invalid replica observation"
    return dict(primary=primary, system_id=sid, readers=sorted(readers), excluded=excluded,
                lag_bytes=lag, fallback=not readers), limits


# Starting closed is deliberate. A restart requires a fresh topology decision.
_CONFIG = _HEADER + """global
    stats socket /tmp/sbi-db.sock mode 600 level admin
defaults
    mode tcp
    timeout connect 3s
    timeout client 1h
    timeout server 1h
    timeout queue 5s
    default-server check inter 1s fall 2 rise 1 on-marked-down shutdown-sessions
listen write_pool
    bind :5432
    server w 127.0.0.1:5432 disabled maxconn 1
listen read_pool
    bind :5433
    balance roundrobin
    server-template r 1-2 127.0.0.1:5432 disabled maxconn 1
"""
_SLOTS = {"write_pool/w", "read_pool/r1", "read_pool/r2"}


def initialize(directory):
    Path(directory).mkdir(parents=True, exist_ok=True)
    path = Path(directory) / "haproxy.cfg"
    try:
        with path.open("x") as stream:
            stream.write(_CONFIG)
            stream.flush()
            os.fchmod(stream.fileno(), 0o644)
            os.fsync(stream.fileno())
    except FileExistsError:
        _require(not path.is_symlink() and path.read_text() == _CONFIG, "unmanaged HAProxy configuration")


def _docker(*args, body=None):
    try:
        return subprocess.run(["docker", *args], input=body, stdout=subprocess.PIPE,
                              stderr=subprocess.DEVNULL, timeout=10, check=True, text=True).stdout
    except (OSError, subprocess.SubprocessError):
        raise ValueError("HAProxy control unavailable") from None


def _cli(proxy, commands):
    return _docker("exec", "-i", proxy, "socat", "-T3", "-", "UNIX-CONNECT:/tmp/sbi-db.sock",
                   body="; ".join(commands) + "\n")


def _states(proxy, addresses=None):
    rows = _cli(proxy, ["show servers state"]).strip().splitlines()
    _require(len(rows) == 5 and rows[0] == "1", "incomplete HAProxy state")
    state = {}
    for line in rows[2:]:
        row = dict(zip(rows[1].split()[1:], line.split()))
        key = row["be_name"] + "/" + row["srv_name"]
        # HAProxy keeps the static 'disabled' bit (4) after runtime activation.
        flags = int(row["srv_admin_state"])
        _require(flags in (4, 5) and row["srv_port"] == "5432", "unexpected HAProxy server state")
        if addresses is not None:
            addresses[key] = row["srv_addr"]
        state[key] = None if flags == 5 else row["srv_addr"]
    _require(state.keys() == _SLOTS, "unexpected HAProxy slots")
    return state


def _addresses(proxy, nodes):
    names = [proxy, *nodes]
    raw = _docker("inspect", "--type=container", "--format", "{{json .NetworkSettings.Networks}}", *names)
    networks = [json.loads(line) for line in raw.splitlines()]
    _require(len(networks) == len(names) and all(len(n) == 1 for n in networks), "ambiguous network")
    entries = [next(iter(n.values())) for n in networks]
    _require(entries[0]["NetworkID"] and len({n["NetworkID"] for n in entries}) == 1, "foreign network")
    ips = [str(ipaddress.IPv4Address(n["IPAddress"])) for n in entries]
    _require(len(set(ips)) == len(names), "duplicate address")
    return dict(zip(nodes, ips[1:]))


def _allocate(current, plan, limits, addresses):
    target = dict.fromkeys(_SLOTS)
    if not plan:
        return target, {}
    writer = plan["primary"]
    readers = plan["readers"] or [writer]
    target["write_pool/w"] = addresses[writer]
    caps = {"write_pool/w": limits[writer] if plan["readers"] else limits[writer] // 2}
    free = ["read_pool/r1", "read_pool/r2"]
    _require(len(readers) <= len(free), "insufficient reader slots")
    # Preserve healthy sessions even when a lower-sorting hostname rejoins.
    for node in sorted(readers, key=lambda n: addresses[n] not in current.values()):
        addr = addresses[node]
        slot = next((s for s in free if current[s] == addr), free[0])
        free.remove(slot)
        target[slot] = addr
        caps[slot] = limits[node] if plan["readers"] else limits[node] // 2
    return target, caps


def _apply(directory, proxy, plan=None, limits=None):
    _require(re.fullmatch(r"[a-zA-Z0-9][a-zA-Z0-9_.-]*", proxy), "invalid proxy name")
    fd = os.open(directory, os.O_RDONLY | os.O_DIRECTORY)
    try:
        fcntl.flock(fd, fcntl.LOCK_EX | fcntl.LOCK_NB)
        path = Path(directory) / "haproxy.cfg"
        _require(not path.is_symlink() and path.read_text() == _CONFIG
                 and _docker("exec", proxy, "cat", _BASE + path.name) == _CONFIG, "unmanaged HAProxy")
        assigned = {}
        current = _states(proxy, assigned)
        addresses = _addresses(proxy, limits) if plan else {}
        target, caps = _allocate(current, plan, limits, addresses)
        stop, update = [], []
        for slot in sorted(current):
            if current[slot] and current[slot] != target[slot]:
                stop.extend([f"set server {slot} state maint", f"shutdown sessions server {slot}"])
            if target[slot]:
                update.append(f"set maxconn server {slot} {caps[slot]}")
                if current[slot] != target[slot]:
                    if assigned.get(slot) != target[slot]:
                        update.append(f"set server {slot} addr {target[slot]} port 5432")
                    update.extend([f"set server {slot} health up", f"set server {slot} state ready"])
        if stop:
            _require(not _cli(proxy, stop).strip(), "HAProxy session removal failed")
        if update:
            reply = _cli(proxy, update)
            _require(all(not line or line.startswith("IP changed from ") for line in reply.splitlines()),
                     "HAProxy activation failed")
        _require(_states(proxy) == target, "HAProxy route not confirmed")
    finally:
        os.close(fd)


def disable(directory, proxy):
    _apply(directory, proxy)


def reconcile(run, primary, replicas, directory, proxy, *, max_lag_bytes=1048576, system_id=None):
    try:
        plan, limits = _plan(run, primary, replicas, max_lag_bytes, system_id)
        _apply(directory, proxy, plan, limits)
    except _ERRORS:
        disable(directory, proxy)
        raise ValueError("database routing blocked: verify primary identity, role and topology") from None
    return plan
