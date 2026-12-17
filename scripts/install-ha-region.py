#!/usr/bin/env python3
"""Install the regional tools for one Linux role without granting traffic or cloud access."""
import argparse
import fcntl
import hashlib
import json
import os
import re
from pathlib import Path
import stat
import subprocess
import sys
import tempfile

ROOT = Path(__file__).resolve().parents[1]
LIB = Path("/usr/local/lib/supabase-ha")
UNITS = Path("/etc/systemd/system")
ROLES = {
    "site": ("check-ha-region", "ha-region-report", "ha-region-election", "ha-region-archive", "ha-cutover", "ha-migration-guard", "capture-local-point", "ha-object-history", "ha-isolated-apps", "ha-site", "ha-rebuild", "ha-region-control", "ha-region-cluster",
             "ha-region", "migrate-ha-storage", "migrate-ha-postgres"),
    "witness": ("check-ha-region", "ha-region-control"),
    "guard": ("check-ha-region", "ha-region-control", "ha-guard", "ha-region-apps", "migrate-ha-storage"),
}


def safe(directory):
    for p in (directory, *directory.parents):
        st = p.lstat()
        if not stat.S_ISDIR(st.st_mode) or st.st_uid not in (0, os.geteuid()) or (
                st.st_mode & 0o022 and not (st.st_uid == 0 and st.st_mode & stat.S_ISVTX)):
            raise ValueError(f"untrusted installation directory {p}")


def release(role, lib=LIB, units=UNITS):
    files = {}
    for name in ROLES[role]:
        path = ROOT / "scripts" / (name + ".py")
        raw = path.read_bytes()
        compile(raw, path.name, "exec")
        files[lib / path.name] = raw, 0o644 if name == "migrate-ha-postgres" else 0o755
    for family in {"site": ("region", "archive"), "guard": ("guard",), "witness": ()}[role]:
        for suffix in ("timer", "service"):
            name = "supabase-ha-" + family + "@." + suffix
            files[units / name] = (ROOT / "deploy/systemd" / name).read_bytes(), 0o644
    return files


def hashes(files):
    return {str(k): hashlib.sha256(v[0]).hexdigest() for k, v in files.items()}


def encoded(manifest):
    return (json.dumps(manifest, indent=2, sort_keys=True) + "\n").encode()


def install(role, lib, units):
    files = release(role, lib, units)
    safe(lib.parent)
    lib.mkdir(mode=0o755, exist_ok=True)
    safe(lib)
    fd = os.open(lib, os.O_NOFOLLOW | os.O_DIRECTORY)
    try:
        fcntl.flock(fd, fcntl.LOCK_EX | fcntl.LOCK_NB)
        for dest, (raw, mode) in files.items():
            safe(dest.parent)
            if os.path.lexists(dest):
                st = dest.lstat()
                if (st.st_mode != stat.S_IFREG | mode or st.st_uid != os.geteuid() or
                        st.st_nlink != 1 or dest.read_bytes() != raw):
                    raise ValueError(f"existing file differs, review the active deployment before upgrading: {dest}")
        for dest, (raw, mode) in files.items():
            if dest.exists():
                continue
            with tempfile.NamedTemporaryFile(dir=dest.parent) as out:
                out.write(raw)
                os.fchmod(out.fileno(), mode)
                out.flush()
                os.fsync(out.fileno())
                os.link(out.name, dest)
        os.fsync(fd)
        return hashes(files)
    finally:
        os.close(fd)


def require(ok, message):
    if not ok:
        raise ValueError(message)


def check_offline(root):
    require(root.is_absolute() and root != Path("/") and root.resolve(strict=True) == root,
            "use an absolute offline system root")
    safe(root)
    device = root.stat().st_dev
    require(os.path.ismount(root) and device != Path("/").stat().st_dev,
            "refusing the live system or an ordinary directory")
    # Reject bind mounts, aliases of a live installation and nested target mounts.
    number = f"{os.major(device)}:{os.minor(device)}"
    mounts = [line.split() for line in Path("/proc/self/mountinfo").read_text().splitlines()]
    matches = [row for row in mounts if row[2] == number]
    require(len(matches) == 1 and matches[0][3] == "/" and matches[0][4] == str(root),
            "mount a dedicated offline root filesystem exactly once")
    for base in (LIB, UNITS):
        target = root / base.relative_to("/")
        safe(target)
        require(target.stat().st_dev == device, "refusing a separate or live system mount")
    for proc in Path("/proc").glob("[0-9]*/root"):
        try:
            require(proc.stat().st_dev != device, "offline system is still in use")
        except FileNotFoundError:
            continue  # exited or kernel thread


def checked(path, mode):
    st = path.lstat()
    require(st.st_mode == (stat.S_IFREG | mode) and st.st_nlink == 1 and
            st.st_uid == os.geteuid(), f"unsafe managed file: {path}")
    return path.read_bytes()


def pin(raw, expected):
    require(hashlib.sha256(raw).hexdigest() == expected, "manifest SHA-256 mismatch")


def sync_dir(directory):
    fd = os.open(directory, os.O_NOFOLLOW | os.O_DIRECTORY)
    try:
        os.fsync(fd)
    finally:
        os.close(fd)


def replace(path, data, mode):
    if data is None:
        path.unlink()  # Only files introduced by this exact, verified upgrade.
    else:
        with tempfile.NamedTemporaryFile(dir=path.parent, delete=False) as tmp:
            tmp.write(data)
            os.fchmod(tmp.fileno(), mode)
            tmp.flush()
            os.fsync(tmp.fileno())
        os.replace(tmp.name, path)
    sync_dir(path.parent)


def read_previous(raw, digest, role, current):
    pin(raw, digest)

    def unique(pairs):
        require(len(pairs) == len(dict(pairs)), "duplicate manifest entry")
        return dict(pairs)

    previous = json.loads(raw, object_pairs_hook=unique)
    # A witness installation shares its scripts with site and guard. Do not
    # mistake a truncated manifest or a different role for this host.
    anchor = {"site": "ha-site", "guard": "ha-guard", "witness": "ha-region-control"}[role]
    require(isinstance(previous, dict) and str(LIB / (anchor + ".py")) in previous and
            previous.keys() <= current.keys() and
            all(isinstance(v, str) and re.fullmatch("[a-f0-9]{64}", v) for v in previous.values()),
            "wrong role or unsupported prior release manifest")
    return previous


def offline(role, action, root, release_sha, previous_raw=None, previous_sha=None):
    files = release(role)
    current = hashes(files)
    pin(encoded(current), release_sha)
    previous = current if action == "verify" else read_previous(previous_raw, previous_sha, role, current)
    check_offline(root)
    lib = root / LIB.relative_to("/")
    fd = os.open(lib, os.O_NOFOLLOW | os.O_DIRECTORY)
    try:
        fcntl.flock(fd, fcntl.LOCK_EX | fcntl.LOCK_NB)
        for other in ("ha-guard.py", "ha-site.py"):
            require(LIB / other in files or not os.path.lexists(lib / other),
                    "cannot change a different or co-located regional role")
        snapshot = lib / f".offline-{role}-{previous_sha}-{release_sha}"
        exists = action != "verify" and os.path.lexists(snapshot)
        if exists:
            safe(snapshot)
            require(stat.S_IMODE(snapshot.stat().st_mode) == 0o700 and
                    snapshot.stat().st_uid == os.geteuid(), "unsafe rollback snapshot")
            pin(checked(snapshot / "previous.json", 0o600), previous_sha)
        require(action != "rollback" or exists, "no rollback snapshot for this release pair")

        # No destination changes until the complete file set has been checked.
        observed, old = {}, {}
        for name, (_, mode) in files.items():
            path = root / name.relative_to("/")
            data = checked(path, mode) if os.path.lexists(path) else None
            actual = hashlib.sha256(data).hexdigest() if data is not None else None
            expected = previous.get(str(name))
            require(actual == expected or (exists and actual == current[str(name)]),
                    f"unexpected, missing or changed file: {name}")
            observed[name] = data
            if expected is not None:
                original = checked(snapshot / name.name, 0o600) if exists else data
                pin(original, expected)
                old[name] = original
        if action == "verify":
            return current
        if not exists:
            with tempfile.TemporaryDirectory(dir=lib, prefix=".preparing-") as tmp:
                stage = Path(tmp)
                replace(stage / "previous.json", previous_raw, 0o600)
                for name, raw in old.items():
                    replace(stage / name.name, raw, 0o600)
                os.rename(stage, snapshot)
                sync_dir(lib)

        # The durable snapshot permits retry or rollback after a power loss.
        # Mixed old/new states are acceptable only for the pinned release pair.
        for name, (raw, mode) in files.items():
            desired = old.get(name) if action == "rollback" else raw
            path = root / name.relative_to("/")
            if desired != observed[name]:
                data = checked(path, mode) if os.path.lexists(path) else None
                require(data == observed[name], f"managed file changed during update: {name}")
                replace(path, desired, mode)
        for name, (raw, mode) in files.items():
            path = root / name.relative_to("/")
            expected = old.get(name) if action == "rollback" else raw
            data = checked(path, mode) if os.path.lexists(path) else None
            require(data == expected, f"could not confirm {name}")
        return previous if action == "rollback" else current
    finally:
        os.close(fd)


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("role", choices=ROLES)
    parser.add_argument("--action", choices=("install", "manifest", "verify", "upgrade", "rollback"),
                        default="install")
    parser.add_argument("--offline-root", type=Path)
    parser.add_argument("--previous", type=Path)
    parser.add_argument("--previous-sha256")
    parser.add_argument("--release-sha256")
    args = parser.parse_args()
    change = args.action in ("upgrade", "rollback")
    mounted = change or args.action == "verify"
    if (mounted != bool(args.offline_root) or mounted != bool(args.release_sha256) or
            change != bool(args.previous) or change != bool(args.previous_sha256)):
        parser.error("offline operations require --offline-root and --release-sha256; "
                     "upgrade and rollback also require --previous and --previous-sha256")
    if args.action == "manifest":
        return hashes(release(args.role))
    if not sys.platform.startswith("linux") or os.geteuid() != 0 or sys.version_info < (3, 10):
        parser.error("requires Linux root and Python 3.10+")
    os.umask(0o022)
    if mounted:
        return offline(args.role, args.action, args.offline_root, args.release_sha256,
                       args.previous.read_bytes() if change else None, args.previous_sha256)
    result = install(args.role, LIB, UNITS)
    if args.role in ("site", "guard"):
        subprocess.run(["/usr/bin/systemctl", "daemon-reload"], check=True)
    return result


if __name__ == "__main__":
    try:
        sys.stdout.buffer.write(encoded(main()))
    except (OSError, ValueError, subprocess.CalledProcessError) as exc:
        sys.exit(f"Regional installation not confirmed. Keep the target offline if updating. {exc}")
