#!/usr/bin/env python3
"""Start an isolated PG17 primary and two streaming replicas from a regional seed."""
import argparse
import fcntl
import hashlib
import importlib.util
import io
import json
import os
from pathlib import Path
import re
import subprocess
import sys
import tarfile
import time

spec = importlib.util.spec_from_file_location("regional", Path(__file__).with_name("ha-region-cluster.py"))
regional = importlib.util.module_from_spec(spec)
spec.loader.exec_module(regional)
region, storage = regional.region, regional.storage
require = region.require
LABEL = "io.supabase-installer.rebuild"
SHA = r"[0-9a-f]{64}"
SEATS = "ABC"

# Nothing from the old control plane is launched. The image entrypoint, auto.conf,
# HBA, remote archive handlers and logical replication workers are all bypassed.
BOOT = r'''
set -euo pipefail
umask 077
cd /rebuild
until test -f ready; do sleep 1; done
# A stopped member may never boot a second time, even after Docker restart.
mkdir /rebuild/.booted
export PGDATA=/rebuild/data LC_ALL=C
test "$(sha256sum key | cut -d' ' -f1)" = "$4"
install -o postgres -g postgres -m 0600 key /etc/postgresql-custom/pgsodium_root.key
chown postgres:postgres /rebuild ca.crt server.crt server.key
chmod 0700 /rebuild
chmod 0600 server.key
echo 'rebuild postgres supabase_admin' >ident
cat >hba <<'HBA'
local all supabase_admin peer map=rebuild
local all all reject
hostssl replication ha_repl all scram-sha-256
host replication all all reject
hostssl all all all scram-sha-256 clientcert=verify-ca
host all all all reject
HBA
chown postgres:postgres hba ident
upstream=
if test "$1" = A; then
    test -f data/backup_label
    chown -R postgres:postgres data
    su-exec postgres pg_verifybackup --exit-on-error data
else
    chown postgres:postgres pgpass
    chmod 0600 pgpass
    upstream="host=$2 port=5432 user=ha_repl sslmode=verify-full sslrootcert=/rebuild/ca.crt passfile=/rebuild/pgpass application_name=rebuild_$1 connect_timeout=5"
    su-exec postgres pg_basebackup --no-password --dbname="$upstream" --pgdata=data --wal-method=stream --checkpoint=fast --manifest-checksums=SHA256
    su-exec postgres pg_verifybackup --exit-on-error data
    su-exec postgres touch data/standby.signal
fi
test "$(cat data/PG_VERSION)" = 17
test ! -e data/postmaster.pid
test ! -e data/recovery.signal
if test "$1" = A; then test ! -e data/standby.signal; fi
test "$(pg_controldata data | awk -F ': *' '/^Database system identifier:/ {print $2}')" = "$3"
: >data/postgresql.auto.conf
chown postgres:postgres data/postgresql.auto.conf
# Recovery must meet the source control file's minimum settings.
limits=()
for k in max_connections max_prepared_transactions max_locks_per_transaction max_wal_senders max_worker_processes; do
    # PG17 pg_controldata uses xact(s) for two GUC labels.
    field=${k/transaction/xact}
    n=$(pg_controldata data | awk -F ': *' -v key="$field setting" 'tolower($1)==key {print $2}')
    [[ "$n" =~ ^[0-9]+$ ]] || exit 1
    limits+=(-c "$k=$n")
done
archive=( -c archive_mode=off -c archive_command= )
if test "$5" = on; then
    install -d -o postgres -g postgres -m 0700 /rebuild/wal-out
    cat > /rebuild/archive-commit <<'ARCHIVE'
#!/bin/bash
set -euo pipefail
umask 077
[[ "$2" =~ ^([A-F0-9]{24}([.][0-9A-F]{8}[.]backup|[.]partial)?|[A-F0-9]{8}[.]history)$ ]]
out=/rebuild/wal-out/$2
tmp=$(mktemp /rebuild/wal-out/.pending.XXXXXXXX)
trap 'rm -f "$tmp"' EXIT
cp "$1" "$tmp"
sync -f "$tmp" || sync
ln "$tmp" "$out" || cmp -s "$tmp" "$out"
sync -f /rebuild/wal-out || sync
ARCHIVE
    chmod 0755 /rebuild/archive-commit
    archive=( -c archive_mode=always -c archive_timeout=60s -c 'archive_command=/rebuild/archive-commit "%p" "%f"' )
fi
sync_names=
if test "$6" = on; then
    case "$1" in
        A) sync_names='FIRST 2 ("rebuild_B","rebuild_C")' ;;
        B) sync_names='FIRST 1 ("rebuild_C")' ;;
        C) sync_names='FIRST 1 ("rebuild_B")' ;;
    esac
fi
# Use a reloadable include so the surviving standby can follow the elected writer.
printf "include '/etc/postgresql/postgresql.conf'\ninclude '/rebuild/upstream.conf'\n" > /rebuild/recovery.conf
printf "primary_conninfo='%s'\n" "$upstream" > /rebuild/upstream.conf
chown postgres:postgres /rebuild/{recovery,upstream}.conf
exec su-exec postgres postgres -D "$PGDATA" -c config_file=/rebuild/recovery.conf \
  -c data_directory="$PGDATA" -c port=5432 -c listen_addresses='*' -c unix_socket_directories=/tmp \
  -c hba_file=/rebuild/hba -c ident_file=/rebuild/ident -c logging_collector=off \
  -c shared_preload_libraries=pgsodium -c max_logical_replication_workers=0 "${archive[@]}" \
  -c archive_cleanup_command= -c recovery_end_command= -c restore_command= \
  -c primary_slot_name= -c synchronous_standby_names="$sync_names" -c synchronous_commit=remote_apply \
  -c ssl=on -c ssl_min_protocol_version=TLSv1.2 -c ssl_ca_file=/rebuild/ca.crt \
  -c ssl_cert_file=/rebuild/server.crt -c ssl_key_file=/rebuild/server.key -c hot_standby=on "${limits[@]}"
'''


def read_json(path, size=65536):
    return json.loads(region.read(path, size), object_pairs_hook=storage.unique)


def settings(a):
    region.private_dir(a.recovery)
    cfg = read_json(a.config)
    require(type(cfg.get("archive", False)) is bool, "archive must be boolean")
    receipt = read_json(a.recovery / "isolated.json")
    require(re.fullmatch(SHA, a.manifest_sha256) and region.ID.fullmatch(a.fence)
            and region.ID.fullmatch(a.attempt) and receipt["phase"] == "isolated"
            and receipt["manifestSHA256"] == a.manifest_sha256
            and receipt["projectId"] == cfg["projectId"] and receipt["systemId"] == cfg["systemId"]
            and receipt["destination"] == cfg["destination"] and re.fullmatch(SHA, cfg["destination"])
            and re.fullmatch("[1-9][0-9]{0,19}", cfg["systemId"]), "incorrect recovery identity")
    raw = region.read(Path(cfg["manifest"]), 128 << 20)
    require(hashlib.sha256(raw).hexdigest() == a.manifest_sha256, "manifest pin mismatch")
    doc = json.loads(raw, object_pairs_hook=storage.unique)
    db = doc["database"]
    require(doc["format"] == "ha-region-1" and db["phase"] == "isolated" and db["pgMajor"] == 17
            and all(db[k] == cfg[k] for k in ("projectId", "systemId"))
            and doc["catalog"] == receipt["catalog"] and len(doc["objects"]) == receipt["objects"],
            "regional manifest mismatch")
    require(re.fullmatch(r"[a-z][a-z0-9-]{0,32}", cfg["prefix"]) and region.IMAGE.fullmatch(cfg["image"])
            and re.fullmatch(r"[a-z0-9]{12,64}", cfg["network"])
            and set(cfg["contexts"]) == set(SEATS)
            and all(re.fullmatch(r"[a-zA-Z0-9][a-zA-Z0-9_.-]{0,62}", x) for x in cfg["contexts"].values()),
            "pin the network ID, image and Docker contexts")
    identity = {k: receipt[k] for k in ("projectId", "systemId", "destination", "objects", "catalog", "manifestSHA256")}
    identity.update(attempt=a.attempt, fence=a.fence, pgsodiumSHA256=cfg["pgsodiumSHA256"])
    if a.action == "start":
        require(regional.tree(a.recovery / "pgdata") == doc["tree"], "seed changed")
    return cfg, identity


def material(cfg):
    root = Path(cfg["credentials"])
    region.private_dir(root)
    key = region.read(root / "pgsodium_root.key", 64, True)
    require(re.fullmatch(rb"[0-9a-fA-F]{64}", key) and hashlib.sha256(key).hexdigest() == cfg["pgsodiumSHA256"],
            "incorrect pgsodium key")
    ca = region.read(root / "ca.crt", 65536)
    result = {}
    for seat in SEATS:
        files = {"ca.crt": ca, "key": key, "server.crt": region.read(root / (seat + ".crt"), 65536),
                 "server.key": region.read(root / (seat + ".key"), 65536, True)}
        if seat != "A":
            files["pgpass"] = region.read(root / "pgpass", 8192, True)
        result[seat] = files
    return result


def docker(context, *args, stage=None):
    env = {k: os.environ[k] for k in ("HOME", "SSH_AUTH_SOCK") if k in os.environ}
    env.setdefault("HOME", str(Path.home()))
    env.update(PATH="/usr/local/bin:/usr/bin:/bin", LC_ALL="C")
    cmd = ["docker", "--context", context, *args]
    if stage:
        files, seed = stage
        with subprocess.Popen(cmd, env=env, stdin=subprocess.PIPE, stdout=subprocess.DEVNULL,
                              stderr=subprocess.DEVNULL) as proc:
            try:
                with tarfile.open(fileobj=proc.stdin, mode="w|") as stream:
                    for name, body in files.items():
                        info = tarfile.TarInfo(name)
                        info.mode, info.size = 0o600, len(body)
                        stream.addfile(info, io.BytesIO(body))
                    if seed:
                        def regular(info):
                            require(info.isfile() or info.isdir(), "unsafe seed entry")
                            return info
                        stream.add(seed, arcname="data", filter=regular)
                proc.stdin.close()
                require(proc.wait(timeout=120) == 0, "staging failed")
            except BaseException:
                proc.kill()
                raise
        return ""
    return subprocess.run(cmd, env=env, stdin=subprocess.DEVNULL, stdout=subprocess.PIPE, stderr=subprocess.DEVNULL,
                          check=True, timeout=90).stdout.decode().strip()


def probe(call, context, cid, seat, system, boundary=None):
    if seat != "A":
        sql = ("SELECT system_identifier,pg_is_in_recovery(),pg_last_wal_replay_lsn()>='" + boundary +
               "'::pg_lsn,(SELECT status FROM pg_stat_wal_receiver) FROM pg_control_system()")
    else:
        sql = ("SELECT system_identifier,pg_is_in_recovery(),pg_current_wal_flush_lsn(),"
               "(SELECT string_agg(application_name,',' ORDER BY application_name) FROM pg_stat_replication "
               "JOIN pg_stat_ssl USING(pid) WHERE state='streaming' AND ssl) FROM pg_control_system()")
    row = call(context, "exec", "--user", "postgres", cid, "psql", "-XqAtw", "-h", "/tmp", "-U",
               "supabase_admin", "-d", "postgres", "-v", "ON_ERROR_STOP=1", "-c", sql).split("|")
    require(row[:2] == [system, "f" if seat == "A" else "t"], "unexpected database identity or role")
    if seat == "A":
        require(len(row) == 4 and re.fullmatch("[0-9A-F]{1,8}/[0-9A-F]{1,8}", row[2]), "invalid LSN")
        if boundary:
            require(row[3] == "rebuild_B,rebuild_C", "both TLS replication streams required")
        return row[2]
    require(row[2:] == ["t", "streaming"], "replica not caught up")


def wait_ready(check, wait):
    until = time.monotonic() + wait
    while True:
        try:
            return check()
        except (subprocess.CalledProcessError, ValueError):
            if time.monotonic() >= until:
                raise
            time.sleep(2)


def election_module():
    spec = importlib.util.spec_from_file_location("election", Path(__file__).with_name("ha-region-election.py"))
    election = importlib.util.module_from_spec(spec)
    spec.loader.exec_module(election)
    return election


def execute(a, call=docker, wait=90, authorize=None):
    cfg, result = settings(a)
    automatic = cfg.get("autoFailover", False)
    require(type(automatic) is bool, "invalid autoFailover")
    contexts = cfg["contexts"]
    network = cfg["network"]
    name = lambda s: cfg["prefix"] + "-" + s.lower()
    binding = storage.digest([cfg, result])
    state = a.recovery / ".rebuild"
    fd = os.open(a.recovery, os.O_DIRECTORY | os.O_NOFOLLOW)
    try:
        observing = automatic and a.action == "inspect" and authorize is None
        if not observing:
            # Read-only checks in fixed-primary mode run concurrently on the site and controller.
            lock = fcntl.LOCK_SH if a.action == "inspect" and not automatic else fcntl.LOCK_EX
            fcntl.flock(fd, lock | fcntl.LOCK_NB)
        if not state.exists():
            require(a.action != "inspect", "no rebuild")
            regional.write(state, binding.encode())
            regional.pg.sync_dir(a.recovery)
        require(region.read(state, 64).decode() == binding, "different plan, attempt or fence")
        tombstone = a.recovery / ".rebuild-stopped"
        if a.action == "stop" and not tombstone.exists():
            regional.write(tombstone, binding.encode())
            regional.pg.sync_dir(a.recovery)
        require(a.action == "stop" or not tombstone.exists(), "attempt revoked")
        files = material(cfg) if a.action == "start" else {}
        # Confirm all three engines, pinned network and image before starting the primary.
        ids, exited = {}, False
        for s in SEATS:
            ctx = contexts[s]
            if a.action != "stop":
                data = json.loads(call(ctx, "network", "inspect", network))[0]
                require(data["Id"] == network and data["Internal"] is True and
                        ((data["Driver"] == "bridge" and len(set(contexts.values())) == 1) or
                         (data["Driver"] == "overlay" and data["Attachable"] is True and
                          "encrypted" in data["Options"])), "use a dedicated internal network")
                require(call(ctx, "image", "inspect", "--format", "{{.Id}}", cfg["image"]) == cfg["image"],
                        "image mismatch")
            cid = call(ctx, "container", "ls", "-aq", "--no-trunc", "--filter", "name=^/" + name(s) + "$")
            issued = a.recovery / (".rebuild-issued-" + s)
            if not cid:
                require(not issued.exists(), "previously issued member is missing")
            if cid:
                require(issued.exists() and region.read(issued, 64).decode() == binding, "unowned member")
                require(re.fullmatch(SHA, cid), "ambiguous container")
                obj = json.loads(call(ctx, "container", "inspect", cid))[0]
                if automatic and s == "A" and a.action == "inspect" and not obj["State"]["Running"]:
                    exited = election_module().exited(obj, cid, BOOT)
                require(obj["Name"] == "/" + name(s) and obj["Image"] == cfg["image"]
                        and obj["Config"]["Labels"].get(LABEL) == binding + s
                        and obj["HostConfig"]["NetworkMode"] == network and not obj["HostConfig"]["PortBindings"]
                        and (a.action == "stop" or (s == "A" and exited) or (obj["State"]["Running"] and
                             [n["NetworkID"] for n in obj["NetworkSettings"]["Networks"].values()] == [network])),
                        "container identity or isolation changed")
                ids[s] = cid
        if a.action == "stop":
            for s in "CBA":
                if s in ids:
                    call(contexts[s], "stop", "--timeout", "60", ids[s])
            return dict(result, phase="stopped")
        require(not ids or "A" in ids, "missing primary")
        if automatic:
            election = election_module()
            if exited:
                return election.takeover(a, cfg, result, binding, ids, call, wait, authorize, BOOT)
            require(not (a.recovery / ".writer-election").exists(), "fenced primary reappeared")
        for s in SEATS:
            if s not in ids:
                require(a.action == "start", "incomplete topology")
                ctx = contexts[s]
                regional.write(a.recovery / (".rebuild-issued-" + s), binding.encode())
                regional.pg.sync_dir(a.recovery)
                cid = call(ctx, "run", "--detach", "--pull=never", "--restart=no", "--network", network,
                           "--name", name(s), "--label", LABEL + "=" + binding + s, "--mount",
                           "type=volume,destination=/rebuild,volume-nocopy", "--entrypoint", "/bin/bash",
                           cfg["image"], "-c", BOOT, "rebuild", s, name("A"), cfg["systemId"], cfg["pgsodiumSHA256"],
                           "on" if cfg.get("archive") else "off", "on" if automatic else "off")
                require(re.fullmatch(SHA, cid), "unconfirmed container")
                ids[s] = cid
                call(ctx, "cp", "-", cid + ":/rebuild", stage=(files[s], a.recovery/"pgdata" if s == "A" else None))
                call(ctx, "exec", cid, "touch", "/rebuild/ready")
            if s == "A":
                wait_ready(lambda: probe(call, contexts["A"], ids["A"], "A", cfg["systemId"]), wait)
        boundary = wait_ready(lambda: probe(call, contexts["A"], ids["A"], "A", cfg["systemId"], True), wait)
        for s in "BC":
            wait_ready(lambda: probe(call, contexts[s], ids[s], s, cfg["systemId"], boundary), wait)
        probe(call, contexts["A"], ids["A"], "A", cfg["systemId"], True)
        for s in SEATS:
            digest = call(contexts[s], "exec", ids[s], "sha256sum", "/etc/postgresql-custom/pgsodium_root.key")
            require(digest.split()[:1] == [cfg["pgsodiumSHA256"]], "runtime root key mismatch")
        if automatic:
            election.baseline(a, cfg, binding, ids, call, boundary, observing)
        return dict(result, phase="running", primary="A", standbys=["B", "C"], caughtUp=True,
                    replayBoundary=boundary, writerEpoch="0", fenced=[])
    finally:
        os.close(fd)


if __name__ == "__main__":
    p = argparse.ArgumentParser(description=__doc__)
    p.add_argument("action", choices=("start", "inspect", "stop"))
    for arg in ("config", "recovery"):
        p.add_argument("--" + arg, type=Path, required=True)
    for arg in ("manifest-sha256", "fence", "attempt"):
        p.add_argument("--" + arg, required=True)
    os.umask(0o077)
    try:
        print(json.dumps(execute(p.parse_args()), sort_keys=True))
    except ValueError as e:
        sys.exit("Rebuild blocked: " + str(e))
    except Exception as e:
        sys.exit("Rebuild interrupted (" + type(e).__name__ + "). Keep the target isolated.")
