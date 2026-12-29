"""Verify systemd's private projection without treating an ACL mask as a group grant."""
import hmac
import os
from pathlib import Path
import stat
import struct
import subprocess

from compute import require

UNIT = "sbi-standard-manager.service"
DIRECTORY = Path("/run/credentials") / UNIT
CONFIG = Path("/etc/sbi-standard-manager")
DATABASE = Path("/var/lib/private/sbi-standard-manager/manager.db")
SERVICE_DB = Path("/var/lib/sbi-standard-manager/manager.db")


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


def _service():
    expected = dict(DynamicUser="yes",ActiveState="active",SubState="running",
                    StateDirectory=SERVICE_DB.parent.name,StateDirectoryMode="0700")
    output = subprocess.run(["/usr/bin/systemctl","show",UNIT,"--property="+",".join([*expected,"MainPID"])],
                            check=True,timeout=10,stdin=subprocess.DEVNULL,stdout=subprocess.PIPE,
                            stderr=subprocess.DEVNULL,env={"PATH":"/usr/bin:/bin","LC_ALL":"C"})
    props = dict(line.split("=",1) for line in output.stdout.decode().splitlines())
    pid = int(props.pop("MainPID"))
    require(pid>1 and props==expected,"unexpected DynamicUser Manager service")
    return Path("/proc")/str(pid)


def _open_catalog(proc, path, service_path, uid):
    """All four files must already be held by this Manager, including its WAL."""
    files = {}
    for suffix in ("","-wal","-shm",".worker.lock"):
        p = path.with_name(path.name+suffix)
        st = p.lstat()
        require(stat.S_ISREG(st.st_mode) and st.st_nlink==1 and stat.S_IMODE(st.st_mode)==0o600
                and st.st_uid==uid and os.path.samestat(st,service_path.with_name(p.name).lstat()),
                "unexpected Manager database, WAL or lease")
        files[suffix] = st.st_dev,st.st_ino
    require(len(set(files.values()))==4 and not os.path.lexists(path.with_name(path.name+"-journal")),
            "unexpected Manager journal")
    held = set()
    lease = False
    for fd in (proc/"fd").iterdir():
        try:
            info = fd.stat()
            key = info.st_dev,info.st_ino
            if key==files[".worker.lock"]:
                for line in (proc/"fdinfo"/fd.name).read_text().splitlines():
                    fields = line.split()
                    if (len(fields)==9 and fields[0]=="lock:" and fields[2:6]==["FLOCK","ADVISORY","WRITE",proc.name]
                            and fields[6].split(":")[-1]==str(info.st_ino) and fields[7:]==["0","EOF"]):
                        lease = True
            held.add(key)
        except FileNotFoundError:
            continue  # unrelated descriptors may close
    require(lease and held.issuperset(files.values()),"Manager does not hold this live WAL database and lease")
    return tuple(files.values())


def live_catalog(binding, token, master):
    """Root's narrow exception for a running standard Manager. Never change ownership."""
    require(os.geteuid()==0 and DATABASE.resolve(strict=True)==DATABASE and CONFIG.resolve(strict=True)==CONFIG
            and all(d.stat().st_uid==0 and not d.stat().st_mode&0o022
                    for d in (*DATABASE.parent.parents,CONFIG,*CONFIG.parents)),
            "unsafe standard Manager path")
    proc = _service()
    stamp = (proc/"stat").read_text().rsplit(")",1)[1].split()[19]
    uid = proc.stat().st_uid
    ids, = [line.split()[1:] for line in (proc/"status").read_text().splitlines() if line.startswith("Uid:")]
    directory = DATABASE.parent.lstat()
    require(uid>0 and ids==[str(uid)]*4 and uid==directory.st_uid and stat.S_ISDIR(directory.st_mode)
            and stat.S_IMODE(directory.st_mode)==0o700,"wrong Manager service or state owner")
    require(matches("binding",binding,proc=proc) and matches("token",token,proc=proc),
            "Manager credentials differ from the running service")
    env = (proc/"environ").read_bytes().split(b"\0")
    for name,value in ((b"MANAGER_DATABASE_PATH",os.fsencode(SERVICE_DB)),
                       (b"CLUSTER_PROJECT_BINDING_FILE",os.fsencode(DIRECTORY/"binding")),
                       (b"MASTER_ENCRYPTION_KEY",master)):
        actual, = [v.partition(b"=")[2] for v in env if v.startswith(name+b"=")]
        require(hmac.compare_digest(actual,value),"Manager database or credentials changed")
    files = _open_catalog(proc,DATABASE,proc/"root"/SERVICE_DB.relative_to("/"),uid)
    require(_manager()==proc and (proc/"stat").read_text().rsplit(")",1)[1].split()[19]==stamp,
            "Manager restarted while checking credentials")
    return proc.name,stamp,uid,directory.st_dev,directory.st_ino,files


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
