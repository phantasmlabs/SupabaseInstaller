#!/usr/bin/python3 -I
"""Offline, isolated reconstruction from a local recovery point and pinned images."""
import argparse
import base64
import hashlib
import hmac
import json
import os
from pathlib import Path
import re
import shutil
import sqlite3
import stat
import subprocess
import sys
import tempfile

FORMAT = "sbi-region-v1"
IMAGE = re.compile(r"sha256:[a-f0-9]{64}")
ID = re.compile(r"[a-zA-Z0-9_-]{1,128}")
FILES = ("manifest.json", "database.tar.gz.enc", "local.tar.gz.enc")
ENV = {"PATH": "/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin",
       "DOCKER_HOST": "unix:///var/run/docker.sock"}


def require(ok, message="invalid regional package"):
    if not ok:
        raise ValueError(message)


def private_dir(path):
    st = path.lstat()
    require(path.is_absolute() and path.resolve(strict=True) == path and stat.S_ISDIR(st.st_mode)
            and st.st_uid == os.geteuid() and stat.S_IMODE(st.st_mode) == 0o700,
            "use absolute, non-linked, owner-only directories (0700)")


def new_target(path, source):
    private_dir(path.parent)
    require(path.name not in ("", ".", "..") and not os.path.lexists(path)
            and source not in path.parents and path != source, "target must be new and outside source")


def opened(path, private=False):
    require(path.is_absolute() and path.resolve(strict=True) == path, "invalid or linked input")
    fd = os.open(path, os.O_RDONLY | os.O_NOFOLLOW | os.O_NONBLOCK)
    f = os.fdopen(fd, "rb")
    st = os.fstat(fd)
    if not (stat.S_ISREG(st.st_mode) and st.st_nlink == 1 and st.st_size and st.st_uid == os.geteuid()
            and (stat.S_IMODE(st.st_mode) in (0o400, 0o600) if private else not st.st_mode & 0o022)):
        f.close()
        raise ValueError("unsafe file type, ownership or permissions")
    return f


def read(path, limit, private=False):
    with opened(path, private) as f:
        data = f.read(limit + 1)
    require(len(data) <= limit, "oversized input")
    return data


def mac_key(path, source):
    require(source not in path.parents, "the backup key must be separate")
    raw = read(path, 65, True)
    require(re.fullmatch(b"[0-9a-fA-F]{64}\n?", raw) and raw.strip() != b"0" * 64, "invalid backup key")
    return hmac.digest(bytes.fromhex(raw.decode("ascii")), FORMAT.encode(), "sha256")


def digest(path, copy=None):
    h = hashlib.sha256()
    with opened(path) as f:
        if copy is None:
            while data := f.read(1024 * 1024):
                h.update(data)
        else:
            with copy.open("xb") as out:
                while data := f.read(1024 * 1024):
                    h.update(data)
                    out.write(data)
                out.flush()
                os.fsync(out.fileno())
    return h.hexdigest()


def manager_format(path):
    # The Manager authenticates every frame independently at recovery time.
    with opened(path, True) as f:
        header = b"SBI-MANAGER-V1\n"
        require(f.read(len(header)) == header and len(f.read(16)) == 16, "invalid control-plane package")
        frames = 0
        while True:
            prefix = f.read(4)
            require(len(prefix) == 4)
            n = int.from_bytes(prefix, "big")
            require(n <= 1048576 and len(f.read(n + 28)) == n + 28)
            if n == 0:
                require(frames > 0 and not f.read(1))
                return
            frames += 1


def run(argv, env=ENV, stdin=None):
    try:
        result = subprocess.run(argv, env=env, input=stdin or b"", check=True, stdout=subprocess.PIPE,
                                stderr=subprocess.DEVNULL, timeout=7300)
    except (subprocess.CalledProcessError, subprocess.TimeoutExpired, OSError):
        raise ValueError(f"{Path(argv[0]).name} {argv[1]} failed, inspect isolated destination") from None
    return result.stdout


def provisioner(binary, command, root, key, point, target):
    env = dict(ENV, DATABASE_BACKUP_ROOT=str(root), DATABASE_BACKUP_KEY_FILE=str(key))
    return json.loads(run([str(binary), command, "--id", point, "--target", str(target)], env))


def payloads(root, point, manager, assets=False):
    expected = {"archives", "images.tar", "provisioner"}
    if assets:
        require(manager)
        expected.add("project-assets.enc")
    if manager:
        expected.update(("manager", "manager.bundle"))
    require({p.name for p in root.iterdir()} == expected | {"region.json", "region.mac"})
    private_dir(root / "archives")
    require([p.name for p in (root / "archives").iterdir()] == [point])
    folder = root / "archives" / point
    private_dir(folder)
    require({p.name for p in folder.iterdir()} == set(FILES))
    return sorted((expected - {"archives"}) | {f"archives/{point}/{name}" for name in FILES})


def validate_metadata(doc):
    b = doc["backup"]
    require(doc["format"] == FORMAT and type(doc["manager"]) is bool and
            ID.fullmatch(b["backupId"]) and ID.fullmatch(b["projectId"]) and b["scope"] == "local"
            and b["format"] == "postgres17-base-v1" and type(b["revision"]) is int and b["revision"] > 0,
            "a verified local PostgreSQL 17 recovery point is required")
    images = doc["images"]
    require(isinstance(images, list) and 1 <= len(images) <= 128 and images == sorted(set(images))
            and all(IMAGE.fullmatch(i) for i in images) and b["imageId"] in images, "invalid image inventory")


def check_images(images):
    for image in images:
        actual = run(["docker", "image", "inspect", "--format", "{{.Id}}", image])
        require(actual.decode().strip() == image, "image identity mismatch")


def encoded(doc):
    return json.dumps(doc, sort_keys=True, separators=(",", ":"), allow_nan=False).encode()


def pack(args):
    root = args.target
    private_dir(args.repository)
    new_target(root, args.repository)
    require(ID.fullmatch(args.id) and bool(args.manager) == bool(args.manager_bundle),
            "check backup ID and supply both manager options together")
    key = mac_key(args.key_file, args.repository)
    for executable in [args.provisioner, *([args.manager] if args.manager else [])]:
        require(executable != args.key_file and os.access(executable, os.X_OK), "use a trusted executable")
    assets = getattr(args, "project_assets", None)
    if assets:
        require(args.manager and assets not in (args.key_file, args.manager_bundle))
        with opened(assets, True) as f:
            require(28 < os.fstat(f.fileno()).st_size <= 16 << 20)
    if args.manager:
        manager_format(args.manager_bundle)
    root.mkdir(mode=0o700)
    try:
        digest(args.provisioner, root / "provisioner")
        (root / "provisioner").chmod(0o700)
        result = provisioner(root / "provisioner", "export-backup", args.repository, args.key_file,
                             args.id, root / "archives")
        b = result["backup"]
        require(b["backupId"] == args.id and result["segments"] == 0)
        images = sorted(set([b["imageId"], *args.image_id]))
        doc = {"format": FORMAT, "backup": b, "images": images, "manager": bool(args.manager)}
        validate_metadata(doc)
        if args.manager:
            digest(args.manager, root / "manager")
            (root / "manager").chmod(0o700)
            digest(args.manager_bundle, root / "manager.bundle")
            manager_format(root / "manager.bundle")
        if assets:
            digest(assets, root / "project-assets.enc")
        check_images(images)
        run(["docker", "image", "save", "--output", str(root / "images.tar"), *images])
        (root / "images.tar").chmod(0o600)
        # A valid MAC is the commit marker. Interrupted packages cannot be opened.
        (root / "region.json").touch(mode=0o600, exist_ok=False)
        (root / "region.mac").touch(mode=0o600, exist_ok=False)
        doc["files"] = {p: digest(root / p) for p in payloads(root, args.id, doc["manager"], bool(assets))}
        raw = encoded(doc)
        require(len(raw) <= 32768, "oversized region manifest")
        for name, data in (("region.json", raw), ("region.mac", hmac.digest(key, raw, "sha256"))):
            with (root / name).open("wb") as out:
                out.write(data)
                out.flush()
                os.fsync(out.fileno())
        return report(doc, hashlib.sha256(raw).hexdigest(), "packed")
    except BaseException:
        shutil.rmtree(root)
        raise


def report(doc, pin, state):
    b = doc["backup"]
    return {"state": state, "projectAssets": "project-assets.enc" in doc["files"], "backupId": b["backupId"], "projectId": b["projectId"], "revision": b["revision"],
            "images": doc["images"], "manager": doc["manager"], "manifestSha256": pin}


def verified(args, copy=None):
    root = args.bundle
    private_dir(root)
    raw = read(root / "region.json", 32768)
    require(hmac.compare_digest(args.manifest_sha256, hashlib.sha256(raw).hexdigest()), "wrong pinned manifest")
    key = mac_key(args.key_file, root)
    require(hmac.compare_digest(read(root / "region.mac", 32), hmac.digest(key, raw, "sha256")),
            "regional package authentication failed")
    doc = json.loads(raw)
    require(encoded(doc) == raw)
    validate_metadata(doc)
    point = doc["backup"]["backupId"]
    names = payloads(root, point, doc["manager"], "project-assets.enc" in doc["files"])
    require(sorted(doc["files"]) == names)
    if copy:
        (copy / "archives").mkdir(mode=0o700)
        (copy / "archives" / point).mkdir(mode=0o700)
    for name in names:
        require(digest(root / name, copy / name if copy else None) == doc["files"][name],
                "regional payload digest mismatch")
    if doc["manager"]:
        manager_format((copy or root) / "manager.bundle")
    return doc


def match_manager(path, backup):
    # A genuine catalog from a different project, or one captured before
    # backup publication, must not be reported as matching this point.
    db = sqlite3.connect(path.as_uri() + "?mode=ro&immutable=1", uri=True)
    try:
        db.execute("PRAGMA trusted_schema=OFF")
        require(db.execute("SELECT isolated FROM region_recovery_isolation").fetchall() == [(1,)])
        rows = db.execute("""SELECT b.manifest_json, p.slug FROM database_backups b
            JOIN projects p ON p.id=b.project_id AND p.slug=b.slug AND p.config_revision=b.revision
            JOIN operations o ON o.id=b.operation_id AND o.type='BACKUP' AND o.status='SUCCEEDED'
            WHERE b.operation_id=? AND b.project_id=? AND b.revision=? AND b.scope='local'""",
                          (backup["backupId"], backup["projectId"], backup["revision"])).fetchall()
        require(len(rows) == 1, "no unique recovery point in catalog")
        catalog = json.loads(rows[0][0])
        require(catalog["slug"] == rows[0][1], "catalog slug mismatch")
        if catalog["slug"] != backup["slug"]:
            # The Agent signs the physical Compose name. Manager stores the public slug.
            node = db.execute("""SELECT d.node_id FROM project_deployments d JOIN projects p
                ON d.project_id=p.id WHERE p.id=? AND p.slug=? AND d.mode='standalone'
                AND d.node_id!='local' AND d.generation=1""",
                (backup["projectId"], catalog["slug"])).fetchall()
            require(len(node) == 1)
            name = "\0".join(("supabase-manager/v1", node[0][0], backup["projectId"], catalog["slug"]))
            require("remote-" + hashlib.sha256(name.encode()).hexdigest()[:32] == backup["slug"],
                    "wrong runtime Agent")
            catalog["slug"] = backup["slug"]
        require(catalog == backup,
                "catalog and backup do not match, keep the recovered Manager isolated")
    finally:
        db.close()


def extract_assets(args, stage, backup, control_key):
    path = getattr(args, "assets_key_file", None)
    require(path and args.bundle not in path.parents, "supply the independent project assets key")
    secret = read(path, 45, True).removesuffix(b"\n")
    decoded = base64.b64decode(secret, validate=True)
    require(len(decoded) == 32 and any(decoded) and not hmac.compare_digest(decoded, control_key)
            and not hmac.compare_digest(hmac.digest(decoded, FORMAT.encode(), "sha256"),
                                        mac_key(args.key_file, args.bundle)), "use independent keys")
    dest = stage / "project-assets"
    run([str(stage / "manager"), "restore-project-assets", backup["projectId"], backup["backupId"],
         str(stage / "project-assets.enc"), str(dest)], stdin=secret + b"\n")
    private_dir(dest)
    require({p.name for p in dest.iterdir()} ==
            {"backup.json", "cert.pem", "key.pem", "ingress.conf", "project-secrets.json"})
    for item in dest.iterdir():
        with opened(item, True) as f:
            require(os.fstat(f.fileno()).st_size > 0)
    return json.loads(read(dest / "backup.json", 65536, True))


def restore(args):
    new_target(args.target, args.bundle)
    combined = args.command == "restore-all"
    if combined:
        new_target(args.control_target, args.bundle)
        require(args.target != args.control_target, "use distinct database and Manager destinations")
    control = args.control_target if combined else args.target
    # Authenticate the private copy, then execute only from that copy, never
    # from an externally writable or replaceable backup mount.
    with tempfile.TemporaryDirectory(dir=args.target.parent, prefix=".region-") as tmp:
        stage = Path(tmp)
        doc = verified(args, stage)
        if args.command == "restore-manager" or combined:
            require(doc["manager"] and args.bundle not in args.control_key_file.parents)
            secret = read(args.control_key_file, 45, True).removesuffix(b"\n")
            decoded = base64.b64decode(secret, validate=True)
            require(len(decoded) == 32 and any(decoded) and not hmac.compare_digest(
                hmac.digest(decoded, FORMAT.encode(), "sha256"), mac_key(args.key_file, args.bundle)),
                "use an independent control-plane key")
            (stage / "manager").chmod(0o700)
            with_assets = combined and "project-assets.enc" in doc["files"]
            require(not getattr(args, "assets_key_file", None) or with_assets, "project assets not packaged")
            if with_assets:
                evidence = extract_assets(args, stage, doc["backup"], decoded)
                require(dict(evidence, slug=doc["backup"]["slug"]) == doc["backup"],
                        "project assets do not match recovery point")
            run([str(stage / "manager"), "restore-control-plane", str(stage / "manager.bundle"),
                 str(control)], stdin=secret + b"\n")
            private_dir(control)
            with opened(control / "manager.db", True):
                pass
            match_manager(control / "manager.db", doc["backup"])
            if with_assets:
                match_manager(control / "manager.db", evidence)
                shutil.copytree(stage / "project-assets", control / "project-assets")
            inv = json.loads(read(control / "inventory.json", 65536))
            require(inv["isolated"] is True)
            stats = {k: inv[k] for k in ("projects", "clusters", "nodes", "schemaVersion")}
            require(all(type(n) is int and n >= 0 for n in stats.values()))
            if not combined:
                return dict(report(doc, args.manifest_sha256, "manager-isolated"), inventory=stats)
        run(["docker", "image", "load", "--input", str(stage / "images.tar")])
        check_images(doc["images"])
        binary = stage / "provisioner"
        binary.chmod(0o700)
        status = provisioner(binary, "restore-point", stage / "archives", args.key_file,
                             doc["backup"]["backupId"], args.target)
        require(status["state"] == "stopped" and status["format"] == "isolated-postgres17-v1"
                and status["backup"] == doc["backup"] and status["target"] == str(args.target)
                and status["identity"]["legacyRolesVerified"] is True
                and status["identity"]["databaseJwtMatched"] is True
                and status["identity"]["asymmetricBundle"] in ("absent", "verified"),
                "unexpected recovery receipt, keep destination isolated")
        if combined:
            return dict(report(doc, args.manifest_sha256, "isolated"), inventory=stats,
                        controlTarget=str(control), recovery=status)
        return status


def main():
    os.umask(0o077)
    parser = argparse.ArgumentParser(description=__doc__, allow_abbrev=False)
    sub = parser.add_subparsers(dest="command", required=True)
    for cmd in ("pack", "verify", "restore", "restore-manager", "restore-all"):
        p = sub.add_parser(cmd, allow_abbrev=False)
        p.add_argument("--key-file", type=Path, required=True)
        if cmd == "pack":
            p.add_argument("--repository", type=Path, required=True)
            p.add_argument("--id", required=True)
            p.add_argument("--provisioner", type=Path, required=True)
            p.add_argument("--image-id", action="append", default=[])
            p.add_argument("--manager", type=Path)
            p.add_argument("--manager-bundle", type=Path)
            p.add_argument("--project-assets", type=Path)
        else:
            p.add_argument("--bundle", type=Path, required=True)
            p.add_argument("--manifest-sha256", required=True)
        if cmd == "restore-all":
            p.add_argument("--control-target", type=Path, required=True)
            p.add_argument("--assets-key-file", type=Path)
        if cmd in ("restore-manager", "restore-all"):
            p.add_argument("--control-key-file", type=Path, required=True)
        if cmd != "verify":
            p.add_argument("--target", type=Path, required=True)
    args = parser.parse_args()
    try:
        if args.command == "pack":
            result = pack(args)
        elif args.command == "verify":
            result = report(verified(args), args.manifest_sha256, "verified")
        else:
            result = restore(args)
        print(json.dumps(result, separators=(",", ":")))
    except ValueError as e:
        sys.exit("Regional operation rejected: " + str(e))
    except (KeyError, TypeError, OSError, sqlite3.Error):
        sys.exit("Regional operation failed. Check paths, file permissions and receipt format.")


if __name__ == "__main__":
    main()
