#!/usr/bin/env python3
"""Capture an offline PostgreSQL 17 migration candidate without starting the target."""
import argparse
import configparser
import contextlib
import fcntl
import sqlite3
import hashlib
import ipaddress
import json
import os
from pathlib import Path
import re
import shutil
import stat
import subprocess
import sys
import tarfile
import tempfile
import uuid
from datetime import datetime, timezone


class Blocked(Exception):
    pass


def require(value, reason):
    if not value:
        raise Blocked(reason)


def safe_file(path, private=True):
    st = path.lstat()
    require(path.is_absolute() and path.resolve(strict=True) == path and stat.S_ISREG(st.st_mode)
            and not st.st_mode & 0o022, "unsafe connection file")
    if private:
        require(st.st_uid == os.geteuid() and st.st_nlink == 1 and stat.S_IMODE(st.st_mode) == 0o600,
                "private connection files must be owned by caller and mode 0600")


def service(path, name):
    safe_file(path)
    require(path.stat().st_size < 65536 and re.fullmatch(r"[A-Za-z0-9_-]{1,63}", name),
            "invalid service alias")
    raw = path.read_text()
    # libpq and configparser must not interpret different sets of options.
    require(all(not line or line.startswith(("#", "[")) or re.fullmatch(r"[a-z]+=[!-~]+", line)
                for line in raw.splitlines()), "use a dedicated, unquoted libpq service file")
    p = configparser.ConfigParser(interpolation=None, delimiters=("=",))
    p.read_string(raw)
    require(p.sections() == [name] and not p.defaults(), "one dedicated PG service required")
    c = dict(p[name])
    require(set(c) == {"host", "hostaddr", "port", "user", "passfile", "sslmode", "sslrootcert"}
            and c["sslmode"] == "verify-full" and re.fullmatch("[A-Za-z0-9][A-Za-z0-9.-]{0,252}", c["host"])
            and re.fullmatch("[A-Za-z_][A-Za-z0-9_-]{0,62}", c["user"])
            and c["port"].isdecimal() and 1 <= int(c["port"]) <= 65535, "use one TLS-verified PostgreSQL source")
    remote = ipaddress.ip_address(c["hostaddr"])
    require(not remote.is_unspecified and not remote.is_multicast, "select one source address")
    safe_file(Path(c["passfile"]))
    safe_file(Path(c["sslrootcert"]), private=False)
    return hashlib.sha256(raw.encode()).hexdigest()


def unpack(archive, dest):
    # In plain format pg_basebackup can follow tablespace paths on this host.
    # Accept only a plain two-archive stream and materialize regular files ourselves.
    dest.mkdir(mode=0o700, exist_ok=True)
    with tarfile.open(archive, "r|") as tar:
        for member in tar:
            name = member.name.removeprefix("./").rstrip("/")
            if name in ("", ".") and member.isdir():
                continue
            require(not member.name.startswith("/") and all(p not in ("", ".", "..") for p in name.split("/"))
                    and (member.isfile() or member.isdir()) and not member.issparse(), "unsafe archive member")
            target = dest / name
            if member.isdir():
                target.mkdir(mode=0o700, parents=True, exist_ok=True)
            else:
                target.parent.mkdir(mode=0o700, parents=True, exist_ok=True)
                with tar.extractfile(member) as source, target.open("xb") as out:
                    shutil.copyfileobj(source, out, 1 << 20)
                    require(out.tell() == member.size, "truncated archive")
                    out.flush()
                    os.fsync(out.fileno())


def invoke(cmd, env, timeout):
    result = subprocess.run(cmd, stdin=subprocess.DEVNULL, stdout=subprocess.PIPE, stderr=subprocess.DEVNULL,
                            timeout=timeout, check=True, env=env)
    return result.stdout.decode("ascii")


def sync_dir(directory):
    fd = os.open(directory, os.O_DIRECTORY | os.O_NOFOLLOW)
    try:
        os.fsync(fd)
    finally:
        os.close(fd)


def capture(opts, call=invoke):
    require(re.fullmatch("[a-zA-Z0-9_-]{1,128}", opts.project_id), "invalid project ID")
    binding = {"projectId": opts.project_id, "direction": opts.direction, "systemId": opts.system_id}
    if not opts.storage_state:
        return copy_database(opts, call, binding)
    directory = opts.storage_state
    require(directory.is_absolute() and directory.resolve(strict=True) == directory
            and directory.stat().st_uid == os.geteuid() and stat.S_IMODE(directory.stat().st_mode) == 0o700
            and directory != opts.output and directory not in opts.output.parents, "invalid Storage state directory")
    fd = os.open(directory, os.O_DIRECTORY | os.O_NOFOLLOW)
    try:
        fcntl.flock(fd, fcntl.LOCK_EX | fcntl.LOCK_NB)
        path = directory / "storage.sqlite"
        safe_file(path)
        with contextlib.closing(sqlite3.connect(path.as_uri() + "?mode=ro", uri=True)) as db:
            row = db.execute("SELECT meta FROM migration WHERE id=1").fetchone()
            require(row, "missing storage checkpoint")
            state = json.loads(row[0])
        require(state.get("phase") == "sealed" and "intent" not in state
                and all(state.get(k) == v for k, v in binding.items())
                and all(re.fullmatch("[a-f0-9]{64}", state[k]) for k in ("seal", "plan")),
                "Storage must be sealed for this migration")
        binding.update(storageSeal=state["seal"], storagePlan=state["plan"])
        return copy_database(opts, call, binding)
    finally:
        os.close(fd)


def copy_database(opts, call, binding):
    require(opts.writers_drained and opts.target_isolated, "drain source writers and isolate the destination")
    return _physical_copy(opts, call, binding, "migration.json")


def online_backup(opts, call=invoke):
    """Produce a database-only point. Never issue migration or Storage credentials."""
    require(re.fullmatch("[a-zA-Z0-9_-]{1,128}", opts.project_id), "invalid project ID")
    require(not opts.storage_state and not opts.direction and not opts.writers_drained and not opts.target_isolated,
            "online backup cannot be combined with migration options")
    repo = opts.output
    require(repo.is_absolute() and repo.resolve(strict=True) == repo and repo.is_dir()
            and repo.stat().st_uid == os.geteuid() and stat.S_IMODE(repo.stat().st_mode) == 0o700,
            "use an existing private 0700 repository")
    fd = os.open(repo, os.O_DIRECTORY | os.O_NOFOLLOW)
    try:
        fcntl.flock(fd, fcntl.LOCK_EX | fcntl.LOCK_NB)
        marker = repo / ".ha-repository"
        safe_file(marker)
        require(marker.read_text().strip() == opts.project_id + "/" + opts.system_id,
                "repository project or database identity mismatch")
        name = datetime.now(timezone.utc).strftime("%Y%m%dT%H%M%SZ-") + uuid.uuid4().hex
        target = argparse.Namespace(**vars(opts))
        target.output = repo / name
        return _physical_copy(target, call, {"projectId": opts.project_id, "systemId": opts.system_id,
                                            "backupId": name}, "backup.json")
    finally:
        os.close(fd)


def _physical_copy(opts, call, binding, receipt_name):
    require(re.fullmatch(r"[1-9][0-9]{0,19}", opts.system_id) and int(opts.system_id) < 1 << 64,
            "pin the source PostgreSQL system identifier")
    require(opts.bin_dir.is_absolute() and opts.bin_dir.is_dir(), "PostgreSQL 17 binary directory required")
    pin = service(opts.service_file, opts.service)
    dest = opts.output
    require(dest.is_absolute() and dest.parent.resolve(strict=True) == dest.parent and dest.name not in ("", "..")
            and dest.parent.stat().st_uid == os.geteuid() and stat.S_IMODE(dest.parent.stat().st_mode) == 0o700,
            "output must be a new directory under a private 0700 parent")
    env = {"PATH": str(opts.bin_dir) + ":/usr/bin:/bin", "LC_ALL": "C", "PGCONNECT_TIMEOUT": "10",
           "PGSERVICEFILE": str(opts.service_file), "PGSERVICE": opts.service}
    tools = {}
    for tool in ("pg_basebackup", "pg_verifybackup", "pg_controldata", "pg_waldump"):
        tools[tool] = str(opts.bin_dir / tool)
        version = call([tools[tool], "--version"], env, 10)
        require(re.match(re.escape(tool) + r" \(PostgreSQL\) 17(?:\.|\s)", version), "all utilities must be PostgreSQL 17")
    dest.mkdir(mode=0o700)
    with tempfile.TemporaryDirectory(prefix=".isolated-", dir=dest) as tmp:
        stage = Path(tmp)
        archives = stage / "archives"
        data = stage / "pgdata"
        call([tools["pg_basebackup"], "--no-password", "--dbname=service=" + opts.service,
              "--pgdata=" + str(archives), "--format=tar", "--wal-method=stream", "--manifest-checksums=SHA256"],
             env, 24 * 3600)
        require(service(opts.service_file, opts.service) == pin, "source service changed")
        require({p.name for p in archives.iterdir()} == {"base.tar", "pg_wal.tar", "backup_manifest"}
                and all(stat.S_ISREG(p.lstat().st_mode) for p in archives.iterdir()),
                "expected standard PG17 stream without external tablespaces")
        unpack(archives / "base.tar", data)
        unpack(archives / "pg_wal.tar", data / "pg_wal")
        require((data / "PG_VERSION").read_text().strip() == "17" and (data / "backup_label").is_file()
                and not any((data / f).exists() for f in
                            ("standby.signal", "recovery.signal", "postmaster.pid", "backup_manifest"))
                and not any((data / "pg_tblspc").iterdir()), "unsupported clone layout")
        manifest = data / "backup_manifest"
        os.rename(archives / "backup_manifest", manifest)
        control = call([tools["pg_controldata"], str(data)], env, 60)
        require(re.findall(r"^Database system identifier:\s+(\d+)$", control, re.M) == [opts.system_id],
                "database identity mismatch")
        call([tools["pg_verifybackup"], "--exit-on-error", str(data)], env, 24 * 3600)
        sha = hashlib.sha256()
        with manifest.open("rb") as f:
            while block := f.read(1 << 20):
                sha.update(block)
        receipt = {"phase": "database-backup" if receipt_name == "backup.json" else "isolated", **binding,
                   "sourceServiceSHA256": pin, "manifestSHA256": sha.hexdigest(), "pgMajor": 17}
        for root, _, _ in os.walk(data, topdown=False):
            sync_dir(root)
        os.rename(data, dest / "pgdata")
        sync_dir(dest)
        with (stage / receipt_name).open("x") as f:
            json.dump(receipt, f, sort_keys=True)
            f.flush()
            os.fsync(f.fileno())
        os.rename(stage / receipt_name, dest / receipt_name)
        sync_dir(dest)
        sync_dir(dest.parent)
    return receipt


def main():
    p = argparse.ArgumentParser(description=__doc__)
    mode = p.add_mutually_exclusive_group(required=True)
    mode.add_argument("--direction", choices=("to-cluster", "to-standalone"))
    mode.add_argument("--online-backup", action="store_true", help="write a PG-only point into a pinned repository")
    p.add_argument("--system-id", required=True)
    p.add_argument("--project-id", required=True)
    p.add_argument("--storage-state", type=Path)
    p.add_argument("--service-file", type=Path, required=True)
    p.add_argument("--service", required=True)
    p.add_argument("--bin-dir", type=Path, required=True)
    p.add_argument("--output", type=Path, required=True)
    p.add_argument("--writers-drained", action="store_true")
    p.add_argument("--target-isolated", action="store_true")
    os.umask(0o077)
    args = p.parse_args()
    print(json.dumps(online_backup(args) if args.online_backup else capture(args), sort_keys=True))


if __name__ == "__main__":
    try:
        main()
    except Blocked as exc:
        sys.exit(str(exc))
    except Exception:
        sys.exit("PostgreSQL copy interrupted. Keep the target isolated and retry in a new directory.")
