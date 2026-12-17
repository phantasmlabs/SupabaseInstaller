#!/usr/bin/env python3
"""Build a pinned PG17 + S3 regional recovery set, or restore an isolated seed."""
import argparse
import hashlib
import importlib.util
import json
import os
from pathlib import Path
import re
import stat
import sys


def sibling(name):
    spec = importlib.util.spec_from_file_location(name, Path(__file__).with_name(name + ".py"))
    module = importlib.util.module_from_spec(spec)
    spec.loader.exec_module(module)
    return module


pg = sibling("migrate-ha-postgres")
storage = sibling("migrate-ha-storage")
region = sibling("ha-region")
require = region.require


def write(path, data):
    with path.open("xb") as f:
        f.write(data)
        f.flush()
        os.fsync(f.fileno())


def tree(source, dest=None):
    """Hash directories too, including required empty PostgreSQL directories."""
    region.private_dir(source)
    if dest:
        dest.mkdir(mode=0o700)
    result = {}
    for path in sorted(source.iterdir()):
        target = dest / path.name if dest else None
        mode = path.lstat().st_mode
        if stat.S_ISDIR(mode):
            result[path.name] = {"directory": tree(path, target)}
            continue
        require(stat.S_ISREG(mode) and path.stat().st_nlink == 1, "unexpected database entry")
        if path.stat().st_size:
            result[path.name] = region.digest(path, target)
        else:
            if target:
                write(target, b"")
            result[path.name] = hashlib.sha256(b"").hexdigest()
    if dest:
        pg.sync_dir(dest)
    return storage.digest(result)


def catalog(cfg, objects, system):
    with storage.frozen(cfg["service"]) as rows:
        require(rows[0] == system, "wrong catalog system")
        storage.verify_catalog(objects, rows[2])
        return storage.digest(rows)


def blob(key):
    return hashlib.sha256(key.encode()).hexdigest()


def pack(a, cfg):
    require(a.writers_drained and a.target_isolated, "drain all writers and isolate backup")
    region.new_target(a.bundle, a.service_file)
    src = storage.S3(cfg)
    a.bundle.mkdir(mode=0o700)
    files = a.bundle / "objects"
    files.mkdir(mode=0o700)
    objects = {}
    for key in src.keys():
        data, objects[key] = src.read(key)
        write(files / blob(key), data)
    pg.sync_dir(files)
    seal = catalog(cfg, objects, a.system_id)
    a.output = a.bundle / "database"
    db = pg.copy_database(a, pg.invoke, {"projectId": a.project_id, "systemId": a.system_id})
    require(storage.index(src) == objects and catalog(cfg, objects, a.system_id) == seal,
            "source objects or catalog changed")
    record = {"format": "ha-region-1", "database": db, "catalog": seal, "objects": objects,
              "tree": tree(a.output / "pgdata"), "tenant": cfg["tenant"],
              "source": storage.digest([cfg["endpoint"].rstrip("/").lower(), cfg["bucket"]])}
    raw = region.encoded(record)
    write(a.bundle / "manifest.json", raw)
    pg.sync_dir(a.bundle)
    return {"phase": "packed", "manifestSHA256": hashlib.sha256(raw).hexdigest(), "objects": len(objects)}


def restore(a, cfg):
    require(a.target_isolated, "isolate target first")
    region.private_dir(a.bundle)
    region.new_target(a.target, a.bundle)
    raw = region.read(a.bundle / "manifest.json", 128 << 20)
    require(hashlib.sha256(raw).hexdigest() == a.manifest_sha256, "untrusted regional manifest")
    doc = json.loads(raw, object_pairs_hook=storage.unique)
    db = doc["database"]
    require(doc["format"] == "ha-region-1" and db["pgMajor"] == 17 and db["phase"] == "isolated"
            and db["projectId"] == a.project_id and db["systemId"] == a.system_id
            and cfg["tenant"] == doc["tenant"], "recovery identity mismatch")
    require(doc["source"] != storage.digest([cfg["endpoint"].rstrip("/").lower(), cfg["bucket"]]),
            "use a separate object store")
    a.target.mkdir(mode=0o700)
    data = a.target / "pgdata"
    require(tree(a.bundle / "database" / "pgdata", data) == doc["tree"]
            and region.digest(data / "backup_manifest") == db["manifestSHA256"], "database copy mismatch")
    env = {"PATH": str(a.bin_dir) + ":/usr/bin:/bin", "LC_ALL": "C"}
    pg.invoke([str(a.bin_dir / "pg_verifybackup"), "--exit-on-error", str(data)], env, 86400)
    control = pg.invoke([str(a.bin_dir / "pg_controldata"), str(data)], env, 60)
    require(re.findall(r"^Database system identifier:\s+(\d+)$", control, re.M) == [a.system_id],
            "unexpected database identity")
    files = a.bundle / "objects"
    region.private_dir(files)
    objects = doc["objects"]
    require({f.name for f in files.iterdir()} == {blob(k) for k in objects}, "object set mismatch")

    def checked(key):
        path = files / blob(storage.check_key(key))
        require(stat.S_ISREG(path.lstat().st_mode) and path.stat().st_nlink == 1, "invalid object file")
        body = region.read(path, storage.MAX_BYTES) if path.stat().st_size else b""
        require(storage.describe(body, objects[key]["headers"]) == objects[key], "object digest mismatch")
        return body

    for key in objects:
        checked(key)
    dst = storage.S3(cfg)
    require(not any(dst.keys()), "destination tenant must be empty")
    for key, info in objects.items():
        dst.write(key, checked(key), info, None)
    require(storage.index(dst) == objects, "destination verification failed")
    result = {"phase": "isolated", "projectId": a.project_id, "systemId": a.system_id,
              "manifestSHA256": a.manifest_sha256, "objects": len(objects), "catalog": doc["catalog"],
              "destination": storage.digest(cfg)}
    write(a.target / "isolated.json", region.encoded(result))
    pg.sync_dir(a.target)
    return result


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--bundle", type=Path, required=True)
    parser.add_argument("--bin-dir", type=Path, required=True)
    parser.add_argument("--s3", type=Path, required=True)
    parser.add_argument("--project-id", required=True)
    parser.add_argument("--system-id", required=True)
    parser.add_argument("--target-isolated", action="store_true", required=True)
    sub = parser.add_subparsers(dest="command", required=True)
    p = sub.add_parser("pack")
    p.add_argument("--service-file", type=Path, required=True)
    p.add_argument("--service", required=True)
    p.add_argument("--writers-drained", action="store_true", required=True)
    p = sub.add_parser("restore")
    p.add_argument("--target", type=Path, required=True)
    p.add_argument("--manifest-sha256", required=True)
    a = parser.parse_args()
    require(a.bin_dir.is_absolute() and a.bin_dir.is_dir() and re.fullmatch("[a-zA-Z0-9_-]{1,128}", a.project_id),
            "absolute binary directory and project identity required")
    cfg = json.loads(region.read(a.s3, 65536, True), object_pairs_hook=storage.unique)
    require(cfg["kind"] == "s3", "S3 config required")
    print(json.dumps((pack if a.command == "pack" else restore)(a, cfg)))


if __name__ == "__main__":
    os.umask(0o077)
    try:
        main()
    except Exception as exc:
        sys.exit("Regional recovery blocked (" + type(exc).__name__ + "). Preserve isolated artifacts.")
