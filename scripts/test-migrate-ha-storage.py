"""P6 validation with a temporary tenant tree, mocked xattrs and an in-memory S3 API."""
import contextlib
import importlib.util
import io
import os
from pathlib import Path
import tempfile
import unittest
from unittest.mock import patch

spec = importlib.util.spec_from_file_location("migrate", Path(__file__).with_name("migrate-ha-storage.py"))
m = importlib.util.module_from_spec(spec)
spec.loader.exec_module(m)


class FakeS3:
    def __init__(self):
        self.data = {}
        self.lost = False

    def get_paginator(self, name):
        assert name == "list_objects_v2"
        return self

    def paginate(self, Bucket, Prefix):
        for key in sorted(self.data):
            if key.startswith(Prefix):
                yield {"Contents": [{"Key": key}]}

    def get_object(self, Bucket, Key):
        data, meta = self.data[Key]
        return {**meta, "Body": io.BytesIO(data), "ContentLength": len(data)}

    def put_object(self, Bucket, Key, Body, IfMatch=None, IfNoneMatch=None, **kw):
        if Key in self.data:
            assert IfMatch == self.data[Key][1]["ETag"]
        else:
            assert IfNoneMatch == "*"
        self.data[Key] = Body, {**kw, "ETag": '"' + m.hashlib.md5(Body).hexdigest() + '"'}
        if self.lost:
            self.lost = False
            raise TimeoutError()

    def delete_object(self, Bucket, Key, IfMatch):
        assert self.data[Key][1]["ETag"] == IfMatch
        del self.data[Key]


class Migration(unittest.TestCase):
    def setUp(self):
        temp = tempfile.TemporaryDirectory()
        self.addCleanup(temp.cleanup)
        self.root = Path(temp.name).resolve()
        self.state = self.root / "state"
        self.state.mkdir()
        self.cfg = {"source": {"service": "one", "kind": "file"}, "target": {"service": "two", "kind": "s3"},
                    "systemId": "102", "projectId": "demo"}
        self.attrs = {}
        if not hasattr(os, "getxattr"):
            def attrs(fd):
                return self.attrs.setdefault(os.fstat(fd).st_ino, {})
            for name, impl in (("getxattr", lambda fd, k: attrs(fd)[k]),
                               ("setxattr", lambda fd, k, v: attrs(fd).__setitem__(k, v)),
                               ("listxattr", lambda fd: list(attrs(fd)))):
                p = patch.object(os, name, impl, create=True)
                p.start()
                self.addCleanup(p.stop)
        self.src = self.local("initial")
        self.dst = object.__new__(m.S3)
        self.dst.bucket = "shared"
        self.dst.prefix = "a"*32 + "/"
        self.dst.client = FakeS3()
        self.dst.client.data["other/foreign"] = b"untouched", {}
        self.drift = False
        self.lost = False
        self.put("bucket/sub/照片/v1", b"image")
        self.put("bucket/delete/old", b"old")

    def local(self, name):
        path = self.root / name
        path.mkdir()
        return m.Local({"kind": "file", "root": str(path), "service": "local"})

    def put(self, key, data):
        old = self.src.read(key)[1] if key in set(self.src.keys()) else None
        info = m.describe(data, {"content-type": "application/test", "cache-control": "no-cache"})
        self.src.write(key, data, info, old)

    @contextlib.contextmanager
    def frozen(self, service):
        rows = []
        for key, info in sorted(m.index(self.src).items()):
            bucket, name = key.split("/", 1)
            name, version = name.rsplit("/", 1)
            rows.append({"bucket_id": bucket, "name": name, "version": version,
                         "metadata": {"size": info["size"], "eTag": info["md5"], "mimetype": "application/test",
                                      "cacheControl": "no-cache"}})
        yield "102", ["bucket"], [] if self.drift and service == "two" else rows
        if self.lost:
            raise TimeoutError()

    def go(self, action):
        result = m.run(action, self.cfg, self.state, self.src, self.dst, self.frozen,
                       getattr(self, "pg", None) if action == "handoff" else None)
        if action == "seal":
            self.pg = {"phase": "isolated", "pgMajor": 17, "storagePlan": result["plan"],
                       "storageSeal": result["seal"], "manifestSHA256": "e"*64,
                       "direction": "to-cluster" if self.cfg["source"]["kind"] == "file" else "to-standalone",
                       "projectId": "demo", "systemId": "102"}
        return result

    def test_resume_delta_delete_verify_handoff_and_reverse(self):
        self.dst.client.lost = True
        with self.assertRaises(TimeoutError):
            self.go("precopy")
        self.assertTrue(self.go("status")["pending"])
        self.assertEqual(self.go("precopy")["copied"], 1)
        self.assertEqual(self.go("precopy")["copied"], 0)
        self.src.remove("bucket/delete/old", self.src.read("bucket/delete/old")[1])
        self.put("bucket/sub/照片/v1", b"updated")
        self.put("bucket/new/v2", b"")
        result = self.go("seal")
        self.assertEqual((result["copied"], result["removed"]), (2, 1))
        self.drift = True
        with self.assertRaises(m.Blocked):
            self.go("handoff")
        self.drift = False
        self.assertEqual(self.go("handoff")["phase"], "handed-off")
        self.assertIn("other/foreign", self.dst.client.data)
        self.src, self.dst = self.dst, self.local("reverse")
        self.put("bucket/new/v2", b"changed on new writer")
        for action in ("precopy", "cancel", "handoff"):
            with self.assertRaises(m.Blocked):
                self.go(action)
        self.state = self.root / "second"
        self.state.mkdir()
        self.cfg["source"], self.cfg["target"] = self.cfg["target"], self.cfg["source"]
        self.go("precopy")
        self.go("seal")
        self.assertEqual(self.go("handoff")["phase"], "handed-off")
        self.assertEqual(self.dst.read("bucket/new/v2")[0], b"changed on new writer")

    def test_cancel_and_reject_unexpected_writes(self):
        self.go("precopy")
        self.assertEqual(self.go("cancel")["phase"], "cancelled")
        with self.assertRaises(m.Blocked):
            self.go("seal")
        self.state = self.root / "unrelated"
        self.state.mkdir()
        with self.assertRaises(m.Blocked):
            self.go("precopy")

    def test_drift_after_seal_and_failed_lock(self):
        self.go("precopy")
        self.lost = True
        with self.assertRaises(TimeoutError):
            self.go("seal")
        self.assertEqual(self.go("status")["phase"], "copying")
        self.lost = False
        self.go("seal")
        self.put("bucket/late/v1", b"new")
        with self.assertRaises(m.Blocked):
            self.go("handoff")
        self.go("seal")
        self.dst.client.put_object(Bucket="shared", Key=self.dst.prefix+"bucket/rogue/v2",
                                   Body=b"rogue", IfNoneMatch="*", ContentType="image/png")
        for action in ("seal", "cancel", "handoff"):
            with self.assertRaises(m.Blocked):
                self.go(action)

    def test_handoff_pins_database_receipt(self):
        self.go("precopy")
        self.go("seal")
        pg = self.pg
        with self.assertRaises(m.Blocked):
            m.run("handoff", self.cfg, self.state, self.src, self.dst, self.frozen)
        for field in ("pgMajor", "storagePlan", "direction", "projectId", "systemId", "storageSeal"):
            with self.assertRaises(m.Blocked):
                m.run("handoff", self.cfg, self.state, self.src, self.dst, self.frozen,
                      {**pg, field: "wrong"})
        completed = m.run("handoff", self.cfg, self.state, self.src, self.dst, self.frozen, pg)
        self.assertEqual(completed["postgresManifest"], pg["manifestSHA256"])
        self.assertEqual(self.go("status")["postgresManifest"], pg["manifestSHA256"])

    def test_path_and_catalog_rejections(self):
        for bad in ["", "x/../y", "/absolute", "./test", "bad//key", "a\\b"]:
            with self.assertRaises(m.Blocked):
                m.check_key(bad)
        (self.src.root / "escape").symlink_to(self.state)
        with self.assertRaises(m.Blocked):
            self.go("precopy")
        with self.assertRaises(m.Blocked):
            m.describe(b"data", {"content-type": "text/plain", "etag": "wrong"})
        with self.assertRaises(m.Blocked):
            m.verify_catalog({}, [{"bucket_id": "b", "name": "missing", "metadata": {}}])


if __name__ == "__main__":
    unittest.main()
