"""Fail closed when the single designated synchronous receiver cannot be proved.

The controller owns topology changes and persists the sample and promotion
intent. It must invalidate the sample before relaxing/changing synchronization,
and keep the old instance fenced through reseeding. Only synchronous writers
are covered; PostgreSQL permits an individual client to opt out of sync commit.
"""
import json
import re


PGDATA = "/var/lib/postgresql/data/pgdata"
NODE = r"[a-z0-9](?:[a-z0-9-]{0,61}[a-z0-9])?"

_PRIMARY = """
SELECT json_build_object(
 'system', (pg_control_system()).system_identifier::text,
 'timeline', left(pg_walfile_name(pg_current_wal_flush_lsn()), 8),
 'sync', current_setting('synchronous_standby_names'),
 'commit', current_setting('synchronous_commit'),
 'fsync', current_setting('fsync'),
 'sender', (SELECT json_agg(json_build_object(
   'user', usename, 'state', state, 'sync', sync_state, 'flush', flush_lsn))
   FROM pg_stat_replication WHERE application_name = '%s'))
WHERE NOT pg_is_in_recovery()
"""

_STATUS = """
SELECT json_build_object(
 'system', (pg_control_system()).system_identifier::text,
 'started', (extract(epoch FROM pg_postmaster_start_time()) * 1000000)::bigint,
 'fsync', current_setting('fsync'),
 'recovery', pg_is_in_recovery(),
 'paused', CASE WHEN pg_is_in_recovery() THEN pg_get_wal_replay_pause_state() END,
 'replay', pg_last_wal_replay_lsn(), 'receive', pg_last_wal_receive_lsn(),
 'receiver', (SELECT json_build_object('host', sender_host, 'state', status,
                 'timeline', received_tli) FROM pg_stat_wal_receiver),
 'history', CASE WHEN NOT pg_is_in_recovery() THEN
   pg_read_file('pg_wal/' || left(pg_walfile_name(pg_current_wal_flush_lsn()), 8)
                || '.history', 0, 1048576, true) END)
"""


def _check(condition, reason):
    if not condition:
        raise ValueError(reason)


def _names(primary, candidate):
    _check(primary != candidate and all(isinstance(n, str) and re.fullmatch(NODE, n)
                                         for n in (primary, candidate)), "invalid database pair")


def _lsn(value):
    _check(isinstance(value, str) and re.fullmatch(r"[0-9A-F]{1,8}/[0-9A-F]{1,8}", value),
           "missing WAL position")
    high, low = value.split("/")
    pos = (int(high, 16) << 32) + int(low, 16)
    _check(pos > 0, "invalid WAL position")
    return pos


def _read(run, node, sql):
    result = json.loads(run(node, "psql", "-XAt", "-v", "ON_ERROR_STOP=1",
                            "-U", "postgres", "-d", "postgres", "-c", sql))
    _check(isinstance(result, dict) and result.get("fsync") == "on", "durable database required")
    return result


def _validate(record):
    keys = {"primary", "candidate", "system", "timeline", "started", "flush"}
    _check(isinstance(record, dict) and set(record) == keys, "missing synchronous standby sample")
    _names(record["primary"], record["candidate"])
    _check(isinstance(record["system"], str) and re.fullmatch("[1-9][0-9]{0,19}", record["system"])
           and all(type(record[k]) is int and record[k] > 0 for k in ("timeline", "started")),
           "invalid database identity")
    _lsn(record["flush"])


def _follow(record, status, connected):
    _check(status.get("recovery") is True and status.get("paused") == "not paused",
           "standby is not replaying WAL")
    receiver = status.get("receiver")
    if connected or receiver is not None:
        _check(isinstance(receiver, dict) and receiver.get("host") == record["primary"]
               and receiver.get("timeline") == record["timeline"]
               and receiver.get("state") == "streaming", "unexpected WAL sender or timeline")
    received = _lsn(status.get("receive"))
    _check(received >= _lsn(record["flush"]), "standby behind acknowledged WAL")
    if not connected:
        _check(_lsn(status.get("replay")) >= received, "waiting for local WAL replay")


def sample(run, primary, candidate):
    """Capture only a unique, durable sync sender and its live receiver."""
    _names(primary, candidate)
    leader = _read(run, primary, _PRIMARY % candidate)
    name = re.escape(candidate)
    member = rf'(?:"{name}"|{name})'
    _check(leader.get("commit") in ("on", "remote_apply")
           and re.fullmatch(rf'(?:{member}|(?i:FIRST)\s+1\s*\(\s*{member}\s*\))',
                            (leader.get("sync") or "").strip()), "single synchronous target required")
    senders = leader.get("sender")
    _check(isinstance(senders, list) and len(senders) == 1 and senders[0].get("user") == "replicator"
           and senders[0].get("state") == "streaming" and senders[0].get("sync") == "sync",
           "expected exactly one streaming synchronous replicator")
    standby = _read(run, candidate, _STATUS)
    record = dict(primary=primary, candidate=candidate, system=leader.get("system"),
                  timeline=int(leader["timeline"], 16), started=standby.get("started"),
                  flush=senders[0].get("flush"))
    _validate(record)
    _check(standby.get("system") == record["system"], "different database systems")
    _follow(record, standby, connected=True)
    return record


def _identity(record, status):
    _check(status.get("system") == record["system"] and status.get("started") == record["started"],
           "standby replaced or restarted since sample")


def promote(run, fence, record):
    """Resume the same intent after a lost pg_ctl reply; never choose a fallback."""
    _validate(record)
    node = record["candidate"]
    _check(fence(record["primary"]) is True, "old primary not positively fenced")
    status = _read(run, node, _STATUS)
    _identity(record, status)
    if status.get("recovery") is True:
        _follow(record, status, connected=False)
        run(node, "pg_ctl", "-D", PGDATA, "-w", "-t", "60", "promote")
        status = _read(run, node, _STATUS)
        _identity(record, status)
    # Promotion writes a history entry containing the *parent* timeline and
    # branch point. A writable server alone is not evidence of this transition.
    history = (status.get("history") or "").strip().splitlines()
    _check(status.get("recovery") is False and history, "promotion not confirmed")
    parent = history[-1].split()
    _check(len(parent) >= 2 and parent[0] == str(record["timeline"])
           and _lsn(parent[1]) >= _lsn(record["flush"]), "unexpected WAL fork")
    return node
