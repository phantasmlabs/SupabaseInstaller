#!/usr/bin/python3 -I
"""Read-only management adapter for a dedicated systemd/KVM + Btrfs lab."""
import fcntl
import hashlib
import json
import os
from pathlib import Path
import re
import stat
import struct
import subprocess
import sys
from uuid import UUID

CONFIG = Path("/etc/supabase-ha-device/config.json")
LOCK = Path("/var/lib/supabase-ha-device/hold.json")
PG = Path("/usr/lib/postgresql/17/bin")
MASKS = Path("/etc/systemd/system")
MACHINE = Path("/etc/machine-id")
BOOT = Path("/proc/sys/kernel/random/boot_id")
# Linux UAPI x86_64 and arm64. linux/btrfs.h and linux/fs.h
GET_SUBVOL_INFO = 0x81F8943C
SUBVOL_GETFLAGS = 0x80089419
FS_GETFLAGS = 0x80086601
SEGMENT = 16 << 20


def require(ok):
    if not ok:
        raise ValueError("unverified evidence")


def unique(items):
    require(len(items) == len(dict(items)))
    return dict(items)


def decode(raw):
    require(0 < len(raw) <= 16384)
    return json.loads(raw.decode("utf-8"), object_pairs_hook=unique)


def protected(path, locked=False):
    for parent in path.parents:
        s = parent.lstat()
        require(stat.S_ISDIR(s.st_mode) and s.st_uid == 0 and not s.st_mode & 0o022)
    fd = os.open(path, os.O_RDONLY | os.O_NOFOLLOW | os.O_NONBLOCK)
    with os.fdopen(fd, "rb") as src:
        s = os.fstat(fd)
        require(stat.S_ISREG(s.st_mode) and s.st_uid == 0 and s.st_nlink == 1
                and stat.S_IMODE(s.st_mode) in (0o640, 0o440))
        if locked:
            # A supervisor-owned immutable interlock, not an observation log.
            require(struct.unpack("<Q", fcntl.ioctl(fd, FS_GETFLAGS, bytes(8)))[0] & 16)
        return decode(src.read(16385)), (s.st_dev, s.st_ino, s.st_ctime_ns)


def command(*args):
    p = subprocess.run(args, stdin=subprocess.DEVNULL, capture_output=True,
                       timeout=1.4, check=False, env={"LC_ALL": "C", "PATH": "/usr/bin:/bin"})
    return checked_output(args[0], p)


def checked_output(exe, p):
    require(len(p.stdout) <= 65536)
    text = p.stdout.decode("ascii")
    if exe == PG / "pg_waldump":
        # PG17 reports the zero-filled tail as an error even with --stats.
        # Accept just that diagnostic, at exactly the reported end pointer.
        error = re.fullmatch(r"pg_waldump: error: error in WAL record at [0-9A-F]+/[0-9A-F]+: "
                             r"invalid record length at ([0-9A-F]+/[0-9A-F]+): "
                             r"expected at least 24, got 0\n", p.stderr.decode("ascii"))
        require(p.returncode == 1 and error and text.splitlines()[0].endswith(" and " + error[1] + ":"))
    else:
        require(p.returncode == 0 and not p.stderr)
    return text


def volume(path, expected):
    # Match the actual subvolume, not a snapshot, symlink, or read-only bind.
    require(path.resolve(strict=True) == path)
    fd = os.open(path, os.O_DIRECTORY | os.O_NOFOLLOW)
    try:
        require(os.fstat(fd).st_ino == 256)
        info = fcntl.ioctl(fd, GET_SUBVOL_INFO, bytes(504))
        flags = fcntl.ioctl(fd, SUBVOL_GETFLAGS, bytes(8))
        require(struct.unpack("<Q", flags)[0] & 2)
        require(str(UUID(bytes=info[296:312])) == expected and any(info[296:312]))
        return struct.unpack_from("<Q", info, 280)[0]
    finally:
        os.close(fd)


def stopped(guest):
    unit = "supabase-kvm-" + guest + ".service"
    mask = MASKS / unit
    s = mask.lstat()
    require(s.st_uid == 0 and stat.S_ISLNK(s.st_mode) and os.readlink(mask) == "/dev/null")
    expected = {"Id": unit, "LoadState": "masked", "ActiveState": "inactive",
                "SubState": "dead", "MainPID": "0", "UnitFileState": "masked",
                "NeedDaemonReload": "no"}
    raw = command("/usr/bin/systemctl", "--system", "show", "--no-pager",
                  "--property=" + ",".join(expected), unit)
    require(unique([line.split("=", 1) for line in raw.splitlines()]) == expected)
    return (s.st_dev, s.st_ino, s.st_ctime_ns)


def inspect(target, data):
    # This lock is owned and enforced by the exclusive lifecycle manager.
    # It must remain present across host restarts and cannot be reused.
    hold, identity = protected(LOCK, True)
    require(set(hold) == {"Target", "Acquisition"} and hold["Target"] == target)
    require(re.fullmatch("[0-9a-f]{64}", hold["Acquisition"]) and int(hold["Acquisition"], 16))
    host, guest = target["Host"].split("/")
    require(host == MACHINE.read_text().strip() and re.fullmatch("[0-9a-f]{32}", host))
    require(str(UUID(guest)) == guest and UUID(guest).int)
    mask = stopped(guest)
    generation = volume(data, target["Volume"])
    require((hold, identity) == protected(LOCK, True))
    props = [hold, identity, mask, generation, BOOT.read_text().strip()]
    return hashlib.sha256(json.dumps(props, sort_keys=True).encode()).hexdigest()


def lsn(s):
    require(re.fullmatch("[0-9A-F]{1,8}/[0-9A-F]{1,8}", s))
    hi, lo = s.split("/")
    return int(hi, 16) << 32 | int(lo, 16)


def check_tail(wal, timeline, end):
    # Do not accept pg_waldump's last *readable* record when later bytes
    # could contain durable commits. Restrict this backend to zero-filled
    # tails. Recycled segments, torn writes and segment boundaries fail shut.
    offset = end % SEGMENT
    require(offset != 0 and end % 8 == 0)
    name = f"{timeline:08X}{end >> 32:08X}{(end & 0xffffffff) // SEGMENT:08X}"
    found = False
    for entry in wal.iterdir():
        if not re.match("[0-9A-F]{24}", entry.name):
            continue
        require(re.fullmatch("[0-9A-F]{24}", entry.name) and not entry.is_symlink())
        require(entry.is_file() and entry.stat().st_dev == wal.stat().st_dev)
        if entry.name < name:
            continue
        require(entry.name[:8] == name[:8] and entry.stat().st_size == SEGMENT)
        with entry.open("rb") as f:
            if entry.name == name:
                found = True
                f.seek(offset)
            while chunk := f.read(262144):
                require(chunk.count(0) == len(chunk))
    require(found)


def final_wal(data, previous):
    wal = data / "pg_wal"
    for p in (data / "global", data / "global/pg_control", wal, data / "PG_VERSION"):
        require(p.resolve(strict=True) == p and p.stat().st_dev == data.stat().st_dev)
    require((data / "PG_VERSION").read_bytes() == b"17\n")
    ctl = unique([line.split(":", 1) for line in command(PG / "pg_controldata", data).splitlines()])
    timeline = previous["Timeline"]
    require(ctl["pg_control version number"].strip() == "1700"
            and ctl["Database system identifier"].strip() == previous["SystemID"]
            and ctl["Database cluster state"].strip() in ("in production", "shut down")
            and int(ctl["Latest checkpoint's TimeLineID"]) == timeline
            and int(ctl["Bytes per WAL segment"]) == SEGMENT)
    start = ctl["Latest checkpoint location"].strip()
    require(lsn(start) > 0)
    raw = command(PG / "pg_waldump", "--path", wal, "--timeline", str(timeline),
                  "--start", start, "--stats")
    match = re.fullmatch(r"WAL statistics between (\w+/\w+) and (\w+/\w+):", raw.splitlines()[0])
    require(match and lsn(match[1]) == lsn(start))
    end = lsn(match[2])
    require(end > lsn(start))
    check_tail(wal, timeline, end)
    return end


def handle(action, q):
    cfg, _ = protected(CONFIG)
    require(set(cfg) == {"Target", "Data"} and set(q) == {"Nonce", "Target", "HoldID"})
    target = cfg["Target"]
    require(target == q["Target"] and type(q["Nonce"]) is str and q["Nonce"])
    data = Path(cfg["Data"])
    require(data.is_absolute() and data != Path("/"))
    token = inspect(target, data)
    result = {"Target": target, "HoldID": token}
    if action == "power-state":
        require(q["HoldID"] == "")
        result.update(Off=True, RestartBlocked=True, VolumeFenced=True)
    else:
        require(action == "final-wal" and token == q["HoldID"])
        end = final_wal(data, target["Previous"])
        require(token == inspect(target, data))
        result.update(Timeline=target["Previous"]["Timeline"], LSN=end)
    return {"Nonce": q["Nonce"], "Result": result}


if __name__ == "__main__":
    try:
        require(sys.platform == "linux" and len(sys.argv) == 2 and os.geteuid() != 0)
        print(json.dumps(handle(sys.argv[1], decode(sys.stdin.buffer.read(16385)))))
    except Exception:
        sys.exit(1)
