"""Verify systemd's private projection without treating an ACL mask as a group grant."""
import hmac
import os
from pathlib import Path
import stat
import struct
import subprocess

UNIT = "sbi-standard-manager.service"
DIRECTORY = Path("/run/credentials") / UNIT


def _expected_acl(uid, access):
    # Linux posix_acl_xattr_header v2 and exactly five little-endian entries.
    # The owning group has no rights. Only the named service user uses the mask.
    none = 0xffffffff
    entries = ((1, access, none), (2, access, uid), (4, 0, none), (16, access, none), (32, 0, none))
    return struct.pack("<I", 2) + b"".join(struct.pack("<HHI", *e) for e in entries)


def _manager():
    result = subprocess.run(["/usr/bin/systemctl", "show", UNIT, "--property=MainPID", "--value"],
                            check=True, timeout=10, stdin=subprocess.DEVNULL, stdout=subprocess.PIPE,
                            stderr=subprocess.DEVNULL, env={"PATH": "/usr/bin:/bin", "LC_ALL": "C"})
    pid = int(result.stdout)
    if pid <= 1:
        raise ValueError("inactive Manager")
    return Path("/proc") / str(pid)


def _mount(proc, dev):
    mounts = [line.split() for line in (proc / "mountinfo").read_text().splitlines()
              if line.split()[4] == str(DIRECTORY)]
    if len(mounts) != 1:
        return False
    row, = mounts
    return (row[2] == f"{os.major(dev)}:{os.minor(dev)}" and row[3] == "/" and
            row[row.index("-")+1] == "tmpfs" and
            {"ro", "nosuid", "nodev", "noexec"} <= set(row[5].split(",")))


def _restricted(fd, uid, access):
    info = os.fstat(fd)
    return (0 < uid < 0xffffffff and info.st_uid == info.st_gid == 0 and
            stat.S_IMODE(info.st_mode) == (access << 6 | access << 3) and
            os.fstatvfs(fd).f_flag & os.ST_RDONLY and
            os.getxattr(fd, "system.posix_acl_access") == _expected_acl(uid, access))


def matches(name, expected, *, proc=None):
    """Check the running process view, or also the host view when called by joint backup."""
    try:
        if name not in ("binding", "token"):
            return False
        visible = proc is None
        if visible:
            proc = _manager()
        uid = proc.stat().st_uid
        base = proc / "root" / DIRECTORY.relative_to("/")
        directory = os.open(base, os.O_RDONLY | os.O_DIRECTORY | os.O_NOFOLLOW)
        try:
            fd = os.open(name, os.O_RDONLY | os.O_NOFOLLOW | os.O_NONBLOCK, dir_fd=directory)
            with os.fdopen(fd, "rb") as f:
                info = os.fstat(fd)
                if not (stat.S_ISREG(info.st_mode) and info.st_nlink == 1 and info.st_size == len(expected)
                        and info.st_uid in (0, uid) and info.st_dev == os.fstat(directory).st_dev):
                    return False
                if info.st_mode & 0o077:
                    ids, = [s.split()[1:] for s in (proc / "status").read_text().splitlines() if s.startswith("Uid:")]
                    if not (ids == [str(uid)] * 4 and _manager() == proc and _mount(proc, info.st_dev)
                            and _restricted(directory, uid, 5) and _restricted(fd, uid, 4)):
                        return False
                    if visible and not _mount(Path("/proc/self"), info.st_dev):
                        return False
                if not hmac.compare_digest(f.read(len(expected)+1), expected):
                    return False
                if visible and not (os.path.samestat(os.fstat(directory), DIRECTORY.lstat()) and
                                    os.path.samestat(info, (DIRECTORY/name).lstat())):
                    return False
                return (os.path.samestat(os.fstat(directory), base.lstat()) and
                        os.path.samestat(info, (base/name).lstat()) and
                        (not info.st_mode & 0o077 or _manager() == proc))
        finally:
            os.close(directory)
    except (OSError, ValueError, IndexError, subprocess.SubprocessError):
        return False
