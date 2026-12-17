#!/usr/bin/env python3
"""Apply a Manager backup policy to a preconfigured, independent Linux backup host."""
import argparse
import fcntl
import json
import os
from pathlib import Path
import pwd
import re
import stat
import subprocess
import sys
import tempfile

ROOT = Path(__file__).resolve().parents[1]
CONFIG = Path("/etc/supabase-ha-backup")
UNITS = Path("/etc/systemd/system")
REPO = Path("/srv/supabase-ha-backups")
LIB = Path("/usr/local/lib/supabase-ha")


def require(condition, message):
    if not condition:
        raise ValueError(message)


def unique(items):
    require(len(dict(items)) == len(items), "duplicate policy field")
    return dict(items)


def validate(raw, server):
    p = json.loads(raw, object_pairs_hook=unique)
    require(isinstance(p, dict) and set(p) == {"serverId", "systemId", "timeUTC", "revision",
            "identity", "timerDropIn", "enabled"}, "unexpected policy fields")
    require(re.fullmatch("[a-f0-9]{32}", server) and p["serverId"] == server, "confirm server ID")
    system = p["systemId"]
    require(isinstance(system, str) and re.fullmatch("[1-9][0-9]{0,19}", system)
            and int(system) < 2**64 and p["identity"] == f"SYSTEM_ID={system}\n", "invalid system identity")
    require(type(p["revision"]) is int and 0 < p["revision"] < 2**53 and type(p["enabled"]) is bool,
            "use a saved policy")
    time = p["timeUTC"]
    require(isinstance(time, str) and re.fullmatch(r"([01]\d|2[0-3]):[0-5]\d", time, re.ASCII)
            and p["timerDropIn"] == f"[Timer]\nOnCalendar=\nOnCalendar=*-*-* {time}:00 UTC\n",
            "invalid schedule")
    return p


def safe(path, directory=False):
    st = path.lstat()
    kind = stat.S_ISDIR(st.st_mode) if directory else stat.S_ISREG(st.st_mode) and st.st_nlink == 1
    require(kind and path.resolve(strict=True) == path and st.st_uid == os.geteuid()
            and not st.st_mode & 0o022, f"unsafe managed path {path}")


def atomic(path, data, mode=0o644):
    safe(path.parent, True)
    if os.path.lexists(path):
        safe(path)
    with tempfile.NamedTemporaryFile(dir=path.parent, delete=False) as f:
        f.write(data)
        os.fchmod(f.fileno(), mode)
        f.flush()
        os.fsync(f.fileno())
    os.replace(f.name, path)
    fd = os.open(path.parent, os.O_DIRECTORY)
    try:
        os.fsync(fd)
    finally:
        os.close(fd)


def ctl(*args):
    subprocess.run(["/usr/bin/systemctl", *args], check=True, timeout=90)


def apply(policy, uid, run=ctl):
    server = policy["serverId"]
    directory = CONFIG / server
    safe(CONFIG, True)
    safe(directory, True)
    safe(UNITS, True)
    instance = f"supabase-ha-backup@{server}.timer"
    drop = UNITS / (instance + ".d")
    record = directory / "policy.json"
    if os.path.lexists(record):
        safe(record)
        old = validate(record.read_bytes(), server)
        require(old["systemId"] == policy["systemId"] and
                (old == policy or old["revision"] < policy["revision"]), "stale or conflicting policy")
    else:
        require(not os.path.lexists(drop / "override.conf"), "existing manual timer override")
    identity = directory / "identity"
    if os.path.lexists(identity):
        safe(identity)
        require(identity.read_text() == policy["identity"], "existing system ID differs")
    if policy["enabled"]:
        repo = REPO / server
        for path in (repo, repo / ".ha-repository", directory / "pg_service.conf"):
            st = path.lstat()
            expected = stat.S_IFDIR | 0o700 if path == repo else stat.S_IFREG | 0o600
            require(st.st_mode == expected and st.st_uid == uid and path.resolve(strict=True) == path and
                    (path == repo or st.st_nlink == 1), "check backup host credentials and repository")
        require((repo / ".ha-repository").read_text().strip() == server + "/" + policy["systemId"],
                "wrong repository marker")
    drop.mkdir(mode=0o755, exist_ok=True)
    safe(drop, True)
    if os.path.lexists(drop / "override.conf"):
        safe(drop / "override.conf")
    # Persist the revision before any service changes. Retrying this exact file is safe.
    atomic(record, json.dumps(policy, sort_keys=True).encode(), 0o600)
    run("disable", "--now", instance)
    atomic(identity, policy["identity"].encode())
    atomic(drop / "override.conf", policy["timerDropIn"].encode())
    run("daemon-reload")
    if policy["enabled"]:
        run("enable", "--now", instance)
        run("is-active", "--quiet", instance)


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("action", choices=("install", "apply"))
    parser.add_argument("--policy", type=Path)
    parser.add_argument("--server")
    args = parser.parse_args()
    require(os.geteuid() == 0 and sys.platform == "linux", "requires Linux root")
    os.umask(0o022)
    LIB.mkdir(mode=0o755, parents=True, exist_ok=True)
    safe(LIB, True)
    fd = os.open(LIB, os.O_DIRECTORY | os.O_NOFOLLOW)
    try:
        fcntl.flock(fd, fcntl.LOCK_EX | fcntl.LOCK_NB)
        if args.action == "install":
            require(not args.policy and not args.server, "apply policies separately")
            atomic(LIB / "migrate-ha-postgres.py", (ROOT / "scripts/migrate-ha-postgres.py").read_bytes())
            for ext in ("service", "timer"):
                name = "supabase-ha-backup@." + ext
                atomic(UNITS / name, (ROOT / "deploy/systemd" / name).read_bytes())
            ctl("daemon-reload")
            return
        require(args.policy and args.server and args.policy.stat().st_size <= 4096, "provide --server and --policy")
        policy = validate(args.policy.read_bytes(), args.server)
        apply(policy, pwd.getpwnam("supabase-backup").pw_uid)
        print(json.dumps({"serverId": args.server, "appliedRevision": policy["revision"], "enabled": policy["enabled"]}))
    finally:
        os.close(fd)


if __name__ == "__main__":
    try:
        main()
    except (ValueError, KeyError, OSError, subprocess.SubprocessError) as exc:
        sys.exit(f"Backup policy not confirmed. Check timer status and retry the same revision. {exc}")
