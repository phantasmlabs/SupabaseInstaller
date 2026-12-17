#!/usr/bin/env python3
"""Copy Storage objects between an isolated file tenant and a dedicated S3 tenant."""
import argparse
import contextlib
import fcntl
import hashlib
import json
import os
from pathlib import Path
import re
import stat
import sqlite3
import sys
import tempfile
from urllib.parse import urlsplit

MAX_BYTES = 52428800
ATTRS = ("content-type", "cache-control", "content-encoding", "etag")
HEADERS = ("ContentType", "CacheControl", "ContentEncoding", "ETag")


class Blocked(Exception):
    pass


def require(test, reason):
    if not test:
        raise Blocked(reason)


def unique(pairs):
    out = dict(pairs)
    require(len(pairs) == len(out), "duplicate JSON field")
    return out


def digest(value):
    return hashlib.sha256(json.dumps(value, sort_keys=True, separators=(",", ":")).encode()).hexdigest()


def check_key(key):
    require(isinstance(key, str) and len(key.encode()) <= 1024 and "\\" not in key and
            all(p not in ("", ".", "..") for p in key.split("/")) and
            not any(ord(c) < 32 for c in key), "unsafe object path")
    return key


def describe(data, headers):
    require(len(data) <= MAX_BYTES and headers.get("content-type") and set(headers) <= set(ATTRS)
            and all(isinstance(v, str) and len(v) < 4096 and v.isprintable() for v in headers.values()),
            "unsupported object size or metadata")
    md5 = hashlib.md5(data, usedforsecurity=False).hexdigest()
    require(headers.get("etag", md5) in (md5, '"' + md5 + '"'), "unsupported or mismatched object ETag")
    return {"sha256": hashlib.sha256(data).hexdigest(), "size": len(data), "md5": md5,
            "headers": {k: v for k, v in headers.items() if k != "etag"}}


class Local:
    """The root is the tenant directory, never the whole project or volume."""
    def __init__(self, cfg):
        self.root = Path(cfg["root"])
        require(set(cfg) == {"kind", "root", "service"} and self.root.is_absolute()
                and self.root.resolve(strict=True) == self.root and self.root.is_dir()
                and self.root != Path("/") and hasattr(os, "getxattr"), "Linux tenant directory with xattrs required")

    def keys(self):
        def fail(exc):
            raise exc
        for root, dirs, files, fd in os.fwalk(self.root, onerror=fail):
            for name in dirs:
                require(stat.S_ISDIR(os.stat(name, dir_fd=fd, follow_symlinks=False).st_mode), "unsafe directory")
            for name in files:
                yield check_key(str((Path(root) / name).relative_to(self.root)))

    @contextlib.contextmanager
    def parent(self, key, create=False):
        parts = check_key(key).split("/")
        flags = os.O_RDONLY | os.O_DIRECTORY | os.O_NOFOLLOW
        with contextlib.ExitStack() as stack:
            fd = os.open(self.root, flags)
            stack.callback(os.close, fd)
            for name in parts[:-1]:
                if create:
                    with contextlib.suppress(FileExistsError):
                        os.mkdir(name, 0o750, dir_fd=fd)
                        if not os.geteuid():
                            owner = os.fstat(fd)
                            os.chown(name, owner.st_uid, owner.st_gid, dir_fd=fd, follow_symlinks=False)
                        os.fsync(fd)
                fd = os.open(name, flags, dir_fd=fd)
                stack.callback(os.close, fd)
            yield fd, parts[-1]

    def read(self, key):
        with self.parent(key) as (parent, name):
            fd = os.open(name, os.O_RDONLY | os.O_NONBLOCK | os.O_NOFOLLOW, dir_fd=parent)
        with os.fdopen(fd, "rb") as stream:
            st = os.fstat(fd)
            require(stat.S_ISREG(st.st_mode) and st.st_nlink == 1, "linked or non-regular object")
            attrs = {k[len("user.supabase."):]: os.getxattr(fd, k).decode()
                     for k in os.listxattr(fd) if k.startswith("user.supabase.")}
            data = stream.read(MAX_BYTES + 1)
            require(os.fstat(fd).st_ctime_ns == st.st_ctime_ns, "source changed while reading")
            return data, describe(data, attrs)

    def write(self, key, data, info, old):
        with self.parent(key, True) as (parent, name):
            tmp = ".sbi-migrate-" + os.urandom(16).hex()
            fd = os.open(tmp, os.O_CREAT | os.O_EXCL | os.O_WRONLY, 0o640, dir_fd=parent)
            try:
                with os.fdopen(fd, "wb") as f:
                    if not os.geteuid():
                        owner = os.fstat(parent)
                        os.fchown(fd, owner.st_uid, owner.st_gid)
                    f.write(data)
                    f.flush()
                    for k, v in {**info["headers"], "etag": '"' + info["md5"] + '"'}.items():
                        os.setxattr(fd, "user.supabase." + k, v.encode())
                    os.fsync(fd)
                if old:
                    require(self.read(key)[1] == old, "destination drift")
                    os.replace(tmp, name, src_dir_fd=parent, dst_dir_fd=parent)
                else:
                    os.link(tmp, name, src_dir_fd=parent, dst_dir_fd=parent, follow_symlinks=False)
                    os.unlink(tmp, dir_fd=parent)
                os.fsync(parent)
            finally:
                with contextlib.suppress(FileNotFoundError):
                    os.unlink(tmp, dir_fd=parent)

    def remove(self, key, old):
        with self.parent(key) as (parent, name):
            require(self.read(key)[1] == old, "destination drift")
            os.unlink(name, dir_fd=parent)
            os.fsync(parent)


class S3:
    def __init__(self, cfg):
        import boto3
        from botocore.config import Config
        u = urlsplit(cfg["endpoint"])
        require(set(cfg) == {"kind", "endpoint", "bucket", "region", "tenant", "service"}
                and u.scheme == "https" and u.hostname and not (u.username or u.password or u.query or u.fragment)
                and u.path in ("", "/") and re.fullmatch("[a-f0-9]{32}", cfg["tenant"])
                and re.fullmatch("[a-z0-9][a-z0-9.-]{1,61}[a-z0-9]", cfg["bucket"]), "invalid S3 endpoint or tenant")
        self.client = boto3.client("s3", endpoint_url=cfg["endpoint"], region_name=cfg["region"],
                                   config=Config(signature_version="s3v4", s3={"addressing_style": "path"}))
        self.prefix = cfg["tenant"] + "/"
        self.bucket = cfg["bucket"]

    def keys(self):
        pages = self.client.get_paginator("list_objects_v2").paginate(Bucket=self.bucket, Prefix=self.prefix)
        for page in pages:
            for row in page.get("Contents", []):
                require(row["Key"].startswith(self.prefix), "unexpected S3 key")
                yield check_key(row["Key"][len(self.prefix):])

    def read(self, key):
        row = self.client.get_object(Bucket=self.bucket, Key=self.prefix + check_key(key))
        with contextlib.closing(row["Body"]) as body:
            data = body.read(MAX_BYTES + 1)
        require(len(data) == row["ContentLength"] and not row.get("Metadata"), "incomplete or unsupported S3 object")
        return data, describe(data, {k: row[v] for k, v in zip(ATTRS, HEADERS) if row.get(v)})

    def write(self, key, data, info, old):
        match = {"IfMatch": '"' + old["md5"] + '"'} if old else {"IfNoneMatch": "*"}
        attrs = {v: info["headers"][k] for k, v in zip(ATTRS, HEADERS) if k in info["headers"]}
        self.client.put_object(Bucket=self.bucket, Key=self.prefix + check_key(key), Body=data, **attrs, **match)

    def remove(self, key, old):
        self.client.delete_object(Bucket=self.bucket, Key=self.prefix + check_key(key),
                                  IfMatch='"' + old["md5"] + '"')


def index(backend):
    out = {}
    for key in backend.keys():
        require(key not in out, "duplicate object")
        out[key] = backend.read(key)[1]
    return out


@contextlib.contextmanager
def frozen(service):
    import psycopg2
    with contextlib.closing(psycopg2.connect(service=service, connect_timeout=5)) as db, db.cursor() as cur:
        require(db.info.ssl_in_use and db.info.dsn_parameters.get("sslmode") == "verify-full", "use verified PostgreSQL TLS")
        cur.execute("SET LOCAL search_path=pg_catalog; SET LOCAL lock_timeout='5s'; SET LOCAL statement_timeout='30s'; "
                    "SET LOCAL idle_in_transaction_session_timeout='10min'; "
                    "LOCK TABLE ONLY storage.buckets, ONLY storage.objects IN SHARE MODE")
        cur.execute("SELECT system_identifier::text FROM pg_control_system()")
        system, = cur.fetchone()
        cur.execute("SELECT to_jsonb(b) FROM storage.buckets b ORDER BY id")
        buckets = cur.fetchall()
        cur.execute("SELECT to_jsonb(o) FROM storage.objects o ORDER BY bucket_id,name")
        objects = [r[0] for r in cur.fetchall()]
        yield system, buckets, objects
        cur.execute("SELECT 1")  # A lost or expired lock must invalidate the receipt.


def verify_catalog(objects, rows):
    checked = set()
    for row in rows:
        bucket, name, version = row["bucket_id"], row["name"], row.get("version") or ""
        require("/" not in bucket and "/" not in version, "invalid object version")
        key = check_key(bucket) + "/" + check_key(name) + ("/" + check_key(version) if version else "")
        info, meta = objects.get(key), row["metadata"]
        require(key not in checked and info and info["size"] == meta["size"]
                and meta["eTag"] in (info["md5"], '"' + info["md5"] + '"')
                and [info["headers"].get(k) or None for k in ATTRS[:3]] ==
                [meta.get(k) or None for k in ("mimetype", "cacheControl", "contentEncoding")],
                "object and storage.objects differ")
        checked.add(key)
    require(len(checked) == len(objects), "unregistered objects")


class Journal:
    """Durably record one write intent before each backend mutation."""
    def __init__(self, db):
        self.db = db
        db.execute("PRAGMA synchronous=FULL")
        db.execute("CREATE TABLE IF NOT EXISTS objects(key TEXT PRIMARY KEY, info TEXT NOT NULL)")
        db.execute("CREATE TABLE IF NOT EXISTS migration(id INTEGER PRIMARY KEY CHECK (id=1), meta TEXT NOT NULL)")

    def load(self):
        row = self.db.execute("SELECT meta FROM migration WHERE id=1").fetchone()
        if row is None:
            return None
        state = json.loads(row[0], object_pairs_hook=unique)
        state["objects"] = {k: json.loads(v, object_pairs_hook=unique)
                            for k, v in self.db.execute("SELECT key,info FROM objects")}
        return state

    def save(self, state):
        # Only the prior intent can have changed since the preceding commit.
        # A failed read-back leaves it pending, including a lost PUT response.
        with self.db:
            row = self.db.execute("SELECT meta FROM migration WHERE id=1").fetchone()
            intent = row and json.loads(row[0]).get("intent")
            if intent:
                key = intent[0]
                if key in state["objects"]:
                    self.db.execute("INSERT OR REPLACE INTO objects VALUES(?,?)",
                                    (key, json.dumps(state["objects"][key])))
                else:
                    self.db.execute("DELETE FROM objects WHERE key=?", (key,))
            meta = {k: v for k, v in state.items() if k != "objects"}
            self.db.execute("INSERT OR REPLACE INTO migration VALUES(1,?)", (json.dumps(meta),))


def reconcile(src, dst, state, save, prune):
    actual = index(dst)
    known = state["objects"]
    intent = state.get("intent")
    if intent:
        key, expected = intent
        if actual.get(key) == expected:
            if expected:
                known[key] = expected
            else:
                known.pop(key, None)
        state.pop("intent")
    require(actual == known, "unexpected destination writes; retain both sides and investigate")
    count = deleted = 0
    seen = set()
    for key in src.keys():
        require(key not in seen, "duplicate object")
        seen.add(key)
        data, info = src.read(key)
        old = known.get(key)
        if old == info:
            continue
        state["intent"] = [key, info]
        save()
        dst.write(key, data, info, old)
        require(dst.read(key)[1] == info, "destination read-back failed")
        known[key] = info
        state.pop("intent")
        count += 1
    if prune:
        for key in set(known) - seen:
            state["intent"] = [key, None]
            save()
            dst.remove(key, known[key])
            del known[key]
            state.pop("intent")
            deleted += 1
    save()
    return count, deleted


def run(action, cfg, directory, src, dst, lock=frozen, postgres=None):
    path = directory / "storage.sqlite"
    if path.exists():
        st = path.lstat()
        require(stat.S_ISREG(st.st_mode) and st.st_nlink == 1 and st.st_uid == os.geteuid()
                and stat.S_IMODE(st.st_mode) == 0o600, "invalid state file")
    else:
        require(action == "precopy" and not any(directory.iterdir()), "start with a new empty state directory")
        os.close(os.open(path, os.O_WRONLY | os.O_CREAT | os.O_EXCL, 0o600))
    with contextlib.closing(sqlite3.connect(path)) as db:
        return execute(action, cfg, Journal(db), src, dst, lock, postgres)


def execute(action, cfg, journal, src, dst, lock, postgres):
    state = journal.load()
    if state is None:
        require(action == "precopy" and not any(dst.keys()), "destination tenant must be empty")
        state = {"plan": digest(cfg), "phase": "copying", "objects": {},
                 "systemId": cfg["systemId"], "projectId": cfg["projectId"],
                 "direction": "to-cluster" if cfg["source"]["kind"] == "file" else "to-standalone"}
        journal.save(state)
    require(state["plan"] == digest(cfg), "migration identity or configuration changed")
    old = state["phase"]
    if action == "handoff":
        require(isinstance(postgres, dict) and postgres.get("pgMajor") == 17,
                "handoff requires a PostgreSQL 17 migration receipt")
    if postgres is not None:
        require(action == "handoff" and old == "sealed" and postgres.get("phase") == "isolated"
                and postgres.get("storageSeal") == state["seal"] and postgres.get("storagePlan") == state["plan"]
                and all(postgres.get(k) == state[k] for k in ("systemId", "projectId", "direction"))
                and re.fullmatch("[0-9a-f]{64}", postgres.get("manifestSHA256", "")),
                "PostgreSQL receipt does not match this sealed migration")
        state["postgresManifest"] = postgres["manifestSHA256"]
    if action == "status":
        return {"phase": old, "postgresManifest": state.get("postgresManifest"), "objects": len(state["objects"]), "pending": "intent" in state,
                "plan": state["plan"], "seal": state.get("seal")}
    require(old in ("copying", "sealed"), "handoff or cancellation is final; start a new reverse migration")
    def save():
        journal.save(state)
    copied = removed = 0
    if action == "cancel":
        require(index(dst) == state["objects"] and "intent" not in state, "destination drift or unfinished write")
        state["phase"] = "cancelled"
    elif action == "precopy":
        require(old == "copying", "already sealed")
        copied, removed = reconcile(src, dst, state, save, False)
    else:
        require(action == "seal" or action == "handoff" and old == "sealed", "seal before handoff")
        with contextlib.ExitStack() as stack:
            catalog = stack.enter_context(lock(cfg["source"]["service"]))
            require(catalog[0] == cfg["systemId"], "unexpected source database")
            if action == "seal":
                state["phase"] = "copying"
                state.pop("seal", None)
                save()
                copied, removed = reconcile(src, dst, state, save, True)
            else:
                target = stack.enter_context(lock(cfg["target"]["service"]))
                require(target == catalog, "target database identity or Storage catalog differs")
            objects = state["objects"]
            require(index(src) == objects and index(dst) == objects, "object drift during final verification")
            verify_catalog(objects, catalog[2])
            seal = digest([state["plan"], objects, catalog])
            if action == "handoff":
                require(seal == state.get("seal"), "database or objects changed since seal")
        # Only issue a receipt after confirming both transactions stayed alive.
        state.update(phase="sealed" if action == "seal" else "handed-off", seal=seal)
    save()
    return {"phase": state["phase"], "plan": state["plan"], "seal": state.get("seal"),
            "postgresManifest": state.get("postgresManifest"),
            "objects": len(state["objects"]), "copied": copied, "removed": removed}


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("action", choices=("precopy", "seal", "handoff", "cancel", "status"))
    parser.add_argument("--config", type=Path, required=True)
    parser.add_argument("--state", type=Path, required=True)
    parser.add_argument("--postgres-receipt", type=Path)
    parser.add_argument("--writers-drained", action="store_true")
    parser.add_argument("--target-isolated", action="store_true")
    args = parser.parse_args()
    require(args.action == "status" or args.target_isolated, "confirm destination write isolation")
    require(args.action not in ("seal", "handoff") or args.writers_drained, "drain uploads and background writes first")
    cfg = json.loads(args.config.read_text(), object_pairs_hook=unique)
    require(set(cfg) == {"source", "target", "systemId", "projectId"} and
            re.fullmatch("[1-9][0-9]{0,19}", cfg["systemId"]) and
            re.fullmatch("[a-zA-Z0-9_-]{1,128}", cfg["projectId"]), "invalid migration identity")
    ends = [cfg["source"], cfg["target"]]
    require({x["kind"] for x in ends} == {"file", "s3"} and all(
            re.fullmatch("[a-zA-Z0-9_-]{1,128}", x["service"]) for x in ends)
            and ends[0]["service"] != ends[1]["service"], "two distinct database services and file/S3 required")
    root = Path(next(x["root"] for x in ends if x["kind"] == "file"))
    require(root.name == cfg["projectId"], "file root must name the enrolled project tenant")
    directory = args.state
    require(directory.is_absolute() and directory.resolve(strict=True) == directory
            and directory != root and root not in directory.parents and directory not in root.parents,
            "use a separate absolute migration directory")
    fd = os.open(directory, os.O_DIRECTORY | os.O_NOFOLLOW)
    try:
        st = os.fstat(fd)
        require(st.st_uid == os.geteuid() and stat.S_IMODE(st.st_mode) == 0o700, "private 0700 state directory required")
        fcntl.flock(fd, fcntl.LOCK_EX | fcntl.LOCK_NB)
        src, dst = [None, None] if args.action == "status" else [
            (S3 if x["kind"] == "s3" else Local)(x) for x in ends]
        pg = None
        if args.postgres_receipt:
            pg = json.loads(args.postgres_receipt.read_text(), object_pairs_hook=unique)
        print(json.dumps(run(args.action, cfg, directory, src, dst, postgres=pg), sort_keys=True))
    finally:
        os.close(fd)


if __name__ == "__main__":
    os.umask(0o027)
    try:
        main()
    except Blocked as exc:
        sys.exit(str(exc))
    except Exception:
        sys.exit("Storage migration interrupted. Check the private state, backend access, files and database locks.")
