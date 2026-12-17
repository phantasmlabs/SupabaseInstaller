"""Install writer-bound workloads independently of the Agent container."""
import argparse
import fcntl
import os
from pathlib import Path
import re
import shutil
import stat
import subprocess
import sys
import tempfile

SOURCE = Path(__file__).resolve().parents[1]
CONFIG = Path("/etc/supabase")
BASE = Path("/opt/supabase-ha-workloads")
UNITS = Path("/etc/systemd/system")
MARK = b"# Managed by install-supabase-node.sh workloads\n"


def require(ok, message):
    if not ok:
        raise ValueError(message)


def safe(path, directory=False):
    st = path.lstat()
    valid = stat.S_ISDIR(st.st_mode) if directory else stat.S_ISREG(st.st_mode) and st.st_nlink == 1
    require(valid and path.resolve(strict=True) == path and st.st_uid == os.geteuid()
            and not st.st_mode & 0o022, f"unsafe path {path}")


def singleton_args():
    path = CONFIG / "ha-singleton.conf"
    safe(path)
    values = {}
    for line in path.read_text().splitlines():
        if not line.strip() or line.startswith("#"):
            continue
        key, sep, value = line.partition("=")
        require(sep and key not in values and re.fullmatch(r"[a-zA-Z0-9._:=-]*", value),
                "invalid or duplicate singleton setting")
        values[key] = value
    fields = {"BRIDGE": "bridge", "RELAY_IMAGE": "relay-image", "TASK_IMAGE": "task-image",
              "PG_NAME": "pg-name", "S3_NAME": "s3-name", "JOB_NAME": "schedule"}
    require(set(values) == set(fields) | {"RUN_ARGUMENT"}, "check ha-singleton.conf keys")
    run = values["RUN_ARGUMENT"]
    require(not run or re.fullmatch(r"--run-id=[A-Za-z0-9][A-Za-z0-9._-]{0,95}", run),
            "invalid one-shot argument")
    args = ["--" + flag + "=" + values[key] for key, flag in fields.items()]
    for flag, name in (("env-file", "ha-task.env"), ("pg-ca", "pg-ca.crt"), ("scheduler-file", "ha-scheduler.json")):
        safe(CONFIG / name)
        args.extend(["--" + flag, str(CONFIG / name)])
    return args + ([run] if run else [])


def unit(name):
    return UNITS / f"supabase-ha-{name}.service"


def files(name):
    yield Path(f"scripts/run-ha-{name}.py")
    if name == "singleton":
        yield Path("deploy/ha-singleton/guard.py")
        yield Path("deploy/ha-singleton/relay.py")


def check(name):
    safe(CONFIG, True)
    if name == "singleton":
        args = singleton_args()
    else:
        path = CONFIG / "realtime.json"
        safe(path)
        args = ["--config", str(path)]
    for rel in files(name):
        compile((SOURCE / rel).read_bytes(), str(rel), "exec")
    subprocess.run([sys.executable, "-I", "-B", str(SOURCE / next(files(name))), "--check", *args], check=True)


def atomic(path, data, mode):
    with tempfile.NamedTemporaryFile(dir=path.parent, delete=False) as tmp:
        try:
            tmp.write(data)
            tmp.flush()
            os.fchmod(tmp.fileno(), mode)
            os.fsync(tmp.fileno())
            os.replace(tmp.name, path)
        finally:
            Path(tmp.name).unlink(missing_ok=True)


def manage(action, names):
    if action in ("check", "install"):
        for name in names:
            check(name)
        if action == "check":
            return
    safe(UNITS, True)
    units = [unit(name) for name in names]
    for path in units:
        if path.exists() or path.is_symlink():
            safe(path)
            require(path.read_bytes().startswith(MARK), f"unmanaged service {path}")
        else:
            require(action == "install", f"missing service {path}")
    def ctl(*args):
        subprocess.run(["systemctl", *args], check=True)
    if action == "status":
        ctl("show", "--property=Id,ActiveState,SubState,Result,ExecMainStatus,UnitFileState", *(u.name for u in units))
        return
    if action == "stop":
        ctl("disable", "--now", *(u.name for u in units))
        return
    updates = []
    for name, path in zip(names, units):
        for rel in files(name):
            dest = BASE / name / rel
            for parent in [BASE / name, *(BASE / name / p for p in reversed(rel.parents) if p != Path("."))]:
                parent.mkdir(mode=0o755, exist_ok=True)
                safe(parent, True)
            updates.append((dest, (SOURCE / rel).read_bytes(), 0o644))
        updates.append((path, MARK + (SOURCE / f"deploy/ha-{name}" / path.name).read_bytes(), 0o644))
    previous = {}
    for dest, _, _ in updates:
        if dest.exists() or dest.is_symlink():
            safe(dest)
            previous[dest] = (dest.read_bytes(), stat.S_IMODE(dest.stat().st_mode))
    existing = [u.name for u in units if u.exists()]
    if existing:
        ctl("stop", *existing)
    # Do not leave mixed generations or an enabled partial installation
    # after an interrupted write or a systemd failure. Do not replay a job
    # to recover an earlier service state.
    written = []
    enabling = False
    try:
        for dest, data, mode in updates:
            atomic(dest, data, mode)
            written.append(dest)
        ctl("daemon-reload")
        enabling = True
        ctl("enable", "--now", *(u.name for u in units))
    except (OSError, subprocess.CalledProcessError):
        if enabling:
            ctl("disable", "--now", *(u.name for u in units))
        for dest in reversed(written):
            if dest in previous:
                atomic(dest, *previous[dest])
            else:
                dest.unlink()
        ctl("daemon-reload")
        raise


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("action", choices=["install", "check", "stop", "status"])
    parser.add_argument("service", choices=["singleton", "realtime", "both"])
    args = parser.parse_args()
    os.umask(0o077)
    os.environ["PATH"] = "/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin"
    require(sys.platform == "linux" and os.geteuid() == 0 and sys.version_info >= (3, 10),
            "requires root on Linux and Python 3.10+")
    names = ["singleton", "realtime"] if args.service == "both" else [args.service]
    if args.action == "check":
        return manage(args.action, names)
    require(shutil.which("systemctl"), "requires systemd")
    BASE.mkdir(mode=0o755, exist_ok=True)
    safe(BASE, True)
    fd = os.open(BASE, os.O_RDONLY | os.O_DIRECTORY | os.O_NOFOLLOW)
    try:
        fcntl.flock(fd, fcntl.LOCK_EX | fcntl.LOCK_NB)
        manage(args.action, names)
    finally:
        os.close(fd)


if __name__ == "__main__":
    try:
        main()
    except (OSError, subprocess.CalledProcessError, ValueError) as exc:
        sys.exit(f"HA workload command failed: {exc}")
