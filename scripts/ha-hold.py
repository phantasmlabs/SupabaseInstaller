#!/usr/bin/python3 -I
"""Local-only persistent isolation, for the exclusive KVM lifecycle supervisor."""
import ctypes
import fcntl
import grp
import hashlib
import json
import os
from pathlib import Path
import re
import secrets
import stat
import struct
import subprocess
import sys
from uuid import UUID

STATE = Path("/var/lib/supabase-ha-device")
CONFIG = Path("/etc/supabase-ha-device/config.json")
MACHINE = Path("/etc/machine-id")
SYSTEM = Path("/etc/systemd/system")
UNIT_DIR = Path("/usr/lib/systemd/system")
CGROUP = Path("/sys/fs/cgroup")
CTL = "/usr/bin/systemctl"
# Linux UAPI, x86_64 and arm64 only.
SUBVOL_INFO, GET_RO, SET_RO = 0x81F8943C, 0x80089419, 0x4008941A
GET_FLAGS, SET_FLAGS = 0x80086601, 0x40086602
READ_ONLY, IMMUTABLE = 2, 16


def require(ok):
    if not ok:
        raise ValueError("isolation unconfirmed")


def unique(pairs):
    require(len(dict(pairs)) == len(pairs))
    return dict(pairs)


def trusted_directory(path):
    for p in (path, *path.parents):
        st = p.lstat()
        require(stat.S_ISDIR(st.st_mode) and st.st_uid == 0 and not st.st_mode & 0o022)


def read_json(fd, group):
    st = os.fstat(fd)
    require(stat.S_ISREG(st.st_mode) and st.st_uid == 0 and st.st_gid == group
            and st.st_nlink == 1 and stat.S_IMODE(st.st_mode) in (0o440, 0o640))
    raw = os.pread(fd, 16385, 0)
    require(len(raw) == st.st_size <= 16384)
    return json.loads(raw.decode(), object_pairs_hook=unique)


def configuration(group):
    trusted_directory(CONFIG.parent)
    fd = os.open(CONFIG, os.O_RDONLY | os.O_NOFOLLOW | os.O_NONBLOCK)
    try:
        cfg = read_json(fd, group)
    finally:
        os.close(fd)
    require(set(cfg) == {"Target", "Data"})
    t = cfg["Target"]
    require(set(t) == {"Host", "Volume", "Previous"})
    host, guest = t["Host"].split("/")
    require(re.fullmatch("[0-9a-f]{32}", host) and MACHINE.read_text().strip() == host)
    for item in (guest, t["Volume"]):
        require(str(UUID(item)) == item and UUID(item).int)
    term = t["Previous"]
    require(set(term) == {"Scope", "SystemID", "Seat", "Cluster", "Revision", "Lease", "Timeline"})
    require(term["Seat"] in ("A", "B", "C") and re.fullmatch("sbi-ha-[0-9a-f]{32}", term["Scope"]))
    require(re.fullmatch("[1-9][0-9]{0,19}", term["SystemID"]) and int(term["SystemID"]) < 1 << 64)
    for field, bits in (("Cluster", 64), ("Revision", 63), ("Timeline", 32)):
        require(type(term[field]) is int and 0 < term[field] < 1 << bits)
    require(type(term["Lease"]) is int and term["Lease"] and -(1 << 63) <= term["Lease"] < 1 << 63)
    data = Path(cfg["Data"])
    require(data.is_absolute() and data != Path("/") and str(data.resolve(strict=True)) == cfg["Data"])
    trusted_directory(data.parent)
    return cfg


def digest(cfg):
    return hashlib.sha256(json.dumps(cfg, sort_keys=True, separators=(",", ":")).encode()).hexdigest()


def systemctl(*args):
    return subprocess.run([CTL, "--system", "--no-pager", *args], check=True,
                          stdin=subprocess.DEVNULL, capture_output=True, timeout=120,
                          env={"LC_ALL": "C", "PATH": "/usr/bin:/bin"}).stdout.decode("ascii")


def empty_group(unit):
    # A masked unit can still have processes left behind after a stop timeout.
    require((CGROUP / "cgroup.controllers").is_file())
    path = CGROUP / "system.slice" / unit
    try:
        st = path.lstat()
    except FileNotFoundError:
        return True
    require(stat.S_ISDIR(st.st_mode))
    events = (path / "cgroup.events").read_text()
    return unique([line.split() for line in events.splitlines()])["populated"] == "0"


def unit_status(unit, resume):
    fields = ("Id", "LoadState", "ActiveState", "SubState", "MainPID", "NeedDaemonReload",
              "UnitFileState", "FragmentPath", "KillMode", "Delegate", "Slice")
    raw = systemctl("show", "--property=" + ",".join(fields), unit)
    s = unique([line.split("=", 1) for line in raw.splitlines()])
    require(s["Id"] == unit and s["NeedDaemonReload"] == "no")
    if s["LoadState"] == "masked":
        mask = SYSTEM / unit
        st = mask.lstat()
        require(resume and stat.S_ISLNK(st.st_mode) and st.st_uid == 0
                and os.readlink(mask) == "/dev/null" and s["UnitFileState"] == "masked")
        return (s["ActiveState"], s["SubState"], s["MainPID"]) == ("inactive", "dead", "0") and empty_group(unit)
    file = UNIT_DIR / unit
    st = file.lstat()
    require(s["LoadState"] == "loaded" and Path(s["FragmentPath"]).resolve(strict=True) == file
            and stat.S_ISREG(st.st_mode) and st.st_uid == 0 and not st.st_mode & 0o022
            and s["KillMode"] == "control-group" and s["Delegate"] == "no" and s["Slice"] == "system.slice"
            and not os.path.lexists(SYSTEM / unit))
    return False


def mask_and_stop(unit):
    if not unit_status(unit, True):
        systemctl("mask", "--now", unit)
    require(unit_status(unit, True))


def number(fd, op):
    return struct.unpack("<Q", fcntl.ioctl(fd, op, bytes(8)))[0]


def volume(fd, cfg):
    info = fcntl.ioctl(fd, SUBVOL_INFO, bytes(504))
    st = os.fstat(fd)
    live = os.stat(cfg["Data"], follow_symlinks=False)
    require(stat.S_ISDIR(live.st_mode) and st.st_ino == 256 and os.path.samestat(live, st)
            and str(UUID(bytes=info[296:312])) == cfg["Target"]["Volume"])
    return number(fd, GET_RO)


def sync_volume(fd):
    libc = ctypes.CDLL(None, use_errno=True)
    require(libc.syncfs(fd) == 0)


def seal_volume(fd, cfg):
    sync_volume(fd)
    flags = volume(fd, cfg)
    if not flags & READ_ONLY:
        fcntl.ioctl(fd, SET_RO, struct.pack("<Q", flags | READ_ONLY))
    sync_volume(fd)
    require(volume(fd, cfg) & READ_ONLY)


def exists(name):
    try:
        (STATE / name).lstat()
    except FileNotFoundError:
        return False
    return True


def record(directory, name, group, create=None, seal=False):
    # Never truncate or replace an existing intent or acquisition. Partial
    # writes block further work until the supervisor reconciles the host.
    flags = os.O_RDONLY if create is None else os.O_RDWR | os.O_CREAT | os.O_EXCL
    fd = os.open(name, flags | os.O_NOFOLLOW | os.O_NONBLOCK, 0o600, dir_fd=directory)
    try:
        if create is not None:
            raw = json.dumps(create, sort_keys=True).encode()
            os.fchown(fd, 0, group)
            require(os.write(fd, raw) == len(raw))
            os.fchmod(fd, 0o440)
            os.fsync(fd)
            os.fsync(directory)
        value = read_json(fd, group)
        if create is not None:
            require(value == create)
        if seal:
            if create is not None:
                flags = number(fd, GET_FLAGS)
                fcntl.ioctl(fd, SET_FLAGS, struct.pack("<Q", flags | IMMUTABLE))
                os.fsync(fd)
                os.fsync(directory)
            require(number(fd, GET_FLAGS) & IMMUTABLE)
        return value
    finally:
        os.close(fd)


def acquire(directory, fd, group, cfg):
    target = cfg["Target"]
    guest = target["Host"].split("/")[1]
    units = ("supabase-kvm-" + guest + ".service", "supabase-export-" + guest + ".service")
    resume = exists("intent.json")
    held = exists("hold.json")
    require(resume or not held)
    for unit in units:
        require(unit_status(unit, resume) or not held)
    volume(fd, cfg)
    intent = record(directory, "intent.json", 0, None if resume else {"Config": digest(cfg)})
    require(intent == {"Config": digest(cfg)})
    if not held:
        for unit in units:
            mask_and_stop(unit)
        # Make masks durable before marking the original volume read-only.
        masks = os.open(SYSTEM, os.O_DIRECTORY | os.O_NOFOLLOW)
        try:
            os.fsync(masks)
        finally:
            os.close(masks)
        seal_volume(fd, cfg)
    require(configuration(group) == cfg and all(unit_status(unit, True) for unit in units)
            and volume(fd, cfg) & READ_ONLY)
    hold = record(directory, "hold.json", group, None if held else
                  {"Target": target, "Acquisition": secrets.token_hex(32)}, seal=True)
    require(set(hold) == {"Target", "Acquisition"} and hold["Target"] == target
            and re.fullmatch("[0-9a-f]{64}", hold["Acquisition"]) and int(hold["Acquisition"], 16))


def main(args):
    require(os.geteuid() == 0 and sys.platform == "linux"
            and os.uname().machine in ("x86_64", "aarch64"))
    os.umask(0o077)
    trusted_directory(STATE)
    group = grp.getgrnam("supabase-ha-management").gr_gid
    require(STATE.stat().st_gid == group and stat.S_IMODE(STATE.stat().st_mode) == 0o750)
    directory = os.open(STATE, os.O_DIRECTORY | os.O_NOFOLLOW)
    try:
        fcntl.flock(directory, fcntl.LOCK_EX | fcntl.LOCK_NB)
        if args == ["allow"]:
            require(not exists("intent.json") and not exists("hold.json"))
            return
        cfg = configuration(group)
        if args == ["digest"]:
            print(digest(cfg))
            return
        require(args == ["acquire", digest(cfg)])
        trusted_directory(UNIT_DIR)
        trusted_directory(SYSTEM)
        fd = os.open(cfg["Data"], os.O_DIRECTORY | os.O_NOFOLLOW)
        try:
            acquire(directory, fd, group, cfg)
        finally:
            os.close(fd)
        print("ha-hold-v1-sealed")
    finally:
        os.close(directory)


if __name__ == "__main__":
    try:
        main(sys.argv[1:])
    except Exception:
        sys.exit("HA isolation unconfirmed; retain any existing fence and reconcile locally")
