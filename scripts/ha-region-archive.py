#!/usr/bin/python3 -I
"""Drain a regional PG17 WAL spool and prove a recovery boundary by isolated replay."""
import argparse
import fcntl
import hashlib
import hmac
import json
import os
from pathlib import Path
import re
import stat
import struct
import subprocess
import sys
import tempfile

SEG = 16 << 20
LABEL = "io.supabase-installer.rebuild"
NAME = re.compile(r"([0-9A-F]{24}([.][0-9A-F]{8}[.]backup|[.]partial)?|[0-9A-F]{8}[.]history)")
HEX = re.compile("[a-f0-9]{64}")
SPOOL = "/rebuild/wal-out/"


def check(condition, reason="invalid archive identity or WAL file"):
    if not condition:
        raise ValueError(reason)


def safe(path, directory=False):
    st = path.lstat()
    check(path.is_absolute() and path.resolve(strict=True) == path and st.st_uid == os.geteuid() and
          (st.st_mode == stat.S_IFDIR | 0o700 if directory else
           st.st_mode == stat.S_IFREG | 0o600 and st.st_nlink == 1), "unsafe archive path")
    return st


def read(path, limit=65536):
    check(safe(path).st_size <= limit)
    return path.read_bytes()


def decode(raw):
    def unique(pairs):
        check(len(pairs) == len(dict(pairs)))
        return dict(pairs)
    return json.loads(raw, object_pairs_hook=unique)


def sync(path):
    fd = os.open(path, os.O_DIRECTORY | os.O_NOFOLLOW)
    try:
        os.fsync(fd)
    finally:
        os.close(fd)


def lsn(value):
    check(re.fullmatch(r"[0-9A-F]{1,8}/[0-9A-F]{1,8}", value))
    hi, lo = value.split("/")
    return int(hi, 16) << 32 | int(lo, 16)


def history(data, timeline):
    # PostgreSQL writes ancestor IDs in decimal and branch positions as hexadecimal LSNs.
    chain = []
    for line in data.decode().splitlines():
        line = line.strip()
        if not line or line.startswith("#"):
            continue
        parent, end, *_ = line.split()
        check(parent.isdecimal() and 0 < int(parent) < timeline)
        point = lsn(end)
        check(point > 0 and (not chain or (chain[-1][0] < int(parent) and chain[-1][1] <= point)))
        chain.append((int(parent), point))
    check(chain and chain[0][0] == 1)
    return chain


def validate(name, data, system):
    check(NAME.fullmatch(name) and 0 < len(data) <= SEG)
    timeline = int(name[:8], 16)
    check(timeline > 0)
    if name.endswith(".history"):
        history(data, timeline)
    elif not name.endswith(".backup"):
        seg = int(name[8:16], 16)*256 + int(name[16:24], 16)
        check(int(name[16:24], 16) < 256 and (len(data) == SEG or name.endswith(".partial") and len(data) >= 40))
        # A promotion can copy the first page of the fork segment from the parent timeline.
        magic, info, page_tli, pos, sysid, size, block = struct.unpack_from("<HHIQ8xQII", data)
        check(magic == 0xD116 and info & 2 and 0 < page_tli <= timeline and pos == seg*SEG and
              str(sysid) == system and size == SEG and block == 8192)
        return page_tli


class Archive:
    def __init__(self, cfg):
        self.cfg = cfg
        self.root = Path(cfg["repository"])
        safe(self.root, True)
        key_path = Path(cfg["key"])
        check(self.root not in key_path.parents and HEX.fullmatch(cfg["binding"]))
        key = read(key_path, 65).decode().rstrip("\n")
        check(HEX.fullmatch(key) and re.fullmatch("[a-zA-Z0-9_-]{1,128}", cfg["projectId"])
              and re.fullmatch("[1-9][0-9]{0,19}", cfg["systemId"]) and int(cfg["systemId"]) < 2**64)
        self.key = bytes.fromhex(key)
        check(re.fullmatch(r"sha256:[0-9a-f]{64}", cfg["image"]))
        self.domain = ("SBI-REGION-WAL-1/" + "/".join(cfg[k] for k in
                       ("projectId", "systemId", "binding", "image")) + "/").encode()

    def sign(self, name, data):
        mac = hmac.new(self.key, self.domain + name.encode() + b"\0", hashlib.sha256)
        mac.update(data)
        return mac.digest()

    def load(self, name):
        check(NAME.fullmatch(name) or name == ".repository")
        raw = read(self.root / name, SEG + 32)
        data = raw[32:]
        check(hmac.compare_digest(raw[:32], self.sign(name, data)), "archive authentication failed")
        if name != ".repository":
            validate(name, data, self.cfg["systemId"])
        return data

    def store(self, name, data):
        if name != ".repository":
            validate(name, data, self.cfg["systemId"])
        path = self.root / name
        if not os.path.lexists(path):
            with tempfile.NamedTemporaryFile(dir=self.root, delete=False) as f:
                f.write(self.sign(name, data))
                f.write(data)
                f.flush()
                os.fsync(f.fileno())
                # Atomic replacement within the exclusively locked, private repository.
                os.replace(f.name, path)
        sync(self.root)
        check(self.load(name) == data, "conflicting WAL bytes; keep both copies isolated")


def docker(context, *args):
    env = {"PATH": "/usr/local/bin:/usr/bin:/bin", "HOME": os.environ["HOME"], "LC_ALL": "C"}
    return subprocess.run(["docker", "--context", context, *args], stdin=subprocess.DEVNULL, env=env,
                          stdout=subprocess.PIPE, stderr=subprocess.DEVNULL, timeout=90, check=True).stdout


def drain(repo, seat, call):
    cfg = repo.cfg
    ctx = cfg["contexts"][seat]
    check(re.fullmatch(r"[a-zA-Z0-9][a-zA-Z0-9_.-]{0,62}", ctx))
    name = cfg["prefix"] + "-" + seat.lower()
    check(re.fullmatch("[a-z][a-z0-9-]{0,32}-[abc]", name))
    obj = decode(call(ctx, "container", "inspect", name))[0]
    cid = obj["Id"]
    check(HEX.fullmatch(cid) and obj["Name"] == "/" + name and obj["Image"] == cfg["image"] and
          obj["Config"]["Labels"][LABEL] == cfg["binding"] + seat and obj["State"]["Running"])

    def execute(*args):
        return call(ctx, "exec", "--user", "postgres", cid, *args)

    status = execute("psql", "-XqAtw", "-h", "/tmp", "-U", "supabase_admin", "-d", "postgres",
                     "-v", "ON_ERROR_STOP=1", "-c", "SELECT system_identifier,current_setting('archive_mode'),"
                     "pg_is_in_recovery(),current_setting('archive_command'),"
                     "last_failed_time IS NULL OR last_archived_time > last_failed_time "
                     "FROM pg_control_system(),pg_stat_archiver").decode().strip().split("|")
    check(status[:2] == [cfg["systemId"], "always"] and status[2] in ("t", "f") and
          status[3] == '/rebuild/archive-commit "%p" "%f"')
    names = sorted(execute("ls", "-1", SPOOL).decode().splitlines())
    check(all(NAME.fullmatch(k) for k in names))
    for key in names[:64]:
        path = SPOOL + key
        data = execute("bash", "-ec", 'test -f "$1"; test ! -L "$1"; test "$(stat -c %s "$1")" -le 16777216; cat "$1"',
                       "read", path)
        repo.store(key, data)
        execute("bash", "-ec", 'test ! -L "$1"; test "$(sha256sum "$1" | cut -d" " -f1)" = "$2"; rm -- "$1"',
                "ack", path, hashlib.sha256(data).hexdigest())
    return dict(primary=status[2] == "f", archiverOK=status[4] == "t", copied=min(len(names), 64), pending=max(0, len(names)-64))


def collect(repo, call=docker):
    result = {}
    for seat in "ABC":
        try:
            result[seat] = drain(repo, seat, call)
        except (OSError, subprocess.SubprocessError, ValueError, KeyError, IndexError):
            result[seat] = {"unconfirmed": True}
    # Drain surviving members even if one Docker host disappeared. Always report degraded coverage.
    ok = len([r for r in result.values() if r.get("primary")]) == 1 and all(r.get("archiverOK") for r in result.values())
    return {"phase": "collected" if ok else "degraded", "seats": result}


def stage(repo, start, src_tli, end, dst_tli, dest):
    check(0 < start < end and 0 < src_tli <= dst_tli <= 0xffffffff)
    ancestors = []
    if dst_tli > 1:
        ancestors = history(repo.load(f"{dst_tli:08X}.history"), dst_tli)
    timelines = [t for t, _ in ancestors] + [dst_tli]
    check(src_tli in timelines and (not ancestors or end > ancestors[-1][1]), "unrelated timeline")
    i = timelines.index(src_tli)
    check((not i or start >= ancestors[i-1][1]) and (i == len(ancestors) or start <= ancestors[i][1]),
          "backup ended outside source timeline")
    for idx, timeline in enumerate(timelines):
        if timeline > 1:
            key = f"{timeline:08X}.history"
            data = repo.load(key)
            check(history(data, timeline) == ancestors[:idx], "inconsistent timeline ancestry")
            (dest/key).write_bytes(data)
    count = 0
    for n in range(start // SEG, (end-1)//SEG+1):
        # The child segment contains the parent's bytes up to the fork. Never replay a .partial file.
        idx = sum(point < (n+1)*SEG for _, point in ancestors)
        timeline = timelines[idx]
        key = f"{timeline:08X}{n//256:08X}{n%256:08X}"
        data = repo.load(key)
        page = validate(key, data, repo.cfg["systemId"])
        check(page in timelines[:idx+1] and (page == timeline or
              ancestors[timelines.index(page)][1] > n*SEG), "wrong fork page")
        (dest/key).write_bytes(data)
        count += 1
    return count

REPLAY = r'''
set -euo pipefail
export LC_ALL=C
cd /trial
test -z "$(find /base /wal ! -type d ! -type f -print -quit)"
cp -R /base data
cp -R /wal archive
chown -R postgres:postgres data archive
chmod 0700 data archive
test "$(cat data/PG_VERSION)" = 17
test -f data/backup_label
test -z "$(ls -A data/pg_tblspc)"
test ! -e data/standby.signal
test ! -e data/postmaster.pid
test "$(sha256sum data/backup_manifest | cut -d' ' -f1)" = "$4"
su-exec postgres pg_verifybackup --exit-on-error data
test "$(pg_controldata data | awk -F ': *' '/^Database system identifier:/ {print $2}')" = "$1"
: >data/postgresql.auto.conf
echo 'local all supabase_admin peer map=localcheck' >hba
echo 'localcheck postgres supabase_admin' >ident
cat >trial.conf <<EOF
data_directory='/trial/data'
hba_file='/trial/hba'
ident_file='/trial/ident'
unix_socket_directories='/tmp'
listen_addresses=''
hot_standby=on
archive_mode=off
max_logical_replication_workers=0
shared_preload_libraries=''
primary_conninfo=''
restore_command='cp /trial/archive/%f %p'
recovery_target_timeline='$2'
recovery_target_lsn='$3'
recovery_target_action='pause'
recovery_target_inclusive=on
EOF
for k in max_connections max_prepared_transactions max_locks_per_transaction max_wal_senders max_worker_processes; do
    # PG17 pg_controldata uses xact(s) for two GUC labels.
    field=${k/transaction/xact}
    n=$(pg_controldata data | awk -F ': *' -v key="$field setting" 'tolower($1)==key {print $2}')
    [[ "$n" =~ ^[0-9]+$ ]] || exit 1
    echo "$k=$n" >>trial.conf
done
touch data/recovery.signal
chown postgres:postgres hba ident trial.conf data/recovery.signal
su-exec postgres postgres -D /trial/data -c config_file=/trial/trial.conf >/trial/log 2>&1 &
pid=$!
trap 'kill -INT "$pid" 2>/dev/null || true' EXIT
for i in {1..300}; do
    kill -0 "$pid"
    line=$(su-exec postgres psql -XqAtw -h /tmp -U supabase_admin -d postgres -v ON_ERROR_STOP=1 -c \
        "SELECT system_identifier,pg_is_in_recovery(),pg_get_wal_replay_pause_state(),pg_last_wal_replay_lsn(),current_setting('recovery_target_timeline') FROM pg_control_system()" 2>/dev/null || true)
    if [[ "$line" == "$1|t|paused|"* ]]; then echo "$line"; exit 0; fi
    sleep 1
done
exit 1
'''


def replay(cfg, base, wal, timeline, target, sha):
    # Local Docker only. Both inputs are read-only; the only working copy lives in an anonymous volume.
    check(all("," not in str(p) for p in (base, wal)))
    args = ["docker", "--host", "unix:///var/run/docker.sock", "run", "--rm", "--pull=never",
            "--network=none", "--read-only", "--tmpfs", "/tmp:mode=1777", "--entrypoint", "/bin/bash",
            "--mount", "type=volume,destination=/trial,volume-nocopy",
            "--mount", f"type=bind,source={base},destination=/base,readonly",
            "--mount", f"type=bind,source={wal},destination=/wal,readonly",
            cfg["image"], "-c", REPLAY, "trial", cfg["systemId"], str(timeline), target, sha]
    p = subprocess.run(args, stdin=subprocess.DEVNULL, stdout=subprocess.PIPE, stderr=subprocess.DEVNULL,
                       env={"PATH": "/usr/local/bin:/usr/bin:/bin", "LC_ALL": "C"}, check=True, timeout=86400)
    return p.stdout.decode().strip()


def verify(repo, base, sha, timeline, target, trial=replay):
    safe(base, True)
    data = base/"pgdata"
    safe(data, True)
    rec = decode(read(base/"backup.json"))
    check(HEX.fullmatch(sha) and rec["phase"] == "database-backup" and rec["pgMajor"] == 17
          and rec["manifestSHA256"] == sha and all(rec[k] == repo.cfg[k] for k in ("systemId", "projectId")))
    raw = read(data/"backup_manifest", 256 << 20)
    check(hashlib.sha256(raw).hexdigest() == sha, "untrusted base backup manifest")
    ranges = decode(raw)["WAL-Ranges"]
    check(len(ranges) == 1, "use a single-timeline base backup")
    start = lsn(ranges[0]["End-LSN"])
    end = lsn(target)
    with tempfile.TemporaryDirectory(prefix=".verify-", dir=repo.root) as tmp:
        count = stage(repo, start, ranges[0]["Timeline"], end, timeline, Path(tmp))
        row = trial(repo.cfg, data, Path(tmp), timeline, target, sha).split("|")
        check(len(row) == 5 and row[:3] == [repo.cfg["systemId"], "t", "paused"]
              and row[4] == str(timeline) and lsn(row[3]) >= end, "replay did not reach the requested boundary")
    return {"phase": "replay-verified", "segments": count, "timeline": timeline,
            "baseSHA256": sha, "target": target, "replayLSN": row[3]}


def main():
    p = argparse.ArgumentParser(description=__doc__)
    p.add_argument("action", choices=("init", "collect", "verify"))
    p.add_argument("--config", type=Path, required=True)
    p.add_argument("--base", type=Path)
    p.add_argument("--base-sha256")
    p.add_argument("--timeline", type=int)
    p.add_argument("--target-lsn")
    a = p.parse_args()
    os.umask(0o077)
    repo = Archive(decode(read(a.config)))
    fd = os.open(repo.root, os.O_DIRECTORY | os.O_NOFOLLOW)
    try:
        fcntl.flock(fd, (fcntl.LOCK_SH if a.action == "verify" else fcntl.LOCK_EX) | fcntl.LOCK_NB)
        if a.action == "init":
            check(not any(repo.root.iterdir()), "initialize an empty private directory")
            repo.store(".repository", repo.domain)
            result = {"phase": "initialized"}
        else:
            check(repo.load(".repository") == repo.domain)
            if a.action == "collect":
                result = collect(repo)
            else:
                check(a.base and a.base_sha256 and a.timeline and a.target_lsn, "supply base, digest and replay boundary")
                # Published WAL is immutable. Do not block collection during a long replay.
                fcntl.flock(fd, fcntl.LOCK_UN)
                result = verify(repo, a.base, a.base_sha256, a.timeline, a.target_lsn)
        print(json.dumps(dict(result, projectId=repo.cfg["projectId"], systemId=repo.cfg["systemId"])))
        if result["phase"] == "degraded":
            sys.exit(2)
    finally:
        os.close(fd)


if __name__ == "__main__":
    try:
        main()
    except Exception as exc:
        sys.exit("Regional archive operation unconfirmed: " + type(exc).__name__)
