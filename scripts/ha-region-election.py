"""Single failover within a fenced, synchronous three-member regional attempt."""
import json
import os
import re
import subprocess
import tempfile
import time


def check(ok):
    if not ok:
        raise ValueError("regional election or replication evidence inconsistent")


def number(lsn):
    check(re.fullmatch(r"[0-9A-F]{1,8}/[0-9A-F]{1,8}", lsn))
    high, low = lsn.split("/")
    return (int(high, 16) << 32) | int(low, 16)


def persist(path, record):
    with tempfile.NamedTemporaryFile(dir=path.parent, delete=False) as out:
        out.write(json.dumps(record, sort_keys=True).encode())
        out.flush()
        os.fsync(out.fileno())
    os.replace(out.name, path)
    fd = os.open(path.parent, os.O_DIRECTORY | os.O_NOFOLLOW)
    try:
        os.fsync(fd)
    finally:
        os.close(fd)


def exited(obj, cid, boot):
    # A disconnected daemon is never evidence of death. The original process
    # must have exited and the restart-proof boot marker belongs to this image.
    state, host, cmd = obj["State"], obj["HostConfig"], obj["Config"]["Cmd"]
    check(obj["Id"] == cid and state["Status"] == "exited" and state["Running"] is False
          and state["Restarting"] is False and state["Pid"] == 0 and obj["RestartCount"] == 0
          and host["RestartPolicy"]["Name"] == "no" and obj["Config"]["Entrypoint"] == ["/bin/bash"]
          and cmd[:4] == ["-c", boot, "rebuild", "A"] and cmd[-1] == "on")
    return True


def sql(call, cfg, ids, seat, query):
    return call(cfg["contexts"][seat], "exec", "--user", "postgres", ids[seat],
                "psql", "-XqAtw", "-h", "/tmp", "-U", "supabase_admin", "-d", "postgres",
                "-v", "ON_ERROR_STOP=1", "-c", query).split("|")


def primary(call, cfg, ids, seat, followers):
    result = sql(call, cfg, ids, seat, """
        SELECT system_identifier, pg_is_in_recovery(), timeline_id, pg_current_wal_flush_lsn(),
               current_setting('synchronous_commit'),
               (SELECT string_agg(application_name,',' ORDER BY application_name)
                  FROM pg_stat_replication JOIN pg_stat_ssl USING(pid)
                 WHERE state='streaming' AND ssl AND sync_state='sync' AND usename='ha_repl')
          FROM pg_control_system(), pg_control_checkpoint()""")
    check(len(result) == 6 and result[:2] == [cfg["systemId"], "f"]
          and result[4:] == ["remote_apply", ",".join("rebuild_" + s for s in followers)])
    number(result[3])
    return result[2], result[3]


def baseline(args, cfg, binding, ids, call, boundary, observing):
    timeline, latest = primary(call, cfg, ids, "A", "BC")
    check(number(latest) >= number(boundary))
    path = args.recovery / ".writer-baseline"
    if path.exists():
        old = json.loads(path.read_bytes())
        check(old["binding"] == binding and old["ids"] == ids and old["timeline"] == timeline
              and number(latest) >= number(old["boundary"]))
    else:
        check(args.action == "start")
    if not observing:
        # Both standbys replayed this boundary in ha-rebuild before we got here.
        persist(path, dict(binding=binding, ids=ids, timeline=timeline, boundary=boundary))


def candidate(call, cfg, ids, seat, base):
    # Use the server's WAL replay position, never arrival order or timestamps.
    row = sql(call, cfg, ids, seat, """
        SELECT system_identifier, pg_is_in_recovery(), timeline_id,
               pg_last_wal_replay_lsn(), pg_last_wal_receive_lsn(), pg_is_wal_replay_paused(),
               NOT EXISTS (SELECT FROM pg_stat_wal_receiver)
          FROM pg_control_system(), pg_control_checkpoint()""")
    check(len(row) == 7 and row[:3] == [cfg["systemId"], "t", base["timeline"]]
          and row[5:] == ["f", "t"] and number(row[3]) >= number(base["boundary"])
          and number(row[4]) <= number(row[3]))
    return number(row[3])


def follow(call, cfg, ids, follower, winner):
    host = cfg["prefix"] + "-" + winner.lower()
    upstream = (f"host={host} port=5432 user=ha_repl sslmode=verify-full sslrootcert=/rebuild/ca.crt "
                f"passfile=/rebuild/pgpass application_name=rebuild_{follower} connect_timeout=5")
    call(cfg["contexts"][follower], "exec", "--user", "postgres", ids[follower], "/bin/bash", "-c",
         '''set -eu
umask 077
printf "primary_conninfo='%s'\\n" "$1" > /rebuild/upstream.next
sync -f /rebuild/upstream.next
mv -f /rebuild/upstream.next /rebuild/upstream.conf
sync -f /rebuild''', "follow", upstream)
    check(sql(call, cfg, ids, follower, "SELECT pg_reload_conf()") == ["t"])


def wait_for(probe, wait):
    until = time.monotonic() + wait
    while True:
        try:
            return probe()
        except (ValueError, subprocess.CalledProcessError):
            if time.monotonic() >= until:
                raise
            time.sleep(1)


def takeover(a, cfg, result, binding, ids, call, wait, authorize, boot):
    base = json.loads((a.recovery / ".writer-baseline").read_bytes())
    check(base["binding"] == binding and base["ids"] == ids and set(ids) == set("ABC"))
    state = a.recovery / ".writer-election"
    record = json.loads(state.read_bytes()) if state.exists() else None
    if record:
        check(record["binding"] == binding and record["primary"] in ("B", "C"))
    if not authorize and not (record and record["complete"]):
        return dict(result, phase="electing", primary=None, fenced=["A"], writerEpoch="0", standbys=[], caughtUp=False)
    for s in "BC":
        key = call(cfg["contexts"][s], "exec", ids[s], "sha256sum", "/etc/postgresql-custom/pgsodium_root.key")
        check(key.split()[:1] == [cfg["pgsodiumSHA256"]])

    def fence():
        obj = json.loads(call(cfg["contexts"]["A"], "container", "inspect", ids["A"]))[0]
        exited(obj, ids["A"], boot)

    def rank():
        return {s: candidate(call, cfg, ids, s, base) for s in "BC"}

    if not record:
        positions = wait_for(rank, wait)
        winner = max(positions, key=positions.get)
        record = dict(binding=binding, primary=winner, positions=positions, complete=False)
        persist(state, record)
    winner = record["primary"]
    follower = "C" if winner == "B" else "B"
    if not record["complete"]:
        fence()
        epoch = authorize(winner)
        check(re.fullmatch("[1-9][0-9]{0,19}", epoch) and record.get("epoch", epoch) == epoch)
        if "epoch" not in record:
            record.update(epoch=epoch)
            persist(state, record)
        role = sql(call, cfg, ids, winner, "SELECT pg_is_in_recovery()")
        if role == ["t"]:
            check(rank() == record["positions"])
            fence()
            check(sql(call, cfg, ids, winner, "SELECT pg_promote(true, 20)") == ["t"])
        else:
            check(role == ["f"])
        check(sql(call, cfg, ids, follower, "SELECT pg_is_in_recovery()") == ["t"])
        follow(call, cfg, ids, follower, winner)

    _, boundary = wait_for(lambda: primary(call, cfg, ids, winner, follower), wait)
    def verify():
        row = sql(call, cfg, ids, follower, f"""
            SELECT system_identifier,pg_is_in_recovery(),pg_last_wal_replay_lsn()>='{boundary}'::pg_lsn,
                   (SELECT status FROM pg_stat_wal_receiver),
                   (SELECT sender_host FROM pg_stat_wal_receiver) FROM pg_control_system()""")
        check(row == [cfg["systemId"], "t", "t", "streaming", cfg["prefix"] + "-" + winner.lower()])
        check(number(boundary) >= record["positions"][winner])

    wait_for(verify, wait)
    fence()
    if not record["complete"]:
        record.update(complete=True)
        persist(state, record)
    return dict(result, phase="running", primary=winner, standbys=[follower], writerEpoch=record["epoch"],
                fenced=["A"], caughtUp=True, replayBoundary=boundary)
