#!/usr/bin/python3 -I
"""Back up and replay versioned S3 tenant histories against matched PostgreSQL catalogs."""
import argparse
import contextlib
import hashlib
import hmac
import importlib.util
import json
import os
from pathlib import Path
import re
import subprocess
import sys
import tempfile


def load(name):
    spec = importlib.util.spec_from_file_location(name, Path(__file__).with_name(name + ".py"))
    module = importlib.util.module_from_spec(spec)
    spec.loader.exec_module(module)
    return module


storage = load("migrate-ha-storage")
region = load("ha-region")
check = region.require
FORMAT = "sbi-object-history-1"
LIMIT = 64 << 20


def encode(obj):
    return json.dumps(obj, sort_keys=True, separators=(",", ":"), allow_nan=False).encode()


def sha(data):
    return hashlib.sha256(data).hexdigest()


def crypt(secret, name, data, decrypt=False):
    # Derive independent encryption and authentication keys for every version.
    # The key is passed via an anonymous pipe, never argv, environment or disk.
    label = FORMAT.encode() + b"/" + name.encode()
    if decrypt:
        check(len(data) >= 64)
        nonce, data, tag = data[:32], data[32:-32], data[-32:]
    else:
        nonce = os.urandom(32)
    derive = lambda purpose: hmac.digest(secret, purpose + nonce + label, "sha256")
    auth = derive(b"auth")
    if decrypt:
        check(hmac.compare_digest(hmac.digest(auth, data, "sha256"), tag), "archive authentication failed")
    r, w = os.pipe()
    try:
        with os.fdopen(w, "wb") as f:
            f.write(derive(b"enc").hex().encode() + b"\n")
        args = ["/usr/bin/openssl", "enc", "-aes-256-ctr", "-d" if decrypt else "-e",
                "-salt", "-pbkdf2", "-iter", "10000", "-md", "sha256", "-pass", "fd:" + str(r)]
        value = subprocess.run(args, input=data, check=True, capture_output=True, pass_fds=(r,),
                               timeout=120, env={"LC_ALL": "C"}).stdout
    finally:
        os.close(r)
    return value if decrypt else nonce + value + hmac.digest(auth, value, "sha256")


def write(path, raw):
    with path.open("xb") as f:
        os.fchmod(f.fileno(), 0o600)
        f.write(raw)
        f.flush()
        os.fsync(f.fileno())


def sync(path):
    fd = os.open(path, os.O_DIRECTORY | os.O_NOFOLLOW)
    try:
        os.fsync(fd)
    finally:
        os.close(fd)


def inventory(store):
    client = store.client
    check(client.get_bucket_versioning(Bucket=store.bucket).get("Status") == "Enabled",
          "bucket versioning must be enabled")
    pages = client.get_paginator("list_object_versions").paginate(Bucket=store.bucket, Prefix=store.prefix)
    groups, seen = {}, set()
    for page in pages:
        for field in ("Versions", "DeleteMarkers"):
            for row in page.get(field, []):
                check(row["Key"].startswith(store.prefix))
                key = storage.check_key(row["Key"][len(store.prefix):])
                vid = row["VersionId"]
                check(isinstance(vid, str) and 0 < len(vid) <= 1024 and vid != "null" and (key, vid) not in seen,
                      "unsupported or duplicate version")
                seen.add((key, vid))
                check(len(seen) <= 100000 and type(row["IsLatest"]) is bool)
                stamp = row["LastModified"]
                check(stamp.utcoffset() is not None)
                groups.setdefault(key, []).append(dict(key=key, version=vid, latest=row["IsLatest"],
                        deleted=field == "DeleteMarkers", modified=stamp.timestamp()))
    for rows in groups.values():
        check(sum(v["latest"] for v in rows) == 1)
        # Botocore splits the response into two ordered lists. Never guess a mixed tie.
        rows.sort(key=lambda v: (v["modified"], v["latest"]), reverse=True)
        check(rows[0]["latest"])
    return groups


def ordered(groups):
    for key in sorted(groups):
        rows = groups[key]
        for a, b in zip(rows, rows[1:]):
            check(a["latest"] or a["deleted"] == b["deleted"] or a["modified"] != b["modified"],
                  "ambiguous object/delete order at the same timestamp")
        yield from reversed(rows)


def fetch(store, version):
    row = store.client.get_object(Bucket=store.bucket, Key=store.prefix + version["key"], VersionId=version["version"])
    with contextlib.closing(row["Body"]) as body:
        data = body.read(storage.MAX_BYTES + 1)
    check(row["VersionId"] == version["version"] and len(data) == row["ContentLength"]
          and not row.get("Metadata") and not row.get("TagCount") and not row.get("ContentDisposition")
          and not row.get("ContentLanguage") and not row.get("Expires") and not row.get("WebsiteRedirectLocation"),
          "unsupported object metadata or incomplete object")
    attrs = {k: row[v] for k, v in zip(storage.ATTRS, storage.HEADERS) if row.get(v)}
    return data, storage.describe(data, attrs)


def current(rows):
    return {r["key"]: r["info"] for r in rows if r["latest"] and not r["deleted"]}


def database(path, pin, cfg, backup_id):
    raw = region.read(path, 8192, True)
    check(sha(raw) == pin, "database manifest digest mismatch")
    value = json.loads(raw, object_pairs_hook=storage.unique)
    db = value["backup"]
    check(db["format"] == "postgres17-base-v1" and db["backupId"] == backup_id
          and all(db[k] == cfg[k] for k in ("systemId", "projectId"))
          and re.fullmatch("[0-9a-f]{64}", db["sha256"]) and value["signature"])


def backup(cfg, store, archive, secret, backup_id, database_pin, freeze=storage.frozen):
    region.private_dir(archive.parent)
    check(archive.name not in ("", ".", "..") and not os.path.lexists(archive), "use a new history directory")
    groups = inventory(store)
    with tempfile.TemporaryDirectory(dir=archive.parent, prefix=".history-") as tmp:
        stage = Path(tmp)
        rows = []
        for i, version in enumerate(ordered(groups)):
            item = dict(version)
            if not item["deleted"]:
                data, item["info"] = fetch(store, item)
                name = f"{i:06}.enc"
                raw = crypt(secret, name, data)
                write(stage / name, raw)
                item["digest"] = sha(raw)
            rows.append(item)
        with freeze(cfg["source"]["service"]) as catalog:
            check(catalog[0] == cfg["systemId"] and inventory(store) == groups, "source drift")
            storage.verify_catalog(current(rows), catalog[2])
            boundary = storage.digest(catalog)
        manifest = dict(format=FORMAT, backupId=backup_id, projectId=cfg["projectId"], systemId=cfg["systemId"],
                        source=cfg["source"], databaseSHA256=database_pin, catalog=boundary, versions=rows)
        raw = encode(manifest)
        check(len(raw) <= LIMIT, "history manifest too large")
        blob = crypt(secret, "manifest.enc", raw)
        write(stage / "manifest.enc", blob)
        sync(stage)
        check(not os.path.lexists(archive))
        os.rename(stage, archive)
        sync(archive.parent)
    return sha(blob)


def payload(path, secret, index, row):
    name = f"{index:06}.enc"
    blob = region.read(path / name, storage.MAX_BYTES + 1024, True)
    check(sha(blob) == row["digest"])
    data = crypt(secret, name, blob, True)
    check(storage.describe(data, row["info"]["headers"]) == row["info"])
    return data


def verify(path, secret, pin, project, backup_id):
    region.private_dir(path)
    blob = region.read(path / "manifest.enc", LIMIT + 1024, True)
    check(sha(blob) == pin, "manifest digest mismatch")
    manifest = json.loads(crypt(secret, "manifest.enc", blob, True), object_pairs_hook=storage.unique)
    check(manifest["format"] == FORMAT and manifest["projectId"] == project and manifest["backupId"] == backup_id)
    expected = {"manifest.enc"}
    for i, row in enumerate(manifest["versions"]):
        storage.check_key(row["key"])
        if not row["deleted"]:
            payload(path, secret, i, row)
            expected.add(f"{i:06}.enc")
    check({p.name for p in path.iterdir()} == expected)
    return manifest


def restore(cfg, store, path, secret, manifest, freeze=storage.frozen):
    target = cfg["target"]
    check(all(cfg[k] == manifest[k] for k in ("projectId", "systemId"))
          and target["bucket"] != manifest["source"]["bucket"]
          and target["tenant"] == manifest["source"]["tenant"], "use a separate isolated bucket for the same tenant")
    check(not inventory(store), "destination tenant history is not empty")
    rows = manifest["versions"]
    expected = {}
    with freeze(target["service"]) as catalog:
        check(storage.digest(catalog) == manifest["catalog"], "isolated catalog mismatch")
        storage.verify_catalog(current(rows), catalog[2])
        for i, row in enumerate(rows):
            key = row["key"]
            args = dict(Bucket=store.bucket, Key=store.prefix + key)
            if row["deleted"]:
                result = store.client.delete_object(**args)
                check(result.get("DeleteMarker") is True)
            else:
                data = payload(path, secret, i, row)
                attrs = {v: row["info"]["headers"][k] for k, v in zip(storage.ATTRS, storage.HEADERS)
                         if k in row["info"]["headers"]}
                result = store.client.put_object(**args, Body=data, **attrs)
            version = result["VersionId"]
            check(version and version != "null")
            expected.setdefault(key, []).append((version, row))
        actual = inventory(store)
        check(set(expected) == set(actual))
        for key, issued in expected.items():
            check(actual[key][0]["version"] == issued[-1][0])
            for deleted in (False, True):
                check([v["version"] for v in actual[key] if v["deleted"] == deleted] ==
                      [vid for vid, row in reversed(issued) if row["deleted"] == deleted])
            for vid, row in issued:
                if not row["deleted"]:
                    check(fetch(store, dict(row, version=vid))[1] == row["info"])
        check(inventory(store) == actual, "target drift")
    return storage.digest({key: [(r["version"], vid) for vid, r in issued] for key, issued in expected.items()})


def main():
    p = argparse.ArgumentParser(description=__doc__)
    p.add_argument("action", choices=("backup", "verify", "restore"))
    p.add_argument("--archive", type=Path, required=True)
    p.add_argument("--key-file", type=Path, required=True)
    p.add_argument("--project-id", required=True)
    p.add_argument("--backup-id", required=True)
    p.add_argument("--manifest-sha256")
    p.add_argument("--database-manifest", type=Path)
    p.add_argument("--database-sha256")
    p.add_argument("--config", type=Path)
    p.add_argument("--writers-drained", action="store_true")
    p.add_argument("--target-isolated", action="store_true")
    a = p.parse_args()
    os.umask(0o077)
    check(region.ID.fullmatch(a.project_id) and region.ID.fullmatch(a.backup_id))
    check((a.action == "backup") == a.writers_drained and (a.action == "restore") == a.target_isolated
          and (a.action == "verify") == (a.config is None) and (a.action == "backup") == (a.manifest_sha256 is None))
    check((a.action == "verify") == (a.database_manifest is None)
          and (a.action == "verify") == (a.database_sha256 is None))
    key = region.mac_key(a.key_file, a.archive)
    result = dict(action=a.action, projectId=a.project_id, backupId=a.backup_id)
    if a.action != "backup":
        manifest = verify(a.archive, key, a.manifest_sha256, a.project_id, a.backup_id)
        result.update(manifestSHA256=a.manifest_sha256, versions=len(manifest["versions"]),
                      databaseSHA256=manifest["databaseSHA256"],
                      deleteMarkers=sum(v["deleted"] for v in manifest["versions"]), catalog=manifest["catalog"])
    if a.config:
        cfg = json.loads(region.read(a.config, 1 << 20, True), object_pairs_hook=storage.unique)
        side = "source" if a.action == "backup" else "target"
        check(set(cfg) == {"projectId", "systemId", side} and cfg["projectId"] == a.project_id
              and re.fullmatch("[1-9][0-9]{0,19}", cfg["systemId"]) and cfg[side]["kind"] == "s3")
        database(a.database_manifest, a.database_sha256, cfg, a.backup_id)
        if a.action == "restore":
            check(a.database_sha256 == manifest["databaseSHA256"])
        store = storage.S3(cfg[side])
        if a.action == "backup":
            result["manifestSHA256"] = backup(cfg, store, a.archive, key, a.backup_id, a.database_sha256)
        else:
            result["mappingSHA256"] = restore(cfg, store, a.archive, key, manifest)
            result["phase"] = "isolated"
    print(encode(result).decode())


if __name__ == "__main__":
    try:
        main()
    except Exception:
        sys.exit("History operation not confirmed. Keep any partial destination isolated and use a fresh target.")
